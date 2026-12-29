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
// retry, last error and datagram drops. This builder takes no H1 device
// readings, so the H1 carriers carry only their counters and the live gauge
// until applyLiveH1Observations layers the device observations on.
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
	// No H1 device reading was supplied, so the H1 carriers carry no
	// observation fields.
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

// fakeProviderPacketStats stands in for one slot's provider device. A closed
// device reports empty diagnostics, as the SDK does once a slot stops.
type fakeProviderPacketStats struct {
	diagnostics *sdk.ProviderTransportDiagnostics
	noProvider  bool
	closed      bool
	webSocket   int64
	h1Plus      int64
}

func (f *fakeProviderPacketStats) GetProviderTransportDiagnostics() *sdk.ProviderTransportDiagnostics {
	if f.closed {
		return &sdk.ProviderTransportDiagnostics{}
	}
	if f.diagnostics != nil {
		return f.diagnostics
	}
	if f.noProvider {
		return nil
	}
	return &sdk.ProviderTransportDiagnostics{H1Connections: &sdk.ProviderH1ConnectionSnapshot{WebSocketConnectionCount: f.webSocket, H1PlusConnectionCount: f.h1Plus}}
}

// A retry whose time has passed is not the next retry: another slot's future
// retry still reports, and a snapshot with only past retries reports none.
func TestLiveProviderH1RetryIgnoresPastRetry(t *testing.T) {
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)
	now := time.UnixMilli(1_800_000_000_000)
	past := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{
		H1Connections: &sdk.ProviderH1ConnectionSnapshot{WebSocketConnectionCount: 1, NextRetryUnixMilli: now.UnixMilli() - 2_500},
	}}
	future := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{
		H1Connections: &sdk.ProviderH1ConnectionSnapshot{WebSocketConnectionCount: 1, H1PlusConnectionCount: 1, NextRetryUnixMilli: now.UnixMilli() + 42_000},
	}}
	stopPast := registerLiveProviderStatsSource(past)
	stopFuture := registerLiveProviderStatsSource(future)
	t.Cleanup(stopPast)
	t.Cleanup(stopFuture)

	tr := observedLiveTransports(now)
	if tr.H1WebSocket.NextRetryMS == nil || *tr.H1WebSocket.NextRetryMS != 42_000 {
		t.Fatalf("next retry = %v, want 42000 from the future slot", tr.H1WebSocket.NextRetryMS)
	}
	stopFuture()
	tr = observedLiveTransports(now)
	if tr.H1WebSocket.NextRetryMS != nil {
		t.Fatalf("past-only retry reported as %d", *tr.H1WebSocket.NextRetryMS)
	}
}

// H1 and H1+ share one dial retry loop, so only the websocket carrier reports
// the retry time while H1+ still reports its own connection age.
func TestLiveProviderH1PlusOmitsSharedNextRetry(t *testing.T) {
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)
	now := time.UnixMilli(1_800_000_000_000)
	device := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{
		H1Connections: &sdk.ProviderH1ConnectionSnapshot{
			H1PlusConnectionCount: 1,
			H1PlusOldestUnixMilli: now.UnixMilli() - 5_000,
			NextRetryUnixMilli:    now.UnixMilli() + 3_000,
		},
	}}
	stop := registerLiveProviderStatsSource(device)
	t.Cleanup(stop)

	tr := observedLiveTransports(now)
	if tr.H1WebSocket.NextRetryMS == nil || *tr.H1WebSocket.NextRetryMS != 3_000 {
		t.Fatalf("h1_websocket next retry = %v, want 3000", tr.H1WebSocket.NextRetryMS)
	}
	if tr.H1Plus.NextRetryMS != nil {
		t.Fatalf("h1_plus reported the shared retry as %d", *tr.H1Plus.NextRetryMS)
	}
	if tr.H1Plus.OldestSessionMS == nil || *tr.H1Plus.OldestSessionMS != 5_000 {
		t.Fatalf("h1_plus oldest session = %v, want 5000", tr.H1Plus.OldestSessionMS)
	}
}

// The H1 carriers report their device observations in the traffic JSON, with
// the shared retry left off h1_plus.
func TestLiveTransportsReportsH1DiagnosticsJSON(t *testing.T) {
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)
	now := time.Unix(1_800_000_000, 0)
	nowMilli := now.UnixMilli()
	device := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{
		H1Connections: &sdk.ProviderH1ConnectionSnapshot{
			WebSocketConnectionCount: 2,
			H1PlusConnectionCount:    1,
			WebSocketOldestUnixMilli: nowMilli - 20_000,
			H1PlusOldestUnixMilli:    nowMilli - 5_000,
			NextRetryUnixMilli:       nowMilli + 3_000,
		},
		H1WebSocketUpgrade: &sdk.ProviderH1UpgradeObservation{Attempts: 7, Failures: 2, LastErrorClass: "timeout"},
		H1PlusUpgrade:      &sdk.ProviderH1UpgradeObservation{Attempts: 3, Failures: 1, LastErrorClass: "io"},
	}}
	stop := registerLiveProviderStatsSource(device)
	t.Cleanup(stop)

	raw, err := json.Marshal(observedLiveTransports(now))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for kind, fields := range map[string]map[string]string{
		"h1_websocket": {
			"up": "2", "attempts": "7", "failures": "2", "last_error_class": `"timeout"`,
			"oldest_session_ms": "20000", "next_retry_ms": "3000",
		},
		"h1_plus": {
			"up": "1", "attempts": "3", "failures": "1", "last_error_class": `"io"`,
			"oldest_session_ms": "5000",
		},
	} {
		for field, want := range fields {
			if value := string(got[kind][field]); value != want {
				t.Fatalf("%s %s = %q, want %q: %s", kind, field, value, want, raw)
			}
		}
	}
	if _, ok := got["h1_plus"]["next_retry_ms"]; ok {
		t.Fatalf("h1_plus reported the shared retry: %s", raw)
	}
}

// A partial snapshot keeps the two H1 readings apart: a device that reports
// only its connections reports no upgrade counters, and one that reports only
// the upgrades reports no connection ages.
func TestLiveProviderH1PartialSnapshotOmitsMissingFields(t *testing.T) {
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)
	now := time.UnixMilli(1_800_000_000_000)

	connectionsOnly := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{
		H1Connections: &sdk.ProviderH1ConnectionSnapshot{
			WebSocketConnectionCount: 1,
			WebSocketOldestUnixMilli: now.UnixMilli() - 12_000,
			NextRetryUnixMilli:       now.UnixMilli() + 1_500,
		},
	}}
	stopConnections := registerLiveProviderStatsSource(connectionsOnly)
	tr := observedLiveTransports(now)
	stopConnections()
	if tr.H1WebSocket.Attempts != nil || tr.H1WebSocket.Failures != nil || tr.H1Plus.Attempts != nil || tr.H1Plus.Failures != nil {
		t.Fatalf("upgrade counters invented without an observation: %+v %+v", tr.H1WebSocket, tr.H1Plus)
	}
	if tr.H1WebSocket.OldestSessionMS == nil || *tr.H1WebSocket.OldestSessionMS != 12_000 {
		t.Fatalf("oldest session = %v, want 12000", tr.H1WebSocket.OldestSessionMS)
	}
	if tr.H1WebSocket.NextRetryMS == nil || *tr.H1WebSocket.NextRetryMS != 1_500 {
		t.Fatalf("next retry = %v, want 1500", tr.H1WebSocket.NextRetryMS)
	}

	resetLiveProviderStatsForTest()
	upgradesOnly := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{
		H1WebSocketUpgrade: &sdk.ProviderH1UpgradeObservation{Attempts: 5, Failures: 1, LastErrorClass: "timeout"},
	}}
	stopUpgrades := registerLiveProviderStatsSource(upgradesOnly)
	t.Cleanup(stopUpgrades)
	tr = observedLiveTransports(now)
	if tr.H1WebSocket.Attempts == nil || *tr.H1WebSocket.Attempts != 5 || tr.H1WebSocket.Failures == nil || *tr.H1WebSocket.Failures != 1 {
		t.Fatalf("upgrade counters = %+v", tr.H1WebSocket)
	}
	if tr.H1WebSocket.LastErrorClass != "timeout" {
		t.Fatalf("last error class = %q", tr.H1WebSocket.LastErrorClass)
	}
	if tr.H1WebSocket.OldestSessionMS != nil || tr.H1WebSocket.NextRetryMS != nil {
		t.Fatalf("connection ages invented without a gauge: %+v", tr.H1WebSocket)
	}
	if tr.H1Plus.Attempts != nil || tr.H1Plus.Failures != nil {
		t.Fatalf("h1_plus upgrade counters invented without an observation: %+v", tr.H1Plus)
	}
}

// A stopped slot folds its H1 upgrade counts into the process-wide totals, so
// the counters keep their value after the slot leaves, even when the device
// has closed and reports nothing more.
func TestLiveProviderH1UpgradesRetireWhenSlotStops(t *testing.T) {
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)
	now := time.UnixMilli(1_800_000_000_000)

	first := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{
		H1Connections:      &sdk.ProviderH1ConnectionSnapshot{WebSocketConnectionCount: 2},
		H1WebSocketUpgrade: &sdk.ProviderH1UpgradeObservation{Attempts: 4, Failures: 1, LastErrorClass: "timeout"},
		H1PlusUpgrade:      &sdk.ProviderH1UpgradeObservation{Attempts: 2, Failures: 1, LastErrorClass: "io"},
	}}
	stopFirst := registerLiveProviderStatsSource(first)
	tr := observedLiveTransports(now)
	if tr.H1WebSocket.Attempts == nil || *tr.H1WebSocket.Attempts != 4 || tr.H1Plus.Attempts == nil || *tr.H1Plus.Attempts != 2 {
		t.Fatalf("live upgrade counters = %+v %+v", tr.H1WebSocket, tr.H1Plus)
	}

	// The slot stops: the device closes and reports nothing more.
	first.closed = true
	stopFirst()
	stopFirst()

	tr = observedLiveTransports(now)
	if tr.H1WebSocket.Up != 0 {
		t.Fatalf("stopped slot still counts connections: %+v", tr.H1WebSocket)
	}
	if tr.H1WebSocket.Attempts == nil || *tr.H1WebSocket.Attempts != 4 || *tr.H1WebSocket.Failures != 1 {
		t.Fatalf("websocket upgrades dropped on stop: %+v", tr.H1WebSocket)
	}
	if tr.H1WebSocket.LastErrorClass != "timeout" {
		t.Fatalf("websocket last error = %q, want timeout", tr.H1WebSocket.LastErrorClass)
	}
	if tr.H1Plus.Attempts == nil || *tr.H1Plus.Attempts != 2 || *tr.H1Plus.Failures != 1 || tr.H1Plus.LastErrorClass != "io" {
		t.Fatalf("h1_plus upgrades dropped on stop: %+v", tr.H1Plus)
	}

	// A second slot adds to the retired totals instead of replacing them.
	second := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{
		H1WebSocketUpgrade: &sdk.ProviderH1UpgradeObservation{Attempts: 6, Failures: 2},
	}}
	stopSecond := registerLiveProviderStatsSource(second)
	t.Cleanup(stopSecond)
	tr = observedLiveTransports(now)
	if *tr.H1WebSocket.Attempts != 10 || *tr.H1WebSocket.Failures != 3 {
		t.Fatalf("websocket upgrades after the second slot = %d/%d, want 10/3", *tr.H1WebSocket.Attempts, *tr.H1WebSocket.Failures)
	}
	stopSecond()
	tr = observedLiveTransports(now)
	if *tr.H1WebSocket.Attempts != 10 || *tr.H1WebSocket.Failures != 3 || *tr.H1Plus.Attempts != 2 {
		t.Fatalf("upgrade counters stepped back after every slot stopped: %+v %+v", tr.H1WebSocket, tr.H1Plus)
	}
}

// With no slot device running the H1 carriers keep their zeros and omit the
// per-device observation fields.
func TestLiveProviderH1ZeroDevicesOmitsObservations(t *testing.T) {
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)

	raw, err := json.Marshal(observedLiveTransports(time.UnixMilli(1_800_000_000_000)))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"h1_websocket", "h1_plus"} {
		if _, ok := got[kind]; !ok {
			t.Fatalf("%s missing with no device: %s", kind, raw)
		}
		for _, field := range []string{"attempts", "failures", "last_error_class", "oldest_session_ms", "next_retry_ms"} {
			if _, ok := got[kind][field]; ok {
				t.Fatalf("%s reported %s with no device: %s", kind, field, raw)
			}
		}
	}
}

// The traffic reply carries the transports block beside the byte totals and
// stays readable by a client that does not know the block.
func TestLiveTrafficTransportsJSONIsAdditive(t *testing.T) {
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)
	// The reply's totals include every proxy this process has retired, so the
	// process-wide counter store carries whatever an earlier test left there.
	// Read from an empty one, or the exact figures below are only right when
	// this test happens to run first.
	swapMetricsCounterStore(t, t.TempDir()+"/counters.json")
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
	}, nil)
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

// The live TLS only peer count and the persisted all-time breakdown travel
// with the sessions block. A present zero is reported; an older provider that
// omits the fields leaves them nil so the reader keeps unknown as unknown.
func TestSnapshotSessionsReportsLiveTLSOnlyAndLifetime(t *testing.T) {
	pq := connect.PQECounts{ActivePQE: 5, ActiveClas: 2, ActiveTLSOnly: 3}
	life := &snapshotSessionLifetime{PQE: 40, Classical: 9, TLSOnly: 7}
	s := snapshotSessionsFromPQE(pq, life)
	if s.PQE != 5 || s.Classical != 2 || s.TLSOnly == nil || *s.TLSOnly != 3 {
		t.Fatalf("live sessions = %+v tls_only=%v", s, s.TLSOnly)
	}
	if s.Lifetime == nil || s.Lifetime.PQE != 40 || s.Lifetime.Classical != 9 || s.Lifetime.TLSOnly != 7 {
		t.Fatalf("lifetime = %+v", s.Lifetime)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"tls_only":3`, `"lifetime":{"pqe":40,"classical":9,"tls_only":7}`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %s in %s", want, raw)
		}
	}

	// A current provider still reports a real zero live count.
	zero := snapshotSessionsFromPQE(connect.PQECounts{}, nil)
	if zero.TLSOnly == nil || *zero.TLSOnly != 0 || zero.Lifetime != nil {
		t.Fatalf("zero sessions = %+v lifetime=%v", zero, zero.Lifetime)
	}
	zeroRaw, err := json.Marshal(zero)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(zeroRaw), `"tls_only":0`) || strings.Contains(string(zeroRaw), `"lifetime"`) {
		t.Fatalf("zero snapshot JSON = %s", zeroRaw)
	}

	// An older provider's sessions block leaves both optional fields nil.
	var old snapshotSessions
	if err := json.Unmarshal([]byte(`{"pqe":1,"classical":2}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.TLSOnly != nil || old.Lifetime != nil {
		t.Fatalf("omitted fields must stay nil: %+v", old)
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

// An unstubbed buildMinerSnapshot reads the PQE and H1 diagnostics from the
// registered device through the process-wide sources, with nothing stubbed.
func TestBuildMinerSnapshotUnstubbedReadsDeviceDiagnostics(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	resetLiveProviderStatsForTest()
	t.Cleanup(resetLiveProviderStatsForTest)

	curves := sdk.NewProviderPQECurveList()
	curves.Add(&sdk.ProviderPQECurve{Curve: "X25519", Count: 5})
	device := &fakeProviderPacketStats{diagnostics: &sdk.ProviderTransportDiagnostics{
		H1Connections: &sdk.ProviderH1ConnectionSnapshot{WebSocketConnectionCount: 1},
		PQE:           &sdk.ProviderPQECounts{ActivePQE: 2, Attempts: 3, Established: 2, Curves: curves},
	}}
	stop := registerLiveProviderStatsSource(device)

	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Version == "" {
		t.Fatalf("snapshot has no version: %+v", snap)
	}
	if snap.Sessions.PQE != 2 {
		t.Fatalf("sessions = %+v", snap.Sessions)
	}
	h := snap.Sessions.Handshake
	if h == nil || h.Attempts == nil || *h.Attempts != 3 || h.TLSOK == nil || *h.TLSOK != 2 || len(h.Curves) != 1 {
		t.Fatalf("handshake = %+v", h)
	}
	for _, note := range snap.MinerNotes {
		if strings.Contains(note, "handshake") {
			t.Fatalf("a live device still carries the missing-source note: %q", note)
		}
	}

	// With the device stopped the process has no source, and the snapshot says
	// so instead of reporting a handshake.
	stop()
	snap, err = buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot after stop: %v", err)
	}
	if snap.Sessions.Handshake != nil || snap.Sessions.PQE != 0 {
		t.Fatalf("sessions after stop = %+v", snap.Sessions)
	}
}
