package miner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// startReloadWatch runs r.watch against a fresh trigger file seeded at
// sequence 1 and returns a bump function that writes sequence 2, plus a stop
// function. The watcher is stopped by cleanup as well.
func startReloadWatch(t *testing.T, r *minerProxyReloader, interval time.Duration) (bump func(), stop func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proxy.reload")
	if err := os.WriteFile(path, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for proxyReloadWatcherActive.Load() {
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.watch(ctx, path, interval)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for !proxyReloadWatcherActive.Load() {
		if time.Now().After(deadline) {
			t.Fatal("watcher never became active")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("watcher did not stop after cancellation")
		}
	}
	t.Cleanup(stop)
	return func() {
		if err := os.WriteFile(path, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}, stop
}

func waitAtLeast(t *testing.T, got *atomic.Int64, want int64, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for got.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%s = %d, want at least %d", what, got.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A second account at an address that is already served can never be added in
// this run. The watcher must report that refusal once and mark the trigger
// handled instead of running the same reload every tick forever.
func TestReloadRefusedAddressIsHandledOnce(t *testing.T) {
	first := reloadTestSettings("198.51.100.52:443", "alice", "pw")
	second := reloadTestSettings("198.51.100.52:443", "bob", "pw")
	var reads atomic.Int64
	desired := []*connect.ProxySettings{first, second}
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		reads.Add(1)
		return desired, 0, nil
	}, nil)
	r.spawnGeneration = func(s *connect.ProxySettings, _ uint64) (context.CancelFunc, <-chan struct{}, error) {
		if err := r.reserveAddress(s); err != nil {
			return nil, nil, err
		}
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	r.seedWorker(first, func() {}, nil)

	bump, _ := startReloadWatch(t, r, 10*time.Millisecond)
	bump()
	waitAtLeast(t, &reads, 1, "desired reads")
	time.Sleep(150 * time.Millisecond)
	if got := reads.Load(); got != 1 {
		t.Fatalf("desired reads = %d after one refused reload, want 1 (handled once, not repeated every tick)", got)
	}
	if seq, _ := r.reloadSeq(); seq != 2 {
		t.Fatalf("recorded sequence = %d, want 2 after the refusal was handled", seq)
	}
}

// An operator emptying a file-backed source is refused on purpose so the pool
// is not wiped, but the empty read is transient (a truncated download or an
// editor mid-write): the watcher keeps the trigger pending and retries with
// the backoff until the file is valid again, instead of marking it handled
// and waiting for the next operator edit or the hourly reconciler.
func TestReloadEmptyProxyFileRecoversWithBackoff(t *testing.T) {
	withTempHome(t)
	sourcePath := filepath.Join(t.TempDir(), "proxies.txt")
	writeProxyFile(t, sourcePath, "# just a comment")
	if err := writeProxyState(&ProxyState{Source: sourcePath}); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int64
	pm := newProxyManager(defaultProxyManagerConfig())
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		reads.Add(1)
		launch, _, _, err := pm.desiredForReload()
		return launch, 0, err
	}, nil)
	var spawned atomic.Int64
	r.spawnGeneration = func(*connect.ProxySettings, uint64) (context.CancelFunc, <-chan struct{}, error) {
		spawned.Add(1)
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}

	bump, _ := startReloadWatch(t, r, 10*time.Millisecond)
	bump()
	waitAtLeast(t, &reads, 1, "desired reads")
	if seq, _ := r.reloadSeq(); seq != 1 {
		t.Fatalf("recorded sequence = %d, want the failed trigger still pending at 1", seq)
	}
	// The file is completed after the first refused read.
	writeProxyFile(t, sourcePath, "198.51.100.56:443:alice:pw")
	deadline := time.Now().Add(5 * time.Second)
	for spawned.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("completed proxy file never applied (%d reads)", reads.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A source that reads as empty for a moment (truncated mid-write) is a
// transient error: the failed trigger is retried with the backoff and the
// completed file is applied when it settles.
func TestReloadEmptyFileRecoversWhenFileIsCompleted(t *testing.T) {
	var reads atomic.Int64
	var ready atomic.Bool
	var spawned atomic.Int64
	settings := reloadTestSettings("198.51.100.62:443", "alice", "pw")
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		reads.Add(1)
		if !ready.Load() {
			return nil, 0, errors.New("proxy source is mid-write")
		}
		return []*connect.ProxySettings{settings}, 0, nil
	}, nil)
	r.spawnGeneration = func(s *connect.ProxySettings, _ uint64) (context.CancelFunc, <-chan struct{}, error) {
		spawned.Add(1)
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	bump, _ := startReloadWatch(t, r, 10*time.Millisecond)
	bump()
	waitAtLeast(t, &reads, 1, "desired reads")
	ready.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for spawned.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("completed file never applied: %d reads", reads.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A transient error keeps the trigger pending, but retries back off instead of
// reloading on every two second tick for as long as the failure lasts.
func TestReloadTransientErrorBacksOff(t *testing.T) {
	var reads atomic.Int64
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		reads.Add(1)
		return nil, 0, errors.New("proxy source unreadable")
	}, nil)

	bump, _ := startReloadWatch(t, r, 10*time.Millisecond)
	bump()
	waitAtLeast(t, &reads, 1, "desired reads")
	time.Sleep(250 * time.Millisecond)
	if got := reads.Load(); got > 9 {
		t.Fatalf("desired reads = %d in 250ms, want a growing wait rather than a retry every tick", got)
	}
	if seq, _ := r.reloadSeq(); seq != 1 {
		t.Fatalf("recorded sequence = %d, want the failed trigger still pending at 1", seq)
	}
}

// A retry reload whose only errors are permanent address refusals must not
// count as the retrying slot failing, and each refusal is logged once until
// the proxy list changes (with credentials redacted).
func TestRetryRefusalOnlyDoesNotCountAsFailureAndLogsOnceUntilListChanges(t *testing.T) {
	first := reloadTestSettings("198.51.100.70:443", "alice-secret-user", "alice-secret-pass")
	second := reloadTestSettings("198.51.100.70:443", "bob-secret-user", "bob-secret-pass")
	other := reloadTestSettings("198.51.100.71:443", "carol-secret-user", "carol-secret-pass")
	extra := reloadTestSettings("198.51.100.72:443", "dave-secret-user", "dave-secret-pass")

	desired := []*connect.ProxySettings{first, second, other}
	var reloads atomic.Int64
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		reloads.Add(1)
		return desired, 0, nil
	}, nil)
	r.spawnGeneration = func(s *connect.ProxySettings, _ uint64) (context.CancelFunc, <-chan struct{}, error) {
		if err := r.reserveAddress(s); err != nil {
			return nil, nil, err
		}
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	r.seedWorker(first, func() {}, nil)

	join := newSlotJoin()
	join.add()
	retrier := newProxyRetrier(t.Context(), join, func(c context.Context) error {
		_, err := r.reloadContext(c)
		return err
	})
	retrier.wait = func(int) time.Duration { return 0 }

	out := captureTlog(t, func() {
		retrier.retry(other.Key())
		waitAtLeast(t, &reloads, 1, "first retry reload")
		// A second reload with the same proxy list (e.g. another slot's retry
		// or a periodic reconcile) must not repeat the refusal.
		retrier.retry(second.Key())
		waitAtLeast(t, &reloads, 2, "second retry reload")
		join.done()
		join.wait(nil)
	})

	if got := reloads.Load(); got != 2 {
		t.Fatalf("reloads = %d, want 2 (1 per retry call, no cascading retries on refusal-only reloads)", got)
	}
	retrier.mu.Lock()
	otherAttempts := retrier.attempts[other.Key()]
	secondAttempts := retrier.attempts[second.Key()]
	retrier.mu.Unlock()
	if otherAttempts != 1 || secondAttempts != 1 {
		t.Fatalf("attempts = (other:%d, second:%d), want (1, 1)", otherAttempts, secondAttempts)
	}
	if got := strings.Count(out, "is already served by identity"); got != 1 {
		t.Fatalf("refusal log count = %d, want 1 before proxy list changes:\n%s", got, out)
	}
	if strings.Contains(out, "[proxy][retry] reload for") {
		t.Fatalf("refusal-only reload should not log a retry failure:\n%s", out)
	}
	for _, secret := range []string{"alice-secret-user", "alice-secret-pass", "bob-secret-user", "bob-secret-pass", "carol-secret-user", "carol-secret-pass"} {
		if strings.Contains(out, secret) {
			t.Fatalf("refusal log leaked secret %q:\n%s", secret, out)
		}
	}

	// A change elsewhere in the list does not repeat the refusal.
	desired = []*connect.ProxySettings{first, second, other, extra}
	outAfterChange := captureTlog(t, func() {
		_, _ = r.reloadContext(t.Context())
		_, _ = r.reloadContext(t.Context())
	})
	if got := strings.Count(outAfterChange, "is already served by identity"); got != 0 {
		t.Fatalf("refusal log count after an unrelated list change = %d, want 0:\n%s", got, outAfterChange)
	}

	// An entry that left the list and came back is new, and is logged again.
	desired = []*connect.ProxySettings{first, extra}
	_, _ = r.reloadContext(t.Context())
	desired = []*connect.ProxySettings{first, second, other, extra}
	outAfterReturn := captureTlog(t, func() {
		_, _ = r.reloadContext(t.Context())
		_, _ = r.reloadContext(t.Context())
	})
	if got := strings.Count(outAfterReturn, "is already served by identity"); got != 1 {
		t.Fatalf("refusal log count after the entry returned = %d, want 1:\n%s", got, outAfterReturn)
	}
}

// A real failure alongside a permanent refusal must still retry up to the
// attempt cap, and the retry log must report only the real failure rather than
// repeating the permanent refusal.
func TestRetryWithRealFailureNextToRefusalStillRetries(t *testing.T) {
	first := reloadTestSettings("198.51.100.75:443", "alice", "pw")
	second := reloadTestSettings("198.51.100.75:443", "bob", "pw")
	broken := reloadTestSettings("198.51.100.76:443", "carol", "pw")

	desired := []*connect.ProxySettings{first, second, broken}
	var reloads atomic.Int64
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		reloads.Add(1)
		return desired, 0, nil
	}, nil)
	r.spawnGeneration = func(s *connect.ProxySettings, _ uint64) (context.CancelFunc, <-chan struct{}, error) {
		if err := r.reserveAddress(s); err != nil {
			return nil, nil, err
		}
		if s.Key() == broken.Key() {
			return nil, nil, errors.New("synthetic spawn failure")
		}
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	r.seedWorker(first, func() {}, nil)

	join := newSlotJoin()
	retrier := newProxyRetrier(t.Context(), join, func(c context.Context) error {
		_, err := r.reloadContext(c)
		return err
	})
	retrier.wait = func(int) time.Duration { return 0 }

	out := captureTlog(t, func() {
		retrier.retry(broken.Key())
		join.wait(nil)
	})

	if got := reloads.Load(); got != proxyRetryMaxAttempts {
		t.Fatalf("reloads = %d, want %d (real failure next to refusal must still retry)", got, proxyRetryMaxAttempts)
	}
	if got := strings.Count(out, "is already served by identity"); got != 1 {
		t.Fatalf("refusal log count = %d, want 1 across all retries:\n%s", got, out)
	}
	if got := strings.Count(out, "synthetic spawn failure"); got != proxyRetryMaxAttempts {
		t.Fatalf("real failure log count = %d, want %d:\n%s", got, proxyRetryMaxAttempts, out)
	}
}
