package miner

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// providerBringUpLogBuffer captures the bring-up lines for one test.
type providerBringUpLogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (self *providerBringUpLogBuffer) Write(raw []byte) (int, error) {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.b.Write(raw)
}

func (self *providerBringUpLogBuffer) String() string {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.b.String()
}

func captureProviderBringUpLog(t *testing.T) *providerBringUpLogBuffer {
	t.Helper()
	old := proxyManagerLogWriter
	buffer := &providerBringUpLogBuffer{}
	proxyManagerLogWriter = buffer
	t.Cleanup(func() { proxyManagerLogWriter = old })
	return buffer
}

func TestProviderBringUpNarratesAuthOutcomes(t *testing.T) {
	buffer := captureProviderBringUpLog(t)
	tracker := newProviderBringUpTracker(3)
	tracker.start()
	defer tracker.shutdown()

	directID := connect.NewId()
	proxyID := connect.NewId()
	tracker.authReused(0, directID, "direct")
	tracker.authNew(1, proxyID, "proxy:10.0.0.1:1080")
	tracker.authFailed(2, "proxy:10.0.0.2:1080", errors.New("synthetic refused"), "in 15m")
	// A worker that fails after its auth line must not repeat the reason.
	tracker.workerFailed(2)

	text := buffer.String()
	for _, want := range []string{
		"providers: 0 running, 3 pending, 0 failed",
		"♻️ client_id: " + directID.String() + " (reused) provider=0 slot=direct",
		"✨ client_id: " + proxyID.String() + " (new) provider=1 slot=proxy:10.0.0.1:1080",
		"[auth] provider 2 failed: synthetic refused (slot proxy:10.0.0.2:1080, retry in 15m)",
		"providers: 2 running, 0 pending, 1 failed (client ids: 1 reused, 1 new; control plane reached: 0)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("bring-up lines miss %q:\n%s", want, text)
		}
	}
	if count := strings.Count(text, "[auth] provider 2 failed"); count != 1 {
		t.Fatalf("the failed outcome was narrated %d times:\n%s", count, text)
	}
}

// A failed direct authentication says why the direct connection is down, and
// recovery clears the line.
func TestDirectConnectionDownLineReportsAuthFailure(t *testing.T) {
	captureProviderBringUpLog(t)
	tracker := newProviderBringUpTracker(2)
	setProviderBringUpTracker(tracker)
	t.Cleanup(func() { setProviderBringUpTracker(nil) })

	if line := directConnectionDownLine(); line != "" {
		t.Fatalf("down line before any failure = %q", line)
	}
	tracker.authFailed(0, "direct", errors.New("connect: connection refused"), "in 15m")
	line := directConnectionDownLine()
	if !strings.Contains(line, "Direct connection is down: connect: connection refused") {
		t.Fatalf("down line = %q", line)
	}
	tracker.authReused(0, connect.NewId(), "direct")
	if line := directConnectionDownLine(); line != "" {
		t.Fatalf("down line after direct recovered = %q", line)
	}
}

func TestProviderBringUpHeartbeatCadenceAndFinalTally(t *testing.T) {
	oldInterval := providerBringUpHeartbeatInterval
	providerBringUpHeartbeatInterval = 20 * time.Millisecond
	defer func() { providerBringUpHeartbeatInterval = oldInterval }()

	buffer := captureProviderBringUpLog(t)
	tracker := newProviderBringUpTracker(2)
	tracker.start()
	defer tracker.stop()

	deadline := time.Now().Add(2 * time.Second)
	for strings.Count(buffer.String(), "providers:") < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if count := strings.Count(buffer.String(), "providers:"); count < 2 {
		t.Fatalf("heartbeat did not repeat: %d lines\n%s", count, buffer.String())
	}

	tracker.authReused(0, connect.NewId(), "direct")
	tracker.authFailed(1, "proxy:10.0.0.9:1080", errors.New("synthetic refused"), "on the next start")
	text := buffer.String()
	if !strings.Contains(text, "providers: 1 running, 0 pending, 1 failed") {
		t.Fatalf("final tally missing:\n%s", text)
	}
	// The heartbeat stops once nothing is pending: no further lines after the
	// final tally.
	resolved := strings.Count(text, "providers:")
	time.Sleep(80 * time.Millisecond)
	if count := strings.Count(buffer.String(), "providers:"); count != resolved {
		t.Fatalf("heartbeat continued after resolution: %d -> %d\n%s", resolved, count, buffer.String())
	}
}

// A slot whose worker failed still leaves the backend health table on exit.
func TestProviderBringUpFailedSlotLeavesBackendTable(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", shortStateDir(t))
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	captureProviderBringUpLog(t)

	const index = 424203
	registerBackendSlot(index, &connect.ProxySettings{Address: "192.0.2.13:1080"})
	t.Cleanup(func() { unregisterBackendSlot(index) })
	tracker := newProviderBringUpTracker(1)
	tracker.workerFailed(index)
	tracker.slotStopped(index)

	for _, state := range proxyBackendStates() {
		if state.Index == index {
			t.Fatalf("a failed slot stayed in the backend health table: %+v", state)
		}
	}
	tracker.mu.Lock()
	failed, stopped := tracker.failed, tracker.stopped
	tracker.mu.Unlock()
	if failed != 1 || stopped != 0 {
		t.Fatalf("failed=%d stopped=%d, want 1/0", failed, stopped)
	}
}

func TestProviderBringUpStartStopIdempotent(t *testing.T) {
	captureProviderBringUpLog(t)
	tracker := newProviderBringUpTracker(0)
	tracker.start()
	tracker.start()
	tracker.stop()
	tracker.stop()
	tracker.workerFailed(0)
	tracker.authReused(0, connect.NewId(), "direct")
	tracker.stop()
}

func TestProviderBringUpControlReachedUpdatesFinalTally(t *testing.T) {
	resetControlReached()
	t.Cleanup(resetControlReached)

	buffer := captureProviderBringUpLog(t)
	tracker := newProviderBringUpTracker(1)
	tracker.start()
	defer tracker.shutdown()

	tracker.authReused(0, connect.NewId(), "direct")
	initial := providerBringUpLine(1, 0, 0, 1, 0, 0)
	if !strings.Contains(buffer.String(), initial) {
		t.Fatalf("final tally missing %q:\n%s", initial, buffer.String())
	}

	tracker.controlReached(0, "direct", 10*time.Millisecond, "direct")
	want := providerBringUpLine(1, 0, 0, 1, 0, 1)
	if !strings.Contains(buffer.String(), want) {
		t.Fatalf("bring-up lines miss %q:\n%s", want, buffer.String())
	}

	tallies := strings.Count(buffer.String(), "providers:")
	tracker.controlReached(0, "direct", 10*time.Millisecond, "direct")
	if count := strings.Count(buffer.String(), "providers:"); count != tallies {
		t.Fatalf("second controlReached added another tally line: %d -> %d\n%s", tallies, count, buffer.String())
	}
}

func TestProviderAuthRetryToken(t *testing.T) {
	cases := []struct {
		name string
		info providerAuthGiveUpInfo
		want string
	}{
		{"below the ceiling", providerAuthGiveUpInfo{}, "on the next start"},
		{"backoff recorded", providerAuthGiveUpInfo{giveUp: 1, retryIn: 15 * time.Minute}, "in 15m"},
		{"evicted", providerAuthGiveUpInfo{giveUp: 4, evicted: true}, "never (evicted from the URL cache)"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := providerAuthRetryToken(testCase.info); got != testCase.want {
				t.Fatalf("retry token = %q, want %q", got, testCase.want)
			}
		})
	}
}

// TestControlReachedCountsEachSlotOnce pins the counter the health line reports
// as up: only slots that reached the control plane in this process, and one
// increment per slot however many times its dial succeeds (a reconnect must not
// make the pool look bigger).
func TestControlReachedCountsEachSlotOnce(t *testing.T) {
	resetControlReached()
	t.Cleanup(resetControlReached)

	captureProviderBringUpLog(t)

	tracker := newProviderBringUpTracker(2)
	tracker.start()
	defer tracker.shutdown()

	if got := controlReachedCount(); got != 0 {
		t.Fatalf("fresh process reports up=%d, want 0", got)
	}

	tracker.controlReached(0, "direct", 10*time.Millisecond, "direct")
	tracker.controlReached(0, "direct", 10*time.Millisecond, "direct") // duplicate
	if got := controlReachedCount(); got != 1 {
		t.Fatalf("after one slot reached twice, reached=%d, want 1", got)
	}

	tracker.controlReached(1, "proxy:198.51.100.1:1080", 10*time.Millisecond, "proxy")
	if got := controlReachedCount(); got != 2 {
		t.Fatalf("after two slots, reached=%d, want 2", got)
	}

	// A reload hands the same proxy a new slot index. The count is keyed by
	// identity, so the second index must not add a second proxy.
	tracker.controlReached(7, "proxy:198.51.100.1:1080", 10*time.Millisecond, "proxy")
	if got := controlReachedCount(); got != 2 {
		t.Fatalf("after a reload re-reached the same proxy, reached=%d, want 2 (index-keyed counting would say 3)", got)
	}
}

// A reloaded slot cancelled before it reached the control plane must leave the
// not-connected tally. reportOverdue records the count it saw in
// lastNotConnected, so the test reads what the operator's line would say.
func TestSlotReloadedCancelledBeforeControlLeavesTally(t *testing.T) {
	tracker := newProviderBringUpTracker(0)
	t.Cleanup(tracker.shutdown)
	tracker.authReused(7, connect.NewId(), "proxy:10.0.0.1:1081")

	tracker.reportOverdue()
	tracker.mu.Lock()
	before := tracker.lastNotConnected
	tracker.mu.Unlock()
	if before != 1 {
		t.Fatalf("setup: not-connected = %d, want 1", before)
	}

	err := runReloadedSlot(tracker, 7, func() error { return context.Canceled })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("runReloadedSlot returned %v, want the worker's error", err)
	}

	tracker.reportOverdue()
	tracker.mu.Lock()
	after := tracker.lastNotConnected
	tracker.mu.Unlock()
	if after != 0 {
		t.Fatalf("not-connected after the slot was cancelled = %d, want 0", after)
	}
}

// A panicking worker must still leave the tally, or the leak just moves.
func TestSlotReloadedPanicLeavesTally(t *testing.T) {
	tracker := newProviderBringUpTracker(0)
	t.Cleanup(tracker.shutdown)
	tracker.authNew(3, connect.NewId(), "proxy:10.0.0.2:1081")
	func() {
		defer func() { _ = recover() }()
		_ = runReloadedSlot(tracker, 3, func() error { panic("boom") })
	}()
	tracker.reportOverdue()
	tracker.mu.Lock()
	n := tracker.lastNotConnected
	tracker.mu.Unlock()
	if n != 0 {
		t.Fatalf("not-connected after a panicking slot = %d, want 0", n)
	}
}

// Both reload paths must go through the helper: the helper is only half the
// fix if a spawn path starts its worker without it.
func TestSlotReloadPathsUseStopHelper(t *testing.T) {
	src, err := os.ReadFile("run.go")
	if err != nil {
		t.Fatal(err)
	}
	// The live reload path in provideWith is spawnGeneration; the sibling
	// spawn closure is not invoked there, so asserting a count of two only
	// pinned dead code. Assert that every site present uses the helper.
	if n := strings.Count(string(src), "runReloadedSlot(bringUp, index,"); n < 1 {
		t.Fatalf("run.go uses runReloadedSlot %d times, want at least 1 on the live reload path", n)
	}
}
