package urnettools

import "testing"

// Under launchd the plist's KeepAlive restarts the service when the parent
// exits, so a hotswap would kill its own successor after reporting success.
// On FreeBSD the rc script's daemon(8) owns the pidfile and the log, so a
// handoff leaves the successor outside it.
func TestHotSwapPreflightDeclinesOnLaunchdAndFreeBSD(t *testing.T) {
	if err := hotSwapPreflightForOS(Provider{Version: "v2026.10.20-1076956260-sn", Unit: "urnetwork.service"}, "darwin"); err != ErrHotSwapLaunchd {
		t.Fatalf("darwin preflight = %v, want ErrHotSwapLaunchd", err)
	}
	if got := hotswapDeclineReason(ErrHotSwapLaunchd); got != "launchd" {
		t.Fatalf("hotswapDeclineReason(ErrHotSwapLaunchd) = %q, want launchd", got)
	}
	if err := hotSwapPreflightForOS(Provider{Version: "v2026.10.20-1076956260-sn", Unit: "urnetwork.service"}, "freebsd"); err != ErrHotSwapFreeBSD {
		t.Fatalf("freebsd preflight = %v, want ErrHotSwapFreeBSD", err)
	}
	if got := hotswapDeclineReason(ErrHotSwapFreeBSD); got != "freebsd" {
		t.Fatalf("hotswapDeclineReason(ErrHotSwapFreeBSD) = %q, want freebsd", got)
	}
}
