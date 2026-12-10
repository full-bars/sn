package miner

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A proxy whose exit mismatch the store already holds fresh starts the slot in
// tcp-only, so no flow sends a datagram through the known bad exit before the
// first check runs. A proxy with no fresh result keeps the optimistic start.
func TestProxySlotUdpStartsTcpOnlyOnAFreshRejection(t *testing.T) {
	rejected := testProxy("198.51.100.7:1080")
	unseen := testProxy("198.51.100.8:1080")
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK}
	})
	store.entries[rejected.Key()] = &proxyUDPCheckEntry{
		at:     time.Now(),
		result: proxyUDPResult{Status: proxyUDPExitMismatch},
	}

	// a long first-probe wait keeps the check from deciding the mode here
	settings := testProxySlotUdpSettings()
	settings.FirstProbeJitter = time.Hour
	settings.After = func(time.Duration) <-chan time.Time { return nil }

	slotUdp := newTestSlotUdpWith(t, rejected, settings, store, nil)
	if mode, verdict := slotUdp.currentMode(); mode != proxySlotUdpTcpOnly || verdict != proxyUDPExitMismatch {
		t.Fatalf("a fresh rejection started the slot as mode %v verdict %v", mode, verdict)
	}
	other := newTestSlotUdpWith(t, unseen, settings, store, nil)
	if mode, _ := other.currentMode(); mode != proxySlotUdpOptimistic {
		t.Fatalf("a proxy with no result started the slot as mode %v", mode)
	}
}

// A fresh rejection stays in effect while a recheck of the same proxy runs.
func TestProxySlotUdpStartsTcpOnlyWhileARecheckRuns(t *testing.T) {
	rejected := testProxy("198.51.100.9:1080")
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK}
	})
	store.entries[rejected.Key()] = &proxyUDPCheckEntry{
		at:     time.Now(),
		result: proxyUDPResult{Status: proxyUDPExitMismatch},
		done:   make(chan struct{}),
	}
	settings := testProxySlotUdpSettings()
	settings.FirstProbeJitter = time.Hour
	settings.After = func(time.Duration) <-chan time.Time { return nil }

	slotUdp := newTestSlotUdpWith(t, rejected, settings, store, nil)
	if mode, verdict := slotUdp.currentMode(); mode != proxySlotUdpTcpOnly || verdict != proxyUDPExitMismatch {
		t.Fatalf("a rejection under a running recheck started the slot as mode %v verdict %v", mode, verdict)
	}
}

// A failure that lands while the first check waits is not undone by a cached
// pass: the first check asks the proxy again.
func TestProxySlotUdpFirstCheckProbesAfterAFailureDuringTheWait(t *testing.T) {
	clock := newSlotUdpTestClock()
	settings := testProxySlotUdpSettings()
	settings.FirstProbeJitter = 5 * time.Second
	settings.After = clock.After
	var probes atomic.Int32
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		probes.Add(1)
		return proxyUDPResult{Status: proxyUDPOK}
	})
	proxy := testProxy("198.51.100.10:1080")
	// a pass the store still holds fresh
	store.entries[proxy.Key()] = &proxyUDPCheckEntry{
		at:     time.Now(),
		result: proxyUDPResult{Status: proxyUDPOK},
	}
	reports, report := slotUdpReports()
	slotUdp := newTestSlotUdpWith(t, proxy, settings, store, report)

	clock.WaitFor(t)
	slotUdp.endpointFailed(nil, errors.New("the proxy reaped the association"))
	clock.Fire(t)
	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpEnabled {
		t.Fatalf("reported %s, want udp after a fresh probe", got.mode)
	}
	if probes.Load() != 1 {
		t.Fatalf("the first check made %d probes after a failure, want 1", probes.Load())
	}
}
