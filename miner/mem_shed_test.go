package miner

import (
	"testing"
	"time"
)

var shedT0 = time.Unix(2_000_000, 0)

// pressured is an input with the heap over its limit and a host signal.
func pressured(now time.Time, running int, frac float64) memShedInput {
	return memShedInput{Now: now, LiveFrac: frac, HostSignal: true, Running: running, Acting: true}
}

// One signal alone never sheds, however long it lasts.
func TestMemShedNeedsBothSignals(t *testing.T) {
	var st memShedState
	for i := 0; i < 40; i++ {
		now := shedT0.Add(time.Duration(i) * time.Minute)
		heapOnly := memShedInput{Now: now, LiveFrac: 1.5, HostSignal: false, Running: 1000, Acting: true}
		if a := memShedDecide(&st, heapOnly); a.Kind != "none" {
			t.Fatalf("minute %d: heap over the limit with a calm host acted: %+v", i, a)
		}
	}
	var st2 memShedState
	for i := 0; i < 40; i++ {
		now := shedT0.Add(time.Duration(i) * time.Minute)
		hostOnly := memShedInput{Now: now, LiveFrac: 0.5, HostSignal: true, Running: 1000, Acting: true}
		if a := memShedDecide(&st2, hostOnly); a.Kind != "none" {
			t.Fatalf("minute %d: host pressure with a small heap acted: %+v", i, a)
		}
	}
}

// The first step waits for the sustain time, is sized to reach 0.9 of the limit at
// most 5 percent of the pool, and the next waits for the step interval.
func TestMemShedStepsAfterSustainAndRespectsInterval(t *testing.T) {
	var st memShedState
	if a := memShedDecide(&st, pressured(shedT0, 2000, 1.2)); a.Kind != "none" {
		t.Fatalf("acted at once: %+v", a)
	}
	if a := memShedDecide(&st, pressured(shedT0.Add(9*time.Minute), 2000, 1.2)); a.Kind != "none" {
		t.Fatalf("acted before the sustain time: %+v", a)
	}
	a := memShedDecide(&st, pressured(shedT0.Add(10*time.Minute), 2000, 1.2))
	if a.Kind != "shed" || a.Step != 100 || a.Cap != 1900 {
		t.Fatalf("first step = %+v, want shed 100 to cap 1900 (5 percent)", a)
	}
	// 0.3 over per proxy 0.0006 = 500 proxies needed, but the step stays at 5 percent.
	if a := memShedDecide(&st, pressured(shedT0.Add(12*time.Minute), 1900, 1.1)); a.Kind != "none" {
		t.Fatalf("a second step came before the step interval: %+v", a)
	}
	a = memShedDecide(&st, pressured(shedT0.Add(15*time.Minute), 1900, 1.1))
	if a.Kind != "shed" || a.Cap >= 1900 {
		t.Fatalf("second step = %+v, want a lower cap", a)
	}
}

// The step is 5 percent of the pool, and at least one proxy.
func TestMemShedStepSize(t *testing.T) {
	for running, want := range map[int]int{1000: 50, 5000: 250, 333: 17, 60: 3, 10: 1} {
		var st memShedState
		memShedDecide(&st, pressured(shedT0, running, 1.05))
		a := memShedDecide(&st, pressured(shedT0.Add(11*time.Minute), running, 1.05))
		if running == 60 || running == 10 {
			continue // below the floor, covered by the floor test
		}
		if a.Kind != "shed" || a.Step != want {
			t.Errorf("running %d: %+v, want a step of %d", running, a, want)
		}
	}
}

// The cap never goes below the floor, and a day never sheds more than 30 percent
// of where it started.
func TestMemShedFloorAndBudget(t *testing.T) {
	var st memShedState
	memShedDecide(&st, pressured(shedT0, 52, 1.3))
	if a := memShedDecide(&st, pressured(shedT0.Add(11*time.Minute), 52, 1.3)); a.Kind != "floor" {
		t.Fatalf("a step to below 50 proxies = %+v, want floor", a)
	}

	var b memShedState
	now := shedT0
	memShedDecide(&b, pressured(now, 1000, 1.5))
	running := 1000
	var last memShedAction
	for i := 0; i < 20; i++ {
		now = now.Add(11 * time.Minute)
		last = memShedDecide(&b, pressured(now, running, 1.5*float64(running)/1000))
		if last.Kind == "shed" {
			running = last.Cap
		}
		if last.Kind == "budget" {
			break
		}
	}
	if last.Kind != "budget" {
		t.Fatalf("a day of steps never hit the budget: %+v", last)
	}
	if running < 700 {
		t.Fatalf("shed down to %d, more than 30 percent of 1000", running)
	}
}

// A step that frees too little stops the shed for an hour.
func TestMemShedStopsWhenAStepFreesLittle(t *testing.T) {
	var st memShedState
	memShedDecide(&st, pressured(shedT0, 1000, 1.4))
	a := memShedDecide(&st, pressured(shedT0.Add(11*time.Minute), 1000, 1.4))
	if a.Kind != "shed" {
		t.Fatalf("setup: %+v", a)
	}
	// 5 minutes later the heap has not moved even though proxies were parked.
	a = memShedDecide(&st, pressured(shedT0.Add(17*time.Minute), 950, 1.4))
	if a.Kind != "blocked" {
		t.Fatalf("a step that freed nothing was followed by %+v, want blocked", a)
	}
	if a := memShedDecide(&st, pressured(shedT0.Add(40*time.Minute), 950, 1.4)); a.Kind != "none" {
		t.Fatalf("acted during the block: %+v", a)
	}
	if a := memShedDecide(&st, pressured(shedT0.Add(80*time.Minute), 950, 1.4)); a.Kind != "shed" {
		t.Fatalf("did not resume after the block: %+v", a)
	}
}

// A step that succeeds and brings the heap below the limit retires its progress
// reading, so a later unrelated pressure episode sheds instead of blocking.
func TestMemShedRetiresProgressWhenPressureClears(t *testing.T) {
	var st memShedState
	memShedDecide(&st, pressured(shedT0, 1000, 1.05))
	a := memShedDecide(&st, pressured(shedT0.Add(11*time.Minute), 1000, 1.05))
	if a.Kind != "shed" {
		t.Fatalf("first step = %+v, want shed", a)
	}
	// Pressure clears: heap drops to 0.70.
	if a := memShedDecide(&st, memShedInput{Now: shedT0.Add(16 * time.Minute), LiveFrac: 0.70, HostSignal: false, Running: 950, Acting: true}); a.Kind != "none" {
		t.Fatalf("calm tick = %+v, want none", a)
	}
	// A later episode arrives at 1.10 and sustains for 10+ minutes. It must shed,
	// not compare against the old 1.05 reading and block.
	memShedDecide(&st, pressured(shedT0.Add(30*time.Minute), 950, 1.10))
	a = memShedDecide(&st, pressured(shedT0.Add(41*time.Minute), 950, 1.10))
	if a.Kind != "shed" {
		t.Fatalf("later episode = %+v, want shed (old step measurement should be retired)", a)
	}
}

// In shadow mode there is no real effect, so the progress check does not apply and
// the virtual ladder continues from its own cap.
func TestMemShedShadowLadderContinues(t *testing.T) {
	var st memShedState
	in := func(now time.Time) memShedInput {
		x := pressured(now, 2000, 1.3)
		x.Acting = false
		return x
	}
	memShedDecide(&st, in(shedT0))
	a := memShedDecide(&st, in(shedT0.Add(11*time.Minute)))
	b := memShedDecide(&st, in(shedT0.Add(17*time.Minute)))
	if a.Kind != "shed" || b.Kind != "shed" || b.Cap >= a.Cap {
		t.Fatalf("shadow ladder = %+v then %+v, want two lower caps", a, b)
	}
}

// A calm host lets the pool regrow in small steps up to 90 percent of the level it
// started from, not back to it, and the cap expires a day after the last step.
func TestMemShedRegrowsToTheCeilingAndExpires(t *testing.T) {
	var st memShedState
	now := shedT0
	memShedDecide(&st, pressured(now, 1000, 1.3))
	running := 1000
	for i := 0; i < 3; i++ { // three steps: 950, 902, 856
		now = now.Add(11 * time.Minute)
		a := memShedDecide(&st, pressured(now, running, 1.3*float64(running)/1000))
		if a.Kind != "shed" {
			t.Fatalf("step %d = %+v", i, a)
		}
		running = a.Cap
	}
	if st.Cap != 856 || st.StartLevel != 1000 {
		t.Fatalf("cap %d start %d after three steps, want 856 and 1000", st.Cap, st.StartLevel)
	}
	calm := func(at time.Time, r int) memShedInput {
		return memShedInput{Now: at, LiveFrac: 0.6, HostSignal: false, Running: r, Acting: true}
	}
	now = now.Add(20 * time.Minute)
	if a := memShedDecide(&st, calm(now, 856)); a.Kind != "none" {
		t.Fatalf("regrew before the calm time: %+v", a)
	}
	now = now.Add(31 * time.Minute)
	a := memShedDecide(&st, calm(now, 856))
	if a.Kind != "regrow" || a.Cap != 876 {
		t.Fatalf("regrow = %+v, want cap 876 (2 percent of 1000)", a)
	}
	for i := 0; i < 5; i++ {
		now = now.Add(31 * time.Minute)
		a = memShedDecide(&st, calm(now, a.Cap))
	}
	if st.Cap != 900 {
		t.Fatalf("cap = %d after long calm, want the ceiling 900", st.Cap)
	}
	if a.Kind != "none" {
		t.Fatalf("regrew past the ceiling: %+v", a)
	}
	// A day after the last step the cap expires.
	if a := memShedDecide(&st, calm(shedT0.Add(11*time.Minute*3+25*time.Hour), 900)); a.Kind != "expire" {
		t.Fatalf("after a day = %+v, want expire", a)
	}
}

// A thrash escalation freezes the shed.
func TestMemShedFrozenByThrash(t *testing.T) {
	var st memShedState
	for i := 0; i < 30; i++ {
		in := pressured(shedT0.Add(time.Duration(i)*time.Minute), 1000, 1.5)
		in.Frozen = true
		if a := memShedDecide(&st, in); a.Kind != "none" {
			t.Fatalf("acted while frozen: %+v", a)
		}
	}
}

// Frozen ticks still update OverSince and CalmSince so a stale timestamp from
// before a freeze cannot trigger an immediate shed or regrow once unfrozen.
func TestMemShedFrozenUpdatesSustainTimestamps(t *testing.T) {
	// Stale OverSince cleared during a frozen calm tick.
	st := memShedState{OverSince: shedT0}
	calmFrozen := memShedInput{Now: shedT0.Add(5 * time.Minute), LiveFrac: 0.6, HostSignal: false, Running: 1000, Frozen: true, Acting: true}
	if a := memShedDecide(&st, calmFrozen); a.Kind != "none" {
		t.Fatalf("frozen calm = %+v, want none", a)
	}
	if a := memShedDecide(&st, pressured(shedT0.Add(12*time.Minute), 1000, 1.3)); a.Kind != "none" {
		t.Fatalf("acted immediately after freeze on stale OverSince: %+v", a)
	}

	// Stale CalmSince cleared during a frozen over tick.
	st2 := memShedState{Cap: 850, StartLevel: 1000, ExpiresAt: shedT0.Add(24 * time.Hour), CalmSince: shedT0}
	overFrozen := pressured(shedT0.Add(15*time.Minute), 850, 1.2)
	overFrozen.Frozen = true
	if a := memShedDecide(&st2, overFrozen); a.Kind != "none" {
		t.Fatalf("frozen over = %+v, want none", a)
	}
	calm := memShedInput{Now: shedT0.Add(35 * time.Minute), LiveFrac: 0.6, HostSignal: false, Running: 850, Acting: true}
	if a := memShedDecide(&st2, calm); a.Kind != "none" {
		t.Fatalf("regrew immediately after freeze on stale CalmSince: %+v", a)
	}
}

func TestMemShedModeParsing(t *testing.T) {
	for in, want := range map[string]memShedModeKind{"off": memShedOff, "shadow": memShedShadow, "ON": memShedOn} {
		if got, ok := parseMemShedMode(in); !ok || got != want {
			t.Errorf("parse %q = %v %v", in, got, ok)
		}
	}
	if _, ok := parseMemShedMode("maybe"); ok {
		t.Error("maybe was accepted")
	}
	t.Cleanup(func() { globalProxyControlState.clear("mem_shed") })
	globalProxyControlState.clear("mem_shed")
	if memShedMode() != memShedShadow {
		t.Fatalf("the default mode is not shadow")
	}
	if _, ok := activeMemShedCap(shedT0); ok {
		t.Fatalf("shadow mode returned a standing cap")
	}
}

// Switching from shadow to on resets any virtual cap and progress state built in
// shadow mode (and persists the reset), while a restart in mode on preserves a
// real standing cap.
func TestMemShedShadowToOnResetsVirtualCapAndKeepsRealCapOnRestart(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	prevControl := globalControlState
	globalControlState = nil
	t.Cleanup(func() { globalControlState = prevControl })
	t.Cleanup(func() {
		globalProxyControlState.clear("mem_shed")
		memShedMu.Lock()
		memShedLive = memShedState{}
		memShedLoaded = false
		memShedMu.Unlock()
	})
	memShedMu.Lock()
	memShedLive = memShedState{}
	memShedLoaded = false
	memShedMu.Unlock()

	// 1. Build a virtual cap in shadow mode and persist it.
	globalProxyControlState.set("mem_shed", "shadow")
	memShedMu.Lock()
	memShedDecide(&memShedLive, memShedInput{Now: shedT0, LiveFrac: 1.3, HostSignal: true, Running: 1000, Acting: false})
	a := memShedDecide(&memShedLive, memShedInput{Now: shedT0.Add(11 * time.Minute), LiveFrac: 1.3, HostSignal: true, Running: 1000, Acting: false})
	if a.Kind != "shed" || memShedLive.Cap != 950 {
		memShedMu.Unlock()
		t.Fatalf("shadow setup = %+v cap=%d, want shed 950", a, memShedLive.Cap)
	}
	memShedSaveLocked()
	memShedMu.Unlock()

	// 2. Switch to on: activeMemShedCap must NOT expose the virtual 950 cap, and
	// must reset and persist the cleared state.
	globalProxyControlState.set("mem_shed", "on")
	if capVal, ok := activeMemShedCap(shedT0.Add(12 * time.Minute)); ok {
		t.Fatalf("activeMemShedCap after shadow->on = (%d, true), want (0, false)", capVal)
	}
	// Simulate reload from disk: virtual cap must still be gone.
	memShedMu.Lock()
	memShedLive = memShedState{}
	memShedLoaded = false
	memShedMu.Unlock()
	if capVal, ok := activeMemShedCap(shedT0.Add(13 * time.Minute)); ok {
		t.Fatalf("activeMemShedCap after reload = (%d, true), want (0, false)", capVal)
	}

	// 3. Build a REAL cap in on mode, persist it, and simulate a restart in on mode.
	memShedMu.Lock()
	memShedDecide(&memShedLive, pressured(shedT0.Add(20*time.Minute), 1000, 1.3))
	a = memShedDecide(&memShedLive, pressured(shedT0.Add(31*time.Minute), 1000, 1.3))
	if a.Kind != "shed" || memShedLive.Cap != 950 {
		memShedMu.Unlock()
		t.Fatalf("real setup = %+v cap=%d, want shed 950", a, memShedLive.Cap)
	}
	memShedSaveLocked()
	// Simulate restart.
	memShedLive = memShedState{}
	memShedLoaded = false
	memShedMu.Unlock()

	if capVal, ok := activeMemShedCap(shedT0.Add(35 * time.Minute)); !ok || capVal != 950 {
		t.Fatalf("activeMemShedCap after restart in mode on = (%d, %v), want (950, true)", capVal, ok)
	}
}

// A thrash escalation freezes mem-shed only for a short window (memShedStepEvery)
// after the escalation, not for the entire 24-hour thrash cap hold.
func TestMemShedThrashFreezeWindow(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	if err := recordThrashEscalation(600, shedT0); err != nil {
		t.Fatalf("recordThrashEscalation: %v", err)
	}
	if !memShedFrozenByThrash(shedT0.Add(2 * time.Minute)) {
		t.Fatalf("expected freeze 2m after escalation")
	}
	later := shedT0.Add(memShedStepEvery + time.Minute)
	if _, active := activeThrashCap(later); !active {
		t.Fatalf("expected thrash cap to still be active at +%v", memShedStepEvery+time.Minute)
	}
	if memShedFrozenByThrash(later) {
		t.Fatalf("still frozen after %v, want unfrozen while thrash cap holds", memShedStepEvery+time.Minute)
	}
}
