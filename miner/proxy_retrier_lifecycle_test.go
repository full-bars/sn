package miner

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func waitForCount(t *testing.T, got *atomic.Int64, want int64, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for got.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%s = %d, want at least %d", what, got.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// A slot that fails three launches stops being retried, and that single
// allowance must not last the life of the process: once the slot signs in
// again, a later outage gets its own retries. A static proxy file produces no
// other event to bring the slot back.
func TestRetryAllowanceResetsAfterASuccessfulSignIn(t *testing.T) {
	key := "198.51.100.60:443"
	var reloads atomic.Int64
	retrier := newProxyRetrier(t.Context(), newSlotJoin(), func(context.Context) error {
		reloads.Add(1)
		return errors.New("slot failed to start")
	})
	retrier.wait = func(int) time.Duration { return 0 }

	retrier.retry(key)
	waitForCount(t, &reloads, proxyRetryMaxAttempts, "reloads")
	// A further failure after the allowance is spent is not retried.
	retrier.retry(key)
	time.Sleep(50 * time.Millisecond)
	if got := reloads.Load(); got != proxyRetryMaxAttempts {
		t.Fatalf("reloads = %d after the allowance was spent, want %d", got, proxyRetryMaxAttempts)
	}

	retrier.reset(key)
	retrier.retry(key)
	waitForCount(t, &reloads, 2*proxyRetryMaxAttempts, "reloads after reset")
	time.Sleep(50 * time.Millisecond)
	if got := reloads.Load(); got != 2*proxyRetryMaxAttempts {
		t.Fatalf("reloads after reset = %d, want %d (one fresh allowance)", got, 2*proxyRetryMaxAttempts)
	}
}

// Reloading while another process holds the proxy lock is not a failed launch:
// the lock clears on its own, so it must not spend one of the three attempts.
func TestRetryDoesNotSpendAnAttemptOnAHeldProxyLock(t *testing.T) {
	key := "198.51.100.61:443"
	var reloads atomic.Int64
	retrier := newProxyRetrier(t.Context(), newSlotJoin(), func(context.Context) error {
		if reloads.Add(1) < 5 {
			return fmt.Errorf("reload aborted, running set left as-is: proxy state lock: %w", errProxyLockHeld)
		}
		return nil
	})
	retrier.wait = func(int) time.Duration { return 0 }

	retrier.retry(key)
	waitForCount(t, &reloads, 5, "reloads")
	retrier.mu.Lock()
	attempts := retrier.attempts[key]
	retrier.mu.Unlock()
	if attempts != 1 {
		t.Fatalf("attempts after five held-lock reloads = %d, want 1", attempts)
	}
}

// The pool must reconcile on its own cadence: a batch of still-desired proxies
// left out of the running set by a transient failure has no other event to
// bring it back, and the operator log tells operators an hourly pass exists.
func TestReloadReconcilerForcesPeriodicReloadTriggers(t *testing.T) {
	withTempHome(t)

	lastReloadTriggerTime.Lock()
	origTs := lastReloadTriggerTime.ts
	origPending := lastReloadTriggerTime.pending
	lastReloadTriggerTime.ts = time.Time{}
	lastReloadTriggerTime.Unlock()

	origInterval := reconciliationReloadInterval
	reconciliationReloadInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runReloadReconciler(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("runReloadReconciler did not return after context cancellation")
		}
		reconciliationReloadInterval = origInterval
		lastReloadTriggerTime.Lock()
		lastReloadTriggerTime.ts = origTs
		lastReloadTriggerTime.pending = origPending
		lastReloadTriggerTime.Unlock()
	})

	path, err := proxyReloadPath()
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		seq, _ := readReloadSeq(path)
		if seq >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("runReloadReconciler wrote no reload trigger before the deadline")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
