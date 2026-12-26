//go:build unix

package miner

import (
	"context"
	"path/filepath"
	"runtime/debug"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// takeoverH3ProxyKey is a seeded proxy launch entry whose eligibility an off
// setting no longer admits. It makes the background h3 relaunch pass call
// hasClients, which gives the test a synchronization point with that pass.
const takeoverH3ProxyKey = "takeover-h3-proxy:1080"

// takeoverRelauncher records the direct-identity relaunches a live h3 change
// asks for, without starting any provider. It also records the proxy-set
// relaunch checks, so a test can wait for the background pass that reads the
// control state before its cleanup swaps that state out.
type takeoverRelauncher struct {
	mu          sync.Mutex
	direct      int
	proxyChecks int
	ctx         context.Context
}

func (r *takeoverRelauncher) detachForRelaunch(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if key == directProxyKey {
		r.direct++
	}
	return true
}
func (r *takeoverRelauncher) hasClients(string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.proxyChecks++
	return false
}
func (r *takeoverRelauncher) runContext() context.Context { return r.ctx }
func (r *takeoverRelauncher) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.direct
}
func (r *takeoverRelauncher) checks() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.proxyChecks
}

// waitForTakeover polls cond until it is true or the timeout passes. A live
// effect that hands work to a goroutine (the h3 direct-identity relaunch) runs
// just after the call that asked for it.
func waitForTakeover(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// runHotSwapTakeoverForTest loads the candidate's spawn snapshot, lets prep
// start the process-wide parts from it, writes what the parent saved during
// the handoff and any queued ops, and runs the successor's takeover.
func runHotSwapTakeoverForTest(t *testing.T, spawnState string, prep func(ctx context.Context, state *controlState), parentState, queue string) *controlState {
	t.Helper()
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	stubMetricsAuto(t)
	_ = stopMetrics()
	ResetHotSwapStateForTest()
	old := globalControlState
	ctx, cancel := context.WithCancel(context.Background())
	_, childEnd := mustSocketpairFiles(t)
	if spawnState != "" {
		writeJSONFile(t, filepath.Join(dir, "provider_state.json"), spawnState)
	}
	state, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	globalControlState = state
	owner := &hotSwapControlSocketOwner{ctx: ctx, state: state}
	t.Cleanup(func() {
		owner.finish()
		cancel()
		ResetHotSwapStateForTest()
		setHotSwapTrigger(nil)
		_ = stopMetrics()
		connect.SetDohBackupEnabled(true)
		globalControlState = old
	})
	settings := providerRunSettings{hotSwapIPC: childEnd, hotSwapCandidate: true}
	prep(ctx, state)
	if parentState != "" {
		writeJSONFile(t, filepath.Join(dir, "provider_state.json"), parentState)
	}
	if queue != "" {
		writeJSONFile(t, filepath.Join(dir, "pending_overrides.json"), queue)
	}
	settings.hotSwapTakeoverCandidate(ctx, cancel, owner)
	return state
}

func takeoverExtenderFixture(t *testing.T) (*mockExtenderDevice, func(context.Context, *controlState)) {
	dev := &mockExtenderDevice{}
	return dev, func(context.Context, *controlState) {
		t.Cleanup(globalExtenderToggle.attach(dev, newExtenderActivationGate()))
		if !dev.extenderEnabled {
			t.Fatal("setup: the extender role did not start")
		}
	}
}

func takeoverH3Fixture(t *testing.T) (*takeoverRelauncher, func(context.Context, *controlState)) {
	r := &takeoverRelauncher{}
	return r, func(ctx context.Context, state *controlState) {
		h3AppliedSetting.Store(nil)
		r.ctx = ctx
		replayH3ModeAtStartup(state)
		setH3IdentityRelauncher(r)
		// A launched proxy whose eligibility an off setting no longer admits:
		// the background relaunch pass runs one hasClients check, which gives
		// the test a synchronization point with that pass.
		recordH3Launch(takeoverH3ProxyKey, true)
		t.Cleanup(func() {
			forgetH3Launch(takeoverH3ProxyKey)
			setH3IdentityRelauncher(nil)
			h3AppliedSetting.Store(nil)
		})
	}
}

// A queued change is left to controlSocket.start, which runs its live effect
// as on a normal start. The startup merge used to empty the queue first and
// drop the live effect.
func TestHotSwapTakeoverAppliesQueuedExtenderOff(t *testing.T) {
	dev, prep := takeoverExtenderFixture(t)
	runHotSwapTakeoverForTest(t, "", prep, "", `[{"op":"set","key":"extender","value":"off"}]`)
	if dev.extenderEnabled {
		t.Fatal("extender off queued during the handoff was saved but the role still runs")
	}
}

// A change the parent accepted during the handoff is live-applied to this
// already-running successor.
func TestHotSwapTakeoverAppliesParentExtenderOff(t *testing.T) {
	dev, prep := takeoverExtenderFixture(t)
	runHotSwapTakeoverForTest(t, "", prep, `{"version":2,"values":{"extender":"off"}}`, "")
	if dev.extenderEnabled {
		t.Fatal("extender off accepted by the parent was reloaded but the role still runs")
	}
}

func TestHotSwapTakeoverAppliesQueuedProxyURLMax(t *testing.T) {
	globalProxyControlState.reset()
	t.Cleanup(globalProxyControlState.reset)
	runHotSwapTakeoverForTest(t, "", func(context.Context, *controlState) {},
		"", `[{"op":"set","key":"proxy_url_max","value":"7"}]`)
	if got := resolveProxyURLMax(99); got != 7 {
		t.Fatalf("proxy_url_max in force = %d, want the queued 7", got)
	}
}

func TestHotSwapTakeoverAppliesQueuedH3Off(t *testing.T) {
	r, prep := takeoverH3Fixture(t)
	runHotSwapTakeoverForTest(t, `{"version":2,"values":{"h3":"on"}}`, prep,
		"", `[{"op":"set","key":"h3","value":"off"}]`)
	waitForTakeover(t, "the direct identity relaunch for a queued h3 off", 2*time.Second,
		func() bool { return r.count() > 0 })
	waitForTakeover(t, "the proxy h3 relaunch pass", 2*time.Second,
		func() bool { return r.checks() > 0 })
}

// The parent's h3 off is applied live at takeover, so the mode actually moves
// and a later change still relaunches: the startup replay used to record off
// without relaunching, leaving a second set h3 off a no-op.
func TestHotSwapTakeoverAppliesParentH3Off(t *testing.T) {
	r, prep := takeoverH3Fixture(t)
	state := runHotSwapTakeoverForTest(t,
		`{"version":2,"values":{"h3":"on"}}`, prep,
		`{"version":2,"values":{"h3":"off"}}`, "")
	waitForTakeover(t, "the direct identity relaunch for the parent's h3 off", 2*time.Second,
		func() bool { return r.count() > 0 })
	waitForTakeover(t, "the proxy h3 relaunch pass", 2*time.Second,
		func() bool { return r.checks() > 0 })
	if got := h3AppliedSetting.Load(); got == nil || got.Mode != h3ModeOff {
		t.Fatalf("h3 applied mode = %+v, want off", got)
	}
	// Already applied: a repeated set off must succeed without another relaunch.
	directBefore, checksBefore := r.count(), r.checks()
	if res := handleControlRequest(state, controlRequest{Cmd: "set", Key: "h3", Value: "off"}); !res.OK {
		t.Fatalf("repeated set h3 off: %+v", res)
	}
	if got := r.count(); got != directBefore {
		t.Fatalf("repeated set h3 off relaunched %d more identities, want none", got-directBefore)
	}
	if got := r.checks(); got != checksBefore {
		t.Fatalf("repeated set h3 off started a relaunch pass (%d checks, was %d)", got, checksBefore)
	}
	// A real change still moves the running identities after the takeover.
	recordH3Launch(takeoverH3ProxyKey, true)
	if res := handleControlRequest(state, controlRequest{Cmd: "set", Key: "h3", Value: "on"}); !res.OK {
		t.Fatalf("set h3 on: %+v", res)
	}
	waitForTakeover(t, "the direct identity relaunch for set h3 on", 2*time.Second,
		func() bool { return r.count() > directBefore })
	waitForTakeover(t, "the proxy h3 relaunch pass for set h3 on", 2*time.Second,
		func() bool { return r.checks() > checksBefore })
}

func TestHotSwapTakeoverAppliesParentSmartDialerOff(t *testing.T) {
	t.Cleanup(func() { stopSmartDialerScheduler(); connect.SetSmartDialer(false) })
	runHotSwapTakeoverForTest(t, `{"version":2,"values":{"smart_dialer":"on"}}`,
		func(_ context.Context, s *controlState) {
			replaySmartDialerAtStartup(s)
			if !smartDialerSchedulerRunning() {
				t.Fatal("setup: the smart dialer scheduler did not start")
			}
		},
		`{"version":2,"values":{"smart_dialer":"off"}}`, "")
	if smartDialerSchedulerRunning() {
		t.Fatal("smart_dialer off accepted by the parent: the scheduler still runs")
	}
}

func TestHotSwapTakeoverAppliesParentGomemlimitClear(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "")
	preserveRuntimeTuning(t)
	liveTuningBaseline = liveTuningBaselineState{}
	t.Cleanup(func() { liveTuningBaseline = liveTuningBaselineState{} })
	const plan, pin = int64(5) << 30, int64(3) << 30
	debug.SetMemoryLimit(plan)
	runHotSwapTakeoverForTest(t, `{"version":2,"values":{"gomemlimit":"3gib"}}`,
		func(context.Context, *controlState) {
			if !replayPersistedGoMemLimit() || debug.SetMemoryLimit(-1) != pin {
				t.Fatalf("setup: pin not in force: %d", debug.SetMemoryLimit(-1))
			}
		},
		`{"version":2,"values":{}}`, "")
	if got := debug.SetMemoryLimit(-1); got != plan {
		t.Fatalf("memory limit after the parent cleared gomemlimit = %d, want the startup limit %d", got, plan)
	}
}

// The parent can be a newer build during a rollback, so an unknown key must
// keep the parent's value on the next save instead of the spawn-time one.
func TestHotSwapTakeoverKeepsParentValueOfUnknownKey(t *testing.T) {
	state := runHotSwapTakeoverForTest(t,
		`{"version":2,"values":{"future_key":"old"}}`,
		func(context.Context, *controlState) {},
		`{"version":2,"values":{"future_key":"new"}}`, "")
	if got := state.snapshotV2().Values["future_key"]; got != "new" {
		t.Fatalf("snapshot future_key = %q, want new", got)
	}
	if err := state.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if got := reloaded.snapshotV2().Values["future_key"]; got != "new" {
		t.Fatalf("persisted future_key = %q, want new", got)
	}
}

// A state file that cannot be parsed at takeover keeps the spawn snapshot.
func TestHotSwapTakeoverLoadFailureKeepsSnapshot(t *testing.T) {
	state := runHotSwapTakeoverForTest(t,
		`{"version":2,"values":{"dns_backup":"off"}}`,
		func(context.Context, *controlState) { connect.SetDohBackupEnabled(false) },
		"{broken", "")
	if v, _ := state.get("dns_backup"); v != "off" || connect.DohBackupEnabled() {
		t.Fatalf("snapshot lost: dns_backup=%q, enabled=%t", v, connect.DohBackupEnabled())
	}
}

// Readers run during the reload; run with -race.
func TestHotSwapTakeoverReloadIsRaceFree(t *testing.T) {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	state := runHotSwapTakeoverForTest(t, "", func(_ context.Context, s *controlState) {
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						s.get("dns_backup")
						s.statusSnapshot()
						s.snapshotV2()
					}
				}
			}()
		}
	}, `{"version":2,"values":{"dns_backup":"off"}}`,
		`[{"op":"set","key":"tls_hello","value":"go"}]`)
	close(stop)
	wg.Wait()
	connect.ResetTlsClientHelloGate()
	if connect.DohBackupEnabled() {
		t.Fatal("dns_backup off lost")
	}
	if v, ok := state.get("dns_backup"); !ok || v != "off" {
		t.Fatalf("dns_backup = %q (%v), want off", v, ok)
	}
}

// A live key that did not change must not run its effect at takeover: the
// startup replays used to run again on a provider whose slots were already up.
func TestHotSwapTakeoverUnchangedStateRunsNoLiveEffects(t *testing.T) {
	calls := stubControlLiveSideEffect(t)
	runHotSwapTakeoverForTest(t,
		`{"version":2,"values":{"dns_backup":"off","extender":"off"}}`,
		func(context.Context, *controlState) {},
		`{"version":2,"values":{"dns_backup":"off","extender":"off"}}`, "")
	if got := calls(); len(got) != 0 {
		t.Fatalf("takeover with no state change ran live effects: %+v", got)
	}
}

// A carrier key change waits for the control socket to be bound before the
// restart, because a carrier restart can take seconds.
func TestHotSwapTakeoverRestartsCarriersAfterSocketBind(t *testing.T) {
	dev := &mockExtenderDevice{}
	var restartsAfterPrep int
	prep := func(context.Context, *controlState) {
		t.Cleanup(globalExtenderToggle.attach(dev, newExtenderActivationGate()))
		if !dev.extenderEnabled {
			t.Fatal("setup: the extender role did not start")
		}
		restartsAfterPrep = dev.restartCount
	}
	var atBind int
	controlSocketBoundHook = func(string) { atBind = dev.restartCount }
	t.Cleanup(func() { controlSocketBoundHook = nil })
	runHotSwapTakeoverForTest(t,
		`{"version":2,"values":{"extender_udp443":"on"}}`,
		prep,
		`{"version":2,"values":{"extender_udp443":"off"}}`, "")
	if atBind != restartsAfterPrep {
		t.Fatalf("carriers restarted before the control socket bound (count %d, was %d)", atBind, restartsAfterPrep)
	}
	if dev.restartCount <= restartsAfterPrep {
		t.Fatal("extender_udp443 off accepted by the parent was not applied to the running carriers")
	}
}
