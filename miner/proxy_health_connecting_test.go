package miner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A login is an API round trip through the proxy. Only the platform transport
// shows that the proxy is up.

func connectingFixture(t *testing.T, address string) (*connect.ProxySettings, *fakeProviderTransport, *proxyTransportTracker) {
	t.Helper()
	withTempHome(t)
	resetProxyHealthReportStateForTest()
	t.Cleanup(resetProxyHealthReportStateForTest)
	settings := &connect.ProxySettings{Network: "tcp", Address: address}
	transport := &fakeProviderTransport{}
	tracker := &proxyTransportTracker{key: settings.Key(), transport: transport}
	t.Cleanup(func() { tracker.updateSystemdStatus(false, true) })
	return settings, transport, tracker
}

func TestAuthSuccessIsConnectingUntilTheTransportConnects(t *testing.T) {
	settings, transport, tracker := connectingFixture(t, "203.0.113.40:1080")
	key := settings.Key()

	// running keys and counters are process-wide, so compare with a baseline
	before := readProfitSample()
	noteProviderAuthSuccess(settings)
	for range 1000 {
		tracker.sample(context.Background())
	}
	if got := liveHealthEntryForTest(key).Health; got != "connecting" {
		t.Fatalf("health = %q before the transport connected, want connecting", got)
	}
	if s := readProfitSample(); s.proxiesUp != 0 || s.connecting != before.connecting+1 {
		t.Fatalf("proxies_up=%d connecting=%d, want 0 and %d", s.proxiesUp, s.connecting, before.connecting+1)
	}
	if v := readProxyVitals(); v.Up != 0 || v.Connecting != 1 || v.Down != 0 {
		t.Fatalf("vitals up=%d connecting=%d down=%d, want 0/1/0", v.Up, v.Connecting, v.Down)
	}
	if up, connecting, degraded, dead, _ := proxyHealthRegistryCounts(); up != 0 || connecting != 1 || degraded != 0 || dead != 0 {
		t.Fatalf("registry up=%d connecting=%d degraded=%d dead=%d, want 0/1/0/0", up, connecting, degraded, dead)
	}

	transport.set(true)
	tracker.sample(context.Background())
	if got := liveHealthEntryForTest(key).Health; got != "up" {
		t.Fatalf("health = %q after the transport connected, want up", got)
	}
}

// A login on a slot that shares an identity with a connected slot says nothing
// new about the connection. The tracker reports only changes, so a demotion
// here would never be undone.
func TestAuthSuccessKeepsUpWhileATransportIsConnected(t *testing.T) {
	settings, transport, tracker := connectingFixture(t, "203.0.113.41:1080")
	transport.set(true)
	tracker.sample(context.Background())

	noteProviderAuthSuccess(settings)

	if got := liveHealthEntryForTest(settings.Key()).Health; got != "up" {
		t.Fatalf("health = %q with a connected transport, want up", got)
	}
}

func TestAuthFailureAfterConnectingIsDown(t *testing.T) {
	settings, _, _ := connectingFixture(t, "203.0.113.42:1080")

	noteProviderAuthSuccess(settings)
	noteProviderAuthFailure(settings, errors.New("auth failed"))

	entry := liveHealthEntryForTest(settings.Key())
	if entry.Health != "recently_offline" || entry.DownSince.IsZero() {
		t.Fatalf("health = %q down since %v, want recently_offline with a clock", entry.Health, entry.DownSince)
	}
}

func TestHealthReportDoesNotCountConnectingAsDownOrLost(t *testing.T) {
	settings, _, _ := connectingFixture(t, "203.0.113.43:1080")
	key := settings.Key()
	state := func() *ProxyState {
		return &ProxyState{Proxies: map[string]ProxyEntry{key: {ID: 1}}}
	}
	lost, recovered := proxyHealthLifetimeLost, proxyHealthLifetimeRecovered
	t.Cleanup(func() { proxyHealthLifetimeLost, proxyHealthLifetimeRecovered = lost, recovered })
	now := time.Now()

	noteProviderAuthSuccess(settings)
	r := buildProxyHealthReport(state(), now)
	if r.Connecting != 1 || r.Up != 0 || len(r.Degraded) != 0 || len(r.Dead) != 0 {
		t.Fatalf("report connecting=%d up=%d degraded=%v dead=%v, want only connecting", r.Connecting, r.Up, r.Degraded, r.Dead)
	}

	// The first connection is not a recovery.
	noteLiveProxyTransportUp(key)
	buildProxyHealthReport(state(), now)
	// A relaunched slot logs in again: nothing was lost yet.
	noteProviderAuthSuccess(settings)
	buildProxyHealthReport(state(), now)
	if proxyHealthLifetimeLost != lost || proxyHealthLifetimeRecovered != recovered {
		t.Fatalf("lost +%d recovered +%d, want none", proxyHealthLifetimeLost-lost, proxyHealthLifetimeRecovered-recovered)
	}
	// It was up before and it fails now: that is one loss.
	noteProviderAuthFailure(settings, errors.New("auth failed"))
	r = buildProxyHealthReport(state(), now)
	if len(r.NewlyDegraded) != 1 || proxyHealthLifetimeLost != lost+1 {
		t.Fatalf("newly degraded %v lost +%d, want one", r.NewlyDegraded, proxyHealthLifetimeLost-lost)
	}
}

func TestHeartbeatCountsConnectingProxies(t *testing.T) {
	settings, _, _ := connectingFixture(t, "203.0.113.44:1080")
	resetHealthHeartbeatForTest()
	t.Cleanup(resetHealthHeartbeatForTest)
	resetControlReached()
	t.Cleanup(resetControlReached)
	line := captureHeartbeatLog(t)

	noteProviderAuthSuccess(settings)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	hb := publishHealthHeartbeat(now, now.Add(-time.Hour), "default", healthHeartbeatDefaultInterval)

	if hb.Proxies != 1 || hb.LastKnownUp != 0 || hb.ProxiesDown != 0 {
		t.Fatalf("proxies=%d last_known_up=%d down=%d, want 1/0/0", hb.Proxies, hb.LastKnownUp, hb.ProxiesDown)
	}
	if want := "down=0 connecting=1 "; !strings.Contains(line.String(), want) {
		t.Fatalf("log line missing %q:\n%s", want, line.String())
	}
}
