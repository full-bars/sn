package miner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

type recordedLiveApply struct{ Key, Value string }

// stubControlLiveSideEffect records the live applies a test triggers. The
// recorded stub is what proves which key reached the live path and with what
// value; the real one is restored when the test ends.
func stubControlLiveSideEffect(t *testing.T) func() []recordedLiveApply {
	t.Helper()
	orig := applyControlLiveSideEffect
	var calls []recordedLiveApply
	applyControlLiveSideEffect = func(key, value string) error {
		calls = append(calls, recordedLiveApply{Key: key, Value: value})
		return nil
	}
	t.Cleanup(func() { applyControlLiveSideEffect = orig })
	return func() []recordedLiveApply {
		out := make([]recordedLiveApply, len(calls))
		copy(out, calls)
		return out
	}
}

// startOwnerWithQueue runs the startup merge on an empty queue, writes queue,
// then binds the control socket the way run() and the takeover continuation do.
func startOwnerWithQueue(t *testing.T, dir, queue string) *controlState {
	t.Helper()
	state := newControlState()
	if ops := mergePendingControlOverrides(state); len(ops) != 0 {
		t.Fatalf("empty queue reported %d applied op(s)", len(ops))
	}
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"), []byte(queue), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	owner := &hotSwapControlSocketOwner{ctx: ctx, state: state}
	if err := owner.start(); err != nil {
		t.Fatalf("control socket start: %v", err)
	}
	t.Cleanup(owner.finish)
	return state
}

// TestControlSocketStartAppliesQueuedLiveEffect covers the window the re-read
// exists for: a set that finds no socket is queued, the queue is merged when
// the listener binds, and its live part must reach the running miner the way a
// socket set does, not the next restart. The socket's set calls
// applyControlLiveSideEffect for every key, so the queued path must too.
func TestControlSocketStartAppliesQueuedLiveEffect(t *testing.T) {
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	calls := stubControlLiveSideEffect(t)

	state := startOwnerWithQueue(t, dir,
		`[{"op":"set","key":"gomemlimit","value":"512MiB"},{"op":"set","key":"node_name","value":"nyc-1"}]`)

	got := calls()
	if len(got) != 2 ||
		got[0].Key != "gomemlimit" || got[0].Value != "512MiB" ||
		got[1].Key != "node_name" || got[1].Value != "nyc-1" {
		t.Fatalf("live applies = %+v, want gomemlimit=512MiB then node_name=nyc-1", got)
	}
	if v, ok := state.get("gomemlimit"); !ok || v != "512MiB" {
		t.Fatalf("live key not stored by the merge: %q %v", v, ok)
	}
}

// TestControlSocketStartAppliesQueuedClearOfLiveKey covers the clear op: a
// queued clear of a live key reapplies the runtime default, and a clear of a
// key with no live consumer calls nothing.
func TestControlSocketStartAppliesQueuedClearOfLiveKey(t *testing.T) {
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	state := newControlState()
	if err := state.setWithValue("baseline", "off", SourcePending); err != nil {
		t.Fatalf("seed baseline: %v", err)
	}
	if err := state.persist(); err != nil {
		t.Fatalf("seed persist: %v", err)
	}
	calls := stubControlLiveSideEffect(t)

	owner := &hotSwapControlSocketOwner{ctx: context.Background(), state: state}
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"),
		[]byte(`[{"op":"clear","key":"baseline"},{"op":"clear","key":"profile"}]`), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
	if err := owner.start(); err != nil {
		t.Fatalf("control socket start: %v", err)
	}
	t.Cleanup(owner.finish)

	got := calls()
	if len(got) != 1 || got[0].Key != "baseline" || got[0].Value != "on" {
		t.Fatalf("live applies = %+v, want only baseline=on (the cleared default)", got)
	}
	if _, ok := state.get("baseline"); ok {
		t.Fatal("cleared live key is still stored")
	}
	// profile needs a restart, so a clear of it stores nothing and calls
	// nothing.
	if _, ok := state.get("profile"); ok {
		t.Fatal("cleared restart-only key is still stored")
	}
}

// TestControlSocketStartRestartsCarriersOnlyWhenTheRoleChanges proves the merge
// makes the same carrier decision the socket does: turning a carrier key off
// restarts the role, storing the same value again does not, and clearing the
// key that was off brings the role back.
func TestControlSocketStartRestartsCarriersOnlyWhenTheRoleChanges(t *testing.T) {
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	stubControlLiveSideEffect(t)
	orig := restartExtenderRoleCarriers
	restarts := 0
	restartExtenderRoleCarriers = func() error {
		restarts++
		return nil
	}
	t.Cleanup(func() { restartExtenderRoleCarriers = orig })

	state := startOwnerWithQueue(t, dir, `[{"op":"set","key":"extender_udp443","value":"off"}]`)
	if restarts != 1 {
		t.Fatalf("carrier restarts after turning the role off = %d, want 1", restarts)
	}

	writeAndMerge := func(queue string) {
		if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"), []byte(queue), 0o600); err != nil {
			t.Fatalf("write queue: %v", err)
		}
		applyMergedControlOverrideEffects(mergePendingControlOverrides(state))
	}

	writeAndMerge(`[{"op":"set","key":"extender_udp443","value":"off"}]`)
	if restarts != 1 {
		t.Fatalf("carrier restarts after re-storing the same value = %d, want 1", restarts)
	}
	writeAndMerge(`[{"op":"set","key":"gomemlimit","value":"256MiB"}]`)
	if restarts != 1 {
		t.Fatalf("carrier restarts after a non-carrier key = %d, want 1", restarts)
	}
	writeAndMerge(`[{"op":"clear","key":"extender_udp443"}]`)
	if restarts != 2 {
		t.Fatalf("carrier restarts after clearing the off key = %d, want 2", restarts)
	}
}
