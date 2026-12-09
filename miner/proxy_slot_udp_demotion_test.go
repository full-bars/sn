package miner

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// An association that drops makes the whole slot tcp only at once: every
// association of the slot is closed and a new flow is refused without reaching
// the proxy, instead of failing flow after flow against a relay that is gone.
func TestProxySlotUdpDroppedAssociationMakesTheSlotTcpOnly(t *testing.T) {
	probes := atomic.Int64{}
	checkStore := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		probes.Add(1)
		return proxyUDPResult{Status: proxyUDPOK}
	})
	previous := globalProxyUDPCheck
	globalProxyUDPCheck = checkStore
	t.Cleanup(func() { globalProxyUDPCheck = previous })

	server := startFakeSocks5(t, "", "", false)
	echo, _ := startEchoUdp(t)
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: server.address()}
	slotUdp := newProxySlotUdp(
		context.Background(),
		proxySettings,
		&proxySlotUdpSettings{ReprobeTimeout: time.Hour, ReprobeMaxTimeout: time.Hour},
		checkStore,
		nil,
	)
	t.Cleanup(slotUdp.close)
	waitSlotUdpChecked(t, slotUdp)

	conn, err := slotUdp.dialUdp(context.Background(), "udp", echo.LocalAddr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	waitForAssociations(t, server, 1)

	// the proxy drops the association
	close(server.dropAssoc)

	deadline := time.Now().Add(5 * time.Second)
	for {
		if mode, _ := slotUdp.currentMode(); mode == proxySlotUdpTcpOnly {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot stayed udp after its association dropped")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// the flow whose association dropped is over
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 64)); err == nil {
		t.Fatalf("the dropped flow still reads")
	}
	waitForAssociations(t, server, 0)

	// and a new flow is refused without touching the proxy
	acceptsBefore := server.accepts.Load()
	if _, err := slotUdp.dialUdp(context.Background(), "udp", echo.LocalAddr().String()); !errors.Is(err, errProxySlotUdpTcpOnly) {
		t.Fatalf("err = %v, want the tcp-only refusal", err)
	}
	if got := server.accepts.Load(); got != acceptsBefore {
		t.Fatalf("a refused flow connected to the proxy %d times", got-acceptsBefore)
	}
	if probes.Load() != 1 {
		t.Fatalf("probes = %d, want no check while the wait holds", probes.Load())
	}
}

// After an association drops, the slot checks its proxy again on the backoff
// and carries udp again once a check passes.
func TestProxySlotUdpChecksAgainAfterADroppedAssociation(t *testing.T) {
	probes := atomic.Int64{}
	checkStore := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		probes.Add(1)
		return proxyUDPResult{Status: proxyUDPOK}
	})
	previous := globalProxyUDPCheck
	globalProxyUDPCheck = checkStore
	t.Cleanup(func() { globalProxyUDPCheck = previous })

	server := startFakeSocks5(t, "", "", false)
	echo, _ := startEchoUdp(t)
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: server.address()}
	slotUdp := newProxySlotUdp(
		context.Background(),
		proxySettings,
		&proxySlotUdpSettings{ReprobeTimeout: 5 * time.Millisecond, ReprobeMaxTimeout: 5 * time.Millisecond},
		checkStore,
		nil,
	)
	t.Cleanup(slotUdp.close)
	waitSlotUdpChecked(t, slotUdp)

	conn, err := slotUdp.dialUdp(context.Background(), "udp", echo.LocalAddr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	waitForAssociations(t, server, 1)

	close(server.dropAssoc)

	// the slot demotes, re-checks on its backoff, and carries udp again
	deadline := time.Now().Add(5 * time.Second)
	for probes.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("probes = %d, want the slot to check again after the drop", probes.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	for {
		if mode, _ := slotUdp.currentMode(); mode == proxySlotUdpEnabled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot did not carry udp again after the check passed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	next, err := slotUdp.dialUdp(context.Background(), "udp", echo.LocalAddr().String())
	if err != nil {
		t.Fatalf("dial after the re-check: %v", err)
	}
	next.Close()
}

// The backoff schedule is pure: transient failures wait 10 s doubling to
// 30 minutes, a refusal that names the command waits 30 minutes doubling to
// three hours, and both ladders reset when the slot carries udp again.
func TestProxySlotUdpBackoffSchedule(t *testing.T) {
	previous := proxySlotUdpJitter
	proxySlotUdpJitter = func(d time.Duration) time.Duration { return d }
	t.Cleanup(func() { proxySlotUdpJitter = previous })

	settings := defaultProxySlotUdpSettings()
	backoff := newProxySlotUdpBackoff(settings)

	var transient []time.Duration
	for i := 0; i < 10; i += 1 {
		transient = append(transient, backoff.next(false))
	}
	wantTransient := []time.Duration{
		10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 320 * time.Second, 640 * time.Second, 1280 * time.Second,
		30 * time.Minute, 30 * time.Minute,
	}
	for i := range wantTransient {
		if transient[i] != wantTransient[i] {
			t.Fatalf("transient step %d = %s, want %s", i, transient[i], wantTransient[i])
		}
	}

	var notSupported []time.Duration
	for i := 0; i < 5; i += 1 {
		notSupported = append(notSupported, backoff.next(true))
	}
	wantNotSupported := []time.Duration{
		30 * time.Minute, time.Hour, 2 * time.Hour, 3 * time.Hour, 3 * time.Hour,
	}
	for i := range wantNotSupported {
		if notSupported[i] != wantNotSupported[i] {
			t.Fatalf("not-supported step %d = %s, want %s", i, notSupported[i], wantNotSupported[i])
		}
	}

	backoff.reset()
	if got := backoff.next(false); got != 10*time.Second {
		t.Fatalf("after a reset the transient wait = %s, want 10s", got)
	}
	if got := backoff.next(true); got != 30*time.Minute {
		t.Fatalf("after a reset the not-supported wait = %s, want 30m", got)
	}
}

// The jitter keeps a wait within a tenth of its value, so a fleet does not
// retry in lockstep and a test can still bound it.
func TestProxySlotUdpJitterIsBounded(t *testing.T) {
	for i := 0; i < 200; i += 1 {
		base := 30 * time.Minute
		got := proxySlotUdpJitter(base)
		if got < base-base/10 || base+base/10 < got {
			t.Fatalf("jitter(%s) = %s, want within a tenth", base, got)
		}
	}
	if got := proxySlotUdpJitter(0); got != 0 {
		t.Fatalf("jitter(0) = %s, want 0", got)
	}
}
