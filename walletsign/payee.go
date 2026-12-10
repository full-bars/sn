package walletsign

// payee.go -- which wallet pays this network at a given epoch, picked from
// the wallets GET /sn/wallet returns. `provider wallet status` lists every
// entry; `provider sn-status` needs the one coldkey that pays, which before
// any payout exists is only known from the consent. The local coldkey file
// is never written by the tree and the previous epoch's claim is empty until
// the first settlement, so both miss a network that has just signed.

import (
	"fmt"
	"strings"

	"github.com/urnetwork/sdk"
)

// The kinds a Payee can have. Only a consent pays settlement; a login-proof
// wallet just proves the account and is shown labelled so it cannot be
// mistaken for the payee.
const (
	PayeeKindConsent    = "consent"
	PayeeKindLoginProof = "login-proof"
)

// Payee is the wallet the server holds for this network, chosen for one
// epoch: the consent that pays that epoch, else the newest consent, else the
// login-proof wallet.
type Payee struct {
	ColdkeySs58 string
	Kind        string
	// SnWalletConsentScope* for a consent, empty for a login-proof wallet
	ConsentScope string
	FromEpoch    int64
	ThroughEpoch int64
	// whether the consent's window covers Epoch, which needs EpochKnown
	InEffect   bool
	Epoch      uint64
	EpochKnown bool
}

// walletEntries flattens the wallets one GET /sn/wallet answer carries.
func walletEntries(result *sdk.SnGetWalletResult) []*sdk.SnWallet {
	if result == nil {
		return nil
	}
	var entries []*sdk.SnWallet
	if result.Wallets != nil {
		for i := 0; i < result.Wallets.Len(); i += 1 {
			if wallet := result.Wallets.Get(i); wallet != nil {
				entries = append(entries, wallet)
			}
		}
	}
	if len(entries) == 0 && result.Wallet != nil {
		entries = []*sdk.SnWallet{result.Wallet}
	}
	return entries
}

// consentCovers reports whether the consent's epoch window pays epoch.
// ThroughEpoch 0 means no end epoch.
func consentCovers(entry *sdk.SnWallet, epoch uint64) bool {
	if int64(epoch) < entry.FromEpoch {
		return false
	}
	return entry.ThroughEpoch == 0 || int64(epoch) <= entry.ThroughEpoch
}

// preferred ranks entries so the answer is deterministic when a network
// holds several: the later start epoch, then the network-level entry (it is
// the one a provider client without its own consent uses), then the later
// signature.
func preferred(a *sdk.SnWallet, b *sdk.SnWallet) bool {
	if b == nil {
		return true
	}
	if a.FromEpoch != b.FromEpoch {
		return b.FromEpoch < a.FromEpoch
	}
	if (a.ClientId == "") != (b.ClientId == "") {
		return a.ClientId == ""
	}
	if a.SetAtMillis != b.SetAtMillis {
		return b.SetAtMillis < a.SetAtMillis
	}
	return b.MappingGeneration < a.MappingGeneration
}

// PayeeAt picks the wallet that pays epoch. When epochKnown is false the
// newest consent is returned without calling it in effect, so an unknown
// epoch is never presented as settled.
func PayeeAt(result *sdk.SnGetWalletResult, epoch uint64, epochKnown bool) *Payee {
	var inEffect *sdk.SnWallet
	var latest *sdk.SnWallet
	var loginProof *sdk.SnWallet
	for _, entry := range walletEntries(result) {
		if entry.ColdkeySs58 == "" {
			continue
		}
		if entry.ConsentScope == "" {
			if preferred(entry, loginProof) {
				loginProof = entry
			}
			continue
		}
		if preferred(entry, latest) {
			latest = entry
		}
		if epochKnown && consentCovers(entry, epoch) && preferred(entry, inEffect) {
			inEffect = entry
		}
	}
	switch {
	case inEffect != nil:
		return newPayee(inEffect, true, epoch, epochKnown)
	case latest != nil:
		return newPayee(latest, false, epoch, epochKnown)
	case loginProof != nil:
		payee := newPayee(loginProof, false, epoch, epochKnown)
		payee.Kind = PayeeKindLoginProof
		payee.ConsentScope = ""
		return payee
	default:
		return nil
	}
}

func newPayee(entry *sdk.SnWallet, inEffect bool, epoch uint64, epochKnown bool) *Payee {
	return &Payee{
		ColdkeySs58:  snPlain(entry.ColdkeySs58),
		Kind:         PayeeKindConsent,
		ConsentScope: entry.ConsentScope,
		FromEpoch:    entry.FromEpoch,
		ThroughEpoch: entry.ThroughEpoch,
		InEffect:     inEffect,
		Epoch:        epoch,
		EpochKnown:   epochKnown,
	}
}

// Epochs renders the consent's epoch window; empty for a login-proof wallet.
func (self *Payee) Epochs() string {
	if self.Kind != PayeeKindConsent {
		return ""
	}
	switch {
	case 0 < self.ThroughEpoch:
		return fmt.Sprintf("epochs %d through %d", self.FromEpoch, self.ThroughEpoch)
	case 0 < self.FromEpoch:
		return fmt.Sprintf("from epoch %d", self.FromEpoch)
	default:
		return "no epoch window reported"
	}
}

// Describe is the line under the coldkey that says where it came from and
// whether it pays now.
func (self *Payee) Describe() string {
	if self.Kind != PayeeKindConsent {
		return "login-proof, not paid"
	}
	parts := []string{snPlain(self.ConsentScope) + " consent", self.Epochs()}
	switch {
	case !self.EpochKnown:
		parts = append(parts, "current epoch unknown")
	case self.InEffect:
		parts = append(parts, fmt.Sprintf("in effect for epoch %d", self.Epoch))
	default:
		parts = append(parts, fmt.Sprintf("not in effect for epoch %d", self.Epoch))
	}
	return strings.Join(parts, ", ")
}
