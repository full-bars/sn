package miner

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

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
	if granted, _ := recovery.reserve(slot); !granted {
		t.Fatal("no turn")
	}
	if recovery.held(slot.networkJwtPath, slot.clientJwtPath) {
		t.Fatal("its own spacing counted as a hold")
	}
	recovery.updateBudget(slot.networkJwtPath, func(budget *identityRecoveryBudget, now time.Time) bool {
		budget.Next = now.Add(time.Hour)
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
