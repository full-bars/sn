package miner

// Ported from the 3.23-fix v33 provider's proxy_health_log_test.go (read-only
// source candidate/v33-ops). The report types are the fork-local ones
// (proxy_manager_health_log.go) because the pinned full-bars/connect does not
// export connect.ProxyHealthReport / ProxyBandwidth / ProxyEvent; every
// assertion is v33's.

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCapProxyList(t *testing.T) {
	if got := capProxyList(nil, 50); got != "" {
		t.Fatalf("empty = %q, want empty", got)
	}
	if got := capProxyList([]string{"a", "b"}, 50); got != "a, b" {
		t.Fatalf("under cap = %q, want \"a, b\"", got)
	}
	got := capProxyList([]string{"a", "b", "c"}, 2)
	if got != "a, b, ... (+1 more)" {
		t.Fatalf("over cap = %q, want \"a, b, ... (+1 more)\"", got)
	}
}

func TestFormatStateFile(t *testing.T) {
	r := proxyHealthReport{
		Up:                3,
		Dead:              []string{"proxy[2] (c:1)"},
		Degraded:          []string{"proxy[1] (b:1)"},
		LifetimeRecovered: 5,
		LifetimeLost:      4,
	}
	now := time.Date(2026, 6, 2, 16, 5, 11, 0, time.UTC)
	out := formatStateFile(r, now)

	if !strings.Contains(out, "Up: 3 | Down: 2 (dropped 1, never-up 1)") {
		t.Fatalf("missing summary header in:\n%s", out)
	}
	if !strings.Contains(out, "Transitions since process start: recovered 5 | lost 4") {
		t.Fatalf("missing lifetime header in:\n%s", out)
	}
	if !strings.Contains(out, "| NEVER UP | proxy[2]         | c:1                                     |") {
		t.Fatalf("missing never-up line in:\n%s", out)
	}
	if !strings.Contains(out, "| DROPPED  | proxy[1]         | b:1                                     |") {
		t.Fatalf("missing dropped line in:\n%s", out)
	}
}

func TestFormatEventLines(t *testing.T) {
	r := proxyHealthReport{
		Recovered:     []proxyEvent{{Index: 1, Address: "b:1", After: 55*time.Minute + 8*time.Second}},
		NewlyDegraded: []proxyEvent{{Index: 3, Address: "d:1"}},
		NewlyDead:     []proxyEvent{{Index: 2, Address: "c:1"}},
	}
	now := time.Date(2026, 6, 2, 16, 5, 11, 0, time.UTC)
	lines := formatEventLines(r, now)

	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "| 2026-06-02T16:05:11Z | RECOVERED | proxy[1]         | b:1                   | after=55m8s   |") {
		t.Fatalf("missing/!= recovered line in:\n%s", joined)
	}
	if !strings.Contains(joined, "| 2026-06-02T16:05:11Z | DROPPED   | proxy[3]         | d:1                   |               |") {
		t.Fatalf("missing dropped line in:\n%s", joined)
	}
	if !strings.Contains(joined, "| 2026-06-02T16:05:11Z | NEVER UP  | proxy[2]         | c:1                   |               |") {
		t.Fatalf("missing never-up line in:\n%s", joined)
	}
}

func TestFormatEventLinesRecoveredWithoutLatency(t *testing.T) {
	r := proxyHealthReport{
		Recovered: []proxyEvent{{Index: 0, Address: "a:1"}}, // After == 0 -> omit
	}
	now := time.Date(2026, 6, 2, 16, 0, 0, 0, time.UTC)
	lines := formatEventLines(r, now)
	if len(lines) != 1 || strings.Contains(lines[0], "after=") {
		t.Fatalf("recovered without latency should omit after=, got %v", lines)
	}
}

func TestRotateIfNeeded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxy_health.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 100)), 0644); err != nil {
		t.Fatal(err)
	}

	// Under the cap: no rotation.
	rotateIfNeeded(path, 1000)
	if _, err := os.Stat(filepath.Join(dir, "proxy_health.log.1")); !os.IsNotExist(err) {
		t.Fatalf("rotated under cap, want no .1 file")
	}

	// Over the cap: rotate to .1, original gone.
	rotateIfNeeded(path, 50)
	if _, err := os.Stat(filepath.Join(dir, "proxy_health.log.1")); err != nil {
		t.Fatalf(".1 file missing after rotation: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("original log still present after rotation")
	}
}

func TestWriteProxyHealthFiles(t *testing.T) {
	dir := t.TempDir()
	r := proxyHealthReport{
		Up:        1,
		Dead:      []string{"proxy[2] (c:1)"},
		NewlyDead: []proxyEvent{{Index: 2, Address: "c:1"}},
	}
	now := time.Date(2026, 6, 2, 16, 0, 0, 0, time.UTC)

	writeProxyHealthState(dir, r, now)
	writeProxyHealthEvents(dir, r, now)

	state, err := os.ReadFile(filepath.Join(dir, "proxy_health.state"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(state), "| NEVER UP | proxy[2]         | c:1                                     |") {
		t.Fatalf("state file missing never-up entry:\n%s", state)
	}

	events, err := os.ReadFile(filepath.Join(dir, "proxy_health.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(events), "| NEVER UP  | proxy[2]         | c:1                   |               |") {
		t.Fatalf("event log missing never-up entry:\n%s", events)
	}

	// No events -> event log unchanged (no empty append).
	before, _ := os.ReadFile(filepath.Join(dir, "proxy_health.log"))
	writeProxyHealthEvents(dir, proxyHealthReport{}, now)
	after, _ := os.ReadFile(filepath.Join(dir, "proxy_health.log"))
	if string(before) != string(after) {
		t.Fatalf("empty report should not append to event log")
	}
}

func TestFormatTrafficStateFile(t *testing.T) {
	bw1 := &proxyBandwidth{}
	bw1.BillableTx.Store(1024)
	bw1.BillableRx.Store(2048)
	bw1.TotalTx.Store(4096)
	bw1.TotalRx.Store(8192)
	bw1.Clients.Store(42)

	bw2 := &proxyBandwidth{}
	bw2.BillableTx.Store(5000) // bw2 is higher than bw1 so it should be sorted first

	r := proxyHealthReport{
		Bandwidth: map[string]*proxyBandwidth{
			"proxy[1] (1.1.1.1:1080)": bw1,
			"proxy[2] (2.2.2.2:1080)": bw2,
		},
	}
	now := time.Date(2026, 6, 2, 16, 5, 11, 0, time.UTC)
	out := formatTrafficStateFile(r, now)

	if !strings.Contains(out, "URNETWORK PROXY TRAFFIC REPORT") {
		t.Fatalf("missing header in:\n%s", out)
	}
	if !strings.Contains(out, "Updated: 2026-06-02T16:05:11Z") {
		t.Fatalf("missing time header in:\n%s", out)
	}

	lines := strings.Split(out, "\n")
	var p1Idx, p2Idx int
	for i, line := range lines {
		if strings.Contains(line, "proxy[1]") {
			p1Idx = i
		} else if strings.Contains(line, "proxy[2]") {
			p2Idx = i
		}
	}

	if p2Idx == 0 || p1Idx == 0 {
		t.Fatalf("missing proxy entries in:\n%s", out)
	}
	// proxy[2] has 5000 billable tx, so it should be listed BEFORE proxy[1]
	if p2Idx > p1Idx {
		t.Fatalf("expected proxy[2] to be sorted before proxy[1] due to higher bandwidth")
	}

	if !strings.Contains(lines[p1Idx], "42") { // Clients count
		t.Fatalf("missing clients count for proxy[1]: %s", lines[p1Idx])
	}
}

func TestWriteProxyTrafficState(t *testing.T) {
	dir := t.TempDir()
	r := proxyHealthReport{
		Bandwidth: map[string]*proxyBandwidth{},
	}
	now := time.Date(2026, 6, 2, 16, 0, 0, 0, time.UTC)

	writeProxyTrafficState(dir, r, now)
	path := filepath.Join(dir, "proxy_traffic.state")
	state, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(state), "URNETWORK PROXY TRAFFIC REPORT") {
		t.Fatalf("state file invalid:\n%s", state)
	}
}

// Ported from the 3.23-fix v33 provider's proxy_health_log_retention_test.go
// (read-only source candidate/v33-ops), same file because it exercises the
// retention half of the same port.

// TestFlushRetentionEventsSafeAgainstConcurrentAppend guards against a
// send-on-closed-channel panic: appendRetentionEvent can race
// flushRetentionEvents during provider shutdown — the SendSequence teardown
// drain (transfer.go Run() exit path) fires RetentionEventCallback for
// every retained item, which is exactly the same window main's deferred
// flushRetentionEvents runs in. Both must be safe to call concurrently, and
// flush must be idempotent (a second call must not double-close the
// channel).
func TestFlushRetentionEventsSafeAgainstConcurrentAppend(t *testing.T) {
	t.Setenv("URNETWORK_PROXY_HEALTH_DIR", t.TempDir())

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				appendRetentionEvent("test_event")
			}
		}
	}()

	// Races the appender goroutine above against the close in flush; a
	// send-on-closed-channel panic here would fail the test (and, under
	// -race, a data race on retentionEventClosed would also be reported).
	flushRetentionEvents()
	close(stop)
	wg.Wait()

	// Idempotent: a second flush must not double-close the channel.
	flushRetentionEvents()

	// Post-flush appends must be a safe no-op, not a panic.
	appendRetentionEvent("post_flush_event")
}

// Long-offline proxies (inactive) stay in the dropped list; only never-up
// proxies use the NEVER UP row. The last column is the hold deadline, not a
// fabricated auth-error count, and transitions are labelled process-local.
func TestHealthReportSeparatesLongOfflineFromNeverUp(t *testing.T) {
	withTempHome(t)
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	state := &ProxyState{Proxies: map[string]ProxyEntry{
		"a:1": {ID: 1, Health: "inactive"},
		"b:1": {ID: 2, Health: "dead"},
		"c:1": {ID: 3, Health: ""},
	}}
	now := time.Date(2026, 6, 2, 16, 5, 11, 0, time.UTC)
	report := buildProxyHealthReport(state, now)
	if len(report.Dead) != 2 || len(report.Degraded) != 1 {
		t.Fatalf("dead=%v degraded=%v, want 2 never-up and 1 long-offline", report.Dead, report.Degraded)
	}
	if !strings.Contains(report.Degraded[0], "proxy[1]") {
		t.Fatalf("long-offline proxy not in dropped list: %v", report.Degraded)
	}
	out := formatStateFile(report, now)
	if !strings.Contains(out, "| HOLD UNTIL |") || strings.Contains(out, "AUTH ERRS") {
		t.Fatalf("last column header not renamed:\n%s", out)
	}
	if !strings.Contains(out, "Transitions since process start: recovered 0 | lost 0") {
		t.Fatalf("transition counters not labelled process-local:\n%s", out)
	}
	if got := formatBytes(1 << 20); got != "1.0 MiB" {
		t.Fatalf("formatBytes(1MiB) = %q, want 1.0 MiB", got)
	}
}
