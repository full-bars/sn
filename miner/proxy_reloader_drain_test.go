package miner

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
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

// A changed username at a live address is a removal of the old identity plus
// an addition of the new one. Draining the old identity would keep the
// address claim and the replacement would be refused, so the old slot must
// retire at once and the new identity start in the same reload.
func TestReloadUsernameChangeAtLiveAddressAppliesAtOnce(t *testing.T) {
	old := reloadTestSettings("198.51.100.93:443", "alice", "pw")
	next := reloadTestSettings("198.51.100.93:443", "bob", "pw")
	publishReloadTestClients(t, old.Key(), 1)

	prevInterval := minerDrainPollInterval
	minerDrainPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { minerDrainPollInterval = prevInterval })

	var spawned atomic.Int64
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		return []*connect.ProxySettings{next}, 0, nil
	}, nil)
	r.spawnGeneration = func(s *connect.ProxySettings, _ uint64) (context.CancelFunc, <-chan struct{}, error) {
		if err := r.reserveAddress(s); err != nil {
			return nil, nil, err
		}
		spawned.Add(1)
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
	if summary.Removed != 1 || summary.Added != 1 {
		t.Fatalf("summary = %s, want removed 1 and added 1", summary)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("the replaced identity with clients was not cancelled at once")
	}
	if spawned.Load() != 1 {
		t.Fatalf("replacement spawned %d times, want 1", spawned.Load())
	}
	if keys := r.runningKeys(); len(keys) != 1 || keys[0] != next.Key() {
		t.Fatalf("running = %v, want the replacement identity", keys)
	}
}

// A draining slot must not block a replacement identity at the same address.
// The drain keeps the address claim; when another identity wants that address
// the old slot has to retire in the same reload so the replacement can start.
func TestReloadReplacementAtDrainingAddressAppliesAtOnce(t *testing.T) {
	old := reloadTestSettings("198.51.100.97:443", "alice", "pw")
	next := reloadTestSettings("198.51.100.97:443", "bob", "pw")
	bw := publishReloadTestClients(t, old.Key(), 1)

	prevInterval := minerDrainPollInterval
	minerDrainPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { minerDrainPollInterval = prevInterval })

	var desired []*connect.ProxySettings
	var spawned atomic.Int64
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		return desired, 0, nil
	}, nil)
	r.spawnGeneration = func(s *connect.ProxySettings, _ uint64) (context.CancelFunc, <-chan struct{}, error) {
		if err := r.reserveAddress(s); err != nil {
			return nil, nil, err
		}
		spawned.Add(1)
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	cancelled := make(chan struct{})
	var once sync.Once
	r.seedWorker(old, func() { once.Do(func() { close(cancelled) }) }, nil)

	// First reload removes the identity with clients: it drains and keeps
	// the address claim.
	if _, err := r.reload(); err != nil {
		t.Fatal(err)
	}
	if keys := r.runningKeys(); len(keys) != 1 || keys[0] != old.Key() {
		t.Fatalf("running = %v, want the draining identity", keys)
	}
	select {
	case <-cancelled:
		t.Fatal("draining identity was cancelled before a replacement appeared")
	default:
	}

	// Second reload puts a different identity at the same address while the
	// old one is still draining.
	desired = []*connect.ProxySettings{next}
	summary, err := r.reload()
	if err != nil {
		t.Fatalf("reload while draining at the same address: %v", err)
	}
	if summary.Removed != 1 || summary.Added != 1 || summary.Skipped != 0 {
		t.Fatalf("summary = %s, want removed 1 and added 1", summary)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("draining identity was not retired for the replacement at its address")
	}
	if spawned.Load() != 1 {
		t.Fatalf("replacement spawned %d times, want 1", spawned.Load())
	}
	if keys := r.runningKeys(); len(keys) != 1 || keys[0] != next.Key() {
		t.Fatalf("running = %v, want the replacement identity", keys)
	}
	if len(r.draining) != 0 {
		t.Fatalf("draining = %v after the replacement started, want empty", r.draining)
	}
	bw.Clients.Store(0)
}

// A draining proxy still carries its existing client's new flows: the dial
// seam must not refuse them, or an open VPN session loses every new TCP
// connection and UDP flow the moment its proxy is removed.
func TestReloadDrainingProxyStillServesNewClientFlows(t *testing.T) {
	settings := reloadTestSettings("198.51.100.98:443", "alice", "pw")
	key := settings.Key()
	bw := publishReloadTestClients(t, key, 1)

	prevInterval := minerDrainPollInterval
	minerDrainPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { minerDrainPollInterval = prevInterval })

	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		return nil, 0, nil
	}, nil)
	r.spawnGeneration = func(*connect.ProxySettings, uint64) (context.CancelFunc, <-chan struct{}, error) {
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	r.seedWorker(settings, func() {}, nil)
	if _, err := r.reload(); err != nil {
		t.Fatal(err)
	}
	if keys := r.runningKeys(); len(keys) != 1 || keys[0] != key {
		t.Fatalf("running = %v, want the draining identity", keys)
	}

	newConn := func() (net.Conn, error) {
		client, server := net.Pipe()
		server.Close()
		return client, nil
	}
	wrapped := bandwidth.WrapDialContextSettings(&connect.DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return newConn() },
		PacketDial:  func(context.Context, string, string) (net.Conn, error) { return newConn() },
	}, bw, settings.Address)
	conn, err := wrapped.DialContext(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatalf("new TCP flow on a draining proxy: %v", err)
	}
	conn.Close()
	packetConn, err := wrapped.PacketDial(context.Background(), "udp", "example.com:53")
	if err != nil {
		t.Fatalf("new UDP flow on a draining proxy: %v", err)
	}
	packetConn.Close()

	bw.Clients.Store(0)
	deadline := time.Now().Add(2 * time.Second)
	for len(r.runningKeys()) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("running = %v after the drain finished, want empty", r.runningKeys())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A drained identity's worker can exit on its own while the drain mark is set.
// The mark must go with it, or a later removal of the re-added identity sees
// the stale mark and skips the cancel.
func TestReloadRemovalAfterDrainingWorkerExited(t *testing.T) {
	settings := reloadTestSettings("198.51.100.96:443", "alice", "pw")
	bw := publishReloadTestClients(t, settings.Key(), 1)

	prevInterval := minerDrainPollInterval
	minerDrainPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { minerDrainPollInterval = prevInterval })

	var desired []*connect.ProxySettings
	var spawned atomic.Int64
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		return desired, 0, nil
	}, nil)
	r.spawnGeneration = func(s *connect.ProxySettings, _ uint64) (context.CancelFunc, <-chan struct{}, error) {
		if err := r.reserveAddress(s); err != nil {
			return nil, nil, err
		}
		spawned.Add(1)
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	generation := r.seedGeneration(settings, func() {}, nil)
	if _, err := r.reload(); err != nil {
		t.Fatal(err)
	}
	if !r.workerExited(settings.Key(), generation) {
		t.Fatal("worker exit not recorded")
	}
	bw.Clients.Store(0)
	time.Sleep(50 * time.Millisecond)
	desired = []*connect.ProxySettings{settings}
	if _, err := r.reload(); err != nil {
		t.Fatal(err)
	}
	desired = nil
	summary, err := r.reload()
	if err != nil {
		t.Fatal(err)
	}
	if keys := r.runningKeys(); len(keys) != 0 {
		t.Fatalf("removed idle identity still running (%s)", summary)
	}
}

// A drain can end long after the reload that started it. When it does, the
// desired set is reconciled again so an identity desired but not running is
// started without waiting for an unrelated trigger.
func TestReloadDrainEndReconcilesDesiredNotRunning(t *testing.T) {
	old := reloadTestSettings("198.51.100.94:443", "alice", "pw")
	next := reloadTestSettings("198.51.100.95:443", "bob", "pw")
	bw := publishReloadTestClients(t, old.Key(), 1)

	prevInterval := minerDrainPollInterval
	minerDrainPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { minerDrainPollInterval = prevInterval })

	var desired []*connect.ProxySettings
	var spawned atomic.Int64
	r := newMinerProxyReloader(func() ([]*connect.ProxySettings, int, error) {
		return desired, 0, nil
	}, nil)
	r.spawnGeneration = func(s *connect.ProxySettings, _ uint64) (context.CancelFunc, <-chan struct{}, error) {
		if err := r.reserveAddress(s); err != nil {
			return nil, nil, err
		}
		spawned.Add(1)
		done := make(chan struct{})
		close(done)
		return func() {}, done, nil
	}
	r.seedWorker(old, func() {}, nil)
	if _, err := r.reload(); err != nil {
		t.Fatal(err)
	}
	if keys := r.runningKeys(); len(keys) != 1 || keys[0] != old.Key() {
		t.Fatalf("running = %v, want the draining identity kept", keys)
	}

	// The desired set grows with no reload trigger behind it.
	desired = []*connect.ProxySettings{next}
	bw.Clients.Store(0)

	deadline := time.Now().Add(3 * time.Second)
	for spawned.Load() != 1 || len(r.runningKeys()) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("drain end did not reconcile the desired set: spawned = %d, running = %v", spawned.Load(), r.runningKeys())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if keys := r.runningKeys(); keys[0] != next.Key() {
		t.Fatalf("running = %v, want the desired identity", keys)
	}
}
