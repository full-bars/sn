package miner

import (
	"slices"
	"testing"
	"time"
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

// The store scores a fresh completed UDP relay and a confirmed IPv6 path from
// the v6 pin ledger one point each, rejects stale UDP results (in-memory or
// restored from disk), and ignores the display-only entry.v6 field.
func TestProxyUDPCheckCapabilityScore(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	prevPins := currentV6Pins()
	ledger := newV6Ledger(func() time.Time { return now })
	ledger.Record("both", v6Yes)
	ledger.Record("udp", v6No)
	ledger.Record("v6", v6Yes)
	setProcessV6Pins(newV6PinController(ledger, nil))
	t.Cleanup(func() { setProcessV6Pins(prevPins) })

	store := newProxyUDPCheckStore(nil)
	freshAt := now.Add(-5 * time.Minute)
	staleAt := now.Add(-(proxyUDPResultTTL + time.Minute))
	store.entries["both"] = &proxyUDPCheckEntry{at: freshAt, result: proxyUDPResult{Status: proxyUDPOK}}
	store.entries["udp"] = &proxyUDPCheckEntry{at: freshAt, result: proxyUDPResult{Status: proxyUDPOK}}
	store.entries["v6"] = &proxyUDPCheckEntry{at: freshAt, result: proxyUDPResult{Status: proxyUDPNoRelay}}
	store.entries["none"] = &proxyUDPCheckEntry{at: freshAt, result: proxyUDPResult{Status: proxyUDPNoRelay}}
	store.entries["running"] = &proxyUDPCheckEntry{at: freshAt, result: proxyUDPResult{Status: proxyUDPOK}, done: make(chan struct{})}
	store.entries["stale-udp"] = &proxyUDPCheckEntry{at: staleAt, result: proxyUDPResult{Status: proxyUDPOK}}
	store.entries["display-v6-only"] = &proxyUDPCheckEntry{at: freshAt, result: proxyUDPResult{Status: proxyUDPNoRelay}, v6: v6Yes}
	store.persisted = map[string]udpPersistEntry{
		udpPersistKey("stale-persisted"): {
			Key:    udpPersistKey("stale-persisted"),
			Status: proxyUDPOK,
			V6:     v6Yes,
			At:     staleAt,
		},
	}

	want := map[string]int{
		"both":            2,
		"udp":             1,
		"v6":              1,
		"none":            0,
		"running":         0,
		"missing":         0,
		"stale-udp":       0,
		"stale-persisted": 0,
		"display-v6-only": 0,
	}
	for key, wantScore := range want {
		if got := store.capabilityScore(key, now); got != wantScore {
			t.Errorf("capabilityScore(%q) = %d, want %d", key, got, wantScore)
		}
	}
}
