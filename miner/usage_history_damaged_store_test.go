package miner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A damaged counter store is replaced by the next flush, so its totals are gone
// and the series starts over. History must go on from there, not stop until the
// next restart.
func TestUsageHistoryGoesOnAfterADamagedCounterStore(t *testing.T) {
	for _, test := range []struct {
		name    string
		store   string
		written bool
	}{
		{"cut off", `{"version":1,"prox`, true},
		{"no version", `{}`, true},
		// a flush leaves this store alone, so its totals can still come back
		{"newer version", `{"version":999}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			newUsageFeedFixture(t)
			path := filepath.Join(t.TempDir(), metricsCounterStoreName)
			if err := os.WriteFile(path, []byte(test.store), 0o600); err != nil {
				t.Fatal(err)
			}
			metricsCounters = newUsageFeedStore(path)
			if err := metricsCounters.restore(); err == nil {
				t.Fatal("restore accepted a store it cannot read")
			}
			dir := t.TempDir()
			writeUsageHistory(dir, map[string]usageHistoryCounters{"1": {7}}, time.Unix(1700000000, 0))
			data, err := os.ReadFile(usageHistoryPath(dir))
			if written := err == nil; written != test.written {
				t.Fatalf("history row written = %t, want %t", written, test.written)
			}
			if test.written && !strings.Contains(string(data), `"rx":7,`) {
				t.Fatalf("row = %s, want rx 7", data)
			}
		})
	}
}
