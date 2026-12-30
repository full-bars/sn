package miner

import (
	"errors"
	"testing"

	"github.com/urnetwork/connect"
)

// A first login failure for a fresh key is an observation of this run. Status
// and the member counters must read the identity as dropped, not connecting,
// and the registry evidence must carry it.
func TestFirstFailedLoginPublishesObservation(t *testing.T) {
	withTempHome(t)
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	resetTrimSelection()
	t.Cleanup(resetTrimSelection)

	settings := &connect.ProxySettings{Network: "tcp", Address: "203.0.113.61:1080"}
	key := settings.Key()
	writeTestProxyState(t, &ProxyState{Version: 2, Proxies: map[string]ProxyEntry{
		key: {ID: 1, Health: ""},
	}})
	setConfiguredProxyKeys([]string{key})
	controlRuntime.setRunningProxies([]string{key})
	t.Cleanup(func() { controlRuntime.setRunningProxies(nil) })

	noteProviderAuthFailure(settings, errors.New("wrong password"))

	ev, ok := liveProxyHealthEvidence()[key]
	if !ok || ev.Health != "recently_offline" {
		t.Fatalf("evidence = %+v present=%v, want recently_offline from the first failure", ev, ok)
	}
	status, note := snapshotProxyCounts()
	if note != "" {
		t.Fatal(note)
	}
	if status.Degraded != 1 || status.Connecting != 0 || status.total() != 1 {
		t.Fatalf("status counts = %+v, want one degraded and no connecting", status)
	}
}
