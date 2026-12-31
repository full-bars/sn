package miner

import (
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
