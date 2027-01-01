//go:build linux

package urnettools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const setupStopTestUnit = "urnetwork-setup-stop-test.service"

func setupStopShow(prevent string) sigpipeRunner {
	return func(context.Context, ...string) ([]byte, error) {
		return []byte("Restart=on-failure\nRestartForceExitStatus=\nRestartPreventExitStatus=" + prevent + "\nSuccessExitStatus=\n"), nil
	}
}

func markUserUnit(t *testing.T, unit string) {
	t.Helper()
	isUserUnitCacheMu.Lock()
	isUserUnitCache[unit] = true
	isUserUnitCacheMu.Unlock()
	t.Cleanup(func() {
		isUserUnitCacheMu.Lock()
		delete(isUserUnitCache, unit)
		isUserUnitCacheMu.Unlock()
	})
}

// A root update runs this step and then the SIGPIPE step on a user unit. Both
// drop-ins live in one directory in the account's home.
func TestRootSetupStopDropInUsesTheAccountRights(t *testing.T) {
	base := needRealRoot(t)
	home := filepath.Join(base, "home")
	units := filepath.Join(home, "units")
	writeTestFile(t, filepath.Join(units, "x"), "", 0o644)
	chownAll(t, testUID, home, units)
	markUserUnit(t, setupStopTestUnit)
	p := Provider{User: "1000", Unit: setupStopTestUnit, StateHome: home}
	dir := filepath.Join(units, setupStopTestUnit+".d")
	dirFor := func(Provider) (string, error) { return dir, nil }
	reload := func(Provider) error { return nil }
	if err := reconcileSetupStop(p, setupStopShow(""), dirFor, reload); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, filepath.Join(dir, setupStopDropInName)} {
		if uid := fileUID(t, path); uid != testUID {
			t.Errorf("%s belongs to uid %d", path, uid)
		}
	}
	// the SIGPIPE step can still write there; its effective check fails only
	// because the fake systemctl does not read the file
	_, _ = reconcileSigpipeRestart(p, setupStopShow("3"), dirFor, reload)
	if _, err := os.Stat(filepath.Join(dir, sigpipeDropInName)); err != nil {
		t.Errorf("SIGPIPE protection is missing: %v", err)
	}
}

func TestRootSetupStopDropInDoesNotFollowAccountLinks(t *testing.T) {
	base := needRealRoot(t)
	home, system := filepath.Join(base, "home"), filepath.Join(base, "system")
	writeTestFile(t, filepath.Join(home, "x"), "", 0o644)
	writeTestFile(t, filepath.Join(system, "x"), "", 0o644)
	if err := os.Symlink(system, filepath.Join(home, "l")); err != nil {
		t.Fatal(err)
	}
	chownAll(t, testUID, home)
	markUserUnit(t, setupStopTestUnit)
	for _, stateHome := range []string{home, ""} {
		p := Provider{User: "1000", Unit: setupStopTestUnit, StateHome: stateHome}
		dirFor := func(Provider) (string, error) { return filepath.Join(home, "l", setupStopTestUnit+".d"), nil }
		if err := reconcileSetupStop(p, setupStopShow(""), dirFor, func(Provider) error { return nil }); err == nil {
			t.Errorf("state home %q: no error", stateHome)
		}
		if entries, _ := os.ReadDir(system); len(entries) != 1 {
			t.Fatalf("state home %q: root wrote into the system directory: %v", stateHome, entries)
		}
	}
}

// An earlier root update left the drop-in directory to root.
func TestRootOwnedDropInDirIsNamed(t *testing.T) {
	base := needRealRoot(t)
	home := filepath.Join(base, "home")
	units := filepath.Join(home, "units")
	dir := filepath.Join(units, setupStopTestUnit+".d")
	writeTestFile(t, filepath.Join(dir, "x"), "", 0o644)
	chownAll(t, testUID, home, units)
	markUserUnit(t, setupStopTestUnit)
	p := Provider{User: "1000", Unit: setupStopTestUnit, StateHome: home}
	dirFor := func(Provider) (string, error) { return dir, nil }
	err := reconcileSetupStop(p, setupStopShow(""), dirFor, func(Provider) error { return nil })
	if err == nil || !strings.Contains(err.Error(), dir+" belongs to root") {
		t.Errorf("setup stop: %v", err)
	}
	_, err = reconcileSigpipeRestart(p, setupStopShow("3"), dirFor, func(Provider) error { return nil })
	if err == nil || !strings.Contains(err.Error(), dir+" belongs to root") {
		t.Errorf("sigpipe: %v", err)
	}
}
