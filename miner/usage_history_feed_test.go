package miner

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// usageFeedFixture drives the real health snapshot writer against a temporary
// home, a fresh bandwidth registry and a fresh usage accumulator. Each snapshot
// is one hour after the previous one, so each one appends a history row.
type usageFeedFixture struct {
	t        *testing.T
	registry *bandwidth.ProxyRegistry
	at       time.Time
}

func newUsageFeedFixture(t *testing.T) *usageFeedFixture {
	t.Helper()
	withTempHome(t)
	resetProxyHealthReportStateForTest()
	resetProxyEarnBandwidthForTest()
	usageHistoryMu.Lock()
	oldHour, oldTracker := usageHistoryLastHour, usageHistoryAccumulator
	usageHistoryLastHour, usageHistoryAccumulator = 0, usageHistoryTracker{}
	usageHistoryMu.Unlock()
	savedStore := metricsCounters
	metricsCounters = newUsageFeedStore("")
	t.Cleanup(func() { metricsCounters = savedStore })
	registry := bandwidth.NewRegistry()
	resetControlRuntimeForTest()
	controlRuntime.setBandwidthRegistry(registry)
	// Start from zero whatever the process-wide counter store holds.
	registry.SetSeed(nil)
	t.Cleanup(func() {
		resetControlRuntimeForTest()
		resetProxyEarnBandwidthForTest()
		usageHistoryMu.Lock()
		usageHistoryLastHour, usageHistoryAccumulator = oldHour, oldTracker
		usageHistoryMu.Unlock()
	})
	return &usageFeedFixture{t: t, registry: registry, at: time.Unix(1700000400, 0)}
}

// start does what a proxy slot does when it starts: it takes the identity's
// counter from the run's registry and publishes it.
func (self *usageFeedFixture) start(address string) *bandwidth.ProxyBandwidth {
	self.t.Helper()
	bw := self.registry.Register(proxyIdentityBandwidthIndex(&connect.ProxySettings{Address: address}))
	publishProxyEarnBandwidth(address, bw)
	return bw
}

// snapshot writes proxy.state with the given entry ids, takes one health
// snapshot and returns the newest history row.
func (self *usageFeedFixture) snapshot(ids map[string]int) usageFeedRow {
	self.t.Helper()
	proxies := map[string]ProxyEntry{}
	for address, id := range ids {
		proxies[address] = ProxyEntry{ID: id}
	}
	if err := writeProxyState(&ProxyState{Proxies: proxies}); err != nil {
		self.t.Fatal(err)
	}
	self.at = self.at.Add(time.Hour)
	if !writeProxyHealthSnapshot(self.at) {
		self.t.Fatal("health snapshot not written")
	}
	dir, ok := proxyHealthDir()
	if !ok {
		self.t.Fatal("no health directory")
	}
	data, err := os.ReadFile(usageHistoryPath(dir))
	if err != nil {
		self.t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	var row usageFeedRow
	if err := json.Unmarshal(lines[len(lines)-1], &row); err != nil {
		self.t.Fatal(err)
	}
	return row
}

type usageFeedRow struct {
	RX               uint64 `json:"rx"`
	TX               uint64 `json:"tx"`
	BillableRX       uint64 `json:"billable_rx"`
	BillableTX       uint64 `json:"billable_tx"`
	DirectRX         uint64 `json:"direct_rx"`
	DirectTX         uint64 `json:"direct_tx"`
	DirectBillableRX uint64 `json:"direct_billable_rx"`
	DirectBillableTX uint64 `json:"direct_billable_tx"`
}

// A removed proxy leaves proxy.state, so it comes back under a new entry id.
// Its counter is the one it had before and must not be counted again.
func TestUsageHistoryReturningProxyIsNotCountedAgain(t *testing.T) {
	fixture := newUsageFeedFixture(t)
	const address = "203.0.113.20:1080"
	bw := fixture.start(address)
	bw.TotalRx.Store(1000)
	fixture.snapshot(map[string]int{address: 1})

	for id := 2; id < 5; id++ {
		unpublishProxyEarnBandwidth(address, bw)
		fixture.snapshot(nil)
		bw = fixture.start(address)
		bw.TotalRx.Add(10)
		fixture.snapshot(map[string]int{address: id})
	}

	if row := fixture.snapshot(map[string]int{address: 4}); row.RX != 1030 {
		t.Fatalf("rx = %d, want 1030", row.RX)
	}
	usageHistoryMu.Lock()
	defer usageHistoryMu.Unlock()
	if n := len(usageHistoryAccumulator.previous); n != 1 {
		t.Fatalf("one identity keeps %d baselines, want 1", n)
	}
}

// Bytes counted after the last snapshot of a proxy that then leaves are kept.
func TestUsageHistoryKeepsBytesOfADepartedProxy(t *testing.T) {
	fixture := newUsageFeedFixture(t)
	const address = "203.0.113.21:1080"
	bw := fixture.start(address)
	bw.TotalTx.Store(1000)
	fixture.snapshot(map[string]int{address: 1})
	bw.TotalTx.Add(200)
	unpublishProxyEarnBandwidth(address, bw)

	if row := fixture.snapshot(nil); row.TX != 1200 {
		t.Fatalf("tx = %d, want 1200", row.TX)
	}
}

// A counter seeded from the persisted store starts with a previous process's
// totals. History counts the traffic of this process only, so a restart does
// not report those totals a second time.
func TestUsageHistoryExcludesSeededTotals(t *testing.T) {
	fixture := newUsageFeedFixture(t)
	fixture.registry.SetSeed(func(int) bandwidth.ProxySeed {
		return bandwidth.ProxySeed{TotalRx: 5000, TotalTx: 6000, BillableRx: 3000, BillableTx: 4000}
	})
	const address = "203.0.113.22:1080"
	// The first row of a new process, before the slot starts.
	fixture.snapshot(map[string]int{address: 1})
	bw := fixture.start(address)
	bw.TotalRx.Add(100)
	bw.TotalTx.Add(200)
	bw.BillableRx.Add(30)
	bw.BillableTx.Add(40)

	row := fixture.snapshot(map[string]int{address: 1})
	if want := (usageFeedRow{RX: 100, TX: 200, BillableRX: 30, BillableTX: 40}); row != want {
		t.Fatalf("row = %+v, want %+v", row, want)
	}
}

// The direct slot publishes no proxy counter, but its traffic is traffic.
func TestUsageHistoryRecordsDirectTraffic(t *testing.T) {
	fixture := newUsageFeedFixture(t)
	bw := fixture.registry.Register(0)
	bw.TotalRx.Store(300)
	bw.TotalTx.Store(400)
	bw.BillableRx.Store(10)
	bw.BillableTx.Store(20)

	row := fixture.snapshot(nil)
	want := usageFeedRow{
		RX: 300, TX: 400, BillableRX: 10, BillableTX: 20,
		DirectRX: 300, DirectTX: 400, DirectBillableRX: 10, DirectBillableTX: 20,
	}
	if row != want {
		t.Fatalf("row = %+v, want %+v", row, want)
	}
}

// newUsageFeedStore is a counter store that leaves the process-wide control
// counters alone.
func newUsageFeedStore(path string) *metricsCounterStore {
	store := newMetricsCounterStore(path)
	store.addControl = nil
	return store
}

// restart ends this process the way a shutdown does, with a last store write,
// and starts the next one in the same state directory.
func (self *usageFeedFixture) restart(path string) {
	self.t.Helper()
	if err := metricsCounters.flush(); err != nil {
		self.t.Fatal(err)
	}
	self.boot(path)
}

// boot starts a process: a new store restored before a new registry, and an
// empty usage accumulator.
func (self *usageFeedFixture) boot(path string) {
	self.t.Helper()
	resetControlRuntimeForTest()
	resetProxyEarnBandwidthForTest()
	usageHistoryMu.Lock()
	usageHistoryLastHour, usageHistoryAccumulator = 0, usageHistoryTracker{}
	usageHistoryMu.Unlock()
	metricsCounters = newUsageFeedStore(path)
	if err := metricsCounters.restore(); err != nil {
		self.t.Fatal(err)
	}
	self.registry = bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(self.registry)
}

// After a restart the rows continue from the saved totals, including the direct
// slot and a proxy that had left, and none of them is counted a second time
// when its slot starts again.
func TestUsageHistoryRestartCarriesSavedTotals(t *testing.T) {
	fixture := newUsageFeedFixture(t)
	path := filepath.Join(t.TempDir(), metricsCounterStoreName)
	fixture.boot(path)
	const kept, departed = "203.0.113.30:1080", "203.0.113.31:1080"
	add := func(bw *bandwidth.ProxyBandwidth, n uint64) {
		bw.TotalRx.Add(n)
		bw.TotalTx.Add(2 * n)
		bw.BillableRx.Add(3 * n)
		bw.BillableTx.Add(4 * n)
	}
	add(fixture.registry.Register(0), 100)
	add(fixture.start(kept), 1000)
	gone := fixture.start(departed)
	add(gone, 10)
	unpublishProxyEarnBandwidth(departed, gone)
	want := usageFeedRow{
		RX: 1110, TX: 2220, BillableRX: 3330, BillableTX: 4440,
		DirectRX: 100, DirectTX: 200, DirectBillableRX: 300, DirectBillableTX: 400,
	}
	check := func(step string) {
		t.Helper()
		if row := fixture.snapshot(map[string]int{kept: 1}); row != want {
			t.Fatalf("%s: row = %+v, want %+v", step, row, want)
		}
	}
	check("first process")

	fixture.restart(path)
	check("before any slot started")
	direct := fixture.registry.Register(0)
	keptBw := fixture.start(kept)
	goneBw := fixture.start(departed)
	check("slots started")

	add(direct, 1)
	add(keptBw, 2)
	add(goneBw, 3)
	want = usageFeedRow{
		RX: 1116, TX: 2232, BillableRX: 3348, BillableTX: 4464,
		DirectRX: 101, DirectTX: 202, DirectBillableRX: 303, DirectBillableTX: 404,
	}
	check("new traffic")

	fixture.restart(path)
	check("second restart")
}

// Totals the store pruned into its retired sum are saved totals too.
func TestUsageHistoryRestartCarriesPrunedTotals(t *testing.T) {
	fixture := newUsageFeedFixture(t)
	path := filepath.Join(t.TempDir(), metricsCounterStoreName)
	data, err := json.Marshal(minerMetricsCountersFile{
		Version:        metricsCounterStoreVersion,
		Proxies:        map[int]minerMetricsProxyCounters{7: {TotalRx: 5}},
		Retired:        minerMetricsByteTotals{TotalRx: 20, BillableTx: 30},
		RetiredByProxy: map[int]minerMetricsProxyCounters{0: {TotalRx: 8}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.boot(path)

	want := usageFeedRow{RX: 25, BillableTX: 30, DirectRX: 8}
	if row := fixture.snapshot(nil); row != want {
		t.Fatalf("row = %+v, want %+v", row, want)
	}
}

// A HotSwap candidate has not restored the saved totals yet. A row written then
// would be lower than the next one, and the reader would count the difference
// as new traffic.
func TestUsageHistoryCandidateWritesNoRow(t *testing.T) {
	fixture := newUsageFeedFixture(t)
	metricsHandoffPending.Store(true)
	t.Cleanup(func() { metricsHandoffPending.Store(false) })
	fixture.registry.Register(0).TotalRx.Store(5)

	if !writeProxyHealthSnapshot(fixture.at) {
		t.Fatal("health snapshot not written")
	}
	dir, ok := proxyHealthDir()
	if !ok {
		t.Fatal("no health directory")
	}
	if _, err := os.Stat(usageHistoryPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("a candidate wrote usage history: %v", err)
	}
}
