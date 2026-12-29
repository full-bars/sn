package miner

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/urfoundation/sn/miner/bandwidth"
	"github.com/urnetwork/connect"
)

// providerSlotKeys returns the identity keys of the non-direct proxy slots:
// the set the trim preview and the snapshot's proxy counts describe. The
// direct slot carries no ProxySettings and is not a proxy.
func providerSlotKeys(providers []*connect.ProxySettings) []string {
	keys := make([]string, 0, len(providers))
	for _, p := range providers {
		if p == nil || p.Address == "" {
			continue
		}
		keys = append(keys, p.Key())
	}
	return keys
}

// control_runtime.go is the bridge between the miner's provide run and the
// control socket's data commands (P2b). The run publishes what it owns - the
// slots it launched, the bandwidth registry that counts through the proxies,
// the per-slot progress owner, and the run's start time - and the socket's
// snapshot/traffic/internals/trim_preview builders read it. Everything the
// miner does not have is reported as explicitly missing, never invented.

// runStateFileName is the little marker the run writes on a clean exit and
// reads on the next start, so the snapshot can report why the process
// restarted (first-start, clean, unclean, hotswap).
const runStateFileName = ".miner-run-state.json"

// runStateMarker is the persisted shape of that marker.
type runStateMarker struct {
	Reason  string `json:"reason"` // clean, hotswap, update
	Version string `json:"version,omitempty"`
}

// controlRuntime is the process-wide publication point. One provide run at a
// time writes it; any goroutine may read it.
type controlRuntimeState struct {
	mu sync.Mutex

	startedAt time.Time

	// runningKeys are the identity keys of the proxy slots this run launched
	// (the direct slot has no key and is not counted as a proxy).
	runningKeys []string

	registry *bandwidth.ProxyRegistry
	progress *providerProgressOwner

	// lastMarker is what the previous run left behind (why it stopped and what
	// version it was), captured before the marker is removed.
	lastMarker  runStateMarker
	hadPriorRun bool

	// lastStartedVersion is the version of the previous start, read from the
	// .miner_version breadcrumb. Unlike the marker (written only by a clean
	// exit) it exists after a crash too, which is what lets the snapshot and
	// /metrics tell a crash-restart from a first start.
	lastStartedVersion string

	// rate is the billable/total byte rate ring behind the snapshot's rate and
	// traffic history, and directions is the per-direction, per-family ring
	// behind the traffic block's directional and IPv4 / IPv6 figures.
	rate       controlRateSampler
	directions controlDirectionSampler

	// displayRetired carries the process-local bytes of registry entries a
	// later registry no longer holds, so the display-only "this run" totals
	// never step down. Settlement and persisted totals never read these.
	displayRetiredAll    bandwidth.TrafficLanes
	displayRetiredDirect bandwidth.TrafficLanes
}

// minerVersionBreadcrumb is the version file written at every run start
// (v33's .provider_version). metrics_provider.go and the snapshot read it.
//
// It must not be named .provider_version here: the state directory is also
// the provider-key custody directory, and clientauth treats every `.provider*`
// file as retained provider history, which refuses a first registration
// (clientauth/provider_key.go: a missing .provider.key beside any `.provider`
// file is "provider_key_missing_with_retained_history", never a new install).
// The breadcrumb is the miner's own, so it lives under the miner's own name.
const minerVersionBreadcrumb = ".miner_version"

var controlRuntime = &controlRuntimeState{}

// beginControlRun reads and removes the previous run's marker, so the snapshot
// can report a restart reason and the previous version. Safe to call once per
// run; a missing state directory is not an error.
func beginControlRun(now time.Time) {
	controlRuntime.mu.Lock()
	defer controlRuntime.mu.Unlock()
	controlRuntime.startedAt = now

	path, err := providerStatePath(runStateFileName)
	if err != nil {
		return
	}
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		var marker runStateMarker
		if err := json.Unmarshal(data, &marker); err == nil {
			controlRuntime.lastMarker = marker
		}
		controlRuntime.hadPriorRun = true
	}
	os.Remove(path)

	if proxyStateFile := mustStatePathQuiet("proxy.state"); proxyStateFile != "" {
		if _, err := os.Stat(proxyStateFile); err == nil {
			controlRuntime.hadPriorRun = true
		}
	}

	// The version breadcrumb: read the previous start's version (survives a
	// crash, unlike the marker), then record this one. A breadcrumb that was
	// already there also marks the run as a restart in its own right.
	if versionPath := mustStatePathQuiet(minerVersionBreadcrumb); versionPath != "" {
		if data, err := os.ReadFile(versionPath); err == nil {
			controlRuntime.lastStartedVersion = strings.TrimSpace(string(data))
			if controlRuntime.lastStartedVersion != "" {
				controlRuntime.hadPriorRun = true
			}
		}
		if err := atomicWriteFile(versionPath, []byte(minerControlVersion()), 0o600); err != nil {
			tlog("[control] could not write the version breadcrumb: %v\n", err)
		}
	}
}

// finishControlRun writes the marker a clean exit leaves behind, and flushes
// the audit ring. reason is "clean" for a graceful stop; the hot restart path
// writes "hotswap" itself before it execs.
func finishControlRun(reason string) {
	writeBeforeAbandoning(func() {
		path, err := providerStatePath(runStateFileName)
		if err != nil {
			return
		}
		marker := runStateMarker{Reason: reason, Version: minerControlVersion()}
		if data, err := json.Marshal(marker); err == nil {
			if err := atomicWriteFile(path, data, 0o600); err != nil {
				tlog("[control] could not write the run marker: %v\n", err)
			}
		}
		// Final counter store write, and the end of the periodic writer. The
		// shutdown flush is free when the last periodic flush already wrote the
		// same totals. It comes before the audit ring, because a slow step can
		// use up the whole budget and nothing else keeps these totals.
		stopMetricsCounterPersistence()
		forceControlAuditPersist()
		// The persistent error counts ride the same shutdown path.
		FlushPersistentErrors()
	})
}

// mustStatePathQuiet resolves one file in the state directory, or "".
func mustStatePathQuiet(name string) string {
	path, err := providerStatePath(name)
	if err != nil {
		return ""
	}
	return path
}

// setRunningProxies publishes the slots this run launched: every non-direct
// provider's identity key. The trim preview uses it, because this process is
// the only one that knows its running set.
func (s *controlRuntimeState) setRunningProxies(addresses []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runningKeys = append([]string(nil), addresses...)
}

// setBandwidthRegistry publishes the run's per-proxy byte counters. The
// registry is seeded from the persisted counter store, so a restart continues
// each proxy's cumulative totals instead of stepping back to zero.
func (s *controlRuntimeState) setBandwidthRegistry(registry *bandwidth.ProxyRegistry) {
	if registry != nil {
		registry.SetSeed(metricsCounterProxySeedFunc)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A registry this run publishes replaces the previous one, and the entries
	// it no longer carries stop being live here. Their base totals already
	// continue through the persisted counter store; their IPv6 counters have no
	// other carrier, so their final values move into the store's in-memory
	// retirement total before the new registry is published. Both happen under
	// s.mu, so no reader can see the new live set with the departed entries'
	// IPv6 bytes counted neither live nor retired.
	if prev := s.registry; prev != nil && prev != registry {
		for index, bw := range prev.Snapshot() {
			metricsCounters.retireProxyCounters(index, bw)
			metricsCounters.retireProxyV6(index, bw)
			if bw != nil {
				lanes := bw.LocalTrafficLanes()
				addTrafficLanes(&s.displayRetiredAll, lanes)
				if index == 0 {
					addTrafficLanes(&s.displayRetiredDirect, lanes)
				}
			}
		}
	}
	s.registry = registry
}

// setProviderProgress publishes the per-slot progress owner.
func (s *controlRuntimeState) setProviderProgress(progress *providerProgressOwner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress = progress
}

// runningKeySnapshot returns the launched proxy keys.
func (s *controlRuntimeState) runningKeySnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.runningKeys...)
}

// startedAtSnapshot returns the run's start time.
func (s *controlRuntimeState) startedAtSnapshot() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startedAt
}

// markerSnapshot returns the previous run's marker and whether any prior run
// left state behind.
func (s *controlRuntimeState) markerSnapshot() (runStateMarker, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastMarker, s.hadPriorRun
}

// lastStartedVersionSnapshot returns the version the previous start recorded
// in the .miner_version breadcrumb ("" when there is none, or before any
// prior run started).
func (s *controlRuntimeState) lastStartedVersionSnapshot() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastStartedVersion
}

// bandwidthSnapshot returns the run's per-index byte counters, nil before the
// provide loop publishes a registry.
func (s *controlRuntimeState) bandwidthSnapshot() map[int]*bandwidth.ProxyBandwidth {
	s.mu.Lock()
	registry := s.registry
	s.mu.Unlock()
	if registry == nil {
		return nil
	}
	return registry.Snapshot()
}

// trafficReading is one coherent read of the registry's aggregate byte
// counters: the sums the traffic block publishes, plus the engine's
// per-contract totals kept beside billable as the settled cross-check.
type trafficReading struct {
	BillableRx, BillableTx                  uint64
	TotalRx, TotalTx                        uint64
	BillableRxV6, BillableTxV6              uint64
	TotalRxV6, TotalTxV6                    uint64
	ContractUsedIngress, ContractUsedEgress uint64
	Clients                                 int64
	// OK is false when this run has no registry yet and nothing was restored,
	// so /metrics can omit the counters instead of exporting a fabricated zero.
	OK bool
}

// trafficLanes is one registry entry's cumulative byte counters, one field per
// quantity and per direction, each with its IPv6 share.
type trafficLanes = bandwidth.TrafficLanes

// lanes reads one entry's counters with its base and IPv6 pairs together.
func lanes(bw *bandwidth.ProxyBandwidth) trafficLanes {
	return bw.TrafficLanes()
}

// trafficReading reads the registry's per-direction byte sums and the live
// client count. Indices the previous process counted but this one does not run
// still contribute through the persisted counter store, so the aggregate
// continues across a restart; a live index is skipped there because its
// registry entry was seeded with the same totals.
//
// The contract sums come from the same entries as the billable ones, so the
// pair always covers the same set of slots and one scrape cannot compare a
// slot's billable against a different slot's settled bytes.
func (s *controlRuntimeState) trafficReading() trafficReading {
	snapshot := s.bandwidthSnapshot()
	var reading trafficReading
	live := make(map[int]struct{}, len(snapshot))
	for index, bw := range snapshot {
		if bw == nil {
			continue
		}
		live[index] = struct{}{}
		lanes := bw.ReportLanes()
		reading.BillableRx += lanes.BillableRx
		reading.BillableTx += lanes.BillableTx
		reading.TotalRx += lanes.TotalRx
		reading.TotalTx += lanes.TotalTx
		reading.BillableRxV6 += lanes.BillableRxV6
		reading.BillableTxV6 += lanes.BillableTxV6
		reading.TotalRxV6 += lanes.TotalRxV6
		reading.TotalTxV6 += lanes.TotalTxV6
		reading.ContractUsedIngress += bw.ContractUsedIngress.Load()
		reading.ContractUsedEgress += bw.ContractUsedEgress.Load()
		reading.Clients += bw.Clients.Load()
	}
	retired := metricsCounters.retiredTotals(live)
	reading.BillableRx += retired.BillableRx
	reading.BillableTx += retired.BillableTx
	reading.TotalRx += retired.TotalRx
	reading.TotalTx += retired.TotalTx
	reading.ContractUsedIngress += retired.ContractUsedIngress
	reading.ContractUsedEgress += retired.ContractUsedEgress
	// The IPv6 share of a departed entry is carried in the store (the counters
	// are not persisted), so it is added here: those bytes were counted in this
	// process and the live sum no longer has them. All four IPv6 totals
	// therefore never step down within a run, and the IPv4 remainder stays
	// inside the base totals above.
	retiredV6 := metricsCounters.retiredV6Totals(snapshot)
	reading.BillableRxV6 += retiredV6.BillableRx
	reading.BillableTxV6 += retiredV6.BillableTx
	reading.TotalRxV6 += retiredV6.TotalRx
	reading.TotalTxV6 += retiredV6.TotalTx
	if snapshot == nil && retired.isZero() && retiredV6.isZero() {
		return reading
	}
	reading.OK = true
	return reading
}

// liveTrafficLanes is the per-proxy counter set the direction sampler
// differences each tick, keyed by registry index. An index is one proxy
// identity for the life of the process, so a key that leaves the map is a
// record the sampler drops its pending family debt for.
func (s *controlRuntimeState) liveTrafficLanes() map[int]trafficLanes {
	snapshot := s.bandwidthSnapshot()
	if len(snapshot) == 0 {
		return nil
	}
	out := make(map[int]trafficLanes, len(snapshot))
	for index, bw := range snapshot {
		if bw == nil {
			continue
		}
		out[index] = lanes(bw)
	}
	return out
}

// localTrafficLanes is the per-proxy process-local counter set the direction
// sampler differences each tick, keyed by registry index, excluding bytes
// inherited from persisted seeds or hot-swap catch-up.
func (s *controlRuntimeState) localTrafficLanes() map[int]trafficLanes {
	snapshot := s.bandwidthSnapshot()
	if len(snapshot) == 0 {
		return nil
	}
	out := make(map[int]trafficLanes, len(snapshot))
	for index, bw := range snapshot {
		if bw == nil {
			continue
		}
		out[index] = bw.LocalTrafficLanes()
	}
	return out
}

// localCounterTotals reads the run's process-local billable and total byte
// counts from the bandwidth registry, excluding bytes inherited from persisted
// seeds or hot-swap catch-up. Retired persisted indices are omitted because
// they carry no traffic from this process.
func (s *controlRuntimeState) localCounterTotals() (billable, total uint64, ok bool) {
	snapshot := s.bandwidthSnapshot()
	if snapshot == nil {
		return 0, 0, false
	}
	for _, bw := range snapshot {
		if bw == nil {
			continue
		}
		billableRx, billableTx, totalRx, totalTx := bw.LocalBytes()
		billable += billableRx + billableTx
		total += totalRx + totalTx
	}
	return billable, total, true
}

// displayTraffic is the process-local byte reading urnet-tools shows as
// "this run": it excludes inherited seeds and hot-swap catch-up, and keeps
// the bytes of a registry this process replaced. Display-only; settlement,
// profit and persisted totals never read it.
type displayTraffic struct {
	All, Direct bandwidth.TrafficLanes
	Clients     int64
	OK          bool
}

func addTrafficLanes(dst *bandwidth.TrafficLanes, add bandwidth.TrafficLanes) {
	dst.BillableRx += add.BillableRx
	dst.BillableTx += add.BillableTx
	dst.TotalRx += add.TotalRx
	dst.TotalTx += add.TotalTx
	dst.BillableRxV6 += add.BillableRxV6
	dst.BillableTxV6 += add.BillableTxV6
	dst.TotalRxV6 += add.TotalRxV6
	dst.TotalTxV6 += add.TotalTxV6
}

func trafficLanesZero(l bandwidth.TrafficLanes) bool {
	return l == bandwidth.TrafficLanes{}
}

// displayTrafficReading sums this process's own byte counters across the
// registry, plus the process-local bytes of any superseded registry. Index 0
// is the direct connection, reported beside the aggregate.
func (s *controlRuntimeState) displayTrafficReading() displayTraffic {
	s.mu.Lock()
	registry := s.registry
	out := displayTraffic{All: s.displayRetiredAll, Direct: s.displayRetiredDirect}
	s.mu.Unlock()
	if registry != nil {
		for index, bw := range registry.Snapshot() {
			if bw == nil {
				continue
			}
			lanes := bw.LocalTrafficLanes()
			addTrafficLanes(&out.All, lanes)
			if index == 0 {
				addTrafficLanes(&out.Direct, lanes)
			}
			out.Clients += bw.Clients.Load()
		}
	}
	out.OK = registry != nil || !trafficLanesZero(out.All)
	return out
}

// trafficTotals is the named-field view of trafficReading for its existing
// callers (the control report and the rate sampler).
func (s *controlRuntimeState) trafficTotals() (billableRx, billableTx, totalRx, totalTx uint64, clients int64, ok bool) {
	r := s.trafficReading()
	return r.BillableRx, r.BillableTx, r.TotalRx, r.TotalTx, r.Clients, r.OK
}

// counterTotals reads the run's cumulative billable and total byte counts, and
// the number of live clients, from the bandwidth registry, plus the persisted
// totals of indices this run does not carry. The second result is false when
// this run has no registry yet and nothing was restored (for example a snapshot
// taken before the provide loop started).
func (s *controlRuntimeState) counterTotals() (billable, total uint64, clients int64, ok bool) {
	s.mu.Lock()
	registry := s.registry
	s.mu.Unlock()

	live := map[int]struct{}{}
	if registry != nil {
		snapshot := registry.Snapshot()
		live = make(map[int]struct{}, len(snapshot))
		for index, bw := range snapshot {
			if bw == nil {
				continue
			}
			live[index] = struct{}{}
			billable += bw.BillableRx.Load() + bw.BillableTx.Load()
			total += bw.TotalRx.Load() + bw.TotalTx.Load()
			clients += bw.Clients.Load()
		}
	}
	retired := metricsCounters.retiredTotals(live)
	billable += retired.BillableRx + retired.BillableTx
	total += retired.TotalRx + retired.TotalTx
	if registry == nil && retired.isZero() {
		return 0, 0, 0, false
	}
	return billable, total, clients, true
}

// slotSummary counts the progress owner's slots by lifecycle and readiness.
// ok is false when this run has no progress owner.
func (s *controlRuntimeState) slotSummary(ctx context.Context) (total, connected, ready int, ok bool) {
	s.mu.Lock()
	progress := s.progress
	s.mu.Unlock()
	if progress == nil {
		return 0, 0, 0, false
	}
	snapshot, err := progress.snapshot(ctx)
	if err != nil || snapshot == nil {
		return 0, 0, 0, false
	}
	for _, member := range snapshot.Members {
		total++
		if member.Connected {
			connected++
		}
		if member.Ready {
			ready++
		}
	}
	return total, connected, ready, true
}

// controlRateSampler turns the cumulative byte counters into a per-second rate
// ring, one sample per tick. Only the delta between two readings of registers
// that went up is counted; a rebuilt proxy handing back a zeroed counter
// contributes nothing.
type controlRateSampler struct {
	mu       sync.Mutex
	prev     uint64
	prevTime time.Time

	billableRing [snapshotRingSize]float64
	next         int
	count        int
	recorded     uint64

	totalPrev     uint64
	totalRing     [snapshotRingSize]float64
	totalNext     int
	totalCount    int
	totalRecorded uint64
}

// snapshotRingSize is ten minutes of one-second samples, the same ring the
// 3.23-fix provider uses.
const snapshotRingSize = 600

// sample records one tick. The first call only establishes the baseline.
func (s *controlRateSampler) sample(billable, total uint64, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	first := s.prevTime.IsZero()
	elapsed := now.Sub(s.prevTime).Seconds()
	if first {
		s.prev, s.totalPrev = billable, total
		s.prevTime = now
		return
	}
	if elapsed < 1 {
		elapsed = 1
	}
	if billable >= s.prev {
		s.billableRing[s.next] = float64(billable-s.prev) / elapsed
		s.recorded++
		s.next = (s.next + 1) % snapshotRingSize
		if s.count < snapshotRingSize {
			s.count++
		}
	}
	if total >= s.totalPrev {
		s.totalRing[s.totalNext] = float64(total-s.totalPrev) / elapsed
		s.totalRecorded++
		s.totalNext = (s.totalNext + 1) % snapshotRingSize
		if s.totalCount < snapshotRingSize {
			s.totalCount++
		}
	}
	s.prev, s.totalPrev = billable, total
	s.prevTime = now
}

// rates returns the newest billable sample and the 1m/5m averages.
func (s *controlRateSampler) rates() (now, avg1m, avg5m float64, seq uint64, history []float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	history = ringValues(s.billableRing[:], s.next, s.count)
	if len(history) == 0 {
		return 0, 0, 0, s.recorded, history
	}
	return history[len(history)-1], avgTailFloat(history, 60), avgTailFloat(history, 300), s.recorded, history
}

// totalHistory returns the total-traffic rate ring and its averages.
func (s *controlRateSampler) totalHistory() (now, avg1m, avg5m float64, history []float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	history = ringValues(s.totalRing[:], s.totalNext, s.totalCount)
	if len(history) == 0 {
		return 0, 0, 0, history
	}
	return history[len(history)-1], avgTailFloat(history, 60), avgTailFloat(history, 300), history
}

// The directional lanes, in sampler order: billable rx, billable tx, total rx,
// total tx, plus their IPv6 shares and the IPv4 shares derived from them.
const (
	dirBillableRx = iota
	dirBillableTx
	dirTotalRx
	dirTotalTx
	dirBillableRxV6
	dirBillableTxV6
	dirTotalRxV6
	dirTotalTxV6
	dirBillableRxV4
	dirBillableTxV4
	dirTotalRxV4
	dirTotalTxV4
	directionLaneCount
)

// controlFamilyDebt tracks IPv6 bytes observed before the matching base bytes
// for one proxy, per quantity. It is cleared when that proxy leaves the
// sampler, so another proxy's traffic can never pay it.
type controlFamilyDebt struct {
	billableRx, billableTx, totalRx, totalTx uint64
}

// controlDirectionSampler turns the per-proxy directional counters into one
// rate ring per quantity, direction and family. It differences keys present in
// both samples, ignores new and removed keys, and treats a counter that went
// down (a respawned proxy starts over) as no traffic for that tick rather than
// as a wrapped uint64 subtraction.
type controlDirectionSampler struct {
	mu       sync.Mutex
	prev     map[int]trafficLanes
	prevTime time.Time
	rings    [directionLaneCount][snapshotRingSize]float64
	next     int // slot the next sample is written to
	count    int // valid samples, capped at snapshotRingSize
	// debt holds IPv6 bytes observed before their base bytes, per proxy.
	// Guarded by mu; entries disappear when a proxy leaves the sampler.
	debt map[int]controlFamilyDebt
}

// sample records one tick. cur maps registry index to that entry's cumulative
// counters. The first call only establishes the baseline and records nothing.
func (s *controlDirectionSampler) sample(cur map[int]trafficLanes, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	first := s.prev == nil
	var deltas [directionLaneCount]uint64
	// A counter that went down (a respawned proxy starts from zero) adds
	// nothing for this tick; uint64 subtraction would wrap instead.
	delta := func(cur, prev uint64) uint64 {
		if cur < prev {
			return 0
		}
		return cur - prev
	}
	// Match this proxy's IPv6 bytes against its own base bytes. A deficit left
	// by an earlier tick is carried only for this proxy and cleared when it
	// leaves, so another proxy's traffic can never pay it.
	pay := func(base, v6 uint64, debt *uint64) uint64 {
		need := v6 + *debt
		if need < v6 {
			need = ^uint64(0)
		}
		if base >= need {
			*debt = 0
			return base - need
		}
		*debt = need - base
		return 0
	}
	if s.debt == nil {
		s.debt = map[int]controlFamilyDebt{}
	}
	for k, v := range cur {
		p, ok := s.prev[k]
		if !ok {
			continue
		}
		bRx := delta(v.BillableRx, p.BillableRx)
		bTx := delta(v.BillableTx, p.BillableTx)
		tRx := delta(v.TotalRx, p.TotalRx)
		tTx := delta(v.TotalTx, p.TotalTx)
		v6BRx := delta(v.BillableRxV6, p.BillableRxV6)
		v6BTx := delta(v.BillableTxV6, p.BillableTxV6)
		v6TRx := delta(v.TotalRxV6, p.TotalRxV6)
		v6TTx := delta(v.TotalTxV6, p.TotalTxV6)
		deltas[dirBillableRx] += bRx
		deltas[dirBillableTx] += bTx
		deltas[dirTotalRx] += tRx
		deltas[dirTotalTx] += tTx
		deltas[dirBillableRxV6] += v6BRx
		deltas[dirBillableTxV6] += v6BTx
		deltas[dirTotalRxV6] += v6TRx
		deltas[dirTotalTxV6] += v6TTx
		d := s.debt[k]
		// A respawned proxy reports counters starting over. Its old debt
		// belongs to the previous record, not to the bytes that follow.
		if v.BillableRx < p.BillableRx || v.BillableRxV6 < p.BillableRxV6 {
			d.billableRx = 0
		}
		if v.BillableTx < p.BillableTx || v.BillableTxV6 < p.BillableTxV6 {
			d.billableTx = 0
		}
		if v.TotalRx < p.TotalRx || v.TotalRxV6 < p.TotalRxV6 {
			d.totalRx = 0
		}
		if v.TotalTx < p.TotalTx || v.TotalTxV6 < p.TotalTxV6 {
			d.totalTx = 0
		}
		deltas[dirBillableRxV4] += pay(bRx, v6BRx, &d.billableRx)
		deltas[dirBillableTxV4] += pay(bTx, v6BTx, &d.billableTx)
		deltas[dirTotalRxV4] += pay(tRx, v6TRx, &d.totalRx)
		deltas[dirTotalTxV4] += pay(tTx, v6TTx, &d.totalTx)
		s.debt[k] = d
	}
	next := make(map[int]trafficLanes, len(cur))
	for k, v := range cur {
		next[k] = v
	}
	for k := range s.debt {
		if _, ok := next[k]; !ok {
			delete(s.debt, k)
		}
	}
	elapsed := now.Sub(s.prevTime).Seconds()
	s.prev = next
	s.prevTime = now
	if first {
		return
	}
	if elapsed < 1 {
		elapsed = 1
	}
	for i := range deltas {
		s.rings[i][s.next] = float64(deltas[i]) / elapsed
	}
	s.next = (s.next + 1) % snapshotRingSize
	if s.count < snapshotRingSize {
		s.count++
	}
}

// history returns the samples of lane oldest first. Never nil.
func (s *controlDirectionSampler) history(lane int) []float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.historyLocked(lane)
}

// historyLocked is history for a caller that already holds the sampler lock:
// sync.Mutex is not reentrant, so a read of several lanes under one
// acquisition uses this variant.
func (s *controlDirectionSampler) historyLocked(lane int) []float64 {
	out := make([]float64, s.count)
	start := (s.next - s.count + snapshotRingSize) % snapshotRingSize
	for i := 0; i < s.count; i++ {
		out[i] = s.rings[lane][(start+i)%snapshotRingSize]
	}
	return out
}

// direction builds one lane's figures from its history.
func (s *controlDirectionSampler) direction(lane int) snapshotTrafficDirection {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.directionLocked(lane)
}

// directionLocked is direction for a caller that already holds the lock.
func (s *controlDirectionSampler) directionLocked(lane int) snapshotTrafficDirection {
	h := s.historyLocked(lane)
	if len(h) == 0 {
		return snapshotTrafficDirection{}
	}
	return snapshotTrafficDirection{
		NowBps:     h[len(h)-1],
		Avg1mBps:   avgTailFloat(h, 60),
		Avg5mBps:   avgTailFloat(h, 300),
		HistoryBps: h,
	}
}

// block builds the whole per-direction block from one sampler generation.
// Every lane is read under a single lock acquisition: reading them one at a
// time let a sample() run between two lanes, so the block could report the
// billable row from one tick and the IPv4 / IPv6 rows from the next.
func (s *controlDirectionSampler) block() snapshotTrafficDirections {
	s.mu.Lock()
	defer s.mu.Unlock()
	return snapshotTrafficDirections{
		BillableRx: s.directionLocked(dirBillableRx),
		BillableTx: s.directionLocked(dirBillableTx),
		TotalRx:    s.directionLocked(dirTotalRx),
		TotalTx:    s.directionLocked(dirTotalTx),
		Families:   s.familyBlockLocked(),
	}
}

// familySplitLocked builds one quantity's V4 and V6 rates for a caller that
// already holds the lock. V4 is reconciled from raw byte deltas in sample while
// proxy identity is still available, so a base counter catching up cannot steal
// another proxy's traffic and a per-proxy deficit never survives that proxy
// leaving.
func (s *controlDirectionSampler) familySplitLocked(v4Lane, v6Lane int) snapshotFamilySplit {
	return snapshotFamilySplit{
		V4: s.directionLocked(v4Lane),
		V6: s.directionLocked(v6Lane),
	}
}

// familyBlockLocked builds the IP family split of the four directional
// quantities for a caller that already holds the lock.
func (s *controlDirectionSampler) familyBlockLocked() *snapshotTrafficFamilies {
	return &snapshotTrafficFamilies{
		BillableRx: s.familySplitLocked(dirBillableRxV4, dirBillableRxV6),
		BillableTx: s.familySplitLocked(dirBillableTxV4, dirBillableTxV6),
		TotalRx:    s.familySplitLocked(dirTotalRxV4, dirTotalRxV6),
		TotalTx:    s.familySplitLocked(dirTotalTxV4, dirTotalTxV6),
	}
}

// ringValues returns the valid samples oldest first.
func ringValues(ring []float64, next, count int) []float64 {
	out := make([]float64, count)
	start := (next - count + len(ring)) % len(ring)
	for i := 0; i < count; i++ {
		out[i] = ring[(start+i)%len(ring)]
	}
	return out
}

// avgTailFloat averages the newest n samples.
func avgTailFloat(h []float64, n int) float64 {
	if len(h) < n {
		n = len(h)
	}
	if n == 0 {
		return 0
	}
	var sum float64
	for _, v := range h[len(h)-n:] {
		sum += v
	}
	return sum / float64(n)
}

// resetControlRuntimeForTest clears the published run state. Tests only.
func resetControlRuntimeForTest() {
	controlRuntime.mu.Lock()
	defer controlRuntime.mu.Unlock()
	controlRuntime.startedAt = time.Time{}
	controlRuntime.runningKeys = nil
	controlRuntime.registry = nil
	controlRuntime.progress = nil
	controlRuntime.lastMarker = runStateMarker{}
	controlRuntime.hadPriorRun = false
	controlRuntime.lastStartedVersion = ""
	controlRuntime.rate = controlRateSampler{}
	controlRuntime.directions = controlDirectionSampler{}
	controlRuntime.displayRetiredAll = bandwidth.TrafficLanes{}
	controlRuntime.displayRetiredDirect = bandwidth.TrafficLanes{}
	// the cached snapshot describes the run state cleared above; a test that
	// switches state directories must not read the previous one's snapshot
	minerSnapshot.reset()
}

// runSampler takes one rate sample per second until ctx is done.
func (s *controlRuntimeState) runSampler(ctx context.Context) {
	s.runSamplerWith(ctx, time.Second)
}

// sampleTraffic advances the rate and direction samplers using process-local
// byte counters so a delayed hot-swap catch-up does not register as a rate
// spike.
func (s *controlRuntimeState) sampleTraffic(now time.Time) {
	if billable, total, ok := s.localCounterTotals(); ok {
		s.rate.sample(billable, total, now)
	}
	s.directions.sample(s.localTrafficLanes(), now)
}

// runSamplerWith is runSampler with the tick interval injectable, so a test
// can step the miner's one always-on periodic loop without waiting on the wall
// clock. The same loop drives the swap-thrash watchdog: run.go starts it as
// `go controlRuntime.runSampler(ctx)` for the whole provide run, the miner has
// no second supervisory process, and the watchdog samples the host at its own
// (slower) interval through sampleIfDue.
func (s *controlRuntimeState) runSamplerWith(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			swapThrashWatchGlobal.stop()
			return
		case now := <-ticker.C:
			// Proof that this loop got its tick: the systemd watchdog ping
			// depends on it (liveness_watchdog.go). A stalled process never
			// reaches here, so the ping stops and the supervisor replaces it.
			noteLivenessProgress()
			s.sampleTraffic(now)
			swapThrashWatchGlobal.sampleIfDue(now)
		}
	}
}
