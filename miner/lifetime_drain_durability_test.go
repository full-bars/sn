package miner

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestLifetimeParentDrainWaitsForDurability(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetRetentionEventWriterForTest(t)
	ResetHotSwapStateForTest()
	t.Cleanup(ResetHotSwapStateForTest)
	shortenLifetimeHandoffFlush(t)
	lifetimeStore.initialize()
	uniqueClients.initialize()
	lifetimeStore.AddTraffic(500, 1200)
	uniqueClients.Observe("drain-client", time.Now())
	origOpen, origClientOpen, origRename, origExit := lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename, exitFunc
	var allow atomic.Bool
	var attempts atomic.Int32
	lifetimeStore.openStore = func() (*providerStore, error) {
		if !allow.Load() {
			return nil, errors.New("store unavailable")
		}
		return origOpen()
	}
	uniqueClients.openStore = func() (*providerStore, error) {
		if !allow.Load() {
			return nil, errors.New("store unavailable")
		}
		return origClientOpen()
	}
	providerStoreDurableRename = func(from, to string) error {
		if !allow.Load() {
			attempts.Add(1)
			return errors.New("journal unavailable")
		}
		return origRename(from, to)
	}
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := handoffDrainParent(ctx, func() {}, &HotswapParentSession{}, os.Getpid())
	t.Cleanup(func() {
		allow.Store(true)
		<-done
		lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename, exitFunc = origOpen, origClientOpen, origRename, origExit
	})
	deadline := time.After(3 * time.Second)
	for attempts.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("journal failure not reached")
		case <-time.After(5 * time.Millisecond):
		}
	}
	var premature bool
	select {
	case <-exited:
		premature = true
	case <-time.After(200 * time.Millisecond):
	}
	if bill, moved := lifetimeStore.TrafficTotals(); bill != 500 || moved != 1200 {
		t.Errorf("pending traffic = %d/%d", bill, moved)
	}
	allow.Store(true)
	if !premature {
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			t.Fatal("drain did not finish after recovery")
		}
	}
	if premature {
		t.Fatal("parent exited while store and journal were unavailable")
	}
}
