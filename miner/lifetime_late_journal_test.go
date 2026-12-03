package miner

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestLifetimeLateJournalReconcilesOnIdleSuccessor(t *testing.T) {
	testExtenderState(t)
	initializeLifetimeStores()
	refreshLifetimeStores() // the first, post-drain refresh
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Now()
	traffic, err := newLifetimeJournal(lifetimeTotals{BillableBytes: 37, MovedBytes: 91}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishLifetimeJournal(dir, traffic); err != nil {
		t.Fatal(err)
	}
	parent := newClientIdentityTracker("")
	parent.Observe("late-client", now)
	clients, err := newLifetimeClientsJournal(parent.collectDirty(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishLifetimeClientsJournal(dir, clients); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	done := make(chan struct{})
	go func() { reconcileLifetimeJournals(ctx, ticks); close(done) }()
	ticks <- now
	deadline := time.Now().Add(2 * time.Second)
	for {
		bill, moved := lifetimeStore.TrafficTotals()
		clients := uniqueClients.Snapshot(now).Lifetime
		if bill == 37 && moved == 91 && clients == 1 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("late journal not applied: %d/%d clients=%d", bill, moved, clients)
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
}
