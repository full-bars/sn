package miner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urfoundation/sn/clientauth"
)

func TestRemovalNeedsTheExactAnswer(t *testing.T) {
	gone := &sdk.AuthNetworkClientResult{Error: &sdk.AuthNetworkClientError{Message: "Client does not exist."}}
	if !removalConfirmedBy(gone) {
		t.Fatal("the platform answer for a removed client was not accepted")
	}
	for name, result := range map[string]*sdk.AuthNetworkClientResult{
		"no answer":     nil,
		"reissued":      {ByClientJwt: "token"},
		"other refusal": {Error: &sdk.AuthNetworkClientError{Message: "Device does not exist."}},
		"client limit":  {Error: &sdk.AuthNetworkClientError{Message: "Client does not exist.", ClientLimitExceeded: true}},
		"empty":         {},
	} {
		if removalConfirmedBy(result) {
			t.Fatal("confirmed removal from", name)
		}
	}
}

func TestUnconfirmedRejectionKeepsTheSavedLogin(t *testing.T) {
	directory := t.TempDir()
	clientPath := filepath.Join(directory, ".provider.jwt")
	if err := os.WriteFile(clientPath, []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	confirmed := false
	defer clientauth.SetRemovalCheck(func(string) bool { return confirmed })()

	err := clientauth.MarkRejected(clientPath, filepath.Join(directory, "jwt"))
	if !errors.Is(err, clientauth.ErrRemovalNotConfirmed) {
		t.Fatal("an unconfirmed rejection was accepted", err)
	}
	if raw, err := os.ReadFile(clientPath); err != nil || string(raw) != "saved" {
		t.Fatal("the saved login was touched", err)
	}

	confirmed = true
	if err := clientauth.MarkRejected(clientPath, filepath.Join(directory, "jwt")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(clientPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a confirmed removal kept the login", err)
	}
}

func TestQueuedReplacementStopsAtALaterHold(t *testing.T) {
	recovery := newIdentityRecovery()
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	recovery.now = func() time.Time { return now }
	directory := t.TempDir()
	slot := recoverySlot{networkJwtPath: filepath.Join(directory, "jwt"), clientJwtPath: filepath.Join(directory, ".provider.jwt")}
	if err := os.WriteFile(slot.networkJwtPath, []byte("sign-in"), 0600); err != nil {
		t.Fatal(err)
	}
	if granted, _ := recovery.reserve(slot); !granted {
		t.Fatal("no turn")
	}
	if recovery.held(slot.networkJwtPath, slot.clientJwtPath) {
		t.Fatal("its own spacing counted as a hold")
	}
	recovery.updateBudget(slot.networkJwtPath, func(budget *identityRecoveryBudget, now time.Time) bool {
		budget.Hold, budget.Next = now.Add(time.Hour), now.Add(time.Hour)
		return true
	})
	if !recovery.held(slot.networkJwtPath, slot.clientJwtPath) {
		t.Fatal("a refusal after the turn was ignored")
	}
	now = now.Add(time.Hour)
	if granted, wait := recovery.reserve(slot); !granted {
		t.Fatal("the slot lost its turn for a request it never sent", wait)
	}
}

func TestOnlyTheOwningNetworkCanConfirm(t *testing.T) {
	token := func(claims gojwt.MapClaims) string {
		signed, err := gojwt.NewWithClaims(gojwt.SigningMethodHS256, claims).SignedString([]byte("test"))
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	client := token(gojwt.MapClaims{"network_id": "a", "client_id": "c"})
	if !sameNetworkSignIn(token(gojwt.MapClaims{"network_id": "a"}), client) {
		t.Fatal("the owning network was refused")
	}
	for name, signIn := range map[string]string{
		"another network": token(gojwt.MapClaims{"network_id": "b"}),
		"no network":      token(gojwt.MapClaims{}),
		"a client token":  client,
		"not a token":     "junk",
	} {
		if sameNetworkSignIn(signIn, client) {
			t.Fatal("accepted", name)
		}
	}
}

func TestMissingLoginIsNotConfirmed(t *testing.T) {
	directory := t.TempDir()
	check := newRemovalCheck(t.Context(), "http://127.0.0.1:1", filepath.Join(directory, "jwt"), func(string) (*connect.ProxySettings, bool) {
		return nil, true
	})
	if check(filepath.Join(directory, ".provider.jwt")) {
		t.Fatal("a missing file confirmed a removal")
	}
}

func TestConnectionLimitHoldDoesNotDelayTheFirstRegistration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	path, err := clientLimitHoldPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"proxy:x":%d}`, now.Add(time.Hour).Unix())), 0600); err != nil {
		t.Fatal(err)
	}
	recovery := newIdentityRecovery()
	recovery.now = func() time.Time { return now }
	directory := t.TempDir()
	slot := recoverySlot{networkJwtPath: filepath.Join(directory, "jwt"), clientJwtPath: filepath.Join(directory, ".provider.jwt")}
	if err := os.WriteFile(slot.networkJwtPath, []byte("sign-in"), 0600); err != nil {
		t.Fatal(err)
	}
	if granted, wait := recovery.reserve(slot); !granted {
		t.Fatal("a connection hold delayed the first registration", wait)
	}
	if recovery.held(slot.networkJwtPath, slot.clientJwtPath) {
		t.Fatal("a connection hold stopped the request")
	}
	recovery.noteResult(slot.networkJwtPath, nil, &clientauth.RegistrationRefusedError{Code: "client_limit"})
	slot.clientJwtPath += ".2"
	if granted, _ := recovery.reserve(slot); granted {
		t.Fatal("a refused registration did not hold the next slot")
	}
}

func TestQualityPassLeavesSlotsThatWaitForAnIdentity(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	t.Cleanup(identityRecoveryExempt.Clear)
	if identityRecoveryExempted("proxy:a", now) {
		t.Fatal("an ordinary slot is exempt")
	}
	waitingForIdentity("proxy:a")
	if !identityRecoveryExempted("proxy:a", now.Add(48*time.Hour)) {
		t.Fatal("a waiting slot can be culled")
	}
	identitySettling("proxy:a", now)
	if !identityRecoveryExempted("proxy:a", now.Add(degradedReaperMinDownTime-time.Second)) {
		t.Fatal("a slot with a new identity had no time to connect")
	}
	if identityRecoveryExempted("proxy:a", now.Add(degradedReaperMinDownTime)) {
		t.Fatal("the exemption never ends")
	}
}
