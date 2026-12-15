package miner

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// The transports block splits H1 into its two carriers and carries the live
// gauge beside the cumulative counters.
func TestLiveTransportsSplitsH1Carriers(t *testing.T) {
	modes := connect.TransportModeStatsSnapshot{
		H1WebSocketFramesTx: 5, H1WebSocketFramesRx: 6,
		H1WebSocketBytesTx: 500, H1WebSocketBytesRx: 600,
		H1PlusFramesTx: 7, H1PlusFramesRx: 8,
		H1PlusBytesTx: 700, H1PlusBytesRx: 800,
	}
	conns := connect.H1ConnectionStatsSnapshot{WebSocketConnectionCount: 2, H1PlusConnectionCount: 3}
	tr := liveTransportsSample(modes, conns)
	if tr.H1WebSocket == nil || tr.H1Plus == nil {
		t.Fatalf("h1 carriers missing: %+v", tr)
	}
	ws, plus := tr.H1WebSocket, tr.H1Plus
	if ws.BytesTx != 500 || ws.BytesRx != 600 || ws.FramesTx != 5 || ws.FramesRx != 6 || ws.Up != 2 {
		t.Fatalf("websocket = %+v", ws)
	}
	if plus.BytesTx != 700 || plus.BytesRx != 800 || plus.FramesTx != 7 || plus.FramesRx != 8 || plus.Up != 3 {
		t.Fatalf("h1+ = %+v", plus)
	}
}

// A provider with H1+ off reports a zero h1_plus rather than hiding the kind,
// so the bar always has both H1 segments.
func TestLiveTransportsKeepsH1PlusWhenIdle(t *testing.T) {
	tr := liveTransportsSample(connect.TransportModeStatsSnapshot{H1WebSocketBytesTx: 10}, connect.H1ConnectionStatsSnapshot{})
	if tr.H1Plus == nil {
		t.Fatal("h1_plus absent with H1+ off")
	}
	if tr.H1Plus.BytesTx != 0 || tr.H1Plus.Up != 0 {
		t.Fatalf("h1_plus not zero: %+v", tr.H1Plus)
	}
}

// Modes the provider never ran are left out instead of sent as zeros, and a
// mode that has attempted connections but not carried a frame yet is kept.
func TestLiveTransportsOmitsUnusedModes(t *testing.T) {
	tr := liveTransportsSample(connect.TransportModeStatsSnapshot{}, connect.H1ConnectionStatsSnapshot{})
	if tr.H3 != nil || tr.DNS != nil || tr.DNSPump != nil {
		t.Fatalf("unused modes reported: h3=%+v dns=%+v pump=%+v", tr.H3, tr.DNS, tr.DNSPump)
	}

	modes := connect.TransportModeStatsSnapshot{
		H3Attempts: 2, H3ConnectFailures: 1,
		Dns:     connect.PtModeSnapshot{Attempts: 1},
		DnsPump: connect.PtModeSnapshot{Attempts: 2, ConnectFailures: 2},
	}
	tr = liveTransportsSample(modes, connect.H1ConnectionStatsSnapshot{})
	if tr.H3 == nil || tr.H3.Attempts == nil || *tr.H3.Attempts != 2 || tr.H3.Failures == nil || *tr.H3.Failures != 1 {
		t.Fatalf("h3 attempts = %+v", tr.H3)
	}
	if tr.DNS == nil || tr.DNS.Attempts == nil || *tr.DNS.Attempts != 1 {
		t.Fatalf("dns = %+v", tr.DNS)
	}
	if tr.DNSPump == nil || tr.DNSPump.Attempts == nil || *tr.DNSPump.Attempts != 2 || tr.DNSPump.Failures == nil || *tr.DNSPump.Failures != 2 {
		t.Fatalf("dns_pump = %+v", tr.DNSPump)
	}
}

// The observations for H3, DNS and the DNS pump report oldest session, next
// retry, last error and datagram drops; the H1 carriers omit fields the sdk
// does not expose rather than reporting zeros.
func TestLiveTransportsReportsDiagnosticsJSON(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	modes := connect.TransportModeStatsSnapshot{
		H1WebSocketBytesTx: 10,
		H3Attempts:         140, H3ConnectFailures: 13, H3Up: 2, H3BytesTx: 57540,
		Dns:     connect.PtModeSnapshot{Attempts: 110, ConnectFailures: 17},
		DnsPump: connect.PtModeSnapshot{Attempts: 3, ConnectFailures: 2, Drops: 1, Up: 1},
	}
	conns := connect.H1ConnectionStatsSnapshot{WebSocketConnectionCount: 1, H1PlusConnectionCount: 4}
	h3 := connect.TransportObservations{Oldest: now.Add(-1460 * time.Second), NextRetry: now.Add(12 * time.Second), LastErrorClass: "timeout"}
	dns := connect.TransportObservations{NextRetry: now.Add(920 * time.Millisecond), LastErrorClass: "canceled"}
	pump := connect.TransportObservations{Oldest: now.Add(-30 * time.Second)}
	tr := observedLiveTransportsFrom(now, modes, conns, h3, dns, pump, connect.H3DatagramSnapshot{RxDrops: 2})
	raw, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for kind, fields := range map[string]map[string]string{
		"h3": {
			"attempts": "140", "failures": "13", "up": "2",
			"oldest_session_ms": "1460000", "next_retry_ms": "12000",
			"last_error_class": `"timeout"`, "datagram_drops": "2",
		},
		"dns": {
			"attempts": "110", "failures": "17", "up": "0",
			"next_retry_ms": "920", "last_error_class": `"canceled"`,
		},
		"dns_pump": {
			"attempts": "3", "failures": "2", "up": "1",
			"oldest_session_ms": "30000",
		},
		"h1_websocket": {"up": "1"},
		"h1_plus":      {"up": "4"},
	} {
		for field, want := range fields {
			if value := string(got[kind][field]); value != want {
				t.Fatalf("%s %s = %q, want %q", kind, field, value, want)
			}
		}
	}
	// The sdk exposes neither H1 upgrade observations nor H1 connection ages,
	// so those fields stay absent on the H1 carriers.
	for _, kind := range []string{"h1_websocket", "h1_plus"} {
		for _, field := range []string{"attempts", "failures", "last_error_class", "oldest_session_ms", "next_retry_ms"} {
			if _, ok := got[kind][field]; ok {
				t.Fatalf("%s unexpectedly reports %s: %s", kind, field, raw)
			}
		}
	}
	// A DNS pump that only dropped packets is still present.
	if _, ok := got["dns_pump"]; !ok {
		t.Fatalf("dns_pump missing: %s", raw)
	}
}

// A mode that has never carried traffic or attempted a connection is absent
// from the JSON block.
func TestLiveTransportsOmitsUnusedModesJSON(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	raw, err := json.Marshal(observedLiveTransportsFrom(now,
		connect.TransportModeStatsSnapshot{},
		connect.H1ConnectionStatsSnapshot{},
		connect.TransportObservations{}, connect.TransportObservations{}, connect.TransportObservations{},
		connect.H3DatagramSnapshot{}))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["h3"]; ok {
		t.Fatalf("unused h3 reported: %s", raw)
	}
	if _, ok := got["dns"]; ok {
		t.Fatalf("unused dns reported: %s", raw)
	}
	if _, ok := got["dns_pump"]; ok {
		t.Fatalf("unused dns_pump reported: %s", raw)
	}
	if _, ok := got["h1_websocket"]; !ok {
		t.Fatalf("h1_websocket missing: %s", raw)
	}
	if _, ok := got["h1_plus"]; !ok {
		t.Fatalf("h1_plus missing: %s", raw)
	}
}

// The live H1 gauges are summed over the registered provider devices, reading
// only the H1 carrier row from each device's packet stats.
func TestLiveProviderH1ConnectionsSumDevices(t *testing.T) {
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)
	a := &fakeProviderPacketStats{webSocket: 2, h1Plus: 3}
	b := &fakeProviderPacketStats{webSocket: 5, h1Plus: 7}
	none := &fakeProviderPacketStats{noProvider: true}
	stopA := registerLiveProviderStatsSource(a)
	stopB := registerLiveProviderStatsSource(b)
	stopNone := registerLiveProviderStatsSource(none)
	t.Cleanup(stopA)
	t.Cleanup(stopB)
	t.Cleanup(stopNone)

	ws, plus := liveProviderH1Connections()
	if ws != 7 || plus != 10 {
		t.Fatalf("h1 connections = %d/%d, want 7/10", ws, plus)
	}
	stopA()
	ws, plus = liveProviderH1Connections()
	if ws != 5 || plus != 7 {
		t.Fatalf("after retire = %d/%d, want 5/7", ws, plus)
	}
}

type fakeProviderPacketStats struct {
	diagnostics *sdk.ProviderTransportDiagnostics
	noProvider  bool
	webSocket   int64
	h1Plus      int64
}

func (f *fakeProviderPacketStats) GetProviderPacketStats() *sdk.PacketStats {
	if f.noProvider {
		return nil
	}
	carriers := sdk.NewTransportPacketStatsList()
	carriers.Add(&sdk.TransportPacketStats{
		TransportType:              sdk.TransportTypeH1,
		H1WebSocketConnectionCount: f.webSocket,
		H1PlusConnectionCount:      f.h1Plus,
	})
	carriers.Add(&sdk.TransportPacketStats{TransportType: sdk.TransportTypeH3})
	return &sdk.PacketStats{TransportStats: carriers}
}

// The traffic reply carries the transports block beside the byte totals and
// stays readable by a client that does not know the block.
func TestLiveTrafficTransportsJSONIsAdditive(t *testing.T) {
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)
	stop := registerLiveProviderStatsSource(&fakeProviderPacketStats{webSocket: 2, h1Plus: 3})
	t.Cleanup(stop)

	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	registry := bandwidth.NewRegistry()
	bw := registry.Register(1)
	bw.TotalTx.Add(4096)
	bw.BillableTx.Add(2048)
	controlRuntime.setBandwidthRegistry(registry)

	sample, err := buildMinerTraffic()
	if err != nil {
		t.Fatalf("buildMinerTraffic: %v", err)
	}
	if sample.Transports == nil || sample.Transports.H1WebSocket == nil || sample.Transports.H1Plus == nil {
		t.Fatalf("traffic reply carries no transports block: %+v", sample.Transports)
	}
	if sample.Transports.H1WebSocket.Up != 2 || sample.Transports.H1Plus.Up != 3 {
		t.Fatalf("h1 gauges = %+v / %+v", sample.Transports.H1WebSocket, sample.Transports.H1Plus)
	}
	body, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		BillableBytes uint64 `json:"billable_bytes"`
		TotalRxBytes  uint64 `json:"total_rx_bytes"`
	}
	if err := json.Unmarshal(body, &old); err != nil {
		t.Fatalf("old reader failed: %v", err)
	}
	if old.BillableBytes != 2048 || old.TotalRxBytes != 0 {
		t.Fatalf("old reader read %+v", old)
	}
	var back liveTraffic
	if err := json.Unmarshal(body, &back); err != nil {
		t.Fatal(err)
	}
	if back.Transports == nil || back.Transports.H1WebSocket == nil {
		t.Fatalf("block did not round trip: %+v", back.Transports)
	}
}

// buildMinerSnapshot reports the handshake block when a PQE source is wired
// and omits it, with the miner note, when none is.
func TestMinerSnapshotReportsHandshakeFromPQESource(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	prev := minerSnapshotPQECounts
	t.Cleanup(func() { minerSnapshotPQECounts = prev })

	minerSnapshotPQECounts = func() (connect.PQECounts, bool) {
		return connect.PQECounts{
			ActivePQE: 4, ActiveClas: 1,
			Attempts: 10, Established: 8, TLSFailed: 2, Verified: 7, IdentityFailed: 1,
			PQELifetime: 7, ClasLifetime: 1,
			Curves: []connect.CurveCount{{Curve: "X25519MLKEM768", Count: 7}},
		}, true
	}
	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Sessions.PQE != 4 || snap.Sessions.Classical != 1 {
		t.Fatalf("sessions = %+v", snap.Sessions)
	}
	h := snap.Sessions.Handshake
	if h == nil || h.Attempts == nil || *h.Attempts != 10 || h.TLSFailed == nil || *h.TLSFailed != 2 ||
		len(h.Curves) != 1 || h.Curves[0].Curve != "X25519MLKEM768" {
		t.Fatalf("handshake = %+v", h)
	}
	for _, note := range snap.MinerNotes {
		if strings.Contains(note, "handshake") {
			t.Fatalf("a sourced handshake still carries the missing-source note: %q", note)
		}
	}

	minerSnapshotPQECounts = func() (connect.PQECounts, bool) { return connect.PQECounts{}, false }
	snap, err = buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Sessions.Handshake != nil {
		t.Fatalf("unsourced handshake reported: %+v", snap.Sessions.Handshake)
	}
	noted := false
	for _, note := range snap.MinerNotes {
		if strings.Contains(note, "handshake") {
			noted = true
		}
	}
	if !noted {
		t.Fatalf("missing-source note absent: %v", snap.MinerNotes)
	}
}

// The handshake block reports every funnel stage, including zero counts, and
// caps the curve list at the eight most frequent curves.
func TestSnapshotHandshakeReportsZerosAndBoundsCurves(t *testing.T) {
	curves := make([]connect.CurveCount, 12)
	for i := range curves {
		curves[i] = connect.CurveCount{Curve: "X25519", Count: int64(len(curves) - i)}
	}
	s := snapshotSessionsFromPQE(connect.PQECounts{
		ActivePQE: 7, ActiveClas: 3,
		Attempts: 19, Established: 15, TLSFailed: 3, Verified: 11, PQELifetime: 11,
		Curves: curves,
	})
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var got snapshotSessions
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.PQE != 7 || got.Classical != 3 {
		t.Fatalf("sessions = %+v", got)
	}
	h := got.Handshake
	if h == nil || h.Attempts == nil || *h.Attempts != 19 || h.TLSOK == nil || *h.TLSOK != 15 ||
		h.TLSFailed == nil || *h.TLSFailed != 3 || h.Verified == nil || *h.Verified != 11 || h.PQE == nil || *h.PQE != 11 ||
		h.IdentityFailed == nil || *h.IdentityFailed != 0 || h.NoPQE == nil || *h.NoPQE != 0 {
		t.Fatalf("session funnel = %+v", h)
	}
	if len(h.Curves) != 8 || h.Curves[0].Count == nil || *h.Curves[0].Count != 12 || h.Curves[7].Count == nil || *h.Curves[7].Count != 5 {
		t.Fatalf("bounded histogram = %+v", h.Curves)
	}
}

func TestProviderDiagnosticsH1AndPQE(t *testing.T) {
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)
	now := time.UnixMilli(100000)
	curves := sdk.NewProviderPQECurveList()
	curves.Add(&sdk.ProviderPQECurve{Curve: "X25519", Count: 9})
	pq := &sdk.ProviderPQECounts{ActivePQE: 3, Attempts: 8, Established: 7, Curves: curves}
	a := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{H1Connections: &sdk.ProviderH1ConnectionSnapshot{WebSocketConnectionCount: 2, WebSocketOldestUnixMilli: 90000, NextRetryUnixMilli: 105000}, H1WebSocketUpgrade: &sdk.ProviderH1UpgradeObservation{Attempts: 4, Failures: 1, LastErrorClass: "timeout"}, PQE: pq}}
	b := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{H1Connections: &sdk.ProviderH1ConnectionSnapshot{WebSocketConnectionCount: 3, H1PlusConnectionCount: 1, WebSocketOldestUnixMilli: 80000, H1PlusOldestUnixMilli: 95000, NextRetryUnixMilli: 103000}, H1WebSocketUpgrade: &sdk.ProviderH1UpgradeObservation{Attempts: 6, Failures: 2}, H1PlusUpgrade: &sdk.ProviderH1UpgradeObservation{Attempts: 2, Failures: 1, LastErrorClass: "io"}, PQE: pq}}
	defer registerLiveProviderStatsSource(a)()
	defer registerLiveProviderStatsSource(b)()
	tr := observedLiveTransports(now)
	if tr.H1WebSocket.Up != 5 || tr.H1Plus.Up != 1 || tr.H1WebSocket.Attempts == nil || *tr.H1WebSocket.Attempts != 10 || *tr.H1WebSocket.Failures != 3 || tr.H1WebSocket.LastErrorClass != "timeout" || tr.H1WebSocket.OldestSessionMS == nil || *tr.H1WebSocket.OldestSessionMS != 20000 || tr.H1WebSocket.NextRetryMS == nil || *tr.H1WebSocket.NextRetryMS != 3000 || tr.H1Plus.OldestSessionMS == nil || *tr.H1Plus.OldestSessionMS != 5000 || tr.H1Plus.LastErrorClass != "io" {
		t.Fatalf("unexpected H1: %+v %+v", tr.H1WebSocket, tr.H1Plus)
	}
	counts, ok := minerSnapshotPQECounts()
	if !ok || counts.ActivePQE != 3 || counts.Attempts != 8 || counts.Established != 7 || len(counts.Curves) != 1 || counts.Curves[0].Count != 9 {
		t.Fatalf("unexpected PQE: %+v %v", counts, ok)
	}
}

func (f *fakeProviderPacketStats) GetProviderTransportDiagnostics() *sdk.ProviderTransportDiagnostics {
	if f.diagnostics != nil {
		return f.diagnostics
	}
	if f.noProvider {
		return nil
	}
	return &sdk.ProviderTransportDiagnostics{H1Connections: &sdk.ProviderH1ConnectionSnapshot{WebSocketConnectionCount: f.webSocket, H1PlusConnectionCount: f.h1Plus}}
}
