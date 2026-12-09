package walletsign

import (
	"testing"

	"github.com/urnetwork/sdk"
)

func payeeResult(wallets ...*sdk.SnWallet) *sdk.SnGetWalletResult {
	list := sdk.NewSnWalletList()
	for _, wallet := range wallets {
		list.Add(wallet)
	}
	return &sdk.SnGetWalletResult{Wallets: list}
}

func TestPayeeAtPrefersTheConsentInEffect(t *testing.T) {
	result := payeeResult(
		&sdk.SnWallet{ColdkeySs58: testAliceAddress, ConsentScope: sdk.SnWalletConsentScopeNetwork, FromEpoch: 5, ThroughEpoch: 20},
		&sdk.SnWallet{ColdkeySs58: "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty", ConsentScope: sdk.SnWalletConsentScopeNetwork, FromEpoch: 30, ThroughEpoch: 40},
	)
	payee := PayeeAt(result, 10, true)
	if payee == nil || payee.ColdkeySs58 != testAliceAddress || !payee.InEffect || payee.Kind != PayeeKindConsent {
		t.Fatalf("payee = %+v", payee)
	}
	if got, want := payee.Describe(), "network consent, epochs 5 through 20, in effect for epoch 10"; got != want {
		t.Fatalf("describe = %q, want %q", got, want)
	}
}

// A consent that starts later is shown, and is not called in effect.
func TestPayeeAtFutureConsentIsNotInEffect(t *testing.T) {
	result := payeeResult(&sdk.SnWallet{
		ColdkeySs58: testAliceAddress, ConsentScope: sdk.SnWalletConsentScopeProvider, FromEpoch: 20, ThroughEpoch: 30,
	})
	payee := PayeeAt(result, 10, true)
	if payee == nil || payee.InEffect {
		t.Fatalf("payee = %+v", payee)
	}
	if got, want := payee.Describe(), "provider consent, epochs 20 through 30, not in effect for epoch 10"; got != want {
		t.Fatalf("describe = %q, want %q", got, want)
	}
}

// An unknown epoch never presents a consent as settled.
func TestPayeeAtUnknownEpoch(t *testing.T) {
	result := payeeResult(&sdk.SnWallet{
		ColdkeySs58: testAliceAddress, ConsentScope: sdk.SnWalletConsentScopeNetwork, FromEpoch: 5, ThroughEpoch: 20,
	})
	payee := PayeeAt(result, 0, false)
	if payee == nil || payee.InEffect {
		t.Fatalf("payee = %+v", payee)
	}
	if got, want := payee.Describe(), "network consent, epochs 5 through 20, current epoch unknown"; got != want {
		t.Fatalf("describe = %q, want %q", got, want)
	}
}

// ThroughEpoch 0 is an open-ended consent, in effect at any epoch after its
// start.
func TestPayeeAtOpenEndedConsent(t *testing.T) {
	result := payeeResult(&sdk.SnWallet{
		ColdkeySs58: testAliceAddress, ConsentScope: sdk.SnWalletConsentScopeNetwork, FromEpoch: 5,
	})
	payee := PayeeAt(result, 900000, true)
	if payee == nil || !payee.InEffect {
		t.Fatalf("an open-ended consent was not in effect: %+v", payee)
	}
	if got, want := payee.Epochs(), "from epoch 5"; got != want {
		t.Fatalf("epochs = %q, want %q", got, want)
	}
}

func TestPayeeAtLoginProofAndEmpty(t *testing.T) {
	payee := PayeeAt(payeeResult(&sdk.SnWallet{ColdkeySs58: testAliceAddress}), 10, true)
	if payee == nil || payee.Kind != PayeeKindLoginProof {
		t.Fatalf("payee = %+v", payee)
	}
	if got, want := payee.Describe(), "login-proof, not paid"; got != want {
		t.Fatalf("describe = %q, want %q", got, want)
	}
	if got := payee.Epochs(); got != "" {
		t.Fatalf("a login-proof wallet reported epochs: %q", got)
	}
	if payee := PayeeAt(payeeResult(), 10, true); payee != nil {
		t.Fatalf("an empty wallet list produced a payee: %+v", payee)
	}
	if payee := PayeeAt(nil, 10, true); payee != nil {
		t.Fatalf("a nil answer produced a payee: %+v", payee)
	}
}

// The network-level entry wins a tie, so two consents with the same start
// epoch do not pick randomly.
func TestPayeeAtPrefersTheNetworkLevelConsent(t *testing.T) {
	result := payeeResult(
		&sdk.SnWallet{ColdkeySs58: testAliceAddress, ClientId: "client-b", ConsentScope: sdk.SnWalletConsentScopeProvider, FromEpoch: 5, ThroughEpoch: 20, SetAtMillis: 200},
		&sdk.SnWallet{ColdkeySs58: "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty", ConsentScope: sdk.SnWalletConsentScopeNetwork, FromEpoch: 5, ThroughEpoch: 20, SetAtMillis: 100},
	)
	payee := PayeeAt(result, 10, true)
	if payee == nil || payee.ColdkeySs58 != "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty" {
		t.Fatalf("payee = %+v", payee)
	}
}
