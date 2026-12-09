package miner

import (
	"context"
	"errors"
	"fmt"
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
// This file only decides WHEN the check runs and what the slot does with the
// answer:
//   - a verdict already remembered for the proxy is used at once; otherwise the
//     first datagram a flow asks for starts the check, detached, and that flow
//     is refused at once. The slot never makes a flow wait for the proxy, and
//     never probes a proxy that carries no udp traffic.
//   - while the verdict admits udp, every endpoint sets its socks5 association
//     up on first use (socks5_udp.go), so the nat, which opens a flow's socket
//     under its udp buffer mutex (connect ip.go), never waits there on the
//     proxy either.
//   - an association that fails to set up or drops makes the slot tcp only at
//     once, closes every association of the slot, and starts the next check:
//     after 10 s, doubling to 30 minutes. A refusal that holds for the proxy
//     settings (command or address type not supported, not allowed, credentials
//     refused) is asked again only by a restart.
//   - nothing here ever falls back to a socket of this host. A refused flow is
//     an error, and the nat answers the client with an unreachable.
//
// The mechanism is ported from upstream sn proxy_slot_udp.go (556b8a47e1); the
// probe, the exit-address policy and the log lines stay this tree's
// (proxy_udp_check.go, proxy_udp_egress.go).

const (
	// the wait before the next check after a failure that may pass later; it
	// doubles after each failed check, up to proxySlotUdpReprobeMaxTimeout
	proxySlotUdpReprobeTimeout = 10 * time.Second
	// the longest wait between checks, so a proxy that never relays udp costs
	// little
	proxySlotUdpReprobeMaxTimeout = 30 * time.Minute
)

// errProxySlotUdpTcpOnly is the endpoint error of a slot that carries tcp only
// now, whether because its proxy was refused, its association failed, or the
// first check has not finished.
var errProxySlotUdpTcpOnly = errors.New("the slot's proxy carries no udp now")

// proxySlotUdpMode is what a slot carries.
type proxySlotUdpMode int

const (
	// the first check has not ended: tcp only
	proxySlotUdpChecking proxySlotUdpMode = iota
	// udp through the proxy's relay, and tcp
	proxySlotUdpEnabled
	// tcp only
	proxySlotUdpTcpOnly
)

func (self proxySlotUdpMode) String() string {
	switch self {
	case proxySlotUdpEnabled:
		return "udp"
	case proxySlotUdpTcpOnly:
		return "tcp-only"
	default:
		return "checking"
	}
}

// proxySlotUdpSettings is the slot's check pacing.
type proxySlotUdpSettings struct {
	// The wait before the next check after a failure that may pass later.
	// Non-positive checks no more after a failure.
	ReprobeTimeout time.Duration
	// The longest wait between checks. Non-positive keeps the wait at
	// ReprobeTimeout.
	ReprobeMaxTimeout time.Duration
}

func defaultProxySlotUdpSettings() *proxySlotUdpSettings {
	return &proxySlotUdpSettings{
		ReprobeTimeout:    proxySlotUdpReprobeTimeout,
		ReprobeMaxTimeout: proxySlotUdpReprobeMaxTimeout,
	}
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
	// a flow asked for an endpoint and there is no verdict yet
	demand chan struct{}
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
		demand:        make(chan struct{}, 1),
		failures:      make(chan error, 1),
		done:          make(chan struct{}),
		mode:          proxySlotUdpChecking,
		verdict:       proxyUDPUnknown,
		endpoints:     map[*slotUdpEndpoint]bool{},
	}
	go slotUdp.run()
	return slotUdp
}

// mode is what the slot carries now, and the verdict behind it.
func (self *proxySlotUdp) currentMode() (proxySlotUdpMode, proxyUDPStatus) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.mode, self.verdict
}

// openPacketConn is the slot's packet endpoint: an unconnected udp endpoint
// through the proxy's relay while the slot carries udp, else the refusal.
// Nothing is dialed here; the endpoint sets its association up on first use.
func (self *proxySlotUdp) openPacketConn(ctx context.Context) (net.PacketConn, error) {
	self.stateLock.Lock()
	if self.closed {
		self.stateLock.Unlock()
		return nil, errProxySlotUdpTcpOnly
	}
	if self.mode != proxySlotUdpEnabled {
		checking := self.mode == proxySlotUdpChecking
		self.stateLock.Unlock()
		if checking {
			// the first flow of a proxy with no verdict starts the check
			self.demandCheck()
		}
		return nil, errProxySlotUdpTcpOnly
	}
	var endpoint *slotUdpEndpoint
	endpoint = newSlotUdpEndpoint(ctx, self.proxySettings, self.endpointFailed, func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.endpoints, endpoint)
	})
	// the slot ending ends every endpoint it handed out
	endpoint.stopContextClose = context.AfterFunc(self.ctx, func() {
		endpoint.Close()
	})
	self.endpoints[endpoint] = true
	self.stateLock.Unlock()
	return endpoint, nil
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
	mode, verdict := self.currentMode()
	if mode != proxySlotUdpEnabled {
		if mode == proxySlotUdpChecking {
			// the first flow of a proxy with no verdict starts the check
			self.demandCheck()
		}
		self.noteRefusal(verdict)
		return nil, self.refusalError(verdict)
	}
	packetConn, err := self.openPacketConn(ctx)
	if err != nil {
		self.noteRefusal(verdict)
		return nil, err
	}
	return &proxiedUdpConn{
		relayed:     packetConn,
		destination: destination,
	}, nil
}

// refusalError names why the slot refused a flow, in the terms the refusal
// counts and the log lines use.
func (self *proxySlotUdp) refusalError(verdict proxyUDPStatus) error {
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

// demandCheck asks the run loop for a check, without waiting for it.
func (self *proxySlotUdp) demandCheck() {
	select {
	case self.demand <- struct{}{}:
	default:
	}
}

// One of the slot's associations failed to set up or dropped: the slot is tcp
// only at once, with every association closed, and the run loop checks again.
func (self *proxySlotUdp) endpointFailed(cause error) {
	endpoints := self.setTcpOnly(cause)
	if endpoints == nil {
		return
	}
	proxiedUdpRefusals.note(self.proxySettings, proxiedUdpRefusalAssociation)
	for _, endpoint := range endpoints {
		endpoint.Close()
	}
	select {
	case self.failures <- cause:
	default:
	}
}

// Makes a slot that carries udp tcp only, returning its endpoints to close, or
// nil when it carried no udp.
func (self *proxySlotUdp) setTcpOnly(cause error) []*slotUdpEndpoint {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.mode != proxySlotUdpEnabled {
		return nil
	}
	self.mode = proxySlotUdpTcpOnly
	if cause != nil {
		self.lastCause = cause
	}
	endpoints := make([]*slotUdpEndpoint, 0, len(self.endpoints))
	for endpoint := range self.endpoints {
		endpoints = append(endpoints, endpoint)
	}
	clear(self.endpoints)
	return endpoints
}

// Sets the mode a check came to, reporting whether it changed.
func (self *proxySlotUdp) setMode(mode proxySlotUdpMode, verdict proxyUDPStatus, cause error) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if cause != nil {
		self.lastCause = cause
	}
	self.verdict = verdict
	if self.mode == mode {
		return false
	}
	self.mode = mode
	return true
}

// run checks the proxy when a flow needs it, carries udp while the verdict
// admits it, and checks again after a failure that may pass later.
func (self *proxySlotUdp) run() {
	defer close(self.done)
	reprobeTimeout := self.settings.ReprobeTimeout
	// the wait before the next check, which doubles up to the cap;
	// non-positive checks no more
	nextReprobeTimeout := func() time.Duration {
		timeout := reprobeTimeout
		if timeout < self.settings.ReprobeMaxTimeout {
			reprobeTimeout = min(2*timeout, self.settings.ReprobeMaxTimeout)
		}
		return timeout
	}
	// false when the slot ends, or when it checks no more
	wait := func(timeout time.Duration) bool {
		if timeout <= 0 {
			<-self.ctx.Done()
			return false
		}
		select {
		case <-self.ctx.Done():
			return false
		case <-time.After(timeout):
			return true
		}
	}
	waitForDemand := func() bool {
		select {
		case <-self.ctx.Done():
			return false
		case <-self.demand:
			return true
		}
	}

	// the wait before the next check of a slot that carries tcp only; 0 means
	// the refusal holds and only a restart asks again
	tcpOnlyWait := time.Duration(0)

	// applyVerdict is what a verdict means for the slot. announce is false for
	// a check that repeats the verdict the slot already had.
	applyVerdict := func(result proxyUDPResult, announce bool) {
		if proxyUDPAllowsUdp(result.Status) {
			changed := self.setMode(proxySlotUdpEnabled, result.Status, nil)
			reprobeTimeout = self.settings.ReprobeTimeout
			if announce || changed {
				self.notify(proxySlotUdpEnabled, nil, 0)
			}
			return
		}
		timeout := nextReprobeTimeout()
		if proxyUDPRefusalHolds(result) {
			// asked again only by a restart
			timeout = 0
		}
		tcpOnlyWait = timeout
		// a verdict restored from the persisted state carries no error
		cause := result.Err
		if cause == nil {
			cause = errProxySlotUdpTcpOnly
		}
		changed := self.setMode(proxySlotUdpTcpOnly, result.Status, cause)
		if announce || changed || timeout <= 0 {
			self.notify(proxySlotUdpTcpOnly, cause, max(0, timeout))
		}
	}

	// a verdict already remembered for the proxy is used without a check, so a
	// proxy the h3 gate already probed at launch carries udp at once
	checkDue := false
	if result, ok := self.store.cached(self.proxySettings.Key()); ok && self.store.fresh(self.proxySettings.Key(), time.Now()) {
		applyVerdict(result, true)
	}

	for {
		if checkDue {
			// the check runs in this goroutine, never in a flow's
			result := self.store.Check(self.ctx, self.proxySettings, time.Now())
			if self.ctx.Err() != nil {
				return
			}
			applyVerdict(result, true)
			checkDue = false
			continue
		}
		mode, _ := self.currentMode()
		switch mode {
		case proxySlotUdpEnabled:
			// udp is carried: wait for the slot to end, or for an association
			// to fail and make the slot tcp only
			var cause error
			select {
			case <-self.ctx.Done():
				return
			case cause = <-self.failures:
			}
			// endpointFailed made the slot tcp only
			self.store.invalidate(self.proxySettings.Key())
			timeout := nextReprobeTimeout()
			tcpOnlyWait = timeout
			self.notify(proxySlotUdpTcpOnly, cause, max(0, timeout))
			if !wait(timeout) {
				return
			}
			checkDue = true
		case proxySlotUdpTcpOnly:
			// a cached verdict, or one already reported: wait it out, then
			// ask again
			if !wait(tcpOnlyWait) {
				return
			}
			checkDue = true
		default:
			// the first flow of a proxy with no verdict asks for one
			if !waitForDemand() {
				return
			}
			checkDue = true
		}
	}
}

func (self *proxySlotUdp) notify(mode proxySlotUdpMode, cause error, retry time.Duration) {
	if self.report != nil {
		self.report(mode, cause, retry)
	}
}

// Ends the check and every association of the slot, and refuses the endpoint
// from now on.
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

// proxyUDPRefusalHolds is whether asking the proxy again gets the same answer:
// a refusal that names the command, the address type, the proxy's rules or the
// credentials. A silent relay, a timeout or a dropped association may pass.
func proxyUDPRefusalHolds(result proxyUDPResult) bool {
	return result.Status == proxyUDPNoRelay && socks5UdpRefusalHolds(result.Err)
}

// slotUdpEndpoint is one flow's udp endpoint through the slot's proxy. Its
// socks5 association is set up on the first read or write, so opening it never
// contacts the proxy; an endpoint closed unused never reaches it. It lives on
// the slot's context, and its association lives exactly as long as its control
// connection.
type slotUdpEndpoint struct {
	ctx           context.Context
	proxySettings *connect.ProxySettings
	// told once when the association fails to set up or drops, not when the
	// endpoint is closed on purpose; nil for none
	onFailure func(error)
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
	// withdraws the close that the slot ending starts, so a closed endpoint is
	// not held by the slot's context; nil until it is set
	stopContextClose func() bool
}

func newSlotUdpEndpoint(ctx context.Context, proxySettings *connect.ProxySettings, onFailure func(error), onClose func()) *slotUdpEndpoint {
	return &slotUdpEndpoint{
		ctx:           ctx,
		proxySettings: proxySettings,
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
		readDeadline := self.readDeadline
		writeDeadline := self.writeDeadline
		self.stateLock.Unlock()
		if closed {
			self.setupErr = net.ErrClosed
			return
		}
		// the association's connect and handshake are bounded, as the stream
		// path bounds its proxy dials
		ctx, cancel := context.WithTimeout(self.ctx, proxiedUdpRelayDialTimeout)
		defer cancel()
		packetConn, err := dialSocks5UDPNotify(
			ctx,
			self.proxySettings.Network,
			self.proxySettings.Address,
			self.proxySettings.Auth,
			self.fail,
		)
		if err != nil {
			// the raw error carries the address the dialer was given, which a
			// malformed proxy entry can make the userinfo-bearing text itself
			self.setupErr = proxiedUdpRelayDialError(self.proxySettings, err)
			self.fail(self.setupErr)
			return
		}
		self.packetConn = packetConn
		// the deadlines set while the association was being set up
		if !readDeadline.IsZero() {
			self.packetConn.SetReadDeadline(readDeadline)
		}
		if !writeDeadline.IsZero() {
			self.packetConn.SetWriteDeadline(writeDeadline)
		}
	})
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
	self.onFailure(err)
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

func (self *slotUdpEndpoint) Close() error {
	self.closeOnce.Do(func() {
		self.stateLock.Lock()
		self.closed = true
		packetConn := self.packetConn
		stopContextClose := self.stopContextClose
		self.stopContextClose = nil
		self.stateLock.Unlock()
		if stopContextClose != nil {
			stopContextClose()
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
		next := "a restart of the provider checks the proxy again"
		if 0 < retry {
			next = fmt.Sprintf("the proxy is checked again in %s", retry)
		}
		tlog("[proxy][udp] slot=%s tcp only, no udp: %v (%s)\n", providerSlotDisplay(proxySettings), cause, next)
		if output != nil {
			output.observe(providerProxyUdpTcpOnly, index, true, cause, retry, nil)
		}
	}
}
