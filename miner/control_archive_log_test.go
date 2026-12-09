package miner

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A permanent archive failure (a directory at the archive path) used to cost one
// attempt and one archive log line per kept file on every drain, so a
// long-running provider with a broken archive drowned its log. The drain probes
// the archive once, so the volume stays flat however many files are kept and
// however often a socket mutation drains.
func TestPermanentArchiveFailureLogsOncePerDrain(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	stubControlLiveSideEffect(t)
	if err := os.Mkdir(filepath.Join(dir, pendingOverridesRejectedFile), 0o700); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	previous := proxyManagerLogWriter
	proxyManagerLogWriter = &log
	t.Cleanup(func() { proxyManagerLogWriter = previous })

	const warning = "keeping the claimed override files whose refusals are not archived yet"
	state := newControlState()
	const kept = 8
	for i := 0; i < kept; i++ {
		writeQueueFile(t, dir, `[{"op":"set","key":"proxy_url_max","value":"notanumber"}]`)
		mergePendingControlOverrides(state)
		if n := strings.Count(log.String(), warning); n != 1 {
			t.Fatalf("%d archive warnings after drain %d, want the first drain's one and no repeat", n, i+1)
		}
	}
	claims, err := listControlClaims(dir)
	if err != nil {
		t.Fatalf("listControlClaims: %v", err)
	}
	if len(claims) != kept {
		t.Fatalf("kept claimed files = %d, want %d", len(claims), kept)
	}

	log.Reset()

	// Every kept file is retried again on each of these drains.
	mergePendingControlOverrides(state)
	mergePendingControlOverrides(state)

	lines := strings.Split(log.String(), "\n")
	archiveLines := 0
	for _, line := range lines {
		if strings.Contains(line, pendingOverridesRejectedFile) {
			archiveLines++
		}
	}
	if archiveLines != 0 {
		t.Errorf("%d archive log lines over two more drains of %d kept files; a permanent archive failure must say it once per process, not once per kept file per drain", archiveLines, kept)
	}
	if n := strings.Count(log.String(), "not appending"); n != 0 {
		t.Errorf("%d \"not appending\" lines over two drains of %d kept files; the drain must try the archive once", n, kept)
	}

	// The refused values were neither archived nor applied, and every file is
	// still kept for the next attempt once the archive is fixed.
	claims, err = listControlClaims(dir)
	if err != nil {
		t.Fatalf("listControlClaims after the drains: %v", err)
	}
	if len(claims) != kept {
		t.Errorf("kept claimed files after the drains = %d, want %d", len(claims), kept)
	}
	if _, err := os.Stat(filepath.Join(dir, pendingOverridesRejectedFile)); err != nil {
		t.Fatalf("the archive path changed: %v", err)
	}
}
