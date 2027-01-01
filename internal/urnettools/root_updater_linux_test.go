//go:build linux

package urnettools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// useSystemUnitDir gives the test its own system unit directory. Root owns it,
// like /etc/systemd/system.
func useSystemUnitDir(t *testing.T, base string) string {
	t.Helper()
	old := systemUnitDir
	systemUnitDir = filepath.Join(base, "units")
	t.Cleanup(func() { systemUnitDir = old })
	// the parent of root's tool directory in useTestToolDirs
	if err := os.Mkdir(filepath.Join(base, "local"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(systemUnitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return systemUnitDir
}

// accountTool is a urnet-tools in a home that testUID owns.
func accountTool(t *testing.T, base string) string {
	t.Helper()
	bin := filepath.Join(base, "home", "bin")
	tool := filepath.Join(bin, "urnet-tools")
	writeTestFile(t, tool, "#!/bin/sh\n", 0o755)
	chownAll(t, testUID, filepath.Dir(bin), bin, tool)
	return tool
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSystemUpdaterStopsStartingTheAccountTool(t *testing.T) {
	base := needRealRoot(t)
	units := useSystemUnitDir(t, base)
	useTestToolDirs(t, base)
	tool := accountTool(t, base)
	path := filepath.Join(units, "urnetwork-update.service")
	writeTestFile(t, path, "[Service]\nType=oneshot\nEnvironment=KEEP=1\nExecStart=-\""+tool+"\" update -y --unit \"urnetwork.service\"\n", 0o644)
	p := Provider{Unit: "urnetwork.service", User: "1000"}
	if err := ensureUpdaterService(path, "urnetwork-update.service", p); err != nil {
		t.Fatal(err)
	}
	got := readFileString(t, path)
	_, program, _ := splitExecStart(strings.TrimPrefix(strings.Split(got, "\n")[3], "ExecStart="))
	if !rootOnlyProgram(program) || !strings.Contains(got, "ExecStart=-\"") || !strings.Contains(got, " update -y --unit \"urnetwork.service\"") {
		t.Errorf("root's updater starts the account's file:\n%s", got)
	}
	if !strings.Contains(got, "Environment=KEEP=1") {
		t.Errorf("the other lines of the unit are lost:\n%s", got)
	}
}

// Root runs the tool from the account's home, so it keeps a copy of its own.
func TestSystemUpdaterToolFromAnAccountHomeIsCopied(t *testing.T) {
	base := needRealRoot(t)
	useSystemUnitDir(t, base)
	_, rootDir := useTestToolDirs(t, base)
	tool := accountTool(t, base)
	got, err := systemUpdaterTool(tool)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(rootDir, "urnet-tools"); got != want || !rootOnlyProgram(got) {
		t.Errorf("got %s, want root's copy %s", got, want)
	}
}

func TestSystemUpdaterLeavesSafeUnitsAlone(t *testing.T) {
	base := needRealRoot(t)
	units := useSystemUnitDir(t, base)
	useTestToolDirs(t, base)
	tool := accountTool(t, base)
	rootTool := filepath.Join(base, "opt", "urnet-tools")
	writeTestFile(t, rootTool, "#!/bin/sh\n", 0o755)
	for name, unit := range map[string]string{
		"root's tool":          "[Service]\nExecStart=" + rootTool + " update -y\n",
		"the account's unit":   "[Service]\nUser=1000\nExecStart=" + tool + " update -y\n",
		"a searched-path name": "[Service]\nExecStart=urnet-tools update -y\n",
	} {
		path := filepath.Join(units, "urnetwork-update.service")
		writeTestFile(t, path, unit, 0o644)
		if err := ensureUpdaterService(path, "urnetwork-update.service", Provider{Unit: "urnetwork.service", User: "1000"}); err != nil {
			t.Fatal(name, err)
		}
		if got := readFileString(t, path); got != unit {
			t.Errorf("%s was rewritten:\n%s", name, got)
		}
	}
}

func TestSystemUpdaterToolIsRootsOwn(t *testing.T) {
	base := needRealRoot(t)
	useSystemUnitDir(t, base)
	useTestToolDirs(t, base)
	tool := accountTool(t, base)
	rootTool := filepath.Join(base, "opt", "urnet-tools")
	writeTestFile(t, rootTool, "#!/bin/sh\n", 0o755)
	if !rootOnlyProgram(rootTool) {
		t.Error("root's file is refused")
	}
	link := filepath.Join(base, "opt", "link")
	if err := os.Symlink(tool, link); err != nil {
		t.Fatal(err)
	}
	writable := filepath.Join(base, "opt", "writable")
	writeTestFile(t, writable, "x", 0o757)
	owned := filepath.Join(base, "opt", "owned")
	writeTestFile(t, owned, "x", 0o755)
	chownAll(t, testUID, owned)
	for _, path := range []string{tool, link, writable, owned, filepath.Join(base, "opt", "missing")} {
		if rootOnlyProgram(path) {
			t.Errorf("%s is accepted as a program for root's timer", path)
		}
	}
}

// Hosts with an old unit are repaired by update, without auto-update.
func TestUpdateRepairsTheSystemUpdater(t *testing.T) {
	base := needRealRoot(t)
	units := useSystemUnitDir(t, base)
	useTestToolDirs(t, base)
	tool := accountTool(t, base)
	old := "[Service]\nExecStart=\"" + tool + "\" update -y\n"
	for _, name := range []string{"urnetwork-update.service", "myprov-update.service"} {
		writeTestFile(t, filepath.Join(units, name), old, 0o644)
	}
	reloads := 0
	oldReload := systemDaemonReload
	systemDaemonReload = func(context.Context) error { reloads++; return nil }
	t.Cleanup(func() { systemDaemonReload = oldReload })
	repairSystemUpdaters([]Provider{{Unit: "myprov.service", User: "1000"}})
	for _, name := range []string{"urnetwork-update.service", "myprov-update.service"} {
		if got := readFileString(t, filepath.Join(units, name)); strings.Contains(got, tool) {
			t.Errorf("%s still starts the account's file:\n%s", name, got)
		}
	}
	if reloads != 1 {
		t.Errorf("daemon-reload ran %d times", reloads)
	}
}

func TestExecStartProgram(t *testing.T) {
	for _, tc := range []struct{ value, prefix, program, rest string }{
		{`/a/urnet-tools update -y`, "", "/a/urnet-tools", " update -y"},
		{`-"/a b/urnet-tools" update -y`, "-", "/a b/urnet-tools", " update -y"},
		{`"/a%%b$$c/urnet-tools" update -y`, "", "/a%b$c/urnet-tools", " update -y"},
		{`'/a b/urnet-tools' update -y`, "", "/a b/urnet-tools", " update -y"},
		{`+!/a/urnet-tools`, "+!", "/a/urnet-tools", ""},
	} {
		prefix, program, rest := splitExecStart(tc.value)
		if prefix != tc.prefix || program != tc.program || rest != tc.rest {
			t.Errorf("%q: got %q %q %q", tc.value, prefix, program, rest)
		}
	}
}

// The old timer runs `update -y`, so that run has to do the repair, also when
// it then finds nothing to update.
func TestCmdUpdateRepairsTheSystemUpdater(t *testing.T) {
	base := needRealRoot(t)
	units := useSystemUnitDir(t, base)
	useTestToolDirs(t, base)
	tool := accountTool(t, base)
	path := filepath.Join(units, "urnetwork-update.service")
	writeTestFile(t, path, "[Service]\nExecStart="+tool+" update -y\n", 0o644)
	oldDiscover, oldReload := updateDiscoverFn, systemDaemonReload
	updateDiscoverFn = func() []Provider { return nil }
	systemDaemonReload = func(context.Context) error { return nil }
	t.Cleanup(func() { updateDiscoverFn, systemDaemonReload = oldDiscover, oldReload })
	for _, dryRun := range []bool{true, false} {
		if err := cmdUpdate([]string{"--all"}, true, dryRun); err == nil {
			t.Fatal("expected: no providers found")
		}
		if got := readFileString(t, path); strings.Contains(got, tool) != dryRun {
			t.Errorf("dry run %v:\n%s", dryRun, got)
		}
	}
}
