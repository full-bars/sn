package miner

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestWriteUsageHistoryDirect(t *testing.T) {
	useRestoredCounterStore(t)
	// writeUsageHistory writes one row per hour and remembers the hour in a
	// package variable. Clear it so a repeated or shuffled run still writes.
	usageHistoryMu.Lock()
	saved := usageHistoryLastHour
	savedAccumulator := usageHistoryAccumulator
	usageHistoryAccumulator = usageHistoryTracker{}
	usageHistoryLastHour = 0
	usageHistoryMu.Unlock()
	t.Cleanup(func() {
		usageHistoryMu.Lock()
		usageHistoryLastHour = saved
		usageHistoryAccumulator = savedAccumulator
		usageHistoryMu.Unlock()
	})
	dir := t.TempDir()
	writeUsageHistory(dir, map[string]usageHistoryCounters{
		directProxyKey: {30, 0, 0, 9},
		"1":            {100, 0, 0, 0},
	}, time.Unix(1700000000, 0))
	data, err := os.ReadFile(usageHistoryPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	if row["direct_rx"] != float64(30) || row["direct_billable_tx"] != float64(9) || row["direct_tx"] != float64(0) || row["rx"] != float64(130) {
		t.Fatalf("unexpected row: %s", data)
	}
}

func TestWriteUsageHistorySamplesBeforeHourBoundary(t *testing.T) {
	useRestoredCounterStore(t)
	usageHistoryMu.Lock()
	oldHour, oldTracker := usageHistoryLastHour, usageHistoryAccumulator
	usageHistoryLastHour, usageHistoryAccumulator = 0, usageHistoryTracker{}
	usageHistoryMu.Unlock()
	t.Cleanup(func() {
		usageHistoryMu.Lock()
		usageHistoryLastHour, usageHistoryAccumulator = oldHour, oldTracker
		usageHistoryMu.Unlock()
	})
	dir := t.TempDir()
	at := time.Unix(1700000400, 0)
	writeUsageHistory(dir, map[string]usageHistoryCounters{"1": {100}, directProxyKey: {10}}, at)
	writeUsageHistory(dir, map[string]usageHistoryCounters{"1": {150}, directProxyKey: {20}}, at.Add(time.Minute))
	writeUsageHistory(dir, map[string]usageHistoryCounters{directProxyKey: {30}}, at.Add(time.Hour))
	data, err := os.ReadFile(usageHistoryPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("got %d rows", len(lines))
	}
	var row struct {
		RX       uint64 `json:"rx"`
		DirectRX uint64 `json:"direct_rx"`
	}
	if err := json.Unmarshal(lines[1], &row); err != nil {
		t.Fatal(err)
	}
	if row.RX != 180 || row.DirectRX != 30 {
		t.Fatalf("row: %+v", row)
	}
}
