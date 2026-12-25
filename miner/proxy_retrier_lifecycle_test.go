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
// again and serves for the minimum period, a later outage gets its own
// retries. A static proxy file produces no other event to bring the slot back.
func TestRetryAllowanceResetsAfterASuccessfulSignIn(t *testing.T) {
	key := "198.51.100.60:443"
	var reloads atomic.Int64
	now := time.Now()
	retrier := newProxyRetrier(t.Context(), newSlotJoin(), func(context.Context) error {
		reloads.Add(1)
		return errors.New("slot failed to start")
	})
	retrier.now = func() time.Time { return now }
	retrier.wait = func(int) time.Duration { return 0 }

	retrier.retry(key)
	waitForCount(t, &reloads, proxyRetryMaxAttempts, "reloads")
	// A further failure after the allowance is spent is not retried.
	retrier.retry(key)
	time.Sleep(50 * time.Millisecond)
	if got := reloads.Load(); got != proxyRetryMaxAttempts {
		t.Fatalf("reloads = %d after the allowance was spent, want %d", got, proxyRetryMaxAttempts)
	}

	// The sign-in is recorded at reset; the worker then serves past the
	// minimum and fails, which is what restores the allowance.
	retrier.reset(key)
	now = now.Add(proxyRetryMinServeTime + time.Second)
	retrier.retry(key)
	waitForCount(t, &reloads, 2*proxyRetryMaxAttempts, "reloads after reset")
	time.Sleep(50 * time.Millisecond)
	if got := reloads.Load(); got != 2*proxyRetryMaxAttempts {
		t.Fatalf("reloads after reset = %d, want %d (one fresh allowance)", got, 2*proxyRetryMaxAttempts)
	}
}

// A slot that signs in and then fails before serving for the minimum period is
// still the same failing launch: the sign-in must not restore the allowance
// and loop the whole pool reload forever.
func TestRetryStaysBoundedWhenFailureFollowsSignIn(t *testing.T) {
	key := "198.51.100.62:443"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	join := newSlotJoin()
	join.add()
	var reloads atomic.Int64
	var p *proxyRetrier
	p = newProxyRetrier(ctx, join, func(context.Context) error {
		reloads.Add(1)
		p.reset(key) // run.go: the slot signed in
		p.retry(key) // run.go: the same worker then returned an error
		return nil
	})
	p.wait = func(int) time.Duration { return time.Millisecond }
	p.retry(key)
	time.Sleep(200 * time.Millisecond)
	if n := reloads.Load(); n > proxyRetryMaxAttempts {
		t.Fatalf("reloads = %d, want at most %d", n, proxyRetryMaxAttempts)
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

// A held proxy lock is not a failed launch, but its retry wait must still grow
// and cap: a lock held for up to an hour must not be polled every few seconds
// forever.
func TestHeldLockRetryWaitGrowsAndIsCapped(t *testing.T) {
	retrier := newProxyRetrier(t.Context(), newSlotJoin(), func(context.Context) error { return nil })
	for _, tc := range []struct {
		try  int
		want time.Duration
	}{
		{1, time.Second},
		{2, 2 * time.Second},
		{4, 8 * time.Second},
		{7, time.Minute},
		{100, time.Minute},
	} {
		if got := retrier.lockDelay(tc.try); got != tc.want {
			t.Fatalf("lockDelay(%d) = %s, want %s", tc.try, got, tc.want)
		}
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
