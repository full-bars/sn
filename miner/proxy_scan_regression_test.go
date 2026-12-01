package miner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func waitScanDiscoveryIdle() {
	scanDiscoveryMu.Lock()
	call := scanDiscoveryActive
	scanDiscoveryMu.Unlock()
	if call != nil {
		<-call.done
	}
}

func TestScanShutdownDuringDiscovery(t *testing.T) {
	_, runner := setupProxyScanControlTest(t, nil, nil, func(context.Context) (proxyUDPResult, v6Verdict) { return proxyUDPResult{}, v6Unknown })
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseDiscovery := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseDiscovery)
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		close(entered)
		<-release
		return nil, nil
	}
	result := make(chan bool, 1)
	go func() { started, _ := startProxyScan(context.Background()); result <- started }()
	<-entered
	stopped := make(chan struct{})
	go func() { runner.stopAndWait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel discovery")
	}
	releaseDiscovery()
	waitScanDiscoveryIdle()
	if <-result {
		t.Fatal("cancelled discovery started a scan")
	}
}

func TestScanProbePanicReleasesReservations(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.10:1080"}
	t.Run("udp", func(t *testing.T) {
		store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult { panic("udp") })
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			store.Check(context.Background(), settings, time.Now())
		}()
		if recovered == nil {
			t.Fatal("expected UDP probe panic")
		}
		store.mu.Lock()
		entry := store.entries[settings.Key()]
		store.mu.Unlock()
		if len(store.slots) != 0 || (entry != nil && entry.done != nil) {
			t.Fatal("UDP panic retained slot or running reservation")
		}
	})
	t.Run("ipv6", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "v6_ledger.json")
		ledger := loadV6Ledger(path, nil)
		controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, false))
		controller.runProbe = func(context.Context, v6ProbeSettings) v6ProbeRound {
			panic("ipv6")
		}
		controller.log = func(string, ...any) {}
		stop := controller.register(context.Background(), settings, "panic slot", &fakePinDevice{},
			"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
		t.Cleanup(stop)

		var recovered any
		func() {
			defer func() { recovered = recover() }()
			controller.forceProbe(context.Background(), settings)
		}()
		if recovered == nil {
			t.Fatal("expected IPv6 probe panic")
		}
		controller.mu.Lock()
		running := controller.running
		probing := false
		for slot := range controller.slots {
			if slot.key == settings.Key() {
				probing = slot.probing
			}
		}
		controller.mu.Unlock()
		if running != 0 || probing {
			t.Fatalf("IPv6 panic retained reservation: running=%d probing=%v", running, probing)
		}
	})
}

func TestScanCoordinatorPanicStopsWorkers(t *testing.T) {
	started := make(chan struct{})
	exited := make(chan struct{})
	calls := 0
	candidate := proxyScanCandidate{settings: &connect.ProxySettings{Network: "tcp", Address: "198.51.100.1:1080"}}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected coordinator panic")
			}
		}()
		runProxyScanWith(context.Background(), []proxyScanCandidate{candidate, candidate}, time.Now(), proxyScanConfig{
			Workers: 16,
			Pressure: func() float64 {
				calls++
				if calls > 1 {
					<-started
					panic("pressure")
				}
				return 0
			},
			Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
				close(started)
				<-ctx.Done()
				close(exited)
				return proxyUDPResult{}
			},
		})
	}()
	select {
	case <-exited:
	default:
		t.Fatal("worker remained active after coordinator panic")
	}
}

func TestScanDiscoveryPanicAndCooldown(t *testing.T) {
	state, _ := setupProxyScanControlTest(t, nil, nil, nil)
	clock := withScanControlClock(t, time.Now())
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { panic("discovery") }
	if started, reason := startProxyScanFromControl(state); started || !strings.Contains(reason, "panicked") {
		t.Fatalf("discovery: %v %q", started, reason)
	}
	*clock = clock.Add(time.Minute - 100*time.Millisecond)
	if started, reason := startProxyScanFromControl(state); started || reason != "proxy scan cooldown, retry in 1s" {
		t.Fatalf("cooldown: %v %q", started, reason)
	}
}

func TestScanDiscoveryNilAuthLeavesProxyStateUnlocked(t *testing.T) {
	withTempHome(t)
	statePath, err := proxyStatePath()
	if err != nil {
		t.Fatalf("state path: %v", err)
	}
	stateDir := filepath.Dir(statePath)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "proxy"), []byte(`{"servers":{"198.51.100.1:1080":"k"},"auths":{"k":null}}`), 0o600); err != nil {
		t.Fatalf("write proxy config: %v", err)
	}
	if _, err := scanOnlineSettingsWithin(context.Background(), time.Now(), time.Now(), time.Second); err != nil {
		t.Fatalf("scanOnlineSettingsWithin with nil auth returned error: %v", err)
	}
	if !proxyStateMu.TryLock() {
		t.Fatal("proxyStateMu remained locked after discovery")
	}
	proxyStateMu.Unlock()
}

func TestNativeUDPExitCancelsPendingRead(t *testing.T) {
	prevDial, prevServers := nativeUDPDialFn, udpCheckStunServers
	t.Cleanup(func() { nativeUDPDialFn, udpCheckStunServers = prevDial, prevServers })
	udpCheckStunServers = []string{"198.51.100.20:3478"}
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	nativeUDPDialFn = func(context.Context, string, string) (net.Conn, error) {
		return client, nil
	}
	wrote := make(chan struct{})
	go func() {
		buf := make([]byte, 256)
		_, _ = server.Read(buf)
		close(wrote)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := nativeUDPExit(ctx)
		done <- err
	}()
	<-wrote
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("nativeUDPExit err=%v, want context.Canceled", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("nativeUDPExit did not unblock promptly on cancel")
	}
}

func TestNativeTCPExitCancelsEstablishedConn(t *testing.T) {
	prevDial, prevLimit := nativeTCPExitDialFn, directProbeDialLimit
	t.Cleanup(func() { nativeTCPExitDialFn, directProbeDialLimit = prevDial, prevLimit })
	directProbeDialLimit = 10 * time.Second
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	nativeTCPExitDialFn = func(context.Context, string, string) (net.Conn, error) {
		return client, nil
	}
	gotReq := make(chan struct{})
	go func() {
		buf := make([]byte, 256)
		_, _ = server.Read(buf)
		close(gotReq)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := nativeTCPExit(ctx, "tcp4", udpCheckTcpExitServer{address: "198.51.100.21:80", host: "example.invalid"})
		done <- err
	}()
	<-gotReq
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("nativeTCPExit err=%v, want context.Canceled", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("nativeTCPExit did not unblock promptly on cancel")
	}
}

func TestScanClaimResetsPriorStatusDuringDiscovery(t *testing.T) {
	_, runner := setupProxyScanControlTest(t, nil, nil, func(context.Context) (proxyUDPResult, v6Verdict) {
		return proxyUDPResult{Status: proxyUDPOK}, v6Unknown
	})
	runner.finish(SnapshotProxyScan{Started: time.Now().Add(-time.Hour), Checked: 7, Total: 7, Reason: "complete"})

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseDiscovery := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseDiscovery)

	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.31:1080"},
		{Network: "tcp", Address: "198.51.100.32:1080"},
	}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		close(entered)
		<-release
		return settings, nil
	}
	checkEntered := make(chan struct{}, 2)
	checkRelease := make(chan struct{})
	var checkOnce sync.Once
	releaseChecks := func() { checkOnce.Do(func() { close(checkRelease) }) }
	t.Cleanup(releaseChecks)
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		select {
		case checkEntered <- struct{}{}:
		default:
		}
		select {
		case <-checkRelease:
		case <-ctx.Done():
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}

	startedCh := make(chan bool, 1)
	go func() {
		started, _ := startProxyScan(context.Background())
		startedCh <- started
	}()
	<-entered
	during := proxyScanState()
	if !during.Running || during.Checked != 0 || during.Total != 0 || during.Reason != "" || !during.Started.IsZero() {
		t.Fatalf("status during discovery leaked prior scan: %+v", during)
	}
	releaseDiscovery()
	if !<-startedCh {
		t.Fatal("startProxyScan did not start")
	}
	<-checkEntered
	after := proxyScanState()
	if !after.Running || after.Total != len(settings) {
		t.Fatalf("status after discovery=%+v, want running with total=%d", after, len(settings))
	}
	releaseChecks()
	runner.wait()
}

func TestScanCancelledDirectOnlyNotMarkedComplete(t *testing.T) {
	directEntered := make(chan struct{})
	_, runner := setupProxyScanControlTest(t, nil, nil, func(ctx context.Context) (proxyUDPResult, v6Verdict) {
		close(directEntered)
		<-ctx.Done()
		return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}, v6Unknown
	})
	store := globalProxyUDPCheck
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started, reason := startProxyScan(ctx)
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q), want (true, started)", started, reason)
	}
	<-directEntered
	cancel()
	runner.wait()

	got := proxyScanState()
	if got.Reason != "cancelled" {
		t.Fatalf("reason=%q, want cancelled", got.Reason)
	}
	store.mu.Lock()
	complete := store.scanComplete
	store.mu.Unlock()
	if complete {
		t.Fatal("cancelled direct-only scan was marked complete")
	}
}

func TestScanDirectDeadlineWithCandidatesStaysResumable(t *testing.T) {
	prevDirectLimit := proxyDirectLimit
	t.Cleanup(func() { proxyDirectLimit = prevDirectLimit })
	proxyDirectLimit = 20 * time.Millisecond

	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.41:1080"},
	}
	_, runner := setupProxyScanControlTest(t, settings, func(context.Context, *connect.ProxySettings, time.Time) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.41", UDPExit: "198.51.100.41"}
	}, func(ctx context.Context) (proxyUDPResult, v6Verdict) {
		<-ctx.Done()
		return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}, v6Unknown
	})
	store := globalProxyUDPCheck

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q), want (true, started)", started, reason)
	}
	runner.wait()

	got := proxyScanState()
	if got.Reason != "deadline" {
		t.Fatalf("reason=%q, want deadline when direct probe times out", got.Reason)
	}
	store.mu.Lock()
	complete := store.scanComplete
	store.mu.Unlock()
	if complete {
		t.Fatal("scan with timed-out direct probe was marked complete")
	}
}

func TestScanResumedGenerationPreservesStartedTimestamp(t *testing.T) {
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.42:1080"},
	}
	checkEntered := make(chan struct{})
	releaseCheck := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseCheck) }) }
	t.Cleanup(closeRelease)

	_, runner := setupProxyScanControlTest(t, settings, func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		close(checkEntered)
		select {
		case <-releaseCheck:
		case <-ctx.Done():
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}, func(context.Context) (proxyUDPResult, v6Verdict) {
		return proxyUDPResult{Status: proxyUDPOK}, v6Yes
	})
	genStart := time.Now().Add(-30 * time.Minute).Round(0)
	globalProxyUDPCheck.scanGeneration(genStart)

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q), want (true, started)", started, reason)
	}
	<-checkEntered
	running := proxyScanState()
	if !running.Running || !running.Started.Equal(genStart) {
		t.Fatalf("running state=%+v, want Started=%v", running, genStart)
	}
	closeRelease()
	runner.wait()
	finished := proxyScanState()
	if finished.Running || !finished.Started.Equal(genStart) {
		t.Fatalf("finished state=%+v, want Started=%v", finished, genStart)
	}
}

func TestScanDirectResultPreservesInterruptedStageSeparately(t *testing.T) {
	t.Run("udp completed and ipv6 interrupted preserves saved ipv6", func(t *testing.T) {
		prevDirectLimit := proxyDirectLimit
		t.Cleanup(func() { proxyDirectLimit = prevDirectLimit })
		proxyDirectLimit = 20 * time.Millisecond

		_, runner := setupProxyScanControlTest(t, nil, nil, func(ctx context.Context) (proxyUDPResult, v6Verdict) {
			<-ctx.Done()
			return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.51", UDPExit: "198.51.100.51"}, v6Unknown
		})
		store := globalProxyUDPCheck
		savedAt := time.Now().Add(-time.Hour).Round(0)
		store.recordDirect(proxyUDPResult{Status: proxyUDPNoRelay}, v6Yes, savedAt)

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		runner.wait()

		udpRes, v6Res, ok := store.directResult()
		if !ok {
			t.Fatal("directResult missing")
		}
		if udpRes.Status != proxyUDPOK || udpRes.UDPExit != "198.51.100.51" {
			t.Fatalf("direct UDP=%+v, want newly measured ok", udpRes)
		}
		if v6Res != v6Yes {
			t.Fatalf("direct v6=%v, want preserved yes", v6Res)
		}
	})

	t.Run("ipv6 completed and udp interrupted preserves saved udp", func(t *testing.T) {
		prevDirectLimit := proxyDirectLimit
		t.Cleanup(func() { proxyDirectLimit = prevDirectLimit })
		proxyDirectLimit = 20 * time.Millisecond

		_, runner := setupProxyScanControlTest(t, nil, nil, func(ctx context.Context) (proxyUDPResult, v6Verdict) {
			<-ctx.Done()
			return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}, v6Yes
		})
		store := globalProxyUDPCheck
		savedAt := time.Now().Add(-time.Hour).Round(0)
		store.recordDirect(proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.52", UDPExit: "198.51.100.52"}, v6Unknown, savedAt)

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		runner.wait()

		udpRes, v6Res, ok := store.directResult()
		if !ok {
			t.Fatal("directResult missing")
		}
		if udpRes.Status != proxyUDPOK || udpRes.UDPExit != "198.51.100.52" {
			t.Fatalf("direct UDP=%+v, want preserved ok", udpRes)
		}
		if v6Res != v6Yes {
			t.Fatalf("direct v6=%v, want newly measured yes", v6Res)
		}
	})

	t.Run("completed probe with unknown answer still saves", func(t *testing.T) {
		_, runner := setupProxyScanControlTest(t, nil, nil, func(context.Context) (proxyUDPResult, v6Verdict) {
			return proxyUDPResult{Status: proxyUDPUnknown}, v6Unknown
		})
		store := globalProxyUDPCheck
		savedAt := time.Now().Add(-time.Hour).Round(0)
		store.recordDirect(proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.53", UDPExit: "198.51.100.53"}, v6Yes, savedAt)

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		runner.wait()

		udpRes, v6Res, ok := store.directResult()
		if !ok {
			t.Fatal("directResult missing")
		}
		if udpRes.Status != proxyUDPUnknown || v6Res != v6Unknown {
			t.Fatalf("completed unknown probe did not save: udp=%+v v6=%v", udpRes, v6Res)
		}
	})
}

func TestScanDiscoveryTimeoutIsSingleFlight(t *testing.T) {
	prevFn := scanOnlineSettingsFn
	t.Cleanup(func() {
		scanOnlineSettingsFn = prevFn
		waitScanDiscoveryIdle()
	})

	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)

	want := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.60:1080"}}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return want, nil
	}

	now := time.Now()
	for i := range 3 {
		if _, err := scanOnlineSettingsWithin(context.Background(), now, now, 10*time.Millisecond); err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("attempt %d err=%v, want timeout", i, err)
		}
	}
	<-entered
	if got := calls.Load(); got != 1 {
		t.Fatalf("discovery calls during repeated timeouts=%d, want 1 (single-flight)", got)
	}

	closeRelease()
	waitScanDiscoveryIdle()

	got, err := scanOnlineSettingsWithin(context.Background(), now, now, time.Second)
	if err != nil {
		t.Fatalf("post-release discovery err=%v", err)
	}
	if len(got) != 1 || got[0].Key() != want[0].Key() {
		t.Fatalf("post-release discovery=%+v, want %+v", got, want)
	}
	if gotCalls := calls.Load(); gotCalls != 2 {
		t.Fatalf("discovery calls after release=%d, want 2", gotCalls)
	}
}

func TestV6PinControllerForceProbeStoppedNoAddWaitRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6_ledger.json")
	ledger := loadV6Ledger(path, nil)
	controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, false))
	controller.log = func(string, ...any) {}

	var probeCalls atomic.Int32
	controller.runProbe = func(context.Context, v6ProbeSettings) v6ProbeRound {
		probeCalls.Add(1)
		return v6ProbeRound{verdict: v6Yes}
	}

	settings := testProxy("198.51.100.70:1080")
	stopSlot := controller.register(context.Background(), settings, "stop-race", &fakePinDevice{},
		"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
	t.Cleanup(stopSlot)

	stopCtrl := controller.start(context.Background())

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				controller.forceProbe(context.Background(), settings)
			}
		}()
	}
	stopCtrl()
	wg.Wait()

	before := probeCalls.Load()
	if _, ran := controller.forceProbe(context.Background(), settings); ran {
		t.Fatal("forceProbe ran after controller stopped")
	}
	if probeCalls.Load() != before {
		t.Fatal("runProbe was invoked after controller stopped")
	}
}

func TestV6PinControllerForceProbeWaiterWakesOnStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6_ledger.json")
	ledger := loadV6Ledger(path, nil)
	controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, false))
	controller.log = func(string, ...any) {}

	entered := make(chan struct{}, v6ProbeConcurrency)
	release := make(chan struct{})
	controller.runProbe = func(ctx context.Context, _ v6ProbeSettings) v6ProbeRound {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return v6ProbeRound{verdict: v6Yes}
	}

	// Fill all worker slots with active probes.
	var busyWg sync.WaitGroup
	for i := range v6ProbeConcurrency {
		s := testProxy(fmt.Sprintf("198.51.100.%d:1080", 80+i))
		stopSlot := controller.register(context.Background(), s, "busy", &fakePinDevice{},
			"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
		t.Cleanup(stopSlot)
		busyWg.Add(1)
		go func(ps *connect.ProxySettings) {
			defer busyWg.Done()
			controller.forceProbe(context.Background(), ps)
		}(s)
		<-entered
	}

	waiterSettings := testProxy("198.51.100.99:1080")
	stopWaiter := controller.register(context.Background(), waiterSettings, "waiter", &fakePinDevice{},
		"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
	t.Cleanup(stopWaiter)

	stopCtrl := controller.start(context.Background())

	waiterDone := make(chan bool, 1)
	go func() {
		_, ran := controller.forceProbe(context.Background(), waiterSettings)
		waiterDone <- ran
	}()

	// Wait until the waiter has parked on forceWake.
	deadline := time.Now().Add(2 * time.Second)
	for {
		controller.mu.Lock()
		parked := controller.forceWake != nil
		controller.mu.Unlock()
		if parked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("forceProbe waiter never parked")
		}
		time.Sleep(time.Millisecond)
	}

	// Unblock busy workers and stop controller; waiter must exit without running.
	close(release)
	stopCtrl()
	busyWg.Wait()

	select {
	case ran := <-waiterDone:
		if ran {
			t.Fatal("waiter ran after controller stop")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("forceProbe waiter remained blocked after controller stop")
	}
}

func TestV6PinControllerForceProbeCancelledDoesNotPoisonLedger(t *testing.T) {
	t.Run("cancelled unknown", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "v6_ledger.json")
		now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		ledger := newV6Ledger(func() time.Time { return now })
		controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, false))
		controller.now = func() time.Time { return now }
		controller.log = func(string, ...any) {}

		entered := make(chan struct{})
		controller.runProbe = func(ctx context.Context, _ v6ProbeSettings) v6ProbeRound {
			close(entered)
			<-ctx.Done()
			return v6ProbeRound{verdict: v6Unknown}
		}

		settings := testProxy("198.51.100.110:1080")
		stopSlot := controller.register(context.Background(), settings, "cancel-unknown", &fakePinDevice{},
			"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
		t.Cleanup(stopSlot)

		var slot *v6PinSlot
		controller.mu.Lock()
		for s := range controller.slots {
			slot = s
		}
		initialNext := slot.nextProbe
		controller.mu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() {
			_, ran := controller.forceProbe(ctx, settings)
			done <- ran
		}()
		<-entered
		cancel()

		if ran := <-done; ran {
			t.Fatal("cancelled unknown probe reported ran=true")
		}
		if _, ok := ledger.entry(settings.Key()); ok {
			t.Fatal("cancelled probe poisoned ledger with synthetic v6Unknown")
		}
		controller.mu.Lock()
		gotRetry := slot.unknownRetry
		gotNext := slot.nextProbe
		controller.mu.Unlock()
		if gotRetry != 0 || !gotNext.Equal(initialNext) {
			t.Fatalf("cancelled probe modified backoff: retry=%v next=%v, want 0 and %v", gotRetry, gotNext, initialNext)
		}
	})

	t.Run("cancelled after completed verdict", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "v6_ledger.json")
		ledger := loadV6Ledger(path, nil)
		controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, false))
		controller.log = func(string, ...any) {}

		ctx, cancel := context.WithCancel(context.Background())
		controller.runProbe = func(context.Context, v6ProbeSettings) v6ProbeRound {
			cancel()
			return v6ProbeRound{verdict: v6Yes}
		}

		settings := testProxy("198.51.100.111:1080")
		stopSlot := controller.register(context.Background(), settings, "cancel-completed", &fakePinDevice{},
			"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
		t.Cleanup(stopSlot)

		round, ran := controller.forceProbe(ctx, settings)
		if !ran || round.verdict != v6Yes {
			t.Fatalf("completed verdict on cancelled ctx = (%v, %v), want (yes, true)", round.verdict, ran)
		}
		if got := ledger.Verdict(settings.Key()); got != v6Yes {
			t.Fatalf("ledger verdict = %v, want yes", got)
		}
	})
}

func TestV6PinControllerForceProbeWakesIndependentOfSchedulerWake(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6_ledger.json")
	ledger := loadV6Ledger(path, nil)
	controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, false))
	controller.log = func(string, ...any) {}

	entered := make(chan struct{}, v6ProbeConcurrency+2)
	release := make(chan struct{})
	controller.runProbe = func(ctx context.Context, settings v6ProbeSettings) v6ProbeRound {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return v6ProbeRound{verdict: v6Yes}
	}

	var busyWg sync.WaitGroup
	for i := range v6ProbeConcurrency {
		s := testProxy(fmt.Sprintf("198.51.100.%d:1080", 120+i))
		stopSlot := controller.register(context.Background(), s, "busy", &fakePinDevice{},
			"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
		t.Cleanup(stopSlot)
		busyWg.Add(1)
		go func(ps *connect.ProxySettings) {
			defer busyWg.Done()
			controller.forceProbe(context.Background(), ps)
		}(s)
		<-entered
	}

	// Simulate the scheduler aggressively consuming controller.wake.
	drainDone := make(chan struct{})
	stopDrain := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			select {
			case <-controller.wake:
			case <-stopDrain:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(stopDrain)
		<-drainDone
	})

	waiter1 := testProxy("198.51.100.130:1080")
	waiter2 := testProxy("198.51.100.131:1080")
	for _, s := range []*connect.ProxySettings{waiter1, waiter2} {
		stopSlot := controller.register(context.Background(), s, "waiter", &fakePinDevice{},
			"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
		t.Cleanup(stopSlot)
	}

	results := make(chan bool, 2)
	for _, s := range []*connect.ProxySettings{waiter1, waiter2} {
		go func(ps *connect.ProxySettings) {
			_, ran := controller.forceProbe(context.Background(), ps)
			results <- ran
		}(s)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		controller.mu.Lock()
		parked := controller.forceWake != nil
		controller.mu.Unlock()
		if parked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("forceProbe waiters never parked")
		}
		time.Sleep(time.Millisecond)
	}

	close(release)
	busyWg.Wait()

	for i := range 2 {
		select {
		case ran := <-results:
			if !ran {
				t.Fatalf("waiter %d returned ran=false", i)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("waiter %d was stranded after scheduler consumed wake", i)
		}
	}
}

func TestScanDirectProbeUsesStageSnapshotWhenSwitchFlipsMidScan(t *testing.T) {
	prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevStore, prevUDPDial, prevV6Dial, prevTargets, prevPins :=
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, globalProxyUDPCheck, nativeUDPDialFn, nativeIPv6DialFn, nativeIPv6Targets, currentV6Pins()
	t.Cleanup(func() {
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, globalProxyUDPCheck, nativeUDPDialFn, nativeIPv6DialFn, nativeIPv6Targets =
			prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevStore, prevUDPDial, prevV6Dial, prevTargets
		setProcessV6Pins(prevPins)
	})
	// The v6 controller's independent schedule can legitimately react to a
	// live switch change. Keep this test focused on the direct probe's scan
	// snapshot by removing any process-wide scheduler from the test fixture.
	setProcessV6Pins(nil)

	nativeIPv6Targets = []string{"2001:db8::1"}
	nativeUDPDialFn = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no udp dial")
	}

	setSwitch := func(state *controlState, key, value string) {
		state.mu.Lock()
		state.values[key] = value
		state.mu.Unlock()
	}

	t.Run("ipv6 turned off mid-scan still measures snapshotted stage", func(t *testing.T) {
		state := newControlState()
		setSwitch(state, "proxy_udp_probe", "on")
		setSwitch(state, "proxy_ipv6_probe", "on")
		globalControlState = state
		globalProxyScanRunner = &proxyScanRunner{}
		store := newProxyUDPCheckStore(nil)
		store.recordDirect(proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.1", UDPExit: "198.51.100.1"}, v6Yes, time.Now().Add(-time.Hour))
		globalProxyUDPCheck = store
		probeDirectFn = probeDirectCapability

		var v6Dials atomic.Int32
		nativeIPv6DialFn = func(context.Context, string) (net.Conn, error) {
			v6Dials.Add(1)
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		}
		scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
			return []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.140:1080"}}, nil
		}
		scanCheckFn = func(context.Context, *connect.ProxySettings, time.Time) proxyUDPResult {
			// Flip IPv6 switch off mid-scan.
			setSwitch(state, "proxy_ipv6_probe", "off")
			return proxyUDPResult{Status: proxyUDPOK}
		}

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		globalProxyScanRunner.wait()

		if v6Dials.Load() == 0 {
			t.Fatal("probeDirectCapability skipped snapshotted ipv6 stage after live switch turned off")
		}
		_, gotV6, ok := store.directResult()
		if !ok || gotV6 != v6Yes {
			t.Fatalf("direct v6=(%v, %v), want (yes, true)", gotV6, ok)
		}
	})

	t.Run("ipv6 turned on mid-scan preserves saved direct v6", func(t *testing.T) {
		state := newControlState()
		setSwitch(state, "proxy_udp_probe", "on")
		setSwitch(state, "proxy_ipv6_probe", "off")
		globalControlState = state
		globalProxyScanRunner = &proxyScanRunner{}
		store := newProxyUDPCheckStore(nil)
		store.recordDirect(proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.1", UDPExit: "198.51.100.1"}, v6Yes, time.Now().Add(-time.Hour))
		globalProxyUDPCheck = store
		probeDirectFn = probeDirectCapability

		var v6Dials atomic.Int32
		nativeIPv6DialFn = func(context.Context, string) (net.Conn, error) {
			v6Dials.Add(1)
			return nil, errors.New("no v6")
		}
		scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
			return []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.141:1080"}}, nil
		}
		scanCheckFn = func(context.Context, *connect.ProxySettings, time.Time) proxyUDPResult {
			setSwitch(state, "proxy_ipv6_probe", "on")
			return proxyUDPResult{Status: proxyUDPOK}
		}

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		globalProxyScanRunner.wait()

		if v6Dials.Load() != 0 {
			t.Fatalf("probeDirectCapability ran ipv6 stage (%d dials) despite snapshotted ipv6=off", v6Dials.Load())
		}
		_, gotV6, ok := store.directResult()
		if !ok || gotV6 != v6Yes {
			t.Fatalf("direct v6=(%v, %v), want preserved (yes, true)", gotV6, ok)
		}
	})
}

func TestScanNotMarkedCompleteWhenV6StageSkipped(t *testing.T) {
	prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevStore, prevPins :=
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, globalProxyUDPCheck, currentV6Pins()
	t.Cleanup(func() {
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, globalProxyUDPCheck =
			prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevStore
		setProcessV6Pins(prevPins)
	})

	t.Run("slot already probing", func(t *testing.T) {
		state := newControlState()
		state.mu.Lock()
		state.values["proxy_udp_probe"] = "on"
		state.values["proxy_ipv6_probe"] = "on"
		state.mu.Unlock()
		globalControlState = state
		globalProxyScanRunner = &proxyScanRunner{}
		store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
			return proxyUDPResult{Status: proxyUDPOK}
		})
		globalProxyUDPCheck = store
		probeDirectFn = func(context.Context) (proxyUDPResult, v6Verdict) {
			return proxyUDPResult{Status: proxyUDPOK}, v6Yes
		}

		path := filepath.Join(t.TempDir(), "v6_ledger.json")
		ledger := loadV6Ledger(path, nil)
		controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, false))
		controller.log = func(string, ...any) {}
		controller.runProbe = func(context.Context, v6ProbeSettings) v6ProbeRound {
			return v6ProbeRound{verdict: v6Yes}
		}
		setProcessV6Pins(controller)

		settings := testProxy("198.51.100.150:1080")
		stopSlot := controller.register(context.Background(), settings, "busy-slot", &fakePinDevice{},
			"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
		t.Cleanup(stopSlot)

		// Hold the slot as already probing so forceProbe returns early.
		controller.mu.Lock()
		for slot := range controller.slots {
			slot.probing = true
		}
		controller.mu.Unlock()

		scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
			return []*connect.ProxySettings{settings}, nil
		}

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		globalProxyScanRunner.wait()

		status := proxyScanState()
		if status.Reason != "partial" {
			t.Fatalf("reason=%q, want partial when v6 stage was skipped", status.Reason)
		}
		store.mu.Lock()
		complete := store.scanComplete
		store.mu.Unlock()
		if complete {
			t.Fatal("scan generation was marked complete despite skipped v6 stage")
		}

		// Once the slot is free, resuming the generation must re-select it and complete.
		controller.mu.Lock()
		for slot := range controller.slots {
			slot.probing = false
		}
		controller.mu.Unlock()

		started, reason = startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("resumed startProxyScan=(%v, %q)", started, reason)
		}
		globalProxyScanRunner.wait()

		status = proxyScanState()
		if status.Reason != "complete" || status.Checked != 1 {
			t.Fatalf("resumed status=%+v, want complete with checked=1", status)
		}
		store.mu.Lock()
		complete = store.scanComplete
		store.mu.Unlock()
		if !complete {
			t.Fatal("resumed scan generation was not marked complete")
		}
	})

	t.Run("slot unavailable", func(t *testing.T) {
		state := newControlState()
		state.mu.Lock()
		state.values["proxy_udp_probe"] = "on"
		state.values["proxy_ipv6_probe"] = "on"
		state.mu.Unlock()
		globalControlState = state
		globalProxyScanRunner = &proxyScanRunner{}
		store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
			return proxyUDPResult{Status: proxyUDPOK}
		})
		globalProxyUDPCheck = store
		probeDirectFn = func(context.Context) (proxyUDPResult, v6Verdict) {
			return proxyUDPResult{Status: proxyUDPOK}, v6Yes
		}

		path := filepath.Join(t.TempDir(), "v6_ledger.json")
		ledger := loadV6Ledger(path, nil)
		controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, false))
		controller.log = func(string, ...any) {}
		setProcessV6Pins(controller)

		settings := testProxy("198.51.100.151:1080")
		scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
			return []*connect.ProxySettings{settings}, nil
		}

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		globalProxyScanRunner.wait()

		status := proxyScanState()
		if status.Reason != "partial" {
			t.Fatalf("reason=%q, want partial when v6 slot unavailable", status.Reason)
		}
		store.mu.Lock()
		complete := store.scanComplete
		store.mu.Unlock()
		if complete {
			t.Fatal("scan generation was marked complete despite unavailable v6 slot")
		}
	})
}
