package miner

import (
	"errors"
	"math"
	"os"
	"path/filepath"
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

// A refused change still has to run the live effects of the older batches its
// drain committed. They must run while the queue lock is held, or a second
// change of the same key can apply first and then be overwritten by the older
// drained value.
func TestRefusedMutationAppliesDrainedEffectsUnderTheQueueLock(t *testing.T) {
	for _, req := range []controlRequest{
		{Cmd: "set", Key: "proxy_url_max", Value: "7"},
		{Cmd: "clear", Key: "proxy_url_max"},
		{Cmd: "audit", Action: "on"},
	} {
		t.Run(req.Cmd, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("URNETWORK_STATE_DIR", dir)
			stubControlLiveSideEffect(t)
			claim := controlClaimPath(dir, 1, triageG1ID)
			if err := os.WriteFile(claim, []byte(`[{"op":"set","key":"proxy_url_max","value":"3"}]`), 0o600); err != nil {
				t.Fatal(err)
			}
			previousRead := controlQueueBackupRead
			controlQueueBackupRead = func(string) ([]byte, error) { return nil, errors.New("injected EIO") }
			t.Cleanup(func() { controlQueueBackupRead = previousRead })
			queuePath := filepath.Join(dir, controlQueueFile)
			effects, unlocked := 0, 0
			controlLiveEffectHook = func(mergedControlOverride) {
				effects++
				if release, err := tryFileLock(queuePath); err == nil {
					release()
					unlocked++
				}
			}
			t.Cleanup(func() { controlLiveEffectHook = nil })

			resp := handleControlRequest(newControlState(), req)
			if resp.OK || !strings.Contains(resp.Error, "injected EIO") {
				t.Fatalf("response = %+v, want the refusal", resp)
			}
			if effects != 1 {
				t.Fatalf("drained effects run = %d, want 1", effects)
			}
			if unlocked != 0 {
				t.Fatal("the drained effect ran after the queue lock was released")
			}
			release, err := tryFileLock(queuePath)
			if err != nil {
				t.Fatalf("the refused change left the queue lock held: %v", err)
			}
			release()
		})
	}
}

// A name can look like a claimed file and still be junk. This provider never
// issues a sequence that large, and a truncated file can never apply, so it must
// not use up the sequence space and stop every later claim.
func TestTruncatedClaimCannotExhaustTheSequence(t *testing.T) {
	for _, seq := range []uint64{maxStrayClaimReservation, math.MaxUint64} {
		dir := t.TempDir()
		if err := os.WriteFile(controlClaimPath(dir, seq, triageG1ID), []byte(`[{"op":"set",`), 0o600); err != nil {
			t.Fatal(err)
		}
		queue := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"x"}]`)
		claim, err := claimControlQueue(queue, nil, nil)
		if err != nil {
			t.Fatalf("a truncated claim at sequence %d stopped the queue: %v", seq, err)
		}
		if claim.Seq != 1 {
			t.Fatalf("claim sequence = %d after a truncated claim at %d, want 1", claim.Seq, seq)
		}
	}
}

// A claim that parses is a real batch whatever its number, so it keeps its
// reservation; so does a truncated claim with an ordinary number.
func TestGenuineAndOrdinaryClaimsKeepTheirReservation(t *testing.T) {
	for name, tc := range map[string]struct {
		seq  uint64
		body string
	}{
		"valid at the stray bound": {maxStrayClaimReservation, `[{"op":"set","key":"node_name","value":"x"}]`},
		"truncated ordinary":       {41, `[{"op":"set",`},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(controlClaimPath(dir, tc.seq, triageG1ID), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			scan, err := scanControlClaimDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if scan.Highest != tc.seq {
				t.Fatalf("highest = %d, want %d", scan.Highest, tc.seq)
			}
		})
	}
}

// A dangling symlink under a claim name is still a directory entry. Following it
// reads as "gone", which drops the receipt while the name is still there, and
// the queue then stops at a claim it can no longer prove applied.
func TestDanglingClaimSymlinkKeepsItsReceipt(t *testing.T) {
	dir := t.TempDir()
	path := controlClaimPath(dir, 1, triageG1ID)
	if err := os.Symlink(filepath.Join(dir, "no-such-target"), path); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	state := newControlState()
	state.recordClaimReceipt(1, triageG1ID)
	state.superseded = []supersededControlOp{{Seq: 1, ID: triageG1ID, Index: 0, Key: "node_name"}}
	if dropped := state.pruneClaimReceipts(dir); dropped != 0 {
		t.Fatalf("dropped %d receipt(s) for a name that is still present", dropped)
	}
	state.pruneSupersededOps(dir)
	if len(state.superseded) != 1 {
		t.Fatal("dropped the supersession record for a name that is still present")
	}
	if plan := planControlOverlay(dir, state.claimReceipts()); plan.StopErr != nil {
		t.Fatalf("the plan stopped at a receipted name: %v", plan.StopErr)
	}
}
