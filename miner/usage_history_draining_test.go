package miner

import (
	"os"
	"testing"
	"time"
)

// The successor writes the rows from its takeover on. A row of the draining
// parent between them can be lower than the one before it, which the reader
// takes for a reset and counts the whole total again.
func TestDrainingProviderWritesNoUsageHistoryRow(t *testing.T) {
	newUsageFeedFixture(t)
	draining := isHotSwapDraining.Load()
	t.Cleanup(func() { isHotSwapDraining.Store(draining) })
	dir := t.TempDir()
	entries := map[string]usageHistoryCounters{"1": {7}}

	isHotSwapDraining.Store(true)
	writeUsageHistory(dir, entries, time.Unix(1700000000, 0))
	if _, err := os.Stat(usageHistoryPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("history file error = %v, want no row while draining", err)
	}
	isHotSwapDraining.Store(false)
	writeUsageHistory(dir, entries, time.Unix(1700000000, 0))
	if _, err := os.Stat(usageHistoryPath(dir)); err != nil {
		t.Fatalf("no row after the drain: %v", err)
	}
}
