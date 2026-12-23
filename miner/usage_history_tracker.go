package miner

import (
	"strconv"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// usageHistoryEntries reads what usage history counts from the run's bandwidth
// registry. The registry keeps one counter per proxy identity, and the direct
// slot at index 0, for the whole run, so a proxy that leaves and returns keeps
// its entry here whatever proxy.state calls it, and bytes it counted on its way
// out are still read. The registry index is the key for that reason.
//
// Only this process's bytes are returned: a counter's totals seeded from the
// persisted store or imported at a hot swap were counted by an earlier process.
func usageHistoryEntries(counters map[int]*bandwidth.ProxyBandwidth) map[string]usageHistoryCounters {
	entries := make(map[string]usageHistoryCounters, len(counters))
	for index, bw := range counters {
		key := strconv.Itoa(index)
		if index == 0 {
			key = directProxyKey
		}
		billableRx, billableTx, totalRx, totalTx := bw.LocalBytes()
		entries[key] = usageHistoryCounters{totalRx, totalTx, billableRx, billableTx}
	}
	return entries
}

// usageHistoryTracker accumulates traffic across observations of its entries.
// The caller serializes observations with usageHistoryMu.
type usageHistoryCounters [4]uint64
type usageHistoryTracker struct {
	previous      map[string]usageHistoryCounters
	total, direct usageHistoryCounters
}

func (t *usageHistoryTracker) observe(entries map[string]usageHistoryCounters, isDirect func(string) bool) {
	if t.previous == nil {
		t.previous = make(map[string]usageHistoryCounters)
	}
	for key, current := range entries {
		previous, present := t.previous[key]
		for i, value := range current {
			delta := value
			if present && value >= previous[i] {
				delta = value - previous[i]
			}
			t.total[i] += delta
			if isDirect(key) {
				t.direct[i] += delta
			}
		}
		t.previous[key] = current
	}
}
