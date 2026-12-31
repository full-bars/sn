package miner

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/urnetwork/connect"
)

// proxy_udp_check.go ports the 3.23-fix v33 provider's UDP path check for a
// proxied identity (provider/proxy_udp_check.go).
//
// The proxy grade and the MiTM probes look at the TCP and TLS path only. QUIC
// takes a different path through the same proxy: a UDP relay that can be dead,
// can be silent, or can exit from a different address than the proxy's TCP
// side. The first two only cost the identity its H3 option (the transport falls
// back to TCP). The last one puts the identity at an address the grade never
// looked at, so H3 is not used for it either.
//
// The check runs for the proxies an h3 setting admits, and is remembered for a
// while:
//
//	ok        the relay works and its exit address equals the TCP exit address
//	no-relay  the proxy refuses UDP ASSOCIATE, or the relay never answers
//	mismatch  the relay works but exits from another address than TCP does
//	unknown   the relay works but the TCP exit could not be learned to compare
//
// H3 and the identity's client udp (proxy_udp_egress.go) are allowed for ok
// and unknown (the relay is the proxy either way) and refused for no-relay and
// mismatch. Unknown is re-checked sooner. The verdict is what h3ProxyEligible
// reads (see h3_proxy_set.go), so a proxy whose UDP relay is dead keeps its
// identity on H1 instead of failing QUIC.
//
// The dialers are fields of proxyUDPCheckDeps so tests can drive a fake proxy
// without a network.

type proxyUDPStatus int

const (
	proxyUDPUnknown proxyUDPStatus = iota
	proxyUDPOK
	proxyUDPNoRelay
	proxyUDPExitMismatch
)

func (self proxyUDPStatus) String() string {
	switch self {
	case proxyUDPOK:
		return "ok"
	case proxyUDPNoRelay:
		return "no-relay"
	case proxyUDPExitMismatch:
		return "exit-mismatch"
	default:
		return "unknown"
	}
}

type proxyUDPResult struct {
	Status  proxyUDPStatus
	TCPExit string
	UDPExit string
	Err     error
	// CheckedAt is display-only metadata for the persisted direct result. It
	// is never set by the check itself.
	CheckedAt time.Time
	// relayUnavailable is true only when the proxy refused UDP ASSOCIATE
	// with a typed reply that holds for its settings (0x02, 0x07 or 0x08).
	// A dial error, handshake error, local socket error, stale check or a
	// relay that opened but answered no IPv4 STUN leaves it false, because
	// it may pass later or still carry IPv6 UDP. In memory only.
	relayUnavailable bool
}

// proxyUDPAllowsH3 is the H3 consequence of a verdict. ok is a relay that works
// and exits where TCP does; unknown is a relay that works but whose TCP exit
// could not be learned, which is still the proxy's own address. A relay that
// does not work, or works from somewhere else, takes the identity's H3 option
// away.
func proxyUDPAllowsH3(status proxyUDPStatus) bool {
	return status == proxyUDPOK || status == proxyUDPUnknown
}

type udpCheckTcpExitServer struct {
	address string
	host    string
}

// proxyUDPCheckDeps is the check's outside world. The zero value is not
// usable: use defaultProxyUDPCheckDeps, and override a field in a test.
type proxyUDPCheckDeps struct {
	// dialUDP opens a datagram path through the proxy (the relay)
	dialUDP func(ctx context.Context, settings *connect.ProxySettings) (net.PacketConn, error)
	// dialTCP opens the connection the TCP exit is measured over
	dialTCP func(ctx context.Context, network, address string) (net.Conn, error)
	// servers the check asks "what address do you see me as": STUN over UDP
	// through the relay, plain HTTP over TCP through the same proxy
	stunServers    []string
	tcpExitServers []udpCheckTcpExitServer

	replyTimeout time.Duration
	stunAttempts int
	overallLimit time.Duration
}

const (
	udpCheckStunAttempts = 2
	// how many checks may hold sockets at once
	udpCheckMaxConcurrent = 8
	udpCheckOverallLimit  = 15 * time.Second
	// how long a check is remembered, and how soon an unverifiable one is
	// repeated
	proxyUDPResultTTL  = 30 * time.Minute
	proxyUDPUnknownTTL = 5 * time.Minute

	stunMagicCookie      = 0x2112A442
	stunBindingRequest   = 0x0001
	stunBindingSuccess   = 0x0101
	stunAttrMapped       = 0x0001
	stunAttrXorMapped    = 0x0020
	stunHeaderByteCount  = 20
	stunFamilyIpv4       = 1
	stunFamilyIpv6       = 2
	tcpExitReplyMaxBytes = 4096
)

// udpCheckReplyTimeout is a variable, like the relay's, so a test can shorten
// it.
var udpCheckReplyTimeout = 2 * time.Second

// public services the check asks "what address do you see me as": STUN over
// UDP through the relay, plain HTTP over TCP through the same proxy
var (
	udpCheckStunServers    = []string{"stun.l.google.com:19302", "stun.cloudflare.com:3478"}
	udpCheckTcpExitServers = []udpCheckTcpExitServer{
		{address: "api.ipify.org:80", host: "api.ipify.org"},
		{address: "icanhazip.com:80", host: "icanhazip.com"},
	}
)

func defaultProxyUDPCheckDeps() proxyUDPCheckDeps {
	return proxyUDPCheckDeps{
		dialUDP: func(ctx context.Context, settings *connect.ProxySettings) (net.PacketConn, error) {
			network := settings.Network
			if network == "" {
				network = "tcp"
			}
			return dialSocks5UDP(ctx, network, settings.Address, settings.Auth)
		},
		dialTCP: func(ctx context.Context, network, address string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, address)
		},
		stunServers:    udpCheckStunServers,
		tcpExitServers: udpCheckTcpExitServers,
		replyTimeout:   udpCheckReplyTimeout,
		stunAttempts:   udpCheckStunAttempts,
		overallLimit:   udpCheckOverallLimit,
	}
}

func newStunBindingRequest() ([]byte, [12]byte) {
	var transaction [12]byte
	binaryRandomFill(transaction[:])
	request := make([]byte, 0, stunHeaderByteCount)
	request = binary.BigEndian.AppendUint16(request, stunBindingRequest)
	request = binary.BigEndian.AppendUint16(request, 0)
	request = binary.BigEndian.AppendUint32(request, stunMagicCookie)
	request = append(request, transaction[:]...)
	return request, transaction
}

// parseStunMappedAddress returns the address a STUN server saw the request
// from, for the response to the given transaction.
func parseStunMappedAddress(response []byte, transaction [12]byte) (net.IP, bool) {
	if len(response) < stunHeaderByteCount ||
		binary.BigEndian.Uint16(response[0:2]) != stunBindingSuccess ||
		binary.BigEndian.Uint32(response[4:8]) != stunMagicCookie ||
		!bytes.Equal(response[8:20], transaction[:]) {
		return nil, false
	}
	length := int(binary.BigEndian.Uint16(response[2:4]))
	if len(response) < stunHeaderByteCount+length {
		return nil, false
	}
	body := response[stunHeaderByteCount : stunHeaderByteCount+length]
	cookie := binary.BigEndian.AppendUint32(nil, stunMagicCookie)
	for len(body) >= 4 {
		attributeType := binary.BigEndian.Uint16(body[0:2])
		attributeLength := int(binary.BigEndian.Uint16(body[2:4]))
		if len(body) < 4+attributeLength {
			return nil, false
		}
		value := body[4 : 4+attributeLength]
		if (attributeType == stunAttrXorMapped || attributeType == stunAttrMapped) && len(value) >= 4 {
			xor := attributeType == stunAttrXorMapped
			switch value[1] {
			case stunFamilyIpv4:
				if len(value) >= 8 {
					ip := make(net.IP, 4)
					for i := range ip {
						ip[i] = value[4+i]
						if xor {
							ip[i] ^= cookie[i]
						}
					}
					return ip, true
				}
			case stunFamilyIpv6:
				if len(value) >= 20 {
					mask := append(append([]byte(nil), cookie...), transaction[:]...)
					ip := make(net.IP, 16)
					for i := range ip {
						ip[i] = value[4+i]
						if xor {
							ip[i] ^= mask[i]
						}
					}
					return ip, true
				}
			}
		}
		padded := attributeLength + (4-attributeLength%4)%4
		if len(body) < 4+padded {
			break
		}
		body = body[4+padded:]
	}
	return nil, false
}

var (
	errStunCheckCutShort = errors.New("the STUN check ran out of time")
	errStunUnconfirmed   = errors.New("no current STUN address could be asked")
)

// udpExitViaProxy asks a STUN server, through the proxy's UDP relay, which
// address it sees the datagram from.
func udpExitViaProxy(deps proxyUDPCheckDeps, ctx context.Context, settings *connect.ProxySettings) (string, error) {
	pc, err := deps.dialUDP(ctx, settings)
	if err != nil {
		return "", err
	}
	defer pc.Close()
	return udpExitViaRelay(deps, ctx, pc, defaultProxyIPv4STUNCache)
}

func udpExitViaRelay(deps proxyUDPCheckDeps, ctx context.Context, pc net.PacketConn, cache *proxyIPv4STUNCache) (string, error) {
	start := cache.now()
	asked := map[string]string{}
	for _, server := range deps.stunServers {
		destination, err := resolveProxyIPv4UDPAddrWith(ctx, server, cache.lookup)
		if err != nil {
			continue
		}
		asked[server] = destination.String()
		exit, err := stunExitFrom(deps, ctx, pc, destination)
		if exit != "" || (err != nil && ctx.Err() == nil) {
			return exit, err
		}
	}
	// Nothing answered. A kept address may be stale, and a verdict against the
	// proxy would last for days, so look again and ask any address that moved.
	confirmed := true
	var added time.Time
	refresh := func(ctx context.Context, network string, host string) ([]net.IP, error) {
		ips, at, err := cache.get(ctx, network, host, proxyIPv4STUNCacheMinAge)
		added = at
		return ips, err
	}
	for _, server := range deps.stunServers {
		added = time.Time{}
		destination, err := resolveProxyIPv4UDPAddrWith(ctx, server, refresh)
		if err != nil {
			if asked[server] != "" {
				confirmed = false
			}
			continue
		}
		if destination.String() == asked[server] {
			// kept from before this check and too new to look up again
			if !added.IsZero() && added.Before(start) {
				confirmed = false
			}
			continue
		}
		asked[server] = destination.String()
		exit, err := stunExitFrom(deps, ctx, pc, destination)
		if exit != "" || (err != nil && ctx.Err() == nil) {
			return exit, err
		}
	}
	// Time ran out, no address could be asked, or one could not be confirmed:
	// none of these says anything about the proxy.
	if ctx.Err() != nil {
		return "", errStunCheckCutShort
	}
	if len(asked) == 0 || !confirmed {
		return "", errStunUnconfirmed
	}
	return "", errors.New("the relay never answered a STUN request")
}

// stunExitFrom asks one STUN address. An empty exit with no error means silence.
func stunExitFrom(deps proxyUDPCheckDeps, ctx context.Context, pc net.PacketConn, destination *net.UDPAddr) (string, error) {
	buffer := make([]byte, 2048)
	request, transaction := newStunBindingRequest()
	for attempt := 0; attempt < deps.stunAttempts; attempt++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if _, err := pc.WriteTo(request, destination); err != nil {
			return "", err
		}
		deadline := time.Now().Add(deps.replyTimeout)
		if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
		pc.SetReadDeadline(deadline)
		for {
			n, _, err := pc.ReadFrom(buffer)
			if err != nil {
				break
			}
			if ip, ok := parseStunMappedAddress(buffer[:n], transaction); ok {
				return ip.String(), nil
			}
		}
	}
	return "", nil
}

// tcpExitViaProxy asks a plain-HTTP address service, through the same proxy
// over TCP, which address it sees the connection from.
func tcpExitViaProxy(deps proxyUDPCheckDeps, ctx context.Context, settings *connect.ProxySettings) (string, error) {
	var lastErr error
	for _, server := range deps.tcpExitServers {
		ip, err := tcpExitFrom(deps, ctx, settings, server)
		if err == nil {
			return ip, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no address service configured")
	}
	return "", lastErr
}

func tcpExitFrom(deps proxyUDPCheckDeps, ctx context.Context, settings *connect.ProxySettings, server udpCheckTcpExitServer) (string, error) {
	network := settings.Network
	if network == "" {
		network = "tcp"
	}
	conn, err := deps.dialTCP(ctx, network, settings.Address)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	deadline := time.Now().Add(8 * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	conn.SetDeadline(deadline)

	user, password := "", ""
	if settings.Auth != nil {
		user, password = settings.Auth.User, settings.Auth.Password
	}
	if !socks5Greet(conn, user, password) {
		return "", errors.New("socks5 greeting failed")
	}
	host, portText, err := net.SplitHostPort(server.address)
	if err != nil {
		return "", err
	}
	port, err := net.LookupPort("tcp", portText)
	if err != nil {
		return "", err
	}
	request := []byte{socks5Version, 1, 0, 3, byte(len(host))}
	request = append(request, host...)
	request = binary.BigEndian.AppendUint16(request, uint16(port))
	if _, err := conn.Write(request); err != nil {
		return "", err
	}
	if !readSocks5ConnectReply(conn) {
		return "", errors.New("socks5 CONNECT refused")
	}
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.0\r\nHost: %s\r\nUser-Agent: curl/8\r\nConnection: close\r\n\r\n", server.host); err != nil {
		return "", err
	}
	response, err := io.ReadAll(io.LimitReader(conn, tcpExitReplyMaxBytes))
	if err != nil && len(response) == 0 {
		return "", err
	}
	_, body, found := bytes.Cut(response, []byte("\r\n\r\n"))
	if !found {
		return "", errors.New("malformed reply from the address service")
	}
	ip := net.ParseIP(strings.TrimSpace(string(body)))
	if ip == nil {
		return "", errors.New("the address service did not answer with an address")
	}
	return ip.String(), nil
}

// checkProxyUDPWith runs the whole check for one identity with the given
// dialers and address services.
func checkProxyUDPWith(deps proxyUDPCheckDeps, ctx context.Context, settings *connect.ProxySettings) proxyUDPResult {
	if 0 < deps.overallLimit {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, deps.overallLimit)
		defer cancel()
	}
	udpExit, err := udpExitViaProxy(deps, ctx, settings)
	if errors.Is(err, errStunCheckCutShort) || errors.Is(err, errStunUnconfirmed) {
		return proxyUDPResult{Status: proxyUDPUnknown, Err: err}
	}
	if err != nil {
		// Only a typed UDP ASSOCIATE refusal is a property of the proxy that
		// also rules out IPv6 UDP. A dial error, handshake error, local socket
		// error, cut-short check or a relay that opened and answered no IPv4
		// STUN may pass later and must not skip Stage 3.
		return proxyUDPResult{Status: proxyUDPNoRelay, relayUnavailable: isSocks5UDPAssociateRefused(err), Err: err}
	}
	tcpExit, err := tcpExitViaProxy(deps, ctx, settings)
	if err != nil {
		return proxyUDPResult{Status: proxyUDPUnknown, UDPExit: udpExit, Err: err}
	}
	if tcpExit != udpExit {
		return proxyUDPResult{Status: proxyUDPExitMismatch, TCPExit: tcpExit, UDPExit: udpExit}
	}
	return proxyUDPResult{Status: proxyUDPOK, TCPExit: tcpExit, UDPExit: udpExit}
}

// checkProxyUDP runs the check with the real dialers and public address
// services.
func checkProxyUDP(ctx context.Context, settings *connect.ProxySettings) proxyUDPResult {
	return checkProxyUDPWith(defaultProxyUDPCheckDeps(), ctx, settings)
}

// errProbePanicked is the error of a verdict whose probe crashed.
var errProbePanicked = errors.New("probe panicked")

type proxyUDPCheckEntry struct {
	result proxyUDPResult
	at     time.Time
	// atWall is the wall-clock-only stamp used for persistence. A live time
	// carries a monotonic reading that must not be written to disk.
	atWall time.Time
	// tcpExit is the raw TCP exit from the probe, kept for a future probe's
	// reuse even when the published result does not include it.
	tcpExit string
	// v6 is the display-only IPv6 verdict recorded with this result. The v6
	// ledger remains the authority for pinning.
	v6 v6Verdict
	// done is non-nil while a check for the identity is running
	done chan struct{}
}

// proxyUDPCheckStore remembers the check per proxy IDENTITY (address plus
// user), runs at most one check per identity at a time, and repeats it when
// the remembered result is old.
type proxyUDPCheckStore struct {
	mu      sync.Mutex
	probe   func(context.Context, *connect.ProxySettings) proxyUDPResult
	entries map[string]*proxyUDPCheckEntry
	// slots bounds how many checks hold sockets at once: a check holds a
	// control connection and a UDP socket
	slots     chan struct{}
	lastPrune time.Time
	// detachedRuns holds the one detached check in flight per identity
	// (checkDetached)
	detachedRuns map[string]*proxyUDPCheckRun

	// Scan/persistence state (proxy_udp_persist.go). All fields below are
	// guarded by mu; disk work runs on a background writer.
	persistPath    string
	persisted      map[string]udpPersistEntry
	scanStart      time.Time
	scanComplete   bool
	direct         *udpPersistEntry
	persistDirty   bool
	persistWriting bool
	persistDone    chan struct{}
	persistKick    chan struct{}
	persistNow     time.Time
	persistFailed  bool
}

// proxyUDPCheckRun is one check whose result is ready once done is closed.
type proxyUDPCheckRun struct {
	done   chan struct{}
	result proxyUDPResult
}

func newProxyUDPCheckStore(probe func(context.Context, *connect.ProxySettings) proxyUDPResult) *proxyUDPCheckStore {
	return &proxyUDPCheckStore{
		probe:        probe,
		entries:      map[string]*proxyUDPCheckEntry{},
		slots:        make(chan struct{}, udpCheckMaxConcurrent),
		detachedRuns: map[string]*proxyUDPCheckRun{},
	}
}

// proxyUDPDetail is one identity's udp row for the hover detail: the last
// completed verdict and both exits.
type proxyUDPDetail struct {
	Status  string
	TCPExit string
	UDPExit string
}

// detailFor reads the whole udp row for one identity under one hold of the
// lock, without starting a check. An identity with no completed check, or one
// whose check is running, reads unchecked. The row describes the last verdict,
// which keeps its force until a fresh check replaces it, the same rule cached
// applies.
func (self *proxyUDPCheckStore) detailFor(key string) proxyUDPDetail {
	self.mu.Lock()
	defer self.mu.Unlock()
	entry := self.cachedEntryLocked(key)
	if entry == nil || entry.done != nil {
		return proxyUDPDetail{Status: "unchecked"}
	}
	safe := func(raw string) string {
		if ip := net.ParseIP(raw); ip != nil {
			return ip.String()
		}
		return ""
	}
	return proxyUDPDetail{
		Status:  proxyUDPWireStatus(entry.result.Status),
		TCPExit: safe(entry.result.TCPExit),
		UDPExit: safe(entry.result.UDPExit),
	}
}

// capabilityScore is the proxy trim tie-break score for one identity: one point
// for a fresh completed check that found a UDP relay and one for a confirmed
// IPv6 path in the v6 pin ledger. It starts no check, and an identity with no
// fresh completed check and no confirmed IPv6 verdict scores 0.
func (self *proxyUDPCheckStore) capabilityScore(key string, now time.Time) int {
	score := 0
	self.mu.Lock()
	entry := self.cachedEntryLocked(key)
	if entry != nil && entry.done == nil && !entry.at.IsZero() &&
		now.Sub(entry.at) < proxyUDPTTL(entry.result.Status) &&
		entry.result.Status == proxyUDPOK {
		score++
	}
	self.mu.Unlock()
	if currentV6Pins().verdict(key) == v6Yes {
		score++
	}
	return score
}

// proxyUDPWireStatus is a check verdict as the control detail row spells it.
func proxyUDPWireStatus(status proxyUDPStatus) string {
	switch status {
	case proxyUDPOK:
		return "ok"
	case proxyUDPNoRelay:
		return "no_relay"
	case proxyUDPExitMismatch:
		return "mismatch"
	}
	return "unknown"
}

// prune drops identities nobody has asked about for two lifetimes of a result,
// at most once per lifetime, so the store follows the proxy lists instead of
// growing with every proxy ever seen. Called with the lock held.
func (self *proxyUDPCheckStore) prune(now time.Time) {
	if now.Sub(self.lastPrune) < proxyUDPResultTTL {
		return
	}
	self.lastPrune = now
	for key, entry := range self.entries {
		if entry.done == nil && now.Sub(entry.at) > 2*proxyUDPResultTTL {
			delete(self.entries, key)
		}
	}
}

var globalProxyUDPCheck = newProxyUDPCheckStore(checkProxyUDP)

func proxyUDPTTL(status proxyUDPStatus) time.Duration {
	if status == proxyUDPUnknown {
		return proxyUDPUnknownTTL
	}
	return proxyUDPResultTTL
}

// cached is the last verdict for an identity, whatever its age. The H3 gate
// reads this without blocking or touching the network, so an eligibility
// decision never waits on a probe. A verdict keeps its force until a fresh
// check replaces it; that is what makes an excluded proxy stay excluded instead
// of flapping back to eligible when its result ages out.
func (self *proxyUDPCheckStore) cached(key string) (proxyUDPResult, bool) {
	self.mu.Lock()
	defer self.mu.Unlock()
	entry := self.cachedEntryLocked(key)
	if entry == nil || entry.done != nil {
		return proxyUDPResult{}, false
	}
	return entry.result, true
}

// priorResult is the last completed result of one identity while it is still
// inside its window, even when a recheck is running. A first-ever probe has no
// prior result. It never starts a check and never waits for one.
func (self *proxyUDPCheckStore) priorResult(key string, now time.Time) (proxyUDPResult, bool) {
	self.mu.Lock()
	defer self.mu.Unlock()
	entry := self.cachedEntryLocked(key)
	if entry == nil || entry.at.IsZero() || now.Sub(entry.at) >= proxyUDPTTL(entry.result.Status) {
		return proxyUDPResult{}, false
	}
	return entry.result, true
}

// inFlight reports whether a check for the identity is running.
func (self *proxyUDPCheckStore) inFlight(key string) bool {
	self.mu.Lock()
	defer self.mu.Unlock()
	entry := self.entries[key]
	return entry != nil && entry.done != nil
}

func (self *proxyUDPCheckStore) Check(ctx context.Context, settings *connect.ProxySettings, now time.Time) proxyUDPResult {
	key := settings.Key()
	slots := self.slotsForCheck(ctx)
	force := forceCheckFromContext(ctx)
	for {
		self.mu.Lock()
		entry := self.cachedEntryLocked(key)
		if entry != nil && entry.done != nil {
			done := entry.done
			self.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}
			}
		}
		// A forced capability scan ignores the stored freshness window; it
		// does not change the stamp a later sweep reads.
		if !force && entry != nil && now.Sub(entry.at) < proxyUDPTTL(entry.result.Status) {
			result := entry.result
			self.mu.Unlock()
			return result
		}
		var previous *proxyUDPResult
		var previousAt time.Time
		if entry != nil {
			copyOf := entry.result
			previous = &copyOf
			previousAt = entry.at
		}
		self.prune(now)
		running := &proxyUDPCheckEntry{done: make(chan struct{})}
		if previous != nil {
			// the last completed result stays readable while the recheck runs,
			// so a slot that starts now still sees a fresh rejection. Readers
			// that need a finished check test done first.
			running.result = *previous
			running.at = previousAt
		}
		self.entries[key] = running
		self.mu.Unlock()

		var result proxyUDPResult
		probePanicked := false
		select {
		case slots <- struct{}{}:
			func() {
				// a panic here is one proxy's probe; it must not end the
				// process, and these callers have no recover of their own
				defer func() {
					<-slots
					if cause := recover(); cause != nil {
						probePanicked = true
						reportRecoveredPanic("udp probe of "+providerSlotDisplay(settings), cause)
					}
				}()
				result = self.probe(ctx, settings)
			}()
		case <-ctx.Done():
			result = proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}
		}

		self.mu.Lock()
		if probePanicked {
			markScanIncomplete(ctx)
			// Keep what was known, or unknown, for one lifetime, so the same
			// crash is not run again at once.
			held := proxyUDPResult{Status: proxyUDPUnknown, Err: errProbePanicked}
			if previous != nil {
				held = *previous
			}
			self.entries[key] = &proxyUDPCheckEntry{result: held, at: now}
			close(running.done)
			self.mu.Unlock()
			return held
		}
		if ctx.Err() != nil {
			// an interrupted check says nothing: forget it
			delete(self.entries, key)
			if previous != nil {
				self.entries[key] = &proxyUDPCheckEntry{result: *previous, at: now.Add(-proxyUDPTTL(previous.Status))}
			}
			close(running.done)
			self.mu.Unlock()
			return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}
		}
		logProxyUDPResult(settings, previous, result)
		noteProxyUDPVerdict(settings, previous, result)
		running.result = result
		running.at = now
		running.atWall = now.Round(0)
		if result.TCPExit != "" && net.ParseIP(result.TCPExit) != nil {
			running.tcpExit = result.TCPExit
		}
		_ = self.persistLocked(key, running, now)
		close(running.done)
		running.done = nil
		self.mu.Unlock()
		return result
	}
}

// proxyUDPAdmitsH3 is the H3 gate for an identity, read from the remembered
// verdict. An identity that has not been checked yet is admitted: an unchecked
// proxy is no worse off than one whose TCP exit could not be learned, and
// blocking every H3 attempt on a probe would stall a pool of hundreds. See
// h3ProxyEligible.
func proxyUDPAdmitsH3(key string) bool {
	result, ok := globalProxyUDPCheck.cached(key)
	if !ok {
		return true
	}
	return proxyUDPAllowsH3(result.Status)
}

// fresh reports whether the remembered verdict for the identity is still
// within its lifetime and so does not need re-checking yet.
func (self *proxyUDPCheckStore) fresh(key string, now time.Time) bool {
	self.mu.Lock()
	defer self.mu.Unlock()
	entry := self.cachedEntryLocked(key)
	return entry != nil && entry.done == nil && now.Sub(entry.at) < proxyUDPTTL(entry.result.Status)
}

// refreshProxyUDPChecks checks the UDP path of the candidates an h3 setting
// admits, in the background, so the verdict is there when eligibility is asked
// for. Candidates with a fresh verdict, or a check already running, are left
// alone.
func refreshProxyUDPChecks(ctx context.Context, candidates []*connect.ProxySettings, setting h3Setting) int {
	if !setting.proxiesMayUseTransports() {
		return 0
	}
	now := time.Now()
	started := 0
	for _, settings := range candidates {
		if settings == nil {
			continue
		}
		key := settings.Key()
		if globalProxyUDPCheck.fresh(key, now) || globalProxyUDPCheck.inFlight(key) {
			continue
		}
		settings := settings
		started++
		go globalProxyUDPCheck.Check(ctx, settings, time.Now())
	}
	return started
}

// noteProxyUDPVerdict applies a fresh verdict to a running identity: a proxy
// that just lost its H3 option and was launched with it is relaunched on H1,
// or it would keep failing QUIC until an unrelated setting change.
func noteProxyUDPVerdict(settings *connect.ProxySettings, previous *proxyUDPResult, result proxyUDPResult) {
	if proxyUDPAllowsH3(result.Status) {
		return
	}
	if previous != nil && !proxyUDPAllowsH3(previous.Status) {
		// already excluded, nothing moved
		return
	}
	if !h3ProxyLaunchedEligible(settings.Key()) {
		return
	}
	relaunchH3ProxiesNow(resolveH3Mode(globalControlState, currentProxyResolution()))

}

// checkDetached returns the identity's check, run apart from the caller's
// context so its result is remembered even when the caller stops waiting. A
// remembered result returns at once; otherwise at most one detached check per
// identity runs, and every caller shares it, so a burst of flows on an
// identity whose check is queued costs one goroutine, not one each.
func (self *proxyUDPCheckStore) checkDetached(settings *connect.ProxySettings, now time.Time) *proxyUDPCheckRun {
	key := settings.Key()
	self.mu.Lock()
	defer self.mu.Unlock()
	if entry := self.cachedEntryLocked(key); entry != nil && entry.done == nil && now.Sub(entry.at) < proxyUDPTTL(entry.result.Status) {
		run := &proxyUDPCheckRun{done: make(chan struct{}), result: entry.result}
		close(run.done)
		return run
	}
	if run := self.detachedRuns[key]; run != nil {
		return run
	}
	run := &proxyUDPCheckRun{done: make(chan struct{})}
	self.detachedRuns[key] = run
	go connect.HandleError(func() {
		defer func() {
			self.mu.Lock()
			delete(self.detachedRuns, key)
			self.mu.Unlock()
			close(run.done)
		}()
		run.result = self.Check(context.Background(), settings, now)
	})
	return run
}

// proxyUDPUnfinishedReason names why a check ended with no UDP exit. Only our
// own two errors are printed as they are.
func proxyUDPUnfinishedReason(err error) string {
	for _, known := range []error{errStunCheckCutShort, errStunUnconfirmed} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return dialFailureClass(err)
}

// proxyUDPRelayFailure names why the proxy's UDP relay could not be used and
// the action that fits that cause. Only an authentication failure points at
// the credentials; a timeout, refusal, handshake failure or refused UDP
// ASSOCIATE each needs a different check. The address and credentials never
// appear in either string.
func proxyUDPRelayFailure(err error) (class string, action string) {
	if err == nil {
		return "dial error", "check the proxy address and that it allows UDP ASSOCIATE"
	}
	var replyErr *socks5ReplyError
	if errors.As(err, &replyErr) {
		return "udp associate refused: " + replyErr.reason(), "use a proxy that allows UDP ASSOCIATE"
	}
	text := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, errSocks5AuthRejected),
		errors.Is(err, errSocks5CredentialsMissing),
		errors.Is(err, errSocks5CredentialsInvalid),
		errors.Is(err, errSocks5NoAcceptableMethod),
		strings.Contains(text, "authentication failed"),
		strings.Contains(text, "no acceptable authentication method"),
		strings.Contains(text, "requires credentials"):
		return "authentication failed", "check the proxy credentials"
	case errors.Is(err, context.Canceled):
		return "check cancelled", "the check was cancelled and runs again later"
	case errors.Is(err, syscall.ECONNREFUSED), strings.Contains(text, "connection refused"):
		return "connection refused", "check the proxy address and port"
	case errors.Is(err, context.DeadlineExceeded), isTimeoutError(err), strings.Contains(text, "timeout"):
		return "timed out", "check the proxy is reachable and not overloaded"
	case strings.Contains(text, "udp associate"):
		return "udp associate refused", "use a proxy that allows UDP ASSOCIATE"
	case strings.Contains(text, "socks5"),
		strings.Contains(text, "eof"),
		strings.Contains(text, "connection reset"):
		return "handshake failed", "check the proxy speaks SOCKS5"
	}
	return "dial error", "check the proxy address and network path"
}

// logProxyUDPResult says so once per change of answer for an identity, so a
// fleet of proxies produces one line each, not one per attempt. The slot is
// named in the same `slot=proxy:<addr>` form every other provider line uses,
// so one grep for a slot finds its UDP verdict next to its auth and control
// lines, and each line that disables h3 says what to do about it.
func logProxyUDPResult(settings *connect.ProxySettings, previous *proxyUDPResult, result proxyUDPResult) {
	if previous != nil && previous.Status == result.Status {
		return
	}
	slot := providerSlotDisplay(settings)
	switch result.Status {
	case proxyUDPOK:
		tlog("[proxy][udp] slot=%s udp relay ok, exit %s matches tcp; h3 allowed\n", slot, result.UDPExit)
	case proxyUDPExitMismatch:
		tlog("[proxy][udp] slot=%s udp relay exits from %s but tcp from %s; h3 and client udp disabled for this slot, tcp only; action: check where udp and tcp egress diverge on this proxy\n", slot, result.UDPExit, result.TCPExit)
	case proxyUDPNoRelay:
		class, action := proxyUDPRelayFailure(result.Err)
		tlog("[proxy][udp] slot=%s udp relay unavailable (%s); h3 and client udp disabled for this slot, tcp only; action: %s\n", slot, class, action)
	default:
		if result.UDPExit == "" {
			// no UDP exit was learned, so say nothing about the relay
			tlog("[proxy][udp] slot=%s udp check not finished (%s); h3 allowed, checking again soon\n", slot, proxyUDPUnfinishedReason(result.Err))
			return
		}
		tlog("[proxy][udp] slot=%s udp relay works (exit %s) but the tcp exit could not be learned (%s); h3 allowed, checking again soon\n", slot, result.UDPExit, dialFailureClass(result.Err))
	}
}

// size is how many identities the store currently remembers.
func (self *proxyUDPCheckStore) size() int {
	self.mu.Lock()
	defer self.mu.Unlock()
	return len(self.entries)
}
