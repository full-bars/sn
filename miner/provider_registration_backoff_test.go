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

// A refusal that names its own wait is a floor on the backoff, held to an
// hour: the next attempt asks when the server admits the credential, not
// sooner, and a reply with no wait leaves the jittered backoff alone.
func TestProviderRegistrationRetryWaitHonorsRetryAfter(t *testing.T) {
	settings := &providerRegistrationRetrySettings{BaseDelay: time.Second, MaxDelay: 5 * time.Minute}
	low := func(int64) int64 { return 0 }
	status := func(retryAfter time.Duration) error {
		return &connect.HttpStatusError{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", RetryAfter: retryAfter}
	}
	if wait := providerRegistrationRetryWait(settings, 1, low, status(2*time.Minute)); wait != 2*time.Minute {
		t.Errorf("wait = %s, want the reply's 2m above the backoff", wait)
	}
	if wait := providerRegistrationRetryWait(settings, 1, low, status(2*time.Hour)); wait != time.Hour {
		t.Errorf("wait = %s, want the reply's 2h held to 1h", wait)
	}
	if wait := providerRegistrationRetryWait(settings, 1, low, status(-time.Minute)); wait >= time.Second || wait <= 0 {
		t.Errorf("wait = %s, want the jittered backoff for a reply that named no wait", wait)
	}
	if wait := providerRegistrationRetryWait(settings, 1, low, context.DeadlineExceeded); wait >= time.Second || wait <= 0 {
		t.Errorf("wait = %s, want the jittered backoff for a failure with no reply", wait)
	}
}

// The server's Retry-After reaches the wait through the real runner, sdk and
// HTTP fixture: a refused slot asks again when the server admits it.
func TestProviderRegistrationRetryHonorsServerRetryAfter(t *testing.T) {
	fixture := newProviderRegistrationFixture(t)
	fixture.retryAfter = "2"
	fixture.statuses = []int{http.StatusTooManyRequests}
	waits := testingProviderRegistrationRetryWaits(t, fixture)
	if len(waits) != 1 || waits[0] != 2000 {
		t.Fatalf("waits = %v ms, want one of 2000", waits)
	}
}

// The wait doubles to its cap, keeps equal jitter there, and never exceeds it.
func TestProviderRegistrationRetryWaitBounds(t *testing.T) {
	settings := &providerRegistrationRetrySettings{BaseDelay: time.Second, MaxDelay: 8 * time.Second}
	low := func(int64) int64 { return 0 }
	high := func(n int64) int64 { return n - 1 }
	for failures, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 4: 8 * time.Second, 40: 8 * time.Second} {
		if wait := providerRegistrationRetryWait(settings, failures, low, nil); wait != want/2 {
			t.Errorf("failures %d: lowest wait %s, want %s", failures, wait, want/2)
		}
		if wait := providerRegistrationRetryWait(settings, failures, high, nil); wait != want-1 {
			t.Errorf("failures %d: highest wait %s, want %s", failures, wait, want-1)
		}
	}
	// A zero or inverted setting still waits something rather than spinning.
	degenerate := &providerRegistrationRetrySettings{}
	if wait := providerRegistrationRetryWait(degenerate, 1, low, nil); wait <= 0 {
		t.Errorf("an empty setting waited %s, want a wait above zero", wait)
	}
	// The jitter draw is confined to the spread the function names.
	drawn := make([]int64, 0, 8)
	providerRegistrationRetryWait(settings, 1, func(n int64) int64 { drawn = append(drawn, n); return 0 }, nil)
	if len(drawn) != 1 || drawn[0] != int64(500*time.Millisecond) {
		t.Errorf("draw bound = %v, want one of %d", drawn, int64(500*time.Millisecond))
	}
}
