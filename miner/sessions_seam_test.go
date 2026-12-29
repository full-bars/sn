package miner

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The running miner reads the sessions from the SDK: this test replaces only
// that read, never the seam.
func TestSessionCountsReachTheLifetimeStoreAndMetrics(t *testing.T) {
	withTempHome(t)
	store := withLifetimeStore(t)
	resetLifetimeFoldState(t)
	previous := minerSnapshotPQECounts
	t.Cleanup(func() { minerSnapshotPQECounts = previous })

	counts, ok := connect.PQECounts{}, false
	minerSnapshotPQECounts = func() (connect.PQECounts, bool) { return counts, ok }

	// no device yet: no reading, and no series
	foldLifetimeCountersNow(time.Now())
	var none strings.Builder
	writeSeamSessions(&none)
	if none.Len() != 0 {
		t.Fatalf("series without a reading: %s", none.String())
	}

	counts, ok = connect.PQECounts{ActivePQE: 2, ActiveClas: 1, ActiveTLSOnly: 4, PQELifetime: 10, ClasLifetime: 3}, true
	foldLifetimeCountersNow(time.Now())
	if pqe, clas, _, _, _, _, _ := store.Snapshot(); pqe != 10 || clas != 3 {
		t.Fatalf("stored pqe=%d classical=%d, want 10 3", pqe, clas)
	}

	var out strings.Builder
	writeSeamSessions(&out)
	for _, want := range []string{
		"urnet_sessions_pqe 2\n",
		"urnet_sessions_classical 1\n",
		"urnet_peers_tls_only 4\n",
		`urnet_sessions_opened_total{encryption="pqe"} 10`,
		`urnet_sessions_opened_total{encryption="classical"} 3`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in %s", want, out.String())
		}
	}
	// the SDK gives no hour, day or week figures, so none are published
	if strings.Contains(out.String(), "urnet_sessions_opened_recent") {
		t.Fatal("published windows that were never read", out.String())
	}
}
