package miner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A panic in a slot's udp check loop ends that loop only, with a logged stack.
func TestProxySlotUdpRunPanicIsContained(t *testing.T) {
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPNoRelay}
	})
	logged := make(chan string, 1)
	original := importantLogHook
	importantLogHook = func(line string) {
		select {
		case logged <- line:
		default:
		}
	}
	t.Cleanup(func() { importantLogHook = original })

	slotUdp := newProxySlotUdp(
		context.Background(),
		&connect.ProxySettings{Network: "tcp", Address: "198.51.100.20:1080"},
		&proxySlotUdpSettings{},
		store,
		func(proxySlotUdpMode, error, time.Duration) { panic("report exploded") },
	)
	line := <-logged
	if !strings.Contains(line, "report exploded") && !strings.Contains(line, "proxy-slot-udp") {
		t.Fatalf("log = %q", line)
	}
	// the loop's own defer ran, so close does not hang
	slotUdp.close()
}
