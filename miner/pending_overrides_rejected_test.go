package miner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func readRejectedFile(t *testing.T, dir string) []rejectedPendingOverride {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil {
		t.Fatalf("read %s: %v", pendingOverridesRejectedFile, err)
	}
	var got []rejectedPendingOverride
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("parse %s: %v", pendingOverridesRejectedFile, err)
	}
	return got
}

// A queued op the provider refuses must be kept, not deleted with the batch:
// the operator saw "queued" from urnet-tools and needs a trace of why it never
// took effect.
func TestMergePendingControlOverridesKeepsRejectedOps(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	queue := `[{"op":"set","key":"h3","value":"auto"},` +
		`{"op":"set","key":"proxy_url_max","value":"7"}]`
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"), []byte(queue), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}

	state := newControlState()
	mergePendingControlOverrides(state)

	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("valid op lost: %q %v", v, ok)
	}
	if _, ok := state.get("h3"); ok {
		t.Fatal("invalid h3=auto reached the state")
	}
	rejected := readRejectedFile(t, dir)
	if len(rejected) != 1 {
		t.Fatalf("rejected entries = %d, want 1", len(rejected))
	}
	if rejected[0].Op != "set" || rejected[0].Key != "h3" || rejected[0].Value != "auto" {
		t.Fatalf("rejected entry = %+v, want the h3 op with its value", rejected[0])
	}
	if rejected[0].Reason == "" || rejected[0].At == "" {
		t.Fatalf("rejected entry needs a reason and a time, got %+v", rejected[0])
	}
	if _, err := os.Stat(filepath.Join(dir, "pending_overrides.json")); !os.IsNotExist(err) {
		t.Fatalf("queue not removed after the merge: %v", err)
	}

	// A later batch appends; the earlier entry stays for the operator.
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"), []byte(`[{"op":"bogus","key":"node_name"}]`), 0o600); err != nil {
		t.Fatalf("write second queue: %v", err)
	}
	mergePendingControlOverrides(state)
	rejected = readRejectedFile(t, dir)
	if len(rejected) != 2 {
		t.Fatalf("rejected entries after a second batch = %d, want 2", len(rejected))
	}
	if rejected[1].Key != "node_name" {
		t.Fatalf("newest entry = %+v, want the node_name op last", rejected[1])
	}
}

// The file is bounded and keeps the newest entries, so a retrying script cannot
// grow it without limit.
func TestRecordRejectedPendingOverridesBoundsNewest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending_overrides.json")
	var existing []rejectedPendingOverride
	for i := 0; i < maxRejectedPendingOverrides+10; i++ {
		existing = append(existing, rejectedPendingOverride{Op: "set", Key: "old", Reason: "r"})
	}
	encoded, err := json.Marshal(existing)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, pendingOverridesRejectedFile), encoded, 0o600); err != nil {
		t.Fatalf("write existing: %v", err)
	}

	recordRejectedPendingOverrides(path, []rejectedPendingOverride{{Op: "set", Key: "proxy_url_max", Value: "x", Reason: "bad value"}})

	got := readRejectedFile(t, dir)
	if len(got) != maxRejectedPendingOverrides {
		t.Fatalf("entries = %d, want %d", len(got), maxRejectedPendingOverrides)
	}
	if last := got[len(got)-1]; last.Key != "proxy_url_max" || last.Reason != "bad value" {
		t.Fatalf("newest entry = %+v, want the op just rejected", last)
	}
}

// A rejected file the provider cannot parse is left alone rather than
// overwritten with only this batch.
func TestRecordRejectedPendingOverridesLeavesUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending_overrides.json")
	bad := []byte("not json")
	if err := os.WriteFile(filepath.Join(dir, pendingOverridesRejectedFile), bad, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// The caller deletes the claimed file when this returns nil, so a false
	// success would discard the refusal.
	if err := recordRejectedPendingOverrides(path, []rejectedPendingOverride{{Op: "set", Key: "h3", Reason: "bad"}}); err == nil {
		t.Fatal("an archive the provider cannot read was reported as written")
	}

	got, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != string(bad) {
		t.Fatalf("unreadable file was rewritten: %q", got)
	}
}

// A refused op whose reason is a value echo can be cut at the byte cap leaking
// half a rune. The file is hand-read, so the cut has to land on a rune
// boundary: with a 3-byte rune straddling byte 200, the kept prefix must be
// valid UTF-8 and stop before that rune.
func TestRecordRejectedPendingOverridesTruncatesReasonOnRuneBoundary(t *testing.T) {
	dir := t.TempDir()
	// 199 ASCII bytes, then a 3-byte rune whose bytes occupy 199..201, so a
	// 200-byte cut would keep its first two bytes and no more.
	reason := strings.Repeat("a", maxRejectedPendingReasonBytes-1) + "€" + strings.Repeat("z", 40)
	recordRejectedPendingOverrides(filepath.Join(dir, "pending_overrides.json"), []rejectedPendingOverride{{Op: "set", Key: "x", Reason: reason}})
	data, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var got []rejectedPendingOverride
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("entries = %d, want 1", len(got))
	}
	stored := strings.TrimSuffix(got[0].Reason, "...")
	if !utf8.ValidString(stored) {
		t.Fatalf("kept reason is not valid UTF-8: %q", stored)
	}
	if len(stored) > maxRejectedPendingReasonBytes {
		t.Fatalf("kept reason is %d bytes, over the %d cap", len(stored), maxRejectedPendingReasonBytes)
	}
	if want := strings.Repeat("a", maxRejectedPendingReasonBytes-1); stored != want {
		t.Fatalf("kept reason = %q, want the 199 ASCII bytes before the rune", stored)
	}
}

// A long validation error is truncated so one entry cannot bloat the file.
func TestRecordRejectedPendingOverridesTruncatesReason(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending_overrides.json")
	long := make([]byte, maxRejectedPendingReasonBytes+50)
	for i := range long {
		long[i] = 'x'
	}
	recordRejectedPendingOverrides(path, []rejectedPendingOverride{{Op: "set", Key: "h3", Reason: string(long)}})
	got := readRejectedFile(t, dir)
	if len(got) != 1 {
		t.Fatalf("entries = %d, want 1", len(got))
	}
	if len(got[0].Reason) > maxRejectedPendingReasonBytes+3 {
		t.Fatalf("reason not truncated: %d bytes", len(got[0].Reason))
	}
}
