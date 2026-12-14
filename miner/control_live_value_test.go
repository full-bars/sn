package miner

import (
	"errors"
	"os"
	"testing"
	"time"
)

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

// Changing or clearing mem_shed via the control socket must poke the proxy
// reloader so excluded proxies restart (or a standing cap applies) without
// waiting for another event, while other keys in the same case do not reload.
func TestControlMemShedTriggersProxyReload(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	t.Cleanup(globalProxyControlState.reset)
	globalProxyControlState.reset()

	reloadPath, err := proxyReloadPath()
	if err != nil {
		t.Fatalf("proxyReloadPath: %v", err)
	}
	clearTrigger := func() {
		lastReloadTriggerTime.Lock()
		lastReloadTriggerTime.ts = time.Time{}
		lastReloadTriggerTime.pending = false
		lastReloadTriggerTime.Unlock()
		_ = os.Remove(reloadPath)
	}
	hasTrigger := func() bool {
		_, err := os.Stat(reloadPath)
		return err == nil
	}

	clearTrigger()
	if err := applyControlLiveSideEffect("metrics_cache_seconds", "0"); err != nil {
		t.Fatalf("set metrics_cache_seconds: %v", err)
	}
	if hasTrigger() {
		t.Fatalf("metrics_cache_seconds unexpectedly triggered a proxy reload")
	}

	for _, val := range []string{"on", "off"} {
		clearTrigger()
		if err := applyControlLiveSideEffect("mem_shed", val); err != nil {
			t.Fatalf("set mem_shed=%s: %v", val, err)
		}
		if !hasTrigger() {
			t.Fatalf("set mem_shed=%s did not trigger a proxy reload", val)
		}
	}

	clearTrigger()
	if err := applyControlLiveDefault("mem_shed"); err != nil {
		t.Fatalf("clear mem_shed: %v", err)
	}
	if !hasTrigger() {
		t.Fatalf("clear mem_shed did not trigger a proxy reload")
	}
}

// A mem_shed=on set whose persistence fails must never expose "on" to live
// readers (such as memShedMode) during the persist window.
func TestControlSetMemShedDoesNotExposeUncommittedValue(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	prevControl := globalControlState
	prevPersist := persistControlStateEnvelopeFn
	t.Cleanup(func() {
		globalControlState = prevControl
		persistControlStateEnvelopeFn = prevPersist
		globalProxyControlState.reset()
	})
	globalProxyControlState.reset()

	state := newControlState()
	globalControlState = state

	var sawDuringPersist memShedModeKind
	persistControlStateEnvelopeFn = func(env controlStateEnvelope) error {
		sawDuringPersist = memShedMode()
		return errors.New("disk full")
	}

	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "mem_shed", Value: "on"})
	if resp.OK {
		t.Fatalf("expected set to fail when persist fails")
	}
	if sawDuringPersist == memShedOn {
		t.Fatalf("memShedMode() observed uncommitted 'on' during failing persist")
	}
	if got := memShedMode(); got != memShedShadow {
		t.Fatalf("memShedMode() after failed persist = %v, want shadow", got)
	}

	// Once persistence succeeds, the new value is published and visible.
	persistControlStateEnvelopeFn = persistControlStateEnvelope
	resp = handleControlRequest(state, controlRequest{Cmd: "set", Key: "mem_shed", Value: "on"})
	if !resp.OK {
		t.Fatalf("expected set to succeed: %+v", resp)
	}
	if got := memShedMode(); got != memShedOn {
		t.Fatalf("memShedMode() after committed set = %v, want on", got)
	}
}
