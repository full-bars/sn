//go:build linux

package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// openrcInstallService is the Go side of install_openrc_units: write
// /etc/init.d/<service> and add it to the default runlevel. The installer does
// not START the service (authentication has to happen first), so neither does
// this, and the caller is told the next command.
func TestOpenRCInstallServiceWritesScriptAndEnables(t *testing.T) {
	newOpenRCTestRig(t, true, false) // no cron here: keeps the hourly job off the host
	scriptPath := filepath.Join(t.TempDir(), "urnetwork")
	var calls [][]string
	openrcInitScriptPath = scriptPath
	openrcRunFn = func(args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		return nil
	}

	binary := "/usr/local/lib/urnetwork-provider/bin/urnetwork"
	if err := openrcInstallService(binary, "urnet", "/home/urnet", false); err != nil {
		t.Fatalf("openrcInstallService: %v", err)
	}

	data, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("init script was not written: %v", err)
	}
	script := string(data)
	for _, want := range []string{
		"#!/sbin/openrc-run",
		`command="` + binary + `"`,
		`command_user="urnet"`,
		`supervisor="supervise-daemon"`,
		"export URNETWORK_INIT=openrc",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("installed init script lacks %q", want)
		}
	}
	fi, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	// OpenRC only runs an executable init script; 0644 is ignored with no
	// diagnostic beyond "service not found".
	if fi.Mode().Perm()&0o111 == 0 {
		t.Errorf("installed init script mode %v is not executable", fi.Mode().Perm())
	}
	if len(calls) != 1 {
		t.Fatalf("ran %d commands, want 1: %v", len(calls), calls)
	}
	if got := strings.Join(calls[0], " "); !strings.HasSuffix(got, "rc-update add urnetwork default") {
		t.Errorf("enable command = %q, want rc-update add urnetwork default", got)
	}
}

func TestOpenRCInstallServiceRefusesRootUser(t *testing.T) {
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "urnetwork")
	oldPath, oldRun := openrcInitScriptPath, openrcRunFn
	t.Cleanup(func() {
		openrcInitScriptPath = oldPath
		openrcRunFn = oldRun
	})
	openrcInitScriptPath = scriptPath
	openrcRunFn = func(args ...string) error {
		t.Fatalf("a refused install ran %v", args)
		return nil
	}
	for _, user := range []string{"root", ""} {
		err := openrcInstallService("/usr/bin/urnetwork", user, "/root", false)
		if err == nil {
			t.Fatalf("openrcInstallService accepted service user %q", user)
		}
		if !strings.Contains(err.Error(), "root") {
			t.Errorf("error for user %q does not explain the refusal: %v", user, err)
		}
		if _, statErr := os.Stat(scriptPath); !os.IsNotExist(statErr) {
			t.Errorf("a refused install still wrote the init script (user %q)", user)
		}
	}
}

func TestOpenRCInstallServiceDryRunChangesNothing(t *testing.T) {
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "urnetwork")
	oldPath, oldRun := openrcInitScriptPath, openrcRunFn
	t.Cleanup(func() {
		openrcInitScriptPath = oldPath
		openrcRunFn = oldRun
	})
	openrcInitScriptPath = scriptPath
	openrcRunFn = func(args ...string) error {
		t.Fatalf("dry-run ran %v", args)
		return nil
	}
	if err := openrcInstallService("/usr/bin/urnetwork", "urnet", "/home/urnet", true); err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if _, statErr := os.Stat(scriptPath); !os.IsNotExist(statErr) {
		t.Error("dry-run wrote the init script")
	}
}

// TestOpenRCInstallServiceAddsTheHourlyRevive: a unit written by the tool
// gets the same hourly job as one written by the installer.
func TestOpenRCInstallServiceAddsTheHourlyRevive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		busybox bool
		cron    string
	}{
		{"busybox crond", true, "crond"},
		{"cronie with cron.hourly", false, "cronie"},
		{"no cron service", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newOpenRCTestRig(t, true, false)
			if tc.cron != "" {
				writeOpenRCTestFile(t, filepath.Join(openrcInitDir, tc.cron))
			}
			if tc.busybox {
				if err := os.MkdirAll(filepath.Join(openrcPeriodicBaseDir, "hourly"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(openrcCrontabPath, []byte("0 * * * * run-parts /etc/periodic/hourly\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.MkdirAll(openrcCronHourlyDir, 0o755); err != nil {
				t.Fatal(err)
			}

			if err := openrcInstallService("/bin/true", "urnet", "/home/urnet", false); err != nil {
				t.Fatal(err)
			}

			var got []string
			for _, argv := range rig.argv {
				got = append(got, strings.Join(argv, " "))
			}
			want := []string{"rc-update add urnetwork default"}
			if tc.cron != "" {
				want = append(want, "rc-update add "+tc.cron+" default", "rc-service "+tc.cron+" status")
			}
			if strings.Join(got, "; ") != strings.Join(want, "; ") {
				t.Fatalf("ran %q, want %q", got, want)
			}
			path := openrcReviveScheduled()
			if (path != "") != (tc.cron != "") {
				t.Fatalf("job path = %q for cron %q", path, tc.cron)
			}
			if path == "" {
				return
			}
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != renderOpenRCReviveScript() {
				t.Errorf("job content differs from the renderer:\n%s", b)
			}
		})
	}
}

// TestOpenRCReviveTargetIgnoresCommentedCrontab: a commented-out
// periodic/hourly entry in /etc/crontabs/root must not match busybox crond.
func TestOpenRCReviveTargetIgnoresCommentedCrontab(t *testing.T) {
	newOpenRCTestRig(t, true, false)
	writeOpenRCTestFile(t, filepath.Join(openrcInitDir, "crond"))
	if err := os.MkdirAll(filepath.Join(openrcPeriodicBaseDir, "hourly"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(openrcCrontabPath, []byte("# 0 * * * * run-parts /etc/periodic/hourly\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if path, cron, ok := openrcReviveTarget(); ok {
		t.Fatalf("commented crontab matched path=%q cron=%q", path, cron)
	}
}
