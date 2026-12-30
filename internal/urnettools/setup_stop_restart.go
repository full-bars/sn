package urnettools

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// The provider exits 3 when the device is not signed in. A unit written before
// RestartPreventExitStatus=3 restarts it every few seconds for ever.
const setupStopDropInName = "90-urnet-tools-setup-stop.conf"
const setupStopDropInContent = "[Service]\nRestartPreventExitStatus=3\n"

func ensureSetupStopDropIn(p Provider) error {
	// a system unit that only root writes gets it from the next reinstall
	if runtime.GOOS != "linux" || p.Unit == "" || p.Supervisor == "openrc" || usesSystemRequests(p.Unit) {
		return nil
	}
	return reconcileSetupStop(p, runSigpipeSystemctl, dropInDirForUnit, daemonReloadForUnit)
}

// reconcileSetupStop never restarts the provider.
func reconcileSetupStop(p Provider, run sigpipeRunner, dirFor func(Provider) (string, error), reload func(Provider) error) error {
	state, err := showSigpipeState(p, run)
	if err != nil {
		return err
	}
	if slices.Contains(strings.Fields(state.prevent), "3") {
		return nil
	}
	dir, err := dirFor(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := replaceUnitFileIn(p.StateHome, filepath.Join(dir, setupStopDropInName), []byte(setupStopDropInContent)); err != nil {
		return fmt.Errorf("write drop-in: %w", err)
	}
	return reload(p)
}
