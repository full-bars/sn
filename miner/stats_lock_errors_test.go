package miner

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestStatsFindingLockOpenErrorIsNotBusy(t *testing.T) {
	h := newTestMetricsCounterStore(t)
	if err := os.Mkdir(h.path+fileLockSuffix, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Time{}
	waits := 0
	h.store.waitNow = func() time.Time { return now }
	h.store.wait = func(d time.Duration) { waits++; now = now.Add(d) }
	err := h.store.flushFinal()
	if err == nil || errors.Is(err, errMetricsCountersBusy) {
		t.Fatalf("open error = %v, want non-busy error", err)
	}
	var pe *os.PathError
	if !errors.As(err, &pe) {
		t.Fatalf("lost path error: %v", err)
	}
	if waits != 0 {
		t.Fatalf("waits = %d, want 0", waits)
	}
}
