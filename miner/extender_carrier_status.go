package miner

import (
	"sync"

	"github.com/urnetwork/sdk"
)

// The miner sees its extender only through the sdk's status updates. Each one
// is read as the set of carriers bound now, for the carrier summary.

type extenderCarrierFeed struct {
	summary *extenderCarrierSummary

	mu sync.Mutex
	// owner is the listener of the slot that runs the extender. The other
	// slots report it off and are not read.
	owner    *providerExtenderStatusListener
	switches extenderCarrierConfig
}

var extenderCarriers = &extenderCarrierFeed{summary: newExtenderCarrierSummary(nil, nil)}

func (f *extenderCarrierFeed) observe(listener *providerExtenderStatusListener, status *sdk.ExtenderProvideStatus) {
	if status == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// A role without tcp 443 reads as not enabled and keeps its listen error.
	// Without one, not enabled is a role that was turned off.
	if !status.Enabled && status.ListenError == "" {
		f.retireLocked(listener)
		return
	}
	// no carrier and no failure: the role has no outcome yet
	if !status.Listening && status.ListenError == "" && status.DnsPorts == "" && !status.WebRtcCarrier {
		return
	}
	// a carrier switched off by the operator was not lost
	switches := extenderCarrierConfigFromState(globalControlState)
	if f.owner != nil && switches != f.switches {
		f.summary.forget()
	}
	f.owner, f.switches = listener, switches
	f.summary.observe(func() (map[string]bool, map[string]bool, bool) {
		up, failed := extenderCarriersFromStatus(status, switches)
		return up, failed, true
	})
}

// retire drops the known states when the slot that runs the extender ends.
func (f *extenderCarrierFeed) retire(listener *providerExtenderStatusListener) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retireLocked(listener)
}

func (f *extenderCarrierFeed) retireLocked(listener *providerExtenderStatusListener) {
	if f.owner == nil || f.owner != listener {
		return
	}
	f.owner = nil
	f.summary.forget()
}

func extenderCarriersFromStatus(status *sdk.ExtenderProvideStatus, switches extenderCarrierConfig) (map[string]bool, map[string]bool) {
	errs := listenCarrierErrors(status.ListenError)
	failed := map[string]bool{
		"tcp 443":  errs["tcp"] != "",
		"udp 443":  errs["quic"] != "",
		"udp 4053": errs["dns"] != "",
	}
	// not enabled: the role is off for want of tcp 443 and binds nothing
	if !status.Enabled {
		return map[string]bool{}, failed
	}
	return map[string]bool{
		"tcp 443":  switches.tcp443 && status.Listening && errs["tcp"] == "",
		"udp 443":  switches.udp443 && errs["quic"] == "",
		"udp 4053": switches.udp4053 && dnsPortsContain(status.DnsPorts, "4053"),
		"udp 53":   switches.udp53 && dnsPortsContain53(status.DnsPorts),
		"webrtc":   status.WebRtcCarrier,
	}, failed
}

// flushExtenderCarrierSummary writes the pending carrier counts before an exit.
func flushExtenderCarrierSummary() {
	extenderCarriers.summary.flush()
}
