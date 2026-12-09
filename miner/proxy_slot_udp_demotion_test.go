package miner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// An association that drops makes the whole slot tcp only at once: every
// association of the slot is closed and a new flow is refused without reaching
// the proxy, instead of failing flow after flow against a relay that is gone.
func TestProxySlotUdpDroppedAssociationMakesTheSlotTcpOnly(t *testing.T) {
	identityJitter(t)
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
	clock := newSlotUdpTestClock()
	settings := testProxySlotUdpSettings()
	settings.ReprobeTimeout = time.Hour
	settings.ReprobeMaxTimeout = time.Hour
	settings.After = clock.After
	reports, report := slotUdpReports()
	slotUdp := newProxySlotUdp(
		context.Background(),
		proxySettings,
		settings,
		checkStore,
		report,
	)
	t.Cleanup(slotUdp.close)
	// the first check passes before the test's first flow
	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpEnabled {
		t.Fatalf("mode = %s, want udp", got.mode)
	}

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
	server.drop()

	// the whole slot is tcp only at once
	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpTcpOnly {
		t.Fatalf("mode = %s after a dropped association, want tcp-only", got.mode)
	}
	if mode, _ := slotUdp.currentMode(); mode != proxySlotUdpTcpOnly {
		t.Fatalf("the slot stayed udp after its association dropped")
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
	// the next check waits on the slot's clock, so no second probe runs here
	if got := clock.WaitFor(t); got != time.Hour {
		t.Fatalf("the next check is %s away, want 1h", got)
	}
	if probes.Load() != 1 {
		t.Fatalf("probes = %d, want no check while the wait holds", probes.Load())
	}
}

// After an association drops, the slot checks its proxy again on the backoff
// and carries udp again once a check passes.
func TestProxySlotUdpChecksAgainAfterADroppedAssociation(t *testing.T) {
	identityJitter(t)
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
	clock := newSlotUdpTestClock()
	settings := testProxySlotUdpSettings()
	settings.ReprobeTimeout = 10 * time.Second
	settings.ReprobeMaxTimeout = 10 * time.Second
	settings.After = clock.After
	reports, report := slotUdpReports()
	slotUdp := newProxySlotUdp(
		context.Background(),
		proxySettings,
		settings,
		checkStore,
		report,
	)
	t.Cleanup(slotUdp.close)
	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpEnabled {
		t.Fatalf("mode = %s, want udp", got.mode)
	}

	conn, err := slotUdp.dialUdp(context.Background(), "udp", echo.LocalAddr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	waitForAssociations(t, server, 1)

	server.drop()

	// the slot demotes and waits one ladder step on its clock
	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpTcpOnly || got.retry != 10*time.Second {
		t.Fatalf("report = %s retry %s after a drop, want tcp-only retry 10s", got.mode, got.retry)
	}
	if got := clock.WaitFor(t); got != 10*time.Second {
		t.Fatalf("the next check is %s away, want 10s", got)
	}
	clock.Fire(t)

	// the re-check passes and the slot carries udp again
	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpEnabled {
		t.Fatalf("mode = %s after the re-check passed, want udp", got.mode)
	}
	if mode, _ := slotUdp.currentMode(); mode != proxySlotUdpEnabled {
		t.Fatalf("the slot did not carry udp again after the check passed")
	}
	next, err := slotUdp.dialUdp(context.Background(), "udp", echo.LocalAddr().String())
	if err != nil {
		t.Fatalf("dial after the re-check: %v", err)
	}
	next.Close()
}

// An association that fails while the check is unknown is not an opening once
// that check passes: the slot carries udp, the log says udp, and the failure
// costs no backoff step.
func TestProxySlotUdpOptimisticFailureIsNotAnOpeningAfterAPass(t *testing.T) {
	identityJitter(t)
	release := make(chan struct{})
	started := make(chan struct{})
	var startedOnce sync.Once
	checkStore := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		startedOnce.Do(func() { close(started) })
		<-release
		return proxyUDPResult{Status: proxyUDPOK}
	})
	server := startFakeSocks5(t, "", "", false)
	echo, _ := startEchoUdp(t)
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: server.address()}
	clock := newSlotUdpTestClock()
	settings := testProxySlotUdpSettings()
	settings.After = clock.After
	reports, report := slotUdpReports()
	slotUdp := newProxySlotUdp(context.Background(), proxySettings, settings, checkStore, report)
	t.Cleanup(slotUdp.close)

	// a flow joins while the first check is still running
	conn, err := slotUdp.dialUdp(context.Background(), "udp", echo.LocalAddr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	waitForAssociations(t, server, 1)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("the slot never checked its proxy")
	}

	// the association fails while the slot is optimistic
	server.drop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if mode, _ := slotUdp.currentMode(); mode == proxySlotUdpTcpOnly {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot stayed optimistic after its association dropped")
		}
		time.Sleep(time.Millisecond)
	}

	// the check passes: the slot carries udp, and the stale failure is not an
	// opening
	close(release)
	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpEnabled {
		t.Fatalf("mode = %s after the check passed, want udp", got.mode)
	}
	select {
	case got := <-reports:
		t.Fatalf("the slot reported %s after the check passed, want no second report", got.mode)
	case <-time.After(100 * time.Millisecond):
	}
	if mode, _ := slotUdp.currentMode(); mode != proxySlotUdpEnabled {
		t.Fatalf("mode = %s after the check passed, want udp", mode)
	}

	// the ladder is untouched: the next real drop waits the first step
	next, err := slotUdp.dialUdp(context.Background(), "udp", echo.LocalAddr().String())
	if err != nil {
		t.Fatalf("dial after the check passed: %v", err)
	}
	defer next.Close()
	if _, err := next.Write([]byte("ping")); err != nil {
		t.Fatalf("write after the check passed: %v", err)
	}
	waitForAssociations(t, server, 1)
	server.drop()
	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpTcpOnly || got.retry != 10*time.Millisecond {
		t.Fatalf("report = %s retry %s after a real drop, want tcp-only retry 10ms", got.mode, got.retry)
	}
}

// A proxy that keeps its control connections up and stops relaying datagrams
// must not stay udp for the life of the slot: the slot checks again at the
// store's lifetime and demotes when the check fails.
func TestProxySlotUdpRechecksWhileItCarriesUdp(t *testing.T) {
	identityJitter(t)
	clock := newSlotUdpTestClock()
	settings := testProxySlotUdpSettings()
	settings.RecheckTimeout = 30 * time.Minute
	settings.After = clock.After
	probes := atomic.Int64{}
	checkStore := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		if probes.Add(1) == 1 {
			return proxyUDPResult{Status: proxyUDPOK}
		}
		// the relay went silent: control connections up, nothing relayed
		return proxyUDPResult{Status: proxyUDPNoRelay, Err: errProxiedUdpNoRelay}
	})
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	reports, report := slotUdpReports()
	slotUdp := newProxySlotUdp(context.Background(), proxySettings, settings, checkStore, report)
	t.Cleanup(slotUdp.close)

	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpEnabled {
		t.Fatalf("mode = %s, want udp", got.mode)
	}
	if got := clock.WaitFor(t); got != 30*time.Minute {
		t.Fatalf("the next check is %s away, want the store's 30m", got)
	}
	clock.Fire(t)
	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpTcpOnly {
		t.Fatalf("mode = %s after the re-check failed, want tcp-only", got.mode)
	}
	if mode, _ := slotUdp.currentMode(); mode != proxySlotUdpTcpOnly {
		t.Fatalf("the slot stayed udp after its proxy stopped relaying")
	}
	if probes.Load() != 2 {
		t.Fatalf("probes = %d, want the first check and the re-check", probes.Load())
	}
}

// A proxy that reaps an association now and then must not hold the slot at the
// short retry step: a pass right after a drop does not reset the ladder, only a
// stable period of carrying udp does.
func TestProxySlotUdpReapedAssociationsGrowTheBackoff(t *testing.T) {
	identityJitter(t)
	clock := newSlotUdpTestClock()
	settings := testProxySlotUdpSettings()
	settings.ReprobeTimeout = 10 * time.Second
	settings.ReprobeMaxTimeout = 30 * time.Minute
	settings.StableTimeout = 10 * time.Minute
	settings.After = clock.After
	checkStore := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK}
	})
	server := startFakeSocks5(t, "", "", false)
	echo, _ := startEchoUdp(t)
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: server.address()}
	reports, report := slotUdpReports()
	slotUdp := newProxySlotUdp(context.Background(), proxySettings, settings, checkStore, report)
	t.Cleanup(slotUdp.close)

	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpEnabled {
		t.Fatalf("mode = %s, want udp", got.mode)
	}

	// the proxy reaps each association a minute after it is set up: the slot
	// demotes, the quick re-check passes, and the next drop waits longer
	for _, want := range []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second} {
		// the pass armed the stable period, which the drop abandons
		if wait := clock.WaitFor(t); wait != 10*time.Minute {
			t.Fatalf("the stable period is %s away, want 10m", wait)
		}
		clock.Mark()
		conn, err := slotUdp.dialUdp(context.Background(), "udp", echo.LocalAddr().String())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatalf("write: %v", err)
		}
		waitForAssociations(t, server, 1)
		server.drop()
		if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpTcpOnly || got.retry != want {
			t.Fatalf("report = %s retry %s after a reap, want tcp-only retry %s", got.mode, got.retry, want)
		}
		waitForAssociations(t, server, 0)
		// the quick re-check passes, a fraction of the stable period later
		if wait := clock.WaitFor(t); wait != want {
			t.Fatalf("the quick re-check is %s away, want %s", wait, want)
		}
		clock.Fire(t)
		if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpEnabled {
			t.Fatalf("mode = %s after the quick re-check passed, want udp", got.mode)
		}
	}

	// ten clean minutes put the ladder back at the short end
	if wait := clock.WaitFor(t); wait != 10*time.Minute {
		t.Fatalf("the stable period is %s away, want 10m", wait)
	}
	clock.Fire(t)

	conn, err := slotUdp.dialUdp(context.Background(), "udp", echo.LocalAddr().String())
	if err != nil {
		t.Fatalf("dial after the stable period: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write after the stable period: %v", err)
	}
	waitForAssociations(t, server, 1)
	server.drop()
	if got := nextSlotUdpReport(t, reports); got.mode != proxySlotUdpTcpOnly || got.retry != 10*time.Second {
		t.Fatalf("report = %s retry %s after a stable period, want tcp-only retry 10s", got.mode, got.retry)
	}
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

// The run loop spends one backoff step per failed check, and the wait it takes
// is the retry it logs, so the probe gaps are the schedule the operator reads:
// a transient failure waits 10 s doubling to 30 minutes, and a refusal that
// names the command starts at 30 minutes and doubles to three hours.
func TestProxySlotUdpProbeGapsMatchTheReportedRetries(t *testing.T) {
	identityJitter(t)
	clock := newSlotUdpTestClock()
	settings := defaultProxySlotUdpSettings()
	settings.FirstProbeJitter = 0
	settings.After = clock.After

	transient := errors.New("proxy udp check: relay timed out")
	refused := &socks5ReplyError{Reply: 0x07}
	var failures []error
	for i := 0; i < 9; i += 1 {
		failures = append(failures, transient)
	}
	for i := 0; i < 5; i += 1 {
		failures = append(failures, refused)
	}
	var probeCount atomic.Int64
	probeTimes := make(chan time.Duration, len(failures)+2)
	probe := func(context.Context, *connect.ProxySettings) proxyUDPResult {
		i := int(probeCount.Add(1)) - 1
		probeTimes <- clock.Now()
		if i < len(failures) {
			return proxyUDPResult{Status: proxyUDPNoRelay, Err: failures[i]}
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}
	checkStore := newProxyUDPCheckStore(probe)
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	reports, report := slotUdpReports()
	slotUdp := newProxySlotUdp(context.Background(), proxySettings, settings, checkStore, report)
	t.Cleanup(slotUdp.close)

	wantRetries := []time.Duration{
		// transient: 10 s doubling to the 30 minute cap
		10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 320 * time.Second, 640 * time.Second, 1280 * time.Second,
		30 * time.Minute,
		// a refused command: 30 minutes doubling to three hours
		30 * time.Minute, time.Hour, 2 * time.Hour, 3 * time.Hour, 3 * time.Hour,
	}

	nextProbe := func() time.Duration {
		t.Helper()
		select {
		case at := <-probeTimes:
			return at
		case <-time.After(5 * time.Second):
			t.Fatalf("the slot did not check its proxy")
			return 0
		}
	}

	lastProbe := nextProbe()
	if lastProbe != 0 {
		t.Fatalf("the first check ran at %s, want slot start", lastProbe)
	}
	for i, wantRetry := range wantRetries {
		got := nextSlotUdpReport(t, reports)
		if got.mode != proxySlotUdpTcpOnly {
			t.Fatalf("step %d: mode = %s, want tcp-only", i, got.mode)
		}
		if got.retry != wantRetry {
			t.Fatalf("step %d: logged retry = %s, want %s", i, got.retry, wantRetry)
		}
		if wait := clock.WaitFor(t); wait != got.retry {
			t.Fatalf("step %d: probe gap = %s, logged retry = %s", i, wait, got.retry)
		}
		firedAt := clock.Fire(t)
		probeAt := nextProbe()
		if probeAt != firedAt {
			t.Fatalf("step %d: probe at %s, want %s", i, probeAt, firedAt)
		}
		if gap := probeAt - lastProbe; gap != got.retry {
			t.Fatalf("step %d: probe gap = %s, logged retry = %s", i, gap, got.retry)
		}
		lastProbe = probeAt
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
