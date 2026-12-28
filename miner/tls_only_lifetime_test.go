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

	var out strings.Builder
	writeSeamSessions(&out)
	writeSeamLifetime(&out)
	for _, want := range []string{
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
