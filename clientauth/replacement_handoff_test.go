package clientauth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

type replacementHandoffFixture struct {
	*freshRegistrationFixture
	owner *ProviderClientKeyOwner
	scope RegistrationScope
	oldId string
}

// newReplacementHandoffFixture leaves adopted (existing-client marker) custody
// for a rejected client: the credential is gone, the tombstone and the marker
// naming the rejected client remain.
func newReplacementHandoffFixture(t *testing.T) *replacementHandoffFixture {
	t.Helper()
	fixture := newFreshRegistrationFixture(t)
	owner := fixture.clientKeyOwner(t)
	oldId := "00000000-0000-0000-0000-000000000502"
	if err := WriteToken(fixture.clientPath, freshRegistrationToken(t, oldId, "seed")); err != nil {
		t.Fatal(err)
	}
	if _, id, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", false); err != nil || id.String() != oldId {
		t.Fatalf("adopting the rejected candidate identity: id=%s err=%v", id, err)
	}
	restore := SetRemovalCheck(func(string) bool { return true })
	if err := MarkRejected(fixture.clientPath, fixture.networkPath); err != nil {
		restore()
		t.Fatal(err)
	}
	restore()
	if _, err := os.Stat(fixture.clientPath + ".rejected"); err != nil {
		t.Fatal("the rejected client has no tombstone", err)
	}
	if _, err := os.Stat(fixture.clientPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the rejected credential stayed on disk", err)
	}
	public := ed25519.NewKeyFromSeed(owner.Seed()).Public().(ed25519.PublicKey)
	scope := RegistrationScope{Endpoint: fixture.scope.Endpoint, ClientKey: "0x" + hex.EncodeToString(public), ClientRole: providerClientRole, ClientSlot: "direct"}
	return &replacementHandoffFixture{freshRegistrationFixture: fixture, owner: owner, scope: scope, oldId: oldId}
}

func (self *replacementHandoffFixture) assertAdopted(t *testing.T, token string, id connect.Id, allocations int) {
	t.Helper()
	if id == (connect.Id{}) || id.String() == self.oldId {
		t.Fatalf("adopted id = %s, want a new client distinct from %s", id, self.oldId)
	}
	stored, err := ReadToken(self.clientPath)
	if err != nil || stored != token {
		t.Fatalf("stored credential does not match the adopted token: err=%v", err)
	}
	if _, err := os.Stat(self.clientPath + ".registration.handoff"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the handoff record was left behind", err)
	}
	if _, err := os.Stat(self.clientPath + ".rejected"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the tombstone was left behind", err)
	}
	for _, name := range []string{".registration", ".registration.started", ".registration.allocation"} {
		if _, err := os.Stat(self.clientPath + name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("abandoned custody %s was left behind: %v", name, err)
		}
	}
	marker, err := os.ReadFile(self.clientPath + ".registration.existing")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(marker, []byte(id.String())) || bytes.Contains(marker, []byte(self.oldId)) {
		t.Fatalf("existing-client marker does not name the adopted client: %s", marker)
	}
	if versioned, legacy, allocated, _ := self.counts(); versioned != 0 || legacy != 1 || allocated != allocations {
		t.Fatalf("API calls after adoption: versioned=%d legacy=%d allocations=%d, want versioned=0 legacy=1 allocations=%d", versioned, legacy, allocated, allocations)
	}
}

func TestProviderReplacementRecordsHandoffAndAdoptsIt(t *testing.T) {
	fixture := newReplacementHandoffFixture(t)
	token, id, err := fixture.owner.ReplaceRejectedClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", func(string, []byte) (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	fixture.assertAdopted(t, token, id, 1)
	if _, loaded, err := fixture.owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", false); err != nil || loaded != id {
		t.Fatalf("a retained start after the replacement loaded %s err=%v, want %s", loaded, err, id)
	}
	if versioned, legacy, allocated, _ := fixture.counts(); versioned != 0 || legacy != 1 || allocated != 1 {
		t.Fatalf("a retained start made new API allocations: versioned=%d legacy=%d allocations=%d", versioned, legacy, allocated)
	}
}

// Every interruption point of a replacement keeps the handoff record, and the
// next attempt finishes that handoff without allocating another client.
func TestInterruptedReplacementHandoffIsAdoptedWithoutAllocation(t *testing.T) {
	stop := errors.New("synthetic interruption")
	for _, step := range []string{"handoff", "record", "anchor", "credential", "marker", "tombstone", "allocation"} {
		for _, recover := range []string{"replace", "load"} {
			t.Run(step+"/"+recover, func(t *testing.T) {
				fixture := newReplacementHandoffFixture(t)
				hooks := registrationHooks{replaceRejected: true, beforeReplace: func(string, []byte) (string, error) { return "", nil }, afterFreshStep: func(got string) error {
					if got == step {
						return stop
					}
					return nil
				}}
				if _, _, err := registerFreshClientJwtWithCustody(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "provider", fixture.scope, true, fixture.owner.store, hooks); !errors.Is(err, stop) {
					t.Fatalf("replacement interruption = %v, want the synthetic stop", err)
				}
				if _, err := os.Stat(fixture.clientPath + ".registration.handoff"); err != nil {
					t.Fatal("the interrupted replacement left no handoff record", err)
				}
				if versioned, legacy, allocated, _ := fixture.counts(); versioned != 0 || legacy != 1 || allocated != 1 {
					t.Fatalf("allocation before recovery: versioned=%d legacy=%d allocations=%d", versioned, legacy, allocated)
				}

				var token string
				var id connect.Id
				var err error
				if recover == "replace" {
					token, id, err = fixture.owner.ReplaceRejectedClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", func(string, []byte) (string, error) { return "", nil })
				} else {
					token, id, err = fixture.owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", false)
				}
				if err != nil {
					t.Fatalf("recovery did not adopt the handoff: %v", err)
				}
				if got := fixture.api.GetByJwt(); got != token {
					t.Fatalf("recovery left the API configured with %q, want the adopted client token", got)
				}
				fixture.assertAdopted(t, token, id, 1)
			})
		}
	}
}

// A completion interrupted midway resumes from the still-present handoff
// record, without asking the API for another client.
func TestReplacementHandoffCompletionResumesAfterInterruption(t *testing.T) {
	stop := errors.New("synthetic completion interruption")
	steps := []string{"recover-record", "recover-anchor", "recover-credential", "recover-marker", "recover-tombstone", "recover-allocation"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			fixture := newReplacementHandoffFixture(t)
			first := registrationHooks{replaceRejected: true, beforeReplace: func(string, []byte) (string, error) { return "", nil }, afterFreshStep: func(got string) error {
				if got == "credential" {
					return stop
				}
				return nil
			}}
			if _, _, err := registerFreshClientJwtWithCustody(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "provider", fixture.scope, true, fixture.owner.store, first); !errors.Is(err, stop) {
				t.Fatalf("initial interruption = %v", err)
			}
			second := registrationHooks{replaceRejected: true, beforeReplace: func(string, []byte) (string, error) { return "", nil }, afterFreshStep: func(got string) error {
				if got == step {
					return stop
				}
				return nil
			}}
			if _, _, err := registerFreshClientJwtWithCustody(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "provider", fixture.scope, true, fixture.owner.store, second); !errors.Is(err, stop) {
				t.Fatalf("completion interruption at %s = %v", step, err)
			}
			if versioned, legacy, allocated, _ := fixture.counts(); versioned != 0 || legacy != 1 || allocated != 1 {
				t.Fatalf("completion interruption allocated again: versioned=%d legacy=%d allocations=%d", versioned, legacy, allocated)
			}
			token, id, err := fixture.owner.ReplaceRejectedClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", func(string, []byte) (string, error) { return "", nil })
			if err != nil {
				t.Fatalf("final recovery: %v", err)
			}
			fixture.assertAdopted(t, token, id, 1)
		})
	}
}

// A non-replacement fresh registration interrupted after its credential write
// is adopted by the next retained-custody start instead of allocating again.
func TestInterruptedFreshRegistrationHandoffIsAdopted(t *testing.T) {
	stop := errors.New("synthetic interruption")
	fixture := newFreshRegistrationFixture(t)
	owner := fixture.clientKeyOwner(t)
	_, initialId, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true)
	if err != nil {
		t.Fatal(err)
	}
	public := ed25519.NewKeyFromSeed(owner.Seed()).Public().(ed25519.PublicKey)
	scope := RegistrationScope{Endpoint: fixture.scope.Endpoint, ClientKey: "0x" + hex.EncodeToString(public), ClientRole: providerClientRole, ClientSlot: "direct"}
	hooks := registrationHooks{afterFreshStep: func(got string) error {
		if got == "credential" {
			return stop
		}
		return nil
	}}
	if _, _, err := registerFreshClientJwtWithCustody(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "provider", scope, true, owner.store, hooks); !errors.Is(err, stop) {
		t.Fatalf("fresh interruption = %v", err)
	}
	if versioned, legacy, allocated, _ := fixture.counts(); versioned != 1 || legacy != 1 || allocated != 2 {
		t.Fatalf("fresh interruption API counts: versioned=%d legacy=%d allocations=%d", versioned, legacy, allocated)
	}
	freshToken, err := ReadToken(fixture.clientPath)
	if err != nil {
		t.Fatal(err)
	}
	freshIdentity, err := registrationIdentity(freshToken)
	if err != nil || !validRegistrationIdentityId(freshIdentity.clientId) {
		t.Fatalf("interrupted fresh credential is not a valid client identity: %v", err)
	}
	if freshIdentity.clientId == initialId.String() {
		t.Fatalf("interrupted fresh registration reused the initial identity %s", initialId)
	}
	token, id, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", false)
	if err != nil {
		t.Fatalf("retained start did not adopt the fresh handoff: %v", err)
	}
	if id.String() != freshIdentity.clientId {
		t.Fatalf("retained start adopted client %s, want the interrupted fresh client %s", id, freshIdentity.clientId)
	}
	recovered, err := registrationIdentity(token)
	if err != nil || recovered.clientId != freshIdentity.clientId || recovered.deviceId != freshIdentity.deviceId || !recovered.registrationPrincipal.equal(freshIdentity.registrationPrincipal) {
		t.Fatalf("retained start credential %q does not match the interrupted fresh identity %s (%v)", token, freshIdentity.clientId, err)
	}
	if id == initialId {
		t.Fatalf("retained start restored the initial identity %s instead of the fresh one", initialId)
	}
	stored, err := ReadToken(fixture.clientPath)
	if err != nil || stored != token {
		t.Fatalf("adopted fresh credential mismatch: err=%v", err)
	}
	if _, err := os.Stat(fixture.clientPath + ".registration.handoff"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("fresh handoff record was left behind", err)
	}
	if versioned, legacy, allocated, _ := fixture.counts(); versioned != 1 || legacy != 1 || allocated != 2 {
		t.Fatalf("retained start allocated again: versioned=%d legacy=%d allocations=%d", versioned, legacy, allocated)
	}
}

// A handoff record belongs to the scope that allocated the client. Recovery
// under another endpoint must refuse before changing any pending custody.
func TestFreshRegistrationHandoffRefusesDifferentScope(t *testing.T) {
	stop := errors.New("synthetic interruption")
	fixture := newFreshRegistrationFixture(t)
	owner := fixture.clientKeyOwner(t)
	initialToken, initialId, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true)
	if err != nil || initialId == (connect.Id{}) {
		t.Fatalf("initial versioned registration: id=%v err=%v", initialId, err)
	}
	public := ed25519.NewKeyFromSeed(owner.Seed()).Public().(ed25519.PublicKey)
	scope := RegistrationScope{Endpoint: fixture.scope.Endpoint, ClientKey: "0x" + hex.EncodeToString(public), ClientRole: providerClientRole, ClientSlot: "direct"}
	hooks := registrationHooks{afterFreshStep: func(got string) error {
		if got == "handoff" {
			return stop
		}
		return nil
	}}
	if _, _, err := registerFreshClientJwtWithCustody(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "provider", scope, true, owner.store, hooks); !errors.Is(err, stop) {
		t.Fatalf("fresh interruption = %v", err)
	}
	recordBefore, err := os.ReadFile(fixture.clientPath + ".registration")
	if err != nil {
		t.Fatal(err)
	}
	if credential, err := ReadToken(fixture.clientPath); err != nil || credential != initialToken {
		t.Fatalf("interrupted allocation changed the credential: %q err=%v", credential, err)
	}

	// The same slot opened against another API endpoint is a different scope.
	otherServer := httptest.NewServer(http.HandlerFunc(fixture.serveHttp))
	t.Cleanup(otherServer.Close)
	otherApi, closeOther := testApi(t, otherServer.URL)
	t.Cleanup(closeOther)
	versionedBefore, legacyBefore, allocatedBefore, _ := fixture.counts()
	if token, id, err := owner.LoadOrRegisterClientJwt(t.Context(), otherApi, fixture.networkPath, fixture.clientPath, "direct", false); err == nil {
		t.Fatalf("recovery under another scope adopted %s (%s) without refusing", id, token)
	}
	if versioned, legacy, allocated, _ := fixture.counts(); versioned != versionedBefore || legacy != legacyBefore || allocated != allocatedBefore {
		t.Fatalf("scope change reached the API: versioned %d->%d legacy %d->%d allocations %d->%d", versionedBefore, versioned, legacyBefore, legacy, allocatedBefore, allocated)
	}
	for _, name := range []string{".registration.handoff", ".registration", ".registration.started"} {
		if _, err := os.Stat(fixture.clientPath + name); err != nil {
			t.Fatalf("refused scope change removed %s: %v", name, err)
		}
	}
	if _, err := os.Stat(fixture.clientPath + ".registration.existing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused scope change wrote an existing-client marker: %v", err)
	}
	if recordAfter, err := os.ReadFile(fixture.clientPath + ".registration"); err != nil || !bytes.Equal(recordAfter, recordBefore) {
		t.Fatalf("refused scope change edited the original registration: err=%v", err)
	}
	if credential, err := ReadToken(fixture.clientPath); err != nil || credential != initialToken {
		t.Fatalf("refused scope change replaced the credential: %q err=%v", credential, err)
	}

	// The original scope still adopts the client the interruption allocated.
	if token, id, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", false); err != nil || id == initialId || id == (connect.Id{}) || token == "" {
		t.Fatalf("original scope recovery: id=%s err=%v", id, err)
	}
	if versioned, legacy, allocated, _ := fixture.counts(); versioned != versionedBefore || legacy != legacyBefore || allocated != allocatedBefore {
		t.Fatalf("original scope recovery changed API allocations: versioned %d->%d legacy %d->%d allocations %d->%d", versionedBefore, versioned, legacyBefore, legacy, allocatedBefore, allocated)
	}
	if _, err := os.Stat(fixture.clientPath + ".registration.handoff"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("handoff was not cleared after the original scope adopted it", err)
	}
}

// The server may have created a client before the handoff could be written.
// A later recovery turn must not send a new allocation in that case.
func TestReplacementLostReplyBlocksAnotherAllocation(t *testing.T) {
	f := newReplacementHandoffFixture(t)
	f.legacyClients = make(map[string]string)
	f.legacyLostReply = true
	check := func(string, []byte) (string, error) { return "", nil }
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, _, err := f.owner.ReplaceRejectedClientJwt(ctx, f.api, f.networkPath, f.clientPath, "direct", check); err == nil {
		t.Fatal("lost response reported success")
	}
	_, posts, allocated, _ := f.counts()
	if posts == 0 || allocated != 1 {
		t.Fatal("want exactly one logical allocation", posts, allocated)
	}
	f.stateLock.Lock()
	f.legacyLostReply = false
	f.stateLock.Unlock()
	_, _, err := f.owner.ReplaceRejectedClientJwt(t.Context(), f.api, f.networkPath, f.clientPath, "direct", check)
	_, again, total, _ := f.counts()
	if !IsClientAllocationUnresolved(err) || again != posts || total != allocated || !f.allocationMarkerAtRequest() {
		t.Fatalf("after a lost reply, requests %d -> %d and allocations %d -> %d, error %v", posts, again, allocated, total, err)
	}
}

func TestConfirmedStoreRejectionBlocksBootstrapAcrossRestart(t *testing.T) {
	for _, fail := range []bool{true, false} {
		f := newFreshRegistrationFixture(t)
		owner := f.clientKeyOwner(t)
		stop := errors.New("rename failed")
		err := RejectStoredLogin(owner, f.clientPath, "", RemovalProof{Client: testClientId}, func() bool { return true }, func() error {
			if _, err := ReadToken(rejectionPath(f.clientPath)); err != nil {
				t.Fatal("publish before proof", err)
			}
			if fail {
				return stop
			}
			return nil
		})
		if fail && !errors.Is(err, stop) || !fail && err != nil {
			t.Fatal(err)
		}
		_, _, err = owner.LoadOrRegisterClientJwt(t.Context(), f.api, f.networkPath, f.clientPath, "direct", true)
		if !IsClientRevoked(err) {
			t.Fatal("retained bootstrap bypassed proof", err)
		}
		_, _, err = owner.RegisterFreshClientJwt(t.Context(), f.api, f.networkPath, f.clientPath, "direct", true)
		if !IsClientRevoked(err) {
			t.Fatal("fresh bootstrap bypassed proof", err)
		}
		if v, l, n, _ := f.counts(); v+l+n != 0 {
			t.Fatal("unexpected registration", v, l, n)
		}
	}
}

func TestReplacementGuardStopsBeforeSend(t *testing.T) {
	f := newReplacementHandoffFixture(t)
	stop := errors.New("stop before request")
	hooks := registrationHooks{replaceRejected: true, beforeReplace: func(string, []byte) (string, error) { return "", nil }, afterFreshStep: func(step string) error {
		if step == "guard" {
			return stop
		}
		return nil
	}}
	if _, _, err := registerFreshClientJwtWithCustody(t.Context(), f.api, f.networkPath, f.clientPath, "provider", f.scope, true, f.owner.store, hooks); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	_, _, err := f.owner.ReplaceRejectedClientJwt(t.Context(), f.api, f.networkPath, f.clientPath, "direct", hooks.beforeReplace)
	if !IsClientAllocationUnresolved(err) {
		t.Fatal(err)
	}
	if v, l, n, _ := f.counts(); v+l+n != 0 {
		t.Fatal("unexpected registration", v, l, n)
	}
}

func TestReissuedLoginSurvivesInterruptedReplacement(t *testing.T) {
	for _, step := range []string{"handoff", "credential", "tombstone", "allocation"} {
		t.Run(step, func(t *testing.T) {
			f := newReplacementHandoffFixture(t)
			stop := errors.New("interrupted reissue")
			token := freshRegistrationToken(t, f.oldId, "reissued")
			hooks := registrationHooks{replaceRejected: true, beforeReplace: func(string, []byte) (string, error) { return token, nil }, afterFreshStep: func(got string) error {
				if got == step {
					return stop
				}
				return nil
			}}
			if _, _, err := registerFreshClientJwtWithCustody(t.Context(), f.api, f.networkPath, f.clientPath, "provider", f.scope, true, f.owner.store, hooks); !errors.Is(err, stop) {
				t.Fatal(err)
			}
			got, id, err := f.owner.ReplaceRejectedClientJwt(t.Context(), f.api, f.networkPath, f.clientPath, "direct", nil)
			if err != nil || got != token || id.String() != f.oldId {
				t.Fatal("lost reissued login", err)
			}
			if v, l, n, _ := f.counts(); v+l+n != 0 {
				t.Fatal("unexpected registration", v, l, n)
			}
			if _, err := os.Stat(rejectionPath(f.clientPath)); !os.IsNotExist(err) {
				t.Fatal("stale rejection", err)
			}
		})
	}
}

func TestUnscopedHandoffCannotOverwriteCustody(t *testing.T) {
	f := newReplacementHandoffFixture(t)
	path := f.clientPath + ".registration.handoff"
	raw := []byte(`{"schema":"urnetwork-fresh-registration-handoff-v1","replace_rejected":true,"by_client_jwt":"` + freshRegistrationToken(t, testClientId, "unknown scope") + `"}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.owner.ReplaceRejectedClientJwt(t.Context(), f.api, f.networkPath, f.clientPath, "direct", nil); err == nil {
		t.Fatal("accepted an unscoped handoff")
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, got) {
		t.Fatal("changed unowned handoff", err)
	}
	if _, err := os.Stat(f.clientPath); !os.IsNotExist(err) {
		t.Fatal("unexpected credential", err)
	}
	if _, err := os.Stat(rejectionPath(f.clientPath)); err != nil {
		t.Fatal("lost rejection", err)
	}
	if v, l, n, _ := f.counts(); v+l+n != 0 {
		t.Fatal("unexpected allocation", v, l, n)
	}
}

func TestFreshRestartCannotRepeatUnresolvedAllocation(t *testing.T) {
	f := newFreshRegistrationFixture(t)
	owner := f.clientKeyOwner(t)
	f.legacyClients = make(map[string]string)
	f.legacyLostReply = true
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, _, err := owner.RegisterFreshClientJwt(ctx, f.api, f.networkPath, f.clientPath, "direct", true); err == nil {
		t.Fatal("lost reply succeeded")
	}
	_, posts, allocated, _ := f.counts()
	if posts == 0 || allocated != 1 || !f.allocationMarkerAtRequest() {
		t.Fatal("want one guarded allocation", posts, allocated)
	}
	_, _, err := owner.RegisterFreshClientJwt(t.Context(), f.api, f.networkPath, f.clientPath, "direct", true)
	_, again, total, _ := f.counts()
	if !IsClientAllocationUnresolved(err) || again != posts || total != allocated {
		t.Fatal("repeated allocation", err, posts, again, allocated, total)
	}
}
