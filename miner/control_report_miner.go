package miner

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
)

// control_report_miner.go fills the control socket's data replies with the
// miner's real state (P2b):
//
//   - snapshot: uptime and version from this run, the proxy manager's desired
//     set with live health overlaid, clients and byte counters from the
//     bandwidth registry, per-slot connected/ready counts from the progress
//     owner, restart reason and resources from the process.
//   - traffic: the same byte counters, read live.
//   - internals and goroutines: the Go runtime views (control_internals.go).
//   - trim_preview: the running provider's own shed list.
//
// Anything the miner cannot supply is named in the snapshot's miner_notes
// field (an additive protocol field clients ignore) instead of being
// invented, and every builder returns an error rather than a zeroed reply
// when it has no source at all.

var minerSnapshot = &snapshotCollector{build: buildMinerSnapshot}

func init() {
	minerControlSnapshot = func() (*nodeSnapshot, error) { return minerSnapshot.get(time.Now()) }
	minerControlTraffic = buildMinerTraffic
	minerControlInternals = buildMinerInternals
	minerControlGoroutines = buildMinerGoroutines
	minerControlTrimPreview = buildMinerTrimPreview
	minerControlAuditStatus = buildMinerAuditStatus
}

const snapshotCacheTTL = time.Second

type snapshotCollector struct {
	mu       sync.Mutex
	cached   *nodeSnapshot
	cachedAt time.Time
	build    func() (*nodeSnapshot, error)
}

// reset drops the cached snapshot so the next request rebuilds it. A control
// mutation or a test reset changes the state this snapshot reports, and leaving
// the cache standing would serve the previous answer for up to one second.
func (c *snapshotCollector) reset() {
	c.mu.Lock()
	c.cached, c.cachedAt = nil, time.Time{}
	c.mu.Unlock()
}

func (c *snapshotCollector) get(now time.Time) (*nodeSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached != nil && now.Sub(c.cachedAt) < snapshotCacheTTL {
		return c.cached, nil
	}
	snapshot, err := c.build()
	if err != nil {
		return nil, err
	}
	c.cached, c.cachedAt = snapshot, now
	return snapshot, nil
}

// snapshotStateThresholds mirror the 3.23-fix provider's derivation.
const (
	snapshotStartingWindow = 120 * time.Second
	snapshotIdleBps        = 5120 // 5 KiB/s, the same idle default urnet-tools update --idle uses
)

// minerRestartState is the restart picture shared by the control socket's
// snapshot reply and the /metrics startup gauges (metrics_provider.go). It is
// derived from the run marker beginControlRun consumed plus the version
// breadcrumb, the same inputs v33's detectStartup/classifyRestart read.
type minerRestartState struct {
	Reason          string
	CleanShutdown   bool
	PreviousVersion string
	HadPriorRun     bool
}

// readMinerRestartState derives the restart picture. A clean exit (and the
// hotswap/update paths, which also write the marker) is clean; a start with
// prior state but no marker is a crash; no prior state at all is a first
// start.
func readMinerRestartState() minerRestartState {
	marker, hadPriorRun := controlRuntime.markerSnapshot()
	state := minerRestartState{Reason: "first-start", HadPriorRun: hadPriorRun}
	if !hadPriorRun {
		return state
	}
	state.PreviousVersion = marker.Version
	if state.PreviousVersion == "" {
		state.PreviousVersion = controlRuntime.lastStartedVersionSnapshot()
	}
	switch marker.Reason {
	case "clean":
		state.Reason, state.CleanShutdown = "clean", true
	case "hotswap":
		state.Reason, state.CleanShutdown = "hotswap", true
	case "update":
		state.Reason, state.CleanShutdown = "update", true
	default:
		// With no marker, a different version means the binary was replaced.
		// That is an update, not a crash, as the 3.23-fix provider reports it.
		if state.PreviousVersion != "" && state.PreviousVersion != minerControlVersion() {
			state.Reason = "update"
		} else {
			state.Reason = "unclean"
		}
	}
	return state
}

// buildMinerSnapshot assembles the node snapshot from the miner's state.
func buildMinerSnapshot() (*nodeSnapshot, error) {
	now := time.Now()
	startedAt := controlRuntime.startedAtSnapshot()
	if startedAt.IsZero() {
		// A socket without a wired run (an embedded use or a test): report the
		// state honestly rather than fail the command.
		startedAt = now
	}
	uptime := now.Sub(startedAt)
	if uptime < 0 {
		uptime = 0
	}

	restartState := readMinerRestartState()
	restart := snapshotRestart{Reason: restartState.Reason, CleanShutdown: restartState.CleanShutdown}

	proxies, proxyNote := snapshotProxyCounts()
	// An unreadable proxy state yields zero counts, which are not a reading.
	proxiesKnown := proxyNote == ""
	if scan := proxyScanState(); scan.Running || !scan.Started.IsZero() {
		copyOf := scan
		proxies.Scan = &copyOf
	}
	// The line is about proxies, so a provider with none does not send it.
	if 0 < proxies.Up+proxies.Degraded+proxies.Connecting+proxies.Dead {
		proxies.ClientIPv6 = clientIPv6Snapshot()
	}
	if udp, v6, ok := globalProxyUDPCheck.directResult(); ok {
		proxies.Direct = &snapshotDirectCapability{
			UDP:     udp.Status.String(),
			IPv6:    v6.String(),
			TCPExit: udp.TCPExit,
			UDPExit: udp.UDPExit,
			At:      udp.CheckedAt,
		}
	}
	_, _, clients, haveCounters := controlRuntime.counterTotals()
	display := controlRuntime.displayTrafficReading()
	pressure := currentPressure()
	nowRate, avg1m, avg5m, seq, history := controlRuntime.rate.rates()
	totalNow, totalAvg1m, totalAvg5m, totalHistory := controlRuntime.rate.totalHistory()

	snap := &nodeSnapshot{
		V:               1,
		Version:         minerControlVersion(),
		PreviousVersion: restartState.PreviousVersion,
		StartedAt:       startedAt.UTC(),
		Now:             now.UTC(),
		UptimeSeconds:   uptime.Seconds(),
		Busy:            avg1m >= snapshotIdleBps,
		H3Mode:          resolveH3Mode(globalControlState, currentProxyResolution()).String(),
		Rate: snapshotRate{
			NowBps:                 nowRate,
			Avg1mBps:               avg1m,
			Avg5mBps:               avg5m,
			HistoryIntervalSeconds: 1,
			HistorySeq:             seq,
			HistoryBps:             history,
		},
		Clients:          clients,
		Pressure:         pressure,
		Proxies:          proxies,
		ProxiesKnown:     proxiesKnown,
		CountsKnown:      haveCounters,
		Restart:          restart,
		Resources:        collectMinerResources(),
		IdentityRecovery: identityRecoveryStatus(),
	}
	// The running pool's identity provenance, when a provide run has started.
	// A provider that has not run yet omits the block rather than claiming
	// that no slot reused its id.
	if reused, minted, live := providerClientIDCounts(); live {
		snap.ClientIDs = &snapshotClientIDs{Reused: reused, Minted: minted}
	}
	if haveCounters {
		directions := controlRuntime.directions.block()
		tr := &snapshotTraffic{
			// BillableBytes and TotalBytes count this process only; saved
			// totals live in the lifetime fields below.
			BillableBytes: display.All.BillableRx + display.All.BillableTx,
			TotalBytes:    display.All.TotalRx + display.All.TotalTx,
			DirectSession: &snapshotSessionBytes{
				Billable: display.Direct.BillableRx + display.Direct.BillableTx,
				Total:    display.Direct.TotalRx + display.Direct.TotalTx,
			},
			TotalNowBps:     totalNow,
			TotalAvg1mBps:   totalAvg1m,
			TotalAvg5mBps:   totalAvg5m,
			TotalHistoryBps: totalHistory,
			Directions:      &directions,
		}
		if lifetimeStore != nil {
			lb, lm := lifetimeStore.TrafficTotals()
			tr.LifetimeBillableBytes = &lb
			tr.LifetimeTotalBytes = &lm
			// An approximate start means the totals include history from a
			// time the store did not record, so there is no date to report.
			if since, approx := lifetimeStore.Started(); !since.IsZero() && !approx {
				since = since.UTC()
				tr.LifetimeTrafficSince = &since
			}
			if since, approx := lifetimeStore.MovedStarted(); !since.IsZero() {
				since = since.UTC()
				tr.LifetimeMovedSince, tr.LifetimeMovedSinceApprox = &since, approx
			}
		}
		snap.Traffic = tr
	}
	snap.UniqueClients = uniqueClientSnapshot(now)
	snap.Actions = operatorFeed.recent(operatorFeedSnapshot)
	if restartState.PreviousVersion == minerControlVersion() {
		snap.PreviousVersion = ""
	}

	// The SDK supplies process-wide sessions while a provider device is running.
	sessionsKnown := false
	if pq, ok := minerSnapshotPQECounts(); ok {
		snap.Sessions = snapshotSessionsFromPQE(pq, sessionLifetimeSnapshot())
		sessionsKnown = true
	}
	slotTotal, slotConnected, slotReady, haveSlots := controlRuntime.slotSummary(context.Background())
	notes := []string{}
	if haveSlots {
		notes = append(notes, fmt.Sprintf("slots: %d total, %d connected, %d ready", slotTotal, slotConnected, slotReady))
	}
	if !haveCounters {
		notes = append(notes, "traffic counters are not available yet (the provide loop has not started)")
	} else {
		notes = append(notes, "traffic counters cover TCP through the connect engine; billable bytes come from the relay observers")
	}
	if !sessionsKnown {
		notes = append(notes, "sessions.pqe/classical and handshake stages are unavailable while no provider device is running (reported as 0, handshake omitted)")
	}
	if snap.UniqueClients != nil {
		notes = append(notes, "unique_clients counts cumulative client-ID discoveries; an ID that returns after 24h without traffic counts again; hour and day are distinct within their window")
	}
	notes = append(notes, smartDialerNote())
	if proxyNote != "" {
		notes = append(notes, proxyNote)
	}
	snap.MinerNotes = notes

	// State derivation, in the same order as the 3.23-fix provider: a failed
	// URL source is degraded at once, a warmup window is starting, an
	// unhealthy pool or pressure is degraded, then idle or flowing.
	switch {
	case proxyResolutionStatus.Load() == proxyResolutionFailed:
		snap.State = "degraded"
		snap.StateReason = "proxy URL source failed: " + getProxyResolutionReason()
	case uptime < snapshotStartingWindow:
		snap.State = "starting"
	case proxies.total() > 0 && 2*(proxies.Dead+proxies.Degraded) > proxies.total():
		snap.State = "degraded"
		snap.StateReason = fmt.Sprintf("%d of %d proxies down", proxies.Dead+proxies.Degraded, proxies.total())
	case pressure >= 0.8:
		snap.State = "degraded"
		snap.StateReason = fmt.Sprintf("resource pressure %.2f", pressure)
	case avg1m < snapshotIdleBps:
		snap.State = "idle"
		snap.IdleHint = idleHintText(proxies)
	default:
		snap.State = "flowing"
	}

	snap.RestartPending = restartPendingFromControlState()
	return snap, nil
}

// snapshotProxyCounts maps the proxy manager's desired set plus this run's
// health evidence onto the snapshot's counters. A saved proxy.state grade is
// not a live state: Up counts only identities this process saw up, a launched
// proxy not yet observed is connecting, and the saved-up startup cohort is
// reported separately in SavedUnreached.
func snapshotProxyCounts() (snapshotProxies, string) {
	counts := snapshotProxies{DirectExcluded: true}
	state, err := readProxyState()
	if err != nil {
		return counts, fmt.Sprintf("proxy state is unreadable: %v", err)
	}
	evidence := proxyLiveHealthEvidenceFn()
	running := map[string]struct{}{}
	for _, key := range controlRuntime.runningKeySnapshot() {
		if key != "" {
			running[key] = struct{}{}
		}
	}
	// With a trim cap in force the persisted state still lists the proxies the
	// cap holds back. They are parked on purpose, so they must not count as a
	// down proxy or as part of the pool the state derivation judges.
	parked := map[string]struct{}{}
	if desired, cap, _, ok := currentTrimSelection(); ok && 0 < cap && cap < desired {
		for key := range state.Proxies {
			if key == directProxyKey {
				continue
			}
			if _, isRunning := running[key]; !isRunning {
				parked[key] = struct{}{}
			}
		}
	}
	countOne := func(ev proxyLiveEvidence) {
		if !ev.HeldUntil.IsZero() {
			counts.Held++
			u := ev.HeldUntil.Unix()
			if counts.HeldUntilMin == 0 || u < counts.HeldUntilMin {
				counts.HeldUntilMin = u
			}
			if u > counts.HeldUntilMax {
				counts.HeldUntilMax = u
			}
			return
		}
		switch proxyPoolMemberBucket(ev.Health) {
		case proxyPoolHealthHeld:
			counts.Held++
		case proxyPoolHealthUp:
			counts.Up++
		case proxyPoolHealthDead:
			counts.Dead++
		case proxyPoolHealthDegraded:
			counts.Degraded++
		case proxyPoolHealthParked:
			counts.Parked++
		default:
			counts.Connecting++
		}
	}
	for key := range state.Proxies {
		if key == directProxyKey {
			continue
		}
		if _, isParked := parked[key]; isParked {
			counts.Parked++
			continue
		}
		if ev, ok := evidence[key]; ok {
			countOne(ev)
			continue
		}
		if _, isRunning := running[key]; isRunning {
			// Launched this run, no health observation yet.
			counts.Connecting++
		}
		// Otherwise only a saved proxy.state grade: not a live claim.
	}
	for key, ev := range evidence {
		if key == directProxyKey {
			continue
		}
		if _, known := state.Proxies[key]; known {
			continue
		}
		countOne(ev)
	}
	counts.SavedUnreached = savedProxyUnreachedCount()
	// Trim: only a process that made a trim decision reports one, so the fields
	// are filled together and a command reader can never invent a selection.
	// The presence flag carries a cleared cap: zero means "no cap", not
	// "this build does not report".
	if desired, cap, source, ok := currentTrimSelection(); ok {
		counts.TrimReported = true
		counts.Configured = desired
		counts.TrimCap = cap
		counts.TrimCapSource = source
	}
	return counts, ""
}

// idleHintText is the plain-language reason the node is idle.
func idleHintText(proxies snapshotProxies) string {
	total := proxies.total()
	switch {
	case total == 0:
		return "no proxies configured"
	case proxies.Up == 0:
		return fmt.Sprintf("all %d proxies down or connecting", total)
	case 2*proxies.Up < total:
		return fmt.Sprintf("only %d of %d proxies connected", proxies.Up, total)
	}
	return fmt.Sprintf("no traffic offered (%d/%d proxies up)", proxies.Up, total)
}

// restartPendingFromControlState reports whether a restart-required key now
// differs from the value the process started with.
func restartPendingFromControlState() bool {
	startup := startupValues()
	for key, started := range startup {
		current, ok := globalControlState.get(key)
		if !ok {
			continue
		}
		if key == "ramlogs" {
			if controlTruthy(current) != controlTruthy(started) {
				return true
			}
			continue
		}
		if current != started {
			return true
		}
	}
	return false
}

// controlTruthy accepts the boolean spellings the client uses.
func controlTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "on", "true", "yes":
		return true
	}
	return false
}

// collectMinerResources reads the process's own resource picture.
func collectMinerResources() snapshotResources {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	resources := snapshotResources{
		HeapInuseBytes: mem.HeapInuse,
		Goroutines:     runtime.NumGoroutine(),
	}
	if open, limit, ok := controlReportOpenFDs(); ok {
		openCopy, limitCopy := open, limit
		resources.OpenFDs = &openCopy
		resources.FDLimit = &limitCopy
	}
	if sec, ok := readProcessCPUSeconds(); ok {
		at := time.Now().UnixMilli()
		resources.CPUSeconds, resources.CPUAtUnixMilli = &sec, &at
	}
	collectMinerPlatformResources(&resources)
	return resources
}

// trafficProcessEpoch identifies this process's counter set. It is set once
// at start so a reader can discard samples that spanned a restart.
var trafficProcessEpoch = time.Now().UnixNano()

// buildMinerTraffic is the light live-counter reply: this process's own byte
// counters (excluding restored seeds and hot-swap catch-up), read now with
// the directional and per-family figures from the same read so a reader can
// split one reply without mixing baselines.
func buildMinerTraffic() (*liveTraffic, error) {
	reading := controlRuntime.displayTrafficReading()
	if !reading.OK {
		return nil, fmt.Errorf("traffic counters are not available yet (the provide loop has not started)")
	}
	lanes := reading.All
	now := time.Now()
	return &liveTraffic{
		ProcessEpoch:      trafficProcessEpoch,
		AtUnixNano:        now.UnixNano(),
		BillableBytes:     lanes.BillableRx + lanes.BillableTx,
		TotalBytes:        lanes.TotalRx + lanes.TotalTx,
		BillableRxBytes:   lanes.BillableRx,
		BillableTxBytes:   lanes.BillableTx,
		TotalRxBytes:      lanes.TotalRx,
		TotalTxBytes:      lanes.TotalTx,
		BillableRxBytesV6: lanes.BillableRxV6,
		BillableTxBytesV6: lanes.BillableTxV6,
		TotalRxBytesV6:    lanes.TotalRxV6,
		TotalTxBytesV6:    lanes.TotalTxV6,
		Transports:        observedLiveTransports(now),
	}, nil
}

// buildMinerTrimPreview computes what a trim to count would shed, from this
// process's running set (the manager's desired set minus what is held), the
// persisted state and the URL cache. This is the reply the CLI's
// `proxy trim --preview` receives over the socket.
func buildMinerTrimPreview(count int) (string, error) {
	state, err := readProxyState()
	if err != nil {
		return "", fmt.Errorf("could not read provider state: %v", err)
	}
	urlState, _ := readProxyURLState()
	running := controlRuntime.runningKeySnapshot()
	if len(running) == 0 {
		// Before the provide loop publishes its slots (or in a state dir whose
		// slots were never launched), fall back to the live health keys.
		running = proxyLiveHealthKeys()
	}
	// The shed ranking protects what a proxy has EARNED: this run's billable
	// bytes per identity (the counters the provide loop publishes) with the
	// decayed earnings score behind them, so an idle proxy is shed before a
	// revenue stream (v33 runningProxyEarnings).
	return trimPreviewText(state, urlState, running, runningProxyEarnings(), count), nil
}

// buildMinerAuditStatus reports the audit engine's last completed tick.
func buildMinerAuditStatus() (*proxyAuditStatus, error) {
	return proxyAuditStatusSnapshot(), nil
}
