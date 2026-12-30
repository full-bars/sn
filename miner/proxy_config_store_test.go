package miner

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"golang.org/x/net/proxy"
)

// Each of these decodes without an error, but reads as an empty list.
var emptiedProxyConfigs = []string{
	`null`,
	`{"serverz":{"192.0.2.7:1080:alice:canarypass":""}}`,
	`{"auths":null,"servers":{},"serverz":{"192.0.2.7:1080:alice:canarypass":""}}`,
	`{"servers":{"192.0.2.7:1080:alice:canarypass":""},"servers":null}`,
	`{"servers":{"192.0.2.7:1080:alice:canarypass":""},"Servers":{}}`,
	`{"auths":{"lab":{"user":"alice","password":"canarypass"}},"servers":{},"auths":null}`,
}

func TestEmptiedProxyConfigIsRefusedAndKept(t *testing.T) {
	for _, content := range emptiedProxyConfigs {
		t.Run(content, func(t *testing.T) {
			path := seedRawProxyConfig(t, content)
			for name, run := range map[string]func() error{
				"add":        func() error { return proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "192.0.2.1:1080", "-f"})) },
				"remove":     func() error { return proxyRemove(parseArgsForTest(t, []string{"proxy", "remove", "192.0.2.1:1080"})) },
				"remove all": func() error { return proxyRemove(parseArgsForTest(t, []string{"proxy", "remove", "--all"})) },
				"auth add": func() error {
					return proxyAuthAdd(parseArgsForTest(t, []string{"proxy", "auth", "add", "k", "u", "p", "-f"}))
				},
				"auth remove": func() error {
					return proxyAuthRemove(parseArgsForTest(t, []string{"proxy", "auth", "remove", "--all"}))
				},
				"reload": func() error { _, _, err := managerDesiredForReload(nil); return err },
			} {
				err := run()
				if err == nil || !strings.Contains(err.Error(), "is damaged") {
					t.Fatalf("%s: err = %v, want a damaged config", name, err)
				}
				if strings.Contains(err.Error(), "canarypass") {
					t.Fatalf("%s: the error quotes a credential: %v", name, err)
				}
				requireBytes(t, path, content)
			}
			newProxyManager(defaultProxyManagerConfig()).mirrorLegacyProxyConfig()
			requireBytes(t, path, content)
			if _, trusted := udpPaidDesiredSet(&ProxyState{}); trusted {
				t.Fatal("the UDP sweep trusts the list")
			}
		})
	}
}

// Every shape a released version or a container script wrote, and the hand
// edits that lose nothing.
func TestExistingProxyConfigShapesLoad(t *testing.T) {
	for content, servers := range map[string]int{
		`{}`:                            0,
		`{"servers":{}}`:                0,
		`{"servers":null}`:              0,
		`{"auths":null,"servers":null}`: 0,
		`{"auths":{},"servers":{}}`:     0,
		`{"auths":{"":{"user":"","password":""}},"servers":null}`:                          0,
		`{"auths":null,"servers":{"192.0.2.7:1080":""}}`:                                   1,
		`{"servers":{"192.0.2.7:1080:u:p":""}}`:                                            1,
		`{"Auths":null,"Servers":{"192.0.2.7:1080":""}}`:                                   1,
		`{"auths":{"lab":{"user":"u","password":"p"}},"servers":{"192.0.2.7:1080":"lab"}}`: 1,
		"\n{\n  \"auths\": null,\n  \"servers\": {\"192.0.2.7:1080\": \"\"}\n}\n":          1,
		`{"auths":{"lab":null},"servers":{"192.0.2.7:1080":"lab","192.0.2.8:1080":""}}`:    2,
		`{"note":"home proxies","servers":{"192.0.2.7:1080":""}}`:                          1,
	} {
		seedRawProxyConfig(t, content)
		settings, err := loadProxySettingsLegacy()
		if err != nil || len(settings) != servers {
			t.Errorf("%s: %d servers, err = %v, want %d", content, len(settings), err, servers)
		}
	}
}

// The proxies load, but a save would delete the field.
func TestUnknownProxyConfigFieldIsNotDropped(t *testing.T) {
	const content = `{"canaryfield":1,"servers":{"192.0.2.7:1080":""}}`
	path := seedRawProxyConfig(t, content)
	err := proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "192.0.2.1:1080"}))
	if err == nil || !strings.Contains(err.Error(), "does not know") || strings.Contains(err.Error(), "canaryfield") {
		t.Fatalf("err = %v", err)
	}
	if err := proxyRemove(parseArgsForTest(t, []string{"proxy", "remove", "--match=192.0.2.7", "--yes"})); err == nil {
		t.Fatal("remove --match dropped the field")
	}
	newProxyManager(defaultProxyManagerConfig()).mirrorLegacyProxyConfig()
	requireBytes(t, path, content)
}

func proxyWithLogin(address, user, password string) *connect.ProxySettings {
	return &connect.ProxySettings{Network: "tcp", Address: address, Auth: &proxy.Auth{User: user, Password: password}}
}

// typeAt runs a prompting command with stdin on a pipe, calls between once the
// prompt is printed, and then answers.
func typeAt(t *testing.T, prompt, answer string, command func() error, between func()) error {
	t.Helper()
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = stdinR, stdoutW
	defer func() {
		os.Stdin, os.Stdout = stdin, stdout
		for _, f := range []*os.File{stdinR, stdinW, stdoutR} {
			f.Close()
		}
	}()

	prompted := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		var seen strings.Builder
		buf := make([]byte, 256)
		found := false
		for {
			n, err := stdoutR.Read(buf)
			seen.Write(buf[:n])
			if !found && strings.Contains(seen.String(), prompt) {
				found = true
				close(prompted)
			}
			if err != nil {
				return
			}
		}
	}()
	result := make(chan error, 1)
	go func() { result <- command() }()
	select {
	case <-prompted:
	case err := <-result:
		t.Fatalf("the command ended without the prompt: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no prompt")
	}
	between()
	if _, err := io.WriteString(stdinW, answer+"\n"); err != nil {
		t.Fatal(err)
	}
	err = <-result
	stdoutW.Close()
	<-drained
	return err
}

func TestAnsweringAPromptKeepsAConcurrentAdd(t *testing.T) {
	concurrentAdd := func(t *testing.T) func() {
		return func() {
			if err := proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "192.0.2.9:1080", "-f"})); err != nil {
				t.Error(err)
			}
		}
	}
	const content = `{"auths":{"lab":{"user":"old","password":"old"}},"servers":{"192.0.2.7:1080":"lab"}}`

	t.Run("auth add", func(t *testing.T) {
		seedRawProxyConfig(t, content)
		err := typeAt(t, "Overwrite?", "y", func() error {
			return proxyAuthAdd(parseArgsForTest(t, []string{"proxy", "auth", "add", "lab", "alice", "pw"}))
		}, concurrentAdd(t))
		cfg := readProxyConfig()
		if _, ok := cfg.Servers["192.0.2.9:1080"]; err != nil || !ok || cfg.Auths["lab"].User != "alice" {
			t.Fatalf("servers=%d login changed=%v err=%v", len(cfg.Servers), cfg.Auths["lab"].User == "alice", err)
		}
	})
	t.Run("add", func(t *testing.T) {
		seedRawProxyConfig(t, content)
		err := typeAt(t, "Change key?", "y", func() error {
			return proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "192.0.2.7:1080"}))
		}, concurrentAdd(t))
		cfg := readProxyConfig()
		if _, ok := cfg.Servers["192.0.2.9:1080"]; err != nil || !ok || cfg.Servers["192.0.2.7:1080"] != "" {
			t.Fatalf("servers=%v err=%v", cfg.Servers, err)
		}
	})
	t.Run("a change that was not confirmed", func(t *testing.T) {
		seedRawProxyConfig(t, content)
		err := typeAt(t, "Change key?", "y", func() error {
			return proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "192.0.2.7:1080", "192.0.2.8:1080"}))
		}, func() {
			if err := proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "lab@192.0.2.8:1080", "-f"})); err != nil {
				t.Error(err)
			}
		})
		if err == nil || !strings.Contains(err.Error(), "at the same time") {
			t.Fatalf("err = %v", err)
		}
		if cfg := readProxyConfig(); cfg.Servers["192.0.2.7:1080"] != "lab" || cfg.Servers["192.0.2.8:1080"] != "lab" {
			t.Fatalf("servers = %v, want both unchanged", cfg.Servers)
		}
	})
}

// No command that edits the config may write while another one holds the lock.
func TestProxyConfigCommandsNeedTheProxyLock(t *testing.T) {
	const content = `{"auths":{"lab":{"user":"u","password":"p"}},"servers":{"192.0.2.7:1080":"lab"}}`
	path := seedRawProxyConfig(t, content)
	release, err := acquireProxyLock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, run := range []func() error{
		func() error { return proxyAdd(parseArgsForTest(t, []string{"proxy", "add", "192.0.2.1:1080", "-f"})) },
		func() error { return proxyRemove(parseArgsForTest(t, []string{"proxy", "remove", "192.0.2.7:1080"})) },
		func() error { return proxyRemove(parseArgsForTest(t, []string{"proxy", "remove", "--all"})) },
		func() error {
			return proxyAuthAdd(parseArgsForTest(t, []string{"proxy", "auth", "add", "k", "u", "p", "-f"}))
		},
		func() error {
			return proxyAuthRemove(parseArgsForTest(t, []string{"proxy", "auth", "remove", "--all"}))
		},
	} {
		if err := run(); !errors.Is(err, errProxyLockHeld) {
			t.Fatalf("err = %v, want the lock error", err)
		}
		requireBytes(t, path, content)
	}
}

const canarySource = "http://canaryuser:canarypass@127.0.0.1:1/token/canarypath/list?key=canarykey"

func requireNoCanary(t *testing.T, output string) {
	t.Helper()
	for _, secret := range []string{"canaryuser", "canarypass", "canarypath", "canarykey"} {
		if strings.Contains(output, secret) {
			t.Fatalf("the output holds a credential of the source URL:\n%s", output)
		}
	}
}

// proxyStoreFailures break one read or one write of a reset.
var proxyStoreFailures = []struct {
	name, file string
	write      bool
}{
	{"state read", "proxy.state", false},
	{"state write", "proxy.state", true},
	{"url read", "proxy_url.json", false},
	{"url write", "proxy_url.json", true},
	{"config write", "proxy", true},
}

func failClearWrite(t *testing.T, file string) {
	t.Helper()
	state, urls := writeClearedProxyState, writeClearedProxyURLState
	t.Cleanup(func() { writeClearedProxyState, writeClearedProxyURLState = state, urls })
	if file == "proxy.state" {
		writeClearedProxyState = func(*ProxyState) error { return syscall.ENOSPC }
	} else {
		writeClearedProxyURLState = func(*ProxyURLState) error { return syscall.ENOSPC }
	}
}

func TestProxyRemoveAllReportsWhatWasNotCleared(t *testing.T) {
	for _, tc := range proxyStoreFailures {
		t.Run(tc.name, func(t *testing.T) {
			path := seedRawProxyConfig(t, `{"auths":null,"servers":{"192.0.2.7:1080":""}}`)
			if err := writeProxyState(&ProxyState{Proxies: map[string]ProxyEntry{"192.0.2.7:1080": {ID: 1}}}); err != nil {
				t.Fatal(err)
			}
			if err := writeProxyURLState(&ProxyURLState{Sources: []string{canarySource}, Cache: map[string]ProxyURLEntry{"192.0.2.8:1080": {}}}); err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.write && tc.file == "proxy":
				failSaves(t)
			case tc.write:
				failClearWrite(t, tc.file)
			default:
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), tc.file), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}

			err := proxyRemove(parseArgsForTest(t, []string{"proxy", "remove", "--all"}))
			if err == nil {
				t.Fatal("a partial reset reported success")
			}
			requireNoCanary(t, err.Error())
			servers := len(readProxyConfig().Servers)
			if tc.file == "proxy" {
				state, _ := readProxyState()
				if servers != 1 || len(state.Proxies) != 1 {
					t.Fatal("a failed first save changed another store")
				}
				return
			}
			if servers != 0 || !strings.Contains(err.Error(), tc.file+" not cleared") || !strings.Contains(err.Error(), "Cleared: the saved proxies, ") {
				t.Fatalf("servers=%d err=%v", servers, err)
			}
			if state, err := readProxyState(); tc.file != "proxy.state" && (err != nil || len(state.Proxies) != 0) {
				t.Fatalf("proxy.state was not cleared: %v", err)
			}
			if state, err := readProxyURLState(); tc.file != "proxy_url.json" && (err != nil || len(state.Cache)+len(state.Sources) != 0) {
				t.Fatalf("proxy_url.json was not cleared: %v", err)
			}
		})
	}
}

// poolReloader is a reloader wired as in a provide run, with the given proxies
// running from the internal config.
func poolReloader(t *testing.T, running ...*connect.ProxySettings) (reloader *minerProxyReloader, cancelled func(key string) bool, spawned func() []string) {
	t.Helper()
	h := &reloadTestHarness{}
	reloader = h.reloader()
	reloader.desired = func() ([]*connect.ProxySettings, int, error) {
		return managerDesiredForReload(reloader.runningLocked)
	}
	state := &ProxyState{Proxies: map[string]ProxyEntry{}}
	for i, settings := range running {
		key := settings.Key()
		state.Proxies[key] = ProxyEntry{ID: i + 1, Source: "internal"}
		reloader.seed(settings, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.cancelled = append(h.cancelled, key)
		})
	}
	if err := writeProxyState(state); err != nil {
		t.Fatal(err)
	}
	return reloader, func(key string) bool { return containsIdentity(h.cancelledKeys(), key) }, h.spawnedKeys
}

func TestReloadKeepsThePoolOnAnEmptiedConfig(t *testing.T) {
	for _, content := range emptiedProxyConfigs {
		t.Run(content, func(t *testing.T) {
			path := seedRawProxyConfig(t, content)
			live := proxyWithLogin("192.0.2.7:1080", "alice", "canarypass")
			reloader, cancelled, _ := poolReloader(t, live)
			if _, err := reloader.reload(); err == nil {
				t.Fatal("the reload used the list")
			}
			if cancelled(live.Key()) || !containsIdentity(reloader.runningKeys(), live.Key()) {
				t.Fatal("the reload stopped a running proxy")
			}
			requireBytes(t, path, content)
		})
	}
}

// The auth key of a running proxy becomes null. Its login is only known to the
// running provider, so the proxy keeps running with it until the key is
// repaired, and the healthy proxies follow the list.
func TestReloadKeepsAProxyWhoseAuthKeyBecameNull(t *testing.T) {
	for _, entry := range []string{"192.0.2.7:1080", "192.0.2.7:1080:inline:other", "192.0.2.7:1080:alice:other"} {
		t.Run(entry, func(t *testing.T) {
			path := seedRawProxyConfig(t, `{"auths":{"lab":{"user":"alice","password":"pw"}},"servers":{"`+entry+`":"lab","192.0.2.8:1080:bob:pw":""}}`)
			live := proxyWithLogin("192.0.2.7:1080", "alice", "pw")
			gone := proxyWithLogin("192.0.2.8:1080", "bob", "pw")
			reloader, cancelled, spawned := poolReloader(t, live, gone)
			reload := func() {
				t.Helper()
				if _, err := reloader.reload(); err != nil {
					t.Fatal(err)
				}
			}
			reload()
			replaceRawProxyConfig(t, path, `{"auths":{"lab":null},"servers":{"`+entry+`":"lab"}}`)

			state, err := readProxyState()
			if err != nil {
				t.Fatal(err)
			}
			preview, _, err := newProxyManager(defaultProxyManagerConfig()).desiredForPreview()
			if err != nil {
				t.Fatal(err)
			}
			added, removed := planProxyRefresh(preview, state.Proxies)
			if len(added) != 0 || len(removed) != 1 || removed[0].key != gone.Key() {
				t.Fatalf("preview: added=%q removed=%v", added, removed)
			}
			if keys, err := currentDesiredProxyIdentities(); err != nil || !keys[live.Key()] {
				t.Fatalf("the running identity is not desired: %v %v", keys, err)
			}

			reload()
			if cancelled(live.Key()) || len(spawned()) != 0 {
				t.Fatalf("cancelled=%v spawned=%q, want the running proxy left alone", cancelled(live.Key()), spawned())
			}
			if !cancelled(gone.Key()) {
				t.Fatal("a proxy that left the list still runs")
			}

			// the repair with the same login changes nothing for the worker
			if err := proxyAuthAdd(parseArgsForTest(t, []string{"proxy", "auth", "add", "lab", "alice", "pw", "-f"})); err != nil {
				t.Fatal(err)
			}
			reload()
			if cancelled(live.Key()) || len(spawned()) != 0 {
				t.Fatal("the repair restarted the proxy")
			}
			// removing the server stops it
			if err := proxyRemove(parseArgsForTest(t, []string{"proxy", "remove", entry})); err != nil {
				t.Fatal(err)
			}
			reload()
			if !cancelled(live.Key()) {
				t.Fatal("the removed proxy still runs")
			}
		})
	}
}

func replaceRawProxyConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// Two accounts share one gateway address. Only the one whose own entry names the
// null key keeps running. The other one was removed, so it must stop.
func TestNullAuthKeyDoesNotKeepARemovedAccount(t *testing.T) {
	path := seedRawProxyConfig(t, `{"auths":{"lab":{"user":"alice","password":"pw"}},"servers":{"192.0.2.7:1080":"lab","192.0.2.7:1080:bob:pw":""}}`)
	alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw")
	bob := proxyWithLogin("192.0.2.7:1080", "bob", "pw")
	reloader, cancelled, spawned := poolReloader(t, alice, bob)
	reload := func() {
		t.Helper()
		if _, err := reloader.reload(); err != nil {
			t.Fatal(err)
		}
	}
	reload()
	if cancelled(alice.Key()) || cancelled(bob.Key()) || len(spawned()) != 0 {
		t.Fatal("the healthy list changed the pool")
	}

	replaceRawProxyConfig(t, path, `{"auths":{"lab":null},"servers":{"192.0.2.7:1080":"lab"}}`)
	state, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	preview, _, err := newProxyManager(defaultProxyManagerConfig()).desiredForPreview()
	if err != nil {
		t.Fatal(err)
	}
	added, removed := planProxyRefresh(preview, state.Proxies)
	if len(added) != 0 || len(removed) != 1 || removed[0].key != bob.Key() {
		t.Fatalf("preview: added=%q removed=%v", added, removed)
	}
	if keys, err := currentDesiredProxyIdentities(); err != nil || !keys[alice.Key()] || keys[bob.Key()] {
		t.Fatalf("desired identities = %v err = %v", keys, err)
	}
	for range 2 {
		reload()
		if cancelled(alice.Key()) || !cancelled(bob.Key()) || len(spawned()) != 0 {
			t.Fatalf("alice stopped=%v bob stopped=%v spawned=%q", cancelled(alice.Key()), cancelled(bob.Key()), spawned())
		}
	}
}

// The key moved from alice to bob before it became null, so alice was removed.
// The old record must not bring alice back, for example during a drain.
func TestRecordProxyAuthKeysForgetsAReplacedLogin(t *testing.T) {
	alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw")
	bob := proxyWithLogin("192.0.2.7:1080", "bob", "pw")
	state := &ProxyState{Proxies: map[string]ProxyEntry{alice.Key(): {AuthKeys: []string{"lab"}}, bob.Key(): {}}}
	servers := map[string]string{"192.0.2.7:1080": "lab"}
	_, authKeys := resolveInternalProxies(&ProxyConfig{Auths: map[string]*ProxyAuth{"lab": {User: "bob", Password: "pw"}}, Servers: servers}, nil)
	if !recordProxyAuthKeys(state, authKeys) {
		t.Fatal("no change recorded")
	}
	kept := keptLogins(state.Proxies, []*connect.ProxySettings{bob, alice})
	settings, _ := resolveInternalProxies(&ProxyConfig{Auths: map[string]*ProxyAuth{"lab": nil}, Servers: servers}, kept)
	if len(settings) != 1 || settings[0] != bob {
		t.Fatalf("kept %d proxies, want only bob", len(settings))
	}
}

// A start records the key names, so the first damaged reload can use them.
func TestStartupRecordsAuthKeys(t *testing.T) {
	seedRawProxyConfig(t, `{"auths":{"lab":{"user":"alice","password":"pw"}},"servers":{"192.0.2.7:1080":"lab","192.0.2.8:1080:bob:pw":"gone"}}`)
	manager := newProxyManager(defaultProxyManagerConfig())
	if _, _, write, err := manager.desired(true); err != nil || !write {
		t.Fatalf("write=%v err=%v", write, err)
	}
	state := manager.state
	alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw").Key()
	bob := proxyWithLogin("192.0.2.8:1080", "bob", "pw").Key()
	if len(state.Proxies) != 2 || !slices.Equal(state.Proxies[alice].AuthKeys, []string{"lab"}) || len(state.Proxies[bob].AuthKeys) != 0 {
		t.Fatalf("proxies = %+v", state.Proxies)
	}
}

// Two auth keys supply the login of one proxy. Either one can be removed while
// the other becomes null, and the proxy keeps running. Bob, removed from the
// same address, always stops.
func TestNullAuthKeyKeepsAProxyWithTwoKeys(t *testing.T) {
	const labEntry, workEntry = "192.0.2.7:1080", "192.0.2.7:1080:inline:other"
	for _, c := range []struct{ entry, left string }{{labEntry, "lab"}, {workEntry, "work"}} {
		t.Run(c.left, func(t *testing.T) {
			path := seedRawProxyConfig(t, `{"auths":{"lab":{"user":"alice","password":"pw"},"work":{"user":"alice","password":"pw"}},"servers":{"`+labEntry+`":"lab","`+workEntry+`":"work","192.0.2.7:1080:bob:pw":""}}`)
			alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw")
			bob := proxyWithLogin("192.0.2.7:1080", "bob", "pw")
			reloader, cancelled, spawned := poolReloader(t, alice, bob)
			reload := func() {
				t.Helper()
				if _, err := reloader.reload(); err != nil {
					t.Fatal(err)
				}
			}
			readState := func() *ProxyState {
				t.Helper()
				state, err := readProxyState()
				if err != nil {
					t.Fatal(err)
				}
				return state
			}
			reload()
			if names := readState().Proxies[alice.Key()].AuthKeys; !slices.Equal(names, []string{"lab", "work"}) {
				t.Fatalf("recorded keys = %q, want both", names)
			}
			if cancelled(alice.Key()) || cancelled(bob.Key()) || len(spawned()) != 0 {
				t.Fatal("the healthy list changed the pool")
			}

			replaceRawProxyConfig(t, path, `{"auths":{"`+c.left+`":null},"servers":{"`+c.entry+`":"`+c.left+`"}}`)
			preview, _, err := newProxyManager(defaultProxyManagerConfig()).desiredForPreview()
			if err != nil {
				t.Fatal(err)
			}
			added, removed := planProxyRefresh(preview, readState().Proxies)
			if len(added) != 0 || len(removed) != 1 || removed[0].key != bob.Key() {
				t.Fatalf("preview: added=%q removed=%v", added, removed)
			}
			if keys, err := currentDesiredProxyIdentities(); err != nil || !keys[alice.Key()] || keys[bob.Key()] {
				t.Fatalf("desired identities = %v err = %v", keys, err)
			}
			for range 2 {
				reload()
				if cancelled(alice.Key()) || !cancelled(bob.Key()) || len(spawned()) != 0 {
					t.Fatalf("alice stopped=%v bob stopped=%v spawned=%q", cancelled(alice.Key()), cancelled(bob.Key()), spawned())
				}
				if names := readState().Proxies[alice.Key()].AuthKeys; !slices.Equal(names, []string{c.left}) {
					t.Fatalf("recorded keys = %q, want only %q", names, c.left)
				}
			}
		})
	}
}

func TestAuthKeysNameOnlyTheWinningLogin(t *testing.T) {
	alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw")
	bob := proxyWithLogin("192.0.2.7:1080", "bob", "pw")
	servers := map[string]string{"192.0.2.7:1080": "lab", "192.0.2.7:1080:inline:other": "work"}
	login := func(user, password string) *ProxyAuth { return &ProxyAuth{User: user, Password: password} }
	kept := map[serverAuthRef]*connect.ProxySettings{{"192.0.2.7:1080", "lab"}: alice}
	for _, c := range []struct {
		name       string
		auths      map[string]*ProxyAuth
		alice, bob []string
	}{
		{"one key is null, the other has the same login", map[string]*ProxyAuth{"lab": nil, "work": login("alice", "pw")}, []string{"lab", "work"}, nil},
		{"the kept login wins over another password", map[string]*ProxyAuth{"lab": nil, "work": login("alice", "new")}, []string{"lab"}, nil},
		{"a key moved to another account", map[string]*ProxyAuth{"lab": login("bob", "pw"), "work": login("alice", "pw")}, []string{"work"}, []string{"lab"}},
		{"a null key that supplied nothing", map[string]*ProxyAuth{"lab": login("alice", "pw"), "work": nil}, []string{"lab"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, authKeys := resolveInternalProxies(&ProxyConfig{Auths: c.auths, Servers: servers}, kept)
			if !slices.Equal(authKeys[alice.Key()], c.alice) || !slices.Equal(authKeys[bob.Key()], c.bob) {
				t.Fatalf("keys = %q", authKeys)
			}
		})
	}

	// Two passwords for one account: whichever wins, only its key is named.
	settings, authKeys := resolveInternalProxies(&ProxyConfig{Auths: map[string]*ProxyAuth{"lab": login("alice", "one"), "work": login("alice", "two")}, Servers: servers}, nil)
	want := map[string]string{"one": "lab", "two": "work"}[settings[len(settings)-1].Auth.Password]
	if !slices.Equal(authKeys[alice.Key()], []string{want}) {
		t.Fatalf("keys = %q, want only %q", authKeys, want)
	}
}

// A state file without key names loads, and a binary that does not know the
// field reads a new file.
func TestAuthKeysStateCompatibility(t *testing.T) {
	seedRawProxyConfig(t, `{"servers":{}}`)
	alice := proxyWithLogin("192.0.2.7:1080", "alice", "pw").Key()
	type oldEntry struct {
		ID     int    `json:"id"`
		Health string `json:"health"`
		Source string `json:"source,omitempty"`
	}
	type oldState struct {
		Version int                 `json:"version,omitempty"`
		Proxies map[string]oldEntry `json:"proxies"`
	}
	old, err := json.Marshal(oldState{Version: proxyStateVersion, Proxies: map[string]oldEntry{alice: {ID: 7, Health: "up", Source: "internal"}}})
	if err != nil {
		t.Fatal(err)
	}
	path, err := proxyStatePath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := readProxyState()
	if err != nil || state.Proxies[alice].ID != 7 || len(keptStateLogins(state.Proxies)) != 0 {
		t.Fatalf("state = %+v err = %v", state, err)
	}
	if !recordProxyAuthKeys(state, map[string][]string{alice: {"lab", "work"}}) || recordProxyAuthKeys(state, map[string][]string{alice: {"lab", "work"}}) {
		t.Fatal("the names must change the state once")
	}
	if err := writeProxyState(state); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var reread oldState
	if err := json.Unmarshal(b, &reread); err != nil || reread.Proxies[alice].ID != 7 {
		t.Fatalf("older reader: %+v err = %v", reread, err)
	}
	if state, err = readProxyState(); err != nil || !slices.Equal(state.Proxies[alice].AuthKeys, []string{"lab", "work"}) {
		t.Fatalf("state = %+v err = %v", state, err)
	}
}

// With no worker to keep, a null key falls back to the login in the entry.
func TestNullAuthKeyFallbackWithoutARunningProxy(t *testing.T) {
	seedRawProxyConfig(t, `{"auths":{"lab":null},"servers":{"192.0.2.7:1080:inline:pw":"lab"}}`)
	reloader, _, _ := poolReloader(t)
	desired, _, err := reloader.desired()
	if want := proxyWithLogin("192.0.2.7:1080", "inline", "pw"); err != nil || len(desired) != 1 || !sameProxyCredentials(desired[0], want) {
		t.Fatalf("desired = %d err = %v", len(desired), err)
	}
}

// A password can hold "://", an address and a port. The announcement must name
// the validated address and nothing after it.
func TestProxyAddNeverPrintsAPasswordSuffix(t *testing.T) {
	const entry = "192.0.2.7:1080:demo:x://sentinel:1234"
	const want = "192.0.2.7:1080 (user=present, password=present)"
	check := func(t *testing.T, output string) {
		t.Helper()
		if strings.Contains(output, "sentinel") || !strings.Contains(output, want) {
			t.Fatalf("output = %q, want %q", output, want)
		}
	}
	add := func(t *testing.T, args ...string) string {
		t.Helper()
		return captureStdout(t, func() {
			if err := proxyAdd(parseArgsForTest(t, append([]string{"proxy", "add"}, args...))); err != nil {
				t.Error(err)
			}
		})
	}

	t.Run("internal", func(t *testing.T) {
		seedRawProxyConfig(t, `{"servers":{}}`)
		check(t, add(t, entry))
	})
	t.Run("internal named", func(t *testing.T) {
		seedRawProxyConfig(t, `{"auths":{"lab":{"user":"demo","password":"x://sentinel:1234"}},"servers":{}}`)
		check(t, add(t, "lab@192.0.2.7:1080"))
	})
	for _, args := range [][]string{{entry}, {"lab@192.0.2.7:1080"}} {
		t.Run("file "+args[0][:3], func(t *testing.T) {
			seedRawProxyConfig(t, `{"auths":{"lab":{"user":"demo","password":"x://sentinel:1234"}},"servers":{}}`)
			source := filepath.Join(t.TempDir(), "proxies.txt")
			if err := os.WriteFile(source, []byte("# empty\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := writeProxyState(&ProxyState{Source: source, Proxies: map[string]ProxyEntry{}}); err != nil {
				t.Fatal(err)
			}
			check(t, add(t, args...))
			output := add(t, args...)
			check(t, output)
			if !strings.Contains(output, "already present") {
				t.Fatalf("the second add printed %q", output)
			}
		})
	}
	// the raw-line formatter splits the same way
	if got := redactProxySource(entry); got != want {
		t.Fatalf("redactProxySource = %q, want %q", got, want)
	}
	if got := redactProxySource("socks5://demo:x@192.0.2.7:1080"); got != "socks5://"+want {
		t.Fatalf("redactProxySource = %q", got)
	}
}

// The whole commands, with the fetch refused by a closed local port.
func TestSourceURLCredentialsAreNotPrinted(t *testing.T) {
	dir := t.TempDir()
	for _, step := range []struct {
		want string
		args []string
	}{
		{"added source", []string{"proxy", "add-source", canarySource}},
		{"already added", []string{"proxy", "add-source", canarySource}},
		{"URL Sources", []string{"proxy", "summary"}},
		{"removed source", []string{"proxy", "remove-source", canarySource}},
		{"source not found", []string{"proxy", "remove-source", canarySource}},
	} {
		args, err := json.Marshal(step.args)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestProxyAddCredentialsCLIChild$")
		cmd.Env = append(os.Environ(), "SN_PROXY_ADD_CHILD=1", "SN_PROXY_ADD_ARGS="+string(args), "HOME="+dir, "URNETWORK_STATE_DIR="+dir, "WARP_VERSION=synthetic")
		output, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(output), step.want) {
			t.Fatalf("%s: err=%v, want %q", step.args[1], err, step.want)
		}
		requireNoCanary(t, string(output))
	}
	if got := sourceURLForDisplay("https://example.com/list.txt"); got != "https://example.com/list.txt" {
		t.Fatalf("a plain URL is shown as %q", got)
	}
}
