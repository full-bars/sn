package miner

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// testSlotUdp is a slot udp manager for a test, with its verdict settled before
// it is returned. The check is demand-driven (proxy_slot_udp.go), so the helper
// asks for it and waits: a test then dials against the settled mode instead of
// racing the first check.
func testSlotUdp(t *testing.T, proxySettings *connect.ProxySettings) *proxySlotUdp {
	t.Helper()
	slotUdp := newTestSlotUdp(t, proxySettings)
	if slotUdp != nil {
		waitSlotUdpChecked(t, slotUdp)
	}
	return slotUdp
}

// newTestSlotUdp is a slot udp manager whose first check has not run yet.
func newTestSlotUdp(t *testing.T, proxySettings *connect.ProxySettings) *proxySlotUdp {
	t.Helper()
	if proxySettings == nil {
		return nil
	}
	slotUdp := newProxySlotUdp(context.Background(), proxySettings, defaultProxySlotUdpSettings(), globalProxyUDPCheck, nil)
	t.Cleanup(slotUdp.close)
	return slotUdp
}

// waitSlotUdpChecked asks for the slot's check and waits for it to end.
func waitSlotUdpChecked(t *testing.T, slotUdp *proxySlotUdp) (proxySlotUdpMode, proxyUDPStatus) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mode, verdict := slotUdp.currentMode()
		if mode != proxySlotUdpChecking {
			return mode, verdict
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot's udp check never finished")
		}
		slotUdp.demandCheck()
		time.Sleep(time.Millisecond)
	}
}

// proxiedUdpSettingsWithSlotUdp is a proxied exit's udp settings around a slot
// manager whose check has not run yet, built the way providerSlotDialSettings
// builds them for a slot.
func proxiedUdpSettingsWithSlotUdp(t *testing.T, proxySettings *connect.ProxySettings, slotUdp *proxySlotUdp) *connect.UdpBufferSettings {
	t.Helper()
	dialContextSettings := providerSlotDialSettings(nil, proxySettings, &bandwidth.ProxyBandwidth{}, proxySettings.Address, slotUdp)
	udpSettings := connect.DefaultLocalUserNatSettings().UdpBufferSettings
	udpSettings.ProxySettings = proxySettings
	udpSettings.DialContextSettings = dialContextSettings
	return udpSettings
}
