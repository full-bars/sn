package miner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/miner/bandwidth"
	"github.com/urnetwork/connect"
)

// writeTestProxyState writes a proxy.state file into the current test state
// directory.
func writeTestProxyState(t *testing.T, state *ProxyState) {
	t.Helper()
	if err := writeProxyState(state); err != nil {
		t.Fatalf("writeProxyState: %v", err)
	}
}

func TestMinerSnapshotReportsRealState(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	resetControlRuntimeForTest()
	resetProxyLiveHealthRegistryForTest()
	saved := globalControlState
	globalControlState = newControlState()
	if err := globalControlState.set("h3", "off"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		globalControlState = saved
		resetControlRuntimeForTest()
	}()

	// Two proxies: one up from the persisted health, one dead.
	writeTestProxyState(t, &ProxyState{
		Version:   2,
		StartedAt: time.Now().Add(-time.Hour),
		Proxies: map[string]ProxyEntry{
			"a.example:1080": {ID: 1, Health: "up"},
			"b.example:1080": {ID: 2, Health: "dead"},
		},
	})
	controlRuntime.startedAt = time.Now().Add(-10 * time.Minute)

	registry := bandwidth.NewRegistry()
	one := registry.Register(1)
	one.BillableTx.Add(100)
	one.BillableRx.Add(50)
	one.TotalTx.Add(200)
	one.TotalRx.Add(100)
	one.Clients.Store(3)
	controlRuntime.setBandwidthRegistry(registry)
	controlRuntime.setRunningProxies([]string{"a.example:1080", "b.example:1080"})
	noteLiveProxyHealthUp("a.example:1080")
	noteLiveProxyHealth("b.example:1080", "dead", time.Time{})

	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Version == "" {
		t.Fatalf("snapshot has no version")
	}
	if snap.H3Mode != "off" {
		t.Fatalf("h3 mode = %q, want off", snap.H3Mode)
	}
	if snap.Proxies.Up != 1 || snap.Proxies.Dead != 1 || snap.Proxies.total() != 2 {
		t.Fatalf("proxy counts = %+v", snap.Proxies)
	}
	if snap.Clients != 3 {
		t.Fatalf("clients = %d", snap.Clients)
	}
	if snap.Traffic == nil || snap.Traffic.BillableBytes != 150 || snap.Traffic.TotalBytes != 300 {
		t.Fatalf("traffic = %+v", snap.Traffic)
	}
	if snap.Resources.Goroutines == 0 {
		t.Fatalf("resources.goroutines not read")
	}
	if snap.State == "" {
		t.Fatalf("state not derived")
	}
	if len(snap.MinerNotes) == 0 {
		t.Fatalf("miner_notes must name what the miner cannot supply")
	}
}

// The direct connection lives in slot 0 of the proxy grid, so the snapshot's
// proxy counters must not include a direct state entry either; the probe
// coverage totals on both paths then agree on the same proxy pool.
func TestSnapshotProxyCountsExcludesDirect(t *testing.T) {
	withTempHome(t)
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	if err := writeProxyState(&ProxyState{
		Version: 2,
		Proxies: map[string]ProxyEntry{
			directProxyKey:   {ID: 0, Health: "up"},
			"a.example:1080": {ID: 1, Health: "up"},
			"b.example:1080": {ID: 2, Health: "dead"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	noteLiveProxyHealthUp("a.example:1080")
	noteLiveProxyHealth("b.example:1080", "dead", time.Time{})
	counts, note := snapshotProxyCounts()
	if note != "" {
		t.Fatalf("unexpected note: %s", note)
	}
	if !counts.DirectExcluded {
		t.Fatalf("DirectExcluded = false, want true")
	}
	if counts.Up != 1 || counts.Dead != 1 || counts.Degraded != 0 || counts.Connecting != 0 || counts.total() != 2 {
		t.Fatalf("counts = %+v, want one up and one dead proxy with direct excluded", counts)
	}
}

func TestMinerSnapshotRestartReasonFromMarker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	resetControlRuntimeForTest()
	defer resetControlRuntimeForTest()

	// A clean-exit marker from the previous run is read and removed.
	marker := runStateMarker{Reason: "clean", Version: "v1"}
	data, _ := json.Marshal(marker)
	if err := os.WriteFile(filepath.Join(dir, runStateFileName), data, 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	beginControlRun(time.Now())
	if _, err := os.Stat(filepath.Join(dir, runStateFileName)); !os.IsNotExist(err) {
		t.Fatalf("beginControlRun did not remove the marker")
	}
	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Restart.Reason != "clean" || !snap.Restart.CleanShutdown {
		t.Fatalf("restart = %+v", snap.Restart)
	}
	if snap.PreviousVersion != "v1" {
		t.Fatalf("previous_version = %q", snap.PreviousVersion)
	}

	// finishControlRun leaves the marker the next start reads.
	finishControlRun("clean")
	data, err = os.ReadFile(filepath.Join(dir, runStateFileName))
	if err != nil {
		t.Fatalf("finishControlRun did not write the marker: %v", err)
	}
	var written runStateMarker
	if err := json.Unmarshal(data, &written); err != nil || written.Reason != "clean" {
		t.Fatalf("marker = %s (%v)", string(data), err)
	}
}

func TestMinerSnapshotRestartReasonUncleanAndFirstStart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	resetControlRuntimeForTest()
	defer resetControlRuntimeForTest()

	beginControlRun(time.Now())
	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Restart.Reason != "first-start" {
		t.Fatalf("fresh state dir restart = %q", snap.Restart.Reason)
	}

	// A proxy.state file with no clean marker means the last run died.
	if err := writeProxyState(&ProxyState{Version: 2, Proxies: map[string]ProxyEntry{}}); err != nil {
		t.Fatalf("writeProxyState: %v", err)
	}
	resetControlRuntimeForTest()
	beginControlRun(time.Now())
	snap, err = buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Restart.Reason != "unclean" {
		t.Fatalf("state without a clean marker = %q", snap.Restart.Reason)
	}
}

func TestMinerTrafficAndTrimPreview(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	resetControlRuntimeForTest()
	resetProxyLiveHealthRegistryForTest()
	defer resetControlRuntimeForTest()

	registry := bandwidth.NewRegistry()
	bw := registry.Register(1)
	bw.TotalTx.Add(4096)
	bw.BillableTx.Add(2048)
	controlRuntime.setBandwidthRegistry(registry)

	traffic, err := buildMinerTraffic()
	if err != nil {
		t.Fatalf("buildMinerTraffic: %v", err)
	}
	if traffic.TotalBytes != 4096 || traffic.BillableBytes != 2048 {
		t.Fatalf("traffic = %+v", traffic)
	}

	writeTestProxyState(t, &ProxyState{
		Version:   2,
		StartedAt: time.Now(),
		Proxies: map[string]ProxyEntry{
			"a.example:1080": {ID: 1, Health: "up"},
			"b.example:1080": {ID: 2, Health: "up"},
			"c.example:1080": {ID: 3, Health: "up"},
		},
	})
	controlRuntime.setRunningProxies([]string{"a.example:1080", "b.example:1080", "c.example:1080"})

	text, err := buildMinerTrimPreview(1)
	if err != nil {
		t.Fatalf("buildMinerTrimPreview: %v", err)
	}
	if !strings.Contains(text, "preview:") || !strings.Contains(text, "would shed 2") {
		t.Fatalf("trim preview = %q", text)
	}

	// A preview that fits says so.
	text, err = buildMinerTrimPreview(10)
	if err != nil {
		t.Fatalf("buildMinerTrimPreview: %v", err)
	}
	if !strings.Contains(text, "nothing to shed") {
		t.Fatalf("trim preview over the running set = %q", text)
	}
}

func TestMinerTrafficUnavailableBeforeRun(t *testing.T) {
	resetControlRuntimeForTest()
	defer resetControlRuntimeForTest()
	if _, err := buildMinerTraffic(); err == nil {
		t.Fatalf("traffic must be explicitly unavailable before the provide loop starts")
	}
}

func TestControlSocketDataCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	resetControlRuntimeForTest()
	defer resetControlRuntimeForTest()
	saved := globalControlState
	globalControlState = newControlState()
	defer func() { globalControlState = saved }()

	registry := bandwidth.NewRegistry()
	bw := registry.Register(1)
	bw.TotalTx.Add(1024)
	controlRuntime.setBandwidthRegistry(registry)

	state := newControlState()
	path, cleanup := testControlSocket(t, state)
	defer cleanup()

	resp := controlRequestJSON(t, path, controlRequest{Cmd: "snapshot"})
	if !resp.OK || resp.Snapshot == nil {
		t.Fatalf("snapshot = %+v", resp)
	}
	if resp.Snapshot.V != 1 {
		t.Fatalf("snapshot schema = %d", resp.Snapshot.V)
	}
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "traffic"})
	if !resp.OK || resp.Traffic == nil || resp.Traffic.TotalBytes != 1024 {
		t.Fatalf("traffic = %+v", resp)
	}
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "internals"})
	if !resp.OK || resp.Internals == nil || resp.Internals.Goroutines == 0 {
		t.Fatalf("internals = %+v", resp)
	}
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "goroutines"})
	if !resp.OK || resp.Goroutines == nil || resp.Goroutines.Total == 0 {
		t.Fatalf("goroutines = %+v", resp)
	}
	// The audit engine is wired: the command answers with its last published
	// status (empty before the first tick), never an error.
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "audit", Action: "status"})
	if !resp.OK {
		t.Fatalf("audit status = %+v", resp)
	}
}

func TestControlRateSamplerDeltas(t *testing.T) {
	var s controlRateSampler
	base := time.Now()
	s.sample(1000, 2000, base)
	s.sample(1250, 2300, base.Add(1*time.Second))
	now, avg1m, _, seq, history := s.rates()
	if now != 250 || avg1m != 250 {
		t.Fatalf("rate = %v avg1m=%v", now, avg1m)
	}
	if seq != 1 || len(history) != 1 {
		t.Fatalf("seq=%d history=%v", seq, history)
	}
	totalNow, totalAvg1m, _, totalHistory := s.totalHistory()
	if totalNow != 300 || totalAvg1m != 300 || len(totalHistory) != 1 {
		t.Fatalf("total rate = %v avg=%v history=%v", totalNow, totalAvg1m, totalHistory)
	}
	// A counter that went backwards (a rebuilt proxy) contributes nothing.
	s.sample(10, 2300, base.Add(2*time.Second))
	now, _, _, seq, _ = s.rates()
	if now != 250 || seq != 1 {
		t.Fatalf("backwards counter counted: now=%v seq=%d", now, seq)
	}
}

func TestProviderSlotKeysSkipsDirect(t *testing.T) {
	keys := providerSlotKeys([]*connect.ProxySettings{
		nil,
		{Network: "tcp", Address: "a.example:1080"},
		{Network: "tcp", Address: "b.example:1080"},
	})
	if len(keys) != 2 {
		t.Fatalf("keys = %v", keys)
	}
}

// The traffic start date rides with the lifetime totals and is left out when
// the store has no exact start to report, so an approximate store renders as
// it did before the field existed.
func TestMinerSnapshotLifetimeTrafficSinceIsOptional(t *testing.T) {
	for _, c := range []struct {
		name   string
		approx bool
	}{
		{name: "exact start"},
		{name: "approximate start", approx: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
			resetControlRuntimeForTest()
			t.Cleanup(resetControlRuntimeForTest)

			start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
			store := withLifetimeStore(t)
			store.Since = start
			store.SinceApprox = c.approx
			store.AddTraffic(1200, 3400)

			registry := bandwidth.NewRegistry()
			registry.Register(1).BillableTx.Add(50)
			controlRuntime.setBandwidthRegistry(registry)

			snap, err := buildMinerSnapshot()
			if err != nil {
				t.Fatalf("buildMinerSnapshot: %v", err)
			}
			if snap.Traffic == nil || snap.Traffic.LifetimeBillableBytes == nil {
				t.Fatalf("snapshot traffic missing lifetime totals: %+v", snap.Traffic)
			}
			got := snap.Traffic.LifetimeTrafficSince
			if c.approx {
				if got != nil {
					t.Fatalf("approximate start reported as %v", got)
				}
			} else if got == nil || !got.Equal(start) {
				t.Fatalf("traffic since = %v, want %v", got, start)
			}

			// The wire field is additive and omit-empty, so a reader that does
			// not know it sees the same document as before.
			body, err := json.Marshal(snap)
			if err != nil {
				t.Fatal(err)
			}
			has := strings.Contains(string(body), "lifetime_traffic_since")
			if has == c.approx {
				t.Fatalf("wire field present = %v for approx = %v: %s", has, c.approx, body)
			}
		})
	}
}

func TestSnapshotSessionIgnoresHotswapCatchUp(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)

	parent := newTestMetricsCounterStore(t)
	parent.setProxy(1, minerMetricsProxyCounters{
		BillableRx: 600,
		BillableTx: 400,
		TotalRx:    2000,
		TotalTx:    1000,
	})
	if err := parent.store.flush(); err != nil {
		t.Fatalf("initial parent flush: %v", err)
	}

	store := swapMetricsCounterStore(t, parent.path)
	if err := store.restore(); err != nil {
		t.Fatalf("restore: %v", err)
	}

	registry := bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(registry)
	bw := registry.Register(1)
	if bw.BillableRx.Load() != 600 || bw.TotalRx.Load() != 2000 {
		t.Fatalf("seeded counters = billable_rx %d total_rx %d, want 600 / 2000",
			bw.BillableRx.Load(), bw.TotalRx.Load())
	}

	now := time.Unix(1_800_000_000, 0).UTC()

	// Tick 1: baseline.
	controlRuntime.sampleTraffic(now)

	// Tick 2: genuine traffic handled by this process.
	bw.BillableRx.Add(150)
	bw.BillableTx.Add(50)
	bw.TotalRx.Add(500)
	bw.TotalTx.Add(300)
	now = now.Add(time.Second)
	controlRuntime.sampleTraffic(now)

	// Tick 3: retiring parent flushes its final drain window and the successor catches up.
	parent.advance(time.Second)
	parent.setProxy(1, minerMetricsProxyCounters{
		BillableRx: 5600,
		BillableTx: 2400,
		TotalRx:    22000,
		TotalTx:    11000,
	})
	if err := parent.store.flush(); err != nil {
		t.Fatalf("parent final flush: %v", err)
	}
	if err := store.catchUp(); err != nil {
		t.Fatalf("catchUp: %v", err)
	}
	if bw.BillableRx.Load() != 5750 || bw.TotalRx.Load() != 22500 {
		t.Fatalf("catch-up did not raise raw counters: billable_rx=%d total_rx=%d",
			bw.BillableRx.Load(), bw.TotalRx.Load())
	}
	now = now.Add(time.Second)
	controlRuntime.sampleTraffic(now)

	// Tick 4: genuine traffic after catch-up must continue to count normally.
	bw.BillableRx.Add(25)
	bw.TotalTx.Add(75)
	now = now.Add(time.Second)
	controlRuntime.sampleTraffic(now)

	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Traffic == nil || snap.Traffic.Directions == nil {
		t.Fatalf("snapshot missing traffic or directions: %+v", snap.Traffic)
	}

	// The session totals count this process only (local traffic), excluding
	// seeds and hot-swap catch-up; saved totals stay in the lifetime fields.
	// Billable: 150+50+25 = 225. Total: 500+300+75 = 875.
	if snap.Traffic.BillableBytes != 225 || snap.Traffic.TotalBytes != 875 {
		t.Fatalf("session snapshot totals = %d billable / %d total, want 225 / 875",
			snap.Traffic.BillableBytes, snap.Traffic.TotalBytes)
	}
	if snap.Traffic.DirectSession == nil || *snap.Traffic.DirectSession != (snapshotSessionBytes{}) {
		t.Fatalf("direct session = %+v, want zero object", snap.Traffic.DirectSession)
	}
	// The cumulative counters still carry the restored totals: the rate
	// history below and the persisted store depend on them.
	if billable, total, _, ok := controlRuntime.counterTotals(); !ok || billable != 8225 || total != 33875 {
		t.Fatalf("cumulative totals = %d/%d ok=%v, want 8225/33875", billable, total, ok)
	}

	// Rate and direction samplers must record 0 on the catch-up tick (index 1)
	// while preserving genuine traffic before and after it.
	wantBillableHistory := []float64{200, 0, 25}
	if !reflect.DeepEqual(snap.Rate.HistoryBps, wantBillableHistory) {
		t.Fatalf("billable rate history = %v, want %v", snap.Rate.HistoryBps, wantBillableHistory)
	}
	wantTotalHistory := []float64{800, 0, 75}
	if !reflect.DeepEqual(snap.Traffic.TotalHistoryBps, wantTotalHistory) {
		t.Fatalf("total rate history = %v, want %v", snap.Traffic.TotalHistoryBps, wantTotalHistory)
	}
	d := snap.Traffic.Directions
	wantBillableRx := []float64{150, 0, 25}
	wantBillableTx := []float64{50, 0, 0}
	wantTotalRx := []float64{500, 0, 0}
	wantTotalTx := []float64{300, 0, 75}
	if !reflect.DeepEqual(d.BillableRx.HistoryBps, wantBillableRx) ||
		!reflect.DeepEqual(d.BillableTx.HistoryBps, wantBillableTx) ||
		!reflect.DeepEqual(d.TotalRx.HistoryBps, wantTotalRx) ||
		!reflect.DeepEqual(d.TotalTx.HistoryBps, wantTotalTx) {
		t.Fatalf("direction history billable_rx=%v billable_tx=%v total_rx=%v total_tx=%v, want %v / %v / %v / %v",
			d.BillableRx.HistoryBps, d.BillableTx.HistoryBps, d.TotalRx.HistoryBps, d.TotalTx.HistoryBps,
			wantBillableRx, wantBillableTx, wantTotalRx, wantTotalTx)
	}
}

// The session report counts each process's own bytes from its first sample,
// with direct beside the aggregate, while the rate sampler stays unseeded by
// restored counters.
func TestSessionReportIncludesFirstSampleWithoutSeedingRates(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)

	registry := bandwidth.NewRegistry()
	bw := registry.Register(1)
	bw.BillableRx.Store(400)
	bw.TotalRx.Store(1600)
	bw.RecordInherited(400, 0, 1600, 0)
	bw.BillableRx.Add(3)
	bw.TotalTx.Add(7)
	direct := registry.Register(0)
	direct.BillableRx.Add(1)
	direct.TotalTx.Add(2)
	controlRuntime.setBandwidthRegistry(registry)

	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	tr := snap.Traffic
	if tr == nil || tr.BillableBytes != 4 || tr.TotalBytes != 9 || tr.TotalNowBps != 0 {
		t.Fatalf("traffic = %+v", tr)
	}
	if tr.DirectSession == nil || *tr.DirectSession != (snapshotSessionBytes{Billable: 1, Total: 2}) {
		t.Fatalf("direct session = %+v", tr.DirectSession)
	}
	if len(tr.TotalHistoryBps) != 0 || len(snap.Rate.HistoryBps) != 0 {
		t.Fatalf("restored counters seeded the rate history: %+v %+v", tr.TotalHistoryBps, snap.Rate.HistoryBps)
	}
}

// The live traffic reply serves this process's own bytes with a process
// epoch, so a reader can drop samples that spanned a restart.
func TestMinerTrafficExcludesInheritedSeedsAndCarriesEpoch(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)

	registry := bandwidth.NewRegistry()
	bw := registry.Register(1)
	bw.BillableRx.Store(600)
	bw.TotalRx.Store(2000)
	bw.RecordInherited(600, 0, 2000, 0)
	bw.BillableRx.Add(12)
	bw.TotalTx.Add(34)
	controlRuntime.setBandwidthRegistry(registry)

	tr, err := buildMinerTraffic()
	if err != nil {
		t.Fatalf("buildMinerTraffic: %v", err)
	}
	if tr.ProcessEpoch == 0 {
		t.Fatal("missing process epoch")
	}
	if tr.BillableBytes != 12 || tr.TotalBytes != 34 || tr.BillableRxBytes != 12 || tr.TotalTxBytes != 34 {
		t.Fatalf("traffic = %+v", tr)
	}
	if tr.BillableTxBytes != 0 || tr.TotalRxBytes != 0 {
		t.Fatalf("inherited bytes leaked into the reply: %+v", tr)
	}
}

// The snapshot publishes the pressure monitor's measured score and degrades
// above the same 0.8 threshold as the 3.23-fix provider.
func TestSnapshotReportsPressureAndDegradesAtThreshold(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	t.Cleanup(func() {
		setPressure(0)
		setPressureNoCPU(0)
	})
	controlRuntime.startedAt = time.Now().Add(-10 * time.Minute)
	minerSnapshot.reset()

	setPressure(0.42)
	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Pressure != 0.42 {
		t.Fatalf("pressure = %v, want 0.42", snap.Pressure)
	}
	if snap.State == "degraded" && strings.Contains(snap.StateReason, "resource pressure") {
		t.Fatalf("calm pressure degraded the node: %+v", snap)
	}

	setPressure(0.85)
	minerSnapshot.reset()
	snap, err = buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Pressure != 0.85 || snap.State != "degraded" || !strings.Contains(snap.StateReason, "resource pressure 0.85") {
		t.Fatalf("high pressure snapshot = %+v", snap)
	}
}
