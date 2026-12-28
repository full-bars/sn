package miner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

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
	recovery.noteResult(recoverySlot{networkJwtPath: networkJwtPath, key: "direct", turn: &recoveryTurn{}}, &clientauth.RegistrationRefusedError{Code: "client_limit"})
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
	err := recovery.supervise(t.Context(), slot, func(_ context.Context, replace *recoveryTurn) error {
		permits = append(permits, replace != nil)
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

// A slot that parks for identity recovery and launches again must run the
// starting hook on every launch, so its backend health record comes back too.
func TestIdentityRecoverySuperviseRunsStartingOnEveryLaunch(t *testing.T) {
	networkJwtPath, clientJwtPath := testRecoveryDir(t)
	recovery := newIdentityRecovery()
	recovery.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	stop := errors.New("slot done")
	launches, starting := 0, 0
	slot := recoverySlot{
		networkJwtPath: networkJwtPath,
		clientJwtPath:  clientJwtPath,
		key:            "slot",
		waiting:        func() {},
		starting:       func() { starting++ },
	}
	err := recovery.supervise(t.Context(), slot, func(_ context.Context, _ *recoveryTurn) error {
		launches++
		if launches == 1 {
			if err := clientauth.MarkRejected(clientJwtPath, networkJwtPath); err != nil {
				t.Fatal(err)
			}
			return errProviderSlotRestart
		}
		if err := os.Remove(clientJwtPath + ".rejected"); err != nil {
			t.Fatal(err)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("unexpected end: %v", err)
	}
	if launches != 2 || starting != launches {
		t.Fatalf("starting ran %d times for %d launches, want one hook per launch", starting, launches)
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
	err := recovery.supervise(ctx, slot, func(context.Context, *recoveryTurn) error {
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

// A long slot cooldown or hold is rechecked at every poll, so a sign-in swap
// is seen without waiting out the old account's budget.
func TestIdentityRecoveryWaitBoundsSleepByPoll(t *testing.T) {
	for _, mode := range []string{"cooldown", "hold"} {
		t.Run(mode, func(t *testing.T) {
			networkJwtPath, clientJwtPath := testRecoveryDir(t)
			now := time.Unix(1900000000, 0)
			recovery := newIdentityRecovery()
			recovery.now = func() time.Time { return now }
			recovery.spacingJitter = 0
			recovery.poll = 2 * time.Minute
			slot := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: "slot", turn: &recoveryTurn{}}
			if mode == "cooldown" {
				if granted, _ := recovery.reserve(slot); !granted {
					t.Fatal("no first reservation")
				}
				now = now.Add(recovery.spacing)
			} else {
				recovery.noteResult(slot, &connect.HttpStatusError{StatusCode: 429, RetryAfter: 24 * time.Hour})
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var waits []time.Duration
			recovery.sleep = func(ctx context.Context, wait time.Duration) error {
				waits = append(waits, wait)
				if len(waits) == 1 {
					return nil
				}
				cancel()
				return ctx.Err()
			}
			if err := recovery.waitTurn(ctx, slot); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if len(waits) == 0 || waits[0] < recovery.poll || waits[0] > recovery.poll+recoverySpacing {
				t.Fatalf("first wait = %v, want bounded by poll %v", waits, recovery.poll)
			}
		})
	}
}

// The pause message follows the sign-in on disk, not a stale rejection: a new
// sign-in stops reporting the pause.
func TestIdentityRecoveryProgressDropsStaleSignInPause(t *testing.T) {
	networkJwtPath, clientJwtPath := testRecoveryDir(t)
	recovery := newIdentityRecovery()
	recovery.now = func() time.Time { return time.Unix(1900000000, 0) }
	if err := clientauth.WriteToken(networkJwtPath, "sign-in-A"); err != nil {
		t.Fatal(err)
	}
	slot := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: "slot", turn: &recoveryTurn{digest: signInDigest(networkJwtPath)}}
	recovery.noteRejected(slot.key)
	recovery.noteResult(slot, &clientauth.NetworkCredentialRejectedError{})
	if line := recovery.progressLine(); !strings.Contains(line, "paused until a new sign-in") {
		t.Fatalf("current rejection was not reported paused: %q", line)
	}
	if err := clientauth.WriteToken(networkJwtPath, "sign-in-B"); err != nil {
		t.Fatal(err)
	}
	line := recovery.progressLine()
	if strings.Contains(line, "paused") || !strings.Contains(line, "remaining") {
		t.Fatalf("a new sign-in kept the stale pause: %q", line)
	}
}

// A slot whose supervisor returns is no longer waiting: its waiting key and
// year-9999 exemption are gone, so a later launch of it is judged normally.
func TestIdentityRecoverySuperviseClearsWaitingState(t *testing.T) {
	networkJwtPath, clientJwtPath := testRecoveryDir(t)
	if err := clientauth.MarkRejected(clientJwtPath, networkJwtPath); err != nil {
		t.Fatal(err)
	}
	key := "clear-waiting"
	t.Cleanup(func() { identityRecoveryClear(key) })
	recovery := newIdentityRecovery()
	recovery.noReplace = true
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	slot := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: key, waiting: func() {}}
	err := recovery.supervise(ctx, slot, func(context.Context, *recoveryTurn) error {
		t.Fatal("a parked slot was launched")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, ok := identityWaitingKeys.Load(key); ok || identityRecoveryExempted(key, time.Now()) {
		t.Fatal("waiting state outlived the ended slot")
	}
}

// A response from the old account never changes the new account's budget.
func TestIdentityRecoveryBudgetIgnoresAnotherNetworkResult(t *testing.T) {
	dir := shortStateDir(t)
	path := filepath.Join(dir, "jwt")
	networkA, networkB := connect.NewId().String(), connect.NewId().String()
	accountA := createFakeJWTWithClaims(map[string]any{"network_id": networkA, "exp": 2200000000})
	accountB := createFakeJWTWithClaims(map[string]any{"network_id": networkB, "exp": 2200000000})
	if err := clientauth.WriteToken(path, accountA); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1900000000, 0)
	recovery := newIdentityRecovery()
	recovery.now = func() time.Time { return now }
	recovery.spacingJitter = 0
	slot := recoverySlot{networkJwtPath: path, key: "slot", turn: &recoveryTurn{}}
	if granted, _ := recovery.reserve(slot); !granted {
		t.Fatal("no reservation for A")
	}
	if err := clientauth.WriteToken(path, accountB); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(recoveryBudgetPathFor(path))
	if err != nil {
		t.Fatal(err)
	}
	recovery.noteResult(slot, nil)
	recovery.noteResult(slot, &connect.HttpStatusError{StatusCode: 429, RetryAfter: time.Hour})
	recovery.noteResult(slot, errors.New("lost answer"))
	after, err := os.ReadFile(recoveryBudgetPathFor(path))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("A's results changed the stored budget after a sign-in swap:\nbefore %s\nafter %s", before, after)
	}
}

// A refusal hold from one network does not block a turn on another, and the
// progress estimate does not include it.
func TestRecoveryRefusalHoldIsScopedToItsNetwork(t *testing.T) {
	dir := shortStateDir(t)
	path := filepath.Join(dir, "jwt")
	networkA, networkB := connect.NewId().String(), connect.NewId().String()
	accountA := createFakeJWTWithClaims(map[string]any{"network_id": networkA, "exp": 2200000000})
	accountB := createFakeJWTWithClaims(map[string]any{"network_id": networkB, "exp": 2200000000})
	if err := clientauth.WriteToken(path, accountA); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1900000000, 0)
	recovery := newIdentityRecovery()
	recovery.now = func() time.Time { return now }
	recovery.spacingJitter = 0
	slotA := recoverySlot{networkJwtPath: path, key: "a", turn: &recoveryTurn{}}
	if granted, _ := recovery.reserve(slotA); !granted {
		t.Fatal("no reservation for A")
	}
	recovery.noteResult(slotA, &connect.HttpStatusError{StatusCode: 429, RetryAfter: 30 * time.Minute})
	if err := clientauth.WriteToken(path, accountB); err != nil {
		t.Fatal(err)
	}
	now = now.Add(recovery.spacing)
	slotB := recoverySlot{networkJwtPath: path, key: "b", turn: &recoveryTurn{}}
	if granted, _ := recovery.reserve(slotB); !granted {
		t.Fatal("A's refusal hold blocked B's reservation")
	}
	release, err := recovery.sendTurn(t.Context(), slotB, func() bool { return true })
	if err != nil {
		t.Fatalf("A's refusal hold blocked B's turn: %v", err)
	}
	release()
	recovery.noteRejected("b")
	if line := recovery.progressLine(); !strings.Contains(line, "remaining") || strings.Contains(line, "30m") {
		t.Fatalf("progress estimate included another network's hold: %q", line)
	}
}

func TestIdentityRecoverySignInRejectionClearsOnNewSignIn(t *testing.T) {
	networkJwtPath, clientJwtPath := testRecoveryDir(t)
	slot := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: "a", turn: &recoveryTurn{digest: signInDigest(networkJwtPath)}}
	recovery := newIdentityRecovery()
	recovery.now = func() time.Time { return time.Unix(1_900_000_000, 0) }
	recovery.noteRejected("a")
	recovery.noteResult(slot, &clientauth.NetworkCredentialRejectedError{})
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

	slot.turn.digest = signInDigest(networkJwtPath)
	recovery.noteResult(slot, &clientauth.NetworkCredentialRejectedError{})
	if !recovery.signInRejected(networkJwtPath) {
		t.Fatal("the second rejected sign-in was not recorded")
	}
	recovery.noteResult(slot, nil)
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
	slot := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: "slot", turn: &recoveryTurn{}}
	if granted, wait := recovery.reserve(slot); !granted {
		t.Fatal("the first turn was refused", wait)
	}
	if err := globalControlState.set(identityRecoveryControlKey, "off"); err != nil {
		t.Fatal(err)
	}
	release, err := recovery.sendTurn(t.Context(), slot, func() bool { return true })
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

// Rejections and replacements count slots with the same unit: a slot that
// loses another identity in a later episode is still one rejected slot.
func TestIdentityRecoveryCountsRejectedAndReplacedBySlot(t *testing.T) {
	key := "count-unit-" + t.Name()
	t.Cleanup(func() {
		recoveryProgressKeys.Delete(key)
		recoveryReplacedKeys.Delete(key)
	})
	networkJwtPath, _ := testRecoveryDir(t)
	recovery := newIdentityRecovery()
	recovery.now = func() time.Time { return time.Unix(1_900_000_000, 0) }
	rejectedBefore := recoveryRejected.Load()
	replacedBefore := recoveryReplaced.Load()
	noteRecoveryRejected(key)
	noteRecoveryRejected(key)
	slot := recoverySlot{networkJwtPath: networkJwtPath, key: key, turn: &recoveryTurn{}}
	recovery.noteResult(slot, nil)
	recovery.noteResult(slot, nil)
	if got := recoveryRejected.Load() - rejectedBefore; got != 1 {
		t.Fatalf("rejected count delta = %d, want 1 unique slot", got)
	}
	if got := recoveryReplaced.Load() - replacedBefore; got != 1 {
		t.Fatalf("replaced count delta = %d, want 1 unique slot", got)
	}
}

// A 429 on a renewal issued for one network must not hold the budget of a
// different network now named by the sign-in file.
func TestRecoveryHoldIgnoresRenewalIssuedForAnotherNetwork(t *testing.T) {
	dir := shortStateDir(t)
	networkPath := filepath.Join(dir, "jwt")
	storePath := filepath.Join(dir, ".client_jwts.json")
	restoreStore := withGlobalStore(t, storePath)
	defer restoreStore()
	networkA, networkB := connect.NewId().String(), connect.NewId().String()
	accountA := createFakeJWTWithClaims(map[string]any{"network_id": networkA, "exp": float64(time.Now().Add(time.Hour).Unix())})
	accountB := createFakeJWTWithClaims(map[string]any{"network_id": networkB, "exp": float64(time.Now().Add(time.Hour).Unix())})
	if err := clientauth.WriteToken(networkPath, accountA); err != nil {
		t.Fatal(err)
	}
	id := connect.NewId()
	entry := clientJWTEntry{ByClientJWT: "saved-client-token", ClientID: id.String(), NetworkID: networkA, MintedAt: time.Now()}
	if err := loadGlobalClientJWTStore().Put("slot", entry); err != nil {
		t.Fatal(err)
	}
	d := &damagedStoredIdentity{Entry: entry, Confirm: true, Account: accountA}
	renewed := false
	decision, _, err := handleDamagedSavedIdentity(
		t.Context(), d, accountA, networkPath, "slot", loadGlobalClientJWTStore(),
		func(context.Context, string, connect.Id) (string, error) {
			renewed = true
			// The sign-in changes to another network while the renewal is out.
			if err := clientauth.WriteToken(networkPath, accountB); err != nil {
				t.Fatal(err)
			}
			return "", &connect.HttpStatusError{StatusCode: 429, RetryAfter: 30 * time.Minute}
		},
		func(context.Context, time.Duration) error { return nil },
		func() bool { return true },
	)
	if !renewed {
		t.Fatal("renewal callback did not run")
	}
	if decision != retryDamagedIdentity || err == nil {
		t.Fatalf("decision = %d err = %v, want retry with an error", decision, err)
	}
	budget, err := readRecoveryBudgetFile(recoveryBudgetPathFor(networkPath), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if budget.Refusals != 0 || !budget.holdUntil().IsZero() {
		t.Fatalf("renewal for another network wrote a hold into this sign-in's budget: %+v", budget)
	}
}
