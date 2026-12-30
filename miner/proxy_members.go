package miner

import "time"

// proxy.state keeps a row, with its last grade, for every proxy it has ever
// seen. A URL sourced pool rotates, so most rows can belong to proxies this run
// never launched. This file is the one rule for which rows are part of the pool
// and what state each one is in. The status counters and the top grid both read
// it, so they cannot disagree.

// proxyMember is one identity of the pool as this run sees it.
type proxyMember struct {
	bucket    string // a proxyPoolHealth value
	heldUntil time.Time
}

// proxyRunMembers returns the identities this run counts, the direct slot
// included when it was launched or observed. A member is an identity that was
// launched or observed in this run, or is held back by the trim cap. A saved
// grade alone does not make a row a member.
func proxyRunMembers(state *ProxyState, now time.Time) map[string]proxyMember {
	evidence := proxyLiveHealthEvidenceFn()
	running := map[string]struct{}{}
	for _, key := range controlRuntime.runningKeySnapshot() {
		if key != "" {
			running[key] = struct{}{}
		}
	}
	configured := configuredProxyKeys()
	isConfigured := func(key string) bool {
		if configured == nil {
			return true // not resolved yet, so no row can be ruled out
		}
		_, ok := configured[key]
		return ok
	}
	desired, cap, _, ok := currentTrimSelection()
	trimmed := ok && 0 < cap && cap < desired

	observed := func(ev proxyLiveEvidence, downSince time.Time) proxyMember {
		if !ev.HeldUntil.IsZero() {
			return proxyMember{bucket: proxyPoolHealthHeld, heldUntil: ev.HeldUntil}
		}
		bucket := proxyPoolMemberBucket(ev.Health)
		// the same age rule that `proxy remove-dead` uses
		if bucket == proxyPoolHealthDegraded && !downSince.IsZero() && now.Sub(downSince) >= proxyInactiveAfter {
			bucket = proxyPoolHealthDead
		}
		return proxyMember{bucket: bucket}
	}

	members := map[string]proxyMember{}
	for key, entry := range state.Proxies {
		_, isRunning := running[key]
		// A configured identity is in the pool even when it is not running
		// (parked by the trim cap). An identity that was removed from every
		// source is not, even if this run still holds health evidence for it.
		if key != directProxyKey && !isRunning && !isConfigured(key) {
			continue
		}
		// The trim cap holds proxies back on purpose, so they are parked.
		if trimmed && key != directProxyKey && !isRunning && isConfigured(key) {
			members[key] = proxyMember{bucket: proxyPoolHealthParked}
			continue
		}
		if ev, ok := evidence[key]; ok {
			downSince := ev.DownSince
			if downSince.IsZero() {
				downSince, _ = time.Parse(time.RFC3339, entry.DownSince)
			}
			members[key] = observed(ev, downSince)
			continue
		}
		if isRunning {
			// launched this run, no health observation yet
			members[key] = proxyMember{bucket: proxyPoolHealthConnecting}
		}
	}
	for key, ev := range evidence {
		if _, known := state.Proxies[key]; !known {
			if key != directProxyKey && !isConfigured(key) {
				continue
			}
			members[key] = observed(ev, ev.DownSince)
		}
	}
	return members
}
