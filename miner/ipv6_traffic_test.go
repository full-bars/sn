package miner

import (
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// The IPv6 part of a proxy's totals is saved with them and restored into the
// record, and stays out of the figures that count only this process.
func TestProxyIPv6TotalsSurviveARestart(t *testing.T) {
	h := newTestMetricsCounterStore(t)
	h.setProxy(3, minerMetricsProxyCounters{TotalRx: 100, TotalRxV6: 40, BillableTx: 30, BillableTxV6: 20})
	if err := h.store.flush(); err != nil {
		t.Fatal(err)
	}
	if got := h.readFile(t).Proxies[3]; got.TotalRxV6 != 40 || got.BillableTxV6 != 20 {
		t.Fatalf("stored: %+v", got)
	}

	next := newMetricsCounterStore(h.path)
	if err := next.restore(); err != nil {
		t.Fatal(err)
	}
	registry := bandwidth.NewRegistry()
	registry.SetSeed(func(index int) bandwidth.ProxySeed {
		c, _ := next.proxySeed(index)
		return bandwidth.ProxySeed{TotalRx: c.TotalRx, BillableTx: c.BillableTx, TotalRxV6: c.TotalRxV6, BillableTxV6: c.BillableTxV6}
	})
	bw := registry.Register(3)
	if got := bw.TrafficLanes(); got.TotalRxV6 != 40 || got.BillableTxV6 != 20 {
		t.Fatalf("restored: %+v", got)
	}
	for _, got := range []bandwidth.TrafficLanes{bw.LocalTrafficLanes(), bw.ReportLanes()} {
		if got.TotalRxV6 != 0 || got.BillableTxV6 != 0 {
			t.Fatalf("restored bytes count as this process: %+v", got)
		}
	}
}

func TestCatchUpAddsIPv6AsInherited(t *testing.T) {
	bw := &bandwidth.ProxyBandwidth{}
	bw.TotalRx.Store(5)
	bw.TotalRxV6.Store(5)
	addCounterDelta(bw, minerMetricsProxyCounters{TotalRx: 105, TotalRxV6: 60}, minerMetricsProxyCounters{})
	if got := bw.TrafficLanes(); got.TotalRx != 110 || got.TotalRxV6 != 65 {
		t.Fatalf("cumulative: %+v", got)
	}
	if got := bw.LocalTrafficLanes(); got.TotalRx != 5 || got.TotalRxV6 != 5 {
		t.Fatalf("local: %+v", got)
	}
}

// Clients' IPv6 dial counts are saved once, however often the store is flushed,
// and are added back at the next start.
func TestClientIPv6CountsSurviveARestart(t *testing.T) {
	h := newTestMetricsCounterStore(t)
	const key = "client_ipv6.capable.ok"
	snapshot := h.store.snapshot
	live := uint64(3)
	h.store.snapshot = func() minerMetricsCounterSnapshot {
		s := snapshot()
		s.ClientIpv6 = map[string]uint64{key: live}
		return s
	}
	for _, n := range []uint64{3, 3, 5} {
		live = n
		h.advance(time.Minute)
		if err := h.store.flush(); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.readFile(t).ClientIpv6[key]; got != 5 {
		t.Fatalf("stored %d, want 5", got)
	}
	next := newMetricsCounterStore(h.path)
	restored := map[string]uint64{}
	next.addClientIpv6 = func(vals map[string]uint64, raise bool) {
		for k, v := range vals {
			restored[k] += v
		}
	}
	if err := next.restore(); err != nil {
		t.Fatal(err)
	}
	if restored[key] != 5 {
		t.Fatalf("restored %v", restored)
	}
}

func TestTrafficStateFileListsIPv6PerProxy(t *testing.T) {
	row := &proxyBandwidth{}
	row.BillableTx.Store(4096)
	row.BillableTxV6.Store(2048)
	out := formatTrafficStateFile(proxyHealthReport{
		Bandwidth: map[string]*proxyBandwidth{"proxy[7] (192.0.2.7:1080)": row},
	}, time.Unix(0, 0))
	for _, line := range strings.Split(out, "\n") {
		parts := strings.Split(line, "|")
		if len(parts) < 10 || !strings.Contains(line, "proxy[7]") {
			continue
		}
		if want := formatBytes(2048) + " / " + formatBytes(0); strings.TrimSpace(parts[7]) != want {
			t.Fatalf("IPv6 billable column in %q, want %q", line, want)
		}
		return
	}
	t.Fatalf("no row for the proxy in:\n%s", out)
}
