package miner

import "testing"

// The three settings the control socket accepts for the metrics series cap, the scrape cache and
// the memory shed are listed as control keys, so `urnet-tools set` is not refused as unknown.
func TestControlKeysListTheMetricsAndMemShedSettings(t *testing.T) {
	for _, key := range []string{"mem_shed", "metrics_proxy_series", "metrics_cache_seconds"} {
		if !controlKeys[key] {
			t.Errorf("controlKeys has no %s entry: set would be refused and nothing would persist", key)
		}
	}
}

// A persisted value reaches the readers after a restart, when the in-process override state is
// empty and only the loaded control state holds the setting.
func TestControlLiveValueReadsThePersistedState(t *testing.T) {
	previous := globalControlState
	t.Cleanup(func() { globalControlState = previous })
	t.Cleanup(globalProxyControlState.reset)
	globalProxyControlState.reset()

	globalControlState = &controlState{values: map[string]string{
		"metrics_proxy_series":  "37",
		"metrics_cache_seconds": "0",
		"mem_shed":              "on",
	}}
	if got := metricsProxySeriesLimit(); got != 37 {
		t.Errorf("metricsProxySeriesLimit() = %d, want the persisted 37", got)
	}
	if got := metricsCacheTTL(); got != 0 {
		t.Errorf("metricsCacheTTL() = %v, want the persisted 0", got)
	}
	if got := memShedMode(); got != memShedOn {
		t.Errorf("memShedMode() = %v, want the persisted on", got)
	}

	globalControlState = &controlState{values: map[string]string{}}
	globalProxyControlState.set("metrics_proxy_series", "all")
	if got := metricsProxySeriesLimit(); got != -1 {
		t.Errorf("without a persisted value the in-process override must still apply, got %d", got)
	}
}
