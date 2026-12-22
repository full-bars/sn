package miner

// Sn adaptation glue: the staged IPv6/IPv6 UDP measurement is stored in the
// v6 pin ledger, reads fresh IPv4 UDP proof from the UDP check store, and
// drives the pin scheduler by the measured interval.

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func stagedPlatformSuccess(t *testing.T, settings v6ProbeSettings) v6ProbeSettings {
	t.Helper()
	certificate, roots := newTestCertificate(t, testV6Host)
	server := &fakeSocksServer{
		t:           t,
		byHost:      map[string]fakeSocksBehaviour{testV6Host: {serveTls: true}},
		certificate: certificate,
	}
	t.Cleanup(server.wg.Wait)
	settings.v6Target = v6ProbeTarget{host: testV6Host, port: 443}
	settings.rootCAs = roots
	settings.dialProxy = server.dial
	return settings
}

func TestV6StagedProbeRunsStagesAndReturnsMeasuredResult(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0, nil },
		control: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0, nil },
		tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			return "2001:db8::10", nil
		},
		udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			return "2001:db8::10", nil
		},
	}
	round := runV6StagedProbe(context.Background(), stagedPlatformSuccess(t, v6ProbeSettings{
		proxy: settings,
		now:   now,
		dials: &dials,
	}))
	if !round.measured || round.result == nil {
		t.Fatalf("round = %+v, want a measured staged result", round)
	}
	if round.verdict != v6Yes || round.result.Status != proxyIPv6Yes {
		t.Fatalf("verdict = %s status = %s, want yes", round.verdict, round.result.Status)
	}
	if round.result.UDP != "yes" || round.result.TCPExit != "2001:db8::10" || round.result.Interval != 12*time.Hour {
		t.Fatalf("result = %+v, want yes UDP at the measured exit with the 12h base interval", round.result)
	}
	diag := round.diagnostic()
	if !strings.Contains(diag, "measured status yes") || !strings.Contains(diag, "udp yes") || strings.Contains(diag, "proxy-dial") {
		t.Fatalf("measured diagnostic = %q, want measured status and UDP result", diag)
	}
	legacy := v6ProbeRound{
		v4: socksAttempt{stage: socksStageDone, reply: socksNoReply},
		v6: socksAttempt{stage: socksStageConnectReply, reply: socksRepHostUnreachable},
	}
	if got := legacy.diagnostic(); !strings.Contains(got, "v4 control done") || !strings.Contains(got, "stopped=connect-reply reply=0x04") {
		t.Fatalf("legacy diagnostic = %q, want the attempt details preserved", got)
	}
}

// A cached IPv4 proof that expires between dispatch and the stage start must
// not decide Stage 3 through the shortcut.
func TestV6StagedProbeDispatchDelayExpiresIPv4Proof(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	oldGlobal := globalProxyUDPCheck
	store := newProxyUDPCheckStore(nil)
	store.entries[settings.Key()] = &proxyUDPCheckEntry{
		result: proxyUDPResult{Status: proxyUDPNoRelay, relayUnavailable: true},
		at:     now.Add(-(proxyIPv4UDPProofMaxAge - time.Second)),
	}
	globalProxyUDPCheck = store
	t.Cleanup(func() { globalProxyUDPCheck = oldGlobal })

	dispatch := time.Now()
	oldStageNow := proxyIPv6StageNow
	proxyIPv6StageNow = func() time.Time { return dispatch.Add(2 * time.Second) }
	t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })

	var udpCalls atomic.Int32
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0x00, nil },
		tcpExit: func(context.Context, *connect.ProxySettings) (string, error) { return "2001:db8::10", nil },
		udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			udpCalls.Add(1)
			return "2001:db8::10", nil
		},
	}
	round := runV6StagedProbe(context.Background(), stagedPlatformSuccess(t, v6ProbeSettings{
		proxy:  settings,
		now:    now,
		nowRef: dispatch,
		dials:  &dials,
	}))
	if !round.measured || round.result == nil || round.result.Status != proxyIPv6Yes || round.result.UDP != "yes" {
		t.Fatalf("round = %+v, want a measured yes/yes result", round)
	}
	if udpCalls.Load() != 1 {
		t.Fatalf("Stage 3 udpExit called %d times, want 1: the proof expired before the stage started", udpCalls.Load())
	}
}

func TestV6StagedProbeWithoutProxyStaysUnknown(t *testing.T) {
	round := runV6StagedProbe(context.Background(), v6ProbeSettings{})
	if round.verdict != v6Unknown || round.measured {
		t.Fatalf("round = %+v, want an unmeasured unknown", round)
	}
}

// A staged result over public resolver targets cannot return yes when the
// platform IPv6 target itself fails the TLS check.
func TestV6StagedProbeRequiresPlatformTargetTLS(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0, nil },
		tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			return "2001:db8::10", nil
		},
		udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			return "2001:db8::10", nil
		},
	}
	for _, tc := range []struct {
		name      string
		behaviour fakeSocksBehaviour
	}{
		{"proxy refuses platform target", fakeSocksBehaviour{reply: socksRepNotAllowed}},
		{"platform target TLS handshake fails", fakeSocksBehaviour{serveTls: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			certificate, roots := newTestCertificate(t, testV6Host)
			server := &fakeSocksServer{
				t:           t,
				byHost:      map[string]fakeSocksBehaviour{testV6Host: tc.behaviour},
				certificate: certificate,
			}
			t.Cleanup(server.wg.Wait)
			round := runV6StagedProbe(context.Background(), v6ProbeSettings{
				proxy:     proxySettings,
				now:       now,
				dials:     &dials,
				v6Target:  v6ProbeTarget{host: testV6Host, port: 443},
				rootCAs:   roots,
				dialProxy: server.dial,
			})
			if round.verdict != v6Unknown || round.measured || round.result != nil {
				t.Fatalf("round = %+v, want unknown and unmeasured when the platform target TLS check fails", round)
			}
		})
	}
}

// A fresh cached IPv4 UDP verdict is live proof for the IPv6 stage only while
// under five minutes old; the carried expiry keeps a slow stage from using it
// after it ages out.
func TestIPv4UDPEvidenceForExpiresAtFiveMinutes(t *testing.T) {
	key := "192.0.2.1:1080|identity-1"
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	store := newProxyUDPCheckStore(nil)
	store.entries[key] = &proxyUDPCheckEntry{
		at:     now.Add(-4 * time.Minute),
		result: proxyUDPResult{Status: proxyUDPNoRelay, relayUnavailable: true},
	}
	evidence, ok := store.ipv4UDPEvidenceFor(key, now)
	if !ok {
		t.Fatal("fresh IPv4 evidence was dropped")
	}
	if evidence.status != proxyUDPNoRelay || !evidence.relayUnavailable || !evidence.expires.Equal(now.Add(time.Minute)) {
		t.Fatalf("evidence = %+v, want no-relay refused proof expiring in one minute", evidence)
	}
	if _, ok := store.ipv4UDPEvidenceFor(key, now.Add(time.Minute)); ok {
		t.Fatal("IPv4 evidence at its five minute limit was still accepted")
	}
	// A relay that opened but answered no IPv4 STUN leaves relayUnavailable
	// false even while the verdict is fresh.
	store.entries[key] = &proxyUDPCheckEntry{
		at:     now,
		result: proxyUDPResult{Status: proxyUDPNoRelay},
	}
	evidence, ok = store.ipv4UDPEvidenceFor(key, now)
	if !ok || evidence.relayUnavailable {
		t.Fatalf("silent relay evidence = %+v ok=%t, want live proof without refusal", evidence, ok)
	}
	if _, ok := store.ipv4UDPEvidenceFor(key, now.Add(5*time.Minute)); ok {
		t.Fatal("five minute old IPv4 evidence was still accepted")
	}
}

// Stage 3 short-circuits to UDP no only on a fresh typed UDP ASSOCIATE
// refusal; a silent IPv4 relay still runs the IPv6 STUN probe.
func TestStage3FreshRefusedIPv4ProducesUDPNoWithoutSTUN(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	var udpCalls atomic.Int32
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0, nil },
		control: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0, nil },
		tcpExit: func(context.Context, *connect.ProxySettings) (string, error) { return "2001:db8::10", nil },
		udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			udpCalls.Add(1)
			return "", errors.New("must not run")
		},
	}
	ctx := withProxyIPv6StageClock(context.Background(), func() time.Time { return now })
	ctx = withIPv4UDPEvidence(ctx, ipv4UDPEvidence{
		status:           proxyUDPNoRelay,
		relayUnavailable: true,
		expires:          now.Add(5 * time.Minute),
	})
	result, ok := runProxyIPv6Stage(ctx, settings, proxyIPv6Result{}, now, dials)
	if !ok || result.Status != proxyIPv6Yes || result.UDP != "no" {
		t.Fatalf("result = %+v ok=%t, want yes with udp no from the IPv4 refusal", result, ok)
	}
	if udpCalls.Load() != 0 {
		t.Fatalf("Stage 3 STUN ran %d times after a fresh typed IPv4 refusal", udpCalls.Load())
	}
}

// The IPv4 UDP check keeps relayUnavailable false for a plain open failure
// and true only for a typed UDP ASSOCIATE refusal.
func TestProxyUDPRelayUnavailableOnlyOnTypedRefusal(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"typed refusal", &socks5ReplyError{Reply: 0x07}, true},
		{"ruleset refusal", &socks5ReplyError{Reply: 0x02}, true},
		{"plain dial failure", errors.New("connection refused"), false},
		{"general failure", &socks5ReplyError{Reply: 0x01}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := proxyUDPCheckDeps{
				dialUDP: func(context.Context, *connect.ProxySettings) (net.PacketConn, error) {
					return nil, tc.err
				},
				stunServers: udpCheckStunServers,
			}
			result := checkProxyUDPWith(deps, context.Background(), settings)
			if result.Status != proxyUDPNoRelay {
				t.Fatalf("status = %s, want no-relay", result.Status)
			}
			if result.relayUnavailable != tc.want {
				t.Fatalf("relayUnavailable = %t, want %t", result.relayUnavailable, tc.want)
			}
		})
	}
}

func TestV6LedgerRecordMeasuredPersistsAndLoadsOldFormat(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	path := testV6Path(t)
	// An old file without the new optional fields still loads.
	if err := os.WriteFile(path, []byte(`{"version":1,"entries":{"old":{"verdict":"yes","checked_at":"2026-12-21T11:00:00Z","failures":1}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	loaded := loadV6Ledger(path, func() time.Time { return now })
	if got := loaded.Verdict("old"); got != v6Yes {
		t.Fatalf("old verdict = %s, want yes", got)
	}
	// A measured record round-trips its UDP verdict, exits and interval.
	ledger := newV6Ledger(func() time.Time { return now })
	ledger.RecordMeasured("new", v6EntryFromProxyResult(proxyIPv6Result{
		Status: proxyIPv6Yes, UDP: "yes", TCPExit: "2001:db8::1", UDPExit: "2001:db8::1",
		At: now, Interval: 12 * time.Hour,
	}))
	if err := newV6LedgerPersister(path, ledger, true).SaveNow(); err != nil {
		t.Fatal(err)
	}
	reloaded := loadV6Ledger(path, func() time.Time { return now })
	entry, ok := reloaded.entry("new")
	if !ok || entry.Verdict != v6Yes || entry.UDP != "yes" || entry.TCPExit != "2001:db8::1" || entry.Interval != 12*time.Hour {
		t.Fatalf("reloaded entry = %+v ok=%t", entry, ok)
	}
}

func TestV6PinSchedulerUsesMeasuredInterval(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	ledger := newV6Ledger(func() time.Time { return now })
	ledger.RecordMeasured("proxy", v6Entry{Verdict: v6Yes, CheckedAt: now, UDP: "unknown", Interval: 2 * time.Hour})
	controller := &v6PinController{ledger: ledger, now: func() time.Time { return now }}
	slot := &v6PinSlot{key: "proxy"}
	controller.scheduleFromLedgerWithLock(slot)
	if !slot.nextProbe.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("nextProbe = %s, want measured interval end %s", slot.nextProbe, now.Add(2*time.Hour))
	}
	// A measured entry stays trusted through its interval even when that is
	// longer than the old fixed yes window.
	ledger.RecordMeasured("long", v6Entry{Verdict: v6Yes, CheckedAt: now, UDP: "unknown", Interval: 12 * time.Hour})
	if got := ledger.Verdict("long"); got != v6Yes {
		t.Fatalf("verdict inside the measured interval = %s, want yes", got)
	}
	ledger.now = func() time.Time { return now.Add(12 * time.Hour) }
	if got := ledger.Verdict("long"); got != v6Unknown {
		t.Fatalf("verdict at interval end = %s, want unknown", got)
	}
}

// An inconclusive measured result must not replace a live yes; it records a
// bounded retry so a past interval due time cannot trigger an immediate loop.
func TestV6LedgerRecordMeasuredUnknownKeepsLiveYesAndSchedulesRetry(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	ledger := newV6Ledger(clock)
	ledger.RecordMeasured("proxy", v6Entry{
		Verdict: v6Yes, CheckedAt: now, UDP: "yes",
		TCPExit: "2001:db8::1", UDPExit: "2001:db8::1", Interval: 2 * time.Hour,
	})
	// Probe comes due at the measured interval (2h), still inside the live
	// yes window, and returns an inconclusive measured unknown.
	now = now.Add(2 * time.Hour)
	ledger.RecordMeasured("proxy", v6EntryFromProxyResult(proxyIPv6Result{
		Status: proxyIPv6Unknown, UDP: "unknown", At: now, Interval: time.Hour,
	}))
	entry, ok := ledger.entry("proxy")
	if !ok || ledger.Verdict("proxy") != v6Yes {
		t.Fatalf("live yes was replaced by inconclusive measurement: %+v ok=%t", entry, ok)
	}
	if !entry.CheckedAt.Equal(now.Add(-2*time.Hour)) || !entry.RetryAt.After(now) || entry.UnknownRetry != v6UnknownRetryMin {
		t.Fatalf("kept entry = %+v, want original CheckedAt and bounded retry after now", entry)
	}
	controller := &v6PinController{ledger: ledger, now: func() time.Time { return now }}
	slot := &v6PinSlot{key: "proxy"}
	controller.scheduleFromLedgerWithLock(slot)
	if slot.nextProbe.Equal(now) || slot.nextProbe.Before(entry.RetryAt) {
		t.Fatalf("nextProbe = %s, want bounded retry at %s, not immediate", slot.nextProbe, entry.RetryAt)
	}
	// A second inconclusive attempt grows the backoff instead of spinning.
	now = slot.nextProbe
	ledger.RecordMeasured("proxy", v6EntryFromProxyResult(proxyIPv6Result{
		Status: proxyIPv6Unknown, UDP: "unknown", At: now, Interval: time.Hour,
	}))
	entry, _ = ledger.entry("proxy")
	if entry.UnknownRetry != 2*v6UnknownRetryMin || !entry.RetryAt.Equal(now.Add(2*v6UnknownRetryMin)) {
		t.Fatalf("second retry = %+v, want doubled 10m backoff", entry)
	}
	// Once the original yes expires, an unknown measurement is recorded.
	now = entry.CheckedAt.Add(entry.ttl() + time.Minute)
	ledger.RecordMeasured("proxy", v6EntryFromProxyResult(proxyIPv6Result{
		Status: proxyIPv6Unknown, UDP: "unknown", At: now, Interval: time.Hour,
	}))
	if got := ledger.Verdict("proxy"); got != v6Unknown {
		t.Fatalf("expired yes after unknown measurement = %s, want unknown", got)
	}
}
