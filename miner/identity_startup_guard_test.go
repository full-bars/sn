package miner

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/urfoundation/sn/clientauth"
	"github.com/urnetwork/connect"
)

func TestRecoveryStartupOwner(t *testing.T) {
	path, client := testRecoveryDir(t)
	defer withGlobalStore(t, filepath.Join(filepath.Dir(path), "store"))()
	store := loadGlobalClientJWTStore()
	network := connect.NewId().String()
	account := createFakeJWTWithClaims(map[string]any{"network_id": network, "exp": 2200000000})
	key := "slot"
	defer identityRecoveryClear(key)
	entry := clientJWTEntry{NetworkID: network, ClientID: connect.NewId().String(), ByClientJWT: "broken", MintedAt: time.Unix(2100000000, 0)}
	for _, mode := range []string{"sibling", "installed", "changed", "unreadable", "parked"} {
		t.Run(mode, func(t *testing.T) {
			client = filepath.Join(filepath.Dir(path), mode)
			if err := store.Put(key, entry); err != nil {
				t.Fatal(err)
			}
			bearer := account
			if mode == "sibling" || mode == "unreadable" {
				bearer = createFakeJWTWithClaims(map[string]any{"network_id": network, "client_id": connect.NewId().String(), "exp": 2200000000})
			}
			if err := clientauth.WriteToken(path, bearer); err != nil {
				t.Fatal(err)
			}
			d := &damagedStoredIdentity{ClientPath: client, Entry: entry, Account: bearer, Confirm: mode != "unreadable"}
			if !d.Confirm {
				d.Entry.ClientID = "bad"
			}
			gate := newProxyAdmissionGate(newAuthRateLimiter(1000, 1000, 10))
			admissions, renewals := 0, 0
			var decisions []damagedIdentityDecision
			var park func(int)
			park = func(n int) {
				h, err := admitProviderSignIn(t.Context(), gate, 0)
				if err != nil {
					t.Fatal(err)
				}
				admissions++
				defer h.release()
				if n == 0 {
					return
				}
				ctx := withProxyAdmissionHold(t.Context(), h)
				decision, _, _ := handleDamagedSavedIdentity(ctx, d, bearer, path, key, store, func(context.Context, string, connect.Id) (string, error) {
					if !h.held() {
						t.Fatal("renewal skipped admission")
					}
					renewals++
					return "", errClientMissing
				}, func(context.Context, time.Duration) error {
					switch mode {
					case "installed":
						return clientauth.WriteToken(client, "new")
					case "changed":
						other := entry
						other.ByClientJWT = "updated"
						return store.Put(key, other)
					case "parked":
						if n == 1 && len(gate.concurrency) == cap(gate.concurrency) {
							t.Fatal("five parked slots blocked the sixth")
						}
						park(n - 1)
					}
					return nil
				}, func() bool { return true })
				decisions = append(decisions, decision)
				if mode != "parked" && decision != retryDamagedIdentity {
					t.Fatal("unsafe rejection")
				}
			}
			if mode == "parked" {
				park(5)
				if admissions != 6 || renewals != 5 {
					t.Fatalf("parked admissions=%d renewals=%d, want 6 and 5", admissions, renewals)
				}
				if len(decisions) != 5 {
					t.Fatalf("parked decisions=%d, want 5", len(decisions))
				}
				for _, decision := range decisions {
					if decision != replaceDamagedIdentity {
						t.Fatalf("parked decision=%v, want replace", decision)
					}
				}
			} else {
				park(1)
				if admissions != 1 || renewals != 0 {
					t.Fatalf("%s admissions=%d renewals=%d, want 1 and 0", mode, admissions, renewals)
				}
			}
		})
	}
}
