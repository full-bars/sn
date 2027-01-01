//go:build linux

package urnettools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A system update timer runs its service as root. An older release named the
// urnet-tools in the account's home there, and the account can replace that
// file. Root's timer therefore only starts a program that only root can change.

var systemDaemonReload = func(ctx context.Context) error {
	return exec.CommandContext(ctx, "systemctl", "daemon-reload").Run()
}

// rootOnlyProgram reports whether only root can change what path runs: the
// directories on the way, before and after links, and the file itself.
func rootOnlyProgram(path string) bool {
	if !filepath.IsAbs(path) || !rootControlsDir(filepath.Dir(path), nil) {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || !rootControlsDir(filepath.Dir(real), nil) {
		return false
	}
	fi, err := os.Stat(real)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	mode := fi.Mode().Perm()
	return ok && st.Uid == 0 && mode&0o002 == 0 && (mode&0o020 == 0 || st.Gid == 0)
}

// systemUpdaterTool returns the urnet-tools root's timer may start: self when
// only root can change it, else root's own copy.
func systemUpdaterTool(self string) (string, error) {
	if rootOnlyProgram(self) {
		return self, nil
	}
	tool := filepath.Join(rootToolDir, "urnet-tools")
	if rootOnlyProgram(tool) {
		return tool, nil
	}
	err := fmt.Errorf("run it as root")
	if os.Geteuid() == 0 {
		// Root is running this program already, so the copy adds no trust.
		err = copyRootTool()
	}
	if err == nil && rootOnlyProgram(tool) {
		return tool, nil
	}
	return "", fmt.Errorf("root's update timer only starts a program that only root can change. %s is not one, and root has no copy at %s: %v", self, tool, err)
}

// copyRootTool puts the running program in rootToolDir. It writes no launchers.
func copyRootTool() error {
	image, err := os.Open("/proc/self/exe")
	if err != nil {
		return err
	}
	defer image.Close()
	for _, dir := range []string{filepath.Dir(rootToolDir), rootToolDir} {
		if err := makeRootOnlyDir(dir, nil); err != nil {
			return err
		}
	}
	return installToolCopy(image, filepath.Join(rootToolDir, "urnet-tools"))
}

// splitExecStart splits an ExecStart value into its systemd prefixes, the
// program and the untouched rest.
func splitExecStart(value string) (prefix, program, rest string) {
	value = strings.TrimLeft(value, " \t")
	n := len(value) - len(strings.TrimLeft(value, "-@:+!|"))
	prefix, value = value[:n], value[n:]
	if value != "" && (value[0] == '"' || value[0] == '\'') {
		for i := 1; i < len(value); i++ {
			if value[i] == '\\' && value[0] == '"' {
				i++
				continue
			}
			if value[i] != value[0] {
				continue
			}
			program, rest = value[1:i], value[i+1:]
			if unquoted, err := strconv.Unquote(value[:i+1]); value[0] == '"' && err == nil {
				program = unquoted
			}
			break
		}
	} else if i := strings.IndexAny(value, " \t"); i >= 0 {
		program, rest = value[:i], value[i:]
	} else {
		program = value
	}
	program = strings.ReplaceAll(strings.ReplaceAll(program, "%%", "%"), "$$", "$")
	return prefix, program, rest
}

// updaterRunsAsRoot reports whether a system service has no other User=.
func updaterRunsAsRoot(service string) bool {
	user := ""
	for _, line := range strings.Split(service, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "User="); ok {
			user = strings.TrimSpace(value)
		}
	}
	return user == "" || user == "root" || user == "0"
}

// repointUpdater replaces every update program that an account can change with
// tool. It reports whether there was one. An empty tool only asks.
func repointUpdater(service, tool string) (string, bool) {
	if !updaterRunsAsRoot(service) {
		return service, false
	}
	lines := strings.Split(service, "\n")
	found := false
	for i, line := range lines {
		value, ok := strings.CutPrefix(line, "ExecStart=")
		if !ok || !strings.Contains(line, " update -y") {
			continue
		}
		prefix, program, rest := splitExecStart(value)
		// a bare name is looked up in directories only root writes
		if !strings.Contains(program, "/") || rootOnlyProgram(program) {
			continue
		}
		found = true
		lines[i] = "ExecStart=" + prefix + systemdExecArg(tool) + rest
	}
	return strings.Join(lines, "\n"), found
}

// repairSystemUpdaters rewrites the system update services that an older
// release left pointing into an account's home. Every root update calls it.
func repairSystemUpdaters(providers []Provider) {
	if os.Geteuid() != 0 {
		return
	}
	names := []string{"urnetwork-update.service"}
	for _, p := range providers {
		name := strings.TrimSuffix(p.Unit, ".service") + "-update.service"
		if p.Unit != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	changed := false
	for _, name := range names {
		path := filepath.Join(systemUnitDir, name)
		data, err := os.ReadFile(path)
		if err != nil || !updaterServiceUpdates(string(data)) {
			continue
		}
		if _, unsafe := repointUpdater(string(data), ""); !unsafe {
			continue
		}
		if err := ensureUpdaterService(path, name, Provider{}); err != nil {
			fmt.Fprintf(os.Stderr, "warning: %s starts a program as root that an account can change. Disable its timer or fix ExecStart: %v\n", path, err)
			continue
		}
		fmt.Printf("%s now starts a urnet-tools that only root can change\n", name)
		changed = true
	}
	if !changed {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := systemDaemonReload(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "warning: systemctl daemon-reload: %v\n", err)
	}
}
