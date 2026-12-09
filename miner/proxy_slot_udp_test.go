package miner

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// testProxySlotUdpSettings is a slot's pacing with no jitter and short waits, so
// a test never sleeps on the production schedule.
func testProxySlotUdpSettings() *proxySlotUdpSettings {
	return &proxySlotUdpSettings{
		ReprobeTimeout:                10 * time.Millisecond,
		ReprobeMaxTimeout:             40 * time.Millisecond,
		NotSupportedReprobeTimeout:    10 * time.Millisecond,
		NotSupportedReprobeMaxTimeout: 40 * time.Millisecond,
		FirstProbeJitter:              0,
		OptimisticFlowCap:             proxySlotUdpOptimisticFlowCap,
		OptimisticSetupTimeout:        proxySlotUdpOptimisticSetupTimeout,
	}
}

// testSlotUdp is a slot udp manager for a test, with its verdict settled before
// it is returned: the check starts at slot start, so the helper waits for the
// optimistic window to end.
func testSlotUdp(t *testing.T, proxySettings *connect.ProxySettings) *proxySlotUdp {
	t.Helper()
	slotUdp := newTestSlotUdp(t, proxySettings)
	if slotUdp != nil {
		waitSlotUdpChecked(t, slotUdp)
	}
	return slotUdp
}

// newTestSlotUdp is a slot udp manager whose first check has not answered yet.
func newTestSlotUdp(t *testing.T, proxySettings *connect.ProxySettings) *proxySlotUdp {
	t.Helper()
	if proxySettings == nil {
		return nil
	}
	slotUdp := newProxySlotUdp(context.Background(), proxySettings, testProxySlotUdpSettings(), globalProxyUDPCheck, nil)
	t.Cleanup(slotUdp.close)
	return slotUdp
}

// waitSlotUdpChecked waits for the slot's first check to end.
func waitSlotUdpChecked(t *testing.T, slotUdp *proxySlotUdp) (proxySlotUdpMode, proxyUDPStatus) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mode, verdict := slotUdp.currentMode()
		if mode != proxySlotUdpOptimistic {
			return mode, verdict
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot's udp check never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

// proxiedUdpSettingsWithSlotUdp is a proxied exit's udp settings around a slot
// manager whose check has not answered yet, built the way
// providerSlotDialSettings builds them for a slot.
func proxiedUdpSettingsWithSlotUdp(t *testing.T, proxySettings *connect.ProxySettings, slotUdp *proxySlotUdp) *connect.UdpBufferSettings {
	t.Helper()
	dialContextSettings := providerSlotDialSettings(nil, proxySettings, &bandwidth.ProxyBandwidth{}, proxySettings.Address, slotUdp)
	udpSettings := connect.DefaultLocalUserNatSettings().UdpBufferSettings
	udpSettings.ProxySettings = proxySettings
	udpSettings.DialContextSettings = dialContextSettings
	return udpSettings
}
