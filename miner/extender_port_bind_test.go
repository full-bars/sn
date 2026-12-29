package miner

import (
	"testing"
)

// The per-port readings come from this process's observed bind results: the
// SDK's per-carrier ListenError marks a failed port with its reason, DnsPorts
// gives the bound DNS ports, and a requested port with no evidence yet says so
// instead of claiming bound.
func TestExtenderPortReadingsUseObservedBinds(t *testing.T) {
	state := newControlState()
	t.Setenv("URNETWORK_EXTENDER_DNS53", "off")
	obs := &providerExtenderObservation{Known: true, Enabled: true, Listening: true}

	// One carrier failed (quic), the rest bound.
	detail := &providerExtenderDetail{
		DnsPorts:    "4053",
		ListenError: "quic: listen udp :443: bind: address already in use",
	}
	ports := buildExtenderPortReadings(obs, detail, state)
	byName := map[string]extenderPortReading{}
	for _, p := range ports {
		byName[p.Name] = p
	}
	if p := byName["tcp 443"]; !p.Up {
		t.Fatalf("tcp 443 = %+v, want bound", p)
	}
	if p := byName["udp 443"]; p.Up || p.Reason != BindFailureAddressInUse || p.Error == "" {
		t.Fatalf("udp 443 = %+v, want address_in_use bind failure", p)
	}
	if p := byName["dns 4053"]; !p.Up {
		t.Fatalf("dns 4053 = %+v, want bound from DnsPorts", p)
	}

	// A dns carrier failure with an empty DnsPorts is a failure, not bound.
	obsDown := &providerExtenderObservation{Known: true, Enabled: true, Listening: true}
	detailDNS := &providerExtenderDetail{ListenError: "dns: listen udp :4053: bind: permission denied"}
	ports = buildExtenderPortReadings(obsDown, detailDNS, state)
	byName = map[string]extenderPortReading{}
	for _, p := range ports {
		byName[p.Name] = p
	}
	if p := byName["dns 4053"]; p.Up || p.Reason != BindFailurePermissionDenied {
		t.Fatalf("dns 4053 = %+v, want permission_denied", p)
	}

	// Not listening yet and no error: every requested port is unverified.
	obsStart := &providerExtenderObservation{Known: true, Enabled: true}
	ports = buildExtenderPortReadings(obsStart, &providerExtenderDetail{}, state)
	for _, name := range []string{"tcp 443", "udp 443", "dns 4053"} {
		var got extenderPortReading
		for _, p := range ports {
			if p.Name == name {
				got = p
			}
		}
		if got.Up || got.Reason != "unverified" {
			t.Fatalf("%s = %+v, want unverified before any bind", name, got)
		}
	}
}
