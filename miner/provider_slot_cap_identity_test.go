package miner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"golang.org/x/net/proxy"
)

// Cutting one of two accounts at an address must not change the slot of the
// kept one: the slot names its credential file, and a new name would register
// a new client.
func TestLimitProviderSlotsKeepsTheSlotOfASharedAddress(t *testing.T) {
	account := func(user string) *connect.ProxySettings {
		return &connect.ProxySettings{Network: "tcp", Address: "198.51.100.1:1080", Auth: &proxy.Auth{User: user, Password: "x"}}
	}
	first, second := account("a"), account("b")
	all := []*connect.ProxySettings{nil, first}
	for i := range 3 {
		all = append(all, &connect.ProxySettings{Network: "tcp", Address: fmt.Sprintf("198.51.100.%d:1080", i+2)})
	}
	all = append(all, second)

	kept, identities, dropped := limitProviderSlots(all, map[string]string{}, 5)
	if dropped != 1 || len(kept) != 5 || kept[1] != first {
		t.Fatalf("dropped=%d kept=%d, want the second account cut", dropped, len(kept))
	}
	full := newProviderSlotIdentities(all)
	for _, settings := range kept {
		if got, want := providerRegistrationSlot(identities, settings), providerRegistrationSlot(full, settings); got != want {
			t.Errorf("slot of %s changed: %s, want %s", providerSlotDisplay(settings), got, want)
		}
	}
}

// The import of a saved 3.23-fix login writes the file that the slot reads,
// also when the launch list was cut.
func TestLegacyImportUsesTheRunSlotIdentities(t *testing.T) {
	first := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:18471", Auth: &proxy.Auth{User: "a", Password: "x"}}
	second := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:18471", Auth: &proxy.Auth{User: "b", Password: "x"}}
	fixture := newLegacyImportFixtureWithSettings(t, []*connect.ProxySettings{first})
	identities := newProviderSlotIdentities([]*connect.ProxySettings{first, second})
	runLegacyProviderImport(context.Background(), legacyImportOptions{
		stateDir:       fixture.dir,
		networkJwtPath: filepath.Join(fixture.dir, "jwt"),
		providers:      fixture.proxySettings,
		identities:     &identities,
		recorder:       fixture.recorder,
		newProver: func(legacyImportProofDialWait) (legacyImportProver, func(), error) {
			return fixture.prover, func() {}, nil
		},
	})
	if _, err := os.Stat(legacyImportTargetPath(fixture.dir, identities, first)); err != nil {
		t.Fatalf("the slot's credential file was not written: %v", err)
	}
}

// The launch order reads the credential file that the slot owns.
func TestLaunchOrderUsesTheRunSlotIdentities(t *testing.T) {
	withTempHome(t)
	withHotRestart(t, true)
	first := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:18471", Auth: &proxy.Auth{User: "a", Password: "x"}}
	second := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:18471", Auth: &proxy.Auth{User: "b", Password: "x"}}
	identities := newProviderSlotIdentities([]*connect.ProxySettings{first, second})
	path, err := providerClientJwtPath(identities, first)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	token := warmthTestJWT(t, map[string]any{
		"client_id":  warmthTestClientID,
		"exp":        time.Now().Add(time.Hour).Unix(),
		"network_id": "net-main",
	})
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	slots := scheduleProxyLaunch([]*connect.ProxySettings{first}, map[string]string{}, "net-main", identities)
	if len(slots) != 1 || slots[0].Stagger != WarmValidStagger {
		t.Fatalf("slots = %+v, want one warm slot", slots)
	}
}
