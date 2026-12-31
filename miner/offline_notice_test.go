package miner

import (
	"encoding/json"
	"testing"
	"time"
)

func TestOfflineNoticeSignInThresholdAndRecovery(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	var logs []string
	n := &offlineNotice{
		now:    func() time.Time { return now },
		facts:  func() offlineFacts { return offlineFacts{regionSet: false, recoveryOn: false} },
		direct: func() bool { return true },
		log:    func(format string, args ...any) { logs = append(logs, format) },
	}

	n.failedAttempt(false)
	n.failedAttempt(false)
	if n.report() != nil {
		t.Fatal("notice shown before threshold")
	}
	n.failedAttempt(false)
	rep := n.report()
	if rep == nil {
		t.Fatal("notice not shown at sign-in threshold")
	}
	if len(rep.Steps) == 0 {
		t.Fatal("expected actionable steps")
	}
	count := len(logs)
	n.observe(false)
	if len(logs) != count {
		t.Fatal("notice logged more than once for one outage")
	}
	n.observe(true)
	if n.report() != nil {
		t.Fatal("notice did not clear after reconnect")
	}
}

// The snapshot carries the offline notice, so status and top can show it.
func TestNodeSnapshotCarriesOfflineNotice(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	snap := nodeSnapshot{
		Offline: &OfflineReport{
			Since:   now,
			Problem: "Sign-in to the platform failed.",
			Steps:   []OfflineStep{{Do: "Wait a few minutes first.", Reveals: "Nothing new."}},
		},
	}
	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Offline *struct {
			Problem string `json:"problem"`
			Steps   []struct {
				Do      string `json:"do"`
				Reveals string `json:"reveals"`
			} `json:"steps"`
		} `json:"offline"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Offline == nil || wire.Offline.Problem != "Sign-in to the platform failed." || len(wire.Offline.Steps) != 1 || wire.Offline.Steps[0].Reveals != "Nothing new." {
		t.Fatalf("offline notice missing from snapshot: %s", data)
	}
}
