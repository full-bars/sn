package miner

import (
	"errors"
	"strings"
	"testing"
)

// The slot's operator report keeps a raw dial error out of the log, since the
// error can quote the proxy address. The slot's own reasons and the SOCKS5
// replies stay readable.
func TestProxySlotUdpLogCauseRedactsDialErrors(t *testing.T) {
	const secret = "test-only-proxy-secret"
	raw := errors.New("dial failed: socks5://alice:" + secret + "@127.0.0.1:1080/path")
	if got := proxySlotUdpLogCause(raw); strings.Contains(got, secret) || strings.Contains(got, "/path") || strings.Contains(got, "dial failed") {
		t.Fatalf("the log cause leaked the raw error: %q", got)
	}
	if got := proxySlotUdpLogCause(&socks5ReplyError{Reply: 0x07}); !strings.Contains(got, "command not supported") {
		t.Fatalf("a SOCKS5 reply was hidden: %q", got)
	}
	if got := proxySlotUdpLogCause(errProxySlotUdpTcpOnly); got != errProxySlotUdpTcpOnly.Error() {
		t.Fatalf("the slot's own reason was hidden: %q", got)
	}
}
