package urnettools

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Saved rows are inventory. Running and up count only what the running
// provider confirms, a stopped provider runs nothing, and a trim placeholder
// with a parked cell stays a placeholder.
func TestProxyDoctorSeparatesSavedFromRunning(t *testing.T) {
	stateDir := t.TempDir()
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version": 2,
		"proxies": map[string]any{
			"192.0.2.1:1080": map[string]any{"id": 1, "health": "up"},
			"192.0.2.2:1080": map[string]any{"id": 2, "health": "up"},
			"192.0.2.3:1080": map[string]any{"id": 3, "last_launch_error": "held by trim cap 2"},
		},
	})
	previous := doctorLiveCellsFn
	t.Cleanup(func() { doctorLiveCellsFn = previous })
	report := func(running *bool, cells map[int]ProxyCellDetail, err error) *ProxyDoctorReport {
		t.Helper()
		doctorLiveCellsFn = func(Provider) (map[int]ProxyCellDetail, error) { return cells, err }
		target := doctorTargetInfo{stateDir: stateDir}
		if running != nil {
			target.provider = &Provider{StateDir: stateDir, Running: *running}
		}
		r, buildErr := buildProxyDoctorReport(target, time.Unix(0, 0))
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		return r
	}
	yes, no := true, false

	r := report(&no, nil, nil)
	if r.RunningCount != 0 || r.UpCount != 0 || r.SavedCount != 2 {
		t.Errorf("stopped: running %d up %d saved %d, want 0/0/2", r.RunningCount, r.UpCount, r.SavedCount)
	}

	// proxy 2 was removed, and the trim capped one has a parked cell
	r = report(&yes, map[int]ProxyCellDetail{
		1: {Index: 1, State: ProxyCellUp},
		3: {Index: 3, State: ProxyCellParked},
	}, nil)
	if r.RunningCount != 1 || r.UpCount != 1 || r.NotUpCount != 0 || r.SavedCount != 2 {
		t.Errorf("live: running %d up %d not up %d saved %d, want 1/1/0/2", r.RunningCount, r.UpCount, r.NotUpCount, r.SavedCount)
	}

	// no discovered provider, and a socket that rejects the question
	r = report(nil, nil, errors.New("unknown command"))
	if r.CountsNote == "" {
		t.Error("unverified counts have no note")
	}
}

// Ten saved up rows behind a stopped provider are inventory, not ten running or
// ten up, and a "not running" row does not increment running either.
func TestProxyDoctorStoppedSavedUpIsNotRunning(t *testing.T) {
	stateDir := t.TempDir()
	proxies := map[string]any{}
	for i := 1; i <= 10; i++ {
		proxies[fmt.Sprintf("192.0.2.%d:1080", i)] = map[string]any{"id": i, "health": "up"}
	}
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version": 2,
		"proxies": proxies,
	})
	previous := doctorLiveCellsFn
	t.Cleanup(func() { doctorLiveCellsFn = previous })
	target := doctorTargetInfo{stateDir: stateDir, provider: &Provider{StateDir: stateDir, Running: false}}
	r, err := buildProxyDoctorReport(target, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if r.RunningCount != 0 || r.UpCount != 0 || r.SavedCount != 10 {
		t.Errorf("stopped: running %d up %d saved %d, want 0/0/10", r.RunningCount, r.UpCount, r.SavedCount)
	}
	var out bytes.Buffer
	r.Traffic = &ProxyDoctorTraffic{Status: "unknown"}
	if err := writeProxyDoctorText(&out, r); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Saved proxies:    10") || !strings.Contains(out.String(), "Running proxies:  0 (0 up, 0 not up)") {
		t.Errorf("text report does not separate saved from running:\n%s", out.String())
	}

	// A row marked "not running" is not running while the provider is live but
	// omits it from the cell detail.
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version": 2,
		"proxies": map[string]any{
			"192.0.2.12:1080": map[string]any{"id": 1, "health": "not running"},
		},
	})
	doctorLiveCellsFn = func(Provider) (map[int]ProxyCellDetail, error) { return map[int]ProxyCellDetail{}, nil }
	target.provider = &Provider{StateDir: stateDir, Running: true}
	r, err = buildProxyDoctorReport(target, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if r.RunningCount != 0 || r.UpCount != 0 {
		t.Errorf("not running row: running %d up %d, want 0/0", r.RunningCount, r.UpCount)
	}
}
