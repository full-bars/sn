package urnettools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSetupStopDropIn(t *testing.T) {
	for name, tc := range map[string]struct {
		prevent string
		written bool
	}{
		"missing":          {"", true},
		"other status":     {"13", true},
		"already in place": {"3", false},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, "urnetwork.service.d")
			run := func(context.Context, ...string) ([]byte, error) {
				return []byte("Restart=on-failure\nRestartForceExitStatus=SIGPIPE\nRestartPreventExitStatus=" + tc.prevent + "\nSuccessExitStatus=\n"), nil
			}
			reloads := 0
			err := reconcileSetupStop(Provider{Unit: "urnetwork.service", StateHome: home}, run,
				func(Provider) (string, error) { return dir, nil },
				func(Provider) error { reloads++; return nil })
			if err != nil {
				t.Fatal(err)
			}
			content, _ := os.ReadFile(filepath.Join(dir, setupStopDropInName))
			if (string(content) == setupStopDropInContent) != tc.written || (reloads == 1) != tc.written {
				t.Fatalf("content %q, reloads %d, want written=%v", content, reloads, tc.written)
			}
		})
	}
}
