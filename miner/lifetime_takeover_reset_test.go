package miner

import (
	"path/filepath"
	"testing"
	"time"
)

func TestLifetimeClientsTakeoverPrunesBeforeReset(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	boundary := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	parent := newClientIdentityTracker(dir)
	parent.now = func() time.Time { return boundary }
	parent.initialize()
	candidate := newClientIdentityTracker(dir)
	candidate.now = func() time.Time { return boundary.Add(time.Second) }
	candidate.Observe("before", boundary.Add(-time.Second))
	candidate.Observe("at-boundary", boundary)
	candidate.Observe("after", boundary.Add(time.Second))
	if err := parent.Reset(boundary); err != nil {
		t.Fatal(err)
	}
	candidate.initialize()
	if got := candidate.Snapshot(boundary.Add(time.Second)).Lifetime; got != 2 {
		t.Fatalf("candidate lifetime = %d, want 2", got)
	}
	reloaded := newClientIdentityTracker(dir)
	reloaded.now = candidate.now
	reloaded.initialize()
	if got := reloaded.Snapshot(boundary.Add(time.Second)).Lifetime; got != 2 {
		t.Fatalf("persisted lifetime = %d, want 2", got)
	}
}
