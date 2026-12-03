package miner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

// The drain select reads the candidate's exit once. The final lifetime flush
// retries, so the candidate can exit after that read, and the parent used to
// take the clean exit(0) path once a retry succeeded: nothing was serving, and
// a Restart=on-failure unit stayed down until an operator acted.
func TestHandoffDrainParentExitsNonZeroWhenTheCandidateDiesDuringFlushRetries(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetRetentionEventWriterForTest(t)
	ResetHotSwapStateForTest()
	t.Cleanup(ResetHotSwapStateForTest)
	lifetimeStore.initialize()
	uniqueClients.initialize()
	lifetimeStore.AddTraffic(500, 1200)

	// Keep the flush failing until the candidate's exit is visible. One
	// interval past the timeout, the handoff fallback publishes a journal, and
	// that rename is where the test sees the retry loop running.
	origRetry, origTimeout := lifetimeHandoffFlushRetry, lifetimeHandoffFlushTimeout
	lifetimeHandoffFlushRetry, lifetimeHandoffFlushTimeout = 5*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { lifetimeHandoffFlushRetry, lifetimeHandoffFlushTimeout = origRetry, origTimeout })

	// The candidate's exit is a channel this test sends on, so "the candidate
	// exited during the retries" is a fact of the test, not a race.
	exits := make(chan error, 1)
	origMonitor := monitorCandidateExitFunc
	monitorCandidateExitFunc = func(string, func() error) <-chan error { return exits }
	t.Cleanup(func() { monitorCandidateExitFunc = origMonitor })

	origOpen, origClientOpen, origRename, origExit := lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename, exitFunc
	t.Cleanup(func() {
		lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename = origOpen, origClientOpen, origRename
	})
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
	cancel() // the drain select must not wait out the 30s window
	done := handoffDrainParent(ctx, func() {}, &HotswapParentSession{childCmd: &exec.Cmd{}}, os.Getpid())
	// Join the drain before the hooks are restored. Cleanups run in reverse
	// registration order, so this one runs before the hook cleanup above: a
	// t.Fatal below leaves the drain retrying, and a restored exitFunc
	// (os.Exit) would end the test process before the failure is reported. The
	// bound makes a stuck drain fail the test instead of hanging it.
	t.Cleanup(func() {
		allow.Store(true)
		select {
		case <-done:
			exitFunc = origExit
		case <-time.After(5 * time.Second):
			// exitFunc stays the stub: the drain is still running and will call it.
			t.Errorf("the drain goroutine did not finish")
		}
	})

	deadline := time.After(5 * time.Second)
	for attempts.Load() == 0 {
		select {
		case <-deadline:
			allow.Store(true)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
			t.Fatal("the final flush did not start retrying")
		case <-time.After(2 * time.Millisecond):
		}
	}
	// The drain select has returned. Now the candidate exits, during the
	// retries, and the next attempt succeeds.
	exits <- errors.New("candidate exited")
	allow.Store(true)

	select {
	case code := <-exited:
		if code == 0 {
			<-done
			t.Fatal("parent exited cleanly with a dead candidate: nothing serves and systemd would not restart the unit")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain never reached its exit")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain goroutine did not finish")
	}
}
