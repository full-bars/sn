package miner

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func seedRawProxyConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(withTempHome(t), "proxy")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func requireBytes(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s was changed to %q, want %q", path, got, want)
	}
}

// A damaged list must survive every command that would rewrite it. Before, the
// failed read counted as an empty list and the save replaced the file.
func TestDamagedProxyConfigIsNeverOverwritten(t *testing.T) {
	for _, damaged := range []string{
		"{",
		"",
		`{"servers":{"192.0.2.9:1080:alice:canarypass": 5}}`,
	} {
		for _, args := range [][]string{
			{"proxy", "add", "192.0.2.1:1080", "-f"},
			{"proxy", "remove", "192.0.2.1:1080"},
			{"proxy", "remove", "--all"},
			{"proxy", "remove", "--match=example", "--yes"},
			{"proxy", "auth", "add", "lab", "bob", "pw", "-f"},
			{"proxy", "auth", "remove", "lab"},
		} {
			t.Run(damaged+"/"+strings.Join(args, " "), func(t *testing.T) {
				path := seedRawProxyConfig(t, damaged)
				opts := parseArgsForTest(t, args)
				var err error
				switch {
				case args[1] == "auth" && args[2] == "add":
					err = proxyAuthAdd(opts)
				case args[1] == "auth":
					err = proxyAuthRemove(opts)
				case args[1] == "add":
					err = proxyAdd(opts)
				default:
					err = proxyRemove(opts)
				}
				if err == nil {
					t.Fatal("the command reported success")
				}
				if !strings.Contains(err.Error(), path) {
					t.Fatalf("the error does not name the file: %v", err)
				}
				if strings.Contains(err.Error(), "canarypass") {
					t.Fatalf("the error quotes a credential: %v", err)
				}
				requireBytes(t, path, damaged)
			})
		}
	}
}

func TestUnreadableProxyConfigIsNotAnEmptyOne(t *testing.T) {
	path := filepath.Join(withTempHome(t), "proxy")
	// a directory fails the read for every user, root included
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadProxyConfig(); err == nil {
		t.Fatal("an unreadable config was read as empty")
	}
}

func TestMissingProxyConfigIsEmpty(t *testing.T) {
	withTempHome(t)
	if cfg, err := loadProxyConfig(); err != nil || len(cfg.Servers) != 0 {
		t.Fatalf("cfg=%v err=%v", cfg, err)
	}
	if err := proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "192.0.2.1:1080"})); err != nil {
		t.Fatal(err)
	}
	if _, ok := readProxyConfig().Servers["192.0.2.1:1080"]; !ok {
		t.Fatal("the first add on a new host was not stored")
	}
}

// A hot reload compares the list with the running proxies. An unknown list must
// be an error there, or the reload stops every running proxy.
func TestDamagedProxyConfigIsNotAnEmptyDesiredSet(t *testing.T) {
	path := seedRawProxyConfig(t, "{")
	if err := writeProxyState(&ProxyState{Proxies: map[string]ProxyEntry{}}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := newProxyManager(defaultProxyManagerConfig()).desiredForReload(); err == nil {
		t.Fatal("the reload would act on zero proxies")
	}
	if _, err := currentDesiredProxyAddresses(); err == nil {
		t.Fatal("addresses: want an error")
	}
	if _, err := currentDesiredProxyIdentities(); err == nil {
		t.Fatal("identities: want an error")
	}
	if _, trusted := paidDesiredSet(&ProxyState{}); trusted {
		t.Fatal("the grader trusts an unreadable list")
	}
	if _, trusted := udpPaidDesiredSet(&ProxyState{}); trusted {
		t.Fatal("the UDP sweep trusts an unreadable list")
	}
	// status and the mirror read it too, and must neither crash nor write
	if settings := readProxySettings(); len(settings) != 0 {
		t.Fatalf("settings = %v", settings)
	}
	newProxyManager(defaultProxyManagerConfig()).mirrorLegacyProxyConfig()
	requireBytes(t, path, "{")
}

func TestNullProxyAuthIsRefusedAndRepairable(t *testing.T) {
	const content = `{"auths":{"lab":null},"servers":{"192.0.2.7:1080":""}}`
	path := seedRawProxyConfig(t, content)

	err := proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "lab@192.0.2.1:1080"}))
	if err == nil || !strings.Contains(err.Error(), `"lab"`) || !strings.Contains(err.Error(), "proxy auth remove") {
		t.Fatalf("err = %v, want the key and the repair command", err)
	}
	requireBytes(t, path, content)

	// the healthy proxy keeps running
	if settings, err := loadProxySettingsLegacy(); err != nil || len(settings) != 1 {
		t.Fatalf("settings=%v err=%v", settings, err)
	}

	// a running miner and a removal meet the null entry too
	if settings := proxySettingsOf(&ProxyConfig{Auths: map[string]*ProxyAuth{"lab": nil}, Servers: map[string]string{"192.0.2.8:1080": "lab"}}); len(settings) != 1 {
		t.Fatalf("settings = %v", settings)
	}
	if err := proxyRemove(parseArgsForTest(t, []string{"proxy", "remove", "lab@192.0.2.8:1080"})); err != nil {
		t.Fatal(err)
	}

	// the command the message names repairs the entry
	if err := proxyAuthAdd(parseArgsForTest(t, []string{"proxy", "auth", "add", "lab", "alice", "pw", "-f"})); err != nil {
		t.Fatal(err)
	}
	if auth := readProxyConfig().Auths["lab"]; auth == nil || auth.User != "alice" || auth.Password != "pw" {
		t.Fatalf("lab = %+v, want the given credentials", auth)
	}
	if err := proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "lab@192.0.2.1:1080"})); err != nil {
		t.Fatal(err)
	}
	if err := proxyAuthRemove(parseArgsForTest(t, []string{"proxy", "auth", "remove", "lab"})); err != nil {
		t.Fatal(err)
	}
	if auths := readProxyConfig().Auths; len(auths) != 0 {
		t.Fatalf("auths = %v, want none", auths)
	}
}

func TestNullProxyAuthErrorHidesAKeyThatLooksLikeALogin(t *testing.T) {
	err := checkProxyAuths(&ProxyConfig{Auths: map[string]*ProxyAuth{"alice:canarypass": nil}})
	if err == nil || strings.Contains(err.Error(), "canarypass") {
		t.Fatalf("err = %v", err)
	}
}

func TestProxyAddUnreadableFileChangesNothing(t *testing.T) {
	const content = `{"auths":null,"servers":{"192.0.2.7:1080":""}}`
	path := seedRawProxyConfig(t, content)
	missing := filepath.Join(t.TempDir(), "absent")
	err := proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "192.0.2.1:1080", "--proxy_file=" + missing}))
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), missing) {
		t.Fatalf("err = %v, want the missing path", err)
	}
	requireBytes(t, path, content)
}

// failSaves makes every atomic write fail as a full disk does.
func failSaves(t *testing.T) {
	t.Helper()
	sync := atomicFileSync
	atomicFileSync = func(*os.File) error { return syscall.ENOSPC }
	t.Cleanup(func() { atomicFileSync = sync })
}

func TestProxyAddAnnouncesOnlyAfterTheSave(t *testing.T) {
	const content = `{"auths":null,"servers":{"192.0.2.7:1080":""}}`
	path := seedRawProxyConfig(t, content)
	failSaves(t)

	var err error
	out := captureStdout(t, func() {
		err = proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "192.0.2.1:1080"}))
	})
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("err = %v, want the write error", err)
	}
	if strings.Contains(out, "added server") {
		t.Fatalf("a failed save printed %q", out)
	}
	requireBytes(t, path, content)
}

func TestProxyAddFileBackedAnnouncesOnlyAfterTheWrite(t *testing.T) {
	withTempHome(t)
	const content = "192.0.2.7:1080:u:p\n"
	source := filepath.Join(t.TempDir(), "proxies.txt")
	if err := os.WriteFile(source, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeProxyState(&ProxyState{Source: source, Proxies: map[string]ProxyEntry{}}); err != nil {
		t.Fatal(err)
	}
	failSaves(t)

	var err error
	out := captureStdout(t, func() {
		err = proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "192.0.2.1:1080:u:p"}))
	})
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("err = %v, want the write error", err)
	}
	if strings.Contains(out, "added server") {
		t.Fatalf("a failed write printed %q", out)
	}
	requireBytes(t, source, content)
}

// The whole command with stderr on a pipe, where a panic prints its stack:
// exit 1, one message, nothing written.
func TestCommandsExitCleanlyOnBadInput(t *testing.T) {
	for _, tc := range []struct {
		name, config, want string
		args, env          []string
	}{
		{"missing file", "", "/absent/list", []string{"proxy", "add", "--proxy_file=/absent/list"}, nil},
		{"damaged config", "{", "is damaged", []string{"proxy", "add", "192.0.2.1:1080"}, nil},
		{"damaged config preview", "{", "is damaged", []string{"proxy", "remove", "--match=example", "--preview"}, nil},
		{"null auth", `{"auths":{"lab":null},"servers":{}}`, "has no credentials", []string{"proxy", "add", "lab@192.0.2.1:1080"}, nil},
		{"auth memory", "", "--max-memory=bogus", []string{"auth", "--max-memory=bogus"}, nil},
		{"provide memory", "", "--max-memory=bogus", []string{"provide", "--max-memory=bogus", provideWithoutSignIn}, nil},
		{"provide budget flag", "", "--legacy-import-budget=bad", []string{"provide", "--legacy-import-budget=bad", provideWithoutSignIn}, nil},
		{"provide budget env", "", "URNETWORK_LEGACY_IMPORT_BUDGET=0s", []string{"provide", provideWithoutSignIn}, []string{"URNETWORK_LEGACY_IMPORT_BUDGET=0s"}},
		{"provide test source", "", "must be an IPv4 loopback address", []string{"provide", "--test-egress-source-ip=::1", provideWithoutSignIn}, nil},
		{"claim daemon", "", "claim-daemon: ", []string{"claim-daemon", "--config=/absent/config.json"}, nil},
		{"claim daemon v2", "", "--threshold-rao", []string{"claim-daemon-v2", "--config=/absent/config.json", "--threshold-rao=bad"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "proxy")
			if tc.config != "" {
				if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
					t.Fatal(err)
				}
			}
			args, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestProxyAddCredentialsCLIChild$")
			cmd.Env = append(os.Environ(), "SN_PROXY_ADD_CHILD=1", "SN_PROXY_ADD_ARGS="+string(args), "HOME="+dir, "URNETWORK_STATE_DIR="+dir, "WARP_VERSION=synthetic", "URNETWORK_LEGACY_IMPORT_BUDGET=")
			cmd.Env = append(cmd.Env, tc.env...)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("err = %v, want exit 1\n%s", err, out)
			}
			if strings.Contains(string(out), "goroutine ") || !strings.Contains(string(out), tc.want) {
				t.Fatalf("output, want %q and no stack trace:\n%s", tc.want, out)
			}
			if tc.config != "" {
				requireBytes(t, path, tc.config)
			} else if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("a proxy config was written: %v", err)
			}
		})
	}
}

// provideWithoutSignIn passes the sign-in preflight, so the option values are
// reached without credentials.
const provideWithoutSignIn = "--adopt-legacy-provider-key"

func TestLegacyImportBudgetNamesItsSource(t *testing.T) {
	t.Setenv("URNETWORK_LEGACY_IMPORT_BUDGET", "0s")
	if _, err := parseLegacyImportBudget(parseArgsForTest(t, []string{"provide"})); err == nil || !strings.HasPrefix(err.Error(), "URNETWORK_LEGACY_IMPORT_BUDGET=0s") {
		t.Fatalf("environment: %v", err)
	}
	if _, err := parseLegacyImportBudget(parseArgsForTest(t, []string{"provide", "--legacy-import-budget=bad"})); err == nil || !strings.HasPrefix(err.Error(), "--legacy-import-budget=bad") {
		t.Fatalf("flag: %v", err)
	}
	if got, err := parseLegacyImportBudget(parseArgsForTest(t, []string{"provide", "--legacy-import-budget=5m"})); err != nil || got != 5*time.Minute {
		t.Fatalf("5m: %v %v", got, err)
	}
}

func TestRamLogReadFailureNamesTheRealCause(t *testing.T) {
	_, missing := readSHMLog(filepath.Join(t.TempDir(), "absent.log"), 0)
	if got := ramLogReadFailure("x.log", missing); !strings.Contains(got, "URNETWORK_RAMLOGS=1") {
		t.Fatalf("missing: %s", got)
	}
	denied := &fs.PathError{Op: "open", Path: "x.log", Err: os.ErrPermission}
	for _, err := range []error{denied, errors.New("input/output error")} {
		got := ramLogReadFailure("x.log", err)
		if strings.Contains(got, "RAMLOGS") || !strings.Contains(got, err.Error()) {
			t.Fatalf("%v: %s", err, got)
		}
	}
}
