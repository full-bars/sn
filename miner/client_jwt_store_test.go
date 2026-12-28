package miner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/clientauth"
	"golang.org/x/net/proxy"
)

const testClientId = "00000000-0000-0000-0000-000000000001"

func TestClientJWTStoreMissingFile(t *testing.T) {
	store := newClientJWTStore(filepath.Join(t.TempDir(), "does-not-exist.json"))

	_, ok := store.Get("proxy-1")
	if ok {
		t.Fatal("expected no entry from a missing store file")
	}
}

func TestClientJWTStoreCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client_jwts.json")
	if err := os.WriteFile(path, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	store := newClientJWTStore(path)

	_, ok := store.Get("proxy-1")
	if ok {
		t.Fatal("expected no entry from a corrupt store file")
	}
}

func TestClientJWTStorePutGetRoundtrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client_jwts.json")
	store := newClientJWTStore(path)

	entry := clientJWTEntry{
		ByClientJWT: createFakeJWTWithClaims(map[string]interface{}{
			"client_id": testClientId,
			"exp":       float64(time.Now().Unix() + 86400),
		}),
		ClientID: testClientId,
		MintedAt: time.Now(),
	}
	if err := store.Put("proxy-1", entry); err != nil {
		t.Fatalf("Put failed: %v", err)
	}

	got, ok := store.Get("proxy-1")
	if !ok {
		t.Fatal("expected entry after Put")
	}
	if got.ClientID != testClientId {
		t.Errorf("ClientID = %q, want %q", got.ClientID, testClientId)
	}

	// A fresh store instance reading the same file should see the same entry.
	reloaded := newClientJWTStore(path)
	got, ok = reloaded.Get("proxy-1")
	if !ok {
		t.Fatal("expected entry to survive a reload from disk")
	}
	if got.ClientID != testClientId {
		t.Errorf("reloaded ClientID = %q, want %q", got.ClientID, testClientId)
	}
}

func TestClientJWTStorePruneStaleEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client_jwts.json")
	store := newClientJWTStore(path)

	if err := store.Put("stale-proxy", clientJWTEntry{
		ByClientJWT: "irrelevant",
		ClientID:    testClientId,
		MintedAt:    time.Now().Add(-clientJWTStaleAfter - 24*time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put("fresh-proxy", clientJWTEntry{
		ByClientJWT: "irrelevant",
		ClientID:    testClientId,
		MintedAt:    time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	reloaded := newClientJWTStore(path)
	reloaded.configured = map[string]struct{}{}
	if _, ok := reloaded.Get("stale-proxy"); ok {
		t.Error("expected stale entry to be pruned on load")
	}
	if _, ok := reloaded.Get("fresh-proxy"); !ok {
		t.Error("expected fresh entry to survive pruning")
	}
}

// TestClientJWTStorePruneSurvivesLaterFlush is a regression test: loadLocked
// prunes stale entries only in the in-memory map. flushLocked reloads the
// raw on-disk file (to merge concurrent writers) and, without re-applying
// the same filter, would write the stale entry straight back to disk the
// next time ANY other key flushed — silently undoing the prune. This puts a
// stale entry, reloads (pruning it in memory), flushes an unrelated key, and
// checks a fresh reload from disk still doesn't see the stale entry.
func TestClientJWTStorePruneSurvivesLaterFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client_jwts.json")
	store := newClientJWTStore(path)

	if err := store.Put("stale-proxy", clientJWTEntry{
		ByClientJWT: "irrelevant",
		ClientID:    testClientId,
		MintedAt:    time.Now().Add(-clientJWTStaleAfter - 24*time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// Reload: loadLocked prunes stale-proxy from this instance's in-memory
	// map, but the on-disk file still has it (loadLocked never writes).
	reloaded := newClientJWTStore(path)
	reloaded.configured = map[string]struct{}{}
	if _, ok := reloaded.Get("stale-proxy"); ok {
		t.Fatal("expected stale entry to be pruned on load")
	}

	// Flush an unrelated key. Before the fix, flushLocked's on-disk reload
	// pulls stale-proxy back in from disk and writes it out again.
	if err := reloaded.Put("unrelated-proxy", clientJWTEntry{
		ByClientJWT: "irrelevant",
		ClientID:    testClientId,
		MintedAt:    time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// A third, independent instance reading the same file must not see the
	// stale entry resurrected by the flush above.
	final := newClientJWTStore(path)
	if _, ok := final.Get("stale-proxy"); ok {
		t.Fatal("stale entry was resurrected on disk by an unrelated flush")
	}
	if _, ok := final.Get("unrelated-proxy"); !ok {
		t.Fatal("expected the unrelated flush's own entry to persist")
	}
}

func TestClientJWTStoreDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client_jwts.json")
	store := newClientJWTStore(path)

	if err := store.Put("proxy-1", clientJWTEntry{
		ByClientJWT: "irrelevant",
		ClientID:    testClientId,
		MintedAt:    time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.Delete("proxy-1"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, ok := store.Get("proxy-1"); ok {
		t.Fatal("expected entry to be gone after Delete")
	}

	// The eviction must persist to disk, not just the in-memory map.
	reloaded := newClientJWTStore(path)
	if _, ok := reloaded.Get("proxy-1"); ok {
		t.Fatal("expected deletion to survive a reload from disk")
	}
}

func TestClientJWTStoreDeleteMissingKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client_jwts.json")
	store := newClientJWTStore(path)

	if err := store.Delete("never-existed"); err != nil {
		t.Fatalf("Delete of a missing key should be a no-op, got: %v", err)
	}
}

func TestClientJWTStoreConcurrentPut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client_jwts.json")
	store := newClientJWTStore(path)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			key := filepath.Join("proxy", string(rune('a'+n%26)))
			_ = store.Put(key, clientJWTEntry{
				ByClientJWT: "irrelevant",
				ClientID:    testClientId,
				MintedAt:    time.Now(),
			})
		}(i)
	}
	wg.Wait()

	if _, ok := store.Get("proxy/a"); !ok {
		t.Error("expected at least one concurrent Put to have landed")
	}
}

func TestClientJWTStoreAnyNetworkID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client_jwts.json")
	store := newClientJWTStore(path)

	if got := store.AnyNetworkID(); got != "" {
		t.Fatalf("expected empty NetworkID from empty store, got %q", got)
	}

	_ = store.Put("p1", clientJWTEntry{
		ClientID: testClientId,
		MintedAt: time.Now(),
	})
	if got := store.AnyNetworkID(); got != "" {
		t.Fatalf("expected empty NetworkID when entries have no NetworkID, got %q", got)
	}

	_ = store.Put("p2", clientJWTEntry{
		ClientID:  testClientId,
		NetworkID: "net-test-123",
		MintedAt:  time.Now(),
	})
	if got := store.AnyNetworkID(); got != "net-test-123" {
		t.Fatalf("AnyNetworkID() = %q, want net-test-123", got)
	}

	// Conflicting network IDs in store must return empty (ambiguous)
	_ = store.Put("p3", clientJWTEntry{
		ClientID:  testClientId,
		NetworkID: "net-conflicting-456",
		MintedAt:  time.Now(),
	})
	if got := store.AnyNetworkID(); got != "" {
		t.Fatalf("AnyNetworkID() with conflicting networks = %q, want empty (ambiguous)", got)
	}
}

// A login for a proxy that is no longer desired must not survive a reload: it
// would sit on disk for the store's whole retention window, and a re-add of
// the same address would inherit a JWT minted for the old account. The two
// cases that must KEEP their login are a rotation (same identity, new
// password — that is exactly what makes a restart reuse the client_id) and
// the native "direct" transport, which is never in the desired set at all.
func TestAdoptLegacyPrunesLoginsForProxiesNoLongerDesired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client_jwts.json")
	store := newClientJWTStore(path)

	keptKey := "gw.example:1080\x1falice"      // still desired
	rotatedKey := "rot.example:1080\x1fbob"    // still desired, password changed
	droppedKey := "gone.example:1080\x1fcarol" // removed from the source
	for _, k := range []string{keptKey, rotatedKey, droppedKey, directProxyKey} {
		if err := store.Put(k, clientJWTEntry{
			ByClientJWT: "jwt-for-" + k,
			ClientID:    testClientId,
			MintedAt:    time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	desired := []*connect.ProxySettings{
		{Network: "tcp", Address: "gw.example:1080", Auth: &proxy.Auth{User: "alice", Password: "p1"}},
		// Same identity as the stored entry: the user is unchanged, only the
		// password. This is a rotation, not a removal.
		{Network: "tcp", Address: "rot.example:1080", Auth: &proxy.Auth{User: "bob", Password: "newpass"}},
	}
	store.AdoptLegacy(desired)
	store.PruneUndesired(desired, true)

	if _, ok := store.Get(keptKey); !ok {
		t.Error("a still-desired proxy lost its login")
	}
	if _, ok := store.Get(rotatedKey); !ok {
		t.Error("a rotated proxy lost its login: a restart would mint a fresh client_id and lose its reliability history")
	}
	if _, ok := store.Get(directProxyKey); !ok {
		t.Error("the native direct transport lost its login; it is never in the desired set")
	}
	if _, ok := store.Get(droppedKey); ok {
		t.Error("a removed proxy kept its login: a re-add would inherit the old account's JWT")
	}

	// And it must be gone from disk, not just from memory.
	reloaded := newClientJWTStore(path)
	if _, ok := reloaded.Get(droppedKey); ok {
		t.Error("the removed proxy's login survived on disk")
	}
}

func TestClientJWTStoreCorruptRetriesPreserveBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store")
	good := path + "-20000101.bak"
	if err := os.WriteFile(good, []byte(`{"direct":{"client_id":"saved"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	s := newClientJWTStore(path)
	for i := 0; i < clientJWTMaxBackups; i++ {
		if _, _, err := s.login("slot"); err == nil {
			t.Fatal("accepted corruption")
		}
		files, _ := filepath.Glob(path + "-*.bak")
		for _, file := range files {
			if err := os.Chtimes(file, time.Unix(1, 0), time.Unix(1, 0)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := os.Stat(good); err != nil {
		t.Fatal("last good backup evicted", err)
	}
	if data, err := os.ReadFile(path + ".corrupt"); err != nil || string(data) != "{" {
		t.Fatal("lost damaged bytes", err)
	}
	if err := os.Rename(good, path); err != nil {
		t.Fatal(err)
	}
	if entry, ok, err := s.login("direct"); err != nil || !ok || entry.ClientID != "saved" {
		t.Fatal("failed to reload restored file", err)
	}
}

func TestClientJWTStoreRefusesUnreadableStoreOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store")
	for _, data := range []string{"", "null", "{"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		s := newClientJWTStore(path)
		if err := s.Put("slot", clientJWTEntry{ByClientJWT: "token", ClientID: testClientId}); err == nil {
			t.Fatal("Put overwrote an unreadable store")
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != data {
			t.Fatal("lost original bytes")
		}
		if err := s.rotateSameIdentity("slot", clientJWTEntry{ByClientJWT: "token", ClientID: testClientId}, func() bool { return true }); err == nil {
			t.Fatal("renewal overwrote an unreadable store")
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != data {
			t.Fatal("lost original bytes on renewal")
		}
	}
}

// Stop on both sides of publication and reopen the store as a restart would.
func TestDamagedRejectCommitsCustodyWithTheStore(t *testing.T) {
	for _, mode := range []string{"success", "rename-fails", "check-fails", "after-rename", "close-fails", "marker-fails"} {
		t.Run(mode, func(t *testing.T) {
			storeDir, clientDir := t.TempDir(), t.TempDir()
			networkPath := filepath.Join(clientDir, "jwt")
			clientPath := filepath.Join(clientDir, ".provider.jwt")
			network, id := connect.NewId().String(), connect.NewId()
			account := createFakeJWTWithClaims(map[string]any{"network_id": network, "exp": 2200000000})
			token := createFakeJWTWithClaims(map[string]any{"network_id": network, "client_id": id.String(), "device_id": connect.NewId().String(), "exp": 2200000000})
			if err := clientauth.WriteToken(networkPath, account); err != nil {
				t.Fatal(err)
			}
			if err := clientauth.WriteToken(clientPath, token); err != nil {
				t.Fatal(err)
			}
			storePath := filepath.Join(storeDir, ".client_jwts.json")
			defer withGlobalStore(t, storePath)()
			entry := clientJWTEntry{ByClientJWT: token, ClientID: id.String(), NetworkID: network, MintedAt: time.Unix(2100000000, 0)}
			if err := loadGlobalClientJWTStore().Put("slot", entry); err != nil {
				t.Fatal(err)
			}
			if mode == "rename-fails" {
				previous := atomicFileRename
				atomicFileRename = func(from, to string) error {
					if to == storePath && strings.HasPrefix(filepath.Base(from), ".client_jwts-") {
						if !clientJWTRejected(clientPath) {
							t.Fatal("store rename preceded rejection proof")
						}
						return errors.New("injected final rename failure")
					}
					return previous(from, to)
				}
				t.Cleanup(func() { atomicFileRename = previous })
			}
			stop := errors.New("injected custody failure")
			if mode == "marker-fails" {
				if err := os.Mkdir(clientPath+".rejected", 0700); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "after-rename" || mode == "close-fails" {
				previous := rejectStoredLogin
				t.Cleanup(func() { rejectStoredLogin = previous })
				rejectStoredLogin = func(owner *clientauth.ProviderClientKeyOwner, path, expected string, proof clientauth.RemovalProof, current func() bool, publish func() error) error {
					if mode == "after-rename" {
						return previous(owner, path, expected, proof, current, func() error {
							if err := publish(); err != nil {
								return err
							}
							return stop
						})
					}
					// Return a close failure after the real removal and close.
					if err := previous(owner, path, expected, proof, current, publish); err != nil {
						return err
					}
					return stop
				}
			}
			if mode == "check-fails" {
				// The sign-in changed before the custody commit: the rejection
				// is refused before either file changes.
				other := createFakeJWTWithClaims(map[string]any{"network_id": connect.NewId().String(), "exp": 2200000000})
				if err := clientauth.WriteToken(networkPath, other); err != nil {
					t.Fatal(err)
				}
			}
			d := &damagedStoredIdentity{Entry: entry, ClientPath: clientPath, Custody: token, Confirm: true, Account: account}
			err := d.reject(t.Context(), loadGlobalClientJWTStore(), "slot", nil, networkPath, account)
			_, credentialErr := clientauth.ReadToken(clientPath)
			_, markerErr := clientauth.ReadToken(clientPath + ".rejected")
			_, saved := loadGlobalClientJWTStore().Get("slot")
			_, onDisk := newClientJWTStore(storePath).Get("slot")
			committed := mode == "success" || mode == "after-rename" || mode == "close-fails"
			wantProof := committed || mode == "rename-fails"
			removed := mode == "success" || mode == "close-fails"
			if (err == nil) != (mode == "success") || (markerErr == nil) != wantProof || saved == committed || onDisk == committed || os.IsNotExist(credentialErr) != removed {
				t.Fatalf("err=%v credentialErr=%v markerErr=%v saved=%t onDisk=%t", err, credentialErr, markerErr, saved, onDisk)
			}
			if !removed {
				if got, err := clientauth.ReadToken(clientPath); err != nil || got != token {
					t.Fatal("original credential lost", err)
				}
			}
			if (mode == "after-rename" || mode == "close-fails") && !errors.Is(err, stop) {
				t.Fatal("failed to propagate fault", err)
			}
		})
	}
}

// An unflushed in-memory last-use stamp is not an identity change: a confirmed
// rejection must still reach custody and the store.
func TestDamagedRejectIgnoresUnflushedLastUseStamp(t *testing.T) {
	storeDir, clientDir := t.TempDir(), t.TempDir()
	networkPath := filepath.Join(clientDir, "jwt")
	clientPath := filepath.Join(clientDir, ".provider.jwt")
	network, id := connect.NewId().String(), connect.NewId()
	account := createFakeJWTWithClaims(map[string]any{"network_id": network, "exp": 2200000000})
	token := createFakeJWTWithClaims(map[string]any{"network_id": network, "client_id": id.String(), "device_id": connect.NewId().String(), "exp": 2200000000})
	if err := clientauth.WriteToken(networkPath, account); err != nil {
		t.Fatal(err)
	}
	if err := clientauth.WriteToken(clientPath, token); err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(storeDir, ".client_jwts.json")
	defer withGlobalStore(t, storePath)()
	entry := clientJWTEntry{ByClientJWT: token, ClientID: id.String(), NetworkID: network, MintedAt: time.Unix(2100000000, 0)}
	if err := loadGlobalClientJWTStore().Put("slot", entry); err != nil {
		t.Fatal(err)
	}
	if !loadGlobalClientJWTStore().Touch("slot") {
		t.Fatal("Touch did not stamp the saved entry")
	}
	stamped, ok, err := loadGlobalClientJWTStore().login("slot")
	if err != nil || !ok || !stamped.LastUsedAt.After(entry.LastUsedAt) {
		t.Fatalf("in-memory entry was not stamped: %+v ok=%v err=%v", stamped, ok, err)
	}
	if onDisk, ok := newClientJWTStore(storePath).Get("slot"); !ok || !onDisk.LastUsedAt.IsZero() {
		t.Fatalf("the stamp reached disk before the test: %+v ok=%v", onDisk, ok)
	}
	d := &damagedStoredIdentity{Entry: stamped, ClientPath: clientPath, Custody: token, Confirm: true, Account: account}
	if err := d.reject(t.Context(), loadGlobalClientJWTStore(), "slot", nil, networkPath, account); err != nil {
		t.Fatalf("reject refused an unflushed last-use stamp: %v", err)
	}
	if _, credentialErr := clientauth.ReadToken(clientPath); credentialErr == nil {
		t.Fatal("reject left the rejected credential in place")
	}
	if _, markerErr := clientauth.ReadToken(clientPath + ".rejected"); markerErr != nil {
		t.Fatalf("reject wrote no rejection marker: %v", markerErr)
	}
	if _, ok := loadGlobalClientJWTStore().Get("slot"); ok {
		t.Fatal("reject left the rejected entry in the store")
	}
}

// Repair compares the login identity, not an unflushed last-use stamp.
func TestRepairLoginIgnoresUnflushedLastUseStamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".client_jwts.json")
	store := newClientJWTStore(path)
	original := clientJWTEntry{ByClientJWT: "client-token", ClientID: "broken", NetworkID: "net-1", MintedAt: time.Unix(2100000000, 0)}
	if err := store.Put("slot", original); err != nil {
		t.Fatal(err)
	}
	if !store.Touch("slot") {
		t.Fatal("Touch did not stamp the saved entry")
	}
	stamped, ok, err := store.login("slot")
	if err != nil || !ok || !stamped.LastUsedAt.After(original.LastUsedAt) {
		t.Fatalf("in-memory entry was not stamped: %+v ok=%v err=%v", stamped, ok, err)
	}
	repaired := stamped
	repaired.ClientID = testClientId
	if err := store.repairLogin("slot", stamped, repaired); err != nil {
		t.Fatalf("repair refused an unflushed last-use stamp: %v", err)
	}
	saved, ok := newClientJWTStore(path).Get("slot")
	if !ok || saved.ClientID != testClientId {
		t.Fatalf("repair did not persist: %+v ok=%v", saved, ok)
	}
}
