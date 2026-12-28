//go:build linux || darwin

package miner

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/clientauth"
)

type servingSlot struct {
	index     uint64
	callbacks *providerAuthenticationCallbacks
}

// Three serving slots (direct and two proxies) of one real run.
type identityRecoveryRun struct {
	fixture *providerRegistrationFixture
	serving chan servingSlot
	done    chan error
	cancel  context.CancelFunc
	slots   map[uint64]*providerAuthenticationCallbacks
}

func startIdentityRecoveryRun(t *testing.T, recovery *identityRecovery) *identityRecoveryRun {
	t.Helper()
	fixture := newProviderRegistrationFixture(t)
	fixture.serving = true
	// these slots reach serving, so their identities must not outlive the test
	// in the process-wide store
	t.Cleanup(withGlobalStore(t, filepath.Join(fixture.dir, ".client_jwts.json")))
	firstAddress, _ := newSyntheticSocksRelay(t)
	secondAddress, _ := newSyntheticSocksRelay(t)
	settings := fixture.settings(true, nil,
		&connect.ProxySettings{Network: "tcp", Address: firstAddress},
		&connect.ProxySettings{Network: "tcp", Address: secondAddress})
	settings.identityRecovery = recovery
	ctx, cancel := context.WithCancel(t.Context())
	run := &identityRecoveryRun{fixture: fixture, serving: make(chan servingSlot, 16), done: make(chan error, 1), cancel: cancel, slots: map[uint64]*providerAuthenticationCallbacks{}}
	hooks := providerRegistrationHooks{confirmationSleep: func(ctx context.Context, d time.Duration) error { return ctx.Err() }, afterCallbacks: func(index uint64, callbacks *providerAuthenticationCallbacks) {
		run.serving <- servingSlot{index: index, callbacks: callbacks}
	}}
	go func() {
		run.done <- settings.run(context.WithValue(ctx, providerRegistrationHooksKey{}, hooks), &providerRefusedWriter{})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-run.done:
		case <-time.After(60 * time.Second):
			t.Error("the provider run did not stop")
		}
	})
	for len(run.slots) < 3 {
		slot := run.next(t)
		run.slots[slot.index] = slot.callbacks
	}
	return run
}

// The timeout is only a deadlock backstop.
func (self *identityRecoveryRun) next(t *testing.T) servingSlot {
	t.Helper()
	select {
	case slot := <-self.serving:
		return slot
	case err := <-self.done:
		self.done <- err
		t.Fatal("the run ended", err)
	case <-time.After(60 * time.Second):
		t.Fatal("no slot started")
	}
	return servingSlot{}
}

func testFastRecovery() *identityRecovery {
	recovery := newIdentityRecovery()
	recovery.spacing, recovery.spacingJitter = time.Millisecond, time.Millisecond
	recovery.restartDelay, recovery.restartDelayMax = time.Millisecond, time.Millisecond
	recovery.poll = time.Millisecond
	return recovery
}

// One rejected slot among several stops alone and comes back with a new client.
func TestRejectedIdentityEndsOnlyItsSlotAndIsReplaced(t *testing.T) {
	run := startIdentityRecoveryRun(t, testFastRecovery())
	rejected := run.slots[1]
	before, err := clientauth.ReadToken(rejected.clientJwtPath)
	if err != nil {
		t.Fatal(err)
	}
	rejected.AuthLogout()
	again := run.next(t)
	if again.index != 1 {
		t.Fatal("another slot restarted", again.index)
	}
	after, err := clientauth.ReadToken(rejected.clientJwtPath)
	if err != nil || jwtClientId(after) == jwtClientId(before) {
		t.Fatal("the slot did not get a new client", err)
	}
	if _, err := os.Stat(rejected.clientJwtPath + ".rejected"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the tombstone outlived the replacement", err)
	}
	_, legacy, _, _ := run.fixture.counts()
	select {
	case slot := <-run.serving:
		t.Fatal("a second slot restarted", slot.index)
	case err := <-run.done:
		run.done <- err
		t.Fatal("the run ended", err)
	default:
	}
	if legacy != 1 {
		t.Fatal("replacement requests", legacy)
	}
}

// Without recovery the rejected slot
// stays stopped and the run keeps serving the others.
func TestRejectedIdentityWithoutRecoveryKeepsTheRun(t *testing.T) {
	run := startIdentityRecoveryRun(t, nil)
	run.slots[1].AuthLogout()
	run.slots[2].AuthLogout()
	select {
	case err := <-run.done:
		run.done <- err
		t.Fatal("one rejected identity ended the run", err)
	case <-time.After(2 * time.Second):
	}
}

// A rejected network sign-in asks once, blocks every slot's replacement and
// keeps the run. A new sign-in unblocks it.
func TestRejectedNetworkSignInBlocksReplacement(t *testing.T) {
	recovery := testFastRecovery()
	polls := make(chan struct{}, 1024)
	recovery.sleep = func(ctx context.Context, _ time.Duration) error {
		select {
		case polls <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
			return nil
		}
	}
	// installed before the run, so no recovery goroutine races the assignment
	var clockOffset atomic.Int64
	recovery.now = func() time.Time { return time.Now().Add(time.Duration(clockOffset.Load())) }
	run := startIdentityRecoveryRun(t, recovery)
	run.fixture.stateLock.Lock()
	run.fixture.status = http.StatusUnauthorized
	run.fixture.stateLock.Unlock()
	rejected := run.slots[1]
	rejected.AuthLogout()
	networkJwtPath := filepath.Join(run.fixture.dir, "jwt")
	deadline := time.After(60 * time.Second)
	for !recovery.signInRejected(networkJwtPath) {
		select {
		case <-polls:
		case err := <-run.done:
			run.done <- err
			t.Fatalf("the run ended before the sign-in rejection was recorded: %v", err)
		case <-deadline:
			t.Fatal("the sign-in rejection was not recorded")
		}
	}
	for len(polls) > 0 {
		<-polls
	}
	for i := 0; i < 20; i++ {
		select {
		case <-polls:
		case err := <-run.done:
			run.done <- err
			t.Fatalf("the run ended while the recovery worker still owed polls: %v", err)
		case <-deadline:
			t.Fatal("the recovery worker stopped polling while the sign-in is rejected")
		}
	}
	if _, legacy, _, _ := run.fixture.counts(); legacy != 1 {
		t.Fatal("a rejected sign-in was asked again", legacy)
	}
	run.fixture.stateLock.Lock()
	run.fixture.status = 0
	run.fixture.stateLock.Unlock()
	if err := clientauth.WriteToken(networkJwtPath, providerRegistrationTestToken(t, "", "signed-in-again")); err != nil {
		t.Fatal(err)
	}
	// A long hold also forces a same-ID recheck with the new sign-in.
	clockOffset.Store(int64(48 * time.Hour))
	if slot := run.next(t); slot.index != 1 {
		t.Fatal("another slot restarted", slot.index)
	}
}

// A restart requested before the device is built relaunches the slot instead
// of ending it with the canceled launch error.
func TestRecoveryRestartBeforeDeviceCreationRelaunchesSlot(t *testing.T) {
	recovery := testFastRecovery()
	fixture := newProviderRegistrationFixture(t)
	fixture.serving = true
	t.Cleanup(withGlobalStore(t, filepath.Join(fixture.dir, ".client_jwts.json")))
	settings := fixture.settings(true)
	settings.identityRecovery = recovery
	ctx, cancel := context.WithCancel(t.Context())
	launched := make(chan uint64, 4)
	var calls atomic.Int32
	var failure error
	hooks := providerRegistrationHooks{
		confirmationSleep: func(ctx context.Context, d time.Duration) error { return ctx.Err() },
		afterCallbacks: func(index uint64, callbacks *providerAuthenticationCallbacks) {
			if calls.Add(1) == 1 {
				dir := filepath.Dir(callbacks.clientJwtPath)
				if err := os.Chmod(dir, 0500); err != nil {
					t.Error(err)
				}
				callbacks.JwtRefreshed(providerRegistrationTestToken(t, "00000000-0000-0000-0000-000000000101", "refresh-failure"))
				if err := os.Chmod(dir, 0700); err != nil {
					t.Error(err)
				}
				failure = callbacks.failure()
			}
			launched <- index
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- settings.run(context.WithValue(ctx, providerRegistrationHooksKey{}, hooks), &providerRefusedWriter{})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(60 * time.Second):
			t.Error("the provider run did not stop")
		}
	})
	select {
	case <-launched:
	case err := <-done:
		t.Fatal("the run ended", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no first launch")
	}
	if failure == nil {
		t.Fatal("the init restart kept no failure")
	}
	select {
	case index := <-launched:
		if index != 0 {
			t.Fatal("another slot restarted", index)
		}
	case err := <-done:
		t.Fatal("an init restart ended the slot", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no relaunch after the init restart")
	}
}
