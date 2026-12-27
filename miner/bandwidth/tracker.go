// Package bandwidth provides connection wrappers that count bytes for billing.
// It wraps both TCP (net.Conn) and UDP (net.PacketConn) at the provider's
// DialContextSettings boundary, feeding the same ProxyBandwidth counters
// regardless of transport protocol (H1/TCP or H3/QUIC/UDP).
//
// DESIGN ADAPTATION (v2026 migration):
// The fork tracked bandwidth by wrapping net.Conn inside connect's package
// via trackedConn in net.go. This worked for H1/TCP but made H3/UDP traffic
// invisible to billing (zero bytes reported). v2026 exposes DialContextSettings
// with two seams: DialContext (TCP streams) and PacketConnFactory (UDP sockets).
// By wrapping both seams at the provider boundary, we get byte counting for
// both H1 and H3 without forking connect itself. The tradeoff is slightly less
// granularity (we can't see errors deep inside connect internals) but we stay
// on upstream's public API surface.
package bandwidth

import (
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// ProxyBandwidth holds per-proxy atomic byte counters and session tracking.
// Safe for concurrent use from multiple goroutines and transport paths.
type ProxyBandwidth struct {
	TotalRx, TotalTx, BillableRx, BillableTx atomic.Uint64
	// The IPv6 counters are written only for IPv6 traffic, so the IPv4 figure
	// is the matching base counter minus the IPv6 one. A reader clamps that
	// difference at zero; the IPv4 path pays no extra atomic add.
	TotalRxV6, TotalTxV6       atomic.Uint64
	BillableRxV6, BillableTxV6 atomic.Uint64
	// inherited* track bytes added to the raw counters from persisted seeds or
	// hot-swap catch-up flushes. Cumulative readers (/metrics and snapshot
	// totals) read the raw counters; process-local readers (rate and direction
	// samplers) subtract these offsets so a catch-up jump never registers as
	// new traffic.
	inheritedBillableRx atomic.Uint64
	inheritedBillableTx atomic.Uint64
	inheritedTotalRx    atomic.Uint64
	inheritedTotalTx    atomic.Uint64
	// The same for the IPv6 counters.
	inheritedBillableRxV6 atomic.Uint64
	inheritedBillableTxV6 atomic.Uint64
	inheritedTotalRxV6    atomic.Uint64
	inheritedTotalTxV6    atomic.Uint64
	// ContractUsedIngress and ContractUsedEgress are the bytes the platform
	// contracts have used, summed from the engine's per-contract accounting
	// (ContractStatsObserver). Ingress is the receive-side contracts (traffic
	// from the clients), egress the send-side ones. This is the number the
	// platform settles on, kept as a cross-check against billable, which is
	// counted from the relay packets.
	ContractUsedIngress, ContractUsedEgress atomic.Uint64
	Clients                                 atomic.Int64
	LatencyNs                               atomic.Int64
	SocksLatencyNs                          atomic.Int64

	// trafficMu pairs a base counter with its IPv6 counter for readers: a
	// writer that credits both takes it, and a reader that takes the base
	// before the credit and the IPv6 counter after it could see IPv6 bytes
	// above the matching base.
	trafficMu sync.Mutex

	mu            sync.Mutex
	sessions      map[any]time.Time
	presenceSince time.Time
	lastActivity  time.Time
}

// WithTrafficUpdate groups related traffic counter changes into one update.
// The callback must not call a snapshot or another traffic update.
func (self *ProxyBandwidth) WithTrafficUpdate(update func()) {
	self.trafficMu.Lock()
	defer self.trafficMu.Unlock()
	update()
}

// addTraffic credits count to the base counter and, for IPv6 traffic, to the
// matching IPv6 counter. Only the IPv6 pair takes trafficMu: an IPv4 credit is
// a single atomic add, so a reader sees it either whole or not at all, and the
// IPv4 path stays free of the lock. Callers that credit several counters from
// one reading wrap the group in WithTrafficUpdate themselves.
func (self *ProxyBandwidth) addTraffic(base, v6 *atomic.Uint64, count uint64, isV6 bool) {
	if !isV6 {
		base.Add(count)
		return
	}
	self.WithTrafficUpdate(func() {
		base.Add(count)
		v6.Add(count)
	})
}

// TrafficLanes is one counter's cumulative byte figures, one per quantity and
// direction, each with its IPv6 share. A reader derives the IPv4 figure from
// the base minus the IPv6 one, clamped at zero.
type TrafficLanes struct {
	BillableRx, BillableTx     uint64
	TotalRx, TotalTx           uint64
	BillableRxV6, BillableTxV6 uint64
	TotalRxV6, TotalTxV6       uint64
}

// TrafficLanes reads every counter once, with each base and IPv6 pair read
// together: an IPv6 credit writes both under trafficMu, so a reader that took
// a base before the credit and its IPv6 counter after it would place IPv6
// bytes above the matching base and derive a negative IPv4 figure.
func (bw *ProxyBandwidth) TrafficLanes() TrafficLanes {
	if bw == nil {
		return TrafficLanes{}
	}
	var lanes TrafficLanes
	bw.WithTrafficUpdate(func() {
		lanes = TrafficLanes{
			BillableRx:   bw.BillableRx.Load(),
			BillableTx:   bw.BillableTx.Load(),
			TotalRx:      bw.TotalRx.Load(),
			TotalTx:      bw.TotalTx.Load(),
			BillableRxV6: bw.BillableRxV6.Load(),
			BillableTxV6: bw.BillableTxV6.Load(),
			TotalRxV6:    bw.TotalRxV6.Load(),
			TotalTxV6:    bw.TotalTxV6.Load(),
		}
	})
	return lanes
}

func subtractInherited(counter, inherited uint64) uint64 {
	if counter <= inherited {
		return 0
	}
	return counter - inherited
}

// RecordInherited records bytes that were added to the cumulative counters from
// a persisted seed or a hot-swap catch-up flush. Callers updating the raw
// counters and calling RecordInherited concurrently with LocalBytes or
// LocalTrafficLanes should group both inside WithTrafficUpdate.
func (bw *ProxyBandwidth) RecordInherited(billableRx, billableTx, totalRx, totalTx uint64) {
	if bw == nil {
		return
	}
	bw.inheritedBillableRx.Add(billableRx)
	bw.inheritedBillableTx.Add(billableTx)
	bw.inheritedTotalRx.Add(totalRx)
	bw.inheritedTotalTx.Add(totalTx)
}

// RecordInheritedV6 is RecordInherited for the IPv6 part of those bytes.
func (bw *ProxyBandwidth) RecordInheritedV6(billableRx, billableTx, totalRx, totalTx uint64) {
	if bw == nil {
		return
	}
	bw.inheritedBillableRxV6.Add(billableRx)
	bw.inheritedBillableTxV6.Add(billableTx)
	bw.inheritedTotalRxV6.Add(totalRx)
	bw.inheritedTotalTxV6.Add(totalTx)
}

// ReportLanes is TrafficLanes with the base counters cumulative and the IPv6
// counters process-local: the process-wide IPv6 series leave restored bytes out.
func (bw *ProxyBandwidth) ReportLanes() TrafficLanes {
	if bw == nil {
		return TrafficLanes{}
	}
	var lanes TrafficLanes
	bw.WithTrafficUpdate(func() {
		lanes = TrafficLanes{
			BillableRx: bw.BillableRx.Load(),
			BillableTx: bw.BillableTx.Load(),
			TotalRx:    bw.TotalRx.Load(),
			TotalTx:    bw.TotalTx.Load(),
		}
		bw.localV6(&lanes)
	})
	return lanes
}

// localV6 sets the IPv6 fields of lanes to this process's own bytes. The caller
// holds trafficMu.
func (bw *ProxyBandwidth) localV6(lanes *TrafficLanes) {
	lanes.BillableRxV6 = subtractInherited(bw.BillableRxV6.Load(), bw.inheritedBillableRxV6.Load())
	lanes.BillableTxV6 = subtractInherited(bw.BillableTxV6.Load(), bw.inheritedBillableTxV6.Load())
	lanes.TotalRxV6 = subtractInherited(bw.TotalRxV6.Load(), bw.inheritedTotalRxV6.Load())
	lanes.TotalTxV6 = subtractInherited(bw.TotalTxV6.Load(), bw.inheritedTotalTxV6.Load())
}

// LocalBytes returns the process-local byte counters for this record, excluding
// totals inherited from persisted seeds or hot-swap catch-up, floored at zero.
func (bw *ProxyBandwidth) LocalBytes() (billableRx, billableTx, totalRx, totalTx uint64) {
	if bw == nil {
		return 0, 0, 0, 0
	}
	bw.WithTrafficUpdate(func() {
		billableRx = subtractInherited(bw.BillableRx.Load(), bw.inheritedBillableRx.Load())
		billableTx = subtractInherited(bw.BillableTx.Load(), bw.inheritedBillableTx.Load())
		totalRx = subtractInherited(bw.TotalRx.Load(), bw.inheritedTotalRx.Load())
		totalTx = subtractInherited(bw.TotalTx.Load(), bw.inheritedTotalTx.Load())
	})
	return billableRx, billableTx, totalRx, totalTx
}

// LocalTrafficLanes returns the process-local TrafficLanes for this record,
// subtracting inherited bytes with a floor at zero.
func (bw *ProxyBandwidth) LocalTrafficLanes() TrafficLanes {
	if bw == nil {
		return TrafficLanes{}
	}
	var lanes TrafficLanes
	bw.WithTrafficUpdate(func() {
		lanes = TrafficLanes{
			BillableRx: subtractInherited(bw.BillableRx.Load(), bw.inheritedBillableRx.Load()),
			BillableTx: subtractInherited(bw.BillableTx.Load(), bw.inheritedBillableTx.Load()),
			TotalRx:    subtractInherited(bw.TotalRx.Load(), bw.inheritedTotalRx.Load()),
			TotalTx:    subtractInherited(bw.TotalTx.Load(), bw.inheritedTotalTx.Load()),
		}
		bw.localV6(&lanes)
	})
	return lanes
}

// addrIsV6 reports whether addr names an IPv6 endpoint. Anything unparseable
// counts as IPv4: a family the code cannot prove is never credited to IPv6.
func addrIsV6(addr net.Addr) bool {
	if addr == nil {
		return false
	}
	// The concrete address already carries a parsed IP. Reading it directly
	// also keeps its zone, which ParseIP rejects in a string literal.
	switch a := addr.(type) {
	case *net.TCPAddr:
		return a.IP != nil && a.IP.To4() == nil
	case *net.UDPAddr:
		return a.IP != nil && a.IP.To4() == nil
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		host = addr.String()
	}
	// A zone is part of a valid IPv6 literal, not part of the address to parse.
	if i := strings.LastIndex(host, "%"); 0 <= i {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.To4() == nil
}

const clientPresenceGrace = 10 * time.Second

// RelayStatsObserver returns the function a proxy's remote provider feeds with
// its CUMULATIVE relay byte counts. The counts are the engine's own accounting
// of the IP packets it relayed for remote clients: ingress is traffic received
// from the tunnel (the clients' egress) and egress is the return traffic sent
// back into the tunnel. They are what BillableTx and BillableRx mean, and the
// same quantities the 3.23-fix line counted inside its user NAT provider.
//
// Billable used to be incremented in the connection wrapper next to the total,
// by the same byte count, so the two were always equal and billable was only
// the bytes carried on the relay-egress socket. The engine does not take a
// bandwidth object any more, so the wrapper cannot see which bytes belong to a
// client contract; the provider's own packet counters can.
//
// Each observer keeps its own high-water mark, so a provider that is rebuilt (a
// restart of this proxy) starts from zero without double counting. Within one
// observer the engine's counts only ever go up, so a value below the mark can
// only be an out-of-order delivery (a late final read racing an epoch): it adds
// nothing and the mark stays, instead of re-adding history.
// The function is safe to call from any goroutine.
func (self *ProxyBandwidth) RelayStatsObserver() func(ingress uint64, egress uint64) {
	var mu sync.Mutex
	var highIngress, highEgress uint64
	delta := func(current uint64, high *uint64) uint64 {
		if current <= *high {
			return 0
		}
		d := current - *high
		*high = current
		return d
	}
	return func(ingress uint64, egress uint64) {
		mu.Lock()
		in, out := delta(ingress, &highIngress), delta(egress, &highEgress)
		mu.Unlock()
		if 0 < in {
			self.BillableTx.Add(in)
		}
		if 0 < out {
			self.BillableRx.Add(out)
		}
	}
}

func (self *ProxyBandwidth) AddSession(key any, start time.Time) {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.sessions == nil {
		self.sessions = make(map[any]time.Time)
	}
	if len(self.sessions) == 0 {
		gap := time.Since(self.lastActivity)
		if self.presenceSince.IsZero() || gap >= clientPresenceGrace {
			self.presenceSince = start
		}
	}
	self.sessions[key] = start
	self.lastActivity = time.Now()
}

func (self *ProxyBandwidth) RemoveSession(key any) {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.sessions != nil {
		delete(self.sessions, key)
		if len(self.sessions) == 0 {
			self.lastActivity = time.Now()
		}
	}
}

func (self *ProxyBandwidth) MaxAge() time.Duration {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.ageLocked()
}

// TrafficIdleFor reports how long this counter has been without a client
// session: NEGATIVE while any session is open (so even a zero quiet window
// reads as busy), and otherwise the time since the last one started or ended.
//
// It is the traffic half of the smart dialer's gate (miner/smart_dialer_scheduler.go):
// a probe dials through the same egress a counter's clients are served on, so
// the probe may only start once the counter has been quiet for its window. A
// counter that never carried a session is idle since the zero time, which is
// what a fresh process wants.
//
// The lock it takes is the one AddSession/RemoveSession take on the relay-egress
// dial, never one the byte counters take: this is read from a probe gate, and a
// probe must not be able to make a packet wait.
func (self *ProxyBandwidth) TrafficIdleFor() time.Duration {
	self.mu.Lock()
	defer self.mu.Unlock()
	if 0 < len(self.sessions) {
		return -1
	}
	return time.Since(self.lastActivity)
}

func (self *ProxyBandwidth) ageLocked() time.Duration {
	if self.presenceSince.IsZero() {
		return 0
	}
	if len(self.sessions) == 0 && time.Since(self.lastActivity) >= clientPresenceGrace {
		return 0
	}
	return time.Since(self.presenceSince)
}

// Snapshot returns a detached copy of bw that carries the same
// latency, byte, and client counters, plus enough internal timing state for
// MaxAge() to return the correct value. It avoids the fake-AddSession pattern
// that silently zeroed LatencyNs/SocksLatencyNs on every copy.
func (bw *ProxyBandwidth) Snapshot() *ProxyBandwidth {
	if bw == nil {
		return nil
	}
	out := &ProxyBandwidth{}
	// Every base and IPv6 pair is read under trafficMu, together, so the copy
	// cannot hold IPv6 bytes above the matching base.
	bw.trafficMu.Lock()
	out.TotalRx.Store(bw.TotalRx.Load())
	out.TotalTx.Store(bw.TotalTx.Load())
	out.BillableRx.Store(bw.BillableRx.Load())
	out.BillableTx.Store(bw.BillableTx.Load())
	out.TotalRxV6.Store(bw.TotalRxV6.Load())
	out.TotalTxV6.Store(bw.TotalTxV6.Load())
	out.BillableRxV6.Store(bw.BillableRxV6.Load())
	out.BillableTxV6.Store(bw.BillableTxV6.Load())
	out.inheritedBillableRx.Store(bw.inheritedBillableRx.Load())
	out.inheritedBillableTx.Store(bw.inheritedBillableTx.Load())
	out.inheritedTotalRx.Store(bw.inheritedTotalRx.Load())
	out.inheritedTotalTx.Store(bw.inheritedTotalTx.Load())
	out.inheritedBillableRxV6.Store(bw.inheritedBillableRxV6.Load())
	out.inheritedBillableTxV6.Store(bw.inheritedBillableTxV6.Load())
	out.inheritedTotalRxV6.Store(bw.inheritedTotalRxV6.Load())
	out.inheritedTotalTxV6.Store(bw.inheritedTotalTxV6.Load())
	bw.trafficMu.Unlock()
	out.ContractUsedIngress.Store(bw.ContractUsedIngress.Load())
	out.ContractUsedEgress.Store(bw.ContractUsedEgress.Load())
	out.Clients.Store(bw.Clients.Load())
	out.LatencyNs.Store(bw.LatencyNs.Load())
	out.SocksLatencyNs.Store(bw.SocksLatencyNs.Load())

	bw.mu.Lock()
	out.presenceSince = bw.presenceSince
	out.lastActivity = bw.lastActivity
	if bw.sessions != nil && len(bw.sessions) > 0 {
		out.sessions = make(map[any]time.Time, 1)
		out.sessions["snapshot"] = time.Now()
	}
	bw.mu.Unlock()

	return out
}

// ProxyRegistry holds per-index bandwidth counters.
type ProxyRegistry struct {
	mu       sync.RWMutex
	counters map[int]*ProxyBandwidth
	// seed, when set, preloads a freshly created entry with totals a previous
	// process recorded, so cumulative counters continue across a restart
	// instead of stepping back to zero.
	seed func(index int) ProxySeed
}

// ProxySeed is the set of cumulative totals a newly registered index starts
// from. The contract totals travel with billable on purpose: the two are
// published as a cross-check against each other, so a restart must not resume
// one and reset the other, which would read as drift that never happened.
type ProxySeed struct {
	TotalRx, TotalTx                        uint64
	BillableRx, BillableTx                  uint64
	ContractUsedIngress, ContractUsedEgress uint64
	// The IPv6 part of the four byte totals.
	TotalRxV6, TotalTxV6       uint64
	BillableRxV6, BillableTxV6 uint64
}

// NewRegistry creates an empty registry.
func NewRegistry() *ProxyRegistry {
	return &ProxyRegistry{
		counters: make(map[int]*ProxyBandwidth),
	}
}

// SetSeed installs the totals a newly registered index starts from. It only
// affects entries created after the call: callers install it before
// registration begins (the miner arms it from its persisted counter store).
func (r *ProxyRegistry) SetSeed(seed func(index int) ProxySeed) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seed = seed
}

// Register returns the bandwidth counter for the given proxy index,
// creating one if it doesn't exist.
func (r *ProxyRegistry) Register(index int) *ProxyBandwidth {
	r.mu.RLock()
	bw, ok := r.counters[index]
	r.mu.RUnlock()
	if ok {
		return bw
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Double-check after acquiring write lock.
	if bw, ok = r.counters[index]; ok {
		return bw
	}
	bw = &ProxyBandwidth{}
	if r.seed != nil {
		seed := r.seed(index)
		bw.TotalRx.Store(seed.TotalRx)
		bw.TotalTx.Store(seed.TotalTx)
		bw.BillableRx.Store(seed.BillableRx)
		bw.BillableTx.Store(seed.BillableTx)
		bw.RecordInherited(seed.BillableRx, seed.BillableTx, seed.TotalRx, seed.TotalTx)
		bw.TotalRxV6.Store(seed.TotalRxV6)
		bw.TotalTxV6.Store(seed.TotalTxV6)
		bw.BillableRxV6.Store(seed.BillableRxV6)
		bw.BillableTxV6.Store(seed.BillableTxV6)
		bw.RecordInheritedV6(seed.BillableRxV6, seed.BillableTxV6, seed.TotalRxV6, seed.TotalTxV6)
		bw.ContractUsedIngress.Store(seed.ContractUsedIngress)
		bw.ContractUsedEgress.Store(seed.ContractUsedEgress)
	}
	r.counters[index] = bw
	return bw
}

// Snapshot returns all counters for reporting/metrics.
func (r *ProxyRegistry) Snapshot() map[int]*ProxyBandwidth {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[int]*ProxyBandwidth, len(r.counters))
	for k, v := range r.counters {
		out[k] = v
	}
	return out
}

// Conn wraps a net.Conn and counts every Read/Write byte into
// the associated ProxyBandwidth counters. A Conn made by NewSessionConn also
// counts as one live client session on the ProxyBandwidth until it is closed.
type Conn struct {
	net.Conn
	bw        *ProxyBandwidth
	proxyAddr string

	// v6 is the address family of the connection, read once from its remote
	// address when it is wrapped. A connection's family never changes, so the
	// byte counters pay one field test and no address parse.
	v6 bool

	sessionMu sync.Mutex
	tracked   bool // counted in bw.Clients and bw.sessions
	closed    bool
}

// NewConn wraps conn with bandwidth tracking for the given proxy. A conn that
// is already a *Conn for the same bw is returned as is, so wrapping twice
// never counts its bytes twice.
func NewConn(conn net.Conn, bw *ProxyBandwidth, proxyAddr string) *Conn {
	if c, ok := conn.(*Conn); ok && c.bw == bw {
		return c
	}
	return &Conn{Conn: conn, bw: bw, proxyAddr: proxyAddr, v6: addrIsV6(conn.RemoteAddr())}
}

// NewSessionConn wraps conn like NewConn and also counts it as one live
// client session on bw (Clients and the session presence window) until the
// first Close. Used on the relay-egress dial, where each connection carries a
// client's traffic; the provider's own control-plane connections use NewConn.
// Wrapping the same connection twice counts it once.
func NewSessionConn(conn net.Conn, bw *ProxyBandwidth, proxyAddr string) *Conn {
	c := NewConn(conn, bw, proxyAddr)
	c.trackSession()
	return c
}

func (c *Conn) trackSession() {
	if c.bw == nil {
		return
	}
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if c.tracked || c.closed {
		return
	}
	c.tracked = true
	c.bw.Clients.Add(1)
	c.bw.AddSession(c, time.Now())
}

// releaseSession ends the session exactly once, whichever Close comes first.
func (c *Conn) releaseSession() {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	if c.tracked {
		c.bw.Clients.Add(-1)
		c.bw.RemoveSession(c)
	}
}

// Close ends the client session (if any) before closing the underlying
// connection, so an error or panic from the inner Close cannot leak it.
func (c *Conn) Close() error {
	c.releaseSession()
	return c.Conn.Close()
}

func (c *Conn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.bw.addTraffic(&c.bw.TotalRx, &c.bw.TotalRxV6, uint64(n), c.v6)
	}
	return n, err
}

func (c *Conn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 {
		c.bw.addTraffic(&c.bw.TotalTx, &c.bw.TotalTxV6, uint64(n), c.v6)
	}
	return n, err
}

func (c *Conn) ProxyAddress() string { return c.proxyAddr }

// PacketConn wraps a net.PacketConn and counts every ReadFrom/WriteTo byte
// into the associated ProxyBandwidth counters. This is the H3/QUIC path —
// without this wrapper, QUIC traffic would report zero bytes to the TOTAL.
// Billable is not counted here: it comes from the provider's own relay
// accounting (RelayStatsObserver). This wrapper sits on the platform tunnel
// socket when H3 wins, so Total mixes relay-egress bytes with H3 tunnel bytes.
type PacketConn struct {
	net.PacketConn
	bw        *ProxyBandwidth
	proxyAddr string
}

// NewPacketConn wraps pc with bandwidth tracking for the given proxy.
func NewPacketConn(pc net.PacketConn, bw *ProxyBandwidth, proxyAddr string) *PacketConn {
	return &PacketConn{PacketConn: pc, bw: bw, proxyAddr: proxyAddr}
}

func (pc *PacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := pc.PacketConn.ReadFrom(p)
	if n > 0 {
		pc.bw.addTraffic(&pc.bw.TotalRx, &pc.bw.TotalRxV6, uint64(n), addrIsV6(addr))
	}
	return n, addr, err
}

func (pc *PacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	n, err := pc.PacketConn.WriteTo(p, addr)
	if n > 0 {
		pc.bw.addTraffic(&pc.bw.TotalTx, &pc.bw.TotalTxV6, uint64(n), addrIsV6(addr))
	}
	return n, err
}

// SetReadBuffer forwards the socket buffer sizing to the wrapped conn when it
// offers one, and is a no-op when it does not.
//
// The H3 endpoint arrives here as the proxy's SOCKS5 UDP relay
// (provider/socks5_udp.go, socks5PacketConn.SetReadBuffer), which sizes the
// real UDP socket. Embedding net.PacketConn hides that method — the interface
// has no SetReadBuffer — so without this forwarding a caller that asks quic-go
// for larger buffers gets nil and no error, and the relay keeps the OS default.
// At high datagram rates that is packet loss the caller asked to avoid, on the
// one path (a proxied identity) where the socket is not the engine's own.
//
// A conn that cannot be sized is not an error: connect's own wrappers treat it
// the same way (net_extender_memory.go, platform_packet_conn.go), and QUIC
// works with default buffers.
func (pc *PacketConn) SetReadBuffer(bytes int) error {
	if sized, ok := pc.PacketConn.(interface{ SetReadBuffer(int) error }); ok {
		return sized.SetReadBuffer(bytes)
	}
	return nil
}

func (pc *PacketConn) SetWriteBuffer(bytes int) error {
	if sized, ok := pc.PacketConn.(interface{ SetWriteBuffer(int) error }); ok {
		return sized.SetWriteBuffer(bytes)
	}
	return nil
}

func (pc *PacketConn) ProxyAddress() string { return pc.proxyAddr }

// ContractStatsObserver returns the function a proxy's contract manager feeds
// with per-contract usage events. Each event carries the bytes a contract used
// since its previous event; the observer sums them into ContractUsedIngress
// (receive contracts) and ContractUsedEgress (send contracts).
//
// Events can be delivered out of order or repeated, and a stale snapshot of an
// open contract can arrive after the contract closed, so each contract
// direction keeps the last sequence it applied and ignores anything at or below
// it. A closed contract is forgotten, so the map stays bounded by the number of
// open contracts. The function is safe to call from any goroutine.
func (self *ProxyBandwidth) ContractStatsObserver() func(events []*connect.ContractStatsEvent) {
	type contractDirection struct {
		id      connect.Id
		receive bool
	}
	var mu sync.Mutex
	lastSequence := map[contractDirection]uint64{}
	return func(events []*connect.ContractStatsEvent) {
		var ingress, egress uint64
		mu.Lock()
		for _, event := range events {
			if event == nil {
				continue
			}
			key := contractDirection{id: event.ContractId, receive: event.Receive}
			if last, seen := lastSequence[key]; seen && event.Sequence <= last {
				continue
			}
			if event.Open {
				lastSequence[key] = event.Sequence
			} else {
				// the final event for this contract: apply it, then forget it
				delete(lastSequence, key)
			}
			if 0 < event.UsedByteCountDelta {
				if event.Receive {
					ingress += uint64(event.UsedByteCountDelta)
				} else {
					egress += uint64(event.UsedByteCountDelta)
				}
			}
		}
		mu.Unlock()
		if 0 < ingress {
			self.ContractUsedIngress.Add(ingress)
		}
		if 0 < egress {
			self.ContractUsedEgress.Add(egress)
		}
	}
}
