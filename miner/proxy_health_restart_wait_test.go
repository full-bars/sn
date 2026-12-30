package miner

import (
	"testing"
)

// A connecting wait is transient to the process that started it. After a
// restart it must not come back as an unbounded connecting grade that shields
// an unlaunched identity from the URL reaper and counts in the heartbeat.
func TestPersistedConnectingWaitIsNotRestoredAcrossRestart(t *testing.T) {
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	const key = "203.0.113.60:1080"
	state := &ProxyState{Proxies: map[string]ProxyEntry{
		key: {ID: 1, Health: "connecting"},
	}}
	if seeded := seedLiveProxyHealthFromState(state); seeded != 1 {
		t.Fatalf("seeded = %d, want 1", seeded)
	}
	entry := liveHealthEntryForTest(key)
	if entry.Health != "recently_offline" {
		t.Fatalf("seeded connecting wait = %q, want recently_offline", entry.Health)
	}
	if entry.DownSince.IsZero() {
		t.Fatal("restored wait has no down clock")
	}
	if state.Proxies[key].Health == "connecting" {
		t.Fatalf("state row kept the stale connecting grade: %+v", state.Proxies[key])
	}
	if proxyHeldOrConnecting(ProxyURLEntry{}, key, proxyLiveHealthSnapshot()) {
		t.Fatal("restored wait still shields the identity from URL probes")
	}
	if _, connecting, _, _, _ := proxyHealthRegistryCounts(); connecting != 0 {
		t.Fatalf("heartbeat counts connecting=%d, want 0", connecting)
	}
}
