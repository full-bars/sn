//go:build !windows

package urnettools

import (
	"errors"
	"os"
	"testing"
)

func TestUnixUninstallRejectsLiveTarget(t *testing.T) {
	stubCleanup(t)
	p := uninstallFixture(t)
	p.PID, p.Running = os.Getpid(), true
	remove := func(string) error {
		t.Error("attempted removal while the target PID was alive")
		return errors.New("unexpected removal")
	}
	if err := uninstallProviderPrepared(p, remove, remove); err == nil {
		t.Fatal("uninstall accepted a live target")
	}
}

func TestUnixUninstallRejectsDisableFailure(t *testing.T) {
	stubCleanup(t)
	t.Setenv("PATH", t.TempDir())
	p := uninstallFixture(t)
	p.Unit = "test-missing.service"
	remove := func(string) error {
		t.Error("attempted removal after systemctl failed")
		return errors.New("unexpected removal")
	}
	if err := uninstallProviderPrepared(p, remove, remove); err == nil {
		t.Fatal("uninstall ignored failed disable")
	}
}
