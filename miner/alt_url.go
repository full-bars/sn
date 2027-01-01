package miner

// The alt service: a space's api requests reach it through the two alt dialers
// of the client strategy (alt H3 on udp 443, alt whodis on udp 53 and 4053),
// each keeping the request's own host name as the sni and the certificate.
// URNETWORK_ALT is the escape hatch: off, 0, false or no turns them off.
// A strategy whose egress is a proxy builds no alt dialer whatever this sets,
// and a url with no `api` or `connect` service label derives none.

import (
	"os"
	"strings"

	"github.com/urnetwork/connect"
)

// apiAltUrlEnabled reports whether the miner's own api strategies carry the alt
// service. The network space's strategy gets it from the sdk's own alt policy.
func apiAltUrlEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("URNETWORK_ALT"))) {
	case "off", "0", "false", "no":
		return false
	default:
		return true
	}
}

// applyApiAltUrl gives a strategy the alt service of the api url's space.
func applyApiAltUrl(settings *connect.ClientStrategySettings, apiUrl string) {
	if settings == nil || !apiAltUrlEnabled() {
		return
	}
	if altUrl := connect.AltUrlFromPlatformUrl(apiUrl); altUrl != "" {
		settings.AltUrl = altUrl
	}
}
