package miner

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPlatformHoldHealthAndExpiry(t *testing.T) {
	resetProxyHealthReportStateForTest()
	t.Cleanup(resetProxyHealthReportStateForTest)

	const key = "198.51.100.10:1080"
	noteLiveProxyHealthUp(key)
	noteLiveProxyHealthDrop(key)
	future := time.Date(2099, 1, 1, 12, 0, 0, 0, time.UTC)
	noteLiveProxyPlatformHold(key, future)

	if got := liveProxyHealthByKey()[key].Health; got != "held" {
		t.Fatalf("live health = %q, want held", got)
	}
	if degraded := proxyLiveDegradedProxies(time.Now()); len(degraded) != 0 {
		t.Fatalf("held proxy appeared in degraded list: %+v", degraded)
	}
	state := &ProxyState{Proxies: map[string]ProxyEntry{
		key: {ID: 1, Health: "recently_offline", Source: "url"},
	}}
	report := buildProxyHealthReport(state, time.Now())
	if len(report.Held) != 1 || len(report.Degraded) != 0 || len(report.Dead) != 0 {
		t.Fatalf("unexpected report while held: %+v", report)
	}

	// Expire the hold: the identity must return to degraded/dropped.
	proxyLiveHealthRegistry.Lock()
	entry := proxyLiveHealthRegistry.byKey[key]
	entry.PlatformHoldUntil = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	proxyLiveHealthRegistry.byKey[key] = entry
	proxyLiveHealthRegistry.Unlock()

	if got := liveProxyHealthByKey()[key].Health; got == "held" {
		t.Fatalf("expired hold still reported health %q", got)
	}
	if degraded := proxyLiveDegradedProxies(time.Now()); len(degraded) != 1 {
		t.Fatalf("expired hold degraded count = %d, want 1", len(degraded))
	}
	state.Proxies[key] = ProxyEntry{ID: 1, Health: "held", Source: "url"}
	report = buildProxyHealthReport(state, time.Now())
	if len(report.Held) != 0 || len(report.Degraded) != 1 {
		t.Fatalf("unexpected report after expiry: %+v", report)
	}
}

func TestPlatformHoldCleanupAndJSON(t *testing.T) {
	entry := ProxyEntry{Health: "held", AuthFailures: 100000, Source: "url"}
	state := &ProxyState{Proxies: map[string]ProxyEntry{"proxy:1": entry}}
	dead, inactive, degraded, auth := collectRemoveDeadCandidates(state, removeDeadOptions{degradedDur: time.Hour, authFailMin: 1}, 48*time.Hour)
	if len(dead)+len(inactive)+len(degraded)+len(auth) != 0 {
		t.Fatal("held identity selected for cleanup")
	}
	if !proxyHeldOrConnecting(ProxyURLEntry{}, "proxy:1", map[string]proxyHealthStatus{"proxy:1": {Health: "held"}}) {
		t.Fatal("held identity was not protected from URL probe eviction")
	}
	data, err := json.Marshal(snapshotProxies{Up: 1, Degraded: 2, Connecting: 3, Dead: 4, Held: 5, HeldUntilMin: 10, HeldUntilMax: 20})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"up", "degraded", "connecting", "dead", "held", "held_until_min", "held_until_max"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing key %s", key)
		}
	}
	out := formatStateFile(proxyHealthReport{
		Held: []heldProxy{{Entry: "proxy[1] (proxy:1)", Until: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)}},
	}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	if !strings.Contains(out, "HELD") || !strings.Contains(out, "proxy:1") || strings.Contains(out, "DROPPED") {
		t.Fatalf("unexpected report: %s", out)
	}
}

func TestPlatformHoldTrimRankMatchesUp(t *testing.T) {
	if held, up := healthRank("held"), healthRank("up"); held != up {
		t.Fatalf("trim health rank for held is %d, want up rank %d", held, up)
	}
}

func TestPlatformHoldSnapshotCountsAndRetryBounds(t *testing.T) {
	withTempHome(t)
	resetProxyHealthReportStateForTest()
	t.Cleanup(resetProxyHealthReportStateForTest)

	const a = "198.51.100.21:1080"
	const b = "198.51.100.22:1080"
	if err := writeProxyState(&ProxyState{Proxies: map[string]ProxyEntry{
		a: {ID: 1, Health: "recently_offline", Source: "url"},
		b: {ID: 2, Health: "recently_offline", Source: "url"},
	}}); err != nil {
		t.Fatal(err)
	}
	early := time.Date(2099, 1, 1, 12, 15, 0, 0, time.UTC)
	late := early.Add(5 * time.Minute)
	noteLiveProxyPlatformHold(a, early)
	noteLiveProxyPlatformHold(b, late)

	counts, note := snapshotProxyCounts()
	if note != "" {
		t.Fatalf("unexpected note: %s", note)
	}
	if counts.Held != 2 || counts.Degraded != 0 || counts.Dead != 0 || counts.total() != 2 {
		t.Fatalf("counts = %+v, want held=2 degraded=0 dead=0 total=2", counts)
	}
	if counts.HeldUntilMin != early.Unix() || counts.HeldUntilMax != late.Unix() {
		t.Fatalf("retry bounds = [%d, %d], want [%d, %d]", counts.HeldUntilMin, counts.HeldUntilMax, early.Unix(), late.Unix())
	}
}
