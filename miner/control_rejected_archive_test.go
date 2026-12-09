package miner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// writeQueueFile writes a pending_overrides.json body for a merge test.
func writeQueueFile(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "pending_overrides.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
	return path
}

func readQueueKeys(t *testing.T, path string) []pendingControlOp {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read queue: %v", err)
	}
	var ops []pendingControlOp
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatalf("parse queue: %v", err)
	}
	return ops
}

// A rejected op is only kept if the archive write worked. When the archive
// cannot be written, the merge used to delete the queue anyway and the
// operator's refused setting vanished with no record of it. The queue must
// survive holding the refused op, and it must not hold the ops the merge
// already committed, or the next start would replay them.
func TestMergeKeepsRejectedOpsWhenArchiveWriteFails(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	path := writeQueueFile(t, dir,
		`[{"op":"set","key":"proxy_url_max","value":"7"},{"op":"set","key":"gogc","value":"-5"}]`)
	// A directory where the archive's temp file goes makes the write fail
	// deterministically (os.WriteFile onto a directory), without depending on
	// file permissions the test user may bypass.
	if err := os.Mkdir(filepath.Join(dir, pendingOverridesRejectedFile+".tmp"), 0o700); err != nil {
		t.Fatalf("plant temp directory: %v", err)
	}

	state := newControlState()
	mergePendingControlOverrides(state)

	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("valid op not applied: %q %v", v, ok)
	}
	ops := readQueueKeys(t, path)
	if len(ops) != 1 || ops[0].Key != "gogc" || ops[0].Value != "-5" {
		t.Fatalf("queue after the failed archive write = %+v, want only the refused gogc op", ops)
	}
	if _, err := os.Stat(filepath.Join(dir, pendingOverridesRejectedFile)); !os.IsNotExist(err) {
		t.Fatalf("archive unexpectedly present after a failed write: %v", err)
	}

	// Clear the obstruction: the retry records the refusal and consumes the
	// queue, and the already-committed op is not applied a second time.
	if err := os.Remove(filepath.Join(dir, pendingOverridesRejectedFile+".tmp")); err != nil {
		t.Fatalf("remove temp directory: %v", err)
	}
	mergePendingControlOverrides(state)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("queue still present after the retry: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil {
		t.Fatalf("rejected archive missing after the retry: %v", err)
	}
	var recorded []rejectedPendingOverride
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatalf("parse rejected archive: %v", err)
	}
	if len(recorded) != 1 || recorded[0].Key != "gogc" {
		t.Fatalf("rejected archive = %+v, want the single gogc refusal", recorded)
	}
}

// An archive that cannot be read is not empty history. Treating the read error
// as "no earlier entries" overwrote the operator's earlier rejections with the
// new batch, and the queue was deleted on top of that. Only a missing file is
// empty history.
func TestMergeKeepsArchiveAndQueueWhenArchiveUnreadable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	path := writeQueueFile(t, dir,
		`[{"op":"set","key":"proxy_url_max","value":"9"},{"op":"set","key":"gogc","value":"-5"}]`)
	archive := filepath.Join(dir, pendingOverridesRejectedFile)
	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatalf("plant unreadable archive: %v", err)
	}

	state := newControlState()
	mergePendingControlOverrides(state)

	if v, ok := state.get("proxy_url_max"); !ok || v != "9" {
		t.Fatalf("valid op not applied: %q %v", v, ok)
	}
	ops := readQueueKeys(t, path)
	if len(ops) != 1 || ops[0].Key != "gogc" || ops[0].Value != "-5" {
		t.Fatalf("queue after an unreadable archive = %+v, want only the refused gogc op", ops)
	}
	info, err := os.Stat(archive)
	if err != nil || !info.IsDir() {
		t.Fatalf("the existing archive was replaced: stat %v, isDir %v", err, err == nil && info.IsDir())
	}

	// Once the archive is readable again the refusal is recorded and the
	// queue consumed.
	if err := os.Remove(archive); err != nil {
		t.Fatalf("remove archive directory: %v", err)
	}
	mergePendingControlOverrides(state)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("queue still present after the retry: %v", err)
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatalf("rejected archive missing after the retry: %v", err)
	}
	var recorded []rejectedPendingOverride
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatalf("parse rejected archive: %v", err)
	}
	if len(recorded) != 1 || recorded[0].Key != "gogc" {
		t.Fatalf("rejected archive = %+v, want the single gogc refusal", recorded)
	}
}
