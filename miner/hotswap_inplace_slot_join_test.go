package miner

import (
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
)

// The in-place handoff's ordering point: it must not report every slot
// finished while a launch is still tearing down, and it must return within its
// bound when one never does.
func TestAwaitSlotFoldsForHandoffWaitsForTheSlotTeardown(t *testing.T) {
	slotFoldPending.Add(1)
	released := false
	t.Cleanup(func() {
		if !released {
			slotFoldPending.Add(-1)
		}
	})
	done := make(chan struct{})
	go func() {
		awaitSlotFoldsForHandoff(5 * time.Second)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("the wait returned while a slot was still tearing down")
	case <-time.After(20 * time.Millisecond):
	}
	slotFoldPending.Add(-1)
	released = true
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not return after the last slot finished teardown")
	}

	// A slot that ignores its cancel must not hold the handoff open forever.
	slotFoldPending.Add(1)
	t.Cleanup(func() { slotFoldPending.Add(-1) })
	bounded := make(chan struct{})
	go func() {
		awaitSlotFoldsForHandoff(20 * time.Millisecond)
		close(bounded)
	}()
	select {
	case <-bounded:
	case <-time.After(5 * time.Second):
		t.Fatal("the bounded wait never returned with a stuck slot")
	}
}

// The in-place handoff must wait for the slots' teardown before its final
// lifetime flush. The wait is what carries a slot's last fold into the store:
// the fold runs after the transports close, in the worker's defer, and execve
// discards whatever the flush did not write. End to end the two run on
// different goroutines, so this pins the call site order and the wait itself
// is pinned by TestAwaitSlotFoldsForHandoffWaitsForTheSlotTeardown.
func TestInPlaceHandoffDrainsSlotTeardownBeforeTheFinalFlush(t *testing.T) {
	source, err := os.ReadFile("hotswap.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	start := strings.Index(text, "preparing in-place execve")
	if start < 0 {
		t.Fatal("the in-place execve branch is not in hotswap.go")
	}
	branch := text[start:]
	if end := strings.Index(branch, "syscall.Exec failed"); end >= 0 {
		branch = branch[:end]
	}
	yield := strings.Index(branch, "yieldCoordinatorSession()")
	wait := strings.Index(branch, "awaitSlotFoldsForHandoff(hotSwapSlotTeardownWait)")
	flush := strings.Index(branch, "flushLifetimeForHandoff()")
	if yield < 0 || wait < 0 || flush < 0 {
		t.Fatalf("the in-place branch is missing a step: yield=%d wait=%d flush=%d", yield, wait, flush)
	}
	if !(yield < wait && wait < flush) {
		t.Fatalf("the in-place branch runs its steps out of order: yield=%d wait=%d flush=%d", yield, wait, flush)
	}
}

// What a lost fold costs: the in-place handoff replaced the image with the
// slot's final traffic still in memory. The goroutine here stands in for a
// slot launch: the yield cancels it, its teardown folds the bytes it counted,
// and only then does it leave the pending count. The exec must see the fold
// flushed.
func TestContainerExecFlushesTheSlotTeardownFold(t *testing.T) {
	if runtime.GOOS == "windows" {
		// runHotSwapParentHandoff returns the unsupported-platform error
		// before the container branch is reached, so this test can never run
		// there. The wait tests above stay portable.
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
	var folded atomic.Bool
	go func() {
		defer slotFoldPending.Add(-1)
		<-released
		lifetimeStore.AddTraffic(500, 1200)
		folded.Store(true)
	}()

	var flushSawFold atomic.Bool
	containerHandoffForTest(t, func() {}, func() error {
		lifetimeStore.mu.Lock()
		dirty := lifetimeStore.dirty
		lifetimeStore.mu.Unlock()
		flushSawFold.Store(folded.Load() && !dirty)
		return nil
	})
	unreg := RegisterCoordinatorCloser(func() { close(released) })
	t.Cleanup(unreg)

	if err := runHotSwapParentHandoff(t.Context(), func() {}, docopt.Opts{}); err != nil {
		t.Fatalf("in-place handoff: %v", err)
	}
	if !folded.Load() {
		t.Fatal("the slot's teardown never handled the yield")
	}
	if !flushSawFold.Load() {
		t.Fatal("the final flush ran before the slot's teardown fold, which execve would have discarded")
	}
}
