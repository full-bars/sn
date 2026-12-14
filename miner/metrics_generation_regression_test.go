package miner

import (
	"path/filepath"
	"testing"
)

func TestMetricsCounterGenerationDoesNotRetainIdleIndices(t *testing.T) {
	store := newMetricsCounterStore(filepath.Join(t.TempDir(), "counters.json"))
	for i := 0; i < 100; i++ {
		store.proxySeed(i)
	}
	if got := len(store.generation); got != 0 {
		t.Fatalf("idle generation entries = %d, want 0", got)
	}
}
