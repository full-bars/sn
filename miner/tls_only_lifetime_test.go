package miner

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// Peers served without end to end encryption reach the lifetime store, the
// scrape and the record, beside the session counts and apart from them.
func TestTLSOnlyPeersReachTheLifetimeStoreAndMetrics(t *testing.T) {
	withTempHome(t)
	store := withLifetimeStore(t)
	resetLifetimeFoldState(t)
	previous := minerSnapshotPQECounts
	t.Cleanup(func() { minerSnapshotPQECounts = previous })

	counts := connect.PQECounts{PQELifetime: 10, ClasLifetime: 3, TLSOnlyLifetime: 4}
	minerSnapshotPQECounts = func() (connect.PQECounts, bool) { return counts, true }

	now := time.Now()
	foldLifetimeCountersNow(now)
	foldLifetimeCountersNow(now)
	counts.TLSOnlyLifetime = 6
	foldLifetimeCountersNow(now)
	if got := store.TLSOnlyTotal(); got != 6 {
		t.Fatalf("stored TLS only peers = %d, want 6", got)
	}
	if pqe, clas, _, _, _, _, _ := store.Snapshot(); pqe != 10 || clas != 3 {
		t.Fatalf("session totals changed: pqe=%d classical=%d", pqe, clas)
	}

	counts.ActiveTLSOnly = 2
	var out strings.Builder
	writeSeamSessions(&out)
	writeSeamLifetime(&out)
	for _, want := range []string{
		"urnet_peers_tls_only 2\n",
		"urnet_peers_tls_only_total 6\n",
		"urnet_lifetime_peers_tls_only_total 6\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in %s", want, out.String())
		}
	}

	path := lifetimeMetricsPath()
	saved := loadLifetimeMetrics(path)
	saved.AddTLSOnly(5)
	saved.Flush()
	reloaded := loadLifetimeMetrics(path)
	reloaded.initialize()
	if got := reloaded.TLSOnlyTotal(); got != 5 {
		t.Fatalf("TLS only peers after a restart = %d, want 5", got)
	}

	var delta lifetimeTotals
	delta.add(lifetimeTotals{TLSOnlyPeers: 2})
	delta.addOperationalOnly(lifetimeTotals{TLSOnlyPeers: 1})
	if delta.TLSOnlyPeers != 3 {
		t.Fatalf("handoff delta TLS only peers = %d, want 3", delta.TLSOnlyPeers)
	}
}

// The snapshot's all-time block reads the persisted store; a provider without
// a lifetime store omits the block instead of reporting zeros.
func TestSnapshotSessionLifetimeReadsStore(t *testing.T) {
	store := withLifetimeStore(t)
	store.Add(5, 2, 0, 0, 0, 0, 0)
	store.AddTLSOnly(4)
	got := sessionLifetimeSnapshot()
	if got == nil || got.PQE != 5 || got.Classical != 2 || got.TLSOnly != 4 {
		t.Fatalf("lifetime snapshot = %+v", got)
	}
	prev := lifetimeStore
	lifetimeStore = nil
	if got := sessionLifetimeSnapshot(); got != nil {
		t.Fatalf("no store must omit the lifetime block, got %+v", got)
	}
	lifetimeStore = prev
}

// A peer that leaves after the collector's final fold during provider shutdown
// is still folded and flushed before the process ends.
func TestProxyManagerStopPersistsTLSOnlyGainedAfterCollectorStops(t *testing.T) {
	withTempHome(t)
	path := lifetimeMetricsPath()
	previousStore := lifetimeStore
	store := loadLifetimeMetrics(path)
	lifetimeStore = store
	t.Cleanup(func() { lifetimeStore = previousStore })
	resetLifetimeFoldState(t)
	previousSnapshot := minerSnapshotPQECounts
	t.Cleanup(func() { minerSnapshotPQECounts = previousSnapshot })
	counts := connect.PQECounts{}
	minerSnapshotPQECounts = func() (connect.PQECounts, bool) { return counts, true }

	// The collector's final fold saw the peers counted so far.
	counts.TLSOnlyLifetime = 3
	foldLifetimeCountersNow(time.Now())
	if got := store.TLSOnlyTotal(); got != 3 {
		t.Fatalf("after the collector fold: %d, want 3", got)
	}

	// A peer leaves while the slots tear down, after the collector stopped.
	counts.TLSOnlyLifetime = 5
	m := &proxyManager{}
	m.stop()

	reloaded := loadLifetimeMetrics(path)
	reloaded.initialize()
	if got := reloaded.TLSOnlyTotal(); got != 5 {
		t.Fatalf("tls only peers persisted at exit: %d, want 5", got)
	}
}
