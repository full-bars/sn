package miner

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

// A run error that is not a requested stop must exit non-zero: a service unit
// runs provide with Restart=on-failure, so exiting 0 leaves the miner stopped.
// A control-socket shutdown cancels only the inner run context while the outer
// signal context is still live, so it must still exit 0 even when a slot
// returned an error.
func TestProviderRunFailureExitCode(t *testing.T) {
	live := context.Background()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	if code, ok := providerRunFailureExitCode(errors.New("progress setup failed"), live, false); !ok || code != 1 {
		t.Fatalf("a run error with a live context = (%d, %t), want (1, true)", code, ok)
	}
	if _, ok := providerRunFailureExitCode(nil, live, false); ok {
		t.Fatal("a clean run asked for a failure exit")
	}
	if _, ok := providerRunFailureExitCode(errors.New("stopped"), canceled, false); ok {
		t.Fatal("a requested stop asked for a failure exit")
	}

	innerCtx, innerCancel := context.WithCancel(live)
	var shutdownRequested atomic.Bool
	shutdownFn := wrapProviderShutdownFn(innerCancel, &shutdownRequested)
	shutdownFn()
	if innerCtx.Err() == nil {
		t.Fatal("shutdownFn did not cancel inner run context")
	}
	if live.Err() != nil {
		t.Fatal("outer context should still be live")
	}
	if !shutdownRequested.Load() {
		t.Fatal("shutdownFn did not record shutdownRequested")
	}
	if code, ok := providerRunFailureExitCode(errors.New("slot auth failed"), live, shutdownRequested.Load()); ok {
		t.Fatalf("a requested control-socket shutdown asked for failure exit %d", code)
	}
}
