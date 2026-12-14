package miner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// retireIndexFiveForTest leaves 1000 unsaved bytes of proxy index 5 in the
// store's pending map: the registry that held it is replaced by one without it.
func retireIndexFiveForTest(t *testing.T) *metricsCounterStore {
	t.Helper()
	withTempHome(t)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	store := swapMetricsCounterStore(t, filepath.Join(t.TempDir(), "counters.json"))
	reg := bandwidth.NewRegistry()
	reg.Register(5).TotalRx.Store(1000)
	controlRuntime.setBandwidthRegistry(reg)
	controlRuntime.setBandwidthRegistry(bandwidth.NewRegistry())
	return store
}

func TestRetiredTotalsKeepUnsavedBytesOfARetiredIndex(t *testing.T) {
	store := retireIndexFiveForTest(t)
	got := store.retiredTotals(map[int]struct{}{}).TotalRx
	if got != 1000 {
		t.Fatalf("exported retired total = %d, want 1000 before the next flush", got)
	}
}

func TestFlushDropsAConsumedPendingEntryAndStopsRewriting(t *testing.T) {
	store := retireIndexFiveForTest(t)
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	left := len(store.pending)
	store.mu.Unlock()
	if left != 0 {
		t.Fatalf("pending entries after the save = %d, want 0", left)
	}
	writes := 0
	write := store.write
	store.write = func(p string, b []byte, m os.FileMode) error { writes++; return write(p, b, m) }
	for i := 0; i < 3; i++ {
		if err := store.flush(); err != nil {
			t.Fatal(err)
		}
	}
	if writes != 0 {
		t.Fatalf("flushes with nothing new rewrote the file %d times", writes)
	}
}
