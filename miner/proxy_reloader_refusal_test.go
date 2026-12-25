package miner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
// is not wiped. That refusal cannot clear by itself either: report it once and
// wait for the operator instead of reloading every tick.
func TestReloadEmptyProxyFileRefusalIsHandledOnce(t *testing.T) {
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
