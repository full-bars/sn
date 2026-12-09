//go:build linux || darwin

// The waits between a provider's registration attempts, through the real
// runner, sdk and HTTP fixture.
package miner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// Runs the fixture until the provider authenticates and returns the waits its
// retry_wait diagnostics recorded, in order.
func testingProviderRegistrationRetryWaits(t *testing.T, fixture *providerRegistrationFixture) []uint64 {
	t.Helper()
	sink := &providerDiagnosticRecorder{records: make(chan []byte, 256)}
	stop := errors.New("synthetic stop after authentication")
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, providerRegistrationHooksKey{}, providerRegistrationHooks{afterAuthenticated: func(string, connect.Id, []byte) error { return stop }})
	if err := fixture.settings(true).run(ctx, sink); !errors.Is(err, stop) {
		t.Fatalf("the provider did not authenticate after its retries: %v", err)
	}
	var waits []uint64
	for {
		select {
		case raw := <-sink.records:
			var record struct {
				Event   string `json:"event"`
				RetryMs uint64 `json:"retry_ms"`
			}
			if json.Unmarshal(raw, &record) == nil && record.Event == "retry_wait" {
				waits = append(waits, record.RetryMs)
			}
		default:
			return waits
		}
	}
}

// Availability failures in a row double the wait, with equal jitter: the
// first in [0.5 s, 1 s), the second in [1 s, 2 s). Before, every wait was one
// second, so a fleet refused together kept asking once a second per slot.
func TestProviderRegistrationRetryBacksOff(t *testing.T) {
	fixture := newProviderRegistrationFixture(t)
	fixture.statuses = []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable}
	waits := testingProviderRegistrationRetryWaits(t, fixture)
	if len(waits) != 2 {
		t.Fatalf("waits = %v, want two", waits)
	}
	if waits[0] < 500 || 1000 <= waits[0] || waits[1] < 1000 || 2000 <= waits[1] {
		t.Fatalf("waits = %v ms, want one in [500, 1000) then one in [1000, 2000)", waits)
	}
}

// A rate limit answers as an availability failure too: the same wait applies,
// so a refused slot backs off rather than asking again every second.
func TestProviderRegistrationRetryBacksOffAfterTooManyRequests(t *testing.T) {
	fixture := newProviderRegistrationFixture(t)
	fixture.statuses = []int{http.StatusTooManyRequests}
	waits := testingProviderRegistrationRetryWaits(t, fixture)
	if len(waits) != 1 || waits[0] < 500 || 1000 <= waits[0] {
		t.Fatalf("waits = %v ms, want one in [500, 1000)", waits)
	}
}

// The wait doubles to its cap, keeps equal jitter there, and never exceeds it.
func TestProviderRegistrationRetryWaitBounds(t *testing.T) {
	settings := &providerRegistrationRetrySettings{BaseDelay: time.Second, MaxDelay: 8 * time.Second}
	low := func(int64) int64 { return 0 }
	high := func(n int64) int64 { return n - 1 }
	for failures, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 4: 8 * time.Second, 40: 8 * time.Second} {
		if wait := providerRegistrationRetryWait(settings, failures, low); wait != want/2 {
			t.Errorf("failures %d: lowest wait %s, want %s", failures, wait, want/2)
		}
		if wait := providerRegistrationRetryWait(settings, failures, high); wait != want-1 {
			t.Errorf("failures %d: highest wait %s, want %s", failures, wait, want-1)
		}
	}
	// A zero or inverted setting still waits something rather than spinning.
	degenerate := &providerRegistrationRetrySettings{}
	if wait := providerRegistrationRetryWait(degenerate, 1, low); wait <= 0 {
		t.Errorf("an empty setting waited %s, want a wait above zero", wait)
	}
	// The jitter draw is confined to the spread the function names.
	drawn := make([]int64, 0, 8)
	providerRegistrationRetryWait(settings, 1, func(n int64) int64 { drawn = append(drawn, n); return 0 })
	if len(drawn) != 1 || drawn[0] != int64(500*time.Millisecond) {
		t.Errorf("draw bound = %v, want one of %d", drawn, int64(500*time.Millisecond))
	}
}
