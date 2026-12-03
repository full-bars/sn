package miner

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/urfoundation/sn/miner/bandwidth"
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

func TestLifetimeReconcileCatchesLateParentCounters(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	parent := newTestMetricsCounterStore(t)
	parent.setProxy(0, minerMetricsProxyCounters{BillableRx: 10, TotalRx: 20})
	if err := parent.store.flush(); err != nil {
		t.Fatal(err)
	}
	successor := swapMetricsCounterStore(t, parent.path)
	registry := bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(registry)
	bw := registry.Register(0)
	if err := successor.catchUp(); err != nil {
		t.Fatal(err)
	}
	parent.setProxy(0, minerMetricsProxyCounters{BillableRx: 17, TotalRx: 35})
	if err := parent.store.flush(); err != nil {
		t.Fatal(err)
	}
	ticks := make(chan time.Time, 1)
	ticks <- time.Now()
	close(ticks)
	reconcileLifetimeJournals(context.Background(), ticks)
	if bill, moved := bw.BillableRx.Load(), bw.TotalRx.Load(); bill != 17 || moved != 35 {
		t.Fatalf("late counters = %d/%d, want 17/35", bill, moved)
	}
}
