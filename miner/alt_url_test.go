package miner

import (
	"testing"

	"github.com/urnetwork/connect"
)

// The miner's own api strategies reach the alt service of their api url's
// space, and URNETWORK_ALT turns that off.
func TestApplyApiAltUrl(t *testing.T) {
	for _, env := range []struct{ value, want string }{
		{"", "https://alt.bringyour.com"},
		{"off", ""},
		{"0", ""},
		{"false", ""},
		{"no", ""},
		{"on", "https://alt.bringyour.com"},
	} {
		t.Setenv("URNETWORK_ALT", env.value)
		settings := connect.DefaultClientStrategySettings()
		applyApiAltUrl(settings, DefaultApiUrl)
		if settings.AltUrl != env.want {
			t.Fatalf("URNETWORK_ALT=%q: alt url %q, want %q", env.value, settings.AltUrl, env.want)
		}
	}
}

// A claim read strategy carries the alt service unless URNETWORK_ALT is off.
func TestDefaultClaimReadStrategySettingsCarriesAltUrl(t *testing.T) {
	t.Setenv("URNETWORK_ALT", "")
	if got := defaultClaimReadStrategySettings().AltUrl; got != "https://alt.bringyour.com" {
		t.Fatalf("claim read alt url %q", got)
	}
	t.Setenv("URNETWORK_ALT", "off")
	if got := defaultClaimReadStrategySettings().AltUrl; got != "" {
		t.Fatalf("URNETWORK_ALT=off: claim read alt url %q", got)
	}
}
