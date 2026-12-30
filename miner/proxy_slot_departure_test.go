package miner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func newTrackerForTest(t *testing.T, address string) (*proxyTransportTracker, *fakeProviderTransport) {
	t.Helper()
	transport := &fakeProviderTransport{}
	tracker := &proxyTransportTracker{
		key:       (&connect.ProxySettings{Network: "tcp", Address: address}).Key(),
		transport: transport,
	}
	t.Cleanup(func() { tracker.updateSystemdStatus(false, true) })
	return tracker, transport
}

// A proxy removed from the configuration leaves its live evidence behind when
// its slot departs. A replacement on another identity must be the only up proxy
// counted, both with the removed row still in proxy.state and after it is
// deleted.
func TestDepartingRemovedProxyRetiresItsUpEvidence(t *testing.T) {
	for _, keepRow := range []bool{true, false} {
		name := "row kept"
		if !keepRow {
			name = "row deleted"
		}
		t.Run(name, func(t *testing.T) {
			withTempHome(t)
			resetProxyLiveHealthRegistryForTest()
			t.Cleanup(resetProxyLiveHealthRegistryForTest)
			resetTrimSelection()
			t.Cleanup(resetTrimSelection)

			const a, b = "203.0.113.70:1080", "203.0.113.71:1080"
			state := &ProxyState{Version: 2, Proxies: map[string]ProxyEntry{
				b: {ID: 2, Health: ""},
			}}
			if keepRow {
				state.Proxies[a] = ProxyEntry{ID: 1, Health: "up"}
			}
			writeTestProxyState(t, state)

			setConfiguredProxyKeys([]string{a, b})
			controlRuntime.setRunningProxies([]string{a})
			t.Cleanup(func() { controlRuntime.setRunningProxies(nil) })
			ta, transportA := newTrackerForTest(t, a)
			transportA.set(true)
			ta.sample(context.Background())
			if got := liveHealthEntryForTest(ta.key).Health; got != "up" {
				t.Fatalf("setup: A health = %q, want up", got)
			}

			// A is removed from the source and B starts in its place.
			setConfiguredProxyKeys([]string{b})
			controlRuntime.setRunningProxies([]string{b})
			tb, transportB := newTrackerForTest(t, b)
			transportB.set(true)
			tb.sample(context.Background())

			// A's old slot departs.
			ta.updateSystemdStatus(false, true)

			if liveHealthEntryForTest(ta.key).Observed {
				t.Fatalf("removed A still carries observed evidence: %+v", liveHealthEntryForTest(ta.key))
			}
			status, note := snapshotProxyCounts()
			if note != "" {
				t.Fatal(note)
			}
			if status.Up != 1 || status.total() != 1 {
				t.Fatalf("status counts = %+v, want only B up (1/1)", status)
			}
			grid := gridCellCounts(sampleProxyCellsRaw(time.Now()))
			if grid[ProxyCellUp] != 1 || len(grid) != 1 {
				t.Fatalf("grid = %v, want one up cell", grid)
			}

			// A late auth event from the old slot must not restore its evidence.
			noteProviderAuthSuccess(&connect.ProxySettings{Network: "tcp", Address: a})
			status, _ = snapshotProxyCounts()
			if status.Up != 1 || status.total() != 1 {
				t.Fatalf("late A auth restored counts: %+v", status)
			}
		})
	}
}

func setupSharedIdentity(t *testing.T, address string) (*connect.ProxySettings, string, *proxyTransportTracker, *fakeProviderTransport, *proxyTransportTracker, *fakeProviderTransport) {
	t.Helper()
	withTempHome(t)
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	resetTrimSelection()
	t.Cleanup(resetTrimSelection)
	shortenProxyTransportDropConfirm(t, 0)
	settings := &connect.ProxySettings{Network: "tcp", Address: address}
	key := settings.Key()
	setConfiguredProxyKeys([]string{key})
	controlRuntime.setRunningProxies([]string{key})
	t.Cleanup(func() { controlRuntime.setRunningProxies(nil) })
	ta, transportA := newTrackerForTest(t, address)
	tb, transportB := newTrackerForTest(t, address)
	return settings, key, ta, transportA, tb, transportB
}

// Two live slots for one identity: B connects before A confirms its drop, and
// A's failed parallel login must not demote B or count a loss. Only B's own
// drop takes the shared identity down.
func TestSharedIdentityKeepsUpWhenReplacementConnectsFirst(t *testing.T) {
	settings, key, ta, transportA, tb, transportB := setupSharedIdentity(t, "203.0.113.72:1080")
	ta.sample(context.Background())
	transportA.set(true)
	ta.sample(context.Background())
	tb.sample(context.Background())
	transportB.set(true)
	tb.sample(context.Background())
	if got := liveHealthEntryForTest(key).Health; got != "up" {
		t.Fatalf("setup: health = %q, want up", got)
	}
	baseRecovered, baseLost := proxyRecoveryTotals()

	// A drops while B is still connected.
	transportA.set(false)
	ta.sample(context.Background())
	if got := liveHealthEntryForTest(key).Health; got != "up" {
		t.Fatalf("A drop demoted the identity while B was connected: %q", got)
	}
	if r, l := proxyRecoveryTotals(); r != baseRecovered || l != baseLost {
		t.Fatalf("A drop counted transitions: recovered %d lost %d, want none", r-baseRecovered, l-baseLost)
	}

	// A parallel failed login on A says nothing while B is up.
	noteProviderAuthFailure(settings, errors.New("auth failed"))
	if got := liveHealthEntryForTest(key).Health; got != "up" {
		t.Fatalf("A failed login demoted the identity while B was connected: %q", got)
	}
	if r, l := proxyRecoveryTotals(); r != baseRecovered || l != baseLost {
		t.Fatalf("A failed login counted transitions: recovered %d lost %d, want none", r-baseRecovered, l-baseLost)
	}

	// B drops with nobody else connected: one loss.
	transportB.set(false)
	tb.sample(context.Background())
	entry := liveHealthEntryForTest(key)
	if entry.Health == "up" {
		t.Fatal("last drop left the identity up")
	}
	if r, l := proxyRecoveryTotals(); r != baseRecovered || l != baseLost+1 {
		t.Fatalf("last drop: recovered %d lost %d, want lost +1", r-baseRecovered, l-baseLost)
	}
}

// The other order: B's login sees A's connected tracker and keeps the identity
// up; then A stops and B never connects. The grade must become a bounded
// connecting wait, not stay up forever.
func TestReplacementLoginDoesNotStayUpWithoutItsTransport(t *testing.T) {
	settings, key, ta, transportA, _, _ := setupSharedIdentity(t, "203.0.113.73:1080")
	transportA.set(true)
	ta.sample(context.Background())
	if got := liveHealthEntryForTest(key).Health; got != "up" {
		t.Fatalf("setup: health = %q, want up", got)
	}

	noteProviderAuthSuccess(settings) // B logged in while A was live
	if got := liveHealthEntryForTest(key).Health; got != "up" {
		t.Fatalf("login on shared connected identity = %q, want up", got)
	}

	// A stops; B never establishes a transport.
	ta.updateSystemdStatus(false, true)
	entry := liveHealthEntryForTest(key)
	if entry.Health != "connecting" || entry.ConnectingSince.IsZero() {
		t.Fatalf("after A departed health = %q ConnectingSince=%v, want a bounded connecting wait", entry.Health, entry.ConnectingSince)
	}
	proxyLiveHealthRegistry.Lock()
	expireConnectingLocked(time.Now().Add(proxyConnectingStaleAfter + time.Minute))
	proxyLiveHealthRegistry.Unlock()
	if got := liveHealthEntryForTest(key).Health; got == "up" || got == "connecting" {
		t.Fatalf("bounded wait did not expire: %q", got)
	}
}
