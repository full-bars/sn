package miner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Retention rows go to their own capped file. proxy_health.log keeps the
// dead/recovered transition history even while retention telemetry writes and
// rotates at full speed.
func TestRetentionLogKeepsHealthHistorySeparate(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_PROXY_HEALTH_DIR", dir)

	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	report := proxyHealthReport{
		Recovered:     []proxyEvent{{Index: 1, Address: "b:1", After: time.Minute}},
		NewlyDegraded: []proxyEvent{{Index: 2, Address: "c:1"}},
	}
	writeProxyHealthEvents(dir, report, now)
	healthPath := filepath.Join(dir, "proxy_health.log")
	healthBefore, err := os.ReadFile(healthPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(healthBefore), "RECOVERED") || !strings.Contains(string(healthBefore), "DROPPED") {
		t.Fatalf("health log missing transition rows: %q", healthBefore)
	}

	w := newRetentionLogWriter()
	defer w.close()
	w.write([]string{"retain_ack held=1s msg=aa bytes=1 sendCount=1"})

	healthAfter, err := os.ReadFile(healthPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(healthAfter) != string(healthBefore) {
		t.Fatalf("retention write changed proxy_health.log: before=%q after=%q", healthBefore, healthAfter)
	}
	retention, err := os.ReadFile(proxyRetentionLogPath(dir))
	if err != nil || !strings.Contains(string(retention), "retain_ack held=1s") {
		t.Fatalf("retention row missing from proxy_retention.log: err=%v body=%q", err, retention)
	}

	// Rotating the full retention log must not touch the health log.
	if err := os.Truncate(proxyRetentionLogPath(dir), proxyHealthLogMaxBytes); err != nil {
		t.Fatal(err)
	}
	w.write([]string{"crossing-line"})
	if _, err := os.Stat(proxyRetentionLogPath(dir) + ".1"); err != nil {
		t.Fatalf("retention log did not rotate: %v", err)
	}
	if _, err := os.Stat(healthPath + ".1"); !os.IsNotExist(err) {
		t.Fatalf("retention rotation also rotated proxy_health.log: %v", err)
	}
	healthAfterRotation, err := os.ReadFile(healthPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(healthAfterRotation) != string(healthBefore) {
		t.Fatalf("retention rotation changed proxy_health.log: before=%q after=%q", healthBefore, healthAfterRotation)
	}
}
