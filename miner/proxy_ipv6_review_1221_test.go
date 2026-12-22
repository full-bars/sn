package miner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestIPv6ReviewHangupErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{io.EOF, true}, {syscall.ECONNRESET, true},
		{fmt.Errorf("wrapped: %w", syscall.Errno(10054)), true},
		{syscall.Errno(10053), true},
		{fmt.Errorf("wrapped: %w", syscall.Errno(10053)), true},
		{errors.New("other"), false},
	} {
		if got := isProxyIPv6ConnectHangupErr(tc.err); got != tc.want {
			t.Errorf("%v: got %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestIPv6ReviewTCPExitObservationTime(t *testing.T) {
	now := time.Now()
	r := proxyIPv6Result{TCPExit: "2001:db8::1", At: now.Add(-time.Hour)}
	if _, _, ok := r.freshTCPExit(now); ok {
		t.Fatal("restored exit without observation time was reused")
	}
	r.tcpExitAt = now.Add(-proxyTCPExitMaxAge)
	if _, _, ok := r.freshTCPExit(now); ok {
		t.Fatal("expired observation was reused")
	}
	r.tcpExitAt = now.Add(-time.Hour)
	if _, at, ok := r.freshTCPExit(now); !ok || !at.Equal(r.tcpExitAt) {
		t.Fatal("fresh observation was not reused")
	}
}

func TestIPv6ReviewUDPWithoutTCPExit(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	for _, tc := range []struct {
		name   string
		v4     bool
		udpErr error
		want   string
		calls  int32
	}{
		{"relay unavailable", true, nil, "no", 0},
		{"associate refusal without tcp exit", false, proxyIPv6UDPNoError{error: errors.New("refused"), refused: true}, "no", 1},
		{"stun silence without tcp exit", false, proxyIPv6UDPNoError{error: errors.New("timeout")}, "unknown", 1},
		{"inconclusive", false, errors.New("timeout"), "unknown", 1},
		{"udp exit alone", false, nil, "unknown", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newIPv6StageDials(0, nil, nil, "", errors.New("TCP exit failed"), "2001:db8::1", tc.udpErr)
			ctx := context.Background()
			if tc.v4 {
				ctx = withIPv4UDPEvidence(ctx, ipv4UDPEvidence{status: proxyUDPNoRelay, relayUnavailable: true, expires: proxyIPv6StageNow().Add(proxyIPv4UDPProofMaxAge)})
			}
			got, ok := runProxyIPv6Stage(ctx, settings, proxyIPv6Result{}, time.Now(), d.dials)
			if !ok || got.UDP != tc.want || got.TCPExit != "" || got.UDPExit != "" || d.udpExitRuns.Load() != tc.calls {
				t.Fatalf("got %+v measured=%v calls=%d", got, ok, d.udpExitRuns.Load())
			}
		})
	}
}

func TestIPv6ReviewStage3SilentStunWithoutTcpExitStaysUnknown(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	d := newIPv6StageDials(0, nil, nil, "", errors.New("TCP exit failed"), "", proxyIPv6UDPNoError{error: errors.New("stun timeout")})
	res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, d.dials)
	if !ok || res.Status != proxyIPv6Yes || res.UDP != "unknown" || res.TCPExit != "" || res.UDPExit != "" {
		t.Fatalf("got %+v, %v; want yes with udp unknown", res, ok)
	}
	if d.udpExitRuns.Load() != 1 {
		t.Fatalf("udp exit runs = %d, want 1", d.udpExitRuns.Load())
	}
}

func TestIPv6ReviewIPv4ResolverContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	called := false
	_, err := resolveProxyIPv4UDPAddrWith(ctx, "stun.example:3478", func(got context.Context, network, host string) ([]net.IP, error) {
		called = true
		if got != ctx || network != "ip4" || host != "stun.example" {
			t.Fatal("wrong lookup arguments")
		}
		cancel()
		return nil, got.Err()
	})
	if !called || !errors.Is(err, context.Canceled) {
		t.Fatalf("called=%v err=%v", called, err)
	}
}

func stubIPv6ConfirmWait(t *testing.T) *atomic.Int32 {
	t.Helper()
	oldWait := proxyIPv6ConfirmWait
	var calls atomic.Int32
	proxyIPv6ConfirmWait = func(context.Context, time.Duration) error {
		calls.Add(1)
		return nil
	}
	t.Cleanup(func() { proxyIPv6ConfirmWait = oldWait })
	return &calls
}

func TestIPv6ReviewStage1SoftFailureNeedsSecondObservation(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	t.Run("transient soft failure recovers on the confirmation pass", func(t *testing.T) {
		oldWait := proxyIPv6ConfirmWait
		var waits atomic.Int32
		proxyIPv6ConfirmWait = func(_ context.Context, delay time.Duration) error {
			if delay != proxyIPv6ConfirmDelay || delay <= 0 {
				t.Errorf("confirmation delay = %v, want %v", delay, proxyIPv6ConfirmDelay)
			}
			waits.Add(1)
			return nil
		}
		t.Cleanup(func() { proxyIPv6ConfirmWait = oldWait })
		var connectCalls, controlCalls atomic.Int32
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				// first pass: both targets answer 0x01; second pass: first target answers 0x00
				if connectCalls.Add(1) <= 2 {
					return 0x01, nil
				}
				return 0x00, nil
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				controlCalls.Add(1)
				return 0x00, nil
			},
			tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				return "2001:db8::1", nil
			},
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				return "2001:db8::1", nil
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok || res.Status != proxyIPv6Yes || res.UDP != "yes" {
			t.Fatalf("got %+v, %v; want yes/yes", res, ok)
		}
		if connectCalls.Load() != 3 || controlCalls.Load() != 1 || waits.Load() != 1 {
			t.Fatalf("connect=%d control=%d waits=%d, want 3,1,1", connectCalls.Load(), controlCalls.Load(), waits.Load())
		}
	})

	t.Run("two soft passes record no after the pause", func(t *testing.T) {
		waits := stubIPv6ConfirmWait(t)
		var connectCalls, controlCalls, exitCalls atomic.Int32
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				connectCalls.Add(1)
				return 0x01, nil
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				controlCalls.Add(1)
				return 0x00, nil
			},
			tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				exitCalls.Add(1)
				return "2001:db8::1", nil
			},
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				exitCalls.Add(1)
				return "2001:db8::1", nil
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok || res.Status != proxyIPv6No || res.UDP != "unknown" {
			t.Fatalf("got %+v, %v; want no/unknown", res, ok)
		}
		if connectCalls.Load() != 4 || controlCalls.Load() != 1 || waits.Load() != 1 {
			t.Fatalf("connect=%d control=%d waits=%d, want 4,1,1", connectCalls.Load(), controlCalls.Load(), waits.Load())
		}
		if exitCalls.Load() != 0 {
			t.Fatalf("stage 2/3 ran %d times after a no, want 0", exitCalls.Load())
		}
	})

	t.Run("deterministic ruleset refusal confirms and stays immediate", func(t *testing.T) {
		waits := stubIPv6ConfirmWait(t)
		var connectCalls, controlCalls atomic.Int32
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				connectCalls.Add(1)
				return 0x02, nil
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				controlCalls.Add(1)
				return 0x00, nil
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok || res.Status != proxyIPv6No {
			t.Fatalf("got %+v, %v; want no", res, ok)
		}
		if connectCalls.Load() != 4 || controlCalls.Load() != 0 || waits.Load() != 0 {
			t.Fatalf("connect=%d control=%d waits=%d, want 4,0,0 (two targets plus two confirmations)", connectCalls.Load(), controlCalls.Load(), waits.Load())
		}
	})
}

func TestIPv6ReviewStage2BoundsEachAddressAndInterleavesHosts(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	hosts := []string{"api6.example", "ipv6.example"}
	type attempt struct {
		hasDeadline bool
		remaining   time.Duration
	}
	var mu sync.Mutex
	var resolveAttempts []attempt
	resolve := func(ctx context.Context, host string) ([]net.IP, error) {
		deadline, hasDeadline := ctx.Deadline()
		remaining := time.Duration(0)
		if hasDeadline {
			remaining = time.Until(deadline)
		}
		mu.Lock()
		resolveAttempts = append(resolveAttempts, attempt{hasDeadline: hasDeadline, remaining: remaining})
		mu.Unlock()
		if host == "api6.example" {
			return []net.IP{
				net.ParseIP("2001:db8:1::1"),
				net.ParseIP("2001:db8:1::2"),
				net.ParseIP("2001:db8:1::3"),
			}, nil
		}
		return []net.IP{net.ParseIP("2001:db8:2::1")}, nil
	}
	var dialed []string
	var attempts []attempt
	var wg sync.WaitGroup
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		deadline, hasDeadline := ctx.Deadline()
		remaining := time.Duration(0)
		if hasDeadline {
			remaining = time.Until(deadline)
		}
		mu.Lock()
		attempts = append(attempts, attempt{hasDeadline: hasDeadline, remaining: remaining})
		mu.Unlock()
		client, server := net.Pipe()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer server.Close()
			var greet [3]byte
			if _, err := io.ReadFull(server, greet[:]); err != nil {
				return
			}
			if _, err := server.Write([]byte{5, 0}); err != nil {
				return
			}
			var req [22]byte
			if _, err := io.ReadFull(server, req[:]); err != nil {
				return
			}
			mu.Lock()
			dialed = append(dialed, net.IP(req[4:20]).String())
			mu.Unlock()
			_, _ = server.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0})
		}()
		return client, nil
	}
	if _, err := proxyIPv6TCPExitWith(context.Background(), settings, hosts, resolve, dial); err == nil {
		t.Fatal("expected every CONNECT to fail")
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	wantOrder := []string{"2001:db8:1::1", "2001:db8:2::1", "2001:db8:1::2", "2001:db8:1::3"}
	if len(dialed) != len(wantOrder) {
		t.Fatalf("dialed = %v, want %v", dialed, wantOrder)
	}
	for i := range wantOrder {
		if dialed[i] != wantOrder[i] {
			t.Fatalf("dialed order = %v, want %v", dialed, wantOrder)
		}
	}
	if len(resolveAttempts) != len(hosts) {
		t.Fatalf("resolve deadline records = %d, want %d (one per lazily resolved host)", len(resolveAttempts), len(hosts))
	}
	if len(attempts) != len(wantOrder) {
		t.Fatalf("attempt deadline records = %d, want %d", len(attempts), len(wantOrder))
	}
	for name, records := range map[string][]attempt{"resolve": resolveAttempts, "dial": attempts} {
		for i, a := range records {
			if !a.hasDeadline {
				t.Fatalf("%s %d context had no deadline, want a bounded per-address deadline", name, i)
			}
			if a.remaining <= proxyIPv6TCPExitAttemptLimit-time.Second || a.remaining > proxyIPv6TCPExitAttemptLimit {
				t.Fatalf("%s %d remaining = %v, want the %v per-address bound", name, i, a.remaining, proxyIPv6TCPExitAttemptLimit)
			}
		}
	}
}

type failSTUNPacketConn struct {
	setWriteErr error
	writeErr    error
	readErr     error
}

func (c *failSTUNPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, c.readErr
}

func (c *failSTUNPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return len(p), nil
}

func (*failSTUNPacketConn) Close() error                      { return nil }
func (*failSTUNPacketConn) LocalAddr() net.Addr               { return &net.UDPAddr{} }
func (*failSTUNPacketConn) SetDeadline(time.Time) error       { return nil }
func (c *failSTUNPacketConn) SetReadDeadline(time.Time) error { return nil }
func (c *failSTUNPacketConn) SetWriteDeadline(time.Time) error {
	return c.setWriteErr
}

func TestIPv6ReviewSTUNLocalIOFailureIsNotServerEvidence(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	servers := []string{"[2001:db8::1]:19302", "[2001:db8::2]:3478"}
	resolveOK := func(_ context.Context, server string) (*net.UDPAddr, error) {
		return resolveProxyIPv6UDPAddr(context.Background(), server)
	}
	stunV6 := func(ctx context.Context, pc net.PacketConn, dst *net.UDPAddr) (string, error) {
		return proxyIPv6UDPExit(ctx, pc, dst)
	}
	for _, tc := range []struct {
		name   string
		pc     *failSTUNPacketConn
		wantNo bool
	}{
		{"deadline setter fails before send", &failSTUNPacketConn{setWriteErr: net.ErrClosed}, false},
		{"write fails before send", &failSTUNPacketConn{writeErr: net.ErrClosed}, false},
		{"read fails after send", &failSTUNPacketConn{readErr: net.ErrClosed}, false},
		{"silent servers still count", &failSTUNPacketConn{readErr: ipv6TestTimeout{}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withIPv4UDPStatus(context.Background(), proxyUDPOK)
			open := func(context.Context, *connect.ProxySettings) (net.PacketConn, error) {
				return tc.pc, nil
			}
			_, err := proxyIPv6STUNExitWith(ctx, settings, servers, open, resolveOK, stunV6, nil)
			var udpNo proxyIPv6UDPNoError
			if got := errors.As(err, &udpNo); got != tc.wantNo {
				t.Fatalf("got err %v (udp no = %v), want udp no = %v", err, got, tc.wantNo)
			}
		})
	}
}

func TestIPv6ReviewSTUNLookupStallLeavesTimeForFallback(t *testing.T) {
	oldTimeout := udpCheckReplyTimeout
	udpCheckReplyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { udpCheckReplyTimeout = oldTimeout })

	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	servers := []string{"stall.example:19302", "good.example:3478"}
	stageCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var calls atomic.Int32
	resolve := func(ctx context.Context, server string) (*net.UDPAddr, error) {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3478}, nil
	}
	openOK := func(context.Context, *connect.ProxySettings) (net.PacketConn, error) {
		return &ipv6STUNPacketConn{}, nil
	}
	stunV6 := func(_ context.Context, _ net.PacketConn, dst *net.UDPAddr) (string, error) {
		if dst.IP.String() != "2001:db8::1" {
			return "", errors.New("unexpected destination")
		}
		return "2001:db8::42", nil
	}
	if exit, err := proxyIPv6STUNExitWith(stageCtx, settings, servers, openOK, resolve, stunV6, nil); err != nil || exit != "2001:db8::42" {
		t.Fatalf("got %q, %v; want 2001:db8::42, nil", exit, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("resolve calls = %d, want 2", calls.Load())
	}
}

func TestIPv6ReviewIPv4STUNLookupStallLeavesTimeForFallback(t *testing.T) {
	oldTimeout := udpCheckReplyTimeout
	udpCheckReplyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { udpCheckReplyTimeout = oldTimeout })

	servers := []string{"stall.example:19302", "good.example:3478"}
	stageCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var calls atomic.Int32
	resolve := func(ctx context.Context, server string) (*net.UDPAddr, error) {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 3478}, nil
	}
	pc := &ipv6STUNPacketConn{mapped: net.ParseIP("2001:db8::42")}
	if !proxyIPv4STUNAliveWith(stageCtx, pc, servers, resolve) {
		t.Fatal("live IPv4 STUN check returned false after a stalled first lookup left time for the fallback")
	}
	if calls.Load() != 2 {
		t.Fatalf("resolve calls = %d, want 2", calls.Load())
	}
}

func TestIPv6ReviewPolicyRefusalNeedsUnrelatedDestinations(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		confirmCode byte
		confirmErr  error
		wantStatus  proxyIPv6Status
		wantConnect int32
		wantControl int32
		wantExits   int32
	}{
		{
			name:        "unrelated destination reachable yields yes",
			confirmCode: 0x05,
			wantStatus:  proxyIPv6Yes,
			wantConnect: 3,
			wantExits:   2,
		},
		{
			name:        "unrelated destinations refused yields no",
			confirmCode: 0x02,
			wantStatus:  proxyIPv6No,
			wantConnect: 4,
		},
		{
			name:        "unrelated confirmation timeout stays unknown",
			confirmErr:  errors.New("confirm timeout"),
			wantStatus:  proxyIPv6Unknown,
			wantConnect: 4,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var connectCalls, controlCalls, exitCalls atomic.Int32
			probeTargets := map[string]bool{}
			for _, target := range proxyIPv6Targets {
				probeTargets[target] = true
			}
			dials := proxyIPv6Dials{
				connect: func(_ context.Context, _ *connect.ProxySettings, target string) (byte, error) {
					connectCalls.Add(1)
					if probeTargets[target] {
						return 0x02, nil
					}
					return tc.confirmCode, tc.confirmErr
				},
				control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
					controlCalls.Add(1)
					return 0x00, nil
				},
				tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
				udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok {
				t.Fatal("stage reported no measurement")
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("status = %s, want %s", res.Status, tc.wantStatus)
			}
			if connectCalls.Load() != tc.wantConnect || controlCalls.Load() != tc.wantControl || exitCalls.Load() != tc.wantExits {
				t.Fatalf("calls connect=%d control=%d exits=%d, want %d,%d,%d", connectCalls.Load(), controlCalls.Load(), exitCalls.Load(), tc.wantConnect, tc.wantControl, tc.wantExits)
			}
		})
	}
}

// A pass mixing a ruleset refusal with a host-unreachable result must also be
// confirmed against unrelated IPv6 destinations before recording a hard no.
func TestIPv6ReviewMixedRulesetAndHostUnreachableNeedsConfirmation(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		probeCodes  [2]byte
		confirmCode byte
		wantStatus  proxyIPv6Status
		wantConnect int32
		wantControl int32
		wantExits   int32
	}{
		{
			name:        "mixed refusal confirmed reachable yields yes",
			probeCodes:  [2]byte{0x02, 0x04},
			confirmCode: 0x05,
			wantStatus:  proxyIPv6Yes,
			wantConnect: 3,
			wantExits:   2,
		},
		{
			name:        "mixed refusal confirmed refused yields no",
			probeCodes:  [2]byte{0x04, 0x02},
			confirmCode: 0x02,
			wantStatus:  proxyIPv6No,
			wantConnect: 4,
		},
		{
			name:        "pure host unreachable skips confirmation",
			probeCodes:  [2]byte{0x04, 0x04},
			confirmCode: 0x05,
			wantStatus:  proxyIPv6No,
			wantConnect: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var connectCalls, controlCalls, exitCalls atomic.Int32
			probeTargets := map[string]byte{}
			for i, target := range proxyIPv6Targets {
				probeTargets[target] = tc.probeCodes[i]
			}
			dials := proxyIPv6Dials{
				connect: func(_ context.Context, _ *connect.ProxySettings, target string) (byte, error) {
					connectCalls.Add(1)
					if code, ok := probeTargets[target]; ok {
						return code, nil
					}
					return tc.confirmCode, nil
				},
				control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
					controlCalls.Add(1)
					return 0x00, nil
				},
				tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
				udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok {
				t.Fatal("stage reported no measurement")
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("status = %s, want %s", res.Status, tc.wantStatus)
			}
			if connectCalls.Load() != tc.wantConnect || controlCalls.Load() != tc.wantControl || exitCalls.Load() != tc.wantExits {
				t.Fatalf("calls connect=%d control=%d exits=%d, want %d,%d,%d", connectCalls.Load(), controlCalls.Load(), exitCalls.Load(), tc.wantConnect, tc.wantControl, tc.wantExits)
			}
		})
	}
}

func TestIPv6ReviewStage2ResolvesHostsLazily(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	hosts := []string{"api6.example", "ipv6.example"}
	ctx := &deadlineCtx{Context: context.Background(), done: make(chan struct{})}
	var mu sync.Mutex
	var resolvedHosts []string
	resolve := func(_ context.Context, host string) ([]net.IP, error) {
		mu.Lock()
		resolvedHosts = append(resolvedHosts, host)
		mu.Unlock()
		if host == hosts[0] {
			return []net.IP{net.ParseIP("2001:db8::1")}, nil
		}
		// The fallback lookup stalls until the stage deadline.
		close(ctx.done)
		return nil, context.DeadlineExceeded
	}
	var dialedIP string
	dial := func(_ context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var greet [3]byte
			if _, err := io.ReadFull(server, greet[:]); err != nil {
				return
			}
			if _, err := server.Write([]byte{5, 0}); err != nil {
				return
			}
			var req [22]byte
			if _, err := io.ReadFull(server, req[:]); err != nil {
				return
			}
			mu.Lock()
			dialedIP = net.IP(req[4:20]).String()
			mu.Unlock()
			if _, err := server.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
				return
			}
			if _, err := http.ReadRequest(bufio.NewReader(server)); err != nil {
				return
			}
			body := "2001:db8::77\n"
			_, _ = fmt.Fprintf(server, "HTTP/1.0 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		}()
		return client, nil
	}
	exit, err := proxyIPv6TCPExitWith(ctx, settings, hosts, resolve, dial)
	if err != nil || exit != "2001:db8::77" {
		t.Fatalf("got %q, %v; want 2001:db8::77, nil", exit, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(resolvedHosts) != 1 || resolvedHosts[0] != "api6.example" {
		t.Fatalf("resolved hosts = %v, want only api6.example: a successful primary must not wait on fallback DNS", resolvedHosts)
	}
	if dialedIP != "2001:db8::1" {
		t.Fatalf("dialed IP = %q, want 2001:db8::1", dialedIP)
	}
}

func serveSocks5ConnectAction(conn net.Conn, action string, replyCode byte) {
	defer conn.Close()
	var greeting [3]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil {
		return
	}
	if action == "eof-greeting" {
		return
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return
	}
	var request [22]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil {
		return
	}
	if action == "eof-connect-reply" {
		return
	}
	_, _ = conn.Write([]byte{5, replyCode, 0, 1, 0, 0, 0, 0, 0, 0})
}

func TestOption1Stage1RulesetRefusalNoControl(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	if got := proxyIPv6Reply(0x02); got != proxyIPv6No {
		t.Fatalf("proxyIPv6Reply(0x02) = %s, want no", got)
	}

	var connectCalls, controlCalls atomic.Int32
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			connectCalls.Add(1)
			return 0x02, nil
		},
		control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			controlCalls.Add(1)
			return 0x00, nil
		},
	}
	res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
	if !ok {
		t.Fatal("stage reported no measurement")
	}
	if res.Status != proxyIPv6No {
		t.Fatalf("status = %s, want no", res.Status)
	}
	if connectCalls.Load() != 4 {
		t.Fatalf("connect calls = %d, want 4 (two targets plus two confirmation destinations)", connectCalls.Load())
	}
	if controlCalls.Load() != 0 {
		t.Fatalf("control calls = %d, want 0", controlCalls.Load())
	}
}

func TestOption1Stage1GeneralFailureAndHangupNeedsSecondPass(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name   string
		action string
		code   byte
	}{
		{"general failure 0x01", "reply", 0x01},
		{"connect reply EOF hangup", "eof-connect-reply", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			waits := stubIPv6ConfirmWait(t)
			var connectCalls, controlCalls atomic.Int32
			dials := proxyIPv6Dials{
				connect: func(ctx context.Context, s *connect.ProxySettings, target string) (byte, error) {
					connectCalls.Add(1)
					client, server := net.Pipe()
					defer client.Close()
					go serveSocks5ConnectAction(server, tc.action, tc.code)
					return proxyIPv6ConnectOnConn(ctx, client, s, net.ParseIP(target))
				},
				control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
					controlCalls.Add(1)
					return 0x00, nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok {
				t.Fatal("stage reported no measurement")
			}
			if res.Status != proxyIPv6No {
				t.Fatalf("status = %s, want no", res.Status)
			}
			if connectCalls.Load() != 4 {
				t.Fatalf("IPv6 connect calls = %d, want 4 (two passes over two targets)", connectCalls.Load())
			}
			if controlCalls.Load() != 1 {
				t.Fatalf("IPv4 control calls = %d, want 1", controlCalls.Load())
			}
			if waits.Load() != 1 {
				t.Fatalf("confirmation waits = %d, want 1", waits.Load())
			}
		})
	}
}

func TestOption1Stage1TimeoutNeedsSecondPass(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	waits := stubIPv6ConfirmWait(t)
	var connectCalls, controlCalls atomic.Int32
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			connectCalls.Add(1)
			return 0, proxyIPv6ConnectTimeout{errors.New("timeout")}
		},
		control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			controlCalls.Add(1)
			return 0x00, nil
		},
	}
	res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
	if !ok {
		t.Fatal("stage reported no measurement")
	}
	if res.Status != proxyIPv6No {
		t.Fatalf("status = %s, want no", res.Status)
	}
	if connectCalls.Load() != 4 {
		t.Fatalf("IPv6 connect calls = %d, want 4 (two passes over two targets)", connectCalls.Load())
	}
	if controlCalls.Load() != 1 {
		t.Fatalf("IPv4 control calls = %d, want 1", controlCalls.Load())
	}
	if waits.Load() != 1 {
		t.Fatalf("confirmation waits = %d, want 1", waits.Load())
	}
}

func TestOption1Stage1GreetingFailureAndFailedControlStayUnknown(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	t.Run("EOF during greeting stays unknown", func(t *testing.T) {
		var controlCalls atomic.Int32
		dials := proxyIPv6Dials{
			connect: func(ctx context.Context, s *connect.ProxySettings, target string) (byte, error) {
				client, server := net.Pipe()
				defer client.Close()
				go serveSocks5ConnectAction(server, "eof-greeting", 0)
				return proxyIPv6ConnectOnConn(ctx, client, s, net.ParseIP(target))
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				controlCalls.Add(1)
				return 0x00, nil
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok {
			t.Fatal("stage reported no measurement")
		}
		if res.Status != proxyIPv6Unknown {
			t.Fatalf("status = %s, want unknown", res.Status)
		}
		if controlCalls.Load() != 0 {
			t.Fatalf("control calls = %d, want 0 (greeting failure cannot become no)", controlCalls.Load())
		}
	})

	t.Run("0x01 with failed IPv4 control stays unknown", func(t *testing.T) {
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				return 0x01, nil
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				return 0, errors.New("proxy unreachable")
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok || res.Status != proxyIPv6Unknown {
			t.Fatalf("got %+v, %v; want unknown", res, ok)
		}
	})

	t.Run("CONNECT reply EOF with failed IPv4 control stays unknown", func(t *testing.T) {
		dials := proxyIPv6Dials{
			connect: func(ctx context.Context, s *connect.ProxySettings, target string) (byte, error) {
				client, server := net.Pipe()
				defer client.Close()
				go serveSocks5ConnectAction(server, "eof-connect-reply", 0)
				return proxyIPv6ConnectOnConn(ctx, client, s, net.ParseIP(target))
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				return 0, errors.New("proxy unreachable")
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok || res.Status != proxyIPv6Unknown {
			t.Fatalf("got %+v, %v; want unknown", res, ok)
		}
	})
}

func TestOption1Stage1MixedTargetSucceeds(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	for _, firstAction := range []string{"0x01", "eof-connect-reply"} {
		t.Run(firstAction, func(t *testing.T) {
			var calls atomic.Int32
			dials := proxyIPv6Dials{
				connect: func(ctx context.Context, s *connect.ProxySettings, target string) (byte, error) {
					n := calls.Add(1)
					if n == 1 {
						client, server := net.Pipe()
						defer client.Close()
						if firstAction == "0x01" {
							go serveSocks5ConnectAction(server, "reply", 0x01)
						} else {
							go serveSocks5ConnectAction(server, "eof-connect-reply", 0)
						}
						return proxyIPv6ConnectOnConn(ctx, client, s, net.ParseIP(target))
					}
					return 0x00, nil
				},
				tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					return "2001:db8::1", nil
				},
				udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					return "2001:db8::1", nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok || res.Status != proxyIPv6Yes || res.UDP != "yes" {
				t.Fatalf("got %+v, %v; want yes/yes", res, ok)
			}
		})
	}
}

func TestOption1Stage2CachedTCPExitReuseAndExpiry(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	// Pin the stage clock so the recorded exit time is exactly the passed
	// sweep time and the 6 hour boundary is deterministic.
	oldStageNow := proxyIPv6StageNow
	clock := time.Now()
	proxyIPv6StageNow = func() time.Time { return clock }
	t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })

	var tcpCalls atomic.Int32
	tcpAnswer := "2001:db8::1"
	udpAnswer := "2001:db8::1"
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			return 0x00, nil
		},
		tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			tcpCalls.Add(1)
			return tcpAnswer, nil
		},
		udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			return udpAnswer, nil
		},
	}

	// First run queries TCP exit.
	r1, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, t0, dials)
	if !ok || r1.TCPExit != "2001:db8::1" || tcpCalls.Load() != 1 {
		t.Fatalf("run 1: %+v, calls=%d", r1, tcpCalls.Load())
	}

	// Within 6h (at +2h): reuses cached TCP exit without calling tcpExit.
	r2, ok := runProxyIPv6Stage(context.Background(), settings, r1, t0.Add(2*time.Hour), dials)
	if !ok || r2.TCPExit != "2001:db8::1" || r2.UDP != "yes" || tcpCalls.Load() != 1 {
		t.Fatalf("run 2 (+2h): %+v, calls=%d, want reuse (calls=1)", r2, tcpCalls.Load())
	}

	// At +5h: still within 6h of t0, still reuses without extending the window.
	r3, ok := runProxyIPv6Stage(context.Background(), settings, r2, t0.Add(5*time.Hour), dials)
	if !ok || tcpCalls.Load() != 1 {
		t.Fatalf("run 3 (+5h): calls=%d, want 1", tcpCalls.Load())
	}

	// At +6h: window from t0 expired even though r3 ran at +5h; must re-query.
	r4, ok := runProxyIPv6Stage(context.Background(), settings, r3, t0.Add(proxyTCPExitMaxAge), dials)
	if !ok || tcpCalls.Load() != 2 {
		t.Fatalf("run 4 (+6h): calls=%d, want 2 (expired)", tcpCalls.Load())
	}

	// If proxy rotates IPv6 exit within 6h of r4, mismatch triggers fresh TCP exit check.
	tcpAnswer = "2001:db8::9"
	udpAnswer = "2001:db8::9"
	r5, ok := runProxyIPv6Stage(context.Background(), settings, r4, t0.Add(proxyTCPExitMaxAge+time.Hour), dials)
	if !ok || tcpCalls.Load() != 3 || r5.TCPExit != "2001:db8::9" || r5.UDP != "yes" {
		t.Fatalf("run 5 (rotated exit): %+v, calls=%d, want 3 and yes", r5, tcpCalls.Load())
	}
}

// A fresh Stage 2 TCP exit lookup is recorded at the decision clock, not the
// earlier sweep stamp: a long Stage 2 lookup must not age the exit early and
// turn STUN silence into unknown.
func TestIPv6ReviewFreshTCPExitRecordsLookupTime(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	oldStageNow := proxyIPv6StageNow
	clock := time.Now()
	proxyIPv6StageNow = func() time.Time { return clock }
	t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })
	dials := proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0x00, nil },
		tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			clock = clock.Add(4 * time.Second)
			return "2001:db8::1", nil
		},
		udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			clock = clock.Add(proxyTCPExitMaxAge - 2*time.Second)
			return "", proxyIPv6UDPNoError{error: errors.New("stun timeout")}
		},
	}
	res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, t0, dials)
	if !ok || res.Status != proxyIPv6Yes || res.UDP != "no" {
		t.Fatalf("got %+v, %v; want yes/no: the fresh TCP exit was still under six hours old at the decision", res, ok)
	}
}

// A reused TCP exit that expires during Stage 3 is refreshed before its
// matching UDP exit is accepted; an unexpired one keeps the fast path, and a
// failed refresh keeps UDP unknown.
func TestIPv6ReviewStage3RefreshesExpiredReusedTCPExit(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		tcpAt       time.Time
		tcpRefresh  error
		wantUDP     string
		wantTCPCall int32
	}{
		{"expired during stage refreshes and accepts", t0.Add(-(proxyTCPExitMaxAge - time.Second)), nil, "yes", 1},
		{"expired refresh failure stays unknown", t0.Add(-(proxyTCPExitMaxAge - time.Second)), errors.New("refresh failed"), "unknown", 1},
		{"fresh matching observation uses fast path", t0.Add(-time.Hour), errors.New("must not call"), "yes", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldStageNow := proxyIPv6StageNow
			clock := time.Now()
			proxyIPv6StageNow = func() time.Time { return clock }
			t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })
			var tcpCalls atomic.Int32
			dials := proxyIPv6Dials{
				connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0, nil },
				tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					tcpCalls.Add(1)
					if tc.tcpRefresh != nil {
						return "", tc.tcpRefresh
					}
					return "2001:db8::1", nil
				},
				udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					clock = clock.Add(2 * time.Second)
					return "2001:db8::1", nil
				},
			}
			previous := proxyIPv6Result{
				Status: proxyIPv6Yes, TCPExit: "2001:db8::1", UDP: "yes",
				At: t0.Add(-time.Hour), Interval: time.Hour, tcpExitAt: tc.tcpAt,
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, previous, t0, dials)
			if !ok || res.Status != proxyIPv6Yes || res.UDP != tc.wantUDP {
				t.Fatalf("result = %+v ok=%t, want yes/%s", res, ok, tc.wantUDP)
			}
			if got := tcpCalls.Load(); got != tc.wantTCPCall {
				t.Fatalf("tcpExit calls = %d, want %d", got, tc.wantTCPCall)
			}
			if tc.wantUDP == "yes" && tc.wantTCPCall > 0 && !res.tcpExitAt.Equal(t0.Add(2*time.Second)) {
				t.Fatalf("refreshed tcpExitAt = %v, want decision time", res.tcpExitAt)
			}
		})
	}
}

func TestOption1Stage3UDPAssociateRefusalProducesUDPNo(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	for _, replyCode := range []byte{0x02, 0x07, 0x08} {
		for _, tcpFails := range []bool{false, true} {
			name := "reply_" + string('0'+replyCode)
			if tcpFails {
				name += "_no_tcp_exit"
			}
			t.Run(name, func(t *testing.T) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				go func() {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					defer conn.Close()
					var greet [3]byte
					if _, err := io.ReadFull(conn, greet[:]); err != nil {
						return
					}
					_, _ = conn.Write([]byte{5, 0})
					var req [10]byte
					if _, err := io.ReadFull(conn, req[:]); err != nil {
						return
					}
					_, _ = conn.Write([]byte{5, replyCode, 0, 1, 0, 0, 0, 0, 0, 0})
				}()

				settings := &connect.ProxySettings{Network: "tcp", Address: ln.Addr().String()}
				tcpExit := func(context.Context, *connect.ProxySettings) (string, error) {
					return "2001:db8::1", nil
				}
				if tcpFails {
					tcpExit = func(context.Context, *connect.ProxySettings) (string, error) {
						return "", errors.New("TCP exit lookup failed")
					}
				}
				dials := proxyIPv6Dials{
					connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
						return 0x00, nil
					},
					tcpExit: tcpExit,
					udpExit: proxyIPv6STUNExit,
				}
				res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
				if !ok {
					t.Fatal("stage reported no measurement")
				}
				if res.Status != proxyIPv6Yes || res.UDP != "no" {
					t.Fatalf("got %+v, want status=yes udp=no", res)
				}
			})
		}
	}
}

func TestOption1Stage3RelaxedSourceIPAcceptsMatchingPortAndTxID(t *testing.T) {
	dst := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3478}
	pc := &ipv6STUNPacketConn{
		mapped: net.ParseIP("2001:db8::42"),
		source: &net.UDPAddr{IP: net.ParseIP("2001:db8::99"), Port: 3478},
	}
	exit, err := proxyIPv6UDPExit(context.Background(), pc, dst)
	if err != nil || exit != "2001:db8::42" {
		t.Fatalf("got %q, %v; want 2001:db8::42, nil", exit, err)
	}
}

func TestOption1BackoffScheduleTable(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		status proxyIPv6Status
		udp    string
		tcp    string
		udpIP  string
		want   []time.Duration
	}{
		{
			name:   "yes with udp unknown",
			status: proxyIPv6Yes,
			udp:    "unknown",
			tcp:    "2001:db8::1",
			want:   []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 12 * time.Hour, 12 * time.Hour},
		},
		{
			name:   "yes with udp no",
			status: proxyIPv6Yes,
			udp:    "no",
			tcp:    "2001:db8::1",
			want:   []time.Duration{6 * time.Hour, 12 * time.Hour, 24 * time.Hour, 72 * time.Hour, 72 * time.Hour},
		},
		{
			name:   "yes with udp yes",
			status: proxyIPv6Yes,
			udp:    "yes",
			tcp:    "2001:db8::1",
			udpIP:  "2001:db8::1",
			want:   []time.Duration{12 * time.Hour, 24 * time.Hour, 48 * time.Hour, 96 * time.Hour, 7 * 24 * time.Hour, 7 * 24 * time.Hour},
		},
		{
			name:   "ipv6 no",
			status: proxyIPv6No,
			udp:    "unknown",
			want:   []time.Duration{24 * time.Hour, 48 * time.Hour, 96 * time.Hour, 7 * 24 * time.Hour, 7 * 24 * time.Hour},
		},
		{
			name:   "ipv6 unknown",
			status: proxyIPv6Unknown,
			udp:    "unknown",
			want:   []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 12 * time.Hour, 12 * time.Hour},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var r proxyIPv6Result
			cur := now
			for i, want := range tc.want {
				r = r.measured(cur, tc.status, tc.udp, tc.tcp, tc.udpIP)
				if r.Interval != want {
					t.Fatalf("step %d: interval = %s, want %s", i, r.Interval, want)
				}
				cur = cur.Add(want)
			}
		})
	}

	// Transition from yes/no (at 72h) to yes/yes resets to 12h.
	r := proxyIPv6Result{Status: proxyIPv6Yes, UDP: "no", TCPExit: "2001:db8::1", At: now, Interval: 72 * time.Hour}
	r = r.measured(now.Add(72*time.Hour), proxyIPv6Yes, "yes", "2001:db8::1", "2001:db8::1")
	if r.Interval != 12*time.Hour {
		t.Fatalf("yes/no -> yes/yes interval = %s, want 12h", r.Interval)
	}
}

// stunTimeoutErr is a net.Error timeout for ReadFrom in the reply-window test.
type stunTimeoutErr struct{}

func (stunTimeoutErr) Error() string   { return "stun timeout" }
func (stunTimeoutErr) Timeout() bool   { return true }
func (stunTimeoutErr) Temporary() bool { return true }

// blockedSendSTUNConn advances the injected clock during WriteTo so a test can
// see whether the reply window starts before or after the send.
type blockedSendSTUNConn struct {
	now        time.Time
	advance    time.Duration
	writeDeads []time.Time
	readDeads  []time.Time
}

func (c *blockedSendSTUNConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, stunTimeoutErr{}
}
func (c *blockedSendSTUNConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.now = c.now.Add(c.advance)
	return len(p), nil
}
func (*blockedSendSTUNConn) Close() error                { return nil }
func (*blockedSendSTUNConn) LocalAddr() net.Addr         { return &net.UDPAddr{} }
func (*blockedSendSTUNConn) SetDeadline(time.Time) error { return nil }
func (c *blockedSendSTUNConn) SetReadDeadline(t time.Time) error {
	c.readDeads = append(c.readDeads, t)
	return nil
}
func (c *blockedSendSTUNConn) SetWriteDeadline(t time.Time) error {
	c.writeDeads = append(c.writeDeads, t)
	return nil
}

// A blocked local STUN send must not shorten the reply window: the read
// deadline is set after WriteTo returns, still capped by the context deadline.
func TestIPv6ReviewBlockedSTUNSendKeepsReplyWindow(t *testing.T) {
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	oldNow := proxyIPv6UDPNow
	conn := &blockedSendSTUNConn{now: base, advance: 3 * time.Second}
	proxyIPv6UDPNow = func() time.Time { return conn.now }
	t.Cleanup(func() { proxyIPv6UDPNow = oldNow })
	dst := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3478}
	if _, err := proxyIPv6UDPExit(context.Background(), conn, dst); err == nil {
		t.Fatal("want timeout error, got nil")
	}
	if len(conn.readDeads) == 0 || len(conn.writeDeads) == 0 {
		t.Fatal("no deadlines recorded")
	}
	if got := conn.readDeads[0].Sub(conn.writeDeads[0]); got != conn.advance {
		t.Fatalf("reply window starts %s after the write deadline, want %s: the read deadline was computed before the send", got, conn.advance)
	}
}

// A pass mixing a ruleset refusal (0x02) with a transient connect timeout
// reaches classifyProxyIPv6Attempts(..., true) as no once the timeout is
// ignored. It must still confirm the refusal against unrelated destinations
// before recording a hard no; inconclusive confirmation stays unknown.
func TestIPv6ReviewMixedRulesetAndTransientNeedsConfirmation(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	timeoutErr := proxyIPv6ConnectTimeout{errors.New("i/o timeout")}
	for _, tc := range []struct {
		name        string
		confirmCode byte
		confirmErr  error
		wantStatus  proxyIPv6Status
		wantConnect int32
		wantControl int32
	}{
		{"confirmed reachable yields yes", 0x05, nil, proxyIPv6Yes, 3, 0},
		{"confirmed refused yields no", 0x02, nil, proxyIPv6No, 4, 0},
		{"inconclusive confirmation stays unknown", 0, timeoutErr, proxyIPv6Unknown, 4, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var connectCalls, controlCalls atomic.Int32
			probeFirst := proxyIPv6Targets[0]
			dials := proxyIPv6Dials{
				connect: func(_ context.Context, _ *connect.ProxySettings, target string) (byte, error) {
					connectCalls.Add(1)
					if target == probeFirst {
						return 0x02, nil
					}
					if target == proxyIPv6Targets[1] {
						return 0, timeoutErr
					}
					return tc.confirmCode, tc.confirmErr
				},
				control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
					controlCalls.Add(1)
					return 0x00, nil
				},
				tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					return "2001:db8::1", nil
				},
				udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					return "2001:db8::1", nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok {
				t.Fatal("stage reported no measurement")
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("status = %s, want %s", res.Status, tc.wantStatus)
			}
			if connectCalls.Load() != tc.wantConnect || controlCalls.Load() != tc.wantControl {
				t.Fatalf("calls connect=%d control=%d, want %d,%d", connectCalls.Load(), controlCalls.Load(), tc.wantConnect, tc.wantControl)
			}
		})
	}
}
