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
// What the pinned connect exposes process-wide works directly: the H1 split and
// all mode counters come from connect.TransportModeStats, the H3/DNS/DNS-pump
// observations from connect.H3TransportObservations, and the H3 DATAGRAM drop
// count from connect.H3DatagramCounters. The provider's H1 live connection
// gauges are per-device in the pinned sdk, which keeps its H1ConnectionStats
// internal; the counts are exported on each device's provider packet stats
// (sdk.PacketStats.TransportStats, TransportTypeH1), so the miner sums them
// across the provider devices it runs. The sdk wires no H1PlusStats to the
// provider carrier and exposes no EncryptionSessionManager, so H1 upgrade
// attempts/failures, H1 connection ages and the handshake block have no source
// here and are left absent rather than reported as zeros.

// liveProviderStatsSource is the slice of *sdk.DeviceLocal the live H1 gauge
// reads. An interface so tests can drive it without a live provider.
type liveProviderStatsSource interface {
	GetProviderPacketStats() *sdk.PacketStats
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

// observedLiveTransports reads the process-wide connect transport state and the
// miner's live H1 gauges.
func observedLiveTransports(now time.Time) *liveTransports {
	ws, plus := liveProviderH1Connections()
	conns := connect.H1ConnectionStatsSnapshot{
		WebSocketConnectionCount: ws,
		H1PlusConnectionCount:    plus,
	}
	h3, dns, pump := connect.H3TransportObservations()
	return observedLiveTransportsFrom(now, connect.TransportModeStats(), conns, h3, dns, pump, connect.H3DatagramCounters())
}

// minerSnapshotPQECounts returns the summed PQE and handshake counts across the
// provider's live encryption session managers. The pinned sdk keeps each
// provider's EncryptionSessionManager private, so no source is wired and the
// snapshot omits the handshake block rather than reporting zeros. Wire it when
// the sdk exposes connect.EncryptionSessionManager.PQECounts for the devices it
// builds.
var minerSnapshotPQECounts = func() (connect.PQECounts, bool) {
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
