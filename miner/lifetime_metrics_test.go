package miner

import (
	"errors"
	"math"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// withLifetimeStore points the process-wide lifetime store at one in-memory
// instance for the duration of a test.
func withLifetimeStore(t *testing.T) *lifetimeMetrics {
	t.Helper()
	prev := lifetimeStore
	store := loadLifetimeMetrics("")
	lifetimeStore = store
	t.Cleanup(func() { lifetimeStore = prev })
	return store
}

// The totals survive a restart, and the recorded start comes back exact.
func TestLifetimeStorePersistsAcrossRestart(t *testing.T) {
	withTempHome(t)
	path := lifetimeMetricsPath()
	if path == "" {
		t.Fatal("lifetimeMetricsPath must resolve inside the state directory")
	}
	store := loadLifetimeMetrics(path)
	store.Add(3, 5, 7, 11, 2, 1, 1024)
	store.Flush()

	reloaded := loadLifetimeMetrics(path)
	reloaded.initialize()
	pqe, clas, up, deny, rec, lost, bill := reloaded.Snapshot()
	if pqe != 3 || clas != 5 || up != 7 || deny != 11 || rec != 2 || lost != 1 || bill != 1024 {
		t.Fatalf("reloaded totals = %d %d %d %d %d %d %d", pqe, clas, up, deny, rec, lost, bill)
	}
	since, approx := reloaded.Started()
	if since.IsZero() {
		t.Fatal("the start must survive a restart")
	}
	if approx {
		t.Fatal("a store that recorded its start must not report an approximate one")
	}
}

// A store written before the start field existed keeps its totals but has no
// recorded start: the start is pinned and marked approximate, and written back
// even if no counter ever moves, so restarts stop re-pinning a later date.
func TestLifetimeLegacyStoreWithoutStartIsApproximateAndPinned(t *testing.T) {
	withTempHome(t)
	path := lifetimeMetricsPath()
	if err := os.WriteFile(path, []byte(`{"pqe_opens":9,"saved_at":"2026-01-01T00:00:00Z"}`), 0600); err != nil {
		t.Fatal(err)
	}
	store := loadLifetimeMetrics(path)
	pinnedSince, approx := store.Started()
	if pinnedSince.IsZero() || !approx {
		t.Fatalf("a store with no recorded start must report a nonzero approximate start, got %v approx=%v", pinnedSince, approx)
	}
	if !store.MaybeFlush(time.Now()) {
		t.Fatal("the pinned start must be persisted on the first flush")
	}
	// Remove the legacy fixture so reload can only satisfy the assertion from bbolt.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	again := loadLifetimeMetrics(path)
	again.initialize()
	since, approx := again.Started()
	if !approx || !since.Equal(pinnedSince) {
		t.Fatalf("reloaded start = %v approx=%v, want %v approx=true", since, approx, pinnedSince)
	}
}

// A zero add is a no-op: no dirty flag, no file rewrite on an idle node.
func TestLifetimeZeroAddDoesNotRewriteTheStore(t *testing.T) {
	withTempHome(t)
	path := lifetimeMetricsPath()
	store := loadLifetimeMetrics(path)
	store.Add(0, 0, 0, 0, 0, 0, 0)
	if store.MaybeFlush(time.Now().Add(time.Hour)) {
		t.Fatal("a zero add must not mark the store dirty")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a zero add must not create the file, stat err = %v", err)
	}
}

func TestLifetimeMaybeFlushThrottles(t *testing.T) {
	withTempHome(t)
	path := lifetimeMetricsPath()
	store := loadLifetimeMetrics(path)
	now := time.Now()
	store.Add(1, 0, 0, 0, 0, 0, 0)
	if !store.MaybeFlush(now.Add(10 * time.Minute)) {
		t.Fatal("the first flush must write")
	}
	store.Add(1, 0, 0, 0, 0, 0, 0)
	if store.MaybeFlush(now.Add(11 * time.Minute)) {
		t.Fatal("a flush inside the throttle window must wait")
	}
	if !store.MaybeFlush(now.Add(16 * time.Minute)) {
		t.Fatal("the flush must write once the throttle window passes")
	}
}

// The scrape carries the persisted totals and the two start gauges. There is no
// denied series: the miner has no denial source, so the store's denied slot is
// never incremented and never published -- a constant 0 would read as "nothing
// was refused" rather than "not measured".
func TestLifetimeMetricsExposeTotalsAndStartGauges(t *testing.T) {
	store := withLifetimeStore(t)
	store.Add(1, 2, 3, 4, 5, 6, 7)
	out := minerExtraMetrics()
	for _, want := range []string{
		`urnet_lifetime_sessions_total{encryption="pqe"} 1`,
		`urnet_lifetime_sessions_total{encryption="classical"} 2`,
		`urnet_lifetime_contracts_total{result="acquired"} 3`,
		`urnet_lifetime_proxies_total{event="recovered"} 5`,
		`urnet_lifetime_proxies_total{event="lost"} 6`,
		`urnet_lifetime_billable_bytes_total 7`,
		`urnet_lifetime_start_timestamp_seconds `,
		`urnet_lifetime_start_approximate 0`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("scrape is missing %q", want)
		}
	}
	if strings.Contains(out, `urnet_lifetime_contracts_total{result="denied"}`) {
		t.Fatalf("the denied label was published with no denial source:\n%s", out)
	}
}

// The health report carries process totals, so the store is fed what each
// report adds to them.
func TestHealthTransitionsFeedTheLifetimeStore(t *testing.T) {
	store := withLifetimeStore(t)
	lifetimeFedRecovery.recovered, lifetimeFedRecovery.lost = 0, 0
	t.Cleanup(func() { lifetimeFedRecovery.recovered, lifetimeFedRecovery.lost = 0, 0 })

	noteHealthReportForLifetime(proxyHealthReport{LifetimeRecovered: 2, LifetimeLost: 3})
	noteHealthReportForLifetime(proxyHealthReport{LifetimeRecovered: 5, LifetimeLost: 3})
	_, _, _, _, recovered, lost, _ := store.Snapshot()
	if recovered != 5 || lost != 3 {
		t.Fatalf("recovered=%d lost=%d, want 5 and 3", recovered, lost)
	}
}

// Billable bytes are counted per identity against a baseline, so a proxy that
// joins with existing counters does not add its whole history, a departing
// proxy's baseline survives a short absence, and a counter reset adds nothing.
func TestLifetimeBillableDeltasPerIdentity(t *testing.T) {
	flip := newLifetimeBillableFlip()
	now := time.Now()
	a := &bandwidth.ProxyBandwidth{}
	bw := map[string]*bandwidth.ProxyBandwidth{"a": a}

	if got := flip.fold(bw, now); got != 0 {
		t.Fatalf("the first sighting is a baseline, got %d", got)
	}
	a.BillableRx.Store(100)
	a.BillableTx.Store(50)
	if got := flip.fold(bw, now.Add(time.Minute)); got != 150 {
		t.Fatalf("increment = %d, want 150", got)
	}

	b := &bandwidth.ProxyBandwidth{}
	b.BillableRx.Store(1000)
	bw["b"] = b
	if got := flip.fold(bw, now.Add(2*time.Minute)); got != 0 {
		t.Fatalf("a joining identity's history must not count, got %d", got)
	}

	delete(bw, "a")
	flip.fold(bw, now.Add(3*time.Minute))
	bw["a"] = a
	a.BillableRx.Store(180)
	if got := flip.fold(bw, now.Add(4*time.Minute)); got != 80 {
		t.Fatalf("a returning identity must resume its baseline, got %d", got)
	}

	a.BillableRx.Store(10)
	if got := flip.fold(bw, now.Add(5*time.Minute)); got != 0 {
		t.Fatalf("a counter reset must add nothing, got %d", got)
	}
}

// resetLifetimeFoldState clears the process-wide fold state the collector keeps
// across restarts, so a test starts from a fresh process.
func resetLifetimeFoldState(t *testing.T) {
	t.Helper()
	prevCursor := lifetimeFoldCursor
	prevFlip := lifetimeBillableBaselines
	lifetimeFoldCursor = &lifetimeFoldCursorState{}
	lifetimeBillableBaselines = newLifetimeBillableFlip()
	t.Cleanup(func() {
		lifetimeFoldCursor = prevCursor
		lifetimeBillableBaselines = prevFlip
	})
}

// withLifetimeSeams installs the session and contract seams for a test.
func withLifetimeSeams(t *testing.T, sessions func() *seamSessions, contracts func() *seamContracts) {
	t.Helper()
	prevSessions, prevContracts := metricsSeamSessions, metricsSeamContracts
	metricsSeamSessions, metricsSeamContracts = sessions, contracts
	t.Cleanup(func() { metricsSeamSessions, metricsSeamContracts = prevSessions, prevContracts })
}

// A supervised restart of the collector must not fold the process counters a
// second time: the new run resumes from the high-water mark the last one left.
// A counter that really moved after the restart still folds, and only by its
// increase.
func TestLifetimeCollectorRestartDoesNotDoubleFold(t *testing.T) {
	withTempHome(t)
	store := withLifetimeStore(t)
	resetLifetimeFoldState(t)
	resetProxyEarnBandwidthForTest()
	t.Cleanup(resetProxyEarnBandwidthForTest)

	var pqe, clas, up atomic.Int64
	pqe.Store(10)
	clas.Store(4)
	up.Store(3)
	withLifetimeSeams(t,
		func() *seamSessions {
			return &seamSessions{PQELifetime: pqe.Load(), ClasLifetime: clas.Load()}
		},
		func() *seamContracts {
			return &seamContracts{Acquired: up.Load()}
		},
	)

	now := time.Now()
	newLifetimeCollector().tick(now)
	if a, b, c, d, _, _, _ := store.Snapshot(); a != 10 || b != 4 || c != 3 || d != 0 {
		t.Fatalf("first fold = %d %d %d %d, want 10 4 3 0", a, b, c, d)
	}

	// The restart: a new collector run against the same process counters.
	newLifetimeCollector().tick(now.Add(time.Minute))
	if a, b, c, d, _, _, _ := store.Snapshot(); a != 10 || b != 4 || c != 3 || d != 0 {
		t.Fatalf("restart re-folded the counters: %d %d %d %d, want 10 4 3 0", a, b, c, d)
	}

	// A genuine increase must still fold, and only the increase.
	pqe.Add(5)
	up.Add(2)
	newLifetimeCollector().tick(now.Add(2 * time.Minute))
	if a, b, c, d, _, _, _ := store.Snapshot(); a != 15 || b != 4 || c != 5 || d != 0 {
		t.Fatalf("after an increase = %d %d %d %d, want 15 4 5 0", a, b, c, d)
	}
}

// The billable baselines are per identity and belong to the process, not to one
// collector run: a restart must fold the traffic an identity carried across the
// restart instead of treating it as a first sighting (dropping it) or folding
// its whole history again.
func TestLifetimeCollectorRestartKeepsBillableBaselines(t *testing.T) {
	withTempHome(t)
	store := withLifetimeStore(t)
	resetLifetimeFoldState(t)
	resetProxyEarnBandwidthForTest()
	t.Cleanup(resetProxyEarnBandwidthForTest)

	bw := &bandwidth.ProxyBandwidth{}
	bw.BillableRx.Store(1000) // restored history is the registration seed
	publishProxyEarnBandwidth("203.0.113.7:1081", bw)

	now := time.Now()
	newLifetimeCollector().tick(now)
	if _, _, _, _, _, _, bill := store.Snapshot(); bill != 0 {
		t.Fatalf("the first sighting must be a baseline, folded %d", bill)
	}

	bw.BillableRx.Store(1500) // 500 bytes across the restart
	newLifetimeCollector().tick(now.Add(time.Minute))
	if _, _, _, _, _, _, bill := store.Snapshot(); bill != 500 {
		t.Fatalf("billable folded across the restart = %d, want 500", bill)
	}
}

// A metrics counter catch-up raises a live slot's counters with bytes another
// writer already stored. The baseline has to move with them, wherever it
// lives: on the live identity, on the tombstone a bouncing identity resumes
// from, or nowhere yet, where the next sighting is a baseline anyway.
func TestLifetimeBillableFlipAdvanceKeepsImportedBytesFromFolding(t *testing.T) {
	now := time.Date(2026, 12, 2, 21, 0, 0, 0, time.UTC)
	key := "203.0.113.20:1080"
	bw := &bandwidth.ProxyBandwidth{}
	bw.BillableRx.Store(100)
	bw.TotalTx.Store(300)
	live := map[string]*bandwidth.ProxyBandwidth{key: bw}
	f := newLifetimeBillableFlip()
	if b, m := f.foldTraffic(live, now); b != 0 || m != 0 {
		t.Fatalf("first sighting = %d/%d, want 0/0", b, m)
	}

	// An import raises the counters to 250/700 and the advance moves the
	// baseline with them, so only the 10/20 that arrives afterwards folds.
	bw.BillableRx.Add(150)
	bw.TotalTx.Add(400)
	if !f.advance(key, lifetimeTrafficBaseline{billableRx: 150, movedTx: 400}) {
		t.Fatal("advance missed the live baseline")
	}
	bw.BillableRx.Add(10)
	bw.TotalTx.Add(20)
	if b, m := f.foldTraffic(live, now.Add(time.Second)); b != 10 || m != 20 {
		t.Fatalf("fold after an import = %d/%d, want 10/20", b, m)
	}

	// The identity goes away and comes back with fresh counters, so its
	// baseline is the tombstone now; the import must move that one.
	f.foldTraffic(nil, now.Add(2*time.Second))
	if !f.advance(key, lifetimeTrafficBaseline{billableRx: 5, movedTx: 7}) {
		t.Fatal("advance missed the departed baseline")
	}
	back := &bandwidth.ProxyBandwidth{}
	back.BillableRx.Store(265) // 260 folded + 5 imported
	back.TotalTx.Store(727)    // 720 folded + 7 imported
	if b, m := f.foldTraffic(map[string]*bandwidth.ProxyBandwidth{key: back}, now.Add(3*time.Second)); b != 0 || m != 0 {
		t.Fatalf("a returning identity folded the imported bytes again: %d/%d", b, m)
	}

	// With no baseline anywhere the next sighting is a baseline and adds
	// nothing, so the advance has nothing to move and the import still folds
	// nothing.
	if f.advance("203.0.113.21:1080", lifetimeTrafficBaseline{billableRx: 9, movedTx: 9}) {
		t.Fatal("advance invented a baseline")
	}
	fresh := &bandwidth.ProxyBandwidth{}
	fresh.BillableRx.Store(9)
	fresh.TotalTx.Store(9)
	if b, m := f.foldTraffic(map[string]*bandwidth.ProxyBandwidth{"203.0.113.21:1080": fresh}, now.Add(4*time.Second)); b != 0 || m != 0 {
		t.Fatalf("a first sighting folded %d/%d, want 0/0", b, m)
	}
}

// Both billed and moved lifetime bytes persist across restart in bbolt, and
// direct-slot traffic (index 0) is folded alongside proxy slots without double-counting.
func TestLifetimeMovedBytesAndDirectSlotFold(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetProxyEarnBandwidthForTest()
	t.Cleanup(resetProxyEarnBandwidthForTest)

	reg := bandwidth.NewRegistry()
	directBw := reg.Register(0)
	proxyBw := reg.Register(42)
	proxyBw.BillableTx.Store(200) // restored seed, before publication
	proxyBw.TotalTx.Store(500)
	publishProxyEarnBandwidth("203.0.113.9:1080", proxyBw)

	controlRuntime.mu.Lock()
	prevReg := controlRuntime.registry
	controlRuntime.registry = reg
	controlRuntime.mu.Unlock()
	t.Cleanup(func() {
		controlRuntime.mu.Lock()
		controlRuntime.registry = prevReg
		controlRuntime.mu.Unlock()
	})

	now := time.Now()
	// First tick establishes baselines.
	directBw.BillableRx.Store(100)
	directBw.TotalRx.Store(300)
	proxyBw.BillableTx.Store(200)
	proxyBw.TotalTx.Store(500)
	newLifetimeCollector().tick(now)
	if bill, moved := lifetimeStore.TrafficTotals(); bill != 0 || moved != 0 {
		t.Fatalf("baseline tick must fold 0/0, got %d/%d", bill, moved)
	}

	// Second tick folds deltas from both direct and proxy slots.
	directBw.BillableRx.Store(160) // +60 billable
	directBw.TotalRx.Store(480)    // +180 moved
	proxyBw.BillableTx.Store(340)  // +140 billable
	proxyBw.TotalTx.Store(820)     // +320 moved
	newLifetimeCollector().tick(now.Add(10 * time.Second))
	lifetimeStore.Flush()

	bill, moved := lifetimeStore.TrafficTotals()
	if bill != 200 || moved != 500 {
		t.Fatalf("folded = %d/%d, want 200/500", bill, moved)
	}

	reloaded := loadLifetimeMetrics(lifetimeMetricsPath())
	reloaded.initialize()
	gotBill, gotMoved := reloaded.TrafficTotals()
	if gotBill != 200 || gotMoved != 500 {
		t.Fatalf("reloaded = %d/%d, want 200/500", gotBill, gotMoved)
	}
}

func TestLifetimePendingDeltasDoNotLeakIntoMigrationBase(t *testing.T) {
	t.Run("no_legacy_file", func(t *testing.T) {
		testExtenderState(t)
		lm := newProcessLifetimeMetrics()
		failOpen := true
		lm.openStore = func() (*providerStore, error) {
			if failOpen {
				return nil, errors.New("transient open error")
			}
			return openProviderStoreForProcess()
		}

		// Startup open fails, then traffic arrives before initialization retries.
		lm.initialize()
		lm.AddAll(2, 1, 3, 0, 1, 0, 100, 250)

		failOpen = false
		lm.Flush()

		pqe, clas, up, _, rec, _, bill := lm.Snapshot()
		_, moved := lm.TrafficTotals()
		if pqe != 2 || clas != 1 || up != 3 || rec != 1 || bill != 100 || moved != 250 {
			t.Fatalf("committed totals = pqe:%d clas:%d up:%d rec:%d bill:%d moved:%d, want 2/1/3/1/100/250",
				pqe, clas, up, rec, bill, moved)
		}

		reloaded := loadLifetimeMetrics(lifetimeMetricsPath())
		reloaded.initialize()
		rbill, rmoved := reloaded.TrafficTotals()
		if rbill != 100 || rmoved != 250 {
			t.Fatalf("reloaded totals = %d/%d, want 100/250", rbill, rmoved)
		}
	})

	t.Run("with_legacy_file", func(t *testing.T) {
		testExtenderState(t)
		legacyPath := lifetimeMetricsPath()
		if err := os.WriteFile(legacyPath, []byte(`{"pqe_opens":10,"billable_bytes":1000,"moved_bytes":2000,"since":"2026-11-01T00:00:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		lm := newProcessLifetimeMetrics()
		failOpen := true
		lm.openStore = func() (*providerStore, error) {
			if failOpen {
				return nil, errors.New("transient open error")
			}
			return openProviderStoreForProcess()
		}

		lm.initialize()
		lm.AddAll(2, 0, 0, 0, 0, 0, 100, 250)

		failOpen = false
		lm.Flush()

		pqe, _, _, _, _, _, bill := lm.Snapshot()
		_, moved := lm.TrafficTotals()
		if pqe != 12 || bill != 1100 || moved != 2250 {
			t.Fatalf("migrated + pending = pqe:%d bill:%d moved:%d, want 12/1100/2250", pqe, bill, moved)
		}
	})
}

func TestLifetimeSlotTeardownFoldsFinalCountersBeforeUnpublish(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetProxyEarnBandwidthForTest()
	t.Cleanup(resetProxyEarnBandwidthForTest)

	key := "203.0.113.88:1080"
	bw := &bandwidth.ProxyBandwidth{}
	bw.BillableRx.Store(100)
	bw.TotalRx.Store(300)
	publishProxyEarnBandwidth(key, bw)

	now := time.Date(2026, 12, 2, 19, 0, 0, 0, time.UTC)
	// Initial fold establishes baseline.
	foldLifetimeCountersNow(now)

	// Pre-release fold captures first increment.
	bw.BillableRx.Store(250) // +150
	bw.TotalRx.Store(700)    // +400
	foldLifetimeCountersNow(now.Add(time.Second))

	// Proxy moves more bytes after pre-release fold and then tears down before drain-end fold.
	bw.BillableRx.Store(375) // +125
	bw.TotalRx.Store(1050)   // +350
	unpublishProxyEarnBandwidth(key)

	// Drain-end fold runs after teardown unpublished the slot.
	foldLifetimeCountersNow(now.Add(2 * time.Second))

	bill, moved := lifetimeStore.TrafficTotals()
	if bill != 275 || moved != 750 {
		t.Fatalf("totals after slot teardown + drain-end fold = %d/%d, want 275/750", bill, moved)
	}
}

func TestLifetimeRetiredGenerationLateWritesAndReplacement(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetProxyEarnBandwidthForTest()
	t.Cleanup(resetProxyEarnBandwidthForTest)
	key := "retired-test"
	old := &bandwidth.ProxyBandwidth{}
	publishProxyEarnBandwidth(key, old)
	old.BillableRx.Add(10)
	old.TotalRx.Add(20)
	unpublishProxyEarnBandwidth(key, old)
	old.BillableRx.Add(3)
	old.TotalRx.Add(7)
	foldLifetimeCountersNow(time.Now())
	foldLifetimeCountersNow(time.Now())
	if bill, moved := lifetimeStore.TrafficTotals(); bill != 13 || moved != 27 {
		t.Fatalf("late retired traffic = %d/%d, want 13/27", bill, moved)
	}

	first := &bandwidth.ProxyBandwidth{}
	publishProxyEarnBandwidth(key, first)
	first.BillableRx.Add(11)
	first.TotalRx.Add(22)
	second := &bandwidth.ProxyBandwidth{}
	publishProxyEarnBandwidth(key, second)
	// The old teardown runs after publication of the replacement.
	unpublishProxyEarnBandwidth(key, first)
	if proxyEarnBandwidthFor(key) != second {
		t.Fatal("old teardown removed replacement")
	}
	first.BillableRx.Add(5)
	first.TotalRx.Add(9)
	second.BillableRx.Add(17)
	second.TotalRx.Add(31)
	foldLifetimeCountersNow(time.Now())
	unpublishProxyEarnBandwidth(key, second)
	foldLifetimeCountersNow(time.Now())
	if bill, moved := lifetimeStore.TrafficTotals(); bill != 46 || moved != 89 {
		t.Fatalf("replacement traffic = %d/%d, want 46/89", bill, moved)
	}
}

func TestLifetimeBillableFlipPerDirectionNoWrapOverflow(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	const nearMax = ^uint64(0) - 10

	f := newLifetimeBillableFlip()
	bw := &bandwidth.ProxyBandwidth{}
	bw.BillableRx.Store(nearMax)
	bw.BillableTx.Store(10)
	bw.TotalRx.Store(nearMax - 10)
	bw.TotalTx.Store(20)

	// First fold records baseline (Rx+Tx == MaxUint64).
	if bill, moved := f.foldTraffic(map[string]*bandwidth.ProxyBandwidth{"p1": bw}, now); bill != 0 || moved != 0 {
		t.Fatalf("baseline fold = %d/%d, want 0/0", bill, moved)
	}

	// Increment Tx so Rx+Tx wraps uint64 if summed before subtracting the baseline.
	bw.BillableTx.Add(5)
	bw.TotalTx.Add(7)
	bill, moved := f.foldTraffic(map[string]*bandwidth.ProxyBandwidth{"p1": bw}, now.Add(time.Second))
	if bill != 5 || moved != 7 {
		t.Fatalf("foldTraffic across uint64 Rx+Tx wrap = %d/%d, want 5/7", bill, moved)
	}

	// foldSingle must also subtract per direction before summing.
	bw.BillableRx.Add(3)
	bw.TotalRx.Add(4)
	bill, moved = f.foldSingle("p1", bw, now.Add(2*time.Second))
	if bill != 3 || moved != 4 {
		t.Fatalf("foldSingle across uint64 Rx+Tx wrap = %d/%d, want 3/4", bill, moved)
	}
}

// A stored total beside the ceiling saturates on both paths: the replayed
// delta add and the live traffic add. The traffic fold already saturates, and
// a wrap would leave one path a whole range behind the other.
func TestLifetimeTotalsSaturateAtTheCeiling(t *testing.T) {
	replayed := lifetimeTotals{BillableBytes: math.MaxUint64 - 1, MovedBytes: math.MaxUint64 - 2}
	replayed.add(lifetimeTotals{BillableBytes: 5, MovedBytes: 5})
	if replayed.BillableBytes != math.MaxUint64 || replayed.MovedBytes != math.MaxUint64 {
		t.Fatalf("replayed totals = %d/%d, want both at the ceiling", replayed.BillableBytes, replayed.MovedBytes)
	}

	store := withLifetimeStore(t)
	store.mu.Lock()
	store.BillableBytes = math.MaxUint64 - 1
	store.MovedBytes = math.MaxUint64 - 1
	store.mu.Unlock()
	store.AddTraffic(2, 2)
	bill, moved := store.TrafficTotals()
	if bill != math.MaxUint64 || moved != math.MaxUint64 {
		t.Fatalf("live totals = %d/%d, want both at the ceiling", bill, moved)
	}
}

// Within a traffic epoch the stored traffic totals only rise. A record that
// comes back lower at the same epoch, from a restore, a hand edit or a lagging
// writer, is floored to what this process has already counted, so neither a
// flush nor a refresh can roll the totals back.
func TestLifetimeTrafficFloorAtEqualEpoch(t *testing.T) {
	for _, mode := range []string{"clean", "dirty"} {
		t.Run(mode, func(t *testing.T) {
			withTempHome(t)
			path := lifetimeMetricsPath()
			if path == "" {
				t.Fatal("lifetimeMetricsPath must resolve inside the state directory")
			}
			seed := loadLifetimeMetrics(path)
			seed.AddTraffic(3000, 9000)
			seed.Flush()

			live := loadLifetimeMetrics(path)
			live.initialize()
			epoch := live.TrafficEpoch
			if billable, moved := live.TrafficTotals(); billable != 3000 || moved != 9000 {
				t.Fatalf("loaded totals = %d/%d, want 3000/9000", billable, moved)
			}

			// The stored record comes back lower at the same traffic epoch.
			store, err := live.openStoreLocked()
			if err != nil {
				t.Fatal(err)
			}
			var record lifetimeRecord
			if _, err := store.load(providerStoreBucketState, lifetimeRecordKey, &record); err != nil {
				t.Fatal(err)
			}
			record.BillableBytes = 1000
			record.MovedBytes = 2000
			record.TrafficEpoch = epoch
			if err := store.save(providerStoreBucketState, lifetimeRecordKey, record); err != nil {
				t.Fatal(err)
			}

			switch mode {
			case "clean":
				live.refresh()
			case "dirty":
				live.AddTraffic(250, 500)
				live.Flush()
			}

			wantBillable, wantMoved := uint64(3000), uint64(9000)
			if mode == "dirty" {
				wantBillable, wantMoved = 3250, 9500
			}
			got := loadLifetimeMetrics(path)
			got.initialize()
			if got.TrafficEpoch != epoch {
				t.Fatalf("epoch moved to %d, want %d", got.TrafficEpoch, epoch)
			}
			if billable, moved := got.TrafficTotals(); billable != wantBillable || moved != wantMoved {
				t.Fatalf("stored totals = %d/%d, want %d/%d", billable, moved, wantBillable, wantMoved)
			}
		})
	}
}

// A record from another traffic epoch is a reset, so it lowers the totals and
// the floor leaves it alone. The process takes the new epoch and its totals.
func TestLifetimeTrafficOtherEpochStaysAuthoritative(t *testing.T) {
	withTempHome(t)
	path := lifetimeMetricsPath()
	if path == "" {
		t.Fatal("lifetimeMetricsPath must resolve inside the state directory")
	}
	seed := loadLifetimeMetrics(path)
	seed.AddTraffic(3000, 9000)
	seed.Flush()

	live := loadLifetimeMetrics(path)
	live.initialize()
	epoch := live.TrafficEpoch

	store, err := live.openStoreLocked()
	if err != nil {
		t.Fatal(err)
	}
	var record lifetimeRecord
	if _, err := store.load(providerStoreBucketState, lifetimeRecordKey, &record); err != nil {
		t.Fatal(err)
	}
	record.BillableBytes = 0
	record.MovedBytes = 0
	record.TrafficEpoch = epoch + 1
	if err := store.save(providerStoreBucketState, lifetimeRecordKey, record); err != nil {
		t.Fatal(err)
	}

	live.AddTraffic(250, 500)
	live.Flush()

	got := loadLifetimeMetrics(path)
	got.initialize()
	if got.TrafficEpoch != epoch+1 {
		t.Fatalf("epoch = %d, want %d", got.TrafficEpoch, epoch+1)
	}
	if billable, moved := got.TrafficTotals(); billable != 250 || moved != 500 {
		t.Fatalf("stored totals = %d/%d, want 250/500 from the new epoch", billable, moved)
	}
}
