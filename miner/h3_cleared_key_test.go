package miner

import "testing"

// TestH3ClearedKeyMatchesRestart checks that unsetting h3 applies the mode a
// restart would settle on.
func TestH3ClearedKeyMatchesRestart(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", shortStateDir(t))
	t.Setenv("URNETWORK_H3", "")
	oldStatus, oldApplied := currentProxyResolution(), h3AppliedSetting.Load()
	t.Cleanup(func() {
		proxyResolutionStatus.Store(oldStatus)
		h3AppliedSetting.Store(oldApplied)
	})

	for _, tc := range []struct {
		name       string
		resolution int32
		want       h3Mode
	}{
		{"direct-only", proxyResolutionZeroValid, h3ModeOn},
		{"with proxies", proxyResolutionOK, h3ModeDirect},
	} {
		proxyResolutionStatus.Store(tc.resolution)
		if err := applyControlLiveDefault("h3"); err != nil {
			t.Fatal(err)
		}
		if got := h3AppliedSetting.Load(); got == nil || got.Mode != tc.want {
			t.Errorf("%s: cleared h3 applied %v, want mode %v", tc.name, got, tc.want)
		}
	}
}
