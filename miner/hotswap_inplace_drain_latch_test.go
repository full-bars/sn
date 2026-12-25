package miner

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
)

// The yield cancels every slot, so the run can unwind and return while the
// handoff goroutine is still flushing and about to exec. Without the drain
// latch the process exits 0 and the container stops before the successor image
// exists.
func TestInPlaceHandoffHoldsTheRunUntilTheExec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the in-place container handoff is not reachable on Windows")
	}
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetRetentionEventWriterForTest(t)
	lifetimeStore.initialize()
	uniqueClients.initialize()
	if providerStoreInstance() == nil {
		t.Fatal("store did not open")
	}
	origWait := hotSwapSlotTeardownWait
	hotSwapSlotTeardownWait = 2 * time.Second
	t.Cleanup(func() { hotSwapSlotTeardownWait = origWait })

	// Hold the handoff in awaitSlotFoldsForHandoff: the yield has already
	// cancelled the slots, and the exec is still ahead.
	slotFoldPending.Add(1)
	released := make(chan struct{})
	go func() {
		defer slotFoldPending.Add(-1)
		<-released
	}()

	var execStarted atomic.Bool
	containerHandoffForTest(t, func() {}, func() error {
		execStarted.Store(true)
		return nil
	})

	runReturned := make(chan struct{})
	t.Cleanup(RegisterCoordinatorCloser(func() {
		go func() {
			waitForHotSwapDrain()
			close(runReturned)
		}()
	}))

	done := make(chan error, 1)
	go func() { done <- runHotSwapParentHandoff(t.Context(), func() {}, docopt.Opts{}) }()

	select {
	case <-runReturned:
		t.Fatal("the run returned from the yield before the exec")
	case <-time.After(100 * time.Millisecond):
	}
	close(released)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("in-place handoff: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the handoff did not finish")
	}
	if !execStarted.Load() {
		t.Fatal("exec never ran")
	}
	select {
	case <-runReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("the run stayed blocked after the handoff ended")
	}
}

// If a stop signal cancels the outer run context while the in-place handoff is
// yielding and flushing, the handoff must not exec a new image that never saw
// the signal: it must release the drain latch and exit 0 cleanly.
func TestInPlaceHandoffExitsCleanlyOnStopSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the in-place container handoff is not reachable on Windows")
	}
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetRetentionEventWriterForTest(t)
	lifetimeStore.initialize()
	uniqueClients.initialize()
	if providerStoreInstance() == nil {
		t.Fatal("store did not open")
	}
	origWait := hotSwapSlotTeardownWait
	hotSwapSlotTeardownWait = 2 * time.Second
	t.Cleanup(func() { hotSwapSlotTeardownWait = origWait })

	slotFoldPending.Add(1)
	released := make(chan struct{})
	go func() {
		defer slotFoldPending.Add(-1)
		<-released
	}()

	var execStarted atomic.Bool
	containerHandoffForTest(t, func() {}, func() error {
		execStarted.Store(true)
		return nil
	})

	var exitCode atomic.Int32
	exitCode.Store(-1)
	origExit := exitFunc
	exitFunc = func(code int) {
		exitCode.Store(int32(code))
	}
	t.Cleanup(func() { exitFunc = origExit })

	runReturned := make(chan struct{})
	t.Cleanup(RegisterCoordinatorCloser(func() {
		go func() {
			waitForHotSwapDrain()
			close(runReturned)
		}()
	}))

	signalCtx, signalCancel := context.WithCancel(t.Context())
	defer signalCancel()
	ctx := withHotSwapStop(t.Context(), signalCtx, nil)

	done := make(chan error, 1)
	go func() { done <- runHotSwapParentHandoff(ctx, func() {}, docopt.Opts{}) }()

	// Wait briefly until the handoff is inside the drain window, then simulate
	// SIGTERM cancelling the outer signal context and let slot teardown finish.
	time.Sleep(100 * time.Millisecond)
	signalCancel()
	close(released)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("in-place handoff after stop signal: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the handoff did not finish")
	}
	if execStarted.Load() {
		t.Fatal("exec ran after a stop signal was received during the drain window")
	}
	if got := exitCode.Load(); got != 0 {
		t.Fatalf("exit code = %d, want 0", got)
	}
	select {
	case <-runReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("the run stayed blocked after the stop-aborted handoff ended")
	}
}
