package urnettools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenBSDToolLinkFailureRestoresProvider(t *testing.T) {
	skipWithoutPOSIXShell(t)
	data, err := os.ReadFile("../../scripts/Provider_Install_OpenBSD.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(data)
	start := strings.Index(script, "    if ! link_tool /usr/local/bin; then")
	if start < 0 {
		t.Fatal("cannot locate tool link block")
	}
	end := strings.Index(script[start:], "    # The install tree stays ROOT-OWNED")
	if end < 0 {
		t.Fatal("cannot locate end of tool link block")
	}
	block := script[start : start+end]
	rollbackFn := extractShellFunc(t, script, "rollback_provider")
	cleanupFn := extractShellFunc(t, script, "install_cleanup")
	if rollbackFn == "" || cleanupFn == "" {
		t.Fatal("cannot extract rollback_provider or install_cleanup from the OpenBSD installer")
	}
	for _, old := range []bool{true, false} {
		t.Run(map[bool]string{true: "update", false: "fresh"}[old], func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "provider")
			backup := filepath.Join(dir, "backup")
			if err := os.WriteFile(bin, []byte("new"), 0755); err != nil {
				t.Fatal(err)
			}
			if old {
				if err := os.WriteFile(backup, []byte("old"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			setup := `priv() { "$@"; }
link_tool() { return 1; }
pr_err() { :; }
pr_warn() { :; }
`
			hadOld := "0"
			if old {
				hadOld = "1"
			}
			// The failed link exits through the installer's EXIT trap, which
			// runs the real rollback_provider/install_cleanup extracted above.
			env := append(os.Environ(), "install_path="+dir,
				"tmpdir="+filepath.Join(dir, "temp"),
				"provider_bin="+bin, "provider_backup="+backup,
				"had_old_binary="+hadOld, "swap_pending="+hadOld,
				"service_was_running=0", "service_touched=0")
			cmd := exec.Command("/bin/sh", "-c", setup+rollbackFn+"\n"+cleanupFn+"\n"+
				"trap install_cleanup EXIT\n"+block)
			cmd.Env = env
			if err := cmd.Run(); err == nil {
				t.Fatal("expected failure")
			}
			got, err := os.ReadFile(bin)
			if old && (err != nil || string(got) != "old") {
				t.Fatalf("old binary not restored: %q, %v", got, err)
			}
			if !old && !os.IsNotExist(err) {
				t.Fatalf("new binary remains: %q, %v", got, err)
			}
		})
	}
}
