package miner

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// testProxySlotUdpSettings is a slot's pacing with no jitter and short waits, so
// a test never sleeps on the production schedule.
func testProxySlotUdpSettings() *proxySlotUdpSettings {
	return &proxySlotUdpSettings{
		ReprobeTimeout:                10 * time.Millisecond,
		ReprobeMaxTimeout:             40 * time.Millisecond,
		NotSupportedReprobeTimeout:    10 * time.Millisecond,
		NotSupportedReprobeMaxTimeout: 40 * time.Millisecond,
		FirstProbeJitter:              0,
		OptimisticFlowCap:             proxySlotUdpOptimisticFlowCap,
		OptimisticSetupTimeout:        proxySlotUdpOptimisticSetupTimeout,
	}
}

// testSlotUdp is a slot udp manager for a test, with its verdict settled before
// it is returned: the check starts at slot start, so the helper waits for the
// optimistic window to end.
func testSlotUdp(t *testing.T, proxySettings *connect.ProxySettings) *proxySlotUdp {
	t.Helper()
	slotUdp := newTestSlotUdp(t, proxySettings)
	if slotUdp != nil {
		waitSlotUdpChecked(t, slotUdp)
	}
	return slotUdp
}

// newTestSlotUdp is a slot udp manager whose first check has not answered yet.
func newTestSlotUdp(t *testing.T, proxySettings *connect.ProxySettings) *proxySlotUdp {
	t.Helper()
	return newTestSlotUdpWith(t, proxySettings, testProxySlotUdpSettings(), globalProxyUDPCheck, nil)
}

// newTestSlotUdpWith is a slot udp manager with the given pacing, check store
// and report sink. The slot ends with the test.
func newTestSlotUdpWith(
	t *testing.T,
	proxySettings *connect.ProxySettings,
	settings *proxySlotUdpSettings,
	store *proxyUDPCheckStore,
	report func(mode proxySlotUdpMode, cause error, retry time.Duration),
) *proxySlotUdp {
	t.Helper()
	if proxySettings == nil {
		return nil
	}
	slotUdp := newProxySlotUdp(context.Background(), proxySettings, settings, store, report)
	t.Cleanup(slotUdp.close)
	return slotUdp
}

// waitSlotUdpChecked waits for the slot's first check to end.
func waitSlotUdpChecked(t *testing.T, slotUdp *proxySlotUdp) (proxySlotUdpMode, proxyUDPStatus) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mode, verdict := slotUdp.currentMode()
		if mode != proxySlotUdpOptimistic {
			return mode, verdict
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot's udp check never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

// proxiedUdpSettingsWithSlotUdp is a proxied exit's udp settings around a slot
// manager whose check has not answered yet, built the way
// providerSlotDialSettings builds them for a slot.
func proxiedUdpSettingsWithSlotUdp(t *testing.T, proxySettings *connect.ProxySettings, slotUdp *proxySlotUdp) *connect.UdpBufferSettings {
	t.Helper()
	dialContextSettings := providerSlotDialSettings(nil, proxySettings, &bandwidth.ProxyBandwidth{}, proxySettings.Address, slotUdp)
	udpSettings := connect.DefaultLocalUserNatSettings().UdpBufferSettings
	udpSettings.ProxySettings = proxySettings
	udpSettings.DialContextSettings = dialContextSettings
	return udpSettings
}

// identityJitter makes a slot's waits exact for a test, and restores the real
// jitter when the test ends.
func identityJitter(t *testing.T) {
	t.Helper()
	previous := proxySlotUdpJitter
	proxySlotUdpJitter = func(d time.Duration) time.Duration { return d }
	t.Cleanup(func() { proxySlotUdpJitter = previous })
}

// slotUdpTestClock is a slot's wait clock with no real time. The run loop parks
// on a wait that the test releases, so backoff, circuit and re-probe are proven
// step by step without a sleep. Only the test goroutine reads Now; the run loop
// only registers waits.
type slotUdpTestClock struct {
	mu     sync.Mutex
	now    time.Duration
	seq    uint64
	timers []*slotUdpTestTimer
	// waits registered up to here are abandoned: the loop took another path
	mark    uint64
	pending *slotUdpTestTimer
	// signalled when a wait is registered, so WaitFor never spins
	signal chan struct{}
}

type slotUdpTestTimer struct {
	seq uint64
	at  time.Duration
	ch  chan time.Time
}

func newSlotUdpTestClock() *slotUdpTestClock {
	return &slotUdpTestClock{signal: make(chan struct{}, 1)}
}

// After registers the run loop's next wait on this clock.
func (self *slotUdpTestClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	self.mu.Lock()
	self.seq += 1
	self.timers = append(self.timers, &slotUdpTestTimer{seq: self.seq, at: self.now + d, ch: ch})
	self.mu.Unlock()
	select {
	case self.signal <- struct{}{}:
	default:
	}
	return ch
}

// Now is the clock's present, for a test that relates a probe to the waits.
func (self *slotUdpTestClock) Now() time.Duration {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.now
}

// Mark forgets every wait registered so far, so WaitFor waits for the one the
// run loop parks on next. A test that drops an association while the loop is
// waiting on a re-check or a stable period needs it: those waits are abandoned
// when the drop takes the loop down another path.
func (self *slotUdpTestClock) Mark() {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.mark = self.seq
}

// WaitFor waits for the run loop to register the wait it parks on next and
// returns that wait's length from the present.
func (self *slotUdpTestClock) WaitFor(t *testing.T) time.Duration {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		self.mu.Lock()
		var newest *slotUdpTestTimer
		for _, timer := range self.timers {
			if self.mark < timer.seq && (newest == nil || newest.seq < timer.seq) {
				newest = timer
			}
		}
		if newest != nil {
			self.mark = newest.seq
			self.pending = newest
			wait := newest.at - self.now
			self.mu.Unlock()
			return wait
		}
		self.mu.Unlock()
		select {
		case <-self.signal:
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot parked on no wait within %s", 5*time.Second)
		}
	}
}

// Fire releases the wait WaitFor reported and moves the clock to it.
func (self *slotUdpTestClock) Fire(t *testing.T) time.Duration {
	t.Helper()
	self.mu.Lock()
	timer := self.pending
	if timer == nil {
		self.mu.Unlock()
		t.Fatalf("the slot has no wait to release")
	}
	self.pending = nil
	for i, candidate := range self.timers {
		if candidate == timer {
			self.timers = append(self.timers[:i], self.timers[i+1:]...)
			break
		}
	}
	self.now = timer.at
	self.mark = timer.seq
	self.mu.Unlock()
	timer.ch <- time.Time{}
	return self.now
}

// slotUdpReport is one report of the slot's run loop.
type slotUdpReport struct {
	mode  proxySlotUdpMode
	cause error
	retry time.Duration
}

// slotUdpReports is a report sink and the channel its reports arrive on.
func slotUdpReports() (chan slotUdpReport, func(proxySlotUdpMode, error, time.Duration)) {
	reports := make(chan slotUdpReport, 64)
	report := func(mode proxySlotUdpMode, cause error, retry time.Duration) {
		reports <- slotUdpReport{mode: mode, cause: cause, retry: retry}
	}
	return reports, report
}

// nextSlotUdpReport is the slot's next report, failing the test if none comes.
func nextSlotUdpReport(t *testing.T, reports <-chan slotUdpReport) slotUdpReport {
	t.Helper()
	select {
	case report := <-reports:
		return report
	case <-time.After(5 * time.Second):
		t.Fatalf("the slot reported nothing")
		return slotUdpReport{}
	}
}
