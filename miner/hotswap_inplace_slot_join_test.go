package miner

import (
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
)

// waitDrained is the in-place handoff's ordering point. It must report the
// drain only once every registered worker has released the join, and it must
// return within its bound when one does not.
func TestSlotJoinWaitDrainedReportOnlyAfterTheWorkersFinish(t *testing.T) {
	join := newSlotJoin()
	if !join.add() {
		t.Fatal("join refused the worker")
	}
	if join.waitDrained(0) {
		t.Fatal("waitDrained reported a drained join with a worker still running")
	}
	if join.waitDrained(20 * time.Millisecond) {
		t.Fatal("waitDrained reported a drained join after its bound with a worker still running")
	}
	join.done()
	if !join.waitDrained(0) {
		t.Fatal("waitDrained did not report the drained join")
	}
}

// The in-place handoff must wait for the slots' teardown before its final
// lifetime flush. The wait is what carries a slot's last fold into the store:
// the fold runs after the transports close, in the worker's defer, and execve
// discards whatever the flush did not write. End to end the two run on
// different goroutines, so this pins the call site order and the wait itself
// is pinned by TestSlotJoinWaitDrainedReportOnlyAfterTheWorkersFinish.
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
	wait := strings.Index(branch, "awaitSlotTeardownForHandoff(hotSwapSlotTeardownWait)")
	flush := strings.Index(branch, "flushLifetimeForHandoff()")
	if yield < 0 || wait < 0 || flush < 0 {
		t.Fatalf("the in-place branch is missing a step: yield=%d wait=%d flush=%d", yield, wait, flush)
	}
	if !(yield < wait && wait < flush) {
		t.Fatalf("the in-place branch runs its steps out of order: yield=%d wait=%d flush=%d", yield, wait, flush)
	}
}

// What a lost fold costs: the in-place handoff replaced the image with the
// slot's final traffic still in memory. The worker here stands in for a slot:
// the yield cancels it, its teardown folds the bytes it counted, and only then
// does it release the join. The exec must see the fold flushed.
func TestContainerExecFlushesTheSlotTeardownFold(t *testing.T) {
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

	join := newSlotJoin()
	publishHandoffSlotJoin(join)
	t.Cleanup(func() { publishHandoffSlotJoin(nil) })
	if !join.add() {
		t.Fatal("join refused the worker")
	}

	var folded atomic.Bool
	release := make(chan struct{})
	go func() {
		defer join.done()
		<-release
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
	unreg := RegisterCoordinatorCloser(func() { close(release) })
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
