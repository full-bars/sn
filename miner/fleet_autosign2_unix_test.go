//go:build unix

package miner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urfoundation/sn/crv4"
	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
)

func fleetReviewNet(t *testing.T) string {
	t.Helper()
	return fleetAutoNetworkId
}

// Finding 1: the miner's wallet check is re-read after the work request.
func TestMinerFleetRechecksWalletCheckAfterFetchingWork(t *testing.T) {
	seed, clientKey := fleetAutoKey(t)
	stateDir, err := providerStateDir()
	if err != nil {
		t.Fatal(err)
	}
	server := newFleetAutoServer(t)
	server.offer(fleetAutoClientA, fleetAutoWork(t, fleetAutoSeed(0x51), fleetAutoSeed(0x71), fleetAutoClientA, clientKey, 2, true))
	device := fleetAutoDevice(t, server, fleetAutoClientA, seed)
	device.SetExpectedColdkey(func() (*sdk.SaltedColdkeyHash, error) {
		return loadProviderFleetExpectedColdkey(stateDir)
	})
	walletPath := filepath.Join(stateDir, providerFleetStateDirName, providerFleetPayoutWalletFile)
	if err := os.MkdirAll(filepath.Dir(walletPath), 0700); err != nil {
		t.Fatal(err)
	}
	var keyB [32]byte
	keyB[0] = 0x42
	hashB, err := sdk.HashColdkey(keyB)
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := json.Marshal(hashB)
	if err != nil {
		t.Fatal(err)
	}
	var writeOnce sync.Once
	server.beforeAnswer = func(client, path string) {
		if path != "/sn/fleet/device" {
			return
		}
		writeOnce.Do(func() {
			if err := os.WriteFile(walletPath, rawB, 0600); err != nil {
				t.Error(err)
			}
		})
	}
	result, err := device.CheckSync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != sdk.SnFleetDeviceActionRefused || result.RefusalCode != sdk.SnFleetRefusalColdkeyChanged {
		t.Fatalf("expected configured-check refusal, got %+v", result)
	}
	for _, sent := range server.signaturesOf(fleetAutoClientA) {
		if sent["client_signature"] != "" {
			t.Fatalf("sent a signature under stale policy: %+v", sent)
		}
	}
	statePath := filepath.Join(stateDir, providerFleetStateDirName, fleetAutoClientA+".json")
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("saved a pin under stale policy: %v", err)
	}
}

// Finding 2: an unreadable sibling state is rejected even when a clean pin sorts first.
func TestMinerFleetSiblingScanRejectsUnreadableAfterACleanPin(t *testing.T) {
	dir := fleetHardeningDir(t)
	net := fleetReviewNet(t)
	validPath := fleetHardeningStatePath(dir, fleetAutoClientA)
	fleetHardeningPinnedState(t, validPath, fleetAutoClientA, net, false)
	brokenPath := fleetHardeningStatePath(dir, fleetAutoClientB)
	if err := os.MkdirAll(filepath.Dir(brokenPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brokenPath, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	pin, err := loadProviderFleetSiblingColdkeyPins(dir, fleetAutoId(t, "00000000-0000-0000-0000-0000000000ff"), fleetAutoId(t, net))
	if err == nil {
		t.Fatalf("expected unreadable sibling state to fail the scan, got pin %+v", pin)
	}
}

// Finding 2: first pin scans and commits under one lock shared by writers.
func TestMinerFleetPinLockSerializesWriters(t *testing.T) {
	dir := fleetHardeningDir(t)
	entered := make(chan struct{})
	attempted := make(chan struct{})
	release := make(chan struct{})
	secondEntered := make(chan struct{}, 1)
	var mu sync.Mutex
	calls := 0
	var wg sync.WaitGroup
	work := func() {
		defer wg.Done()
		if err := providerFleetWithPinLock(dir, func() error {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				close(entered)
				<-release
			} else {
				secondEntered <- struct{}{}
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	wg.Add(1)
	go work()
	<-entered
	wg.Add(1)
	go func() {
		close(attempted)
		work()
	}()
	<-attempted
	select {
	case <-secondEntered:
		t.Fatal("second writer entered while the first held the lock")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	select {
	case <-secondEntered:
	default:
		t.Fatal("second writer never ran")
	}
}

// Finding 3: leave and reset preserve newer/unreadable state on reachable slots.
func TestMinerFleetLeaveAndResetPreserveUnreadableState(t *testing.T) {
	const newer = `{"schema":"urnetwork-fleet-device-state-v2","signed":{"1":{}}}`
	setup := func(t *testing.T, content []byte, withKey bool) (string, string) {
		t.Helper()
		seed, _ := fleetAutoKey(t)
		if withKey {
			if err := writeProviderClientKeySeed(seed); err != nil {
				t.Fatal(err)
			}
		}
		fleetAutoWriteSlot(t, fleetAutoClientA, nil)
		stateDir, err := providerStateDir()
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(stateDir, providerFleetStateDirName, fleetAutoClientA+".json")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if content == nil {
			fleetHardeningPinnedState(t, path, fleetAutoClientA, fleetAutoNetworkId, false)
		} else if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
		return stateDir, path
	}
	t.Run("newer schema reset", func(t *testing.T) {
		_, path := setup(t, []byte(newer), false)
		err := fleetReset(&bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "left in place") {
			t.Fatalf("expected reset to report unreadable state, got %v", err)
		}
		after, _ := os.ReadFile(path)
		if string(after) != newer {
			t.Fatalf("reset changed newer state: %q", after)
		}
	})
	t.Run("newer schema leave", func(t *testing.T) {
		_, path := setup(t, []byte(newer), true)
		server := newFleetAutoServer(t)
		opts := parseArgsForTest(t, []string{"fleet", "leave", "--api_url=" + server.server.URL})
		err := fleetLeave(opts, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "left in place") {
			t.Fatalf("expected leave to report unreadable state, got %v", err)
		}
		after, _ := os.ReadFile(path)
		if string(after) != newer {
			t.Fatalf("leave changed newer state: %q", after)
		}
	})
	t.Run("read failure reset", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("needs a non-root user for EACCES")
		}
		_, path := setup(t, nil, false)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0600) })
		if err := fleetReset(&bytes.Buffer{}); err == nil {
			t.Fatal("expected reset to fail on an unreadable file")
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("unreadable state not left in place: %v", statErr)
		}
	})
	t.Run("read failure leave", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("needs a non-root user for EACCES")
		}
		_, path := setup(t, nil, true)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0600) })
		server := newFleetAutoServer(t)
		opts := parseArgsForTest(t, []string{"fleet", "leave", "--api_url=" + server.server.URL})
		if err := fleetLeave(opts, &bytes.Buffer{}); err == nil {
			t.Fatal("expected leave to fail on an unreadable file")
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("unreadable state not left in place: %v", statErr)
		}
	})
}

// Finding 4: linked or nonregular wallet-check paths fail closed and never touch targets.
func TestMinerFleetExpectedColdkeyRejectsLinksAndNonregular(t *testing.T) {
	dir := fleetHardeningDir(t)
	bindingDir := filepath.Join(dir, providerFleetStateDirName)
	if err := os.MkdirAll(bindingDir, 0700); err != nil {
		t.Fatal(err)
	}
	walletPath := filepath.Join(bindingDir, providerFleetPayoutWalletFile)
	var key [32]byte
	key[0] = 0x44
	hash, err := sdk.HashColdkey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(hash)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, raw, 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, walletPath); err != nil {
		t.Skip(err)
	}
	if _, err := loadProviderFleetExpectedColdkey(dir); err == nil {
		t.Fatal("expected live symlink to fail closed")
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0640 {
		t.Fatalf("symlink load changed target mode to %o", info.Mode().Perm())
	}
	_ = os.Remove(walletPath)
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing.json"), walletPath); err != nil {
		t.Fatal(err)
	}
	if _, err := loadProviderFleetExpectedColdkey(dir); err == nil {
		t.Fatal("expected dangling symlink to fail closed")
	}
	_ = os.Remove(walletPath)
	if err := os.Mkdir(walletPath, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadProviderFleetExpectedColdkey(dir); err == nil {
		t.Fatal("expected directory wallet path to fail closed")
	}
	_ = os.Remove(walletPath)
	if err := unix.Mkfifo(walletPath, 0600); err != nil {
		t.Skip(err)
	}
	if _, err := loadProviderFleetExpectedColdkey(dir); err == nil {
		t.Fatal("expected fifo wallet path to fail closed")
	}
}

// Finding 5: log and CLI paths redact wallet addresses next to underscores and letters.
func TestMinerFleetRedactsAdjacentWalletAddresses(t *testing.T) {
	seed := fleetAutoSeed(0x66)
	keypair, err := crv4.KeypairFromSeed(seed)
	if err != nil {
		t.Fatal(err)
	}
	key := keypair.PublicKey()
	addr, err := ss58.Encode(key, ss58.BittensorPrefix)
	if err != nil {
		t.Fatal(err)
	}
	hexKey := fleetSignHex(key[:])
	var logged bytes.Buffer
	log := &providerFleetLog{provider: 4, out: &logged}
	log.SnFleetDeviceChecked(&sdk.SnFleetDeviceCheckResult{
		Action:         sdk.SnFleetDeviceActionRefused,
		RefusalCode:    sdk.SnFleetRefusalColdkeyChanged,
		RefusalMessage: "rejected wallet _" + addr + "_ and _x" + hexKey + "y_",
	})
	if out := logged.String(); strings.Contains(out, addr) || strings.Contains(out, hexKey) {
		t.Fatalf("log leaked wallet address: %q", out)
	}

	keptSeed, _ := fleetAutoKey(t)
	if err := writeProviderClientKeySeed(keptSeed); err != nil {
		t.Fatal(err)
	}
	fleetAutoWriteSlot(t, fleetAutoClientA, nil)
	server := newFleetAutoServer(t)
	server.fail(fleetAutoClientA, 500, "server error for _"+addr+"_ and _"+hexKey+"_")
	opts := parseArgsForTest(t, []string{"fleet", "leave", "--api_url=" + server.server.URL})
	err = fleetLeave(opts, &bytes.Buffer{})
	if err == nil {
		t.Fatal("expected leave error")
	}
	if strings.Contains(err.Error(), addr) || strings.Contains(err.Error(), hexKey) {
		t.Fatalf("CLI error leaked wallet address: %v", err)
	}
}

// Finding 3 (blocking): a directory named like a client state file fails the
// sibling scan closed.
func TestMinerFleetSiblingScanRejectsDirectoryNamedForClient(t *testing.T) {
	dir := fleetHardeningDir(t)
	net := fleetReviewNet(t)
	fleetHardeningPinnedState(t, fleetHardeningStatePath(dir, fleetAutoClientA), fleetAutoClientA, net, false)
	if err := os.Mkdir(fleetHardeningStatePath(dir, fleetAutoClientB), 0700); err != nil {
		t.Fatal(err)
	}
	pin, err := loadProviderFleetSiblingColdkeyPins(dir, fleetAutoId(t, "00000000-0000-0000-0000-0000000000ff"), fleetAutoId(t, net))
	if err == nil {
		t.Fatalf("expected a directory named like a client state to fail the scan, got pin %+v", pin)
	}
}

// Finding 2 (blocking): a wallet check written while the pin lock is held stops
// the consent pin and the signature.
func TestMinerFleetWalletChangeUnderPinLockStopsPinAndSign(t *testing.T) {
	t.Setenv(fleetWalletCheckDirEnv, "")
	seed, clientKey := fleetAutoKey(t)
	dir, err := providerStateDir()
	if err != nil {
		t.Fatal(err)
	}
	server := newFleetAutoServer(t)
	server.offer(fleetAutoClientA, fleetAutoWork(t, fleetAutoSeed(0x51), fleetAutoSeed(0x71), fleetAutoClientA, clientKey, 2, true))
	device := fleetAutoDevice(t, server, fleetAutoClientA, seed)
	device.SetExpectedColdkey(func() (*sdk.SaltedColdkeyHash, error) {
		return loadProviderFleetExpectedColdkey(dir)
	})
	clientA := fleetAutoId(t, fleetAutoClientA)
	device.SetSiblingColdkeyPin(providerFleetSiblingLock(dir), func(nid connect.Id) ([]*sdk.SaltedColdkeyHash, error) {
		return loadProviderFleetSiblingColdkeyPins(dir, clientA, nid)
	})
	var keyB [32]byte
	keyB[0] = 0x42
	hashB, err := sdk.HashColdkey(keyB)
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := json.Marshal(hashB)
	if err != nil {
		t.Fatal(err)
	}
	walletPath := filepath.Join(dir, providerFleetStateDirName, providerFleetPayoutWalletFile)
	var writeOnce sync.Once
	device.SetSiblingPinCommitLock(func(fn func() error) error {
		return providerFleetWithPinLock(dir, func() error {
			writeOnce.Do(func() {
				if err := os.WriteFile(walletPath, rawB, 0600); err != nil {
					t.Error(err)
				}
			})
			return fn()
		})
	})
	result, err := device.CheckSync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != sdk.SnFleetDeviceActionRefused || result.RefusalCode != sdk.SnFleetRefusalColdkeyChanged || !result.ExpectedColdkeyMismatch {
		t.Fatalf("expected configured-check refusal, got %+v", result)
	}
	for _, sent := range server.signaturesOf(fleetAutoClientA) {
		if sent["client_signature"] != "" {
			t.Fatalf("sent a signature under stale policy: %+v", sent)
		}
	}
	if _, err := os.Stat(fleetHardeningStatePath(dir, fleetAutoClientA)); !os.IsNotExist(err) {
		t.Fatalf("saved a pin under stale policy: %v", err)
	}
}

// Finding 2 (blocking): the pin lock lives in the shared wallet directory, so
// an operator child serializes on the same file the wallet writer takes.
func TestMinerFleetPinLockUsesSharedWalletDirForOperatorChild(t *testing.T) {
	base := fleetHardeningDir(t)
	child := filepath.Join(base, "operators", "example.com")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := providerFleetWithPinLock(child, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, providerFleetStateDirName, "pin.lock")); err != nil {
		t.Fatalf("the pin lock is not in the shared wallet directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(child, providerFleetStateDirName, "pin.lock")); !os.IsNotExist(err) {
		t.Fatalf("the operator child took its own pin lock: %v", err)
	}
}

// A first pin, signature and resend through the production pin lock and store.
func TestMinerFleetPinLockCommitsConsentThenSignsAndResends(t *testing.T) {
	t.Setenv(fleetWalletCheckDirEnv, "")
	seed, clientKey := fleetAutoKey(t)
	dir, err := providerStateDir()
	if err != nil {
		t.Fatal(err)
	}
	server := newFleetAutoServer(t)
	server.offer(fleetAutoClientA, fleetAutoWork(t, fleetAutoSeed(0x51), fleetAutoSeed(0x71), fleetAutoClientA, clientKey, 2, true))
	device := fleetAutoDevice(t, server, fleetAutoClientA, seed)
	clientA := fleetAutoId(t, fleetAutoClientA)
	device.SetExpectedColdkey(func() (*sdk.SaltedColdkeyHash, error) {
		return loadProviderFleetExpectedColdkey(dir)
	})
	device.SetSiblingColdkeyPin(providerFleetSiblingLock(dir), func(nid connect.Id) ([]*sdk.SaltedColdkeyHash, error) {
		return loadProviderFleetSiblingColdkeyPins(dir, clientA, nid)
	})
	device.SetSiblingPinCommitLock(func(fn func() error) error {
		return providerFleetWithPinLock(dir, fn)
	})
	first, err := device.CheckSync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Action != sdk.SnFleetDeviceActionSigned || first.SendFailed {
		t.Fatalf("first check: %+v", first)
	}
	statePath := fleetHardeningStatePath(dir, fleetAutoClientA)
	saved, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	sentFirst := server.signaturesOf(fleetAutoClientA)
	if len(sentFirst) != 1 || sentFirst[0]["client_signature"] == "" {
		t.Fatalf("first check sent %+v", sentFirst)
	}
	second, err := device.CheckSync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.Action != sdk.SnFleetDeviceActionResent || second.SendFailed {
		t.Fatalf("second check: %+v", second)
	}
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(saved) {
		t.Fatalf("the resend changed the saved state")
	}
	sent := server.signaturesOf(fleetAutoClientA)
	if len(sent) != 2 || sent[1]["client_signature"] != sentFirst[0]["client_signature"] {
		t.Fatalf("resend sent %+v", sent)
	}
}
