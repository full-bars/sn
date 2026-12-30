package miner

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A platform hold release is not a recovery in the event log either: the
// lifetime counters already suppress the hold pair.
func TestHoldReleaseLogsNoRecovery(t *testing.T) {
	withTempHome(t)
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	resetTrimSelection()
	t.Cleanup(resetTrimSelection)
	const key = "203.0.113.80:1080"
	state := &ProxyState{Proxies: map[string]ProxyEntry{key: {ID: 1}}}
	setConfiguredProxyKeys([]string{key})
	controlRuntime.setRunningProxies([]string{key})
	t.Cleanup(func() { controlRuntime.setRunningProxies(nil) })
	now := time.Now()

	noteLiveProxyAuthSuccess(key)
	noteLiveProxyTransportUp(key)
	if r := buildProxyHealthReport(state, now); r.Up != 1 {
		t.Fatalf("setup report up=%d, want 1", r.Up)
	}
	noteLiveProxyPlatformHold(key, now.Add(time.Hour))
	noteLiveProxyHealthDrop(key)
	if r := buildProxyHealthReport(state, now); len(r.Held) != 1 {
		t.Fatalf("hold report held=%v, want one", r.Held)
	}
	clearLiveProxyPlatformHold(key)
	noteLiveProxyTransportUp(key)
	r := buildProxyHealthReport(state, now)
	if len(r.Recovered) != 0 {
		t.Fatalf("hold release logged a recovery: %+v", r.Recovered)
	}
	if lines := strings.Join(formatEventLines(r, now), "\n"); strings.Contains(lines, "RECOVERED") || strings.Contains(lines, "CONNECTED") {
		t.Fatalf("hold release wrote an event line:\n%s", lines)
	}
}

// A first success after a failed login is CONNECTED, not RECOVERED, matching
// the lifetime counter which did not count a recovery.
func TestFirstSuccessAfterFailedLoginIsConnected(t *testing.T) {
	withTempHome(t)
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	resetTrimSelection()
	t.Cleanup(resetTrimSelection)
	settings := &connect.ProxySettings{Network: "tcp", Address: "203.0.113.81:1080"}
	key := settings.Key()
	state := &ProxyState{Proxies: map[string]ProxyEntry{key: {ID: 1}}}
	setConfiguredProxyKeys([]string{key})
	controlRuntime.setRunningProxies([]string{key})
	t.Cleanup(func() { controlRuntime.setRunningProxies(nil) })
	now := time.Now()

	noteProviderAuthFailure(settings, errors.New("wrong password"))
	if r := buildProxyHealthReport(state, now); len(r.Degraded) != 1 {
		t.Fatalf("setup failure report degraded=%v, want one", r.Degraded)
	}
	noteLiveProxyTransportUp(key)
	r := buildProxyHealthReport(state, now)
	if len(r.Recovered) != 1 || !r.Recovered[0].First {
		t.Fatalf("first success event = %+v, want one CONNECTED event", r.Recovered)
	}
	if r.LifetimeRecovered != 0 {
		t.Fatalf("first success counted lifetime recovered=%d, want 0", r.LifetimeRecovered)
	}
	lines := strings.Join(formatEventLines(r, now), "\n")
	if !strings.Contains(lines, "CONNECTED") || strings.Contains(lines, "RECOVERED") {
		t.Fatalf("event line = %q, want CONNECTED", lines)
	}
}
