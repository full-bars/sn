package miner

import (
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

// A webrtc peer address is not always readable, so webrtc also has a series of
// family "unknown".
func TestExtenderMetricsNameTheUnknownWebRtcFamily(t *testing.T) {
	if !slices.Contains(extender.ExtenderCarrierPorts(), connect.ExtenderCarrierWebRtc) {
		t.Skip("the pinned connect does not count the webrtc carrier yet")
	}
	withExtenderSeam(t, func() *providerExtenderObservation {
		return &providerExtenderObservation{Known: true, Enabled: true}
	})
	out := minerExtraMetrics()
	for _, want := range []string{
		`urnet_extender_carrier_bytes_total{carrier="webrtc",direction="in",family="unknown"} 0`,
		`urnet_extender_carrier_bytes_total{carrier="webrtc",direction="out",family="unknown"} 0`,
		`urnet_extender_carrier_connections{carrier="webrtc",family="unknown"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape is missing %q", want)
		}
	}
}
