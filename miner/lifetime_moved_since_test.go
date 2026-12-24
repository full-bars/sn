package miner

import (
	"os"
	"testing"
	"time"
)

// A fresh store starts its moved counter under this code, so the start is
// exact and survives a restart unchanged.
func TestLifetimeMovedSinceFreshStoreExact(t *testing.T) {
	withTempHome(t)
	path := lifetimeMetricsPath()
	before := time.Now()
	lm := loadLifetimeMetrics(path)
	lm.AddMoved(10)
	lm.Flush()
	since, approx := lm.MovedStarted()
	if approx || since.Before(before.Add(-time.Second)) || since.After(time.Now()) {
		t.Fatalf("fresh moved start = %v approx=%v, want exact and near load time", since, approx)
	}

	reloaded := loadLifetimeMetrics(path)
	reloaded.initialize()
	again, approxAgain := reloaded.MovedStarted()
	if approxAgain || !again.Equal(since) {
		t.Fatalf("moved start changed across restart: %v -> %v approx=%v", since, again, approxAgain)
	}
}

// A file that already carries moved bytes predates the field: the start is
// pinned to first load, marked approximate, saved without new traffic and
// stable across restarts. A traffic reset makes it exact again.
func TestLifetimeMovedSinceLegacyApproximateThenReset(t *testing.T) {
	withTempHome(t)
	path := lifetimeMetricsPath()
	if err := os.WriteFile(path, []byte(`{"moved_bytes":5000,"since":"2026-11-01T00:00:00Z","saved_at":"2026-12-01T00:00:00Z"}`), 0600); err != nil {
		t.Fatal(err)
	}
	lm := loadLifetimeMetrics(path)
	lm.initialize()
	since, approx := lm.MovedStarted()
	if !approx || time.Since(since) > time.Minute {
		t.Fatalf("legacy moved start = %v approx=%v, want approximate and pinned now", since, approx)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reloaded := loadLifetimeMetrics(path)
	reloaded.initialize()
	again, approxAgain := reloaded.MovedStarted()
	if !approxAgain || !again.Equal(since) {
		t.Fatalf("pinned moved start rolled forward: %v -> %v approx=%v", since, again, approxAgain)
	}
	if _, moved := reloaded.TrafficTotals(); moved != 5000 {
		t.Fatalf("legacy moved total dropped: %d", moved)
	}

	if err := reloaded.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	reset, resetApprox := reloaded.MovedStarted()
	if resetApprox || reset.Before(again) {
		t.Fatalf("reset moved start = %v approx=%v, want exact and new", reset, resetApprox)
	}
}
