package miner

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
)

// A proxy that has been down for the length top calls dead must be collected,
// even though its saved health is still one of the degraded labels: nothing
// rewrites that label as the outage grows.
func TestRemoveDeadCollectsLongDownProxiesAsInactive(t *testing.T) {
	downFor := func(d time.Duration) string { return time.Now().Add(-d).Format(time.RFC3339) }
	state := &ProxyState{Proxies: map[string]ProxyEntry{
		"old-recent":  {ID: 1, Health: "recently_offline", Source: "url", DownSince: downFor(8 * 24 * time.Hour)},
		"old-offline": {ID: 2, Health: "offline", Source: "url", DownSince: downFor(30 * 24 * time.Hour)},
		"young":       {ID: 3, Health: "recently_offline", Source: "url", DownSince: downFor(6 * 24 * time.Hour)},
		"no-clock":    {ID: 4, Health: "recently_offline", Source: "url"},
		"up":          {ID: 5, Health: "up", Source: "url", DownSince: downFor(30 * 24 * time.Hour)},
		"parked":      {ID: 6, Health: proxyHealthParked, Source: "url", DownSince: downFor(30 * 24 * time.Hour)},
	}}

	dead, inactive, degraded, _ := collectRemoveDeadCandidates(state, removeDeadOptions{}, 80*time.Minute)
	assertCandidatesEqual(t, dead)
	assertCandidatesEqual(t, inactive, "old-offline", "old-recent")
	assertCandidatesEqual(t, degraded)

	// with a degraded threshold a long-down proxy is listed once, as inactive
	_, inactive, degraded, _ = collectRemoveDeadCandidates(state, removeDeadOptions{degradedDur: 24 * time.Hour}, 80*time.Minute)
	assertCandidatesEqual(t, inactive, "old-offline", "old-recent")
	assertCandidatesEqual(t, degraded, "young")
}

// Removal must take the entry out of proxy.state as well as out of its source.
// A proxy that is already gone from its source has no goroutine and nothing
// else drops its entry, so it would be listed again for ever.
func TestRemoveDeadProxiesDropsStateEntries(t *testing.T) {
	withTempHome(t)
	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{"4.4.4.4:1080": {}}}); err != nil {
		t.Fatal(err)
	}
	writeProxyConfig(&ProxyConfig{Servers: map[string]string{"3.3.3.3:1080": ""}})
	state := &ProxyState{
		StartedAt: time.Now().Add(-80 * time.Minute),
		Proxies: map[string]ProxyEntry{
			"3.3.3.3:1080": {ID: 1, Health: "inactive", Source: "internal"},
			"4.4.4.4:1080": {ID: 2, Health: "inactive", Source: "url"},
			// no longer in the URL cache at all
			"5.5.5.5:1080": {ID: 3, Health: "inactive", Source: "url"},
			// a file entry with no file source is skipped, so it stays
			"6.6.6.6:1080": {ID: 4, Health: "inactive", Source: "file"},
			"7.7.7.7:1080": {ID: 5, Health: "up", Source: "url"},
		},
	}
	if err := writeProxyState(state); err != nil {
		t.Fatal(err)
	}

	err := removeDeadProxies(state, map[string][]string{
		"internal": {"3.3.3.3:1080"},
		"url":      {"4.4.4.4:1080", "5.5.5.5:1080"},
		"file":     {"6.6.6.6:1080"},
	})
	if err != nil {
		t.Fatal(err)
	}

	after, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"3.3.3.3:1080", "4.4.4.4:1080", "5.5.5.5:1080"} {
		if _, ok := after.Proxies[gone]; ok {
			t.Errorf("%s is still in proxy.state", gone)
		}
	}
	for _, kept := range []string{"6.6.6.6:1080", "7.7.7.7:1080"} {
		if _, ok := after.Proxies[kept]; !ok {
			t.Errorf("%s was dropped from proxy.state", kept)
		}
	}
}

// The help text offers --degraded=<duration>. docopt-go only takes the bare
// flag (TestProxyRemoveDeadDurationFlagMatchesV33), so the value is lifted out
// before the parse and put back into the options.
func TestRemoveDeadDegradedDurationIsAccepted(t *testing.T) {
	parser := &docopt.Parser{HelpHandler: docopt.NoHelpHandler}
	args, duration := liftDegradedDuration([]string{"proxy", "remove-dead", "--degraded=168h", "--preview"})
	opts, err := parser.ParseArgs(mainUsage(), args, "test")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	restoreDegradedDuration(opts, duration)
	if got, _ := opts.String("--degraded"); got != "168h" {
		t.Fatalf("--degraded = %q, want 168h", got)
	}

	// everything after -- is a literal argument
	literal := []string{"proxy", "auth", "add", "alice", "--", "remove-dead", "--degraded=24h"}
	if args, duration := liftDegradedDuration(literal); duration != "" || args[6] != "--degraded=24h" {
		t.Fatalf("rewrote a literal argument: %v %q", args, duration)
	}

	// other commands are left alone, so their unknown flags are still refused
	other := []string{"proxy", "summary", "--degraded=1h"}
	if args, duration := liftDegradedDuration(other); duration != "" || args[2] != "--degraded=1h" {
		t.Fatalf("rewrote another command: %v %q", args, duration)
	}
}

// If the reload trigger cannot be written, the running provider was never told.
// The entries must come back so that running the command again retries it.
func TestRemoveDeadProxiesKeepsStateWhenReloadTriggerFails(t *testing.T) {
	withTempHome(t)
	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{"4.4.4.4:1080": {}}}); err != nil {
		t.Fatal(err)
	}
	state := &ProxyState{Proxies: map[string]ProxyEntry{
		"4.4.4.4:1080": {ID: 2, Health: "inactive", Source: "url"},
	}}
	if err := writeProxyState(state); err != nil {
		t.Fatal(err)
	}
	reloadPath, err := proxyReloadPath()
	if err != nil {
		t.Fatal(err)
	}
	// a non-empty directory in the trigger's place makes the write fail
	if err := os.MkdirAll(filepath.Join(reloadPath, "block"), 0o700); err != nil {
		t.Fatal(err)
	}
	lastReloadTriggerTime.Lock()
	lastReloadTriggerTime.ts = time.Time{}
	lastReloadTriggerTime.Unlock()

	if err := removeDeadProxies(state, map[string][]string{"url": {"4.4.4.4:1080"}}); err == nil {
		t.Fatal("the failed reload trigger was not reported")
	}
	after, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Proxies["4.4.4.4:1080"]; !ok {
		t.Fatal("the entry is gone, so a retry has nothing to remove")
	}
}
