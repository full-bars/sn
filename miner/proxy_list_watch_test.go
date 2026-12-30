package miner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProxyListWatchWarnsRemindsAndRecovers(t *testing.T) {
	t.Cleanup(func() { proxyListDamage.Store(nil) })
	path := filepath.Join(t.TempDir(), "proxy")
	write := func(body string) {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var lines []string
	reloads := 0
	w := &proxyListWatch{
		path: path,
		off:  true,
		load: func() error {
			_, err := readProxyConfigAt(path)
			return err
		},
		reload: func() { reloads++ },
		log:    func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) },
	}
	start := time.Unix(1_800_000_000, 0)
	step := func(after time.Duration, wantLines int) {
		t.Helper()
		w.check(start.Add(after))
		if len(lines) != wantLines {
			t.Fatalf("after %s: %d lines, want %d: %q", after, len(lines), wantLines, lines)
		}
	}
	last := func(parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(lines[len(lines)-1], p) {
				t.Errorf("line lacks %q: %s", p, lines[len(lines)-1])
			}
		}
	}

	write(`{"servers":{"192.0.2.7:1080:alice:canarypass":`)
	step(0, 1)
	last(path, "saved proxies are OFF", "Repair the file", "move it away")
	if strings.Contains(lines[0], "canarypass") {
		t.Fatalf("the warning quotes a credential: %s", lines[0])
	}
	if d := proxyListDamage.Load(); d == nil || d.Path != path || !d.Off {
		t.Fatalf("state = %+v", d)
	}
	step(proxyListRemindEvery-time.Second, 1)
	step(proxyListRemindEvery, 2)

	write(`{"servers":{}}`)
	step(proxyListRemindEvery+time.Second, 3)
	last(path, "readable again")
	if reloads != 1 || proxyListDamage.Load() != nil {
		t.Fatalf("reloads=%d state=%+v", reloads, proxyListDamage.Load())
	}
	step(2*proxyListRemindEvery, 3)

	// damaged while running: the loaded proxies keep going
	write(`null`)
	step(3*proxyListRemindEvery, 4)
	last("Running proxies are unchanged", "restart")
	if d := proxyListDamage.Load(); d == nil || d.Off {
		t.Fatalf("state = %+v", d)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	step(3*proxyListRemindEvery+time.Second, 5)
	last("was removed")
}

// A damaged saved list at startup must not stop the provider. It runs without
// the saved proxies, warns, exposes the damage, and after a hand repair logs
// once and triggers a reload.
func TestDamagedSavedProxyListStartsWithoutAndRepairs(t *testing.T) {
	dir := withTempHome(t)
	t.Cleanup(func() { proxyListDamage.Store(nil) })
	path := filepath.Join(dir, "proxy")
	damaged := `{"servers":`
	if err := os.WriteFile(path, []byte(damaged), 0o600); err != nil {
		t.Fatal(err)
	}

	m := newProxyManager(defaultProxyManagerConfig())
	launch, held, err := m.start(context.Background())
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer m.stop()
	if len(launch) != 0 || len(held) != 0 {
		t.Errorf("launch=%d held=%d, want 0", len(launch), len(held))
	}
	if d := proxyListDamage.Load(); d == nil || d.Path != path || !d.Off {
		t.Errorf("damage state = %+v", d)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != damaged {
		t.Errorf("damaged file changed: %q err=%v", got, err)
	}
	if m.proxyListWatch == nil {
		t.Fatal("no proxy list watcher started")
	}

	repairPath, err := proxyReloadPath()
	if err != nil {
		t.Fatal(err)
	}
	seqBefore, err := readReloadSeq(repairPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"servers":{"198.51.100.10:1080":""}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m.proxyListWatch.check(time.Now())
	if proxyListDamage.Load() != nil {
		t.Errorf("damage state stayed after repair: %+v", proxyListDamage.Load())
	}
	seqAfter, err := readReloadSeq(repairPath)
	if err != nil {
		t.Fatal(err)
	}
	if seqAfter <= seqBefore {
		t.Errorf("reload trigger seq %d -> %d, want the repair to trigger a reload", seqBefore, seqAfter)
	}
	reloaded, _, _, err := newProxyManager(defaultProxyManagerConfig()).desiredForReload()
	if err != nil {
		t.Fatalf("reload read after repair: %v", err)
	}
	if len(reloaded) != 1 || reloaded[0].Address != "198.51.100.10:1080" {
		t.Errorf("reloaded set = %+v, want the repaired proxy", reloaded)
	}
}

// The production watcher wires the state file, the tlog warning and the
// startup check together.
func TestNewProxyListWatchLogsStartupWarning(t *testing.T) {
	t.Cleanup(func() { proxyListDamage.Store(nil) })
	path := filepath.Join(t.TempDir(), "proxy")
	if err := os.WriteFile(path, []byte(`{"servers":`), 0o600); err != nil {
		t.Fatal(err)
	}
	var w *proxyListWatch
	out := captureTlog(t, func() {
		w = newProxyListWatch(path, true)
		w.check(time.Unix(1_800_000_000, 0))
	})
	if w == nil {
		t.Fatal("no watcher")
	}
	for _, want := range []string{
		"WARNING: the proxy list " + path + " cannot be used.",
		"The saved proxies are OFF.",
		"Repair the file",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}

func TestMinerSnapshotReportsProxyListDamage(t *testing.T) {
	withTempHome(t)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	saved := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = saved })
	t.Cleanup(func() { proxyListDamage.Store(nil) })
	proxyListDamage.Store(&ProxyListDamage{Path: "/home/u/.urnetwork/proxy", Off: true})

	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.ProxyListDamaged == nil || *snap.ProxyListDamaged != (ProxyListDamage{Path: "/home/u/.urnetwork/proxy", Off: true}) {
		t.Fatalf("ProxyListDamaged = %+v", snap.ProxyListDamaged)
	}
}
