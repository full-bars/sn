package miner

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLogNotesExplainOnceAndCount(t *testing.T) {
	notes := newLogNotes()
	raw := "[gossip]connect x class=dial err = failed to dial:\n" +
		"  * [/ip4/192.0.2.1/tcp/443] extender leaf is not signed by the record key\n" +
		"  * [/ip6/2001:db8::1/tcp/443] dial refused because of black hole\n" +
		"  * [/ip4/192.0.2.2/tcp/443] extender leaf is not signed by the record key"
	got := strings.Split(notes.annotate(raw), "\n")
	want := strings.Split(raw, "\n")
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Fatalf("raw line %d changed: %q", i, got[i])
		}
	}
	if !strings.HasSuffix(got[1], " (rejected a node whose certificate did not match its listing)") ||
		!strings.HasSuffix(got[2], "some are still tried)") {
		t.Fatalf("notes missing: %q", got)
	}
	if got[0] != want[0] || got[3] != want[3] {
		t.Fatalf("an unknown or repeated line was changed: %q", got)
	}
	total := notes.total()
	if total != "[notes] known errors since the last total: 1x dial paused after repeated failures, 2x certificate did not match the listing" {
		t.Fatalf("total: %q", total)
	}
	// a total must not count itself, and an empty window has none
	if notes.annotate(total) != total || notes.total() != "" {
		t.Fatal("the total counted itself")
	}
}

func TestLogNotesOnMinerLines(t *testing.T) {
	var out bytes.Buffer
	previousWriter, previousNotes := proxyManagerLogWriter, minerLogNotes
	proxyManagerLogWriter, minerLogNotes = &out, newLogNotes()
	t.Cleanup(func() { proxyManagerLogWriter, minerLogNotes = previousWriter, previousNotes })
	tlog("[import] skipped: %s: %s\n", "sn_custody_present", ".provider.jwt.rejected")
	tlog("[auth] provider 1 failed: %v\n", errors.New("unknown thing"))
	lines := strings.Split(out.String(), "\n")
	if !strings.HasSuffix(lines[0], ".provider.jwt.rejected (this slot already has a miner identity of its own, so the older saved login was not imported over it)") ||
		!strings.HasSuffix(lines[1], "unknown thing") {
		t.Fatalf("lines: %q", lines)
	}
}

func TestProviderSlotRetryText(t *testing.T) {
	const next = "on the next start"
	for _, c := range []struct {
		token                  string
		recovers, reloadsAgain bool
		want                   string
	}{
		{next, false, false, next},
		{next, true, false, "without a restart, when this slot's turn comes"},
		{next, true, true, "without a restart, when this slot's turn comes"},
		{next, false, true, "shortly, without a restart"},
		{"in 15m", false, true, "in 15m"},
	} {
		if got := providerSlotRetryText(c.token, c.recovers, c.reloadsAgain); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}

func TestIdentityRecoveryProgressLine(t *testing.T) {
	recovery := newIdentityRecovery()
	now := recovery.now()
	recovery.now = func() time.Time { return now }
	if line := recovery.progressLine(); line != "" {
		t.Fatalf("nothing rejected, got %q", line)
	}
	for _, key := range []string{"a", "b", "c", "d"} {
		recovery.noteRejected(key)
	}
	recovery.noteReplaced("a")
	want := "[identity] replacing rejected identities: 4 rejected, 1 replaced, 3 remaining, about 15s left"
	if line := recovery.progressLine(); line != want {
		t.Fatalf("got %q", line)
	}
	// unchanged figures are not repeated
	if line := recovery.progressLine(); line != "" {
		t.Fatalf("repeated: %q", line)
	}
	// a hold the platform asked for is part of the wait
	recovery.holdPath, _ = testRecoveryDir(t)
	recovery.holdNetwork = "00000000-0000-0000-0000-000000000301"
	account := createFakeJWTWithClaims(map[string]any{"network_id": recovery.holdNetwork, "exp": 2200000000})
	if err := os.WriteFile(recovery.holdPath, []byte(account), 0600); err != nil {
		t.Fatal(err)
	}
	recovery.holdUntil = now.Add(10 * time.Minute)
	want = "[identity] replacing rejected identities: 4 rejected, 1 replaced, 3 remaining, about 10m15s left"
	if line := recovery.progressLine(); line != want {
		t.Fatalf("got %q", line)
	}
	for _, key := range []string{"b", "c", "d"} {
		recovery.noteReplaced(key)
	}
	want = "[identity] replacing rejected identities: 4 rejected, 4 replaced, 0 remaining"
	if line := recovery.progressLine(); line != want {
		t.Fatalf("got %q", line)
	}
}
