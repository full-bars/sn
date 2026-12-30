package miner

import (
	"testing"

	"github.com/urnetwork/sdk"
)

func useCarrierSummaryHarness(t *testing.T) *summaryHarness {
	t.Helper()
	h := newSummaryHarness()
	old := extenderCarriers
	extenderCarriers = &extenderCarrierFeed{summary: h.summary}
	t.Cleanup(func() { extenderCarriers = old })
	return h
}

func servingStatus() *sdk.ExtenderProvideStatus {
	return &sdk.ExtenderProvideStatus{Enabled: true, Listening: true, DnsPorts: "4053, 53", WebRtcCarrier: true}
}

const carrierLine = " [extender] carrier changes in the last 5 minutes: "

func TestExtenderCarrierStatusCountsEachTransport(t *testing.T) {
	h := useCarrierSummaryHarness(t)
	direct := &providerExtenderStatusListener{}
	extenderCarriers.observe(direct, servingStatus())
	lost := servingStatus()
	lost.DnsPorts = "4053"
	lost.WebRtcCarrier = false
	lost.ListenError = "quic: the carrier stopped serving"
	extenderCarriers.observe(direct, lost)
	extenderCarriers.observe(direct, servingStatus())
	h.summary.flush()
	h.wantLines(t, "🌉✅"+carrierLine+"udp 443 lost 1, recovered 1 (up now); udp 53 lost 1, recovered 1 (up now); webrtc lost 1, recovered 1 (up now).\n")
}

// The sdk reports a role without tcp 443 as not enabled. That is a loss.
func TestExtenderCarrierStatusCountsTcpUnavailable(t *testing.T) {
	h := useCarrierSummaryHarness(t)
	direct := &providerExtenderStatusListener{}
	status := &sdk.ExtenderProvideStatus{Enabled: true, Listening: true}
	extenderCarriers.observe(direct, status)
	extenderCarriers.observe(direct, &sdk.ExtenderProvideStatus{ListenError: "tcp: address already in use"})
	h.summary.flush()
	h.wantLines(t, "🌉⚠️"+carrierLine+"tcp 443 lost 1, recovered 0 (down now); udp 443 lost 1, recovered 0 (down now).\n")
}

func TestExtenderCarrierStatusIgnoresOffAndOtherSlots(t *testing.T) {
	h := useCarrierSummaryHarness(t)
	direct, proxy := &providerExtenderStatusListener{}, &providerExtenderStatusListener{}
	extenderCarriers.observe(direct, servingStatus())
	// a proxy slot runs no extender and must not reset the direct slot's
	extenderCarriers.observe(proxy, &sdk.ExtenderProvideStatus{})
	extenderCarriers.observe(direct, &sdk.ExtenderProvideStatus{Enabled: true})
	// turned off on purpose, then on again with a port still unbound
	extenderCarriers.observe(direct, &sdk.ExtenderProvideStatus{})
	again := servingStatus()
	again.DnsPorts = ""
	extenderCarriers.observe(direct, again)
	extenderCarriers.retire(direct)
	h.summary.close()
	h.wantLines(t)
}

func TestExtenderCarrierStatusSwitchedOffIsNotALoss(t *testing.T) {
	h := useCarrierSummaryHarness(t)
	direct := &providerExtenderStatusListener{}
	extenderCarriers.observe(direct, servingStatus())
	t.Setenv("URNETWORK_EXTENDER_UDP53", "off")
	status := servingStatus()
	status.DnsPorts = "4053"
	extenderCarriers.observe(direct, status)
	h.summary.close()
	h.wantLines(t)
}

// The slot's status listener is what feeds the summary.
func TestExtenderCarrierStatusComesFromTheListener(t *testing.T) {
	h := useCarrierSummaryHarness(t)
	listener := newProviderExtenderStatusListener(nil, 0, "")
	t.Cleanup(func() { retireProviderExtenderObservation(listener) })
	listener.ExtenderProvideStatusChanged(&sdk.ExtenderProvideStatus{Enabled: true, Listening: true})
	listener.ExtenderProvideStatusChanged(&sdk.ExtenderProvideStatus{ListenError: "tcp: address already in use"})
	listener.ExtenderProvideStatusChanged(&sdk.ExtenderProvideStatus{Enabled: true, Listening: true})
	h.summary.flush()
	h.wantLines(t, "🌉✅"+carrierLine+"tcp 443 lost 1, recovered 1 (up now); udp 443 lost 1, recovered 1 (up now).\n")
}
