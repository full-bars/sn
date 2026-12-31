package urnettools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var errScheduledTaskNotFound = errors.New("scheduled task not found")

// deleteTaskIfExists treats only a confirmed missing task as a clean no-op.
func deleteTaskIfExists(taskName string, run func(string, ...string) error) error {
	if err := run("/query", "/tn", taskName); err != nil {
		if errors.Is(err, errScheduledTaskNotFound) {
			return nil
		}
		return fmt.Errorf("query scheduled task %q: %w", taskName, err)
	}
	if err := run("/delete", "/f", "/tn", taskName); err != nil {
		return fmt.Errorf("delete scheduled task %q: %w", taskName, err)
	}
	return nil
}

func schtasksTaskNotFoundOutput(output string) bool {
	output = strings.ToLower(output)
	return strings.Contains(output, "0x80070002") ||
		strings.Contains(output, "cannot find the file specified") ||
		strings.Contains(output, "does not exist in the system")
}

// This file ports the lifecycle commands: auto-start, auto-update,
// uninstall, reinstall. Like every command, they operate on the RESOLVED
// provider — never a hardcoded $HOME path.

// cmdAutoStart toggles whether the provider's unit starts on login.
// Usage: urnet-tools auto-start on|off
func cmdAutoStart(args []string, force, dryRun bool) error {
	if len(args) == 0 {
		return fmt.Errorf("auto-start requires on|off")
	}
	mode := args[0]
	if mode != "on" && mode != "off" {
		return fmt.Errorf("invalid value %q: must be on or off", mode)
	}
	// OpenRC hosts: auto-start is rc-update add|del <service> default.
	if handled, err := openrcRouteAutoStart(mode, args[1:], force, dryRun); handled {
		return err
	}
	t, _, err := parseTargetFlags(args[1:])
	if err != nil {
		return err
	}
	p, err := selectTarget(lifecycleCandidates(t), t)
	if err != nil {
		return err
	}
	if err := guardSystemdProvider(p); err != nil {
		return err
	}

	if dryRun {
		fmt.Printf("[dry-run] would %s auto-start for %s\n", mode, providerLabel(p))
		return nil
	}

	return setAutoStart(p, mode == "on")
}

// cmdAutoUpdate manages the auto-update timer interval.
// Usage: urnet-tools auto-update daily|weekly|monthly|off
func cmdAutoUpdate(args []string, force, dryRun bool) error {
	if len(args) == 0 {
		return fmt.Errorf("auto-update requires daily|weekly|monthly|off")
	}
	interval := args[0]
	// Validate the interval BEFORE targeting so an invalid value errors
	// deterministically without needing a resolvable provider.
	switch interval {
	case "off", "daily", "weekly", "monthly":
	default:
		return fmt.Errorf("invalid interval %q: daily|weekly|monthly|off", interval)
	}
	// OpenRC hosts: the auto-update schedule is a busybox crond periodic
	// entry instead of a systemd timer.
	if handled, err := openrcRouteAutoUpdate(interval, args[1:], dryRun); handled {
		return err
	}
	t, _, err := parseTargetFlags(args[1:])
	if err != nil {
		return err
	}
	p, err := selectTarget(lifecycleCandidates(t), t)
	if err != nil {
		return err
	}
	if err := guardSystemdProvider(p); err != nil {
		return err
	}
	label := autoUpdateLabel(p)
	if dryRun {
		fmt.Printf("[dry-run] would set auto-update %s for %s (%s)\n", interval, providerLabel(p), label)
		return nil
	}
	return setAutoUpdateSchedule(p, label, interval)
}

// autoUpdateLabel returns a stable identifier for the auto-update scheduling
// object (systemd timer on Linux, scheduled task on Windows). Platform-neutral
// so dry-run output is uniform; the platform implementation derives its own
// concrete name from it.
func autoUpdateLabel(p Provider) string {
	if p.Unit != "" {
		return strings.TrimSuffix(p.Unit, ".service") + "-update"
	}
	return "urnetwork-update"
}

// cmdUninstall removes the provider: stops/disables the unit, removes the
// install dir and state. Destructive gate applies.
func cmdUninstall(args []string, force, dryRun bool) error {
	// H2 fix: use guardLifecycleArgs to reject leftover positionals
	// (e.g. `urnet-tools uninstall ps -f` would drop 'ps' and act on default).
	t, err := guardLifecycleArgs("uninstall", args)
	if err != nil {
		return err
	}
	p, err := selectTarget(lifecycleCandidates(t), t)
	if err != nil {
		return err
	}
	if err := guardSystemdProvider(p); err != nil {
		return err
	}
	removeBinary, removeState := os.Remove, os.RemoveAll
	if !dryRun {
		var closePlan func()
		removeBinary, removeState, closePlan, err = prepareUninstall(p)
		if err != nil {
			return fmt.Errorf("uninstall preflight: %w (nothing was removed)", err)
		}
		defer closePlan()
	}
	ok, err := confirmGate("uninstall (remove binary, state, and unit) for "+providerLabel(p), p, force, dryRun)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	return uninstallProviderPrepared(p, removeBinary, removeState)
}

// stopProviderServiceFn is the seam for the platform service stop, so the
// uninstall ordering can be tested on every platform.
var stopProviderServiceFn = stopProviderService

// cleanupLifecycleFn is the seam for the platform lifecycle cleanup (timers on
// Unix; scheduled tasks, the Startup shortcut and service config on Windows),
// so tests never touch the real machine's artifacts.
var cleanupLifecycleFn = func(p Provider) error {
	cleanupLifecycle(p)
	return nil
}

// providerOwnedByServiceFn, stopBareProviderFn and removeProviderServiceFilesFn
// are the seams for the Windows supervisor ownership check. Uninstall only
// stops the supervisor and deletes its shortcut and config when the selected
// provider belongs to it; any other provider is stopped by itself.
var (
	providerOwnedByServiceFn     = providerOwnedByService
	stopBareProviderFn           = stopBareProvider
	removeProviderServiceFilesFn = removeProviderServiceFiles
)

// runningProviderProcessesFn lists every running provider process, one row
// each (Windows only; elsewhere uninstall does not check for co-located
// providers).
var runningProviderProcessesFn = runningProviderProcesses
var uninstallPIDAlive = processAliveStrict

// uninstallProvider does the work after target selection and confirmation:
// pass the path preflight, stop whatever supervises the provider, disable
// the unit, then remove files.
func uninstallProvider(p Provider) error {
	removeBinary, removeState, closePlan, err := prepareUninstall(p)
	if err != nil {
		return fmt.Errorf("uninstall preflight: %w (nothing was removed)", err)
	}
	defer closePlan()
	return uninstallProviderPrepared(p, removeBinary, removeState)
}

// uninstallProviderPrepared carries out the uninstall with the removal
// functions pinned by prepareUninstall.
func uninstallProviderPrepared(p Provider, removeBinary, removeState func(string) error) error {
	// Stop the supervisor first. On Windows the provider is a per-user
	// supervisor that restarts its miner, so killing only the miner (or just
	// deleting files) fails with "Access is denied". If it will not stop it is
	// still holding the files; do not delete state under a live provider.
	// Another provider's supervisor is not ours to stop, and a bare provider
	// is stopped through its own pid. Decide before anything is stopped: the
	// proof (supervisor lock, process ancestry) is gone once it has stopped.
	// When the owner can't be told, neither path is safe: refuse.
	owner := providerOwnedByServiceFn(p)
	if owner.State == serviceOwnershipUnknown {
		return ownershipUnknownError("uninstall", p, owner)
	}
	serviceOwned := owner.owned()
	// Uninstall removes the binary and the state dir; another live provider
	// that uses either would break, and its socket would go with the state.
	// The guard cannot prove safety from a list it could not read: fail closed.
	running, err := runningProviderProcessesFn()
	if err != nil {
		return fmt.Errorf("uninstall %s: refused: could not list running provider processes to check that no other provider uses the same binary or state dir: %v. Nothing was changed. Check the process list, then run \"urnet-tools uninstall\" again", providerLabel(p), err)
	}
	if other, ok := colocatedLiveProvider(p, owner, running); ok {
		return fmt.Errorf("uninstall %s: refused: another running provider (pid %d, binary %s, state dir %s) uses the same binary or state dir, and removing them would break it. Nothing was changed. Stop that provider first, then run \"urnet-tools uninstall\" again", providerLabel(p), other.PID, other.Binary, other.StateDir)
	}
	if serviceOwned {
		if err := stopOwnedProviderService(p, owner, "uninstall", false); err != nil {
			return fmt.Errorf("uninstall %s: could not stop the provider service: %w. Nothing was removed", providerLabel(p), err)
		}
	} else if err := stopBareProviderFn(p); err != nil {
		return fmt.Errorf("uninstall %s: could not stop the provider: %w", providerLabel(p), err)
	}
	// systemd only exists on Linux. Windows has no unit (p.Unit is empty
	// there today), and the guard keeps a stray value from reaching systemctl.
	if p.Unit != "" && runtime.GOOS != "windows" {
		if usesSystemRequests(p.Unit) {
			if err := requestSystemService("uninstall"); err != nil {
				return fmt.Errorf("uninstall aborted: %w\nnothing was removed", err)
			}
			fmt.Printf("lingering stays on for %s, other services may use it. To turn it off: sudo loginctl disable-linger %s\n", p.User, p.User)
		} else if isUserUnit(p.Unit) && p.User != "" {
			args := append(systemctlUserArgs(p.User), "disable", "--now", p.Unit)
			if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
				return fmt.Errorf("uninstall: could not disable %s: %w (%s)", p.Unit, err, strings.TrimSpace(string(out)))
			}
		} else {
			if out, err := exec.Command("systemctl", "disable", "--now", p.Unit).CombinedOutput(); err != nil {
				return fmt.Errorf("uninstall: could not disable %s: %w (%s)", p.Unit, err, strings.TrimSpace(string(out)))
			}
		}
	}
	// Clean up platform lifecycle artifacts: on Unix the auto-update timer,
	// on Windows the scheduled tasks (heavyweight review S7).
	if err := cleanupLifecycleFn(p); err != nil {
		return fmt.Errorf("uninstall %s: service cleanup failed: %w. The binary and state were not removed, but the provider may be stopped and its start at boot turned off. Fix the cause and run \"urnet-tools uninstall\" again", providerLabel(p), err)
	}
	// Unix service cleanup can return while the provider is still draining.
	// A standalone process has no supervisor to stop it at all.
	if runtime.GOOS != "windows" && (uninstallPIDAlive(p.PID) || controlSocketReachable(p)) {
		return fmt.Errorf("uninstall: %s may still be running, binary and state preserved. Stop it and retry", providerLabel(p))
	}
	if serviceOwned {
		removeProviderServiceFilesFn()
	}
	removeRootSystemService(p)
	// Only remove paths that look like real install paths — never "/" or
	// a bare relative path.
	// Both guards clean the path so "/" and "/./" are caught identically.
	// Removal errors are REPORTED, not hidden.
	removedAny := false
	hadErrors := false
	if safeRemoveTarget(p.Binary) {
		if err := removeBinary(p.Binary); err != nil {
			fmt.Fprintf(os.Stderr, "uninstall: warning: could not remove binary %s: %v\n", p.Binary, err)
			hadErrors = true
		} else {
			removedAny = true
		}
	}
	if safeRemoveTarget(p.StateDir) {
		if err := removeState(p.StateDir); err != nil {
			fmt.Fprintf(os.Stderr, "uninstall: warning: could not remove state dir %s: %v\n", p.StateDir, err)
			hadErrors = true
		} else {
			removedAny = true
		}
	}
	if hadErrors {
		return fmt.Errorf("uninstall %s: partial — some paths could not be removed (see warnings)", providerLabel(p))
	}
	if removedAny {
		removeInstallLeftovers(p)
		fmt.Printf("Uninstalled %s (binary removed, unit disabled)\n", providerLabel(p))
	} else {
		fmt.Printf("Uninstall %s: nothing removable found (unit disabled if present)\n", providerLabel(p))
	}
	return nil
}

// safeRemoveTarget reports whether a path is safe to remove. It refuses:
//   - empty / relative paths
//   - the filesystem root
//   - well-known top-level system dirs (/home, /etc, /usr, /var, /opt,
//     /root, /srv) that would be catastrophic to RemoveAll
//
// What it does NOT check: the path's basename or parent structure. A
// p.StateDir from --state-dir=<path> argv (parsed in discover_unix.go)
// or a process with HOME=/ is NOT separately validated here — the
// caller is responsible for not feeding such paths in.
func safeRemoveTarget(path string) bool {
	if path == "" {
		return false
	}
	cleaned := filepath.Clean(path)
	if cleaned == "" || cleaned == "." {
		return false
	}
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(cleaned)
		if vol != "" && (len(cleaned) == len(vol)+1 || cleaned == vol) {
			return false
		}
		if cleaned == `\\\\` || cleaned == "//" {
			return false
		}
		if !filepath.IsAbs(cleaned) {
			return false
		}
		return true
	}
	// Unix: require absolute, not root, and not a top-level system dir.
	if !strings.HasPrefix(cleaned, "/") || cleaned == "/" {
		return false
	}
	// Refuse well-known system root paths. These are the only paths that
	// would be catastrophic to RemoveAll — the rest require at least the
	// user to have been able to write a file there in the first place.
	switch cleaned {
	case "/", "/home", "/etc", "/usr", "/var", "/opt", "/root", "/srv":
		return false
	}
	return true
}

// cmdReinstall delegates to the legacy installer script for a full
// reinstall of the targeted provider (the installer handles the complete
// flow; the Go tool resolves which provider/user to target).
func cmdReinstall(args []string, force, dryRun bool) error {
	// H2 fix: use guardLifecycleArgs to reject leftover positionals.
	t, err := guardLifecycleArgs("reinstall", args)
	if err != nil {
		return err
	}
	p, err := selectTarget(lifecycleCandidates(t), t)
	if err != nil {
		return err
	}
	if err := guardSystemdProvider(p); err != nil {
		return err
	}
	ok, err := confirmGate("reinstall (rerun installer) for "+providerLabel(p), p, force, dryRun)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	// Reinstall to the current release by reusing the already-hardened
	// download + verify + atomic-install + restart path (updateProvider).
	// This replaces the old behavior that recursively exec'd
	// "urnet-tools reinstall" (the tool exec'ing itself), which never
	// actually reinstalled anything and failed with a misleading stdin
	// error in non-interactive mode. A current-Go-tool "reinstall" is
	// exactly "re-fetch the provider binary at its canonical path, ensure
	// the unit, restart" — the same verified flow `update` already uses.
	// If dryRun, resolve the release (read-only) and report the plan.
	release, err := latestRelease()
	if err != nil {
		return err
	}
	cfg := updateConfig{Tag: release.Tag, Digest: release.ProviderDigest, AssetURL: release.URL}
	if dryRun {
		fmt.Printf("[dry-run] would reinstall %s from %s (digest %s)\n",
			providerLabel(p), cfg.Tag, cfg.Digest)
		return nil
	}
	stageDir, err := newStageDir()
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)
	cfg.StageDir = stageDir
	// Resolve tool asset for staged-restart escalation (best effort).
	if toolAsset, terr := runningToolAssetName(); terr == nil {
		cfg.ToolAsset = toolAsset
		cfg.ToolDigest = digestForAsset(release.Assets, cfg.ToolAsset)
	}
	return updateProviderWithRestart(p, cfg, stageToolForEscalation(cfg))
}

// cmdInstallService writes the platform service definition and enables it.
//
// It exists for the two init systems whose service scripts this package also
// removes on uninstall and drives on start/stop/restart: OpenRC and FreeBSD
// rc.d. Before it, the tool could control a service it had no way to create,
// and lifecycle_freebsd.go told the operator to run `urnet-tools
// install-service`, a command that was not registered. The installers still
// write the same scripts; this is the tool-side path for a reinstall, a repair,
// or a host whose service script was removed.
//
// It never installs the provider binary. The script points at an existing
// binary; run the installer first.
func cmdInstallService(args []string, _ bool, dryRun bool) error {
	user, binary, err := parseInstallServiceArgs(args)
	if err != nil {
		return err
	}
	if user == "" {
		// Under sudo the invoking account is the one that should own the
		// service; $USER there is root, which would be refused below.
		user = os.Getenv("SUDO_USER")
	}
	if user == "" {
		user = currentUserName()
	}
	if user == "" || user == "root" {
		return fmt.Errorf("install-service needs a non-root service user: pass --user <account> (the internet-facing relay must not run as root)")
	}
	if binary == "" {
		binary = defaultServiceBinary(runtime.GOOS)
	}
	switch runtime.GOOS {
	case "freebsd":
		return installServiceFreeBSD(binary, user, dryRun)
	case "linux":
		if !openrcActive() {
			return fmt.Errorf("install-service: this host runs systemd, so there is no init script to write; systemd units are installed by scripts/Provider_Install_Linux.sh")
		}
		home := homeForUser(user)
		if home == "" {
			return fmt.Errorf("user %s has no home directory: the provider state dir lives there, so the service would fail at every start", user)
		}
		return openrcInstallService(binary, user, home, dryRun)
	}
	return fmt.Errorf("install-service is only for OpenRC (Linux) and rc.d (FreeBSD); on %s use the platform installer script", runtime.GOOS)
}

// parseInstallServiceArgs parses the two flags install-service owns. It is
// deliberately strict: a typo such as --usr would otherwise install a service
// for the default account, which is exactly the silent wrong target the rest
// of the lifecycle commands refuse.
func parseInstallServiceArgs(args []string) (user, binary string, err error) {
	set := func(flag, val string) error {
		if val == "" {
			return fmt.Errorf("%s requires a non-empty value", flag)
		}
		if flag == "--user" {
			user = val
		} else {
			binary = val
		}
		return nil
	}
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--user" || a == "--binary":
			if i+1 >= len(args) {
				return "", "", fmt.Errorf("%s requires a value", a)
			}
			if err := set(a, args[i+1]); err != nil {
				return "", "", err
			}
			i++
		case strings.HasPrefix(a, "--user="):
			if err := set("--user", strings.TrimPrefix(a, "--user=")); err != nil {
				return "", "", err
			}
		case strings.HasPrefix(a, "--binary="):
			if err := set("--binary", strings.TrimPrefix(a, "--binary=")); err != nil {
				return "", "", err
			}
		default:
			return "", "", fmt.Errorf("install-service: unexpected argument %q (accepted: --user <account>, --binary <path>)", a)
		}
	}
	return user, binary, nil
}

// writeTimerUnitAtomic writes a timer unit file via temp+rename so a crash
// never leaves a half-written unit. Platform-neutral (pure file I/O), shared
// by the platform lifecycle implementations and the cross-platform tests.
func writeTimerUnitAtomic(path string, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// M7 fix: unpredictable temp name + fsync for crash safety.
	return writeFileAtomic(path, []byte(content), 0o644)
}
