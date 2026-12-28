package miner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urfoundation/sn/clientauth"
	"github.com/urnetwork/connect"
)

func TestRecoveryDispatchGuards(t *testing.T) {
	for _, mode := range []string{"disabled", "draining", "superseded", "slow-custody"} {
		t.Run(mode, func(t *testing.T) {
			path, client := testRecoveryDir(t)
			now := time.Unix(1900000000, 0)
			a, b := newIdentityRecovery(), newIdentityRecovery()
			a.now = func() time.Time { return now }
			b.now = a.now
			a.spacingJitter, b.spacingJitter = 0, 0
			slot := recoverySlot{turn: &recoveryTurn{}, networkJwtPath: path, clientJwtPath: client, key: "a"}
			if ok, _ := a.reserve(slot); !ok {
				t.Fatal("no reservation")
			}
			second := recoverySlot{networkJwtPath: path, key: "b", turn: &recoveryTurn{}}
			switch mode {
			case "disabled":
				t.Setenv(identityRecoveryEnv, "0")
			case "draining":
				defer isHotSwapDraining.Store(isHotSwapDraining.Swap(true))
			case "superseded", "slow-custody":
				if mode == "slow-custody" {
					b = a
				}
				now = now.Add(6 * time.Second)
				if ok, _ := b.reserve(second); !ok {
					t.Fatal("no second reservation")
				}
				now = now.Add(time.Second)
			}
			release, err := a.sendTurn(t.Context(), slot, func() bool { return true })
			if err == nil {
				release()
				t.Fatal("unsafe dispatch")
			}
			if !second.turn.deadline.IsZero() {
				now = now.Add(time.Second)
				release, err = b.sendTurn(t.Context(), second, func() bool { return true })
				if err != nil {
					t.Fatal("lost the newer reservation", err)
				}
				release()
			}
		})
	}
}

func TestRecoveryReplacementResult(t *testing.T) {
	path, client := testRecoveryDir(t)
	defer withGlobalStore(t, filepath.Join(filepath.Dir(path), "store"))()
	setHotRestart(t, true)
	r := newIdentityRecovery()
	now := time.Unix(1700000000, 0)
	r.now = func() time.Time { return now }
	if err := clientauth.MarkRejected(client, path); err != nil {
		t.Fatal(err)
	}
	cfg := clientJWTProvideConfig{Replacement: true, NetworkJwtPath: path, ClientJwtPath: client}
	var failure error = &clientauth.RegistrationRefusedError{Code: "client_limit"}
	cfg.Mint = func(context.Context) (string, connect.Id, error) {
		err := failure
		r.noteResult(recoverySlot{networkJwtPath: path, key: "direct", turn: &recoveryTurn{}}, err)
		return "", connect.Id{}, err
	}
	_, _, _, err := provideClientJWT(t.Context(), cfg)
	if !clientauth.IsClientLimitRefused(err) {
		t.Fatal(err)
	}
	budget, err := r.readBudget(path)
	if err != nil || budget.Refusals != 1 || budget.HoldUntil.Sub(now) != 5*time.Minute {
		t.Fatal("wrong refusal count", budget.Refusals, err)
	}
	r.noteResult(recoverySlot{networkJwtPath: path, key: "other", turn: &recoveryTurn{}}, nil)
	budget, err = r.readBudget(path)
	if err != nil || budget.Refusals != 1 || budget.HoldUntil.Sub(now) != 5*time.Minute {
		t.Fatal("success cleared a live hold", err)
	}
	now = budget.HoldUntil
	failure = &connect.HttpStatusError{StatusCode: 429, RetryAfter: 13 * time.Minute}
	_, _, _, err = provideClientJWT(t.Context(), cfg)
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	budget, err = r.readBudget(path)
	if err != nil || budget.Refusals != 2 || budget.HoldUntil.Sub(now) != 13*time.Minute {
		t.Fatal("wrong retry-after", budget.Refusals, err)
	}
}

func TestRecoveryProofSurvivesRestart(t *testing.T) {
	path, client := testRecoveryDir(t)
	network := connect.NewId().String()
	id := connect.NewId()
	account := createFakeJWTWithClaims(map[string]any{"network_id": network, "exp": 2200000000})
	login := createFakeJWTWithClaims(map[string]any{"network_id": network, "client_id": id.String(), "device_id": connect.NewId().String(), "exp": 2200000000})
	if err := clientauth.WriteToken(path, account); err != nil {
		t.Fatal(err)
	}
	if err := clientauth.WriteToken(client, login); err != nil {
		t.Fatal(err)
	}
	checks, waits := 0, 0
	gate := newProxyAdmissionGate(newAuthRateLimiter(1000, 1000, 10))
	hold, err := admitProviderSignIn(t.Context(), gate, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.release()
	check := removalCheckWith(withProxyAdmissionHold(t.Context(), hold), path, func(_ context.Context, d time.Duration) error {
		if d < time.Minute || d >= 90*time.Second {
			t.Fatal(d)
		}
		if hold.held() {
			t.Fatal("confirmation held a startup permit")
		}
		waits++
		return nil
	}, func(bearer string, target connect.Id) bool {
		if !hold.held() {
			t.Fatal("reissue skipped admission")
		}
		if bearer != account || target != id {
			t.Fatal("wrong reissue target")
		}
		checks++
		return checks != 2
	})
	defer clientauth.SetRemovalCheck(check)()
	if err := clientauth.MarkRejected(client, path); !errors.Is(err, clientauth.ErrRemovalNotConfirmed) {
		t.Fatal("a transient answer removed the credential", err)
	}
	if err := clientauth.MarkRejected(client, path); err != nil {
		t.Fatal(err)
	}
	if checks != 4 || waits != 2 {
		t.Fatal(checks, waits)
	}
	marker, err := os.ReadFile(client + ".rejected")
	if err != nil {
		t.Fatal(err)
	}
	var proof clientauth.RemovalProof
	if err := json.Unmarshal(marker, &proof); err != nil || proof.Client != id.String() || proof.Network != network || proof.Checked.IsZero() {
		t.Fatal("missing evidence", err)
	}
	r := newIdentityRecovery()
	now := proof.Checked.Add(12 * time.Hour)
	r.now = func() time.Time { return now }
	slot := recoverySlot{networkJwtPath: path, clientJwtPath: client, key: "slot", turn: &recoveryTurn{}}
	if ok, _ := r.reserve(slot); !ok {
		t.Fatal("no reservation")
	}
	calls := 0
	got, unlock, err := r.checkReplacement(t.Context(), slot, account, marker, func(_ context.Context, target connect.Id) (string, error) {
		calls++
		if target != id {
			t.Fatal(target)
		}
		return login, nil
	})
	if unlock != nil {
		unlock()
	}
	if err != nil || got != login || slot.turn.sent || calls != 1 {
		t.Fatal("failed to salvage after a long hold", err, calls)
	}
}

func TestRecoveryRequestBoundary(t *testing.T) {
	path, client := testRecoveryDir(t)
	now := time.Unix(1900000000, 0)
	network := connect.NewId().String()
	account := createFakeJWTWithClaims(map[string]any{"network_id": network, "exp": 2200000000})
	if err := clientauth.WriteToken(path, account); err != nil {
		t.Fatal(err)
	}
	r := newIdentityRecovery()
	r.spacingJitter = 0
	r.now = func() time.Time { return now }
	slot := recoverySlot{turn: &recoveryTurn{}, networkJwtPath: path, clientJwtPath: client, key: "a"}
	if ok, _ := r.reserve(slot); !ok {
		t.Fatal("reserve")
	}
	marker, err := json.Marshal(clientauth.RemovalProof{Network: network, Client: connect.NewId().String(), Checked: now})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(6 * time.Second)
	_, release, err := r.checkReplacement(t.Context(), slot, account, marker, nil)
	if err != nil {
		t.Fatal(err)
	}
	next := createFakeJWTWithClaims(map[string]any{"network_id": network, "exp": 2200000001})
	if err := clientauth.WriteToken(path, next); err != nil {
		t.Fatal(err)
	}
	r.noteResult(slot, &clientauth.NetworkCredentialRejectedError{})
	release()
	if r.rejectedSignIn != bearerDigest(account) {
		t.Fatal("rejection was not tied to the bearer sent")
	}
	if r.signInRejected(path) || r.rejectedSignIn != "" {
		t.Fatal("wrong sign-in blocked")
	}
	second := recoverySlot{turn: &recoveryTurn{}, networkJwtPath: path, key: "b"}
	now = now.Add(time.Second)
	if ok, wait := r.reserve(second); ok || wait != 4*time.Second {
		t.Fatal("shortened spacing", ok, wait)
	}
	now = now.Add(4 * time.Second)
	r.sleep = func(context.Context, time.Duration) error { return errors.New("new login parked") }
	if err := r.waitTurn(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	_, release, err = r.checkReplacement(t.Context(), second, next, marker, nil)
	if err != nil {
		t.Fatal(err)
	}
	release()
}
