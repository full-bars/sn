package miner

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"sync"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// proxy_slot_udp.go is the udp of one proxy slot: the endpoints its exit and
// its QUIC carriers take, and the slot's answer to "does this proxy carry udp".
//
// The answer is the shared check of proxy_udp_check.go: a STUN request through
// the proxy's udp relay, answered, whose exit address is the proxy's tcp exit.
// This file decides WHEN the check runs, what the slot carries meanwhile, and
// what it does when a check fails (owner decisions, 2026-12-09):
//   - the first check starts at slot start, not at the first flow and not at
//     the next sweep, spread by a small jitter so a fleet of hundreds never
//     probes at the same instant. The checks themselves stay bounded by the
//     store's own concurrency limit.
//   - until the first answer the slot is OPTIMISTIC: flows are carried, each
//     association is set up with a short bound, and only a small number of
//     unproven flows may be in flight per proxy (each holds a TCP connection on
//     the proxy). Past that cap a flow is refused at once, so a proxy that
//     stalls costs a few connections, not one per flow.
//   - a check that passes makes the slot carry udp. A check that fails opens the
//     circuit: the slot is tcp only at once, every association of the slot is
//     closed, and the next check waits on the backoff below. Nothing here ever
//     falls back to a socket of this host.
//   - there is no permanent refusal memory. Every failure is retried: a
//     transient failure waits 10 s doubling to 30 minutes, and a refusal that
//     names the command or its address type (SOCKS5 reply 0x07 or 0x08) starts
//     near 30 minutes and doubles to a few hours, because such a proxy can still
//     gain udp later and asking again costs one TCP connection. Both waits carry
//     jitter. A restart, or a proxy settings change that relaunches the slot,
//     starts the schedule again from the short end, and so does a stable period
//     of carrying udp: one quick pass after a drop does not, or a proxy that
//     reaps associations now and then would hold the slot at the short step.
//   - an association that fails to set up or drops opens the circuit too: it is
//     the same evidence a failed check gives, and it arrives sooner.
//
// The mechanism is ported from upstream sn proxy_slot_udp.go (556b8a47e1); the
// probe, the exit-address policy, the ipv6 rule and the log lines stay this
// tree's (proxy_udp_check.go, proxy_udp_egress.go).

const (
	// the wait before the next check after a transient failure; it doubles
	// after each failed check, up to proxySlotUdpReprobeMaxTimeout
	proxySlotUdpReprobeTimeout = 10 * time.Second
	// the longest transient wait, so a proxy that never relays udp costs little
	proxySlotUdpReprobeMaxTimeout = 30 * time.Minute
	// a refusal that names the command or the address type may be permanent for
	// this proxy, but it can still gain udp later: it is asked again, starting
	// near half an hour and doubling to a few hours
	proxySlotUdpNotSupportedReprobeTimeout    = 30 * time.Minute
	proxySlotUdpNotSupportedReprobeMaxTimeout = 3 * time.Hour
	// the spread of the first check's start after slot launch, so a fleet of
	// hundreds does not probe at the same instant
	proxySlotUdpFirstProbeJitter = 5 * time.Second
	// how many unproven flows a proxy may carry at once, before its first check
	// answers. Each holds a TCP connection on the proxy
	proxySlotUdpOptimisticFlowCap = 4
	// the bound of an unproven flow's association setup. A proxy that stalls
	// costs this much per flow, not the full relay bound
	proxySlotUdpOptimisticSetupTimeout = 3 * time.Second
	// how long a slot must carry udp before its ladders start again from the
	// short end. A proxy that reaps associations now and then cannot hold the
	// slot at the short retry step forever
	proxySlotUdpStableTimeout = 10 * time.Minute
)

// errProxySlotUdpTcpOnly is the endpoint error of a slot whose circuit is open:
// its proxy's udp check failed, or an association of the slot did.
var errProxySlotUdpTcpOnly = errors.New("the slot's proxy carries no udp now")

// errProxySlotUdpOptimisticCap is the endpoint error of a slot that is still
// optimistic and already carries its cap of unproven flows.
var errProxySlotUdpOptimisticCap = errors.New("the slot's proxy has its unproven udp flows full")

// proxySlotUdpJitter spreads a wait by up to a tenth either way, so a fleet of
// slots does not retry in lockstep. A test replaces it with the identity.
var proxySlotUdpJitter = func(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	span := d / 10
	n, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(2*span)+1))
	if err != nil {
		return d
	}
	return d - span + time.Duration(n.Int64())
}

// proxySlotUdpMode is what a slot carries.
type proxySlotUdpMode int

const (
	// no check has answered yet: flows are carried optimistically, up to the
	// cap, with a short association bound
	proxySlotUdpOptimistic proxySlotUdpMode = iota
	// udp through the proxy's relay, and tcp
	proxySlotUdpEnabled
	// the circuit is open: tcp only
	proxySlotUdpTcpOnly
)

func (self proxySlotUdpMode) String() string {
	switch self {
	case proxySlotUdpEnabled:
		return "udp"
	case proxySlotUdpTcpOnly:
		return "tcp-only"
	default:
		return "optimistic"
	}
}

// proxySlotUdpSettings is the slot's check pacing.
type proxySlotUdpSettings struct {
	// The wait before the next check after a transient failure.
	ReprobeTimeout time.Duration
	// The longest transient wait.
	ReprobeMaxTimeout time.Duration
	// The wait before the next check after a refusal that names the command or
	// the address type.
	NotSupportedReprobeTimeout time.Duration
	// The longest such wait.
	NotSupportedReprobeMaxTimeout time.Duration
	// The spread of the first check's start after slot launch.
	FirstProbeJitter time.Duration
	// How many unproven flows a slot may carry at once.
	OptimisticFlowCap int
	// The bound of an unproven flow's association setup.
	OptimisticSetupTimeout time.Duration
	// How long a slot carries udp before it checks its proxy again. A relay
	// can keep its control connections up and stop relaying datagrams, and a
	// slot that never checks again carries every flow into nothing until it
	// restarts. 0 leaves the re-check out.
	RecheckTimeout time.Duration
	// How long a slot must carry udp before its backoff ladders start again
	// from the short end. A proxy that reaps an association now and then
	// would otherwise reset the ladder on every pass and hold the slot at the
	// short step forever. 0 leaves the ladder alone, which is what a test
	// that does not exercise the reset wants.
	StableTimeout time.Duration
	// After is the run loop's wait: it delivers once after d. nil is
	// time.After. A test replaces it to drive the loop's waits on a clock it
	// controls, so backoff, circuit and re-probe are proven with no sleep.
	After func(d time.Duration) <-chan time.Time
}

// after is the run loop's wait for d. A wait of a non-positive length never
// fires, so a caller can leave a wait out by leaving its length at zero.
func (self *proxySlotUdpSettings) after(d time.Duration) <-chan time.Time {
	if d <= 0 {
		return nil
	}
	if self.After != nil {
		return self.After(d)
	}
	return time.After(d)
}

func defaultProxySlotUdpSettings() *proxySlotUdpSettings {
	return &proxySlotUdpSettings{
		ReprobeTimeout:                proxySlotUdpReprobeTimeout,
		ReprobeMaxTimeout:             proxySlotUdpReprobeMaxTimeout,
		NotSupportedReprobeTimeout:    proxySlotUdpNotSupportedReprobeTimeout,
		NotSupportedReprobeMaxTimeout: proxySlotUdpNotSupportedReprobeMaxTimeout,
		FirstProbeJitter:              proxySlotUdpFirstProbeJitter,
		OptimisticFlowCap:             proxySlotUdpOptimisticFlowCap,
		OptimisticSetupTimeout:        proxySlotUdpOptimisticSetupTimeout,
		RecheckTimeout:                proxyUDPResultTTL,
		StableTimeout:                 proxySlotUdpStableTimeout,
	}
}

// proxySlotUdpBackoff is the schedule between checks. Transient and
// not-supported failures keep separate ladders. Pure apart from the jitter.
type proxySlotUdpBackoff struct {
	settings     *proxySlotUdpSettings
	transient    time.Duration
	notSupported time.Duration
}

func newProxySlotUdpBackoff(settings *proxySlotUdpSettings) *proxySlotUdpBackoff {
	return &proxySlotUdpBackoff{
		settings:     settings,
		transient:    settings.ReprobeTimeout,
		notSupported: settings.NotSupportedReprobeTimeout,
	}
}

// next is the wait before the next check after a failure, advancing that
// failure's ladder to the next step.
func (self *proxySlotUdpBackoff) next(notSupported bool) time.Duration {
	var timeout time.Duration
	if notSupported {
		timeout = self.notSupported
		if timeout < self.settings.NotSupportedReprobeMaxTimeout {
			self.notSupported = min(2*timeout, self.settings.NotSupportedReprobeMaxTimeout)
		}
	} else {
		timeout = self.transient
		if timeout < self.settings.ReprobeMaxTimeout {
			self.transient = min(2*timeout, self.settings.ReprobeMaxTimeout)
		}
	}
	return proxySlotUdpJitter(timeout)
}

// reset starts both ladders again from the short end, for a slot that carries
// udp again.
func (self *proxySlotUdpBackoff) reset() {
	self.transient = self.settings.ReprobeTimeout
	self.notSupported = self.settings.NotSupportedReprobeTimeout
}

// proxySlotUdp is the udp of one proxy slot. Safe for concurrent use.
type proxySlotUdp struct {
	ctx           context.Context
	cancel        context.CancelFunc
	proxySettings *connect.ProxySettings
	settings      *proxySlotUdpSettings
	store         *proxyUDPCheckStore
	// told of each change of what the slot carries, with its cause and the
	// wait before the next check (0 for none); called by the run loop alone,
	// never under a lock
	report func(mode proxySlotUdpMode, cause error, retry time.Duration)
	// an association of the slot failed or dropped, and the slot became tcp
	// only: the run loop reports it and checks again
	failures chan error
	done     chan struct{}

	stateLock sync.Mutex
	mode      proxySlotUdpMode
	// the verdict behind mode
	verdict   proxyUDPStatus
	lastCause error
	closed    bool
	// the endpoints the slot handed out and that are not closed yet
	endpoints map[*slotUdpEndpoint]bool
	// the endpoints handed out while the check was unknown, which the cap counts
	unproven map[*slotUdpEndpoint]bool
}

// newProxySlotUdp is the udp of the slot of `proxySettings`. A nil store is the
// process-wide check store; a nil settings is defaultProxySlotUdpSettings.
func newProxySlotUdp(
	ctx context.Context,
	proxySettings *connect.ProxySettings,
	settings *proxySlotUdpSettings,
	store *proxyUDPCheckStore,
	report func(mode proxySlotUdpMode, cause error, retry time.Duration),
) *proxySlotUdp {
	if settings == nil {
		settings = defaultProxySlotUdpSettings()
	}
	if store == nil {
		store = globalProxyUDPCheck
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	slotUdp := &proxySlotUdp{
		ctx:           cancelCtx,
		cancel:        cancel,
		proxySettings: proxySettings,
		settings:      settings,
		store:         store,
		report:        report,
		failures:      make(chan error, 1),
		done:          make(chan struct{}),
		mode:          proxySlotUdpOptimistic,
		verdict:       proxyUDPUnknown,
		endpoints:     map[*slotUdpEndpoint]bool{},
		unproven:      map[*slotUdpEndpoint]bool{},
	}
	// A fresh rejection the store already holds closes the slot's circuit
	// before the first flow, so no datagram goes through a known bad exit
	// while the slot waits for its jittered first check. A proxy without a
	// fresh result keeps the optimistic start. The read does not block.
	if cached, ok := store.priorResult(proxySettings.Key(), time.Now()); ok && !proxyUDPAllowsUdp(cached.Status) {
		cause := cached.Err
		if cause == nil {
			cause = errProxySlotUdpTcpOnly
		}
		verdict := cached.Status
		slotUdp.openCircuit(nil, cause, &verdict)
	}
	goSafe("proxy-slot-udp", slotUdp.run)
	return slotUdp
}

// currentMode is what the slot carries now, and the verdict behind it.
func (self *proxySlotUdp) currentMode() (proxySlotUdpMode, proxyUDPStatus) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.mode, self.verdict
}

// openPacketConn is the slot's packet endpoint: an unconnected udp endpoint
// through the proxy's relay, else the refusal. While the check is unknown it is
// carried optimistically up to the cap; once the circuit opens it is refused.
// Nothing is dialed here; the endpoint sets its association up on first use.
func (self *proxySlotUdp) openPacketConn(ctx context.Context) (net.PacketConn, error) {
	packetConn, _, err := self.admit(ctx)
	return packetConn, err
}

// admit is openPacketConn that also returns the verdict of the same locked
// decision that refused or admitted the endpoint, so a refusal is named for
// the state that caused it and not for an earlier read.
func (self *proxySlotUdp) admit(ctx context.Context) (net.PacketConn, proxyUDPStatus, error) {
	self.stateLock.Lock()
	verdict := self.verdict
	if self.closed || self.ctx.Err() != nil {
		self.stateLock.Unlock()
		return nil, verdict, errProxySlotUdpTcpOnly
	}
	mode := self.mode
	setupTimeout := time.Duration(0)
	switch mode {
	case proxySlotUdpTcpOnly:
		self.stateLock.Unlock()
		return nil, verdict, errProxySlotUdpTcpOnly
	case proxySlotUdpOptimistic:
		if cap := self.settings.OptimisticFlowCap; 0 < cap && cap <= len(self.unproven) {
			self.stateLock.Unlock()
			return nil, verdict, errProxySlotUdpOptimisticCap
		}
		setupTimeout = self.settings.OptimisticSetupTimeout
	}
	var endpoint *slotUdpEndpoint
	endpoint = newSlotUdpEndpoint(ctx, self.proxySettings, setupTimeout, self.endpointFailed, func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.endpoints, endpoint)
		delete(self.unproven, endpoint)
	})
	// the slot ending ends every endpoint it handed out
	endpoint.holdUntil(self.ctx)
	self.endpoints[endpoint] = true
	if mode == proxySlotUdpOptimistic {
		self.unproven[endpoint] = true
	}
	self.stateLock.Unlock()
	return endpoint, verdict, nil
}

// packetConnFactory is the slot's packet endpoint as the provider carrier's
// H3PacketConnFactory and connect's packet endpoint: one unconnected endpoint
// per dial, counted into the slot's bandwidth when the run has a tracker.
func (self *proxySlotUdp) packetConnFactory(bw *bandwidth.ProxyBandwidth, proxyAddr string) func(context.Context) (net.PacketConn, error) {
	return func(ctx context.Context) (net.PacketConn, error) {
		packetConn, err := self.openPacketConn(ctx)
		if err != nil {
			return nil, err
		}
		if bw != nil {
			return bandwidth.NewPacketConn(packetConn, bw, proxyAddr), nil
		}
		return packetConn, nil
	}
}

// dialUdp is the slot's datagram dial: an endpoint through the proxy's relay
// connected to one destination, or the refusal. It is the PacketDial seam of
// the slot's provider dial settings.
func (self *proxySlotUdp) dialUdp(ctx context.Context, network string, addr string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	destination, err := proxiedUdpDestination(network, addr)
	if err != nil {
		if errors.Is(err, errProxiedUdpIpv6Refused) {
			proxiedUdpRefusals.note(self.proxySettings, proxiedUdpRefusalIpv6)
		}
		return nil, err
	}
	packetConn, verdict, err := self.admit(ctx)
	if err != nil {
		if errors.Is(err, errProxySlotUdpOptimisticCap) {
			// a proxy with no answer yet and its cap full: refused, never queued
			return nil, err
		}
		self.noteRefusal(verdict)
		return nil, self.refusalError(verdict, err)
	}
	return &proxiedUdpConn{
		relayed:     packetConn,
		destination: destination,
	}, nil
}

// refusalError names why the slot refused a flow, in the terms the refusal
// counts and the log lines use.
func (self *proxySlotUdp) refusalError(verdict proxyUDPStatus, err error) error {
	if errors.Is(err, errProxySlotUdpOptimisticCap) {
		return err
	}
	switch verdict {
	case proxyUDPNoRelay:
		return errProxiedUdpNoRelay
	case proxyUDPExitMismatch:
		return errProxiedUdpExitMismatch
	}
	return errProxySlotUdpTcpOnly
}

func (self *proxySlotUdp) noteRefusal(verdict proxyUDPStatus) {
	switch verdict {
	case proxyUDPNoRelay:
		proxiedUdpRefusals.note(self.proxySettings, proxiedUdpRefusalNoRelay)
	case proxyUDPExitMismatch:
		proxiedUdpRefusals.note(self.proxySettings, proxiedUdpRefusalExitMismatch)
	}
}

// One of the slot's associations failed to set up or dropped: the circuit
// opens at once, with every association closed, and the run loop checks again.
func (self *proxySlotUdp) endpointFailed(failed *slotUdpEndpoint, cause error) {
	// the failure is published with the opening, under the lock, so a check
	// that passes in between cannot close the circuit and leave the event
	// behind
	self.stateLock.Lock()
	endpoints := self.openCircuitLocked(failed, cause, nil)
	if endpoints != nil {
		select {
		case self.failures <- cause:
		default:
		}
	}
	self.stateLock.Unlock()
	if endpoints == nil {
		return
	}
	proxiedUdpRefusals.note(self.proxySettings, proxiedUdpRefusalAssociation)
	for _, endpoint := range endpoints {
		endpoint.Close()
	}
}

// setTcpOnly opens the circuit, returning its endpoints to close, or nil when
// it was already open. A failure reported by an endpoint the slot no longer
// holds is stale: that association was closed by an earlier opening, so it
// says nothing about the circuit now. failed is nil for a failed check.
func (self *proxySlotUdp) setTcpOnly(failed *slotUdpEndpoint, cause error) []*slotUdpEndpoint {
	return self.openCircuit(failed, cause, nil)
}

// openCircuit is setTcpOnly that can publish the check's verdict with the
// mode, in one step, so a flow never sees tcp-only with the old verdict.
func (self *proxySlotUdp) openCircuit(failed *slotUdpEndpoint, cause error, verdict *proxyUDPStatus) []*slotUdpEndpoint {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.openCircuitLocked(failed, cause, verdict)
}

// openCircuitLocked is openCircuit for a caller that holds stateLock.
func (self *proxySlotUdp) openCircuitLocked(failed *slotUdpEndpoint, cause error, verdict *proxyUDPStatus) []*slotUdpEndpoint {
	if failed != nil && !self.endpoints[failed] {
		return nil
	}
	if verdict != nil {
		self.verdict = *verdict
	}
	if cause != nil {
		self.lastCause = cause
	}
	if self.mode == proxySlotUdpTcpOnly {
		return nil
	}
	self.mode = proxySlotUdpTcpOnly
	endpoints := make([]*slotUdpEndpoint, 0, len(self.endpoints))
	for endpoint := range self.endpoints {
		endpoints = append(endpoints, endpoint)
	}
	clear(self.endpoints)
	clear(self.unproven)
	return endpoints
}

// setMode sets the mode a check came to, reporting whether it changed.
func (self *proxySlotUdp) setMode(mode proxySlotUdpMode, verdict proxyUDPStatus, cause error) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if cause != nil {
		self.lastCause = cause
	}
	self.verdict = verdict
	if mode == proxySlotUdpEnabled {
		// every flow carried so far is proven by the check
		clear(self.unproven)
	}
	if self.mode == mode {
		return false
	}
	self.mode = mode
	return true
}

// run checks the proxy from slot start, carries udp while a check passes, and
// checks again on the backoff after a failure.
func (self *proxySlotUdp) run() {
	defer close(self.done)
	backoff := newProxySlotUdpBackoff(self.settings)
	// false when the slot ends
	wait := func(timeout time.Duration) bool {
		timer := self.settings.after(timeout)
		if timer == nil {
			<-self.ctx.Done()
			return false
		}
		select {
		case <-self.ctx.Done():
			return false
		case <-timer:
			return true
		}
	}

	// applyVerdict is what a check's answer means for the slot. announce is
	// false for a check that repeats the verdict the slot already had. It
	// returns the wait before the next check after a failure, and 0 for a
	// pass, so a failure spends exactly one backoff step and the retry the
	// operator reads is the retry the loop waits.
	applyVerdict := func(result proxyUDPResult, announce bool) (retry time.Duration) {
		if proxyUDPAllowsUdp(result.Status) {
			// The ladders are not reset here: a pass right after a failure is
			// exactly what a proxy that reaps associations gives, and resetting
			// on it would hold the slot at the short step forever. The reset
			// waits for a stable period of carrying udp (enabled branch).
			changed := self.setMode(proxySlotUdpEnabled, result.Status, nil)
			if announce || changed {
				self.notify(proxySlotUdpEnabled, nil, 0)
			}
			return 0
		}
		// a failed check opens the circuit, and every association it carried
		// goes with it
		// a verdict restored from the persisted state carries no error
		cause := result.Err
		if cause == nil {
			cause = errProxySlotUdpTcpOnly
		}
		verdict := result.Status
		endpoints := self.openCircuit(nil, cause, &verdict)
		for _, endpoint := range endpoints {
			endpoint.Close()
		}
		timeout := backoff.next(socks5UdpRefusalHolds(result.Err))
		if announce {
			self.notify(proxySlotUdpTcpOnly, cause, timeout)
		}
		return timeout
	}

	// the first check starts at slot start, spread across the fleet
	if firstProbeWait := proxySlotUdpJitter(self.settings.FirstProbeJitter); 0 < firstProbeWait {
		if !wait(firstProbeWait) {
			return
		}
	}
	// the first check may answer from the store's own window; every retry after
	// a failure asks the proxy again
	force := false
	for {
		// the check runs in this goroutine, never in a flow's
		checkCtx := self.ctx
		// a failure already waiting means the relay failed after the last
		// answer the store holds, so a cached pass must not stand
		if force || len(self.failures) > 0 {
			checkCtx = withForceCheck(self.ctx)
		}
		force = true
		result := self.store.Check(checkCtx, self.proxySettings, time.Now())
		if self.ctx.Err() != nil {
			return
		}
		retry := applyVerdict(result, true)
		if proxyUDPAllowsUdp(result.Status) {
			// udp is carried: wait for the slot to end, for an association
			// to fail and open the circuit, or for the next re-check. A relay
			// can keep its control connections up and stop relaying
			// datagrams, so carrying without ever checking again would send
			// every flow into nothing for the life of the slot.
			recheck := self.settings.after(proxySlotUdpJitter(self.settings.RecheckTimeout))
			// a ladder reset needs a stable period of carrying udp, not one
			// quick pass after a drop
			stable := self.settings.after(self.settings.StableTimeout)
			var cause error
			recheckDue := false
			for {
				select {
				case <-self.ctx.Done():
					return
				case cause = <-self.failures:
					// The failure that opens the circuit sets tcp-only before
					// it is sent, so a failure seen while the slot still
					// carries udp was recorded while the check was unknown,
					// and this check then passed: the check is the newer
					// answer, and reporting tcp-only for it would be wrong and
					// would spend a step.
					if mode, _ := self.currentMode(); mode == proxySlotUdpEnabled {
						continue
					}
				case <-stable:
					// the slot has carried udp long enough
					stable = nil
					backoff.reset()
					continue
				case <-recheck:
					recheckDue = true
				}
				break
			}
			if recheckDue {
				// asks the proxy again, from the top of the loop
				continue
			}
			// endpointFailed opened the circuit
			timeout := backoff.next(socks5UdpRefusalHolds(cause))
			self.notify(proxySlotUdpTcpOnly, cause, timeout)
			if !wait(timeout) {
				return
			}
			continue
		}
		// the circuit is open: wait this failure's ladder step, the same one
		// the report named
		if !wait(retry) {
			return
		}
	}
}

func (self *proxySlotUdp) notify(mode proxySlotUdpMode, cause error, retry time.Duration) {
	if self.report != nil {
		self.report(mode, cause, retry)
	}
}

// close ends the check and every association of the slot, and refuses the
// endpoint from now on.
func (self *proxySlotUdp) close() {
	self.cancel()
	<-self.done
	endpoints := func() []*slotUdpEndpoint {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.closed = true
		endpoints := make([]*slotUdpEndpoint, 0, len(self.endpoints))
		for endpoint := range self.endpoints {
			endpoints = append(endpoints, endpoint)
		}
		clear(self.endpoints)
		clear(self.unproven)
		return endpoints
	}()
	for _, endpoint := range endpoints {
		endpoint.Close()
	}
}

// proxyUDPAllowsUdp is whether a verdict lets a slot carry udp: a relay that
// works and exits where tcp does (ok), or one that works but whose tcp exit
// could not be learned (unknown, which is still the proxy's own address).
func proxyUDPAllowsUdp(status proxyUDPStatus) bool {
	return status == proxyUDPOK || status == proxyUDPUnknown
}

// slotUdpEndpoint is one flow's udp endpoint through the slot's proxy. Its
// socks5 association is set up on the first read or write, so opening it never
// contacts the proxy; an endpoint closed unused never reaches it. It lives on
// the owner's dial context, and its association lives exactly as long as its
// control connection.
type slotUdpEndpoint struct {
	ctx           context.Context
	proxySettings *connect.ProxySettings
	// the bound of the association's setup; 0 uses proxiedUdpRelayDialTimeout
	setupTimeout time.Duration
	// told once when the association fails to set up or drops, not when the
	// endpoint is closed on purpose; nil for none
	onFailure func(*slotUdpEndpoint, error)
	// told once when the endpoint closes, for any reason; nil for none
	onClose func()

	setupOnce  sync.Once
	packetConn net.PacketConn
	setupErr   error

	stateLock     sync.Mutex
	closed        bool
	readDeadline  time.Time
	writeDeadline time.Time

	closeOnce sync.Once
	// cancels a setup that is still dialing, so closing the endpoint ends it
	// at once; nil outside a setup
	cancelSetup context.CancelFunc
	// withdraws the close that the slot ending starts, so a closed endpoint is
	// not held by the slot's context; nil until it is set
	stopContextClose func() bool
}

func newSlotUdpEndpoint(ctx context.Context, proxySettings *connect.ProxySettings, setupTimeout time.Duration, onFailure func(*slotUdpEndpoint, error), onClose func()) *slotUdpEndpoint {
	if setupTimeout <= 0 {
		setupTimeout = proxiedUdpRelayDialTimeout
	}
	return &slotUdpEndpoint{
		ctx:           ctx,
		proxySettings: proxySettings,
		setupTimeout:  setupTimeout,
		onFailure:     onFailure,
		onClose:       onClose,
	}
}

// setup opens the association on first use and returns it, or the error it
// failed with.
func (self *slotUdpEndpoint) setup() (net.PacketConn, error) {
	self.setupOnce.Do(func() {
		self.stateLock.Lock()
		closed := self.closed
		self.stateLock.Unlock()
		if closed {
			self.setupErr = net.ErrClosed
			return
		}
		// the association's connect and handshake are bounded, as the stream
		// path bounds its proxy dials
		ctx, cancel := context.WithTimeout(self.ctx, self.setupTimeout)
		defer cancel()
		self.stateLock.Lock()
		if self.closed {
			self.stateLock.Unlock()
			self.setupErr = net.ErrClosed
			return
		}
		self.cancelSetup = cancel
		self.stateLock.Unlock()
		packetConn, err := dialSocks5UDPNotify(
			ctx,
			self.proxySettings.Network,
			self.proxySettings.Address,
			self.proxySettings.Auth,
			self.fail,
		)
		if err != nil {
			self.stateLock.Lock()
			closed := self.closed
			self.stateLock.Unlock()
			if closed {
				// the endpoint closed during the dial: not the proxy's failure
				self.setupErr = net.ErrClosed
				return
			}
			// the raw error carries the address the dialer was given, which a
			// malformed proxy entry can make the userinfo-bearing text itself
			self.setupErr = proxiedUdpRelayDialError(self.proxySettings, err)
			self.fail(self.setupErr)
			return
		}
		// the endpoint can be closed while the association is being set up,
		// and a close then sees no packetConn to close. Publish under the
		// lock, and close the new association instead of keeping one that
		// nothing owns: it holds a control connection on the proxy, a relay
		// socket and the drop watcher.
		self.stateLock.Lock()
		if self.closed {
			self.stateLock.Unlock()
			packetConn.Close()
			self.setupErr = net.ErrClosed
			return
		}
		self.packetConn = packetConn
		// the deadlines set while the association was being set up, applied
		// under the same lock so a later SetDeadline cannot be overtaken
		if !self.readDeadline.IsZero() {
			packetConn.SetReadDeadline(self.readDeadline)
		}
		if !self.writeDeadline.IsZero() {
			packetConn.SetWriteDeadline(self.writeDeadline)
		}
		self.stateLock.Unlock()
	})
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.packetConn, self.setupErr
}

// fail tells the slot the association failed or dropped, unless the endpoint
// was closed on purpose or its slot ended.
func (self *slotUdpEndpoint) fail(err error) {
	self.stateLock.Lock()
	closed := self.closed
	self.stateLock.Unlock()
	if closed || self.ctx.Err() != nil || self.onFailure == nil {
		return
	}
	self.onFailure(self, err)
}

func (self *slotUdpEndpoint) ReadFrom(p []byte) (int, net.Addr, error) {
	packetConn, err := self.setup()
	if err != nil {
		return 0, nil, err
	}
	return packetConn.ReadFrom(p)
}

func (self *slotUdpEndpoint) WriteTo(p []byte, addr net.Addr) (int, error) {
	packetConn, err := self.setup()
	if err != nil {
		return 0, err
	}
	return packetConn.WriteTo(p, addr)
}

// holdUntil closes the endpoint when ctx ends. The stop function is kept under
// the endpoint's lock, the lock Close reads it with.
func (self *slotUdpEndpoint) holdUntil(ctx context.Context) {
	stop := context.AfterFunc(ctx, func() {
		self.Close()
	})
	self.stateLock.Lock()
	if self.closed {
		self.stateLock.Unlock()
		stop()
		return
	}
	self.stopContextClose = stop
	self.stateLock.Unlock()
}

func (self *slotUdpEndpoint) Close() error {
	self.closeOnce.Do(func() {
		self.stateLock.Lock()
		self.closed = true
		packetConn := self.packetConn
		stopContextClose := self.stopContextClose
		self.stopContextClose = nil
		cancelSetup := self.cancelSetup
		self.cancelSetup = nil
		self.stateLock.Unlock()
		if stopContextClose != nil {
			stopContextClose()
		}
		if cancelSetup != nil {
			cancelSetup()
		}
		if packetConn != nil {
			packetConn.Close()
		}
		if self.onClose != nil {
			self.onClose()
		}
	})
	return nil
}

// LocalAddr is the relay socket's address, or an unspecified one before the
// association is up.
func (self *slotUdpEndpoint) LocalAddr() net.Addr {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.packetConn == nil {
		return &net.UDPAddr{}
	}
	return self.packetConn.LocalAddr()
}

func (self *slotUdpEndpoint) SetDeadline(t time.Time) error {
	if err := self.SetReadDeadline(t); err != nil {
		return err
	}
	return self.SetWriteDeadline(t)
}

func (self *slotUdpEndpoint) SetReadDeadline(t time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return net.ErrClosed
	}
	self.readDeadline = t
	if self.packetConn != nil {
		return self.packetConn.SetReadDeadline(t)
	}
	return nil
}

func (self *slotUdpEndpoint) SetWriteDeadline(t time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return net.ErrClosed
	}
	self.writeDeadline = t
	if self.packetConn != nil {
		return self.packetConn.SetWriteDeadline(t)
	}
	return nil
}

// proxySlotUdpSettings is the udp check pacing of this run's proxy slots.
func (self providerRunSettings) proxySlotUdpSettings() *proxySlotUdpSettings {
	if self.proxyUdp != nil {
		return self.proxyUdp
	}
	return defaultProxySlotUdpSettings()
}

// proxySlotUdpLogCause is the part of a failure the operator log may carry.
// A raw dial error can quote the proxy address, so only the slot's own
// reasons and the SOCKS5 replies are written as they are, and every other
// error is written as its failure class. The raw error still picks the retry
// ladder.
func proxySlotUdpLogCause(cause error) string {
	var replyErr *socks5ReplyError
	switch {
	case cause == nil:
		return "unknown"
	case errors.Is(cause, errProxySlotUdpTcpOnly), errors.Is(cause, errProxySlotUdpOptimisticCap), errors.Is(cause, errSocks5NoAcceptableMethod):
		return cause.Error()
	case errors.As(cause, &replyErr):
		return replyErr.Error()
	default:
		class := dialFailureClass(cause)
		if class == "dial error" {
			return "check failed"
		}
		return class
	}
}

// reportProxySlotUdp tells the person running the provider what a proxy slot
// carries now: one line, and one diagnostics record. The proxy's address names
// the slot; its credentials are never written.
func reportProxySlotUdp(output *providerDiagnostics, index uint64, proxySettings *connect.ProxySettings, mode proxySlotUdpMode, cause error, retry time.Duration) {
	switch mode {
	case proxySlotUdpEnabled:
		tlog("[proxy][udp] slot=%s udp goes through the proxy (SOCKS5 UDP ASSOCIATE)\n", providerSlotDisplay(proxySettings))
		if output != nil {
			output.observe(providerProxyUdpEnabled, index, true, nil, 0, nil)
		}
	case proxySlotUdpTcpOnly:
		next := "the proxy is checked again"
		if 0 < retry {
			next = fmt.Sprintf("the proxy is checked again in %s", retry)
		}
		tlog("[proxy][udp] slot=%s tcp only, no udp: %s (%s)\n", providerSlotDisplay(proxySettings), proxySlotUdpLogCause(cause), next)
		if output != nil {
			output.observe(providerProxyUdpTcpOnly, index, true, cause, retry, nil)
		}
	}
}
