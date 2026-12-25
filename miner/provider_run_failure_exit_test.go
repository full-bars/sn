package miner

import (
	"context"
	"errors"
	"testing"
)

// A run error that is not a requested stop must exit non-zero: a service unit
// runs provide with Restart=on-failure, so exiting 0 leaves the miner stopped.
func TestProviderRunFailureExitCode(t *testing.T) {
	live := context.Background()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	if code, ok := providerRunFailureExitCode(errors.New("progress setup failed"), live); !ok || code != 1 {
		t.Fatalf("a run error with a live context = (%d, %t), want (1, true)", code, ok)
	}
	if _, ok := providerRunFailureExitCode(nil, live); ok {
		t.Fatal("a clean run asked for a failure exit")
	}
	if _, ok := providerRunFailureExitCode(errors.New("stopped"), canceled); ok {
		t.Fatal("a requested stop asked for a failure exit")
	}
}
