package miner

import (
	"context"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
)

// stallStateWrites holds a lock that a last write takes, which is how a state
// disk that stopped answering looks to the exit. Calls added to the returned
// group are waited for once the stall has ended.
func stallStateWrites(t *testing.T, lock func(), unlock func()) *sync.WaitGroup {
	t.Helper()
	oldBudget := hotSwapAbandonWriteBudget
	hotSwapAbandonWriteBudget = 100 * time.Millisecond
	calls := &sync.WaitGroup{}
	lock()
	t.Cleanup(func() {
		unlock()
		calls.Wait()
		abandonWritesRunning.Wait()
		hotSwapAbandonWriteBudget = oldBudget
	})
	return calls
}

// returnsDespiteStall fails when call waits for the stalled write.
func returnsDespiteStall(t *testing.T, calls *sync.WaitGroup, call func()) {
	t.Helper()
	done := make(chan struct{})
	calls.Add(1)
	go func() {
		defer calls.Done()
		defer close(done)
		call()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("the stalled state disk held the call")
	}
}

func TestHotswapRecordDoesNotWaitForAStalledDisk(t *testing.T) {
	testExtenderState(t)
	// registered before the stall, so it runs after the abandoned write ends
	oldRing := globalAuditRing
	t.Cleanup(func() { globalAuditRing = oldRing })
	globalAuditRing = &AuditRing{path: t.TempDir() + "/audit.json"}
	calls := stallStateWrites(t, auditPersistMu.Lock, auditPersistMu.Unlock)
	returnsDespiteStall(t, calls, recordHotSwapAndFlush)
}

func TestCleanExitDoesNotWaitForAStalledDisk(t *testing.T) {
	testExtenderState(t)
	store := persistentErrorStore()
	calls := stallStateWrites(t, store.flushMu.Lock, store.flushMu.Unlock)
	returnsDespiteStall(t, calls, func() { finishControlRun("clean") })
}

// The counters are the largest loss of an exit that runs out of time, so a
// later step that stalls must not keep them from the disk.
func TestCleanExitWritesTheCountersBeforeAStalledStep(t *testing.T) {
	testExtenderState(t)
	// registered before the stall, so it runs after the abandoned write ends
	oldRing := globalAuditRing
	t.Cleanup(func() { globalAuditRing = oldRing })
	globalAuditRing = &AuditRing{path: t.TempDir() + "/audit.json"}
	useRestoredCounterStore(t)
	store := t.TempDir() + "/" + metricsCounterStoreName
	metricsCounters.arm(store)
	calls := stallStateWrites(t, auditPersistMu.Lock, auditPersistMu.Unlock)
	returnsDespiteStall(t, calls, func() { finishControlRun("clean") })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(store); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the stalled step kept the counters from the disk")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The in-place handoff has already yielded its slots when it writes the last
// state, so a stalled write leaves nothing serving unless the exec goes ahead.
func TestContainerExecGoesAheadOnAStalledDisk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the in-place container handoff is not reachable on Windows")
	}
	for name, stall := range map[string]func() (func(), func()){
		"error counts": func() (func(), func()) {
			store := persistentErrorStore()
			return store.flushMu.Lock, store.flushMu.Unlock
		},
		"lifetime totals": func() (func(), func()) {
			return lifetimeStore.mu.Lock, lifetimeStore.mu.Unlock
		},
	} {
		t.Run(name, func(t *testing.T) {
			testExtenderState(t)
			resetLifetimeFoldState(t)
			resetRetentionEventWriterForTest(t)
			lifetimeStore.initialize()
			uniqueClients.initialize()

			execed := make(chan struct{})
			containerHandoffForTest(t, func() {}, func() error {
				close(execed)
				return nil
			})
			lock, unlock := stall()
			calls := stallStateWrites(t, lock, unlock)
			returnsDespiteStall(t, calls, func() {
				if err := runHotSwapParentHandoff(context.Background(), func() {}, docopt.Opts{}); err != nil {
					t.Errorf("in-place handoff: %v", err)
				}
			})
			select {
			case <-execed:
			default:
				t.Error("execve did not run")
			}
		})
	}
}
