package miner

import (
	"errors"
	"strings"
	"testing"
)

// The bytes of the queue are the restore point for a failed change. A read that
// fails for any reason but "no queue" must refuse the change: treating it as "no
// queue" would make the rollback delete the operator's queued values.
func TestQueueBackupReadErrorRefusesTheMutation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	stubControlLiveSideEffect(t)
	previous := controlQueueBackupRead
	controlQueueBackupRead = func(string) ([]byte, error) { return nil, errors.New("injected EIO") }
	t.Cleanup(func() { controlQueueBackupRead = previous })

	state := newControlState()
	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "new"})
	if resp.OK {
		t.Fatal("the set was acknowledged although the queue could not be read for its restore point")
	}
	if !strings.Contains(resp.Error, "cannot be read safely") || !strings.Contains(resp.Error, "injected EIO") {
		t.Fatalf("refusal = %q, want the queue read error", resp.Error)
	}
	if v, ok := state.get("node_name"); ok {
		t.Fatalf("a refused set changed memory: node_name=%q", v)
	}
}
