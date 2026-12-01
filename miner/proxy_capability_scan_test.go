package miner

// Tests for the one-shot capability scan, adapted to the miner's v6 pin
// controller. Every state directory comes from t.TempDir(); no test dials a
// real proxy, STUN server or address service.

import (
	"context"
	"encoding/binary"
	"encoding/json"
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

func TestScanForceBypassesFreshResultAndUsesScanSlots(t *testing.T) {
	now := time.Now()
	calls := 0
	var onProbe func()
	store := newProxyUDPCheckStore(func(ctx context.Context, settings *connect.ProxySettings) proxyUDPResult {
		calls++
		if onProbe != nil {
			onProbe()
		}
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.1", UDPExit: "198.51.100.1"}
	})
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.1:1080"}

	store.Check(context.Background(), settings, now)
	if calls != 1 {
		t.Fatalf("first check calls=%d, want 1", calls)
	}
	store.Check(context.Background(), settings, now)
	if calls != 1 {
		t.Fatalf("non-forced fresh check calls=%d, want 1", calls)
	}

	scanSlots := make(chan struct{}, 1)
	scanSlots <- struct{}{}
	ctx, cancel := context.WithTimeout(withForceCheck(withScanSlots(context.Background(), scanSlots)), 20*time.Millisecond)
	defer cancel()
	result := store.Check(ctx, settings, now)
	if calls != 1 {
		t.Fatalf("forced check with occupied scan slots called the probe: calls=%d, want 1", calls)
	}
	if result.Status != proxyUDPUnknown {
		t.Fatalf("blocked forced check status=%v, want unknown", result.Status)
	}
	if cap(store.slots) != 1 && len(store.slots) != 0 {
		t.Fatalf("forced check used the global slot pool: len=%d", len(store.slots))
	}

	// Inverse case: fill the global slot pool completely while leaving a scan
	// slot free. A forced scan check must still run using the scan slot without
	// consuming any global slot.
	for len(store.slots) < cap(store.slots) {
		store.slots <- struct{}{}
	}
	defer func() {
		for len(store.slots) > 0 {
			<-store.slots
		}
	}()
	freeScanSlots := make(chan struct{}, 1)
	var globalLenDuringProbe, scanLenDuringProbe int
	onProbe = func() {
		globalLenDuringProbe = len(store.slots)
		scanLenDuringProbe = len(freeScanSlots)
	}
	ctx2, cancel2 := context.WithTimeout(withForceCheck(withScanSlots(context.Background(), freeScanSlots)), time.Second)
	defer cancel2()
	result2 := store.Check(ctx2, settings, now)
	if calls != 2 {
		t.Fatalf("forced check with full global pool and free scan slot: calls=%d, want 2", calls)
	}
	if result2.Status != proxyUDPOK {
		t.Fatalf("forced check status=%v, want ok", result2.Status)
	}
	if globalLenDuringProbe != cap(store.slots) || len(store.slots) != cap(store.slots) {
		t.Fatalf("global pool changed: during=%d after=%d cap=%d", globalLenDuringProbe, len(store.slots), cap(store.slots))
	}
	if scanLenDuringProbe != 1 || len(freeScanSlots) != 0 {
		t.Fatalf("scan slot pool not used cleanly: during=%d after=%d", scanLenDuringProbe, len(freeScanSlots))
	}
}

func TestScanGenerationResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy_udp_state.json")
	t0 := time.Now().Round(0)
	store := newProxyUDPCheckStore(nil)
	store.enablePersistence(path, t0)

	start, complete := store.scanGeneration(t0)
	if !start.Equal(t0) || complete {
		t.Fatalf("first generation start=%v complete=%v, want %v false", start, complete, t0)
	}
	again, complete := store.scanGeneration(t0.Add(time.Minute))
	if !again.Equal(t0) || complete {
		t.Fatalf("partial generation was restamped: start=%v complete=%v", again, complete)
	}
	if !store.flushPersistWithin(3 * time.Second) {
		t.Fatal("generation marker was not written")
	}

	reopened := newProxyUDPCheckStore(nil)
	reopened.enablePersistence(path, t0.Add(time.Minute))
	start, complete = reopened.scanGeneration(t0.Add(2 * time.Minute))
	if !start.Equal(t0) || complete {
		t.Fatalf("restart lost the partial generation: start=%v complete=%v", start, complete)
	}

	reopened.markScanComplete()
	if !reopened.flushPersistWithin(3 * time.Second) {
		t.Fatal("completion was not written")
	}
	fresh := newProxyUDPCheckStore(nil)
	fresh.enablePersistence(path, t0.Add(2*time.Minute))
	start, complete = fresh.scanGeneration(t0.Add(3 * time.Minute))
	if !start.Equal(t0.Add(3*time.Minute)) || complete {
		t.Fatalf("completed generation was reused: start=%v complete=%v", start, complete)
	}
}

func TestDirectPersistsWithoutCandidates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy_udp_state.json")
	now := time.Now().Round(0)
	store := newProxyUDPCheckStore(nil)
	store.enablePersistence(path, now)
	store.recordDirect(
		proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.9", UDPExit: "198.51.100.9"},
		v6Yes,
		now,
	)
	if !store.flushPersistWithin(3 * time.Second) {
		t.Fatal("direct result was not written")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var state udpPersistFile
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if state.Direct == nil || state.Direct.Status != proxyUDPOK || state.Direct.V6 != v6Yes {
		t.Fatalf("direct result missing from state: %+v", state.Direct)
	}
	for _, entry := range state.Entries {
		if entry.Key == udpPersistKey("direct") {
			t.Fatal("direct result was stored as an ordinary proxy entry")
		}
	}

	reopened := newProxyUDPCheckStore(nil)
	reopened.enablePersistence(path, now)
	result, v6, ok := reopened.directResult()
	if !ok || result.Status != proxyUDPOK || v6 != v6Yes {
		t.Fatalf("direct result was not restored: result=%+v v6=%v ok=%v", result, v6, ok)
	}
}

// noScanEntryAt is a lookup for a scan over identities with no stored result.
func noScanEntryAt(string) (time.Time, bool) { return time.Time{}, false }

func TestScanCandidatesForceDueAndSkipFresh(t *testing.T) {
	now := time.Now().Round(0)
	start := now.Add(-time.Hour)
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.1:1080"},
		{Network: "tcp", Address: "198.51.100.2:1080"},
	}
	lookup := func(key string) (time.Time, bool) {
		switch key {
		case settings[0].Key():
			return start.Add(time.Minute), true
		case settings[1].Key():
			return start.Add(-time.Minute), true
		default:
			return time.Time{}, false
		}
	}
	got := scanCandidates(now, start, settings, lookup)
	if len(got) != 1 || got[0].key != settings[1].Key() {
		t.Fatalf("candidates=%v, want only %s", got, settings[1].Key())
	}
}

func TestScanCheckGetsDispatchTime(t *testing.T) {
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.9:1080"}}
	candidates := scanCandidates(time.Now(), time.Time{}, settings, noScanEntryAt)
	// A scan start hours in the past stands for a candidate that waited a long
	// time for a worker.
	scanStart := time.Now().Add(-2 * time.Hour)
	before := time.Now()
	var got time.Time
	cfg := proxyScanConfig{
		Workers:     1,
		InitialWall: time.Minute,
		Check: func(_ context.Context, _ *connect.ProxySettings, now time.Time) proxyUDPResult {
			got = now
			return proxyUDPResult{Status: proxyUDPOK}
		},
	}
	status := runProxyScanWith(context.Background(), candidates, scanStart, cfg)
	if status.Checked != 1 {
		t.Fatalf("status=%+v, want one checked candidate", status)
	}
	if !got.After(scanStart) || got.Before(before) {
		t.Fatalf("check ran with %v, want the dispatch time (scan started at %v)", got, scanStart)
	}
}

// A completing check publishes the result time while a scan may be selecting
// candidates. Selection reads it through the store, so the write and the read
// never share a field without a lock.
func TestScanCandidatesReadTheStampUnderTheStoreLock(t *testing.T) {
	store := newProxyUDPCheckStore(nil)
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.9:1080"}
	entry := &proxyUDPCheckEntry{}
	store.entries[settings.Key()] = entry
	online := []*connect.ProxySettings{settings}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// the field a check sets when it publishes a result
			store.mu.Lock()
			entry.at = time.Now()
			store.mu.Unlock()
		}
	}()
	for i := 0; i < 2000; i++ {
		scanCandidates(time.Now(), time.Time{}, online, store.scanEntryAt)
	}
	close(stop)
	wg.Wait()
}

// The IPv6 switch gates the scan's IPv6 halves. In this repo the UDP switch has
// no control key (miner/control_state.go), so udp_probe cannot be turned off and
// the default-on path is what runs; the IPv6 default comes from the environment.
func TestScanIPv6HalvesFollowTheirOwnSwitch(t *testing.T) {
	prevState, prevCheck, prevDial, prevV6Dial, prevTargets := globalControlState, globalProxyUDPCheck, nativeUDPDialFn, nativeIPv6DialFn, nativeIPv6Targets
	t.Cleanup(func() {
		globalControlState, globalProxyUDPCheck, nativeUDPDialFn, nativeIPv6DialFn, nativeIPv6Targets = prevState, prevCheck, prevDial, prevV6Dial, prevTargets
	})
	globalControlState = newControlState()
	nativeIPv6Targets = []string{"2001:db8::1"}
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.80:1080"}

	t.Run("ipv6 off", func(t *testing.T) {
		t.Setenv("URNETWORK_PROXY_IPV6_PROBE", "off")
		var udpCalls atomic.Int32
		globalProxyUDPCheck = newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
			udpCalls.Add(1)
			return proxyUDPResult{Status: proxyUDPOK}
		})
		scanCheckFn(context.Background(), settings, time.Now())
		if udpCalls.Load() != 1 {
			t.Fatalf("the udp half calls=%d, want 1 with the ipv6 switch off", udpCalls.Load())
		}

		udpDials, v6Dials := atomic.Int32{}, atomic.Int32{}
		nativeUDPDialFn = func(context.Context, string, string) (net.Conn, error) {
			udpDials.Add(1)
			return nil, errors.New("no dial")
		}
		nativeIPv6DialFn = func(context.Context, string) (net.Conn, error) {
			v6Dials.Add(1)
			return nil, errors.New("no dial")
		}
		probeDirectCapability(context.Background())
		if udpDials.Load() == 0 {
			t.Fatal("the native udp half did not run")
		}
		if v6Dials.Load() != 0 {
			t.Fatalf("the native ipv6 half ran with its switch off: %d dials", v6Dials.Load())
		}
	})

	t.Run("ipv6 on", func(t *testing.T) {
		t.Setenv("URNETWORK_PROXY_IPV6_PROBE", "on")
		globalProxyUDPCheck = newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
			return proxyUDPResult{Status: proxyUDPOK}
		})
		nativeUDPDialFn = func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("no dial")
		}
		var v6Dials atomic.Int32
		nativeIPv6DialFn = func(context.Context, string) (net.Conn, error) {
			v6Dials.Add(1)
			return nil, errors.New("no dial")
		}
		probeDirectCapability(context.Background())
		if v6Dials.Load() == 0 {
			t.Fatal("the native ipv6 half did not run with its switch on")
		}
	})
}

func TestScanDeadlineStopsWithPartialResults(t *testing.T) {
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.1:1080"},
		{Network: "tcp", Address: "198.51.100.2:1080"},
		{Network: "tcp", Address: "198.51.100.3:1080"},
	}
	candidates := scanCandidates(time.Now(), time.Time{}, settings, noScanEntryAt)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var completed atomic.Int32
	var published atomic.Int32
	firstRecorded := make(chan struct{})
	secondEntered := make(chan struct{})
	var secondOnce sync.Once
	var callNum atomic.Int32

	cfg := proxyScanConfig{
		Workers: 1,
		MaxWall: 5 * time.Second,
		OnProgress: func(checked int) {
			published.Store(int32(checked))
			if checked == 1 {
				close(firstRecorded)
			}
		},
		Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
			if callNum.Add(1) == 1 {
				completed.Add(1)
				return proxyUDPResult{Status: proxyUDPOK}
			}
			secondOnce.Do(func() { close(secondEntered) })
			<-ctx.Done()
			return proxyUDPResult{Status: proxyUDPUnknown}
		},
	}

	done := make(chan SnapshotProxyScan, 1)
	go func() {
		done <- runProxyScanWith(ctx, candidates, time.Now(), cfg)
	}()

	select {
	case <-firstRecorded:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first completion")
	}
	select {
	case <-secondEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second check to enter")
	}
	cancel()

	status := <-done
	if status.Running {
		t.Fatal("scan still reports running after cancellation")
	}
	if status.Reason != "cancelled" {
		t.Fatalf("reason=%q, want cancelled", status.Reason)
	}
	if status.Checked != 1 || published.Load() != 1 {
		t.Fatalf("checked=%d published=%d total=%d, want 1", status.Checked, published.Load(), status.Total)
	}
	if int(completed.Load()) != status.Checked {
		t.Fatalf("completed=%d checked=%d", completed.Load(), status.Checked)
	}
}

func TestScanPressurePauseDispatchesNothing(t *testing.T) {
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.1:1080"}}
	candidates := scanCandidates(time.Now(), time.Time{}, settings, noScanEntryAt)
	calls := 0
	cfg := proxyScanConfig{
		Workers:    1,
		MaxWall:    time.Second,
		Pressure:   func() float64 { return 1.0 },
		PauseStep:  time.Millisecond,
		PauseLimit: 2 * time.Millisecond,
		Wait: func(ctx context.Context, d time.Duration) error {
			select {
			case <-time.After(d):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
			calls++
			return proxyUDPResult{Status: proxyUDPOK}
		},
	}
	status := runProxyScanWith(context.Background(), candidates, time.Now(), cfg)
	if status.Reason != "deferred" {
		t.Fatalf("reason=%q, want deferred", status.Reason)
	}
	if calls != 0 {
		t.Fatalf("probe called %d times while under pressure", calls)
	}
}

func TestStartProxyScanReportsAlreadyRunning(t *testing.T) {
	withTempHome(t)
	prevRunner, prevSettings, prevCheck, prevDirect := globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn = prevRunner, prevSettings, prevCheck, prevDirect
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.1:1080"}}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return settings, nil }
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		closeRelease()
		runner.stopAndWait()
	})
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}
	probeDirectFn = func(context.Context) (proxyUDPResult, v6Verdict) {
		return proxyUDPResult{Status: proxyUDPOK}, v6Unknown
	}

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("first start started=%v reason=%q", started, reason)
	}
	started, reason = startProxyScan(context.Background())
	if started || reason != "running" {
		t.Fatalf("second start started=%v reason=%q, want false running", started, reason)
	}
	state := proxyScanState()
	if !state.Running || state.Total != 1 {
		t.Fatalf("state=%+v, want running with one candidate", state)
	}
	closeRelease()
	runner.wait()
	if proxyScanState().Running {
		t.Fatal("scan did not finish after the check was released")
	}
}

func TestProxyScanCommandDispatch(t *testing.T) {
	proxyScanControlMu.Lock()
	previous := lastProxyScanControlAt
	lastProxyScanControlAt = time.Time{}
	proxyScanControlMu.Unlock()
	t.Cleanup(func() {
		proxyScanControlMu.Lock()
		lastProxyScanControlAt = previous
		proxyScanControlMu.Unlock()
	})
	withTempHome(t)
	prevState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = prevState })
	prevRunner, prevSettings, prevCheck, prevDirect := globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn = prevRunner, prevSettings, prevCheck, prevDirect
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.1:1080"}}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return settings, nil }
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		closeRelease()
		runner.stopAndWait()
	})
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}
	probeDirectFn = func(context.Context) (proxyUDPResult, v6Verdict) {
		return proxyUDPResult{Status: proxyUDPOK}, v6Unknown
	}

	resp := handleControlRequest(globalControlState, controlRequest{Cmd: "proxy_scan"})
	if !resp.OK || resp.Value != "started" {
		t.Fatalf("first dispatch response=%+v, want started", resp)
	}
	resp = handleControlRequest(globalControlState, controlRequest{Cmd: "proxy_scan"})
	if resp.OK || resp.Error != "running" {
		t.Fatalf("second dispatch response=%+v, want running", resp)
	}
}

// A scan cancelled before the native phase probed nothing, so the measured
// direct record from an earlier run must survive.
// A proxy read that stalls must end the request instead of letting the scan
// start after the client was told it failed.
func TestStartProxyScanBoundsDiscovery(t *testing.T) {
	withTempHome(t)
	prevRunner, prevSettings, prevDirect, prevLimit := globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, proxyScanDiscoveryLimit
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, proxyScanDiscoveryLimit = prevRunner, prevSettings, prevDirect, prevLimit
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseDiscovery := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseDiscovery()
		waitScanDiscoveryIdle()
		runner.stopAndWait()
	})
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		<-release
		return nil, nil
	}
	proxyScanDiscoveryLimit = 20 * time.Millisecond
	var probed atomic.Bool
	probeDirectFn = func(context.Context) (proxyUDPResult, v6Verdict) {
		probed.Store(true)
		return proxyUDPResult{Status: proxyUDPOK}, v6Unknown
	}

	answered := make(chan struct{})
	var started bool
	var reason string
	go func() {
		started, reason = startProxyScan(context.Background())
		close(answered)
	}()
	select {
	case <-answered:
	case <-time.After(2 * time.Second):
		t.Fatal("startProxyScan did not answer within the discovery bound")
	}
	if started {
		t.Fatalf("startProxyScan started a scan after the discovery bound (%q)", reason)
	}
	if reason != "proxy discovery timed out" {
		t.Fatalf("reason=%q, want the discovery timeout", reason)
	}
	if proxyScanState().Running {
		t.Fatal("the runner stayed claimed after the discovery timeout")
	}
	if probed.Load() {
		t.Fatal("the direct probe ran after the discovery was abandoned")
	}
}

func TestStartProxyScanKeepsTheDirectRecordWhenItIsCutShort(t *testing.T) {
	withTempHome(t)
	prevRunner, prevSettings, prevDirect, prevStore := globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, globalProxyUDPCheck
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, globalProxyUDPCheck = prevRunner, prevSettings, prevDirect, prevStore
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	t.Cleanup(runner.stopAndWait)
	store := newProxyUDPCheckStore(nil)
	now := time.Now().Round(0)
	store.recordDirect(
		proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.9", UDPExit: "198.51.100.9"},
		v6Yes,
		now,
	)
	globalProxyUDPCheck = store
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return nil, nil }
	entered := make(chan struct{})
	probeDirectFn = func(ctx context.Context) (proxyUDPResult, v6Verdict) {
		close(entered)
		<-ctx.Done()
		return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}, v6Unknown
	}

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	if started, reason := startProxyScan(parent); !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	<-entered
	cancel()
	runner.wait()
	udp, v6, ok := store.directResult()
	if !ok || udp.Status != proxyUDPOK || v6 != v6Yes {
		t.Fatalf("direct result=(%+v, %v, %v), want the earlier measurement", udp, v6, ok)
	}
}

func TestSnapshotCarriesScanAndDirect(t *testing.T) {
	withTempHome(t)
	prevRunner := globalProxyScanRunner
	t.Cleanup(func() { globalProxyScanRunner = prevRunner })
	now := time.Now().Round(0)
	globalProxyScanRunner = &proxyScanRunner{}
	globalProxyScanRunner.running = true
	globalProxyScanRunner.status = SnapshotProxyScan{Running: true, Started: now, Checked: 2, Total: 5}
	globalProxyUDPCheck.mu.Lock()
	prevDirect := globalProxyUDPCheck.direct
	globalProxyUDPCheck.direct = &udpPersistEntry{Key: "direct", Status: proxyUDPOK, At: now, TCPExit: "198.51.100.2", UDPExit: "198.51.100.2"}
	globalProxyUDPCheck.mu.Unlock()
	t.Cleanup(func() {
		globalProxyUDPCheck.mu.Lock()
		globalProxyUDPCheck.direct = prevDirect
		globalProxyUDPCheck.mu.Unlock()
	})

	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Proxies.Scan == nil || !snap.Proxies.Scan.Running || snap.Proxies.Scan.Checked != 2 {
		t.Fatalf("snapshot scan=%+v", snap.Proxies.Scan)
	}
	if snap.Proxies.Direct == nil || snap.Proxies.Direct.UDP != "ok" {
		t.Fatalf("snapshot direct=%+v", snap.Proxies.Direct)
	}
}

// TestScanUsesExistingV6Ledger is the core adaptation check: a forced scan
// records its IPv6 verdict in the pin controller's ledger, never in a second
// registry, and the pin follows that verdict.
func TestScanUsesExistingV6Ledger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6-ledger.json")
	ledger := loadV6Ledger(path, nil)
	controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, true))
	probe := &scriptedProbe{verdicts: []v6Verdict{v6Yes}}
	controller.runProbe = probe.run
	controller.log = func(string, ...any) {}
	previous := currentV6Pins()
	setProcessV6Pins(controller)
	t.Cleanup(func() { setProcessV6Pins(previous) })

	settings := testProxy("198.51.100.40:1080")
	device := &fakePinDevice{}
	stop := controller.register(context.Background(), settings, "scan slot", device,
		"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
	t.Cleanup(stop)

	if got := ledger.Verdict(settings.Key()); got != v6Unknown {
		t.Fatalf("verdict before scan = %v, want unknown", got)
	}
	round, ran := controller.forceProbe(context.Background(), settings)
	if !ran {
		t.Fatal("forceProbe reported not run")
	}
	if round.verdict != v6Yes {
		t.Fatalf("forced round verdict = %v, want yes", round.verdict)
	}
	if got := ledger.Verdict(settings.Key()); got != v6Yes {
		t.Fatalf("ledger verdict after scan = %v, want yes", got)
	}
	if probe.count() != 1 {
		t.Fatalf("probe rounds = %d, want exactly one", probe.count())
	}
	waitForPin(t, "the pin to come on", device.pinOn)
	if !device.pinOn() {
		t.Fatal("the scan's verdict did not reach the slot's pin")
	}
}

func TestScanCheckUsesV6Controller(t *testing.T) {
	prevCheck := scanCheckFn
	prevPins := currentV6Pins()
	t.Cleanup(func() { scanCheckFn = prevCheck; setProcessV6Pins(prevPins) })

	path := filepath.Join(t.TempDir(), "v6-ledger.json")
	ledger := loadV6Ledger(path, nil)
	controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, true))
	probe := &scriptedProbe{verdicts: []v6Verdict{v6No}}
	controller.runProbe = probe.run
	controller.log = func(string, ...any) {}
	setProcessV6Pins(controller)

	settings := testProxy("198.51.100.41:1080")
	stop := controller.register(context.Background(), settings, "scan slot", &fakePinDevice{},
		"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
	t.Cleanup(stop)
	// The production default is the seam; call it directly so the test does
	// not need a UDP socket.
	store := newProxyUDPCheckStore(func(ctx context.Context, ps *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.41", UDPExit: "198.51.100.41"}
	})
	prevGlobal := globalProxyUDPCheck
	globalProxyUDPCheck = store
	t.Cleanup(func() { globalProxyUDPCheck = prevGlobal })

	_ = scanCheckFn(context.Background(), settings, time.Now())
	if got := ledger.Verdict(settings.Key()); got != v6No {
		t.Fatalf("ledger verdict after scan check = %v, want no", got)
	}
}

func TestScanContextHelpers(t *testing.T) {
	if slots := scanSlotsFromContext(context.Background()); slots != nil {
		t.Fatal("background context unexpectedly carries scan slots")
	}
	if forceCheckFromContext(context.Background()) {
		t.Fatal("background context unexpectedly forces a check")
	}
	slots := make(chan struct{}, 2)
	ctx := withForceCheck(withScanSlots(context.Background(), slots))
	if got := scanSlotsFromContext(ctx); got != slots {
		t.Fatal("scan slots were not carried through the context")
	}
	if !forceCheckFromContext(ctx) {
		t.Fatal("force flag was not carried through the context")
	}
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK}
	})
	if got := store.slotsForCheck(ctx); got != slots {
		t.Fatal("slotsForCheck ignored the scan pool")
	}
	if got := store.slotsForCheck(context.Background()); got != store.slots {
		t.Fatal("slotsForCheck replaced the global pool outside a scan")
	}
	if fmt.Sprint(proxyScanWorkers) != "16" {
		t.Fatalf("unexpected scan worker count %d", proxyScanWorkers)
	}
}

func TestStartProxyScanZeroCandidatesRunsDirectProbe(t *testing.T) {
	withTempHome(t)
	prevRunner, prevSettings, prevDirect, prevStore := globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, globalProxyUDPCheck
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, globalProxyUDPCheck = prevRunner, prevSettings, prevDirect, prevStore
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	globalProxyUDPCheck = newProxyUDPCheckStore(nil)
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		return nil, nil
	}
	var probed atomic.Bool
	probeDirectFn = func(ctx context.Context) (proxyUDPResult, v6Verdict) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("direct probe context has no deadline")
		}
		probed.Store(true)
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.7", UDPExit: "198.51.100.7"}, v6Yes
	}
	t.Cleanup(runner.stopAndWait)

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q), want (true, started)", started, reason)
	}
	runner.wait()
	if !probed.Load() {
		t.Fatal("probeDirectFn was not called for zero candidates")
	}
	udpRes, v6Res, ok := globalProxyUDPCheck.directResult()
	if !ok || udpRes.Status != proxyUDPOK || v6Res != v6Yes {
		t.Fatalf("directResult=(%+v, %v, %v), want ok/yes/true", udpRes, v6Res, ok)
	}
	globalProxyUDPCheck.mu.Lock()
	complete := globalProxyUDPCheck.scanComplete
	globalProxyUDPCheck.mu.Unlock()
	if !complete {
		t.Fatal("zero-candidate scan was not marked complete")
	}
}

func TestStartProxyScanDiscoveryErrorsStayResumable(t *testing.T) {
	withTempHome(t)
	prevState, prevRunner, prevSettings, prevStore := globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, globalProxyUDPCheck
	t.Cleanup(func() {
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, globalProxyUDPCheck = prevState, prevRunner, prevSettings, prevStore
	})
	state := newControlState()
	state.set("udp_probe", "on")
	globalControlState = state

	statePath, err := proxyStatePath()
	if err != nil {
		t.Fatalf("state path: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	assertDiscoveryFailsResumable := func(t *testing.T, wantSubstr string) {
		t.Helper()
		runner := &proxyScanRunner{}
		globalProxyScanRunner = runner
		store := newProxyUDPCheckStore(nil)
		t0 := time.Now().Round(0)
		store.scanGeneration(t0)
		globalProxyUDPCheck = store
		scanOnlineSettingsFn = scanOnlineSettings

		started, reason := startProxyScan(context.Background())
		if started {
			runner.stopAndWait()
			t.Fatalf("startProxyScan succeeded (%q), want failure", reason)
		}
		if reason == "" || reason == "running" || reason == "disabled" {
			t.Fatalf("unexpected reason=%q", reason)
		}
		if !strings.Contains(reason, wantSubstr) {
			t.Fatalf("reason=%q, want substring %q", reason, wantSubstr)
		}
		if proxyScanState().Running {
			t.Fatal("runner remained running after discovery failure")
		}
		store.mu.Lock()
		complete := store.scanComplete
		genStart := store.scanStart
		store.mu.Unlock()
		if complete || !genStart.Equal(t0) {
			t.Fatalf("generation modified on error: start=%v complete=%v, want %v false", genStart, complete, t0)
		}
	}

	t.Run("proxy state read error", func(t *testing.T) {
		if err := os.WriteFile(statePath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(statePath) })
		assertDiscoveryFailsResumable(t, "invalid character")
	})

	t.Run("proxy lock held error", func(t *testing.T) {
		lockPath, err := proxyLockPath()
		if err != nil {
			t.Fatal(err)
		}
		release, err := acquireProxyLockAt(lockPath)
		if err != nil {
			t.Fatalf("acquire lock: %v", err)
		}
		defer release()
		assertDiscoveryFailsResumable(t, "reload already in progress")
	})

	t.Run("proxy url read error", func(t *testing.T) {
		urlPath, err := proxyURLStatePath()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(urlPath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(urlPath) })
		assertDiscoveryFailsResumable(t, "parse proxy_url.json")
	})
}

func TestStartProxyScanPublishesLiveProgress(t *testing.T) {
	withTempHome(t)
	prevRunner, prevSettings, prevCheck, prevDirect := globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn = prevRunner, prevSettings, prevCheck, prevDirect
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.1:1080"},
		{Network: "tcp", Address: "198.51.100.2:1080"},
	}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return settings, nil }

	firstDone := make(chan struct{})
	secondRelease := make(chan struct{})
	var releaseOnce sync.Once
	closeSecond := func() { releaseOnce.Do(func() { close(secondRelease) }) }
	t.Cleanup(func() {
		closeSecond()
		runner.stopAndWait()
	})

	var calls atomic.Int32
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		if calls.Add(1) == 1 {
			close(firstDone)
			return proxyUDPResult{Status: proxyUDPOK}
		}
		select {
		case <-secondRelease:
		case <-ctx.Done():
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}
	probeDirectFn = func(context.Context) (proxyUDPResult, v6Verdict) {
		return proxyUDPResult{Status: proxyUDPOK}, v6Unknown
	}

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	// Bounded, so a scan that defers the first probe reports the failure here
	// instead of hanging until the package timeout.
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("no worker started the first probe")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := proxyScanState()
		if st.Running && st.Checked == 1 && st.Total == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	st := proxyScanState()
	if !st.Running || st.Checked != 1 || st.Total != 2 {
		t.Fatalf("mid-scan state=%+v, want Running=true Checked=1 Total=2", st)
	}
	closeSecond()
	runner.wait()
	if st := proxyScanState(); st.Running || st.Checked != 2 || st.Reason != "complete" {
		t.Fatalf("final state=%+v, want complete 2/2", st)
	}
}

type fakeScanTimer struct {
	mu      sync.Mutex
	now     time.Time
	fireAt  time.Time
	active  bool
	fn      func()
	resets  int
	resetCh chan time.Duration
}

func newFakeScanTimer(start time.Time) *fakeScanTimer {
	return &fakeScanTimer{
		now:     start,
		resetCh: make(chan time.Duration, 4),
	}
}

func (f *fakeScanTimer) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeScanTimer) AfterFunc(d time.Duration, fn func()) scanDeadlineTimer {
	f.mu.Lock()
	f.fireAt = f.now.Add(d)
	f.active = true
	f.fn = fn
	f.mu.Unlock()
	return f
}

func (f *fakeScanTimer) Stop() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	was := f.active
	f.active = false
	return was
}

func (f *fakeScanTimer) Reset(d time.Duration) bool {
	f.mu.Lock()
	was := f.active
	f.fireAt = f.now.Add(d)
	f.active = true
	f.resets++
	f.mu.Unlock()
	select {
	case f.resetCh <- d:
	default:
	}
	return was
}

func (f *fakeScanTimer) Advance(d time.Duration) bool {
	f.mu.Lock()
	f.now = f.now.Add(d)
	shouldFire := f.active && !f.now.Before(f.fireAt)
	fn := f.fn
	if shouldFire {
		f.active = false
	}
	f.mu.Unlock()
	if shouldFire && fn != nil {
		fn()
		return true
	}
	return false
}

func TestScanDeadlineExtensionKeepsContextAlive(t *testing.T) {
	settings := make([]*connect.ProxySettings, 101)
	for i := range settings {
		settings[i] = &connect.ProxySettings{Network: "tcp", Address: fmt.Sprintf("198.51.100.%d:1080", i+1)}
	}
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	t.Run("original deadline fires without extension", func(t *testing.T) {
		candidates := scanCandidates(t0, time.Time{}, settings[:1], noScanEntryAt)
		clock := newFakeScanTimer(t0)
		blocked := make(chan struct{})
		done := make(chan SnapshotProxyScan, 1)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		cfg := proxyScanConfig{
			Workers:     1,
			InitialWall: 40 * time.Millisecond,
			MaxWall:     40 * time.Millisecond,
			Now:         clock.Now,
			AfterFunc:   clock.AfterFunc,
			Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
				close(blocked)
				<-ctx.Done()
				return proxyUDPResult{Status: proxyUDPUnknown}
			},
		}
		go func() { done <- runProxyScanWith(ctx, candidates, t0, cfg) }()

		select {
		case <-blocked:
		case <-time.After(time.Second):
			t.Fatal("check did not start")
		}
		if !clock.Advance(80 * time.Millisecond) {
			t.Fatal("original 40ms deadline did not fire after advancing 80ms")
		}
		select {
		case status := <-done:
			if status.Reason != "deadline" {
				t.Fatalf("status=%+v, want reason=deadline", status)
			}
		case <-time.After(time.Second):
			t.Fatal("scan did not stop after original deadline fired")
		}
	})

	t.Run("extension after 100 completions keeps final check alive past original deadline", func(t *testing.T) {
		candidates := scanCandidates(t0, time.Time{}, settings, noScanEntryAt)
		clock := newFakeScanTimer(t0)
		var calls atomic.Int32
		finalStarted := make(chan struct{})
		releaseFinal := make(chan struct{})
		var releaseOnce sync.Once
		closeRelease := func() { releaseOnce.Do(func() { close(releaseFinal) }) }
		finalCtxErr := make(chan error, 1)
		done := make(chan SnapshotProxyScan, 1)
		doneClosed := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() {
			cancel()
			closeRelease()
			<-doneClosed
		})

		cfg := proxyScanConfig{
			Workers:     1,
			InitialWall: 40 * time.Millisecond,
			MaxWall:     5 * time.Second,
			Now:         clock.Now,
			AfterFunc:   clock.AfterFunc,
			Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
				if calls.Add(1) == 101 {
					close(finalStarted)
					select {
					case <-releaseFinal:
						finalCtxErr <- ctx.Err()
					case <-ctx.Done():
						finalCtxErr <- ctx.Err()
					}
				}
				return proxyUDPResult{Status: proxyUDPOK}
			},
		}
		go func() {
			defer close(doneClosed)
			done <- runProxyScanWith(ctx, candidates, t0, cfg)
		}()

		select {
		case extended := <-clock.resetCh:
			if extended <= 40*time.Millisecond {
				t.Fatalf("extended delay=%v, want > 40ms", extended)
			}
		case <-time.After(time.Second):
			t.Fatal("deadline timer was not extended after 100 completions")
		}
		select {
		case <-finalStarted:
		case <-time.After(time.Second):
			t.Fatal("final check did not start")
		}
		if clock.Advance(80 * time.Millisecond) {
			t.Fatal("extended deadline fired at 80ms")
		}
		closeRelease()
		if err := <-finalCtxErr; err != nil {
			t.Fatalf("final check ctx.Err()=%v, want nil past original deadline", err)
		}
		select {
		case status := <-done:
			if status.Reason != "complete" || status.Checked != 101 {
				t.Fatalf("status=%+v, want complete 101/101 after deadline extension", status)
			}
		case <-time.After(time.Second):
			t.Fatal("scan did not finish after releasing final check")
		}
	})
}

func TestNativeDirectDialsAreBoundedAndIPv4Pinned(t *testing.T) {
	prevExit, prevTargets, prevLimit, prevTCPDial, prevV6Dial := udpCheckTcpExitServers, nativeIPv6Targets, directProbeDialLimit, nativeTCPExitDialFn, nativeIPv6DialFn
	t.Cleanup(func() {
		udpCheckTcpExitServers = prevExit
		nativeIPv6Targets = prevTargets
		directProbeDialLimit = prevLimit
		nativeTCPExitDialFn = prevTCPDial
		nativeIPv6DialFn = prevV6Dial
	})
	directProbeDialLimit = 100 * time.Millisecond

	var tcpNetwork string
	var tcpDeadline time.Time
	nativeTCPExitDialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		tcpNetwork = network
		var ok bool
		tcpDeadline, ok = ctx.Deadline()
		if !ok {
			t.Fatal("nativeTCPExit dial context has no deadline")
		}
		return nil, errors.New("dial failed")
	}

	stun, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("listen stun: %v", err)
	}
	t.Cleanup(func() { stun.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := stun.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < 20 {
				continue
			}
			req := append([]byte(nil), buf[:n]...)
			resp := []byte{0x01, 0x01, 0x00, 0x0c, 0x21, 0x12, 0xa4, 0x42}
			resp = append(resp, req[8:20]...)
			resp = binary.BigEndian.AppendUint16(resp, stunAttrXorMapped)
			resp = binary.BigEndian.AppendUint16(resp, 8)
			resp = append(resp, 0, stunFamilyIpv4)
			resp = binary.BigEndian.AppendUint16(resp, uint16(12345)^0x2112)
			for i, b := range []byte{127, 0, 0, 1} {
				resp = append(resp, b^[]byte{0x21, 0x12, 0xa4, 0x42}[i])
			}
			stun.WriteToUDP(resp, addr)
		}
	}()
	prevStun := udpCheckStunServers
	t.Cleanup(func() { udpCheckStunServers = prevStun })
	udpCheckStunServers = []string{stun.LocalAddr().String()}
	udpCheckTcpExitServers = []udpCheckTcpExitServer{{address: "127.0.0.1:1", host: "127.0.0.1"}}
	nativeIPv6Targets = []string{"2001:db8::1"}

	var v6Deadline time.Time
	nativeIPv6DialFn = func(ctx context.Context, addr string) (net.Conn, error) {
		var ok bool
		v6Deadline, ok = ctx.Deadline()
		if !ok {
			t.Fatal("nativeIPv6Capability dial context has no deadline")
		}
		return nil, errors.New("dial failed")
	}

	probeDirectCapability(context.Background())
	if tcpNetwork != "tcp4" {
		t.Fatalf("probeDirectCapability TCP exit network=%q, want tcp4", tcpNetwork)
	}
	if time.Until(tcpDeadline) > 200*time.Millisecond || time.Until(v6Deadline) > 200*time.Millisecond {
		t.Fatalf("deadlines exceeded limit: tcp=%v v6=%v", time.Until(tcpDeadline), time.Until(v6Deadline))
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, _ = nativeTCPExit(shortCtx, "tcp4", udpCheckTcpExitServers[0])
	if time.Until(tcpDeadline) > 30*time.Millisecond {
		t.Fatalf("nativeTCPExit ignored earlier parent deadline: remaining=%v", time.Until(tcpDeadline))
	}
}

func TestScanPublishesCompletionsDuringPressurePause(t *testing.T) {
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.11:1080"},
		{Network: "tcp", Address: "198.51.100.12:1080"},
	}
	candidates := scanCandidates(time.Now(), time.Time{}, settings, noScanEntryAt)

	var pressureCalls int
	checkStarted := make(chan struct{}, 1)
	finishCheck := make(chan struct{})
	var finishOnce sync.Once
	closeFinish := func() { finishOnce.Do(func() { close(finishCheck) }) }
	waitEntered := make(chan struct{}, 1)
	releaseWait := make(chan struct{})
	var releaseWaitOnce sync.Once
	closeReleaseWait := func() { releaseWaitOnce.Do(func() { close(releaseWait) }) }
	progressCh := make(chan int, 4)

	cfg := proxyScanConfig{
		Workers: 1,
		MaxWall: 2 * time.Second,
		Pressure: func() float64 {
			pressureCalls++
			if pressureCalls == 1 {
				return 0
			}
			return 1.0
		},
		PauseStep:  5 * time.Millisecond,
		PauseLimit: 20 * time.Millisecond,
		Wait: func(ctx context.Context, d time.Duration) error {
			select {
			case waitEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseWait:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
			select {
			case checkStarted <- struct{}{}:
			default:
			}
			select {
			case <-finishCheck:
			case <-ctx.Done():
				return proxyUDPResult{Status: proxyUDPUnknown}
			}
			return proxyUDPResult{Status: proxyUDPOK}
		},
		OnProgress: func(checked int) {
			progressCh <- checked
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan SnapshotProxyScan, 1)
	doneClosed := make(chan struct{})
	go func() {
		defer close(doneClosed)
		done <- runProxyScanWith(ctx, candidates, time.Now(), cfg)
	}()
	t.Cleanup(func() {
		cancel()
		closeFinish()
		closeReleaseWait()
		<-doneClosed
	})

	select {
	case <-checkStarted:
	case <-time.After(time.Second):
		t.Fatal("first check did not start")
	}
	// Wait until the loop has entered the pressure pause wait.
	select {
	case <-waitEntered:
	case <-time.After(time.Second):
		t.Fatal("scan did not enter pressure pause")
	}
	// Complete the in-flight check while dispatch is paused and Wait is still blocked.
	closeFinish()
	select {
	case got := <-progressCh:
		if got != 1 {
			t.Fatalf("progress=%d, want 1", got)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("completion was not published while dispatch was paused under pressure")
	}
	closeReleaseWait()
	status := <-done
	if status.Reason != "deferred" || status.Checked != 1 {
		t.Fatalf("status=%+v, want reason=deferred checked=1", status)
	}
}

func TestStartProxyScanIncludesNativeProbeInWallBudget(t *testing.T) {
	prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevStore, prevBudget, prevDirectLimit := globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, globalProxyUDPCheck, proxyScanBudget, proxyDirectLimit
	t.Cleanup(func() {
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, globalProxyUDPCheck, proxyScanBudget, proxyDirectLimit = prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevStore, prevBudget, prevDirectLimit
	})
	globalControlState = newControlState()
	globalProxyUDPCheck = newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPUnknown}
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	t.Cleanup(runner.stopAndWait)

	proxyScanBudget = 60 * time.Millisecond
	proxyDirectLimit = 20 * time.Millisecond
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.93:1080"}}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return settings, nil }
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		<-ctx.Done()
		return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}
	}
	var directDeadline time.Time
	var hasDeadline bool
	probeDirectFn = func(ctx context.Context) (proxyUDPResult, v6Verdict) {
		directDeadline, hasDeadline = ctx.Deadline()
		return proxyUDPResult{Status: proxyUDPUnknown}, v6Unknown
	}

	startedAt := time.Now()
	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	runner.wait()
	if !hasDeadline {
		t.Fatal("direct probe context has no deadline")
	}
	// The native probe deadline must fall within the single scan wall-clock budget.
	if over := directDeadline.Sub(startedAt.Add(proxyScanBudget)); over > 15*time.Millisecond {
		t.Fatalf("direct probe deadline exceeded scan wall budget by %s", over)
	}
}
