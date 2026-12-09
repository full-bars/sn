package miner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Ordering between a queued value and a socket write is decided by the queue
// lock and recorded durably. Queue write then socket write: the socket value is
// newer, so the restart keeps it even though the batch could not be committed
// when the write landed.
func TestSocketWriteAfterAQueueWriteWinsOnRestart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	writeQueueFile(t, dir,
		`[{"op":"set","key":"proxy_url_max","value":"5"},{"op":"set","key":"node_name","value":"queued-1"},{"op":"set","key":"proxy_url_max","value":"notanumber"}]`)
	plantArchiveWriteFailure(t, dir)

	state := newControlState()
	mergePendingControlOverrides(state)
	if v, ok := state.get("node_name"); !ok || v != "queued-1" {
		t.Fatalf("merge did not apply the queued ops: %q %v", v, ok)
	}
	claimPath := onlyClaimPath(t, dir)

	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "7"}); !resp.OK {
		t.Fatalf("set over a claimed batch was refused: %+v", resp)
	}

	// Restart: the socket value is newer than the queued 5, and the queued op
	// for the other key still applies.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingControlOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("restart value = %q (%v), want the socket value 7", v, ok)
	}
	if v, ok := restarted.get("node_name"); !ok || v != "queued-1" {
		t.Fatalf("restart dropped the queued op for the other key: %q (%v)", v, ok)
	}

	// Once the batch can commit, the superseded op still does not land, and
	// the record is pruned with the file.
	clearArchiveWriteFailure(t, dir)
	mergePendingControlOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("the committed batch replayed the superseded op: %q (%v)", v, ok)
	}
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("claimed file survived the commit: %v", err)
	}
	if len(restarted.superseded) != 0 {
		t.Fatalf("supersession records outlived their claimed file: %+v", restarted.superseded)
	}
}

// The reverse order: a socket write, then a queued value for the same key. The
// queue is newer, so the restart applies it over the socket value.
func TestQueueWriteAfterASocketWriteWinsOnRestart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)

	state := newControlState()
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "7"}); !resp.OK {
		t.Fatalf("set was refused: %+v", resp)
	}
	path := filepath.Join(dir, controlQueueFile)
	if err := appendQueuedOpLikeClient(path, pendingControlOp{Op: "set", Key: "proxy_url_max", Value: "5"}); err != nil {
		t.Fatalf("queue the newer op: %v", err)
	}

	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingControlOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "5" {
		t.Fatalf("restart value = %q (%v), want the newer queued 5", v, ok)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the queue was not consumed: %v", err)
	}
}

// The startup env seed folds the same supersession records, so a superseded
// profile op cannot seed URNETWORK_PROFILE before initGlog runs.
func TestSeedIgnoresASupersededQueuedProfile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	const id = "00112233445566778899aabbccddeeff"

	envelope := controlStateEnvelope{
		Version: 2,
		Values:  map[string]string{"profile": "turbo"},
		Superseded: []supersededControlOp{
			{Seq: 1, ID: id, Index: 0, Key: "profile"},
		},
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("encode envelope: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), encoded, 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(controlClaimPath(dir, 1, id), []byte(`[{"op":"set","key":"profile","value":"lowmem"}]`), 0o600); err != nil {
		t.Fatalf("write claim: %v", err)
	}

	t.Setenv("URNETWORK_PROFILE", "")
	seedEnvFromControlState()
	if got := os.Getenv("URNETWORK_PROFILE"); got != "turbo" {
		t.Fatalf("URNETWORK_PROFILE seeded as %q, want turbo (a superseded op must not seed)", got)
	}
}
