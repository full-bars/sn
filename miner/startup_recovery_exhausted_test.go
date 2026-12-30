package miner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// startup_recovery_required caused by "http request attempts exhausted" must
// keep the diagnostic JSON schema, state the real cause, and never suggest
// --allow-client-registration or --adopt-legacy-provider-key.
func TestStartupRecoveryDiagnosticHttpExhaustedGuidance(t *testing.T) {
	observeLine := func(err error) string {
		t.Helper()
		r, w, pipeErr := os.Pipe()
		if pipeErr != nil {
			t.Fatal(pipeErr)
		}
		defer func() { _ = r.Close() }()
		diag, diagErr := newProviderDiagnostics(context.Background(), w)
		if diagErr != nil {
			_ = w.Close()
			t.Fatal(diagErr)
		}
		diag.observe(providerStartupRecoveryRequired, 526, true, err, 0, nil)
		_ = diag.close()
		_ = w.Close()
		raw, readErr := io.ReadAll(r)
		if readErr != nil {
			t.Fatal(readErr)
		}
		return strings.TrimSpace(string(raw))
	}

	exhaustedErr := fmt.Errorf("provider api unreachable: %w", errors.New("http request attempts exhausted"))
	line := observeLine(exhaustedErr)
	var rec map[string]any
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		t.Fatalf("invalid JSON %q: %v", line, err)
	}
	if rec["schema"] != providerDiagnosticSchema || rec["domain"] != "authentication" || rec["event"] != "startup_recovery_required" {
		t.Fatalf("unexpected record envelope: %v", rec)
	}
	guidance, _ := rec["guidance"].(string)
	if !strings.Contains(guidance, "http request attempts exhausted") {
		t.Fatalf("guidance missing real cause: %q", guidance)
	}
	for _, forbidden := range []string{"--allow-client-registration", "--adopt-legacy-provider-key", "restore original provider custody"} {
		if strings.Contains(guidance, forbidden) {
			t.Fatalf("guidance for http exhaustion must not contain %q: %q", forbidden, guidance)
		}
	}

	// A genuine custody error still emits the custody recovery flags.
	custodyLine := observeLine(errors.New("client registration requires recovery: missing key"))
	if !strings.Contains(custodyLine, "--allow-client-registration") || !strings.Contains(custodyLine, "--adopt-legacy-provider-key") {
		t.Fatalf("custody startup_recovery_required lost recovery flags: %s", custodyLine)
	}
}

// Human-readable auth failures caused by "http request attempts exhausted" are
// summarized as one count per 5 minutes instead of one line per slot.
func TestBringUpAuthFailedHttpExhaustedSummarizedPerFiveMinutes(t *testing.T) {
	now := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	tracker := newProviderBringUpTracker(300)
	var summaries []string
	tracker.exhaustedAuth = newAuthExhaustedSummary(5*time.Minute, func() time.Time { return now }, func(count int, distinctSlots int, sample []string) {
		summaries = append(summaries, fmt.Sprintf("count=%d slots=%d sample=%s", count, distinctSlots, strings.Join(sample, ",")))
	})
	t.Cleanup(tracker.shutdown)

	exhaustedErr := fmt.Errorf("provider api unreachable: %w", errors.New("http request attempts exhausted"))
	out := captureTlog(t, func() {
		for i := uint64(0); i < 250; i++ {
			display := fmt.Sprintf("proxy:198.51.100.%d:%d", (i%200)+1, 10000+i)
			tracker.authFailed(i, display, exhaustedErr, "shortly, without a restart")
		}
	})
	if strings.Contains(out, "[auth] provider") {
		t.Fatalf("expected no per-slot [auth] lines for http exhaustion, got:\n%s", out)
	}
	if len(summaries) != 0 {
		t.Fatalf("expected 0 summaries before 5m elapses, got %v", summaries)
	}

	// Advancing the clock past 5 minutes flushes the first window when the next
	// failure arrives, and shutdown flushes the second window.
	now = now.Add(5*time.Minute + time.Second)
	tracker.authFailed(250, "proxy:198.51.100.250:10250", exhaustedErr, "shortly, without a restart")
	if len(summaries) != 1 || !strings.HasPrefix(summaries[0], "count=250 slots=250 ") {
		t.Fatalf("first 5m window summary = %v, want count=250 slots=250", summaries)
	}

	tracker.shutdown()
	if len(summaries) != 2 || !strings.HasPrefix(summaries[1], "count=1 slots=1 ") {
		t.Fatalf("second window summary on shutdown = %v, want count=1 slots=1", summaries)
	}
}

// startTerminalUi must not tell the operator that the identity is incomplete or
// changed when startup_recovery_required came from http request attempts
// exhausted, and must summarize bursts per 5 minutes.
func TestStartTerminalUiHttpExhaustedSummarizedAndAccurate(t *testing.T) {
	var out, log bytes.Buffer
	now := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	ui := &startTerminalUi{
		out:     &out,
		log:     &log,
		stop:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
	close(ui.stopped)
	ui.exhaustedSummary = newAuthExhaustedSummary(5*time.Minute, func() time.Time { return now }, func(count int, _ int, _ []string) {
		ui.stateLock.Lock()
		defer ui.stateLock.Unlock()
		fmt.Fprintf(ui.out, "  ✗ %d provider auth attempts failed in the last 5m: http request attempts exhausted.\n", count)
	})

	line := `{"schema":"urnetwork-provider-diagnostics-v1","domain":"authentication","event":"startup_recovery_required","provider":1,"provider_known":true,"cause":"unknown","retry_ms":0,"guidance":"Could not reach the URnetwork API (http request attempts exhausted). Check network or proxy connectivity and proxy credentials; the provider's saved identity is intact."}` + "\n"
	for range 250 {
		if _, err := ui.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	if out.Len() != 0 {
		t.Fatalf("expected buffered 5m summary, got immediate output:\n%s", out.String())
	}

	ui.finish(fmt.Errorf("provider api unreachable: %w", errors.New("http request attempts exhausted")), false)
	got := out.String()
	if !strings.Contains(got, "250 provider auth attempts failed in the last 5m: http request attempts exhausted") {
		t.Fatalf("missing 5m summary count in terminal output:\n%s", got)
	}
	for _, wrong := range []string{"identity is incomplete", "identity in", "--allow-client-registration", "--adopt-legacy-provider-key"} {
		if strings.Contains(got, wrong) {
			t.Fatalf("terminal output for http exhaustion must not contain %q:\n%s", wrong, got)
		}
	}
}
