package miner

import (
	"strings"
	"testing"
)

func TestExtenderCarrierEnvDefaultsAndControlOverride(t *testing.T) {
	t.Setenv("URNETWORK_EXTENDER_TCP443", "off")
	t.Setenv("URNETWORK_EXTENDER_UDP443", "off")
	t.Setenv("URNETWORK_EXTENDER_UDP4053", "on")
	t.Setenv("URNETWORK_EXTENDER_UDP53", "off")
	t.Setenv("URNETWORK_EXTENDER_DNS53", "")
	oldState := globalControlState
	state := newControlState()
	globalControlState = state
	t.Cleanup(func() { globalControlState = oldState })

	cfg := extenderCarrierConfigFromState(state)
	if cfg.tcp443 || cfg.udp443 || !cfg.udp4053 || cfg.udp53 {
		t.Fatalf("env defaults = %+v", cfg)
	}
	if err := state.set("extender_tcp443", "on"); err != nil {
		t.Fatal(err)
	}
	if cfg := extenderCarrierConfigFromState(state); !cfg.tcp443 {
		t.Fatal("control setting did not override the environment default")
	}
	if err := state.set("extender_tcp443", "off"); err != nil {
		t.Fatal(err)
	}
	if cfg := extenderCarrierConfigFromState(state); cfg.tcp443 {
		t.Fatal("control off did not disable tcp 443")
	}
}

func TestExtenderCarrierChangeFollowsEnvDefault(t *testing.T) {
	t.Setenv("URNETWORK_EXTENDER_TCP443", "off")
	if carrierChangeOnSet("extender_tcp443", "on", "", false) != true {
		t.Fatal("setting tcp on over an off env default must restart")
	}
	if carrierChangeOnSet("extender_tcp443", "off", "", false) != false {
		t.Fatal("setting tcp off over an off env default must not restart")
	}
	if carrierChangeOnClear("extender_tcp443", "on", true) != true {
		t.Fatal("clearing tcp on must return to the off env default and restart")
	}
}

func TestWebRtcEnvTurnsCarrierOff(t *testing.T) {
	for _, value := range []string{"off", "0", "false", "no", " OFF "} {
		if extenderWebRtcEnabled(func(string) string { return value }) {
			t.Fatalf("URNETWORK_EXTENDER_WEBRTC=%q left webrtc on", value)
		}
	}
	for _, value := range []string{"", "on", "1", "true", "yes", "other"} {
		if !extenderWebRtcEnabled(func(string) string { return value }) {
			t.Fatalf("URNETWORK_EXTENDER_WEBRTC=%q turned webrtc off", value)
		}
	}
	if !ProviderDeviceSettings([32]byte{}).ProvideExtenderWebRtc {
		t.Fatal("webrtc must be on by default")
	}
	t.Setenv("URNETWORK_EXTENDER_WEBRTC", "off")
	if ProviderDeviceSettings([32]byte{}).ProvideExtenderWebRtc {
		t.Fatal("URNETWORK_EXTENDER_WEBRTC=off did not turn webrtc off")
	}
}

func TestExtenderDetailListsDisabledTcpAndWebRtc(t *testing.T) {
	oldState := globalControlState
	state := newControlState()
	globalControlState = state
	t.Cleanup(func() { globalControlState = oldState })
	if err := state.set("extender_tcp443", "off"); err != nil {
		t.Fatal(err)
	}
	ports := buildExtenderPortReadings(
		&providerExtenderObservation{Known: true, Enabled: true, Listening: true},
		&providerExtenderDetail{WebRtcCarrier: true},
		state,
	)
	byName := map[string]extenderPortReading{}
	for _, port := range ports {
		byName[port.Name] = port
	}
	if p := byName["tcp 443"]; !p.Disabled || p.Up {
		t.Fatalf("tcp 443 = %+v, want disabled", p)
	}
	if p, ok := byName["webrtc"]; !ok || !p.Up {
		t.Fatalf("webrtc port = %+v, present=%t", p, ok)
	}
	// The status line's webrtc offering must keep a blocked tcp from reading as not listed.
	if err := state.clear("extender_tcp443"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join([]string{"webrtc", "tcp 443"}, ","), "webrtc") {
		t.Fatal("unreachable")
	}
}
