package miner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/extender"
)

func serviceBytesFixture() extenderServiceByteCounts {
	return extenderServiceByteCounts{
		{Service: extender.ExtenderByteServiceForward, Carrier: extender.ExtenderCarrierTcp443}: {IngressBytes: 100, EgressBytes: 200},
		{Service: extender.ExtenderByteServiceForward, Carrier: extender.ExtenderByteOutbound}:  {IngressBytes: 190, EgressBytes: 90},
		{Service: extender.ExtenderByteServiceGossip, Carrier: extender.ExtenderCarrierTcp443}:  {IngressBytes: 5000, EgressBytes: 6000},
		{Service: extender.ExtenderByteServiceGossip, Carrier: extender.ExtenderCarrierUdp443}:  {IngressBytes: 7, EgressBytes: 8},
	}
}

// The service series add up to the one total, every pair has a series from the
// start, and the relay series keep their meaning.
func TestExtenderServiceByteMetrics(t *testing.T) {
	var b strings.Builder
	writeExtenderServiceByteMetrics(&b, serviceBytesFixture())
	text := b.String()
	for _, want := range []string{
		`urnet_extender_service_bytes_total{service="gossip",carrier="tcp-443",direction="in"} 5000`,
		`urnet_extender_service_bytes_total{service="gossip",carrier="udp-443",direction="out"} 8`,
		`urnet_extender_service_bytes_total{service="forward",carrier="outbound",direction="in"} 190`,
		`urnet_extender_service_bytes_total{service="splice",carrier="tcp-443",direction="out"} 0`,
		`urnet_extender_all_bytes_total{direction="in"} 5297`,
		`urnet_extender_all_bytes_total{direction="out"} 6298`,
	} {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("metrics are missing %q", want)
		}
	}
	want := len(extender.ExtenderByteServices()) * len(extender.ExtenderByteCarriers()) * 2
	if got := strings.Count(text, "\nurnet_extender_service_bytes_total{"); got != want {
		t.Errorf("service series = %d, want %d", got, want)
	}
}

func TestServiceBytesReadings(t *testing.T) {
	rows := serviceBytesReadings(serviceBytesFixture(), map[string]extenderBytesLifetime{
		extender.ExtenderByteServiceGossip: {IngressBytes: 9000, EgressBytes: 9500},
		extender.ExtenderByteServiceDns:    {IngressBytes: 3, EgressBytes: 4},
	})
	want := []extenderServiceBytesReading{
		{Service: "forward", IngressBytes: 100, EgressBytes: 200, OutboundIngressBytes: 190, OutboundEgressBytes: 90},
		{Service: "gossip", IngressBytes: 5007, EgressBytes: 6008, LifetimeIngressBytes: 9000, LifetimeEgressBytes: 9500},
		{Service: "dns", LifetimeIngressBytes: 3, LifetimeEgressBytes: 4},
	}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("rows = %+v\nwant %+v", rows, want)
	}
}

// The service totals survive a restart, and a file an older provider wrote keeps
// its carrier totals and starts the service count now.
func TestExtenderBytesTallyKeepsServices(t *testing.T) {
	path := filepath.Join(t.TempDir(), extenderBytesTallyFileName)
	if err := os.WriteFile(path, []byte(`{"since_unix":50,"carriers":{"tcp-443":{"ingress_bytes":11,"egress_bytes":12}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	reading := func(in uint64, out uint64) map[string]extender.ExtenderByteCount {
		return map[string]extender.ExtenderByteCount{"gossip": {IngressBytes: in, EgressBytes: out}}
	}
	tally := newExtenderBytesTally(path)
	if err := tally.Load(); err != nil {
		t.Fatal(err)
	}
	if since, _ := tally.ServicesLifetime(); !since.IsZero() {
		t.Fatalf("services since = %v before anything was counted", since)
	}
	tally.ObserveServices(reading(100, 10))
	tally.ObserveServices(reading(150, 10))
	// the role was replaced: its counters start again
	tally.Rebase()
	tally.ObserveServices(reading(7, 1))
	if err := tally.Save(); err != nil {
		t.Fatal(err)
	}

	reloaded := newExtenderBytesTally(path)
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	since, services := reloaded.ServicesLifetime()
	if since.IsZero() || services["gossip"] != (extenderBytesLifetime{IngressBytes: 157, EgressBytes: 11}) {
		t.Fatalf("services = %+v since %v", services, since)
	}
	if carriersSince, carriers := reloaded.Lifetime(); carriersSince.Unix() != 50 || carriers["tcp-443"].IngressBytes != 11 {
		t.Fatalf("carriers = %+v since %v", carriers, carriersSince)
	}
}

// Totals counted while the saved file could not be read are added to it.
func TestExtenderBytesTallyMergesServicesOfAnUnreadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), extenderBytesTallyFileName)
	saved := `{"since_unix":50,"carriers":{},"services_since_unix":60,"services":{"feed":{"ingress_bytes":1,"egress_bytes":2}}}`
	if err := os.WriteFile(path, []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	tally := newExtenderBytesTally(path)
	tally.unread = true
	tally.ObserveServices(map[string]extender.ExtenderByteCount{"feed": {IngressBytes: 10, EgressBytes: 20}})
	if err := tally.Save(); err != nil {
		t.Fatal(err)
	}
	since, services := tally.ServicesLifetime()
	if since.Unix() != 60 || services["feed"] != (extenderBytesLifetime{IngressBytes: 11, EgressBytes: 22}) {
		t.Fatalf("services = %+v since %v", services, since)
	}
}

func TestExtenderTrafficLogLine(t *testing.T) {
	var state extenderTrafficLogState
	start := time.Unix(1000, 0)
	totals := map[string]extenderBytesLifetime{"forward": {IngressBytes: 100, EgressBytes: 100}}
	if line := state.line(start, totals); line != "" {
		t.Fatalf("first sample logged %q", line)
	}
	next := map[string]extenderBytesLifetime{
		"forward": {IngressBytes: 1100, EgressBytes: 1100},
		"gossip":  {IngressBytes: 500},
	}
	if line := state.line(start.Add(14*time.Minute), next); line != "" {
		t.Fatalf("logged early: %q", line)
	}
	line := state.line(start.Add(15*time.Minute), next)
	for _, want := range []string{"last 15m0s", "relayed " + formatBytes(2000), "gossip " + formatBytes(500), "total " + formatBytes(2500)} {
		if !strings.Contains(line, want) {
			t.Fatalf("%q lacks %q", line, want)
		}
	}
	if line := state.line(start.Add(30*time.Minute), next); line != "" {
		t.Fatalf("idle period logged %q", line)
	}
}

// The service bytes ride on the extender scrape beside the relayed carrier
// series.
func TestExtenderMetricsIncludeServiceBytes(t *testing.T) {
	withExtenderSeam(t, func() *providerExtenderObservation {
		return &providerExtenderObservation{Known: true, Enabled: true, Listening: true}
	})
	out := minerExtraMetrics()
	for _, want := range []string{
		"# HELP urnet_extender_service_bytes_total",
		"# TYPE urnet_extender_service_bytes_total counter",
		`urnet_extender_service_bytes_total{service="forward",carrier="tcp-443",direction="in"}`,
		`urnet_extender_service_bytes_total{service="other",carrier="outbound",direction="out"}`,
		"# TYPE urnet_extender_all_bytes_total counter",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape is missing %q", want)
		}
	}
}
