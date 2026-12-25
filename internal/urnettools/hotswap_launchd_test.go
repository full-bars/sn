package urnettools

import "testing"

// Under launchd the plist's KeepAlive restarts the service when the parent
// exits, so a hotswap would kill its own successor after reporting success.
func TestHotSwapPreflightDeclinesOnDarwin(t *testing.T) {
	if err := hotSwapPreflightForOS(Provider{Version: "v2026.10.20-1076956260-sn", Unit: "urnetwork.service"}, "darwin"); err != ErrHotSwapLaunchd {
		t.Fatalf("darwin preflight = %v, want ErrHotSwapLaunchd", err)
	}
	if got := hotswapDeclineReason(ErrHotSwapLaunchd); got != "launchd" {
		t.Fatalf("hotswapDeclineReason(ErrHotSwapLaunchd) = %q, want launchd", got)
	}
}
