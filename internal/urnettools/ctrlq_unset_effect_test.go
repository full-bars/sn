package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The provider classifies a clear: `unset node-name` answers effect "none"
// because this build has no consumer for the key, exactly as the socket's own
// clear path does. The unset wrapper used to discard that classification, so
// it printed "applied live via control socket" for a change that did nothing,
// and promised a next-start effect for a queued key that no start consumes.
func TestUnsetReportsNoEffectKeyTruthfully(t *testing.T) {
	dir := shortSocketDir(t)
	srv := startMockControlServer(t, filepath.Join(dir, "provider.sock"))
	defer srv.Close()
	srv.mu.Lock()
	srv.effects = map[string]string{"node_name": "none"}
	srv.mu.Unlock()

	p := Provider{StateDir: dir, Running: true, PID: 1234}
	var err error
	out := captureStdout(t, func() {
		err = applyUnsetOverride(p, "node-name", "node_name", false)
	})
	if err != nil {
		t.Fatalf("applyUnsetOverride: %v", err)
	}
	if strings.Contains(out, "applied live") {
		t.Fatalf("clear output = %q, must not claim a live change for effect=none", out)
	}
	if !strings.Contains(out, "no consumer") {
		t.Fatalf("clear output = %q, must say this build has no consumer for the key", out)
	}

	// A clear that really does act live keeps its message.
	var liveErr error
	liveOut := captureStdout(t, func() {
		liveErr = applyUnsetOverride(p, "gogc", "gogc", false)
	})
	if liveErr != nil {
		t.Fatalf("applyUnsetOverride(gogc): %v", liveErr)
	}
	if !strings.Contains(liveOut, "applied live via control socket") {
		t.Fatalf("live clear output = %q, want the live wording", liveOut)
	}

	// Queued: the client's own effect table already knows node_name has no
	// consumer, so the queued clear must not promise the next start applies it.
	stopped := shortSocketDir(t)
	stoppedProvider := Provider{StateDir: stopped}
	var queuedErr error
	queuedOut := captureStdout(t, func() {
		queuedErr = applyUnsetOverride(stoppedProvider, "node-name", "node_name", false)
	})
	if queuedErr != nil {
		t.Fatalf("applyUnsetOverride queued: %v", queuedErr)
	}
	if strings.Contains(queuedOut, "takes effect on next start") {
		t.Fatalf("queued clear output = %q, must not promise a next-start effect", queuedOut)
	}
	if !strings.Contains(queuedOut, "no consumer") {
		t.Fatalf("queued clear output = %q, must say this build has no consumer for the key", queuedOut)
	}
	if _, err := os.Stat(filepath.Join(stopped, "pending_overrides.json")); err != nil {
		t.Fatalf("the queued clear was not written: %v", err)
	}
}
