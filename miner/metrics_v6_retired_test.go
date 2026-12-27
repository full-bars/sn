package miner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// metrics_v6_retired_test.go covers the lifetime of the IPv6 traffic totals
// across a proxy leaving the live registry: the base byte totals carry a
// departed proxy through the persisted counter store, so the IPv6 share has to
// be carried the same way or the scrape steps down and the IPv4 remainder
// (base minus IPv6) over-reports.

// trafficV6 is the four IPv6 sums one traffic read publishes.
type trafficV6 struct {
	billableRx, billableTx, totalRx, totalTx uint64
}

func readTrafficV6() trafficV6 {
	r := controlRuntime.trafficReading()
	return trafficV6{
		billableRx: r.BillableRxV6,
		billableTx: r.BillableTxV6,
		totalRx:    r.TotalRxV6,
		totalTx:    r.TotalTxV6,
	}
}

// storeIPv6 sets one registry entry's base and IPv6 counters together, the way
// a first IPv6 byte moves both.
func storeIPv6(bw *bandwidth.ProxyBandwidth, totalRx, totalRxV6, billableRx, billableRxV6, totalTx, totalTxV6, billableTx, billableTxV6 uint64) {
	bw.TotalRx.Store(totalRx)
	bw.TotalRxV6.Store(totalRxV6)
	bw.BillableRx.Store(billableRx)
	bw.BillableRxV6.Store(billableRxV6)
	bw.TotalTx.Store(totalTx)
	bw.TotalTxV6.Store(totalTxV6)
	bw.BillableTx.Store(billableTx)
	bw.BillableTxV6.Store(billableTxV6)
}

// A proxy that leaves the registry keeps its IPv6 bytes: the four exported
// totals never step down, so Prometheus does not read the departure as a
// counter reset and the IPv4 remainder stays inside the base total.
func TestRetiredProxyKeepsTheIPv6TrafficTotals(t *testing.T) {
	withTempHome(t)
	swapMetricsCounterStore(t, filepath.Join(t.TempDir(), "counters.json"))
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)

	registry := bandwidth.NewRegistry()
	retired := registry.Register(11)
	storeIPv6(retired, 3_000, 300, 1_000, 100, 4_000, 400, 2_000, 200)
	survivor := registry.Register(22)
	storeIPv6(survivor, 30, 3, 10, 1, 40, 4, 20, 2)
	controlRuntime.setBandwidthRegistry(registry)
	// Persist both entries, so the replacement registry below seeds the
	// survivor from the counter store exactly as a restarted run's does.
	if err := metricsCounters.flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	before := readTrafficV6()
	if want := (trafficV6{101, 202, 303, 404}); before != want {
		t.Fatalf("IPv6 totals before the retirement = %+v, want %+v", before, want)
	}

	// One proxy is retired: the run publishes a registry that carries only the
	// survivor, which re-registers with its seeded base totals and fresh IPv6
	// counters.
	replacement := bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(replacement)
	survivingNext := replacement.Register(22)

	after := readTrafficV6()
	if after.billableRx < before.billableRx || after.billableTx < before.billableTx ||
		after.totalRx < before.totalRx || after.totalTx < before.totalTx {
		t.Fatalf("IPv6 totals dropped when a proxy left: before %+v, after %+v", before, after)
	}
	if after != before {
		t.Fatalf("IPv6 totals after the retirement = %+v, want the same %+v", after, before)
	}
	// The base totals are untouched by the retirement: the departed proxy's
	// bytes continue through the counter store.
	r := controlRuntime.trafficReading()
	if r.TotalRx != 3_030 || r.BillableRx != 1_010 {
		t.Fatalf("base totals after the retirement = total %d billable %d, want 3030/1010", r.TotalRx, r.BillableRx)
	}

	// New IPv6 traffic on the surviving record counts from zero on top of the
	// retired bytes: the total grows by exactly the new bytes.
	survivingNext.TotalRxV6.Add(5)
	grown := readTrafficV6()
	if grown.totalRx != before.totalRx+5 {
		t.Fatalf("total IPv6 rx after 5 new bytes = %d, want %d", grown.totalRx, before.totalRx+5)
	}
	if grown.billableRx != before.billableRx || grown.totalTx != before.totalTx {
		t.Fatalf("unmoved IPv6 totals changed: %+v", grown)
	}

	var b strings.Builder
	writeTrafficMetrics(&b)
	out := b.String()
	for _, want := range []string{
		`urnet_traffic_v6_bytes_total{kind="billable",direction="in"} 101`,
		`urnet_traffic_v6_bytes_total{kind="billable",direction="out"} 202`,
		`urnet_traffic_v6_bytes_total{kind="total",direction="in"} 308`,
		`urnet_traffic_v6_bytes_total{kind="total",direction="out"} 404`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("metrics text is missing %q:\n%s", want, out)
		}
	}
}

// A registry published again keeps its IPv6 bytes counted once: the same
// record live again contributes its live counters, not the retired figure too.
func TestRepublishedRegistryKeepsItsIPv6BytesCountedOnce(t *testing.T) {
	withTempHome(t)
	swapMetricsCounterStore(t, filepath.Join(t.TempDir(), "counters.json"))
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)

	registry := bandwidth.NewRegistry()
	record := registry.Register(5)
	storeIPv6(record, 1_000, 100, 500, 50, 1_000, 100, 500, 50)
	controlRuntime.setBandwidthRegistry(registry)
	if got := readTrafficV6(); got.totalRx != 100 {
		t.Fatalf("total IPv6 rx live = %d, want 100", got.totalRx)
	}

	// The run publishes a registry that does not carry the record, then
	// publishes the first one again with the same record in it.
	controlRuntime.setBandwidthRegistry(bandwidth.NewRegistry())
	if got := readTrafficV6(); got.totalRx != 100 {
		t.Fatalf("total IPv6 rx after the retirement = %d, want 100", got.totalRx)
	}
	controlRuntime.setBandwidthRegistry(registry)
	if got := readTrafficV6(); got.totalRx != 100 {
		t.Fatalf("total IPv6 rx with the record published again = %d, want 100 counted once", got.totalRx)
	}

	// The record keeps counting, and its next retirement carries the growth.
	record.TotalRxV6.Add(20)
	if got := readTrafficV6(); got.totalRx != 120 {
		t.Fatalf("total IPv6 rx after 20 new bytes = %d, want 120", got.totalRx)
	}
	controlRuntime.setBandwidthRegistry(bandwidth.NewRegistry())
	if got := readTrafficV6(); got.totalRx != 120 {
		t.Fatalf("total IPv6 rx after the second retirement = %d, want 120", got.totalRx)
	}
}

// Two records that retire at the same registry index each keep their IPv6
// bytes. The index is reused by the record that replaces a departed proxy, so
// keying the retirement figure by index alone dropped the first record's bytes
// when the second one retired.
func TestRetiredRecordsAtOneIndexKeepTheirIPv6Bytes(t *testing.T) {
	withTempHome(t)
	swapMetricsCounterStore(t, filepath.Join(t.TempDir(), "counters.json"))
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)

	// Record A counts its IPv6 bytes and then leaves the registry: index 11
	// retires with A's figure.
	first := bandwidth.NewRegistry()
	a := first.Register(11)
	storeIPv6(a, 1_000, 100, 500, 60, 2_000, 40, 900, 30)
	controlRuntime.setBandwidthRegistry(first)
	if err := metricsCounters.flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	controlRuntime.setBandwidthRegistry(bandwidth.NewRegistry())
	retired := readTrafficV6()
	if want := (trafficV6{60, 30, 100, 40}); retired != want {
		t.Fatalf("IPv6 totals after A retired = %+v, want %+v", retired, want)
	}

	// A replacement record B registers at the same index and counts more.
	second := bandwidth.NewRegistry()
	b := second.Register(11)
	storeIPv6(b, 200, 20, 100, 12, 60, 6, 40, 4)
	controlRuntime.setBandwidthRegistry(second)
	live := readTrafficV6()
	if want := (trafficV6{72, 34, 120, 46}); live != want {
		t.Fatalf("IPv6 totals with B live = %+v, want A's figure plus B's = %+v", live, want)
	}

	// B retires too. A's bytes must stay counted: the total is A's figure
	// plus B's, not B's alone.
	controlRuntime.setBandwidthRegistry(bandwidth.NewRegistry())
	after := readTrafficV6()
	if after != live {
		t.Fatalf("IPv6 totals after B retired = %+v, want the reading while B was live %+v", after, live)
	}
	if after.totalRx != 120 || after.billableRx != 72 {
		t.Fatalf("A's retired IPv6 bytes were dropped: total rx %d billable rx %d, want 120/72", after.totalRx, after.billableRx)
	}
}

// The process-wide IPv6 series keep the provider lifetime rule: they start at
// zero on every start. The store keeps the IPv6 part of each proxy's totals, so
// a restart resumes them on the proxy and still begins the series again.
func TestIPv6TrafficTotalsStartAtZeroOnAProviderRestart(t *testing.T) {
	withTempHome(t)
	path := filepath.Join(t.TempDir(), "counters.json")
	swapMetricsCounterStore(t, path)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)

	registry := bandwidth.NewRegistry()
	bw := registry.Register(7)
	storeIPv6(bw, 2_000, 400, 500, 100, 4_000, 600, 800, 150)
	controlRuntime.setBandwidthRegistry(registry)
	if err := metricsCounters.flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if got := readTrafficV6(); got.totalRx != 400 || got.billableRx != 100 {
		t.Fatalf("IPv6 totals before the restart = %+v, want 400/100", got)
	}

	// The proxy leaves before the process ends.
	controlRuntime.setBandwidthRegistry(bandwidth.NewRegistry())
	if got := readTrafficV6(); got.totalRx != 400 {
		t.Fatalf("IPv6 total after the retirement = %d, want 400", got.totalRx)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	if !strings.Contains(string(raw), `"total_rx_v6": 400`) {
		t.Fatalf("the counter store lost the proxy's IPv6 total:\n%s", raw)
	}

	// Restart: a fresh store restores the base totals and the IPv6 share
	// starts over at zero, because the new process has counted no IPv6 yet.
	restarted := swapMetricsCounterStore(t, path)
	if err := restarted.restore(); err != nil {
		t.Fatalf("restore: %v", err)
	}
	resetControlRuntimeForTest()
	controlRuntime.setBandwidthRegistry(bandwidth.NewRegistry())

	got := readTrafficV6()
	if got != (trafficV6{}) {
		t.Fatalf("a restarted provider started IPv6 at %+v, want zero on all four", got)
	}
	r := controlRuntime.trafficReading()
	if r.TotalRx != 2_000 || r.BillableRx != 500 {
		t.Fatalf("the restarted provider resumed base totals %d/%d, want 2000/500", r.TotalRx, r.BillableRx)
	}

	// The proxy returns with its IPv6 totals, and the series stay at zero.
	registry = bandwidth.NewRegistry()
	registry.SetSeed(metricsCounterProxySeedFunc)
	back := registry.Register(7)
	controlRuntime.setBandwidthRegistry(registry)
	if lanes := back.TrafficLanes(); lanes.TotalRxV6 != 400 || lanes.BillableRxV6 != 100 {
		t.Fatalf("the returning proxy resumed IPv6 at %+v, want 400/100", lanes)
	}
	if got := readTrafficV6(); got != (trafficV6{}) {
		t.Fatalf("restored IPv6 bytes counted as this process: %+v", got)
	}
}
