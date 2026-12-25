package miner

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/miner/bandwidth"
)

func publishReloadTestClients(t *testing.T, key string, clients int64) *bandwidth.ProxyBandwidth {
	t.Helper()
	resetLifetimeFoldState(t)
	resetProxyEarnBandwidthForTest()
	t.Cleanup(resetProxyEarnBandwidthForTest)
	bw := &bandwidth.ProxyBandwidth{}
	bw.Clients.Store(clients)
	publishProxyEarnBandwidth(key, bw)
	return bw
}

// A removed proxy with a live client must keep serving until that client
// leaves: cutting it at the reload drops the session. Once idle it is retired.
func TestReloadDrainsRemovedProxyBeforeCancelling(t *testing.T) {
	settings := reloadTestSettings("198.51.100.90:443", "alice", "pw")
	key := settings.Key()
	bw := publishReloadTestClients(t, key, 1)

	prevInterval := minerDrainPollInterval
	minerDrainPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { minerDrainPollInterval = prevInterval })

	var desired []*connect.ProxySettings
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		return desired, 0, nil
	}, nil)
	r.spawnGeneration = func(*connect.ProxySettings, uint64) (context.CancelFunc, <-chan struct{}, error) {
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	cancelled := make(chan struct{})
	var once sync.Once
	r.seedWorker(settings, func() { once.Do(func() { close(cancelled) }) }, nil)

	summary, err := r.reload()
	if err != nil {
		t.Fatal(err)
	}
	if summary.Removed != 1 {
		t.Fatalf("summary = %s, want removed 1", summary)
	}
	select {
	case <-cancelled:
		t.Fatal("removed proxy with a live client was cancelled at once")
	case <-time.After(60 * time.Millisecond):
	}
	if keys := r.runningKeys(); len(keys) != 1 || keys[0] != key {
		t.Fatalf("running = %v, want the draining identity still serving", keys)
	}

	bw.Clients.Store(0)
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("removed proxy was not cancelled after its last client left")
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(r.runningKeys()) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("running = %v after the drain finished, want empty", r.runningKeys())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Rotation at the same address replaces live credentials: one identity must
// never hold two platform sessions, so the old slot is cancelled at once even
// with clients connected.
func TestReloadRotationStillCancelsAProxyWithClients(t *testing.T) {
	old := reloadTestSettings("198.51.100.91:443", "alice", "old-secret")
	updated := reloadTestSettings("198.51.100.91:443", "alice", "new-secret")
	publishReloadTestClients(t, old.Key(), 1)

	desired := []*connect.ProxySettings{updated}
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		return desired, 0, nil
	}, nil)
	r.spawnGeneration = func(*connect.ProxySettings, uint64) (context.CancelFunc, <-chan struct{}, error) {
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	cancelled := make(chan struct{})
	var once sync.Once
	r.seedWorker(old, func() { once.Do(func() { close(cancelled) }) }, nil)

	summary, err := r.reload()
	if err != nil {
		t.Fatal(err)
	}
	if summary.Rotated != 1 {
		t.Fatalf("summary = %s, want rotated 1", summary)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("rotation did not cancel the old slot while it had clients")
	}
}

// A source that drops and re-adds an identity while its clients are draining
// keeps the slot that is already serving it: no second worker, no interruption.
func TestReloadReAddedWhileDrainingKeepsTheSlot(t *testing.T) {
	settings := reloadTestSettings("198.51.100.92:443", "alice", "pw")
	key := settings.Key()
	bw := publishReloadTestClients(t, key, 1)

	prevInterval := minerDrainPollInterval
	minerDrainPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { minerDrainPollInterval = prevInterval })

	var desired []*connect.ProxySettings
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		return desired, 0, nil
	}, nil)
	spawned := 0
	r.spawnGeneration = func(*connect.ProxySettings, uint64) (context.CancelFunc, <-chan struct{}, error) {
		spawned++
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	cancelled := make(chan struct{})
	var once sync.Once
	r.seedWorker(settings, func() { once.Do(func() { close(cancelled) }) }, nil)

	if _, err := r.reload(); err != nil {
		t.Fatal(err)
	}
	desired = []*connect.ProxySettings{settings}
	summary, err := r.reload()
	if err != nil {
		t.Fatal(err)
	}
	if summary.Unchanged != 1 || summary.Added != 0 || spawned != 0 {
		t.Fatalf("summary = %s, spawned = %d; want the draining slot kept unchanged", summary, spawned)
	}
	bw.Clients.Store(0)
	select {
	case <-cancelled:
		t.Fatal("a re-added identity was cancelled after its drain was called off")
	case <-time.After(60 * time.Millisecond):
	}
	if keys := r.runningKeys(); len(keys) != 1 || keys[0] != key {
		t.Fatalf("running = %v, want the re-added identity kept", keys)
	}
}
