package miner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/clientauth"
)

func testRecoveryDir(t *testing.T) (networkJwtPath, clientJwtPath string) {
	t.Helper()
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	networkJwtPath = filepath.Join(dir, "jwt")
	clientJwtPath = filepath.Join(dir, ".provider.jwt")
	if err := os.WriteFile(networkJwtPath, []byte("synthetic-sign-in"), 0o600); err != nil {
		t.Fatal(err)
	}
	return networkJwtPath, clientJwtPath
}

// Turns are spaced for the account, one per slot per day, survive a restart and
// stop while the platform refuses new clients.
func TestIdentityRecoveryPacesReplacements(t *testing.T) {
	networkJwtPath, clientJwtPath := testRecoveryDir(t)
	now := time.Unix(1_900_000_000, 0)
	recovery := newIdentityRecovery()
	recovery.spacingJitter = 0
	recovery.now = func() time.Time { return now }
	first := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: "first"}
	second := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath + "-second", key: "second"}

	if granted, _ := recovery.reserve(first); !granted {
		t.Fatal("the first turn was refused")
	}
	restarted := newIdentityRecovery()
	restarted.now = recovery.now
	if granted, wait := restarted.reserve(second); granted || wait != recovery.spacing {
		t.Fatal("a restart reset the account spacing", granted, wait)
	}
	now = now.Add(recovery.spacing)
	if granted, _ := recovery.reserve(first); granted {
		t.Fatal("one slot got two turns in a day")
	}
	if granted, _ := recovery.reserve(second); !granted {
		t.Fatal("the next slot got no turn after the spacing")
	}

	now = now.Add(recovery.spacing)
	recovery.noteResult(networkJwtPath, nil, &clientauth.RegistrationRefusedError{Code: "client_limit"})
	third := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath + "-third", key: "third"}
	if granted, wait := recovery.reserve(third); granted || wait != recovery.refusedHold {
		t.Fatal("a client limit refusal did not hold the account", granted, wait)
	}
}

// A launch that stopped on a rejection starts again with permission to replace.
// Any other failure ends the slot as before.
func TestIdentityRecoverySuperviseRestartsOnlyARejectedSlot(t *testing.T) {
	networkJwtPath, clientJwtPath := testRecoveryDir(t)
	recovery := newIdentityRecovery()
	recovery.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	slot := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: "slot", waiting: func() {}}
	stop := errors.New("unrelated failure")
	var permits []bool
	err := recovery.supervise(t.Context(), slot, func(_ context.Context, replace bool) error {
		permits = append(permits, replace)
		switch len(permits) {
		case 1:
			if err := clientauth.MarkRejected(clientJwtPath, networkJwtPath); err != nil {
				t.Fatal(err)
			}
			return errProviderSlotRestart
		case 2:
			if err := os.Remove(clientJwtPath + ".rejected"); err != nil {
				t.Fatal(err)
			}
			return errProviderSlotRestart
		}
		return stop
	})
	if !errors.Is(err, stop) || len(permits) != 3 || permits[0] || !permits[1] || permits[2] {
		t.Fatal("unexpected launches", permits, err)
	}
}

// A new sign-in spends the rejection marker for both the gate and the progress
// line, and a successful registration clears it too.
func TestIdentityRecoverySignInRejectionClearsOnNewSignIn(t *testing.T) {
	networkJwtPath, _ := testRecoveryDir(t)
	recovery := newIdentityRecovery()
	recovery.now = func() time.Time { return time.Unix(1_900_000_000, 0) }
	recovery.noteRejected("a")
	recovery.noteResult(networkJwtPath, nil, &clientauth.NetworkCredentialRejectedError{})
	if !recovery.signInRejected(networkJwtPath) {
		t.Fatal("the rejected sign-in was not recorded")
	}
	if line := recovery.progressLine(); !strings.Contains(line, "paused until a new sign-in") {
		t.Fatalf("progress line did not report the sign-in pause: %q", line)
	}
	if err := os.WriteFile(networkJwtPath, []byte("signed-in-again"), 0o600); err != nil {
		t.Fatal(err)
	}
	if line := recovery.progressLine(); strings.Contains(line, "paused") || !strings.Contains(line, "left") {
		t.Fatalf("progress line kept the old sign-in pause after the credential changed: %q", line)
	}
	if recovery.signInRejected(networkJwtPath) {
		t.Fatal("the recovery gate stayed closed after the credential changed")
	}
	recovery.stateLock.Lock()
	cleared := recovery.rejectedSignIn == "" && recovery.rejectedSignInPath == ""
	recovery.stateLock.Unlock()
	if !cleared {
		t.Fatal("the rejection marker outlived the credential change")
	}

	recovery.noteResult(networkJwtPath, nil, &clientauth.NetworkCredentialRejectedError{})
	if !recovery.signInRejected(networkJwtPath) {
		t.Fatal("the second rejected sign-in was not recorded")
	}
	recovery.noteResult(networkJwtPath, nil, nil)
	if recovery.signInRejected(networkJwtPath) {
		t.Fatal("a successful registration kept the sign-in pause")
	}
}

// A turn reserved while self-heal was on must not send after the operator turns
// the switch off, and the unused turn returns to the budget.
func TestQueuedTurnStopsWhenSelfHealIsTurnedOff(t *testing.T) {
	networkJwtPath, clientJwtPath := testRecoveryDir(t)
	previous, had := globalControlState.get(identityRecoveryControlKey)
	if err := globalControlState.set(identityRecoveryControlKey, "on"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = globalControlState.set(identityRecoveryControlKey, previous)
		} else {
			_ = globalControlState.clear(identityRecoveryControlKey)
		}
	})
	now := time.Unix(1_900_000_000, 0)
	recovery := newIdentityRecovery()
	recovery.now = func() time.Time { return now }
	recovery.spacingJitter = 0
	slot := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: "slot"}
	if granted, wait := recovery.reserve(slot); !granted {
		t.Fatal("the first turn was refused", wait)
	}
	if err := globalControlState.set(identityRecoveryControlKey, "off"); err != nil {
		t.Fatal(err)
	}
	release, err := recovery.sendTurn(t.Context(), networkJwtPath, clientJwtPath)
	if !errors.Is(err, errProviderSlotRestart) || release != nil {
		t.Fatalf("a suppressed turn still reached the request: release=%v err=%v", release != nil, err)
	}
	if err := globalControlState.set(identityRecoveryControlKey, "on"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(recovery.spacing)
	if granted, wait := recovery.reserve(slot); !granted {
		t.Fatal("the suppressed turn was not given back to the slot", wait)
	}
}

// The off switch parks a rejected slot without spending a turn.
func TestIdentityRecoveryOffSwitchSpendsNothing(t *testing.T) {
	networkJwtPath, clientJwtPath := testRecoveryDir(t)
	t.Setenv(identityRecoveryEnv, "0")
	recovery := newIdentityRecovery()
	ctx, cancel := context.WithCancel(t.Context())
	polls := 0
	recovery.sleep = func(ctx context.Context, _ time.Duration) error {
		if polls++; polls == 3 {
			cancel()
		}
		return ctx.Err()
	}
	err := recovery.waitTurn(ctx, recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: "slot"})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(networkJwtPath), identityRecoveryFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a parked slot wrote a budget", err)
	}
}

// Adoption mode may not allocate a client, so a rejected slot stays parked and
// takes no replacement turn.
func TestIdentityRecoveryNoReplaceParksARejectedSlot(t *testing.T) {
	networkJwtPath, clientJwtPath := testRecoveryDir(t)
	if err := clientauth.MarkRejected(clientJwtPath, networkJwtPath); err != nil {
		t.Fatal(err)
	}
	recovery := newIdentityRecovery()
	recovery.noReplace = true
	recovery.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// the slot parks: the run ends it
	slot := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: "slot", waiting: cancel}
	err := recovery.supervise(ctx, slot, func(context.Context, bool) error {
		t.Fatal("a rejected slot was launched")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal("unexpected end", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(networkJwtPath), identityRecoveryFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a replacement turn was taken", err)
	}
}
