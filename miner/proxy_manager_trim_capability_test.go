package miner

import (
	"slices"
	"testing"
)

func withTrimCapabilities(t *testing.T, caps map[string]int) {
	t.Helper()
	saved := trimCapabilityScore
	trimCapabilityScore = func(key string) int { return caps[key] }
	t.Cleanup(func() { trimCapabilityScore = saved })
}

// With health, traffic and grade equal, the shed proxy is the one with the narrower
// capability set. The addresses sort so that the address tie-break alone would shed
// the most capable proxy first.
func TestTrimTieBreakKeepsUDPAndDualStack(t *testing.T) {
	state := map[string]ProxyEntry{
		"10.0.0.1:1080": {Health: "up", Score: 0.9, Graded: true},
		"10.0.0.2:1080": {Health: "up", Score: 0.9, Graded: true},
		"10.0.0.3:1080": {Health: "up", Score: 0.9, Graded: true},
		"10.0.0.4:1080": {Health: "up", Score: 0.9, Graded: true},
	}
	running := []string{"10.0.0.1:1080", "10.0.0.2:1080", "10.0.0.3:1080", "10.0.0.4:1080"}
	withTrimCapabilities(t, map[string]int{
		"10.0.0.1:1080": 2, // UDP and IPv6
		"10.0.0.2:1080": 1, // UDP or IPv6
		"10.0.0.3:1080": 0,
		"10.0.0.4:1080": 1,
	})
	got := selectWorstRunningProxies(state, nil, map[string]uint64{}, running, 3)
	want := []string{"10.0.0.3:1080", "10.0.0.2:1080", "10.0.0.4:1080"}
	if !slices.Equal(got, want) {
		t.Fatalf("shed 3 = %v, want %v (the proxy with both capabilities goes last)", got, want)
	}
}

// Capability only breaks a tie. A worse grade or an idle proxy still sheds before a
// better one, even when the better one lacks UDP and IPv6.
func TestTrimCapabilityDoesNotOverrideGradeOrEarnings(t *testing.T) {
	state := map[string]ProxyEntry{
		"10.0.0.1:1080": {Health: "up", Score: 0.1, Graded: true}, // F grade, fully capable
		"10.0.0.2:1080": {Health: "up", Score: 0.9, Graded: true}, // A grade, no capability
		"10.0.0.3:1080": {Health: "up", Score: 0.9, Graded: true}, // A grade, no capability, earning
	}
	running := []string{"10.0.0.1:1080", "10.0.0.2:1080", "10.0.0.3:1080"}
	withTrimCapabilities(t, map[string]int{"10.0.0.1:1080": 2})
	traffic := map[string]uint64{"10.0.0.3:1080": 5 << 20}
	got := selectWorstRunningProxies(state, nil, traffic, running, 2)
	want := []string{"10.0.0.1:1080", "10.0.0.2:1080"}
	if !slices.Equal(got, want) {
		t.Fatalf("shed 2 = %v, want %v (grade and earnings rank ahead of capability)", got, want)
	}
}

// The store scores a completed UDP relay and a confirmed IPv6 path one point each,
// and scores nothing for an identity it has no completed result for.
func TestProxyUDPCheckCapabilityScore(t *testing.T) {
	store := newProxyUDPCheckStore(nil)
	store.entries["both"] = &proxyUDPCheckEntry{result: proxyUDPResult{Status: proxyUDPOK}, v6: v6Yes}
	store.entries["udp"] = &proxyUDPCheckEntry{result: proxyUDPResult{Status: proxyUDPOK}, v6: v6No}
	store.entries["v6"] = &proxyUDPCheckEntry{result: proxyUDPResult{Status: proxyUDPNoRelay}, v6: v6Yes}
	store.entries["none"] = &proxyUDPCheckEntry{result: proxyUDPResult{Status: proxyUDPNoRelay}}
	store.entries["running"] = &proxyUDPCheckEntry{result: proxyUDPResult{Status: proxyUDPOK}, v6: v6Yes, done: make(chan struct{})}
	for key, want := range map[string]int{"both": 2, "udp": 1, "v6": 1, "none": 0, "running": 0, "missing": 0} {
		if got := store.capabilityScore(key); got != want {
			t.Errorf("capabilityScore(%q) = %d, want %d", key, got, want)
		}
	}
}
