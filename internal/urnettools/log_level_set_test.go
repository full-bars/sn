package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// formatSets lists active overrides by iterating orderedKeys, so a key missing
// from that list never appears when `urnet-tools set` runs with no key
// argument. log_level is a saved override like any other tuning key.
func TestFormatSetsListsLogLevelOverride(t *testing.T) {
	dir := shortSocketDir(t)
	state := `{"version":2,"values":{"log_level":"quiet"}}`
	if err := os.WriteFile(filepath.Join(dir, providerStateFile), []byte(state), 0o600); err != nil {
		t.Fatalf("write provider state: %v", err)
	}
	var err error
	out := captureStdout(t, func() {
		err = formatSets(Provider{StateDir: dir}, "")
	})
	if err != nil {
		t.Fatalf("formatSets(all): %v", err)
	}
	if !strings.Contains(out, "log-level") || !strings.Contains(out, "quiet") {
		t.Fatalf("list output = %q, want the log-level override", out)
	}
}
