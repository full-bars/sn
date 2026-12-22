package miner

// proxy_v6_staged_probe.go - run the staged IPv6 and IPv6 UDP measurement for
// one registered v6 pin probe.
//
// The older single-round probe (proxy_v6_probe_staged.go) decides yes from a
// TLS handshake over the proxy and knows nothing about UDP. Slots run the
// staged measurement here instead: Stage 1 classifies IPv6 reachability,
// Stage 2 learns the IPv6 TCP exit, and Stage 3 checks the IPv6 UDP relay,
// each with its own budget. The result is recorded in the v6 ledger so the
// pin and later checks read one answer per proxy.

import (
	"context"
	"time"
)

func runV6StagedProbe(ctx context.Context, settings v6ProbeSettings) v6ProbeRound {
	if settings.proxy == nil {
		return v6ProbeRound{verdict: v6Unknown}
	}
	now := settings.now
	if now.IsZero() {
		now = time.Now()
	}
	dispatchRef := settings.nowRef
	if dispatchRef.IsZero() {
		dispatchRef = proxyIPv6StageNow()
	}
	// Stages 1, 2 and 3 each get their own 15 second budget inside
	// runProxyIPv6Stage, bounded here by a 45 second cap and the parent
	// context.
	stageCtx, cancel := context.WithTimeout(ctx, 3*udpCheckOverallLimit)
	defer cancel()
	if evidence, ok := globalProxyUDPCheck.ipv4UDPEvidenceFor(settings.proxy.Key(), now); ok {
		stageCtx = withIPv4UDPEvidence(stageCtx, evidence)
	}
	// Include the wait from dispatch, including store lock waits and probe
	// setup, in the stage's freshness clock.
	stageCtx = withProxyIPv6StageBase(stageCtx, now, dispatchRef)
	dials := defaultProxyIPv6Dials()
	if settings.dials != nil {
		dials = *settings.dials
	}
	result, ok := runProxyIPv6Stage(stageCtx, settings.proxy, settings.previous, now, dials)
	if !ok {
		return v6ProbeRound{verdict: v6Unknown}
	}
	if result.Status == proxyIPv6Yes {
		if settings.v6Target.host == "" || settings.dialProxy == nil {
			return v6ProbeRound{verdict: v6Unknown}
		}
		if attempt := runV6PlatformTLSAttempt(ctx, settings); attempt.stage != socksStageDone {
			// Public resolver targets alone do not prove the proxy reaches the
			// registered platform host, so a failed platform check cannot enable
			// the pin.
			return v6ProbeRound{verdict: v6Unknown}
		}
	}
	return v6ProbeRound{
		verdict:  v6VerdictFromProxyStatus(result.Status),
		measured: true,
		result:   &result,
	}
}

// ipv4UDPEvidenceFor returns the identity's cached IPv4 UDP verdict as live
// proof for the IPv6 stages only while it is younger than five minutes (or
// its own status lifetime, whichever is shorter). The expiry is carried into
// the stage so it is rechecked at every negative decision.
func (self *proxyUDPCheckStore) ipv4UDPEvidenceFor(key string, now time.Time) (ipv4UDPEvidence, bool) {
	if self == nil {
		return ipv4UDPEvidence{}, false
	}
	self.mu.Lock()
	defer self.mu.Unlock()
	entry := self.cachedEntryLocked(key)
	if entry == nil || entry.done != nil || entry.at.IsZero() || entry.at.After(now) {
		return ipv4UDPEvidence{}, false
	}
	age := now.Sub(entry.at)
	proofTTL := min(proxyUDPTTL(entry.result.Status), proxyIPv4UDPProofMaxAge)
	if age >= proofTTL {
		return ipv4UDPEvidence{}, false
	}
	return ipv4UDPEvidence{
		status:           entry.result.Status,
		relayUnavailable: entry.result.relayUnavailable,
		expires:          entry.at.Add(proofTTL),
	}, true
}
