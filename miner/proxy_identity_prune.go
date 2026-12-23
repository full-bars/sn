package miner

// desiredAddressesForPruning is a variable so a test can change the pool while
// the prune reads it.
var desiredAddressesForPruning = desiredAddressesForHistoryPruning

// proxyLaunchRecords names the proxies that hold a source tag or an h3 launch
// record. The direct slot has neither: it has no proxy settings, so nothing
// tags it and noteH3Launch records nothing for it.
type proxyLaunchRecords struct {
	sources  []string
	launches []string
}

func listProxyLaunchRecords() (records proxyLaunchRecords) {
	scoutSources.Range(func(k, _ any) bool {
		if key, ok := k.(string); ok {
			records.sources = append(records.sources, key)
		}
		return true
	})
	h3LaunchMutex.Lock()
	defer h3LaunchMutex.Unlock()
	for key := range h3LaunchEligible {
		records.launches = append(records.launches, key)
	}
	return records
}

// pruneProxyLaunchRecords drops the records of each listed proxy that is neither
// wanted nor running. Without this a pool fed from URL lists grows them by every
// proxy it ever launched. A running proxy keeps both: a slot that left the pool
// still uses them while it shuts down.
//
// The records must be listed before keepAddrs is read. A proxy is in the pool
// before it is tagged, so a proxy added during the prune is not listed, or is
// found in the pool. A slot publishes its counters before it records its h3
// launch.
func pruneProxyLaunchRecords(records proxyLaunchRecords, keepAddrs map[string]bool) {
	running := proxyEarnBandwidthSnapshot()
	gone := func(key string) bool {
		return !keepAddrs[key] && running[key] == nil
	}
	for _, key := range records.sources {
		if gone(key) {
			scoutSources.Delete(key)
		}
	}
	for _, key := range records.launches {
		if gone(key) {
			forgetH3Launch(key)
		}
	}
}
