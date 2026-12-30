package miner

import (
	"testing"
	"time"
)

func proxyRecoveryTotals() (recovered, lost int) {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	return proxyHealthLifetimeRecovered, proxyHealthLifetimeLost
}

// Drops that recover between two reports count, and a first connection or a
// client limit hold does not.
func TestProxyRecoveryEvents(t *testing.T) {
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	const key = "198.51.100.7:1080"
	baseRecovered, baseLost := proxyRecoveryTotals()
	want := func(step string, recovered, lost int) {
		t.Helper()
		r, l := proxyRecoveryTotals()
		if r-baseRecovered != recovered || l-baseLost != lost {
			t.Fatalf("%s: recovered %d lost %d, want %d %d", step, r-baseRecovered, l-baseLost, recovered, lost)
		}
	}

	noteLiveProxyAuthSuccess(key)
	noteLiveProxyTransportUp(key)
	want("first connection", 0, 0)
	for range 3 {
		noteLiveProxyHealthDrop(key)
		noteLiveProxyTransportUp(key)
	}
	want("three flaps", 3, 3)
	noteLiveProxyPlatformHold(key, time.Now().Add(time.Hour))
	noteLiveProxyHealthDrop(key)
	noteLiveProxyTransportUp(key)
	want("a hold and its end", 3, 3)
}

// An identity whose transport never comes does not stay connecting for ever.
func TestProxyConnectingExpires(t *testing.T) {
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	const never, dropped = "198.51.100.8:1080", "198.51.100.9:1080"
	noteLiveProxyAuthSuccess(never)
	noteLiveProxyAuthSuccess(dropped)
	noteLiveProxyTransportUp(dropped)
	noteLiveProxyHealthDrop(dropped)
	noteLiveProxyAuthSuccess(dropped)

	health := func(key string, after time.Duration) string {
		proxyLiveHealthRegistry.Lock()
		defer proxyLiveHealthRegistry.Unlock()
		expireConnectingLocked(time.Now().Add(after))
		return proxyLiveHealthRegistry.byKey[key].Health
	}
	if got := health(never, proxyConnectingStaleAfter-time.Minute); got != "connecting" {
		t.Fatalf("inside the window: %q", got)
	}
	if got := health(never, proxyConnectingStaleAfter+time.Minute); got != "dead" {
		t.Fatalf("never up: %q, want dead", got)
	}
	if got := health(dropped, 0); got != "recently_offline" {
		t.Fatalf("was up: %q, want recently_offline", got)
	}
}
