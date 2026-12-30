package miner

import (
	"strings"
	"testing"
	"time"
)

// The health report counts the configured pool only: historical saved rows are
// inventory, and a trim-parked configured member is reported as parked.
func TestHealthReportCountsConfiguredMembersAndParked(t *testing.T) {
	withTempHome(t)
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	resetTrimSelection()
	t.Cleanup(resetTrimSelection)

	const a, b, c, gone = "a.example:1080", "b.example:1080", "c.example:1080", "gone.example:1080"
	state := &ProxyState{Proxies: map[string]ProxyEntry{
		a:    {ID: 1, Health: "up"},
		b:    {ID: 2, Health: "up"},
		c:    {ID: 3, Health: "up"},
		gone: {ID: 4, Health: "up"},
	}}
	setConfiguredProxyKeys([]string{a, b, c})
	controlRuntime.setRunningProxies([]string{a, b})
	t.Cleanup(func() { controlRuntime.setRunningProxies(nil) })
	if err := writeTrimTarget(1); err != nil {
		t.Fatal(err)
	}
	noteTrimSelection(3)
	noteLiveProxyHealthUp(a)

	r := buildProxyHealthReport(state, time.Now())
	if r.Up != 1 || r.Connecting != 1 || r.Parked != 1 || len(r.Dead) != 0 || len(r.Degraded) != 0 {
		t.Fatalf("report up=%d connecting=%d parked=%d dead=%v degraded=%v, want 1/1/1 and gone excluded",
			r.Up, r.Connecting, r.Parked, r.Dead, r.Degraded)
	}
	out := formatStateFile(r, time.Now())
	if !strings.Contains(out, "Parked: 1") {
		t.Fatalf("health state omits the parked member:\n%s", out)
	}
}

// The heartbeat denominator is the configured pool (held and parked included),
// and the registry counts only configured identities.
func TestHeartbeatProxyTotalUsesConfiguredDenominator(t *testing.T) {
	withTempHome(t)
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	resetHealthHeartbeatForTest()
	t.Cleanup(resetHealthHeartbeatForTest)
	resetControlReached()
	t.Cleanup(resetControlReached)
	captureHeartbeatLog(t)

	const a, b, c, d, x = "a.example:1080", "b.example:1080", "c.example:1080", "d.example:1080", "x.example:1080"
	setConfiguredProxyKeys([]string{a, b, c, d})
	controlRuntime.setRunningProxies([]string{a})
	t.Cleanup(func() { controlRuntime.setRunningProxies(nil) })
	proxyLiveHealthRegistry.Lock()
	proxyLiveHealthRegistry.byKey[a] = proxyLiveHealthEntry{Health: "up"}
	proxyLiveHealthRegistry.byKey[b] = proxyLiveHealthEntry{Health: "recently_offline"}
	proxyLiveHealthRegistry.byKey[d] = proxyLiveHealthEntry{Health: "up", PlatformHoldUntil: time.Now().Add(time.Hour)}
	proxyLiveHealthRegistry.byKey[x] = proxyLiveHealthEntry{Health: "up"}
	proxyLiveHealthRegistry.Unlock()

	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	hb := publishHealthHeartbeat(now, now.Add(-time.Hour), "default", healthHeartbeatDefaultInterval)
	if hb.Proxies != 4 {
		t.Fatalf("heartbeat proxies = %d, want configured denominator 4 (up, down, parked, held)", hb.Proxies)
	}
	if hb.LastKnownUp != 1 || hb.ProxiesDown != 1 {
		t.Fatalf("heartbeat up=%d down=%d, want 1/1 (unconfigured x excluded)", hb.LastKnownUp, hb.ProxiesDown)
	}
}
