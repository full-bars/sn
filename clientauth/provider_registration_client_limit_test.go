package clientauth

// A provider install whose durable registration is refused for the network's
// client allowance falls back to the legacy provide-intent mint: the versioned
// request cannot declare provide intent, the server therefore counts the
// install as an ordinary device, and the refusal binds nothing. Every identity
// and credential here is synthetic.

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
)

func TestProviderRegistrationFallsBackToProvideIntentWhenTheNetworkIsFull(t *testing.T) {
	fixture := newFreshRegistrationFixture(t)
	fixture.versionedRefusal = &sdk.RegisterNetworkClientError{Code: "client_limit", Message: "Client limit exceeded."}
	owner := fixture.clientKeyOwner(t)

	token, id, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true)
	if err != nil || token == "" || id.String() == "" {
		t.Fatalf("registration did not take the provide-intent route: token=%q id=%s err=%v", token, id, err)
	}
	versioned, legacy, allocations, _ := fixture.counts()
	if versioned != 1 || legacy != 1 || allocations != 1 {
		t.Fatalf("versioned=%d legacy=%d allocations=%d, want one refused versioned request and one legacy allocation", versioned, legacy, allocations)
	}
	request := fixture.legacyRequest
	if request == nil || request.ClientId != nil || request.DeviceDescription != "provider" || !request.ProvideIntent {
		t.Fatalf("fallback request = %+v, want a no-client-id provider-intent request", request)
	}
	stored, err := ReadToken(fixture.clientPath)
	if err != nil || stored != token {
		t.Fatalf("credential = %q err=%v, want the fallback token", stored, err)
	}
	if _, err := os.Stat(fixture.clientPath + ".registration"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the refused versioned operation was left beside the fallback custody")
	}
	if _, err := os.Stat(fixture.clientPath + ".registration.existing"); err != nil {
		t.Fatalf("fallback custody is not adoptable by the next start: %v", err)
	}
	if !fixture.allocationMarkerAtRequest() {
		t.Fatal("the fallback minted before its unresolved state was durable")
	}
	if _, err := os.Stat(fixture.clientPath + ".registration.allocation"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a completed fallback left the unresolved-allocation marker: %v", err)
	}

	// The next start adopts the fallback identity instead of allocating again.
	token, id, err = owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true)
	if err != nil || token == "" || id.String() == "" {
		t.Fatalf("adopted fallback identity: token=%q id=%s err=%v", token, id, err)
	}
	if versioned, legacy, allocations, _ = fixture.counts(); versioned != 1 || legacy != 1 || allocations != 1 {
		t.Fatalf("adopting the fallback allocated again: versioned=%d legacy=%d allocations=%d", versioned, legacy, allocations)
	}
}

// When the exempt route refuses too, the refusal surfaces with the server's
// own sentence so the operator can tell which limit was reached.
func TestProviderRegistrationKeepsAClientLimitRefusalThatTheExemptRouteAlsoSends(t *testing.T) {
	fixture := newFreshRegistrationFixture(t)
	fixture.versionedRefusal = &sdk.RegisterNetworkClientError{Code: "client_limit", Message: "Client limit exceeded."}
	fixture.legacyRefusal = &sdk.AuthNetworkClientError{ClientLimitExceeded: true, Message: "Your plan's concurrent client limit is reached."}
	owner := fixture.clientKeyOwner(t)

	_, _, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true)
	if !IsClientLimitRefused(err) {
		t.Fatalf("refusal lost its client-limit code: %v", err)
	}
	if got := RegistrationRefusalMessage(err); got != "Your plan's concurrent client limit is reached." {
		t.Fatalf("server sentence = %q, want the refused fallback's own message", got)
	}
	if versioned, legacy, _, _ := fixture.counts(); versioned != 1 || legacy != 1 {
		t.Fatalf("versioned=%d legacy=%d, want one refused durable request and one refused fallback", versioned, legacy)
	}
	if _, err := os.Stat(fixture.clientPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused fallback installed a credential")
	}
}

// A captured identity must present the client it was recorded for, so a
// refusal is never answered with an allocation it did not ask for.
func TestProviderRegistrationDoesNotFallBackForARetainedIdentity(t *testing.T) {
	fixture := newFreshRegistrationFixture(t)
	fixture.versionedRefusal = &sdk.RegisterNetworkClientError{Code: "client_limit", Message: "Client limit exceeded."}
	owner := fixture.clientKeyOwner(t)

	_, _, err := owner.LoadOrRegisterClientJwtObserved(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true, &RetainedClientIdentity{}, nil)
	if !IsClientLimitRefused(err) {
		t.Fatalf("retained attempt swallowed its refusal: %v", err)
	}
	if versioned, legacy, _, _ := fixture.counts(); versioned != 1 || legacy != 0 {
		t.Fatalf("versioned=%d legacy=%d, want no allocation for a retained attempt", versioned, legacy)
	}
}

// A legacy reply that never arrives leaves a client the slot cannot present:
// the legacy route keeps no server registration row, so the marker the
// fallback publishes before its request must stop the next start from minting
// a second client, and only the operator's check of the network clears it.
func TestProviderRegistrationDoesNotRepeatAnUnknownFallbackAllocation(t *testing.T) {
	fixture := newFreshRegistrationFixture(t)
	fixture.versionedRefusal = &sdk.RegisterNetworkClientError{Code: "client_limit", Message: "Client limit exceeded."}
	fixture.legacyLostReply = true
	owner := fixture.clientKeyOwner(t)

	// The transport re-sends a create whose reply it never saw, so one lost
	// reply may leave more than one client; the bound keeps the fixture
	// deterministic, and the point is that none of them can be named locally.
	lostCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, _, err := owner.LoadOrRegisterClientJwt(lostCtx, fixture.api, fixture.networkPath, fixture.clientPath, "direct", true); err == nil {
		t.Fatal("a lost fallback reply read as a completed registration")
	}
	versioned, legacy, allocations, _ := fixture.counts()
	if versioned != 1 || legacy < 1 || allocations < legacy {
		t.Fatalf("versioned=%d legacy=%d allocations=%d, want one refused versioned request and only lost fallback allocations", versioned, legacy, allocations)
	}
	if _, err := os.Stat(fixture.clientPath + ".registration.allocation"); err != nil {
		t.Fatalf("the unknown fallback allocation left no marker: %v", err)
	}
	if !fixture.allocationMarkerAtRequest() {
		t.Fatal("the fallback minted before its unresolved state was durable")
	}
	if _, err := os.Stat(fixture.clientPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a lost fallback reply installed a credential")
	}

	// A restart must not mint again: the marker blocks the second allocation
	// before any request reaches the server.
	_, _, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true)
	if !IsClientAllocationUnresolved(err) {
		t.Fatalf("restart past an unknown allocation = %v, want client_allocation_unresolved", err)
	}
	if againVersioned, againLegacy, againAllocations, _ := fixture.counts(); againVersioned != versioned || againLegacy != legacy || againAllocations != allocations {
		t.Fatalf("restart minted again: versioned=%d legacy=%d allocations=%d", againVersioned, againLegacy, againAllocations)
	}

	// The operator has checked the network and found no client; removing the
	// marker lets the fallback allocate the slot's one client.
	if err := os.Remove(fixture.clientPath + ".registration.allocation"); err != nil {
		t.Fatal(err)
	}
	fixture.stateLock.Lock()
	fixture.legacyLostReply = false
	fixture.stateLock.Unlock()
	token, id, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true)
	if err != nil || token == "" || id.String() == "" {
		t.Fatalf("fallback after the operator cleared the marker: token=%q id=%s err=%v", token, id, err)
	}
	if afterVersioned, afterLegacy, _, _ := fixture.counts(); afterVersioned != versioned+1 || afterLegacy != legacy+1 {
		t.Fatalf("the cleared fallback did not take exactly one more versioned and legacy request: versioned=%d legacy=%d", afterVersioned, afterLegacy)
	}
	if _, err := os.Stat(fixture.clientPath + ".registration.allocation"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a completed fallback left the unresolved marker")
	}
}

// A refusal proves nothing was allocated, so it clears the marker and the next
// start may take the fallback again.
func TestProviderRegistrationClearsTheMarkerOnAConfirmedRefusal(t *testing.T) {
	fixture := newFreshRegistrationFixture(t)
	fixture.versionedRefusal = &sdk.RegisterNetworkClientError{Code: "client_limit", Message: "Client limit exceeded."}
	fixture.legacyRefusal = &sdk.AuthNetworkClientError{ClientLimitExceeded: true, Message: "Your plan's concurrent client limit is reached."}
	owner := fixture.clientKeyOwner(t)

	_, _, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true)
	if !IsClientLimitRefused(err) {
		t.Fatalf("refused fallback = %v", err)
	}
	if !fixture.allocationMarkerAtRequest() {
		t.Fatal("the fallback did not publish the unresolved state before its request")
	}
	if _, err := os.Stat(fixture.clientPath + ".registration.allocation"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused fallback left the unresolved marker: %v", err)
	}
	fixture.stateLock.Lock()
	fixture.legacyRefusal = nil
	fixture.stateLock.Unlock()
	if token, id, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true); err != nil || token == "" || id.String() == "" {
		t.Fatalf("fallback after a cleared marker: token=%q id=%s err=%v", token, id, err)
	}
}

// The unresolved marker blocks any automatic creation for the slot, even with
// no retained operation left to replay: a crash after the fallback removed its
// record but before it installed the credential must not mint another client.
func TestProviderRegistrationUnknownAllocationBlocksANewOperation(t *testing.T) {
	fixture := newFreshRegistrationFixture(t)
	owner := fixture.clientKeyOwner(t)
	if err := os.WriteFile(fixture.clientPath+".registration.allocation", []byte("unresolved"), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err := owner.LoadOrRegisterClientJwt(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true)
	if !IsClientAllocationUnresolved(err) {
		t.Fatalf("registration past an unknown allocation = %v", err)
	}
	if versioned, legacy, allocations, _ := fixture.counts(); versioned != 0 || legacy != 0 || allocations != 0 {
		t.Fatalf("blocked registration reached the API: versioned=%d legacy=%d allocations=%d", versioned, legacy, allocations)
	}
}

// A successful fallback reports the identity it created to the caller's
// observer, exactly once, the same as the primary registration: a new identity
// for a first start, a replacement when the slot's saved identity is gone.
func TestProviderRegistrationReportsAFallbackIdentity(t *testing.T) {
	fixture := newFreshRegistrationFixture(t)
	fixture.versionedRefusal = &sdk.RegisterNetworkClientError{Code: "client_limit", Message: "Client limit exceeded."}
	owner := fixture.clientKeyOwner(t)

	fresh := &identityOutcomeRecorder{}
	if _, _, err := owner.LoadOrRegisterClientJwtObserved(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true, nil, fresh.observe); err != nil {
		t.Fatalf("fallback: %v", err)
	}
	if outcome := fresh.only(t); outcome != IdentityOutcomeMintedNew {
		t.Fatalf("first-start fallback reported %v, want minted new", outcome)
	}
	if fresh.reasons[0] != "" {
		t.Fatalf("first-start fallback carried reason %q, want none", fresh.reasons[0])
	}

	// The credential is gone but the slot's existing-client custody remains:
	// the fallback replaces that identity rather than making a first start.
	if err := os.Remove(fixture.clientPath); err != nil {
		t.Fatal(err)
	}
	replacement := &identityOutcomeRecorder{}
	if _, _, err := owner.LoadOrRegisterClientJwtObserved(t.Context(), fixture.api, fixture.networkPath, fixture.clientPath, "direct", true, nil, replacement.observe); err != nil {
		t.Fatalf("replacement fallback: %v", err)
	}
	if outcome := replacement.only(t); outcome != IdentityOutcomeMintedReplacement {
		t.Fatalf("replacement fallback reported %v, want minted replacement", outcome)
	}
	if replacement.reasons[0] != "saved identity missing" {
		t.Fatalf("replacement fallback carried reason %q", replacement.reasons[0])
	}
}
