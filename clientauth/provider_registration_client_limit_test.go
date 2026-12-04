package clientauth

// A provider install whose durable registration is refused for the network's
// client allowance falls back to the legacy provide-intent mint: the versioned
// request cannot declare provide intent, the server therefore counts the
// install as an ordinary device, and the refusal binds nothing. Every identity
// and credential here is synthetic.

import (
	"errors"
	"os"
	"testing"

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
