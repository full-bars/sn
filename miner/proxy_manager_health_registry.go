package miner

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// proxy_manager_health_registry.go replaces the P1(a) no-op health seams with
// the health registry the reaper and trim read, and drives the v33 health log
// files (proxy_manager_health_log.go).
//
// v33's registry is connect's own (`connect.ProxyHealthByKey`,
// `connect.ProxyHealthReportFrom`), fed by the client strategy's per-proxy
// connection state. The pinned full-bars/connect does not export those, so the
// port keeps the same shape and keying (identity key, see
// connect.ProxySettings.Key) and fills it from what the miner can actually
// observe:
//
//   - the auth path (noteProviderAuthSuccess / noteProviderAuthFailure): a
//     proxy that just authenticated is "connecting"; one that just failed is
//     not, so the URL reaper stops shielding it from demotion;
//   - the transport path (proxy_transport_health.go): a live slot's provider
//     transport is watched. Only a connected transport marks an identity "up",
//     and a lost connection marks it down and counts in TransportDrops;
//   - the persisted proxy.state health, seeded at manager start and overlaid
//     after each health cycle, so health survives a restart exactly as v33's
//     state write does.
//
// Behavior wired by this file (v33 parity):
//
//   - liveProxyHealthByKey now returns the registry snapshot, so
//     proxyHeldOrConnecting shields a live proxy from reaper demotion and the
//     degraded freeze can be honored;
//   - the manager overlays live health onto proxy.state before the startup
//     trim ranks, so trim sees health, and writes the overlaid state on the
//     health cadence;
//   - the health log files (proxy_health.state, proxy_health.log,
//     proxy_traffic.state, usage_history.jsonl) are written on the same
//     cadence, so the ported proxy subcommands have real content to read.

// proxyHealthLogInterval is how often the process writes its health snapshot.
// v33 writes it from its provider heartbeat (a few seconds). The miner keeps the
// two cadences apart on purpose: the heartbeat (health_heartbeat.go) pulses at
// URNETWORK_HEALTH_INTERVAL, 5 minutes by default, and publishes the process
// picture, while this writer runs every 60s so proxy.state's health column stays
// fresh for the reaper. proxy_health.state carries both stamps (Updated: for
// this writer, heartbeat: for the pulse).
const proxyHealthLogInterval = 60 * time.Second

// proxyLiveHealthEntry is one identity's health as this process knows it.
type proxyLiveHealthEntry struct {
	Health string
	// Observed is true once this process recorded a health observation for
	// the identity. Entries seeded from proxy.state alone leave it false, so
	// display paths can tell a saved grade from this run's evidence.
	Observed         bool
	DownSince        time.Time
	AuthFailures     int64
	ProxyLegFailures int64
	// TransportDrops counts connections this identity's platform transport
	// had and then lost (proxy_transport_health.go). Kept apart from
	// AuthFailures because a transport that dies after authenticating is not a
	// rejected login, and apart from ProxyLegFailures because a leg failure is
	// a dial that never established anything while a drop is a live connection
	// going away.
	TransportDrops int64
	LastSeen       time.Time
	// LastFailureTimeout records that the most recent failure recorded for this
	// identity was timeout-family (the connect deadline cut the attempt short)
	// rather than a refusal, reset or rejection. The quality reaper reads it to
	// keep a slow-but-working proxy out of its candidate set: latency is not
	// under-performance, and reaping on it shrinks the pool exactly when the
	// network is struggling (see isTimeoutFamilyError).
	LastFailureTimeout bool
	PlatformHoldUntil  time.Time
	// ConnectingSince is when the identity logged in without a transport yet.
	ConnectingSince time.Time
	// EverUp is true once this process saw the transport connected.
	EverUp bool
	// HeldDrop is true when the last drop was a platform client limit hold.
	HeldDrop bool
	// ReloginFromUp is true while a new login waits for the transport of an
	// identity that was up. Nothing is lost until that wait fails.
	ReloginFromUp bool
}

// proxyConnectingStaleAfter is how long an identity may stay "connecting"
// before it counts as down, the same window as connect's connectingStaleAfter.
const proxyConnectingStaleAfter = 65 * time.Minute

// expireConnectingLocked ends the connecting state of an identity whose
// transport never came. One that was up before is down, one that never was is
// dead. Every reader calls it first, so the verdict, the reaper and the state
// file agree.
func expireConnectingLocked(now time.Time) {
	for key, entry := range proxyLiveHealthRegistry.byKey {
		if entry.Health != "connecting" || entry.ConnectingSince.IsZero() ||
			now.Sub(entry.ConnectingSince) < proxyConnectingStaleAfter {
			continue
		}
		countProxyDownLocked(key, &entry)
		if entry.EverUp {
			entry.Health = "recently_offline"
			if entry.DownSince.IsZero() {
				entry.DownSince = now
			}
		} else {
			entry.Health = "dead"
		}
		proxyLiveHealthRegistry.byKey[key] = entry
	}
}

// countProxyUpLocked and countProxyDownLocked feed the "recovered" and "lost"
// totals at each connection change, so a flap between two reports is in them.
// A first connection is not a recovery, and a client limit hold is neither a
// loss nor, when it lifts, a recovery. The direct connection is not a proxy.
func countProxyUpLocked(key string, entry *proxyLiveHealthEntry) {
	if key != directProxyKey && entry.Health != "up" && entry.EverUp && !entry.HeldDrop && !entry.ReloginFromUp {
		proxyHealthLifetimeRecovered++
	}
	entry.EverUp = true
	entry.HeldDrop = false
	entry.ReloginFromUp = false
}

func countProxyDownLocked(key string, entry *proxyLiveHealthEntry) {
	wasUp := entry.Health == "up" || entry.ReloginFromUp
	entry.ReloginFromUp = false
	if key == directProxyKey || !wasUp || !entry.EverUp {
		return
	}
	if entry.platformHoldUntil(time.Now()).IsZero() {
		proxyHealthLifetimeLost++
	} else {
		entry.HeldDrop = true
	}
}

func (e proxyLiveHealthEntry) platformHoldUntil(now time.Time) time.Time {
	if !e.PlatformHoldUntil.IsZero() && e.PlatformHoldUntil.After(now) {
		return e.PlatformHoldUntil
	}
	return time.Time{}
}

// noteLiveProxyPlatformHold records an active platform client-limit hold for
// the identity key so health snapshots, status and cleanup treat it as held
// until the hold expires.
func noteLiveProxyPlatformHold(key string, until time.Time) {
	if key == "" || until.IsZero() {
		return
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	entry := proxyLiveHealthRegistry.byKey[key]
	entry.Observed = true
	if until.After(entry.PlatformHoldUntil) {
		entry.PlatformHoldUntil = until
	}
	entry.LastSeen = time.Now()
	proxyLiveHealthRegistry.byKey[key] = entry
}

// clearLiveProxyPlatformHold clears an active platform hold for the identity key.
func clearLiveProxyPlatformHold(key string) {
	if key == "" {
		return
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	entry, ok := proxyLiveHealthRegistry.byKey[key]
	if !ok {
		return
	}
	entry.PlatformHoldUntil = time.Time{}
	proxyLiveHealthRegistry.byKey[key] = entry
}

// proxyLivePlatformHoldUntil returns the active platform hold expiry for key,
// or zero if no active hold is recorded.
func proxyLivePlatformHoldUntil(key string, now time.Time) time.Time {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	return proxyLiveHealthRegistry.byKey[key].platformHoldUntil(now)
}

// proxyLiveHealthRegistry is the process-wide live health, keyed by proxy
// identity (address, or address+user for a credentialed entry).
var proxyLiveHealthRegistry = struct {
	sync.Mutex
	byKey map[string]proxyLiveHealthEntry
}{byKey: map[string]proxyLiveHealthEntry{}}

// savedProxyUp is display-only: the configured identities graded up at
// startup that have not connected this run. An identity leaves on its first
// successful connection and stays out for the rest of the run even if it
// drops later. Never used to select or grade a proxy. Guarded by
// proxyLiveHealthRegistry's lock.
var savedProxyUp = map[string]struct{}{}

// configuredProxies is the last resolved desired set (setConfiguredProxyKeys).
var configuredProxies map[string]struct{}

// setSavedProxyUp records the startup cohort (configured identities whose
// saved proxy.state grade is up). Called once at manager start.
func setSavedProxyUp(keys []string) {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	savedProxyUp = make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if key != "" && key != directProxyKey {
			savedProxyUp[key] = struct{}{}
		}
	}
}

// savedProxyUnreachedCount is the startup up cohort not yet reached this run.
func savedProxyUnreachedCount() int {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	return len(savedProxyUp)
}

// retainSavedProxyUp drops the identities that are no longer configured, so a
// removed proxy is not reported as waiting for its first connection.
func retainSavedProxyUp(configured func(key string) bool) {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	for key := range savedProxyUp {
		if !configured(key) {
			delete(savedProxyUp, key)
		}
	}
}

// setConfiguredProxyKeys records the identities the proxy sources currently
// name, so a trim cap never counts a removed proxy as parked.
func setConfiguredProxyKeys(keys []string) {
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	configuredProxies = set
}

// configuredProxyKeys is the recorded set, nil before the first resolve. The
// map is replaced on every write and must not be changed by a reader.
func configuredProxyKeys() map[string]struct{} {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	return configuredProxies
}

func clearSavedProxyUpLocked(key string) {
	if len(savedProxyUp) > 0 {
		delete(savedProxyUp, key)
	}
}

// proxyLiveEvidence is per-identity health from this process only.
type proxyLiveEvidence struct {
	Health    string
	HeldUntil time.Time // active platform hold, zero when none
	DownSince time.Time // zero while up or when unknown
}

// proxyLiveHealthEvidenceFn is the live evidence read, a variable so tests
// can count or replace it without touching the registry.
var proxyLiveHealthEvidenceFn = liveProxyHealthEvidence

// liveProxyHealthEvidence returns the identities this process has observed
// (seeded entries are omitted), with an active platform hold folded into
// Health and its expiry in HeldUntil.
func liveProxyHealthEvidence() map[string]proxyLiveEvidence {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	expireConnectingLocked(time.Now())
	now := time.Now()
	var out map[string]proxyLiveEvidence
	for key, entry := range proxyLiveHealthRegistry.byKey {
		if !entry.Observed {
			continue
		}
		ev := proxyLiveEvidence{Health: entry.Health, DownSince: entry.DownSince}
		if until := entry.platformHoldUntil(now); !until.IsZero() {
			ev.Health = "held"
			ev.HeldUntil = until
		}
		if out == nil {
			out = map[string]proxyLiveEvidence{}
		}
		out[key] = ev
	}
	return out
}

// proxyKeyIsCurrent reports whether key is still part of this run's pool: a
// configured identity or a launched slot. An unresolved configured set cannot
// rule a key out. Late events from a removed slot are dropped here so they
// cannot restore health evidence for an identity that left the pool.
func proxyKeyIsCurrent(key string) bool {
	if key == "" {
		return false
	}
	if configured := configuredProxyKeys(); configured != nil {
		if _, ok := configured[key]; ok {
			return true
		}
		for _, running := range controlRuntime.runningKeySnapshot() {
			if running == key {
				return true
			}
		}
		return false
	}
	return true
}

// retireDepartedProxyTrackerLocked retires the live evidence of a slot's
// identity when its last connected tracker leaves. The caller holds
// proxyStatusTrackers. An identity no longer configured loses its evidence;
// one still configured falls to a bounded connecting wait so a replacement
// that logged in while the old slot was live cannot stay up without its own
// transport.
func retireDepartedProxyTrackerLocked(key string) {
	if key == "" || key == directProxyKey {
		return
	}
	for tracker, live := range proxyStatusTrackers.live {
		if tracker.key == key && live {
			return
		}
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	entry, ok := proxyLiveHealthRegistry.byKey[key]
	if !ok {
		return
	}
	if configuredProxies != nil {
		if _, configured := configuredProxies[key]; !configured {
			delete(proxyLiveHealthRegistry.byKey, key)
			clearSavedProxyUpLocked(key)
			return
		}
	}
	if entry.Health == "up" {
		entry.Health = "connecting"
		entry.Observed = true
		entry.ConnectingSince = time.Now()
		entry.LastSeen = time.Now()
		proxyLiveHealthRegistry.byKey[key] = entry
	}
}

// noteLiveProxyHealthUp records a successful, live proxy: the reaper shields
// it and its down clock is cleared. TransportDrops survives the reset: a
// re-authentication says nothing about connections this identity lost, and
// zeroing the drop count here would erase the transport evidence on the next
// successful login.
func noteLiveProxyHealthUp(key string) {
	if key == "" {
		return
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	entry := proxyLiveHealthRegistry.byKey[key]
	countProxyUpLocked(key, &entry)
	proxyLiveHealthRegistry.byKey[key] = proxyLiveHealthEntry{
		Health:         "up",
		Observed:       true,
		TransportDrops: entry.TransportDrops,
		LastSeen:       time.Now(),
		EverUp:         true,
	}
	clearSavedProxyUpLocked(key)
}

// noteLiveProxyAuthSuccess records a successful login. It is "connecting"
// until the platform transport connects. An identity whose transport is already
// connected stays up, because its tracker reports changes only and would never
// mark it up again. The tracker lock is held across the write so a connect
// cannot land between the check and the write.
func noteLiveProxyAuthSuccess(key string) {
	if key == "" || !proxyKeyIsCurrent(key) {
		return
	}
	proxyStatusTrackers.Lock()
	defer proxyStatusTrackers.Unlock()
	for tracker, live := range proxyStatusTrackers.live {
		if live && tracker.key == key {
			noteLiveProxyHealthUp(key)
			return
		}
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	entry := proxyLiveHealthRegistry.byKey[key]
	// a new login does not restart a wait that is already running
	since := entry.ConnectingSince
	if entry.Health != "connecting" || since.IsZero() {
		since = time.Now()
	}
	proxyLiveHealthRegistry.byKey[key] = proxyLiveHealthEntry{
		ReloginFromUp:   entry.ReloginFromUp || entry.Health == "up",
		Health:          "connecting",
		Observed:        true,
		TransportDrops:  entry.TransportDrops,
		LastSeen:        time.Now(),
		ConnectingSince: since,
		EverUp:          entry.EverUp,
		HeldDrop:        entry.HeldDrop,
	}
}

// noteLiveProxyTransportUp records that the identity's platform transport has
// routes again (proxy_transport_health.go). Unlike noteLiveProxyHealthUp it
// does not start a fresh entry: a reconnect is not a new identity, so the
// failure counters survive it. Resetting them here would make the drop count
// vanish on the very recovery that proves it, and would fold the auth and
// transport histories back into one.
func noteLiveProxyTransportUp(key string) {
	if key == "" || !proxyKeyIsCurrent(key) {
		return
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	entry := proxyLiveHealthRegistry.byKey[key]
	countProxyUpLocked(key, &entry)
	entry.Health = "up"
	entry.Observed = true
	entry.DownSince = time.Time{}
	entry.PlatformHoldUntil = time.Time{}
	entry.LastSeen = time.Now()
	proxyLiveHealthRegistry.byKey[key] = entry
	clearSavedProxyUpLocked(key)
}

// noteLiveProxyHealthDrop records one lost platform transport connection: the
// identity was carrying traffic through its proxy and stopped. It is the
// transport half of the provider's RecordProxyTransportDrop + markProxyDown
// pair (provider/proxy_health.go): the proxy is no longer "up", so the reaper
// stops shielding it and its down clock starts, and the drop is counted in
// TransportDrops — never in AuthFailures, which counts rejected logins.
func noteLiveProxyHealthDrop(key string) {
	if key == "" || !proxyKeyIsCurrent(key) {
		return
	}
	now := time.Now()
	// A shared identity stays up while another live slot's transport is still
	// connected. Publish the aggregate transition rather than demoting the
	// whole identity on one slot's drop.
	proxyStatusTrackers.Lock()
	defer proxyStatusTrackers.Unlock()
	for tracker, live := range proxyStatusTrackers.live {
		if tracker.key == key && live {
			return
		}
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	entry := proxyLiveHealthRegistry.byKey[key]
	countProxyDownLocked(key, &entry)
	entry.Observed = true
	if entry.Health == "up" || entry.Health == "connecting" || entry.Health == "" {
		entry.Health = "recently_offline"
	}
	// The down clock starts on the first down observation of an episode, which
	// is not the same moment as the health transition. A release from a reap
	// hold clears the clock and leaves Health where it was (see
	// resetLiveProxyHealthDownClock), so the next failure on an identity that
	// is still "recently_offline" is a NEW episode and must start a new clock
	// here: gating this on the transition left DownSince zero, which the reaper
	// reads as "not degraded" and skips, so the identity could never be ranked
	// or reaped again until something observed it up first.
	if entry.DownSince.IsZero() {
		entry.DownSince = now
	}
	entry.TransportDrops++
	entry.LastSeen = now
	// A drop is not a timeout-family attempt. Leaving a previous true here
	// would keep the quality reaper treating the identity as slow-but-working
	// and skip it, which is the shielding this path exists to remove.
	entry.LastFailureTimeout = false
	proxyLiveHealthRegistry.byKey[key] = entry
}

// noteLiveProxyHealthFailure records an auth failure: the proxy is no longer
// "up" (so it is not shielded from reaper demotion), its down clock starts if it
// has none (a new episode), and the auth failure count rises. v33 keeps the same
// pairing of Health and AuthFailures in the health snapshot.
func noteLiveProxyHealthFailure(key string) {
	noteLiveProxyHealthFailureCause(key, nil)
}

// noteLiveProxyHealthFailureCause is noteLiveProxyHealthFailure with the error
// that caused it, so the reason survives in the registry: a timeout-family
// failure marks the identity as slow rather than broken, and the quality reaper
// skips it on that basis (selectMinerProxiesToReap). A nil error records the
// failure with no reason, exactly as before.
func noteLiveProxyHealthFailureCause(key string, err error) {
	if key == "" || !proxyKeyIsCurrent(key) {
		return
	}
	now := time.Now()
	// A failed login on a parallel slot says nothing about an identity whose
	// other live transport is still connected: keep that slot up and do not
	// count a loss.
	proxyStatusTrackers.Lock()
	defer proxyStatusTrackers.Unlock()
	otherConnected := false
	for tracker, live := range proxyStatusTrackers.live {
		if tracker.key == key && live {
			otherConnected = true
			break
		}
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	entry := proxyLiveHealthRegistry.byKey[key]
	// A failed login for an identity this run has never seen before is still
	// this run's observation: publish it so status and members read the
	// failure instead of an unobserved connecting row.
	entry.Observed = true
	if otherConnected {
		entry.AuthFailures++
		entry.LastSeen = now
		entry.LastFailureTimeout = isTimeoutFamilyError(err)
		proxyLiveHealthRegistry.byKey[key] = entry
		return
	}
	countProxyDownLocked(key, &entry)
	if entry.Health == "up" || entry.Health == "connecting" || entry.Health == "" {
		entry.Health = "recently_offline"
	}
	// A new episode starts a new clock even when Health already said down: a
	// released identity keeps its health but has no clock (see
	// resetLiveProxyHealthDownClock and the note in the drop path).
	if entry.DownSince.IsZero() {
		entry.DownSince = now
	}
	entry.AuthFailures++
	entry.LastSeen = now
	entry.LastFailureTimeout = isTimeoutFamilyError(err)
	proxyLiveHealthRegistry.byKey[key] = entry
}

// noteLiveProxyLegFailure counts a dial that failed inside the proxy's own
// connect step. It does not touch AuthFailures: the two drive different
// remedies, and conflating them is what hid these proxies in the relay.
func noteLiveProxyLegFailure(key string) {
	if key == "" {
		return
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	entry := proxyLiveHealthRegistry.byKey[key]
	entry.ProxyLegFailures++
	entry.LastSeen = time.Now()
	proxyLiveHealthRegistry.byKey[key] = entry
}

// resetLiveProxyHealthDownClock clears the down clock for identities released
// from a reap hold. Without it a released identity returns to the desired set
// still carrying its old DownSince, so the next cycle ranks it as long-down and
// reaps it again: the hold would pause the loop instead of ending it. Health is
// left as it was because nothing has observed this proxy since it was reaped;
// only the clock that gates the reaper's minimum down time is reset, and the
// next down observation starts a fresh one (noteLiveProxyHealthFailureCause and
// noteLiveProxyHealthDrop start the clock whenever it is unset, so the episode
// after a release is timed from its own first failure).
func resetLiveProxyHealthDownClock(keys []string, now time.Time) {
	if len(keys) == 0 {
		return
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	for _, key := range keys {
		entry, ok := proxyLiveHealthRegistry.byKey[key]
		if !ok {
			continue
		}
		entry.DownSince = time.Time{}
		entry.LastSeen = now
		proxyLiveHealthRegistry.byKey[key] = entry
	}
}

// restartLiveProxyHealthDownClock moves a running down clock to at for the given
// identities. Entries with no clock are left alone: only a new failure may start
// one (see resetLiveProxyHealthDownClock).
func restartLiveProxyHealthDownClock(keys []string, at time.Time) {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	for _, key := range keys {
		entry, ok := proxyLiveHealthRegistry.byKey[key]
		if !ok || entry.DownSince.IsZero() {
			continue
		}
		entry.DownSince = at
		proxyLiveHealthRegistry.byKey[key] = entry
	}
}

// noteLiveProxyHealth records an observed health state for an identity (used
// when a cycle learns health from the persisted state or a probe result).
func noteLiveProxyHealth(key, health string, downSince time.Time) {
	if key == "" || health == "" {
		return
	}
	if isDegradedHealth(health) && downSince.IsZero() {
		downSince = time.Now()
	}
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	entry := proxyLiveHealthRegistry.byKey[key]
	entry.Health = health
	entry.Observed = true
	entry.DownSince = downSince
	entry.LastSeen = time.Now()
	proxyLiveHealthRegistry.byKey[key] = entry
	if health == "up" {
		clearSavedProxyUpLocked(key)
	}
}

// proxyLiveHealthSnapshot implements the liveProxyHealthByKey seam: the
// registry's health per identity key, in the slice shape the URL reaper reads.
func proxyLiveHealthSnapshot() map[string]proxyHealthStatus {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	expireConnectingLocked(time.Now())
	if len(proxyLiveHealthRegistry.byKey) == 0 {
		return nil
	}
	now := time.Now()
	out := make(map[string]proxyHealthStatus, len(proxyLiveHealthRegistry.byKey))
	for key, entry := range proxyLiveHealthRegistry.byKey {
		health := entry.Health
		if !entry.platformHoldUntil(now).IsZero() {
			health = "held"
		}
		out[key] = proxyHealthStatus{Health: health}
	}
	return out
}

// resetProxyLiveHealthRegistryForTest clears the registry and the transition
// bookkeeping. Tests only: the lifetime counters are deliberately left alone,
// they are process-lifetime values in v33 too.
func resetProxyLiveHealthRegistryForTest() {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	proxyLiveHealthRegistry.byKey = map[string]proxyLiveHealthEntry{}
	proxyHealthRegistrySeen = map[string]string{}
	proxyHealthRegistryEverUp = map[string]bool{}
	savedProxyUp = map[string]struct{}{}
	configuredProxies = nil
	proxyHealthLifetimeRecovered, proxyHealthLifetimeLost = 0, 0
}

// resetProxyHealthReportStateForTest clears the registry and the previous
// report's buckets, so one test's transitions cannot leak into the next.
func resetProxyHealthReportStateForTest() { resetProxyLiveHealthRegistryForTest() }

// seedLiveProxyHealthFromState loads the persisted health of every known
// identity into the registry. Entries the registry already knows win: a live
// signal observed in this process is fresher than the file.
func seedLiveProxyHealthFromState(state *ProxyState) int {
	if state == nil {
		return 0
	}
	now := time.Now()
	seeded := 0
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	for key, entry := range state.Proxies {
		if _, ok := proxyLiveHealthRegistry.byKey[key]; ok {
			continue
		}
		if entry.Health == "" {
			continue
		}
		// A connecting wait belongs to the process that started it. A restart
		// cannot resume the old slot's wait, so restore it as dropped: the
		// URL reaper must not keep shielding an identity this run never
		// launched, and the wait must not live forever without a clock.
		if entry.Health == "connecting" {
			entry.Health = "recently_offline"
			entry.DownSince = now.UTC().Format(time.RFC3339)
			state.Proxies[key] = entry
		}
		var downSince time.Time
		if entry.DownSince != "" {
			if t, err := time.Parse(time.RFC3339, entry.DownSince); err == nil {
				downSince = t
			}
		}
		if downSince.IsZero() && isDegradedHealth(entry.Health) {
			downSince = now
			if entry.DownSince == "" {
				entry.DownSince = downSince.UTC().Format(time.RFC3339)
				state.Proxies[key] = entry
			}
		}
		proxyLiveHealthRegistry.byKey[key] = proxyLiveHealthEntry{
			Health:         entry.Health,
			DownSince:      downSince,
			AuthFailures:   entry.AuthFailures,
			TransportDrops: entry.TransportDrops,
			LastSeen:       now,
		}
		seeded++
	}
	return seeded
}

// overlayLiveProxyHealth copies the registry's health onto the state entries
// (health, down-since and auth failures, exactly the three fields v33's state
// write updates) and reports how many entries changed.
func overlayLiveProxyHealth(proxies map[string]ProxyEntry) int {
	if len(proxies) == 0 {
		return 0
	}
	changed := 0
	now := time.Now()
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	expireConnectingLocked(time.Now())
	for key, entry := range proxies {
		live, ok := proxyLiveHealthRegistry.byKey[key]
		if !ok {
			continue
		}
		heldActive := !live.platformHoldUntil(now).IsZero()
		// A leg-only entry carries no health opinion. Merge its counter and
		// leave every field it has no information about exactly as persisted:
		// copying a zero AuthFailures or an empty DownSince would erase what
		// the last real health observation recorded.
		if live.Health == "" && !heldActive {
			if entry.ProxyLegFailures == live.ProxyLegFailures {
				continue
			}
			entry.ProxyLegFailures = live.ProxyLegFailures
			proxies[key] = entry
			changed++
			continue
		}
		health := live.Health
		if heldActive {
			health = "held"
		}
		downSince := ""
		if !live.DownSince.IsZero() {
			downSince = live.DownSince.Format(time.RFC3339)
		} else if isDegradedHealth(health) {
			// The registry has no clock: a release from a reap hold cleared it
			// on purpose (resetLiveProxyHealthDownClock). Keep the persisted
			// stamp for the state copy and leave the registry alone, so an
			// overlay cannot restart a clock that only a new failure may start.
			downSince = entry.DownSince
		}
		if entry.Health == health && entry.DownSince == downSince && entry.AuthFailures == live.AuthFailures && entry.ProxyLegFailures == live.ProxyLegFailures && entry.TransportDrops == live.TransportDrops {
			continue
		}
		entry.Health = health
		entry.DownSince = downSince
		entry.AuthFailures = live.AuthFailures
		entry.ProxyLegFailures = live.ProxyLegFailures
		entry.TransportDrops = live.TransportDrops
		proxies[key] = entry
		changed++
	}
	return changed
}

// proxyHealthBuckets classifies a persisted health value the way the v33
// report does: "up" is up, a never-up proxy is dead, a logged-in proxy with no
// connection yet is connecting, and everything else is a degraded (dropped)
// entry.
func proxyHealthBucket(health string) string {
	switch health {
	case "held":
		return "held"
	case "up":
		return "up"
	case "connecting":
		return "connecting"
	case "", "dead", "inactive":
		return "dead"
	default:
		return "degraded"
	}
}

// proxyHealthReportBucket classifies one persisted health value for the health
// report: a saved "inactive" (unseen 7+ days after being reached) is long
// offline, not never-up, so it stays in the dropped list.
func proxyHealthReportBucket(entry ProxyEntry) string {
	if entry.Health == "inactive" {
		return "degraded"
	}
	return proxyHealthBucket(entry.Health)
}

// buildProxyHealthReport renders this process's health report from the state
// and the registry, with the transition lists and the lifetime counters the
// health log's event lines need. The previous bucket per identity is kept in
// the registry so consecutive reports produce exactly one transition line per
// change, as v33's per-heartbeat report does.
func buildProxyHealthReport(state *ProxyState, now time.Time) proxyHealthReport {
	report := proxyHealthReport{Bandwidth: map[string]*proxyBandwidth{}}
	if state == nil {
		return report
	}
	overlayLiveProxyHealth(state.Proxies)

	// Once the configured set is resolved, the health file counts the current
	// pool only: saved rows from rotated URL sources are inventory, not
	// members of this run.
	configured := configuredProxyKeys()
	var members map[string]proxyMember
	if configured != nil {
		members = proxyRunMembers(state, now)
	}

	type bucketEntry struct {
		id     int
		bucket string
	}
	current := map[string]bucketEntry{}
	for key, entry := range state.Proxies {
		var bucket string
		if members != nil {
			member, ok := members[key]
			if !ok {
				continue
			}
			bucket = member.bucket
			if bucket == proxyPoolHealthParked {
				bucket = "parked"
			}
		} else {
			bucket = proxyHealthReportBucket(entry)
		}
		current[key] = bucketEntry{id: entry.ID, bucket: bucket}
		switch bucket {
		case "held":
			report.Held = append(report.Held, heldProxy{
				Entry: fmt.Sprintf("proxy[%d] (%s)", entry.ID, proxyKeyDisplay(key)),
				Until: proxyLivePlatformHoldUntil(key, now),
			})
		case "up":
			report.Up++
		case "connecting":
			report.Connecting++
		case "parked":
			report.Parked++
		case "dead":
			report.Dead = append(report.Dead, fmt.Sprintf("proxy[%d] (%s)", entry.ID, proxyKeyDisplay(key)))
		default:
			report.Degraded = append(report.Degraded, fmt.Sprintf("proxy[%d] (%s)", entry.ID, proxyKeyDisplay(key)))
		}
	}
	sort.Slice(report.Held, func(i, j int) bool { return report.Held[i].Entry < report.Held[j].Entry })
	sort.Strings(report.Dead)
	sort.Strings(report.Degraded)

	seenBefore := proxyHealthRegistrySeen
	everUpBefore := proxyHealthRegistryEverUp
	for key, cur := range current {
		prev, seen := seenBefore[key]
		addr := proxyKeyDisplay(key)
		everUp := everUpBefore[key]
		switch {
		case seen && prev == "up" && cur.bucket != "up" && cur.bucket != "held" && cur.bucket != "connecting" && cur.bucket != "parked":
			if cur.bucket == "dead" {
				report.NewlyDead = append(report.NewlyDead, proxyEvent{Index: cur.id, Address: addr})
			} else {
				report.NewlyDegraded = append(report.NewlyDegraded, proxyEvent{Index: cur.id, Address: addr})
			}
		case seen && prev != "up" && cur.bucket == "up":
			switch {
			case !everUp:
				// first success is a connection, even when an earlier login
				// failed (the lifetime counter never counted a recovery)
				report.Recovered = append(report.Recovered, proxyEvent{Index: cur.id, Address: addr, First: true})
			case prev == "held" || prev == "parked":
				// a platform hold release or unpark is neither loss nor recovery
			default:
				report.Recovered = append(report.Recovered, proxyEvent{Index: cur.id, Address: addr})
			}
		}
	}
	proxyLiveHealthRegistry.Lock()
	report.LifetimeRecovered = proxyHealthLifetimeRecovered
	report.LifetimeLost = proxyHealthLifetimeLost
	proxyLiveHealthRegistry.Unlock()

	// Connecting is not an outcome. Keep the bucket from before it, so a
	// relogin is neither a loss nor a recovery and a first connection stays a
	// first connection.
	proxyHealthRegistrySeen = map[string]string{}
	proxyHealthRegistryEverUp = map[string]bool{}
	for key, cur := range current {
		bucket := cur.bucket
		if bucket == "connecting" || bucket == "parked" {
			prev, seen := seenBefore[key]
			if !seen {
				continue
			}
			bucket = prev
		}
		proxyHealthRegistrySeen[key] = bucket
		if cur.bucket == "up" || everUpBefore[key] {
			proxyHealthRegistryEverUp[key] = true
		}
	}
	// The traffic table is a per-identity snapshot of the same counters the
	// provide loop publishes for the earnings recorder: one object per running
	// slot, published under connect.ProxySettings.Key() and withdrawn when the
	// slot exits. Filling it here is what makes proxy_traffic.state describe
	// real traffic instead of an empty table.
	report.Bandwidth = proxyTrafficBandwidth(state.Proxies, now)
	return report
}

// proxyTrafficBandwidth maps the live per-identity counters onto the report's
// v33-shaped traffic rows. Only identities the run has actually published
// appear: a proxy held out of this start, or one whose slot has exited, has no
// live counter and no row to show. The counters are copied, not aliased, so
// the renderer reads one coherent snapshot while the relay keeps counting.
func proxyTrafficBandwidth(proxies map[string]ProxyEntry, now time.Time) map[string]*proxyBandwidth {
	live := proxyEarnBandwidthSnapshot()
	if len(live) == 0 || len(proxies) == 0 {
		return map[string]*proxyBandwidth{}
	}
	out := make(map[string]*proxyBandwidth, len(live))
	for key, entry := range proxies {
		bw := live[key]
		if bw == nil {
			continue
		}
		row := &proxyBandwidth{}
		lanes := bw.TrafficLanes()
		row.TotalRx.Store(lanes.TotalRx)
		row.TotalTx.Store(lanes.TotalTx)
		row.BillableRx.Store(lanes.BillableRx)
		row.BillableTx.Store(lanes.BillableTx)
		row.TotalRxV6.Store(lanes.TotalRxV6)
		row.TotalTxV6.Store(lanes.TotalTxV6)
		row.BillableRxV6.Store(lanes.BillableRxV6)
		row.BillableTxV6.Store(lanes.BillableTxV6)
		row.Clients.Store(bw.Clients.Load())
		row.LatencyNs.Store(bw.LatencyNs.Load())
		row.SocksLatencyNs.Store(bw.SocksLatencyNs.Load())
		// Preserve the live session age, not just the counters: the traffic
		// report's MAX AGE is the continuous presence window the relay has.
		if age := bw.MaxAge(); 0 < age {
			row.AddPresence(now.Add(-age))
		}
		// v33's traffic row names the proxy's address, not its full display
		// identity: the table has a separate PROXY ID column for the account,
		// and two accounts behind one gateway are still two rows.
		address, _ := connect.SplitProxyKey(key)
		out[fmt.Sprintf("proxy[%d] (%s)", entry.ID, redactedProxyAddress(address))] = row
	}
	return out
}

var (
	// proxyHealthRegistrySeen is the previous report's bucket per identity.
	proxyHealthRegistrySeen = map[string]string{}
	// proxyHealthRegistryEverUp remembers identities that reached up in an
	// earlier report, so a first success after a failed login is labelled a
	// connection while a later return is a recovery.
	proxyHealthRegistryEverUp = map[string]bool{}
	// proxyHealthLifetimeRecovered/Lost are the v33 lifetime transition
	// counters the state file renders.
	proxyHealthLifetimeRecovered int
	proxyHealthLifetimeLost      int
	// proxyHealthBeforeStatePersist is a deterministic interleaving seam for
	// the state-writer regression test; production leaves it nil.
	proxyHealthBeforeStatePersist func()
)

// writeProxyHealthSnapshot renders the report and writes the v33 health files
// in the health directory, and persists the overlaid health back into
// proxy.state. It reports whether the files were written (the health directory
// can be unresolvable, which v33 treats as "persistence disabled").
func writeProxyHealthSnapshot(now time.Time) bool {
	dir, ok := proxyHealthDir()
	if !ok {
		return false
	}
	release, err := acquireProxyLockWithRetry()
	if err != nil {
		tlog("[proxy][health] warn: could not acquire proxy state lock: %v\n", err)
		return false
	}
	defer release()
	// This is a read-modify-write transaction on proxy.state. Share the same
	// lock as manager, grading, audit, and command writers so a concurrent
	// health overlay cannot overwrite their state (or vice versa).
	proxyStateMu.Lock()
	defer proxyStateMu.Unlock()
	state, err := readProxyState()
	if err != nil {
		tlog("[proxy][health] warn: could not read proxy.state for the health snapshot: %v\n", err)
		return false
	}
	overlayed := overlayLiveProxyHealth(state.Proxies)
	report := buildProxyHealthReport(state, now)
	// Feed the persistent all-time store: this writer is the exclusive consumer
	// of the heartbeat report, so transition deltas are captured exactly once,
	// here (v33 health_heartbeat.go does the same).
	noteHealthReportForLifetime(report)
	writeProxyHealthState(dir, report, now)
	writeProxyHealthEvents(dir, report, now)
	writeProxyTrafficState(dir, report, now)
	// Not from the report: its rows are the running, listed proxies only.
	writeUsageHistory(dir, usageHistoryEntries(controlRuntime.bandwidthSnapshot()), now)
	launchChanged := applyProxyLaunchReasons(state)
	if overlayed > 0 || launchChanged > 0 {
		if proxyHealthBeforeStatePersist != nil {
			proxyHealthBeforeStatePersist()
		}
		if err := writeProxyState(state); err != nil {
			tlog("[proxy] warn: state write failed: %v\n", err)
		}
	}
	return true
}

// runProxyHealthLog is the health cadence loop: one snapshot at start (so a
// fresh process immediately has the files the subcommands read), then one per
// interval, and a final event flush on shutdown.
func runProxyHealthLog(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = proxyHealthLogInterval
	}
	// Publish the cadence this writer actually runs at, so the heartbeat line
	// this writer renders reports a stale_after that matches the file's real
	// refresh rate (staleAfter) instead of assuming the 60s default.
	proxyHealthWriterCadence.Store(int64(interval))
	now := time.Now()
	writeProxyHealthSnapshot(now)
	logProxyPoolHealth(observeProxyPoolHealth(now, readProxyPoolComposition()))
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			writeProxyHealthSnapshot(now)
			logProxyPoolHealth(observeProxyPoolHealth(now, readProxyPoolComposition()))
		}
	}
}

// proxyHealthRegistryCounts is the registry's up/connecting/degraded/dead tally and the
// auth-failure total, under one lock so a heartbeat cannot report an
// impossible pair (an identity counted up in one line and dead in the next).
func proxyHealthRegistryCounts() (up, connecting, degraded, dead int, authFailures int64) {
	up, connecting, degraded, dead, _, authFailures = proxyHealthRegistryPoolCounts()
	return
}

// proxyHealthRegistryPoolCounts counts the registry's current pool (configured
// identities only once the set is resolved), including held, under one lock so
// a heartbeat cannot report an impossible pair.
func proxyHealthRegistryPoolCounts() (up, connecting, degraded, dead, held int, authFailures int64) {
	configured := configuredProxyKeys()
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	expireConnectingLocked(time.Now())
	now := time.Now()
	for key, entry := range proxyLiveHealthRegistry.byKey {
		if key == directProxyKey {
			continue
		}
		if configured != nil {
			if _, ok := configured[key]; !ok {
				continue
			}
		}
		health := entry.Health
		if !entry.platformHoldUntil(now).IsZero() {
			health = "held"
		}
		switch proxyHealthBucket(health) {
		case "held":
			held++
		case "up":
			up++
		case "connecting":
			connecting++
		case "dead":
			dead++
		default:
			degraded++
		}
		authFailures += entry.AuthFailures
	}
	return
}

// proxyHealthRegistrySummary is the one-line state of the registry for the
// per-cycle log (up/connecting/degraded/dead counts and the auth-failure total).
func proxyHealthRegistrySummary() string {
	up, connecting, degraded, dead, authFailures := proxyHealthRegistryCounts()
	return fmt.Sprintf("live health: up=%d connecting=%d degraded=%d dead=%d auth_failures=%d", up, connecting, degraded, dead, authFailures)
}

// proxyLiveHealthKeys returns the registry's identity keys, sorted. Tests and
// diagnostics only.
func proxyLiveHealthKeys() []string {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	keys := make([]string, 0, len(proxyLiveHealthRegistry.byKey))
	for key := range proxyLiveHealthRegistry.byKey {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// trimLiveHealthOverlay is the trim-side read: the live health per identity
// key, so the shed ranking sees a proxy that is live right now even before the
// state file has been rewritten. It is exported to the trim path through
// overlayLiveProxyHealth.
func trimLiveHealthOverlay() map[string]string {
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	if len(proxyLiveHealthRegistry.byKey) == 0 {
		return nil
	}
	now := time.Now()
	out := make(map[string]string, len(proxyLiveHealthRegistry.byKey))
	for key, entry := range proxyLiveHealthRegistry.byKey {
		if !entry.platformHoldUntil(now).IsZero() {
			out[key] = "held"
		} else if entry.Health != "" {
			out[key] = entry.Health
		}
	}
	return out
}
