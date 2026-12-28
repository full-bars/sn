//go:build unix

package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func simulateRootUninstall(t *testing.T) {
	old := uninstallEuid
	uninstallEuid = func() int { return 0 }
	t.Cleanup(func() { uninstallEuid = old })
}

// A state dir that escapes the provider home refuses the uninstall before
// anything is stopped.
func TestRootUninstallRejectsEscapeBeforeStop(t *testing.T) {
	simulateRootUninstall(t)
	home := filepath.Join(t.TempDir(), "home")
	bin := filepath.Join(home, "urnetwork")
	state := filepath.Join(home, ".urnetwork")
	writeUninstallFiles(t, bin, filepath.Join(state, "jwt"))
	link := filepath.Join(home, "current")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	p := Provider{User: currentUserName(), StateHome: home, StateDir: filepath.Join(link, ".urnetwork"), Binary: bin}
	if !stateDirInsideHome(home, p.StateDir) {
		t.Fatal("fixture failed discovery")
	}
	victim := t.TempDir()
	if err := os.Rename(state, filepath.Join(victim, ".urnetwork")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	stubDiscovery(t, []Provider{p}, nil)
	stopped := 0
	stubOwnership(t, serviceNotOwned, func(Provider) error { stopped++; return nil }, func() {})
	err := cmdUninstall(nil, true, false)
	if err == nil || !strings.Contains(err.Error(), "escapes") || !strings.Contains(err.Error(), "nothing was removed") {
		t.Fatalf("uninstall err = %v, want a preflight refusal naming escapes and nothing was removed", err)
	}
	if stopped != 0 {
		t.Fatalf("provider stop ran %d times despite the preflight refusal", stopped)
	}
	for _, path := range []string{bin, filepath.Join(p.StateDir, "jwt")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s was removed despite the abort: %v", path, err)
		}
	}
}

func TestRootUninstallPinsCustomInstall(t *testing.T) {
	simulateRootUninstall(t)
	home, victim := t.TempDir(), t.TempDir()
	data := filepath.Join(home, "data")
	link := filepath.Join(home, "current")
	for _, dir := range []string{data, victim} {
		if err := os.MkdirAll(filepath.Join(dir, "state"), 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"urnetwork", "state/token"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(data, "state", "outside")); err != nil {
		t.Fatal(err)
	}
	p := Provider{StateHome: home, StateDir: filepath.Join(link, "state"), Binary: filepath.Join(link, "urnetwork")}
	binary, state, closePlan, err := prepareUninstall(p)
	if err != nil {
		t.Fatal(err)
	}
	defer closePlan()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	if err := binary(p.Binary); err != nil {
		t.Fatal(err)
	}
	if err := state(p.StateDir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"urnetwork", "state/token"} {
		if _, err := os.Stat(filepath.Join(data, name)); !os.IsNotExist(err) {
			t.Fatalf("%s remains", name)
		}
		if _, err := os.Stat(filepath.Join(victim, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func writeUninstallFiles(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
