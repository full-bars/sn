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
// H1 diagnostics are per device. PQE counts are process-wide in the SDK.

type liveProviderStatsSource interface {
	GetProviderPacketStats() *sdk.PacketStats
	GetProviderTransportDiagnostics() *sdk.ProviderTransportDiagnostics
}

var liveProviderStats = struct {
	mu      sync.Mutex
	sources map[liveProviderStatsSource]struct{}
}{sources: map[liveProviderStatsSource]struct{}{}}

// registerLiveProviderStatsSource adds one slot's provider device to the live
// H1 connection gauge and returns the teardown. Call it after the device close
// has been deferred so the teardown runs before the device closes.
func registerLiveProviderStatsSource(src liveProviderStatsSource) (retire func()) {
	if src == nil {
		return func() {}
	}
	liveProviderStats.mu.Lock()
	liveProviderStats.sources[src] = struct{}{}
	liveProviderStats.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			liveProviderStats.mu.Lock()
			delete(liveProviderStats.sources, src)
			liveProviderStats.mu.Unlock()
		})
	}
}

func resetLiveProviderStatsForTest() {
	liveProviderStats.mu.Lock()
	liveProviderStats.sources = map[liveProviderStatsSource]struct{}{}
	liveProviderStats.mu.Unlock()
}

// liveProviderH1Connections sums the live H1 carrier gauges across the
// registered provider devices. It reads each device's packet stats outside the
// registry lock.
func liveProviderH1Connections() (webSocket, h1Plus int64) {
	liveProviderStats.mu.Lock()
	sources := make([]liveProviderStatsSource, 0, len(liveProviderStats.sources))
	for src := range liveProviderStats.sources {
		sources = append(sources, src)
	}
	liveProviderStats.mu.Unlock()
	for _, src := range sources {
		ws, plus := providerH1Connections(src)
		webSocket += ws
		h1Plus += plus
	}
	return webSocket, h1Plus
}

// providerH1Connections reads the H1 carrier row from one device's provider
// packet stats.
func providerH1Connections(src liveProviderStatsSource) (webSocket, h1Plus int64) {
	stats := src.GetProviderPacketStats()
	if stats == nil || stats.TransportStats == nil {
		return 0, 0
	}
	for i := 0; i < stats.TransportStats.Len(); i += 1 {
		carrier := stats.TransportStats.Get(i)
		if carrier == nil || carrier.TransportType != sdk.TransportTypeH1 {
			continue
		}
		return carrier.H1WebSocketConnectionCount, carrier.H1PlusConnectionCount
	}
	return 0, 0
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
	liveProviderStats.mu.Lock()
	sources := make([]liveProviderStatsSource, 0, len(liveProviderStats.sources))
	for src := range liveProviderStats.sources {
		sources = append(sources, src)
	}
	liveProviderStats.mu.Unlock()
	out := make([]*sdk.ProviderTransportDiagnostics, 0, len(sources))
	for _, src := range sources {
		if d := src.GetProviderTransportDiagnostics(); d != nil {
			out = append(out, d)
		}
	}
	return out
}

func observedLiveTransports(now time.Time) *liveTransports {
	var c connect.H1ConnectionStatsSnapshot
	var wsAttempts, wsFailures, plusAttempts, plusFailures uint64
	var wsError, plusError string
	var wsOld, plusOld, retry int64
	var available bool
	earliest := func(a, b int64) int64 {
		if b != 0 && (a == 0 || b < a) {
			return b
		}
		return a
	}
	for _, d := range liveDeviceDiagnostics() {
		if h := d.H1Connections; h != nil {
			available = true
			c.WebSocketConnectionCount += h.WebSocketConnectionCount
			c.H1PlusConnectionCount += h.H1PlusConnectionCount
			if h.WebSocketConnectionCount > 0 {
				wsOld = earliest(wsOld, h.WebSocketOldestUnixMilli)
			}
			if h.H1PlusConnectionCount > 0 {
				plusOld = earliest(plusOld, h.H1PlusOldestUnixMilli)
			}
			retry = earliest(retry, h.NextRetryUnixMilli)
		}
		if h := d.H1WebSocketUpgrade; h != nil {
			wsAttempts += uint64(max(h.Attempts, 0))
			wsFailures += uint64(max(h.Failures, 0))
			if h.LastErrorClass != "" && (wsError == "" || h.LastErrorClass < wsError) {
				wsError = h.LastErrorClass
			}
		}
		if h := d.H1PlusUpgrade; h != nil {
			plusAttempts += uint64(max(h.Attempts, 0))
			plusFailures += uint64(max(h.Failures, 0))
			if h.LastErrorClass != "" && (plusError == "" || h.LastErrorClass < plusError) {
				plusError = h.LastErrorClass
			}
		}
	}
	h3, dns, pump := connect.H3TransportObservations()
	out := observedLiveTransportsFrom(now, connect.TransportModeStats(), c, h3, dns, pump, connect.H3DatagramCounters())
	if available {
		out.H1WebSocket.Attempts, out.H1WebSocket.Failures = &wsAttempts, &wsFailures
		out.H1Plus.Attempts, out.H1Plus.Failures = &plusAttempts, &plusFailures
		asTime := func(ms int64) time.Time {
			if ms == 0 {
				return time.Time{}
			}
			return time.UnixMilli(ms)
		}
		out.H1WebSocket.observe(now, asTime(wsOld), asTime(retry), wsError)
		out.H1Plus.observe(now, asTime(plusOld), asTime(retry), plusError)
	}
	return out
}

// The SDK returns the same process-wide PQE snapshot from every running device.
var minerSnapshotPQECounts = func() (connect.PQECounts, bool) {
	for _, d := range liveDeviceDiagnostics() {
		if p := d.PQE; p != nil {
			out := connect.PQECounts{ActivePQE: p.ActivePQE, ActiveClas: p.ActiveClas, PQELifetime: p.PQELifetime, ClasLifetime: p.ClasLifetime, Attempts: p.Attempts, Established: p.Established, TLSFailed: p.TLSFailed, Verified: p.Verified, IdentityFailed: p.IdentityFailed}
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
// handshake funnel and the eight most frequent TLS curves.
func snapshotSessionsFromPQE(pq connect.PQECounts) snapshotSessions {
	handshake := &snapshotHandshake{
		Attempts: &pq.Attempts, TLSOK: &pq.Established, TLSFailed: &pq.TLSFailed,
		Verified: &pq.Verified, IdentityFailed: &pq.IdentityFailed,
		PQE: &pq.PQELifetime, NoPQE: &pq.ClasLifetime,
	}
	for _, curve := range pq.Curves[:min(len(pq.Curves), 8)] {
		handshake.Curves = append(handshake.Curves, snapshotHandshakeCurve{Curve: curve.Curve, Count: &curve.Count})
	}
	return snapshotSessions{PQE: pq.ActivePQE, Classical: pq.ActiveClas, Handshake: handshake}
}
