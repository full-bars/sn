package miner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// appendQueuedOpLikeClient appends one op to the queue the way urnet-tools'
// queuePendingOverrideIn does: read, append, write a temp file, rename it into
// place, all while holding path+".lock". That is the same lock file the CLI
// takes, so this helper doubles as proof the provider and the client agree on
// the name.
func appendQueuedOpLikeClient(path string, op pendingControlOp) error {
	release, err := acquireFileLock(path)
	if err != nil {
		return err
	}
	defer release()
	var ops []pendingControlOp
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &ops); err != nil {
			return err
		}
	}
	ops = append(ops, op)
	encoded, err := json.MarshalIndent(ops, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(encoded, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// TestMergePendingControlOverridesKeepsOpQueuedDuringMerge covers the window the
// queue lock closes: urnet-tools appends a command after the merge has read the
// queue but before it removes the file, and reports success. Without the lock
// the merge deletes the file with that command inside it and the operator's
// setting is gone until they run it again.
func TestMergePendingControlOverridesKeepsOpQueuedDuringMerge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	path := filepath.Join(dir, "pending_overrides.json")
	if err := os.WriteFile(path, []byte(`[{"op":"set","key":"proxy_url_max","value":"7"}]`), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}

	appended := make(chan error, 1)
	pendingOverridesAfterReadHook = func() {
		go func() {
			appended <- appendQueuedOpLikeClient(path, pendingControlOp{Op: "set", Key: "node_name", Value: "nyc-9"})
		}()
	}
	t.Cleanup(func() { pendingOverridesAfterReadHook = nil })

	state := newControlState()
	mergePendingControlOverrides(state)
	// Clear the hook before anything else: it would fire again on the second
	// merge below and queue a third op nobody expects.
	pendingOverridesAfterReadHook = nil

	select {
	case err := <-appended:
		if err != nil {
			t.Fatalf("client append: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the append queued during the merge never completed")
	}

	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("op read by the merge was not applied: %q %v", v, ok)
	}
	// The op queued in the window must still be in the file, waiting for the
	// next read, not deleted with the batch the merge consumed.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the op queued during the merge was deleted with the file: %v", err)
	}
	var remaining []pendingControlOp
	if err := json.Unmarshal(data, &remaining); err != nil {
		t.Fatalf("parse surviving queue: %v", err)
	}
	if len(remaining) != 1 || remaining[0].Key != "node_name" || remaining[0].Value != "nyc-9" {
		t.Fatalf("surviving queue = %+v, want only the node_name op", remaining)
	}
	// Both processes must take the same lock file for the above to be ordered.
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Fatalf("lock file %s.lock missing: %v", path, err)
	}

	mergePendingControlOverrides(state)
	if v, ok := state.get("node_name"); !ok || v != "nyc-9" {
		t.Fatalf("queued op was not applied on the next read: %q %v", v, ok)
	}
}
