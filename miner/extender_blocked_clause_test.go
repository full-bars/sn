package miner

import (
	"strings"
	"testing"
	"time"
)

func TestExtenderBlockedClauseNeedsMoreThanFifteenMinutes(t *testing.T) {
	resetProviderExtenderObservation()
	t.Cleanup(resetProviderExtenderObservation)

	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	failed := providerExtenderObservation{Known: true, Enabled: true, ListenFailed: true}

	extenderObservationLock.Lock()
	extenderObservationKnown = true
	extenderObservationState = failed
	noteExtenderListenLocked(failed, start)
	extenderObservationLock.Unlock()

	if got := providerExtenderBlockedClause(start.Add(15 * time.Minute)); got != "" {
		t.Fatalf("clause at exactly 15m = %q, want empty", got)
	}
	got := providerExtenderBlockedClause(start.Add(80 * time.Minute))
	if !strings.Contains(got, "tcp 443") || !strings.Contains(got, "1h20m") {
		t.Fatalf("clause at 80m = %q", got)
	}
	short := providerExtenderBlockedClause(start.Add(16 * time.Minute))
	if !strings.Contains(short, "16m") {
		t.Fatalf("clause at 16m = %q", short)
	}
}

func TestExtenderBlockedClauseEndsWhenListening(t *testing.T) {
	resetProviderExtenderObservation()
	t.Cleanup(resetProviderExtenderObservation)

	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	failed := providerExtenderObservation{Known: true, Enabled: true, ListenFailed: true}
	extenderObservationLock.Lock()
	extenderObservationKnown = true
	extenderObservationState = failed
	noteExtenderListenLocked(failed, start)
	// A repeated failed reading keeps the first start.
	noteExtenderListenLocked(failed, start.Add(30*time.Minute))
	extenderObservationLock.Unlock()
	if providerExtenderBlockedClause(start.Add(40*time.Minute)) == "" {
		t.Fatal("repeated failed reading must keep the first start")
	}

	ok := providerExtenderObservation{Known: true, Enabled: true, Listening: true}
	extenderObservationLock.Lock()
	extenderObservationState = ok
	noteExtenderListenLocked(ok, start.Add(41*time.Minute))
	extenderObservationLock.Unlock()
	if got := providerExtenderBlockedClause(start.Add(3 * time.Hour)); got != "" {
		t.Fatalf("clause while listening = %q, want empty", got)
	}
	if !extenderListenFailedSince.IsZero() {
		t.Fatal("since must reset once the extender listens")
	}
}

func TestExtenderBlockedClauseEmptyWhenExtenderOff(t *testing.T) {
	resetProviderExtenderObservation()
	t.Cleanup(resetProviderExtenderObservation)

	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	off := providerExtenderObservation{Known: true, Enabled: false, ListenFailed: true}
	extenderObservationLock.Lock()
	extenderObservationKnown = true
	extenderObservationState = off
	noteExtenderListenLocked(off, start)
	extenderObservationLock.Unlock()
	if got := providerExtenderBlockedClause(start.Add(5 * time.Hour)); got != "" {
		t.Fatalf("clause with extender off = %q, want empty", got)
	}
	if got := providerExtenderBlockedClause(start); got != "" {
		t.Fatalf("clause with nothing published = %q", got)
	}
}

// While webrtc offers the host, the tcp 443 clause must not say the host is
// not listed.
func TestExtenderBlockedClauseUsesWebRtcWording(t *testing.T) {
	resetProviderExtenderObservation()
	t.Cleanup(resetProviderExtenderObservation)

	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	failed := providerExtenderObservation{Known: true, Enabled: true, ListenFailed: true}
	extenderObservationLock.Lock()
	extenderObservationKnown = true
	extenderObservationState = failed
	extenderDetailState = providerExtenderDetail{WebRtcCarrier: true}
	noteExtenderListenLocked(failed, start)
	extenderObservationLock.Unlock()

	got := providerExtenderBlockedClause(start.Add(20 * time.Minute))
	if !strings.Contains(got, "Extender on webrtc:") || strings.Contains(got, "not listed") {
		t.Fatalf("webrtc clause = %q", got)
	}
}

// A direct-only node with no verdict still prints the clause as its own line.
func TestWithExtenderClauseGivesDirectOnlyNodeALine(t *testing.T) {
	if got := withExtenderClause("", "Extender not listed: tcp 443 could not be bound for 20m."); got != "❤️ [health] Extender not listed: tcp 443 could not be bound for 20m." {
		t.Fatalf("direct-only clause line = %q", got)
	}
	if got := withExtenderClause("❤️ [health] Verdict: healthy — all 3 wanted proxies up.", ""); got != "❤️ [health] Verdict: healthy — all 3 wanted proxies up." {
		t.Fatalf("verdict without clause = %q", got)
	}
}
