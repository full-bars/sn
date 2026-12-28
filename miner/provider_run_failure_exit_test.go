package miner

import (
	"context"
	"sync/atomic"
	"testing"
)

// A run that ends without a stop request must exit non-zero, with or without an
// error: a service unit runs provide with Restart=on-failure, so exiting 0
// leaves the miner stopped. A signal, a control-socket shutdown and a hot swap
// handoff are the requests that keep exit 0.
func TestProviderRunFailureExitCode(t *testing.T) {
	resetHotSwapDrain := func() {
		hotSwapDrainMu.Lock()
		defer hotSwapDrainMu.Unlock()
		hotSwapDrainDone = nil
	}
	resetHotSwapDrain()
	t.Cleanup(resetHotSwapDrain)

	live := context.Background()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	// an internal cancel (a slot a reload started, the status listener) ends
	// the run with no error and leaves the signal context live
	if code, ok := providerRunFailureExitCode(live, false); !ok || code != 1 {
		t.Fatalf("an unasked end = (%d, %t), want (1, true)", code, ok)
	}
	if _, ok := providerRunFailureExitCode(canceled, false); ok {
		t.Fatal("a signalled stop asked for a failure exit")
	}

	innerCtx, innerCancel := context.WithCancel(live)
	requested := newShutdownRequestForTest(innerCancel)
	if innerCtx.Err() == nil {
		t.Fatal("shutdownFn did not cancel inner run context")
	}
	if code, ok := providerRunFailureExitCode(live, requested); ok {
		t.Fatalf("a requested control-socket shutdown asked for failure exit %d", code)
	}

	done := beginHotSwapDrain()
	finishHotSwapDrain(done)
	if code, ok := providerRunFailureExitCode(live, false); ok {
		t.Fatalf("a hot swap handoff asked for failure exit %d", code)
	}
}

func newShutdownRequestForTest(cancel context.CancelFunc) bool {
	var requested atomic.Bool
	wrapProviderShutdownFn(cancel, &requested)()
	return requested.Load()
}
