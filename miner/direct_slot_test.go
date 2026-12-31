package miner

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// Tests for the running provide's native direct slot: `provider direct off`
// used to persist the toggle and print DISABLED while the live slot kept
// serving. The handle below is the half that acts on the running run.

// directSlotFake is one fake provideWithProxy launch: it blocks until its slot
// context is cancelled, the way the real direct provider does, and records
// starts and exits.
type directSlotFake struct {
	starts atomic.Int32
	exits  atomic.Int32
}

func newDirectSlotFake() *directSlotFake {
	return &directSlotFake{}
}

func (f *directSlotFake) launch(ctx context.Context, index uint64) error {
	f.starts.Add(1)
	<-ctx.Done()
	f.exits.Add(1)
	return nil
}

// waitStarted blocks until at least n launches have begun.
func (f *directSlotFake) waitStarted(t *testing.T, n int32) {
	t.Helper()
	waitFor(t, 2*time.Second, "the direct launch to start", func() bool {
		return f.starts.Load() >= n
	})
}

// directSlotServe starts the handle's controller and returns a channel carrying
// its (eventual) return, so a test can assert the run did not end on a toggle.
func directSlotServe(slot *directSlot) chan error {
	done := make(chan error, 1)
	go func() { done <- slot.serve() }()
	return done
}

func TestDirectSlotOffStopsTheRunningSlotOnce(t *testing.T) {
	fake := newDirectSlotFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := newDirectSlot(ctx, fake.launch, 0, true, nil)
	serveDone := directSlotServe(slot)

	fake.waitStarted(t, 1)
	waitFor(t, time.Second, "the direct slot to be running", slot.running)

	if !slot.setEnabled(false) {
		t.Fatal("direct off must report a change")
	}
	waitFor(t, time.Second, "the direct launch to stop", func() bool { return fake.exits.Load() == 1 })
	waitFor(t, time.Second, "the direct slot to be idle", func() bool { return !slot.running() })

	if slot.setEnabled(false) {
		t.Fatal("a second direct off must not report a change")
	}
	time.Sleep(50 * time.Millisecond)
	if got := fake.starts.Load(); got != 1 {
		t.Fatalf("direct off must not start a session: starts = %d", got)
	}
	if got := fake.exits.Load(); got != 1 {
		t.Fatalf("direct off must cancel the running slot exactly once: exits = %d", got)
	}
	select {
	case err := <-serveDone:
		t.Fatalf("the run ended on a direct toggle: %v", err)
	default:
	}
}

func TestDirectSlotOnAfterOffStartsExactlyOne(t *testing.T) {
	fake := newDirectSlotFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := newDirectSlot(ctx, fake.launch, 0, true, nil)
	directSlotServe(slot)

	fake.waitStarted(t, 1)
	slot.setEnabled(false)
	waitFor(t, time.Second, "the direct launch to stop", func() bool { return fake.exits.Load() == 1 })

	if !slot.setEnabled(true) {
		t.Fatal("direct on after off must report a change")
	}
	fake.waitStarted(t, 2)
	waitFor(t, time.Second, "the direct slot to be running again", slot.running)

	if slot.setEnabled(true) {
		t.Fatal("a second direct on must not report a change")
	}
	time.Sleep(50 * time.Millisecond)
	if got := fake.starts.Load(); got != 2 {
		t.Fatalf("direct on twice must start one session: starts = %d, want 2", got)
	}
	if got := fake.exits.Load(); got != 1 {
		t.Fatalf("the first session must not be stopped twice: exits = %d", got)
	}
}

func TestDirectSlotOnTwiceAtStartDoesNotDuplicate(t *testing.T) {
	fake := newDirectSlotFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := newDirectSlot(ctx, fake.launch, 0, true, nil)
	directSlotServe(slot)

	fake.waitStarted(t, 1)
	if slot.setEnabled(true) {
		t.Fatal("direct on with the slot already on must be a no-op")
	}
	time.Sleep(50 * time.Millisecond)
	if got := fake.starts.Load(); got != 1 {
		t.Fatalf("direct on twice must start one session: starts = %d", got)
	}
}

// A launch that fails for a reason other than the operator toggle keeps the
// pre-handle behaviour: the run reports the error so the supervisor restarts it.
func TestDirectSlotLaunchFailureEndsTheRun(t *testing.T) {
	boom := errors.New("direct provider refused")
	slot := newDirectSlot(context.Background(), func(context.Context, uint64) error {
		return boom
	}, 0, true, nil)
	if err := slot.serve(); !errors.Is(err, boom) {
		t.Fatalf("serve = %v, want the launch error", err)
	}
}

// A stop that makes the launch return an error is still an operator stop: the
// slot serves nothing, but the provider must stay up so `direct on` can be
// applied without a restart.
func TestDirectSlotOperatorStopIgnoresTheLaunchError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := make(chan struct{})
	slot := newDirectSlot(ctx, func(slotCtx context.Context, index uint64) error {
		<-slotCtx.Done()
		close(cancelled)
		return errors.New("device teardown joined the cancellation")
	}, 0, true, nil)
	serveDone := directSlotServe(slot)
	waitFor(t, time.Second, "the direct slot to be running", slot.running)

	slot.setEnabled(false)
	<-cancelled
	select {
	case err := <-serveDone:
		t.Fatalf("an operator stop ended the run: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	waitFor(t, time.Second, "the direct slot to be idle", func() bool { return !slot.running() })
}

func TestDirectSlotIndexFindsTheNilEntry(t *testing.T) {
	proxy := reloadTestSettings("198.51.100.30:443", "", "")
	if index, ok := directSlotIndex([]*connect.ProxySettings{proxy}); ok || index != 0 {
		t.Fatalf("a proxies-only list must have no direct slot, got (%d, %v)", index, ok)
	}
	if index, ok := directSlotIndex([]*connect.ProxySettings{nil}); !ok || index != 0 {
		t.Fatalf("direct-only list index = (%d, %v), want (0, true)", index, ok)
	}
	if index, ok := directSlotIndex(withDirectSlot([]*connect.ProxySettings{proxy}, true)); !ok || index != 0 {
		t.Fatalf("direct slot before one proxy index = (%d, %v), want (0, true)", index, ok)
	}
	if index, ok := directSlotIndex([]*connect.ProxySettings{proxy, nil}); !ok || index != 1 {
		t.Fatalf("direct slot after one proxy index = (%d, %v), want (1, true)", index, ok)
	}
}

// Proxies are additional egress, not a replacement: a run with proxies still
// gets one direct slot when direct providing is on, and loses it only when the
// operator turns direct off.
func TestWithDirectSlotKeepsTheDirectSlotBesideProxies(t *testing.T) {
	proxyA := &connect.ProxySettings{}
	proxyB := &connect.ProxySettings{}
	cases := []struct {
		name    string
		proxies []*connect.ProxySettings
		enabled bool
		wantLen int
		wantNil bool
	}{
		{"proxies and direct on", []*connect.ProxySettings{proxyA, proxyB}, true, 3, true},
		{"proxies and direct off", []*connect.ProxySettings{proxyA}, false, 1, false},
		{"no proxies and direct off", nil, false, 1, true},
		{"no proxies and direct on", nil, true, 1, true},
	}
	for _, tc := range cases {
		got := withDirectSlot(tc.proxies, tc.enabled)
		if len(got) != tc.wantLen {
			t.Fatalf("%s: len=%d want %d", tc.name, len(got), tc.wantLen)
		}
		offset := 0
		if tc.wantNil {
			offset = 1
		}
		if index, ok := directSlotIndex(got); ok != tc.wantNil || (ok && index != 0) {
			t.Fatalf("%s: direct slot = (%d, %v), want index 0, present %v", tc.name, index, ok, tc.wantNil)
		}
		for i := range tc.proxies {
			if got[i+offset] != tc.proxies[i] {
				t.Fatalf("%s: proxy %d not at index %d", tc.name, i, i+offset)
			}
		}
	}
}

func TestDirectSlotNumberingWith540Proxies(t *testing.T) {
	proxies := make([]*connect.ProxySettings, 540)
	for i := range proxies {
		proxies[i] = &connect.ProxySettings{Address: "198.51.100.1:1080"}
	}
	providers := withDirectSlot(proxies, true)
	index, ok := directSlotIndex(providers)
	if !ok || index != 0 {
		t.Fatalf("direct slot = (%d, %v), want (0, true)", index, ok)
	}
	if got := slotSelectLabel(index, ""); got != "[direct] provider=0" {
		t.Fatalf("direct label = %q", got)
	}
	for i, proxy := range proxies {
		if providers[i+1] != proxy {
			t.Fatalf("proxy %d is not at index %d", i, i+1)
		}
	}
	if got := slotSelectLabel(1, providers[1].Address); got != "proxy[1] (198.51.100.1:1080)" {
		t.Fatalf("first proxy label = %q", got)
	}
}

// The scheduler leaves direct last, but the run launches direct before any
// proxy (run.go: launchSlot(*directLaunch) ahead of the proxy loop). The split
// is what the run uses for that order.
func TestSplitDirectLaunchStartsDirectBeforeScheduledProxies(t *testing.T) {
	p1 := &connect.ProxySettings{Address: "proxy-1"}
	p2 := &connect.ProxySettings{Address: "proxy-2"}
	p3 := &connect.ProxySettings{Address: "proxy-3"}
	// warmth reordered the proxies to original indexes 1, 0, 2; direct is last
	scheduled := []proxyLaunchSlot{
		{Index: 1, Settings: p2},
		{Index: 0, Settings: p1},
		{Index: 2, Settings: p3},
		{Index: 3, Settings: nil},
	}
	direct, proxies := splitDirectLaunch(scheduled)
	if direct == nil || direct.Index != 3 || direct.Settings != nil {
		t.Fatalf("direct = %+v, want index 3 with nil settings", direct)
	}
	wantSettings := []*connect.ProxySettings{p2, p1, p3}
	wantIndexes := []int{1, 0, 2}
	if len(proxies) != len(wantSettings) {
		t.Fatalf("proxies = %d, want %d", len(proxies), len(wantSettings))
	}
	for i, slot := range proxies {
		if slot.Settings != wantSettings[i] || slot.Index != wantIndexes[i] {
			t.Fatalf("proxy %d = (index %d, %p), want (index %d, %p)", i, slot.Index, slot.Settings, wantIndexes[i], wantSettings[i])
		}
	}
}

func TestSplitDirectLaunchWithoutDirectKeepsEveryProxy(t *testing.T) {
	p1 := &connect.ProxySettings{Address: "proxy-1"}
	direct, proxies := splitDirectLaunch([]proxyLaunchSlot{{Index: 0, Settings: p1}})
	if direct != nil {
		t.Fatalf("direct = %+v, want nil when the run has no direct slot", direct)
	}
	if len(proxies) != 1 || proxies[0].Settings != p1 {
		t.Fatalf("proxies = %+v, want the one proxy unchanged", proxies)
	}
}

func TestNetworkTokenRenewalProxyPreservesEgress(t *testing.T) {
	first := &connect.ProxySettings{Address: "first"}
	second := &connect.ProxySettings{Address: "second"}
	for _, tc := range []struct {
		name      string
		providers []*connect.ProxySettings
		want      *connect.ProxySettings
	}{
		{"direct and proxies", withDirectSlot([]*connect.ProxySettings{first, second}, true), first},
		{"proxies only", withDirectSlot([]*connect.ProxySettings{first, second}, false), first},
		{"direct only", withDirectSlot(nil, true), nil},
		{"empty", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := networkTokenRenewalProxy(tc.providers); got != tc.want {
				t.Fatalf("renewal proxy = %p, want %p", got, tc.want)
			}
		})
	}
}

// The reloader applies the operator's direct toggle and leaves the proxy pool
// alone: the direct slot is not a proxy identity and never enters the
// reloader's registry.
func TestDirectToggleThroughReloadLeavesProxiesAlone(t *testing.T) {
	fake := newDirectSlotFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := newDirectSlot(ctx, fake.launch, 0, true, nil)
	directSlotServe(slot)
	fake.waitStarted(t, 1)

	h := &reloadTestHarness{desired: []*connect.ProxySettings{
		reloadTestSettings("198.51.100.31:443", "", ""),
	}}
	r := h.reloader()
	directOn := true
	r.onReload = func() { slot.setEnabled(directOn) }

	if _, err := r.reload(); err != nil {
		t.Fatalf("first reload: %v", err)
	}
	if got := len(h.spawnedKeys()); got != 1 {
		t.Fatalf("first reload spawned %d proxies, want 1", got)
	}

	directOn = false
	if _, err := r.reload(); err != nil {
		t.Fatalf("reload after direct off: %v", err)
	}
	waitFor(t, time.Second, "the direct launch to stop", func() bool { return fake.exits.Load() == 1 })

	if got := len(h.spawnedKeys()); got != 1 {
		t.Fatalf("direct off must not start a proxy: spawned = %v", h.spawnedKeys())
	}
	if got := h.cancelledKeys(); len(got) != 0 {
		t.Fatalf("direct off must not cancel a proxy: cancelled = %v", got)
	}
	keys := r.runningKeys()
	if len(keys) != 1 {
		t.Fatalf("proxy registry = %v, want exactly the one proxy", keys)
	}
	for _, key := range keys {
		if key == directProxyKey {
			t.Fatalf("the direct slot entered the proxy registry: %v", keys)
		}
	}

	// Turning it back on through the same path starts one direct session and
	// still leaves the proxy registry untouched.
	directOn = true
	if _, err := r.reload(); err != nil {
		t.Fatalf("reload after direct on: %v", err)
	}
	fake.waitStarted(t, 2)
	waitFor(t, time.Second, "the direct slot to be running again", slot.running)
	if got := len(h.spawnedKeys()); got != 1 {
		t.Fatalf("direct on must not start a proxy: spawned = %v", h.spawnedKeys())
	}
	if got := h.cancelledKeys(); len(got) != 0 {
		t.Fatalf("direct on must not cancel a proxy: cancelled = %v", got)
	}
}

// An unreadable proxy source aborts the proxy diff, but not the operator's
// direct off: the two are independent, and the legal/abuse case cannot wait for
// a proxy file to become readable.
func TestDirectToggleAppliesWhenTheProxyReadFails(t *testing.T) {
	h := &reloadTestHarness{derr: errors.New("proxy.state is unreadable")}
	r := h.reloader()
	calls := 0
	r.onReload = func() { calls++ }

	if _, err := r.reload(); err == nil {
		t.Fatal("reload with an unreadable desired set must report the error")
	}
	if calls != 1 {
		t.Fatalf("direct hook calls = %d, want 1 before the desired-set read", calls)
	}
}

// The reported symptom, end to end: `provider direct off` writes <state>/direct
// and the reload path reads that same file. applyDirectToggle is the join, so a
// persisted off must stop the live slot and a persisted on must start it again.
func TestDirectToggleFollowsThePersistedFile(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", shortStateDir(t))
	t.Setenv("DISABLE_DIRECT_IP", "")

	fake := newDirectSlotFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := newDirectSlot(ctx, fake.launch, 0, isDirectEnabled(), nil)
	directSlotServe(slot)
	fake.waitStarted(t, 1)

	if err := writeDirectEnabled(false); err != nil {
		t.Fatalf("write the direct toggle: %v", err)
	}
	if !applyDirectToggle(slot) {
		t.Fatal("a persisted off must stop the running direct slot")
	}
	waitFor(t, time.Second, "the direct launch to stop", func() bool { return fake.exits.Load() == 1 })
	if slot.running() {
		t.Fatal("the direct slot kept running after a persisted off")
	}

	if err := writeDirectEnabled(true); err != nil {
		t.Fatalf("write the direct toggle: %v", err)
	}
	if !applyDirectToggle(slot) {
		t.Fatal("a persisted on must start the direct slot")
	}
	fake.waitStarted(t, 2)
	waitFor(t, time.Second, "the direct slot to be running again", slot.running)

	// A second reconcile of the same persisted state is a no-op.
	if applyDirectToggle(slot) {
		t.Fatal("reconciling an unchanged toggle must not change the slot")
	}
	time.Sleep(50 * time.Millisecond)
	if got := fake.starts.Load(); got != 2 {
		t.Fatalf("starts = %d, want 2 (no duplicate session)", got)
	}
}

// A persisted off at boot must park the slot: no session starts, and a later
// `direct on` starts exactly one. Without this, the boot path — which no other
// test exercises, since they all construct the slot enabled — could start a
// direct session an operator had explicitly turned off.
func TestDirectSlotBootDisabledParksUntilEnabled(t *testing.T) {
	fake := newDirectSlotFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := newDirectSlot(ctx, fake.launch, 0, false, nil)
	directSlotServe(slot)

	time.Sleep(50 * time.Millisecond)
	if got := fake.starts.Load(); got != 0 {
		t.Fatalf("a boot-disabled slot started %d session(s)", got)
	}
	if slot.running() {
		t.Fatal("a boot-disabled slot must not be running")
	}

	if !slot.setEnabled(true) {
		t.Fatal("direct on must report a change")
	}
	fake.waitStarted(t, 1)
	waitFor(t, time.Second, "the direct slot to be running", slot.running)
}

// Parking blocks in waitEnabled. If that select ever stops watching the run
// context, a direct-only provider hangs on shutdown instead of exiting.
func TestDirectSlotParkedExitsOnContextCancel(t *testing.T) {
	fake := newDirectSlotFake()
	ctx, cancel := context.WithCancel(context.Background())
	slot := newDirectSlot(ctx, fake.launch, 0, false, nil)
	serveDone := directSlotServe(slot)

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("a parked slot must exit cleanly on shutdown: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a parked direct slot did not exit on context cancellation")
	}
	if got := fake.starts.Load(); got != 0 {
		t.Fatalf("shutdown started %d session(s)", got)
	}
}

// directSlotSlowFake holds its teardown open, so a test can toggle off and on
// while the previous session is still unwinding.
type directSlotSlowFake struct {
	starts   atomic.Int32
	exits    atomic.Int32
	teardown chan struct{}
}

func (f *directSlotSlowFake) launch(ctx context.Context, index uint64) error {
	f.starts.Add(1)
	<-ctx.Done()
	<-f.teardown
	f.exits.Add(1)
	return nil
}

// An operator can turn direct off and straight back on. The second session must
// wait for the first to finish tearing down: two direct sessions at once would
// mean two providers on the same IP, which is the thing the toggle exists to
// prevent.
func TestDirectSlotRapidOffOnDoesNotOverlapSessions(t *testing.T) {
	fake := &directSlotSlowFake{teardown: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := newDirectSlot(ctx, fake.launch, 0, true, nil)
	directSlotServe(slot)

	waitFor(t, 2*time.Second, "the first direct launch to start", func() bool {
		return fake.starts.Load() == 1
	})

	if !slot.setEnabled(false) {
		t.Fatal("direct off must report a change")
	}
	if !slot.setEnabled(true) {
		t.Fatal("direct on must report a change")
	}

	// While the first session is still unwinding, no second session may start.
	time.Sleep(100 * time.Millisecond)
	if got := fake.starts.Load(); got != 1 {
		t.Fatalf("a second session started during teardown: starts = %d", got)
	}
	if got := fake.exits.Load(); got != 0 {
		t.Fatalf("teardown finished while held: exits = %d", got)
	}

	close(fake.teardown)
	waitFor(t, 2*time.Second, "the first session to finish tearing down", func() bool {
		return fake.exits.Load() == 1
	})
	waitFor(t, 2*time.Second, "the second direct launch to start", func() bool {
		return fake.starts.Load() == 2
	})
}

// A direct launch that fails while proxy slots are still serving is started
// again, so the direct path and the extender role come back without a restart.
func TestDirectSlotFailureIsRetriedWhileOtherSlotsServe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	starts := 0
	slot := newDirectSlot(ctx, func(context.Context, uint64) error {
		starts++
		if starts < 3 {
			return errors.New("direct provider refused")
		}
		cancel()
		return nil
	}, 0, true, nil)
	var waits []time.Duration
	failures := 0
	slot.othersServing = func() bool { return true }
	slot.onFailure = func(uint64, error) { failures++ }
	slot.wait = func(_ context.Context, _ <-chan struct{}, d time.Duration) { waits = append(waits, d) }

	if err := slot.serve(); err != nil {
		t.Fatalf("serve = %v", err)
	}
	if starts != 3 || failures != 2 {
		t.Fatalf("starts=%d failures=%d, want 3 and 2", starts, failures)
	}
	if len(waits) != 2 || waits[0] != directRetryBase || waits[1] != 2*directRetryBase {
		t.Fatalf("waits = %v, want a doubling backoff", waits)
	}
}

// When the last other slot ends during the backoff, the failure ends the run
// as it does for a direct-only provider.
func TestDirectSlotRetryStopsWhenNoOtherSlotIsLeft(t *testing.T) {
	boom := errors.New("direct provider refused")
	starts := 0
	others := true
	slot := newDirectSlot(context.Background(), func(context.Context, uint64) error {
		starts++
		return boom
	}, 0, true, nil)
	slot.othersServing = func() bool { return others }
	slot.wait = func(context.Context, <-chan struct{}, time.Duration) { others = false }

	if err := slot.serve(); !errors.Is(err, boom) {
		t.Fatalf("serve = %v, want the launch error", err)
	}
	if starts != 1 {
		t.Fatalf("starts = %d, want 1", starts)
	}
}

// A direct launch that panics is retried like one that returns an error, and
// the slot stays under the operator's control.
func TestDirectSlotPanicIsRetriedWhileOtherSlotsServe(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	boom := errors.New("direct launch exploded")
	starts := 0
	slot := newDirectSlot(ctx, func(context.Context, uint64) error {
		starts++
		if starts == 1 {
			panic(boom)
		}
		cancel()
		return nil
	}, 0, true, nil)
	slot.othersServing = func() bool { return true }
	var failure error
	slot.onFailure = func(_ uint64, err error) { failure = err }
	slot.wait = func(context.Context, <-chan struct{}, time.Duration) {
		if slot.running() {
			t.Error("the panicked launch still counts as running")
		}
	}
	defer func() {
		if cause := recover(); cause != nil {
			t.Fatalf("serve ended on a panic after %d start, no retry: %v", starts, cause)
		}
	}()

	if err := slot.serve(); err != nil {
		t.Fatalf("serve = %v", err)
	}
	if starts != 2 || !errors.Is(failure, boom) {
		t.Fatalf("starts=%d failure=%v, want 2 and the panic cause", starts, failure)
	}
}

// Without another slot at work a panic ends the run, as an error does.
func TestDirectSlotPanicEndsADirectOnlyRun(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	slot := newDirectSlot(context.Background(), func(context.Context, uint64) error {
		panic("direct launch exploded")
	}, 0, true, nil)
	defer func() {
		if cause := recover(); cause != nil {
			t.Fatalf("the panic left serve: %v", cause)
		}
	}()
	if err := slot.serve(); err == nil {
		t.Fatal("a panicked direct-only launch ended without an error")
	}
}
