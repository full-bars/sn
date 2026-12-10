package miner

import (
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// TestControlSocketStartAppliesQueueQueuedBeforeListen covers the window
// between the startup merge and the control socket listening. A command
// urnet-tools sends there finds no socket, so the tool queues it and reports
// success; without a second read the provider would not apply it until the next
// restart.
func TestControlSocketStartAppliesQueueQueuedBeforeListen(t *testing.T) {
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	// The queued proxy_url_max op runs a live effect that writes the process-wide
	// proxy control state. Stub it so the value cannot reach a later test.
	calls := stubControlLiveSideEffect(t)

	state := newControlState()
	queue := `[{"op":"set","key":"proxy_url_max","value":"9"}]`
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"), []byte(queue), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}

	// The socket's shutdown waiter runs until its context ends.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	owner := &hotSwapControlSocketOwner{ctx: ctx, state: state}
	if err := owner.start(); err != nil {
		t.Fatalf("control socket start: %v", err)
	}
	t.Cleanup(owner.finish)

	if v, ok := state.get("proxy_url_max"); !ok || v != "9" {
		t.Fatalf("op queued before the socket listened was not applied: %q %v", v, ok)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending_overrides.json")); !os.IsNotExist(err) {
		t.Fatalf("queue not consumed when the socket started listening: %v", err)
	}
	// The value is stored and also applied live, not only persisted.
	if got := calls(); len(got) != 1 || got[0].Key != "proxy_url_max" || got[0].Value != "9" {
		t.Fatalf("live applies = %+v, want proxy_url_max=9", got)
	}
}

// TestMergeToListenWindowMeasurement measures the work the provider does
// between consuming the override queue and listening on its control socket:
// the window where a queued command used to wait for the next restart. It is a
// measurement, not an assertion: it prints the number, and every startup logs
// its own ("control socket listening <d> after the queue merge") so a slow host
// shows the real gap.
func TestMergeToListenWindowMeasurement(t *testing.T) {
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)

	state, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"),
		[]byte(`[{"op":"set","key":"proxy_url_max","value":"9"},{"op":"set","key":"gogc","value":"50"}]`), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	owner := &hotSwapControlSocketOwner{ctx: ctx, state: state}
	// The startup sequence between the two points, in run()'s order. The clock
	// starts once the merge has consumed the queue.
	mergePendingOverridesAtStartup(state)
	start := time.Now()
	// The tls_hello apply changes a process-wide flag, so put it back.
	tlsBefore := connect.TlsClientHelloChrome()
	t.Cleanup(func() { connect.SetTlsClientHelloChrome(tlsBefore) })
	// So do the memory tuning and the h3 replay.
	limitBefore := debug.SetMemoryLimit(-1) // negative only reads
	h3Before, rankingBefore := h3AppliedSetting.Load(), h3RankingValue.Load()
	t.Cleanup(func() {
		debug.SetMemoryLimit(limitBefore)
		h3AppliedSetting.Store(h3Before)
		h3RankingValue.Store(rankingBefore)
	})
	_ = applyControlLiveSideEffect("tls_hello", onOffLabel(resolveTlsHelloChrome(state)))
	applyStartupMemoryTuning(0, 0)
	replayH3ModeAtStartup(state)
	replaySmartDialerAtStartup(state)
	replayP2PSourcePolicyAtStartup(state)
	initControlAuditRing()
	recordProcessStart(false, false)
	if err := owner.start(); err != nil {
		t.Fatalf("control socket start: %v", err)
	}
	elapsed := time.Since(start)
	owner.finish()

	t.Logf("merge-to-listen window: %s", elapsed.Round(time.Microsecond))
}
