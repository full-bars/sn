package miner

import (
	"sync"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
)

// live_transports.go ports the 3.23-fix provider's live transport diagnostics
// (provider/node_snapshot.go, liveTransportsSample and observedLiveTransports)
// onto the miner's control socket replies.
//
// H1 connection gauges and ages are per device. The H1 upgrade counters sum
// across the running devices and the slots that have stopped, so they never
// step down when a slot retires. PQE counts are process-wide in the SDK.

type liveProviderStatsSource interface {
	GetProviderTransportDiagnostics() *sdk.ProviderTransportDiagnostics
}

// liveH1UpgradeCounts is one H1 carrier's upgrade attempts, failures and last
// error class: one device's reading, or the process-wide retired total.
type liveH1UpgradeCounts struct {
	attempts       uint64
	failures       uint64
	lastErrorClass string
}

// add folds another reading into the counts. The lexically first non-empty
// error class wins, so the sum does not depend on map iteration order.
func (c *liveH1UpgradeCounts) add(other liveH1UpgradeCounts) {
	c.attempts += other.attempts
	c.failures += other.failures
	if other.lastErrorClass != "" && (c.lastErrorClass == "" || other.lastErrorClass < c.lastErrorClass) {
		c.lastErrorClass = other.lastErrorClass
	}
}

// liveH1UpgradePair is both carriers' upgrade readings. The reported flags
// separate "zero attempts" from "no observation", so a partial snapshot leaves
// the field out instead of sending a zero.
type liveH1UpgradePair struct {
	webSocket         liveH1UpgradeCounts
	h1Plus            liveH1UpgradeCounts
	webSocketReported bool
	h1PlusReported    bool
}

// liveProviderSource is one registered slot device and the highest upgrade
// counts read from it. The last reading is kept so a device that has already
// closed still contributes its final totals when it retires.
type liveProviderSource struct {
	src  liveProviderStatsSource
	last liveH1UpgradePair
}

var liveProviderStats = struct {
	mu      sync.Mutex
	sources map[liveProviderStatsSource]*liveProviderSource
	retired liveH1UpgradePair
}{sources: map[liveProviderStatsSource]*liveProviderSource{}}

// registerLiveProviderStatsSource adds one slot's provider device to the live
// H1 gauges and upgrade counters and returns the teardown. Call it after the
// device close has been deferred so the teardown runs while the device is
// still live. A device registers once for its life; the teardown moves its
// final upgrade counts into the process-wide retired totals so the counters
// never step down when the slot stops.
func registerLiveProviderStatsSource(src liveProviderStatsSource) (retire func()) {
	if src == nil {
		return func() {}
	}
	liveProviderStats.mu.Lock()
	if _, ok := liveProviderStats.sources[src]; !ok {
		liveProviderStats.sources[src] = &liveProviderSource{src: src}
	}
	liveProviderStats.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			final := readLiveH1Upgrades(src)
			liveProviderStats.mu.Lock()
			defer liveProviderStats.mu.Unlock()
			entry, ok := liveProviderStats.sources[src]
			if !ok {
				return
			}
			delete(liveProviderStats.sources, src)
			retireLiveH1Upgrades(&liveProviderStats.retired, mergeLiveH1UpgradePair(entry.last, final))
		})
	}
}

func resetLiveProviderStatsForTest() {
	liveProviderStats.mu.Lock()
	liveProviderStats.sources = map[liveProviderStatsSource]*liveProviderSource{}
	liveProviderStats.retired = liveH1UpgradePair{}
	liveProviderStats.mu.Unlock()
}

// snapshotLiveProviderStats copies the registered sources and the retired
// totals so device readings happen outside the registry lock.
func snapshotLiveProviderStats() (sources []*liveProviderSource, retired liveH1UpgradePair) {
	liveProviderStats.mu.Lock()
	defer liveProviderStats.mu.Unlock()
	sources = make([]*liveProviderSource, 0, len(liveProviderStats.sources))
	for _, entry := range liveProviderStats.sources {
		sources = append(sources, entry)
	}
	return sources, liveProviderStats.retired
}

// readLiveH1Upgrades reads both carriers' upgrade observations from one device.
func readLiveH1Upgrades(src liveProviderStatsSource) liveH1UpgradePair {
	if src == nil {
		return liveH1UpgradePair{}
	}
	return liveH1UpgradesFromDiagnostics(src.GetProviderTransportDiagnostics())
}

// liveH1UpgradesFromDiagnostics copies the two upgrade observations out of one
// device's diagnostics.
func liveH1UpgradesFromDiagnostics(d *sdk.ProviderTransportDiagnostics) liveH1UpgradePair {
	if d == nil {
		return liveH1UpgradePair{}
	}
	var out liveH1UpgradePair
	if h := d.H1WebSocketUpgrade; h != nil {
		out.webSocketReported = true
		out.webSocket = liveH1UpgradeCounts{
			attempts:       uint64(max(h.Attempts, 0)),
			failures:       uint64(max(h.Failures, 0)),
			lastErrorClass: h.LastErrorClass,
		}
	}
	if h := d.H1PlusUpgrade; h != nil {
		out.h1PlusReported = true
		out.h1Plus = liveH1UpgradeCounts{
			attempts:       uint64(max(h.Attempts, 0)),
			failures:       uint64(max(h.Failures, 0)),
			lastErrorClass: h.LastErrorClass,
		}
	}
	return out
}

// mergeLiveH1UpgradePair keeps the highest counts of two readings of one
// device. The freshest non-empty error class wins.
func mergeLiveH1UpgradePair(older, newer liveH1UpgradePair) liveH1UpgradePair {
	out := older
	if newer.webSocketReported {
		out.webSocket = mergeLiveH1UpgradeCounts(older.webSocket, newer.webSocket)
		out.webSocketReported = true
	}
	if newer.h1PlusReported {
		out.h1Plus = mergeLiveH1UpgradeCounts(older.h1Plus, newer.h1Plus)
		out.h1PlusReported = true
	}
	return out
}

func mergeLiveH1UpgradeCounts(older, newer liveH1UpgradeCounts) liveH1UpgradeCounts {
	out := liveH1UpgradeCounts{
		attempts:       max(older.attempts, newer.attempts),
		failures:       max(older.failures, newer.failures),
		lastErrorClass: older.lastErrorClass,
	}
	if newer.lastErrorClass != "" {
		out.lastErrorClass = newer.lastErrorClass
	}
	return out
}

// retireLiveH1Upgrades folds a departed device's readings into the
// process-wide totals.
func retireLiveH1Upgrades(retired *liveH1UpgradePair, pair liveH1UpgradePair) {
	if pair.webSocketReported {
		retired.webSocket.add(pair.webSocket)
		retired.webSocketReported = true
	}
	if pair.h1PlusReported {
		retired.h1Plus.add(pair.h1Plus)
		retired.h1PlusReported = true
	}
}

// rememberLiveProviderH1Upgrades keeps the highest upgrade reading seen from
// each device, so its retirement still has the totals when the device stops
// reporting before it closes.
func rememberLiveProviderH1Upgrades(sources []*liveProviderSource, reads []liveH1UpgradePair) {
	liveProviderStats.mu.Lock()
	defer liveProviderStats.mu.Unlock()
	for i, entry := range sources {
		if !reads[i].webSocketReported && !reads[i].h1PlusReported {
			continue
		}
		entry.last = mergeLiveH1UpgradePair(entry.last, reads[i])
	}
}

// liveTransportsSample copies the mode counters and the live H1 gauge into the
// transports block.
func liveTransportsSample(modes connect.TransportModeStatsSnapshot, conns connect.H1ConnectionStatsSnapshot) *liveTransports {
	transports := &liveTransports{
		H1WebSocket: &liveTransport{
			BytesTx:  modes.H1WebSocketBytesTx,
			BytesRx:  modes.H1WebSocketBytesRx,
			FramesTx: modes.H1WebSocketFramesTx,
			FramesRx: modes.H1WebSocketFramesRx,
			Up:       conns.WebSocketConnectionCount,
		},
		H1Plus: &liveTransport{
			BytesTx:  modes.H1PlusBytesTx,
			BytesRx:  modes.H1PlusBytesRx,
			FramesTx: modes.H1PlusFramesTx,
			FramesRx: modes.H1PlusFramesRx,
			Up:       conns.H1PlusConnectionCount,
		},
	}
	if carried(modes.H3FramesTx, modes.H3FramesRx, modes.H3BytesTx, modes.H3BytesRx, modes.H3Up) || modes.H3Attempts > 0 {
		transports.H3 = &liveTransport{
			BytesTx:  modes.H3BytesTx,
			BytesRx:  modes.H3BytesRx,
			FramesTx: modes.H3FramesTx,
			FramesRx: modes.H3FramesRx,
			Up:       modes.H3Up,
			Attempts: &modes.H3Attempts,
			Failures: &modes.H3ConnectFailures,
		}
	}
	if carried(modes.Dns.FramesTx, modes.Dns.FramesRx, modes.Dns.BytesTx, modes.Dns.BytesRx, modes.Dns.Up) || modes.Dns.Attempts > 0 || modes.Dns.Drops > 0 {
		transports.DNS = &liveTransport{
			BytesTx:  modes.Dns.BytesTx,
			BytesRx:  modes.Dns.BytesRx,
			FramesTx: modes.Dns.FramesTx,
			FramesRx: modes.Dns.FramesRx,
			Up:       modes.Dns.Up,
			Attempts: &modes.Dns.Attempts,
			Failures: &modes.Dns.ConnectFailures,
		}
	}
	if carried(modes.DnsPump.FramesTx, modes.DnsPump.FramesRx, modes.DnsPump.BytesTx, modes.DnsPump.BytesRx, modes.DnsPump.Up) || modes.DnsPump.Attempts > 0 || modes.DnsPump.Drops > 0 {
		transports.DNSPump = &liveTransport{
			BytesTx:  modes.DnsPump.BytesTx,
			BytesRx:  modes.DnsPump.BytesRx,
			FramesTx: modes.DnsPump.FramesTx,
			FramesRx: modes.DnsPump.FramesRx,
			Up:       modes.DnsPump.Up,
			Attempts: &modes.DnsPump.Attempts,
			Failures: &modes.DnsPump.ConnectFailures,
		}
	}
	return transports
}

// carried reports whether a mode has ever carried a frame or has a connection
// up now. A mode that has never been used is left out of the block.
func carried(framesTx, framesRx, bytesTx, bytesRx uint64, up int64) bool {
	return framesTx|framesRx|bytesTx|bytesRx != 0 || up != 0
}

func (t *liveTransport) observe(now time.Time, oldest, nextRetry time.Time, lastError string) {
	if t == nil {
		return
	}
	if t.Up > 0 && !oldest.IsZero() {
		t.OldestSessionMS = new(max(now.Sub(oldest).Milliseconds(), 0))
	}
	if nextRetry.After(now) {
		left := nextRetry.Sub(now)
		t.NextRetryMS = new(max(left.Milliseconds(), 1))
	}
	t.LastErrorClass = lastError
}

// observedLiveTransportsFrom builds the block from explicit readings so the
// observation mapping is testable without live sockets.
func observedLiveTransportsFrom(
	now time.Time,
	modes connect.TransportModeStatsSnapshot,
	conns connect.H1ConnectionStatsSnapshot,
	h3, dns, pump connect.TransportObservations,
	datagram connect.H3DatagramSnapshot,
) *liveTransports {
	out := liveTransportsSample(modes, conns)
	out.H3.observe(now, h3.Oldest, h3.NextRetry, h3.LastErrorClass)
	out.DNS.observe(now, dns.Oldest, dns.NextRetry, dns.LastErrorClass)
	out.DNSPump.observe(now, pump.Oldest, pump.NextRetry, pump.LastErrorClass)
	if out.H3 != nil {
		out.H3.DatagramDrops = new(datagram.RxDrops)
	}
	return out
}

// liveDeviceDiagnostics reads all slot devices without holding the registry lock.
func liveDeviceDiagnostics() []*sdk.ProviderTransportDiagnostics {
	sources, _ := snapshotLiveProviderStats()
	out := make([]*sdk.ProviderTransportDiagnostics, 0, len(sources))
	for _, entry := range sources {
		if d := entry.src.GetProviderTransportDiagnostics(); d != nil {
			out = append(out, d)
		}
	}
	return out
}

// liveH1Observations is the H1 carrier readings gathered from every registered
// device plus the retired upgrade totals. The connection gauges and the two
// upgrade observations carry their own flags, so a snapshot that reports one
// and not the other leaves the missing fields out instead of sending zeros.
type liveH1Observations struct {
	connections      bool
	webSocketUpgrade bool
	h1PlusUpgrade    bool
	conns            connect.H1ConnectionStatsSnapshot
	webSocketOldest  time.Time
	h1PlusOldest     time.Time
	nextRetry        time.Time
	webSocket        liveH1UpgradeCounts
	h1Plus           liveH1UpgradeCounts
}

// applyLiveH1Observations layers the connection ages, the shared retry time and
// the upgrade counters onto the two H1 carriers of the block.
func applyLiveH1Observations(out *liveTransports, now time.Time, obs liveH1Observations) {
	if out == nil || out.H1WebSocket == nil || out.H1Plus == nil {
		return
	}
	if obs.connections {
		// H1 and H1+ share one dial retry loop, so the retry time is reported
		// on the websocket carrier only, as the 3.23-fix provider does.
		out.H1WebSocket.observe(now, obs.webSocketOldest, obs.nextRetry, "")
		out.H1Plus.observe(now, obs.h1PlusOldest, time.Time{}, "")
	}
	if obs.webSocketUpgrade {
		out.H1WebSocket.Attempts = new(obs.webSocket.attempts)
		out.H1WebSocket.Failures = new(obs.webSocket.failures)
		out.H1WebSocket.LastErrorClass = obs.webSocket.lastErrorClass
	}
	if obs.h1PlusUpgrade {
		out.H1Plus.Attempts = new(obs.h1Plus.attempts)
		out.H1Plus.Failures = new(obs.h1Plus.failures)
		out.H1Plus.LastErrorClass = obs.h1Plus.lastErrorClass
	}
}

// unixMilliTime converts a millisecond timestamp, with zero unset.
func unixMilliTime(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func observedLiveTransports(now time.Time) *liveTransports {
	sources, retired := snapshotLiveProviderStats()
	obs := liveH1Observations{
		webSocketUpgrade: retired.webSocketReported,
		h1PlusUpgrade:    retired.h1PlusReported,
		webSocket:        retired.webSocket,
		h1Plus:           retired.h1Plus,
	}
	reads := make([]liveH1UpgradePair, len(sources))
	nowMilli := now.UnixMilli()
	var wsOld, plusOld, retry int64
	earliest := func(a, b int64) int64 {
		if b != 0 && (a == 0 || b < a) {
			return b
		}
		return a
	}
	for i, entry := range sources {
		d := entry.src.GetProviderTransportDiagnostics()
		if d == nil {
			continue
		}
		if h := d.H1Connections; h != nil {
			obs.connections = true
			obs.conns.WebSocketConnectionCount += h.WebSocketConnectionCount
			obs.conns.H1PlusConnectionCount += h.H1PlusConnectionCount
			if h.WebSocketConnectionCount > 0 {
				wsOld = earliest(wsOld, h.WebSocketOldestUnixMilli)
			}
			if h.H1PlusConnectionCount > 0 {
				plusOld = earliest(plusOld, h.H1PlusOldestUnixMilli)
			}
			// A retry whose time has passed is not reported: another slot's
			// future retry is the next one the provider will dial.
			if h.NextRetryUnixMilli > nowMilli {
				retry = earliest(retry, h.NextRetryUnixMilli)
			}
		}
		reads[i] = liveH1UpgradesFromDiagnostics(d)
		if reads[i].webSocketReported {
			obs.webSocketUpgrade = true
			obs.webSocket.add(reads[i].webSocket)
		}
		if reads[i].h1PlusReported {
			obs.h1PlusUpgrade = true
			obs.h1Plus.add(reads[i].h1Plus)
		}
	}
	rememberLiveProviderH1Upgrades(sources, reads)
	obs.webSocketOldest = unixMilliTime(wsOld)
	obs.h1PlusOldest = unixMilliTime(plusOld)
	obs.nextRetry = unixMilliTime(retry)
	h3, dns, pump := connect.H3TransportObservations()
	out := observedLiveTransportsFrom(now, connect.TransportModeStats(), obs.conns, h3, dns, pump, connect.H3DatagramCounters())
	applyLiveH1Observations(out, now, obs)
	return out
}

// The SDK returns the same process-wide PQE snapshot from every running device.
var minerSnapshotPQECounts = func() (connect.PQECounts, bool) {
	for _, d := range liveDeviceDiagnostics() {
		if p := d.PQE; p != nil {
			out := connect.PQECounts{ActivePQE: p.ActivePQE, ActiveClas: p.ActiveClas, ActiveTLSOnly: p.ActiveTLSOnly, PQELifetime: p.PQELifetime, ClasLifetime: p.ClasLifetime, Attempts: p.Attempts, Established: p.Established, TLSFailed: p.TLSFailed, Verified: p.Verified, IdentityFailed: p.IdentityFailed, TLSOnlyLifetime: p.TLSOnlyLifetime}
			for i := 0; i < p.Curves.Len(); i++ {
				if c := p.Curves.Get(i); c != nil {
					out.Curves = append(out.Curves, connect.CurveCount{Curve: c.Curve, Count: c.Count})
				}
			}
			return out, true
		}
	}
	return connect.PQECounts{}, false
}

// snapshotSessionsFromPQE builds the sessions block, including the lifetime
// handshake funnel, the eight most frequent TLS curves, the live TLS only
// peer count and the persisted all-time encryption totals.
func snapshotSessionsFromPQE(pq connect.PQECounts, lifetime *snapshotSessionLifetime) snapshotSessions {
	handshake := &snapshotHandshake{
		Attempts: &pq.Attempts, TLSOK: &pq.Established, TLSFailed: &pq.TLSFailed,
		Verified: &pq.Verified, IdentityFailed: &pq.IdentityFailed,
		PQE: &pq.PQELifetime, NoPQE: &pq.ClasLifetime,
	}
	for _, curve := range pq.Curves[:min(len(pq.Curves), 8)] {
		handshake.Curves = append(handshake.Curves, snapshotHandshakeCurve{Curve: curve.Curve, Count: &curve.Count})
	}
	tlsOnly := pq.ActiveTLSOnly
	return snapshotSessions{
		PQE:       pq.ActivePQE,
		Classical: pq.ActiveClas,
		TLSOnly:   &tlsOnly,
		Lifetime:  lifetime,
		Handshake: handshake,
	}
}

// sessionLifetimeSnapshot returns the persisted all-time encryption totals,
// or nil when the lifetime store is not running.
func sessionLifetimeSnapshot() *snapshotSessionLifetime {
	if lifetimeStore == nil {
		return nil
	}
	pqe, clas, tlsOnly := lifetimeStore.SessionTotals()
	return &snapshotSessionLifetime{PQE: int64(pqe), Classical: int64(clas), TLSOnly: int64(tlsOnly)}
}
