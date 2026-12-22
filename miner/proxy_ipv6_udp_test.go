package miner

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"
)

type ipv6STUNPacketConn struct {
	destination *net.UDPAddr
	mapped      net.IP
	source      *net.UDPAddr
	request     []byte
	read        bool
}

func (c *ipv6STUNPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	if c.read {
		return 0, nil, errors.New("no more packets")
	}
	c.read = true
	response := make([]byte, 44)
	binary.BigEndian.PutUint16(response[0:2], stunBindingSuccess)
	binary.BigEndian.PutUint16(response[2:4], 24)
	binary.BigEndian.PutUint32(response[4:8], stunMagicCookie)
	copy(response[8:20], c.request[8:20])
	binary.BigEndian.PutUint16(response[20:22], stunAttrMapped)
	binary.BigEndian.PutUint16(response[22:24], 20)
	response[25] = stunFamilyIpv6
	copy(response[28:44], c.mapped.To16())
	source := c.destination
	if c.source != nil {
		source = c.source
	}
	return copy(p, response), source, nil
}
func (c *ipv6STUNPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	c.request = append([]byte(nil), p...)
	c.destination = addr.(*net.UDPAddr)
	return len(p), nil
}
func (*ipv6STUNPacketConn) Close() error                     { return nil }
func (*ipv6STUNPacketConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (*ipv6STUNPacketConn) SetDeadline(time.Time) error      { return nil }
func (*ipv6STUNPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (*ipv6STUNPacketConn) SetWriteDeadline(time.Time) error { return nil }

func TestProxyIPv6UDPExit(t *testing.T) {
	pc := &ipv6STUNPacketConn{mapped: net.ParseIP("2001:db8::42")}
	dst := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3478}
	exit, err := proxyIPv6UDPExit(context.Background(), pc, dst)
	if err != nil || exit != "2001:db8::42" {
		t.Fatalf("exit %q: %v", exit, err)
	}
	if _, err := proxyIPv6UDPExit(context.Background(), pc, &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 3478}); err == nil {
		t.Fatal("accepted IPv4 destination")
	}
}

func TestProxyIPv6UDPExitRejectsUntrustedReply(t *testing.T) {
	dst := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3478}
	for _, tc := range []struct {
		name   string
		mapped string
		source *net.UDPAddr
	}{
		{"wrong source port", "2001:db8::42", &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3479}},
		{"mapped IPv4", "192.0.2.42", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pc := &ipv6STUNPacketConn{mapped: net.ParseIP(tc.mapped), source: tc.source}
			if exit, err := proxyIPv6UDPExit(context.Background(), pc, dst); err == nil {
				t.Fatalf("accepted untrusted exit %q", exit)
			}
		})
	}
}

func TestProxyIPv6UDPStatus(t *testing.T) {
	for _, tc := range []struct{ tcp, udp, want string }{
		{"2001:db8::1", "2001:db8:0:0::1", "yes"},
		{"2001:db8::1", "2001:db8::2", "mismatch"},
		{"", "2001:db8::1", "unknown"},
		{"192.0.2.1", "192.0.2.1", "unknown"},
	} {
		if got := proxyIPv6UDPStatus(tc.tcp, tc.udp); got != tc.want {
			t.Errorf("%q, %q: got %q want %q", tc.tcp, tc.udp, got, tc.want)
		}
	}
}

type udpReplyTimeoutErr struct{}

func (udpReplyTimeoutErr) Error() string   { return "reply window timeout" }
func (udpReplyTimeoutErr) Timeout() bool   { return true }
func (udpReplyTimeoutErr) Temporary() bool { return true }

type timeoutIPv6UDPConn struct{}

func (timeoutIPv6UDPConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, udpReplyTimeoutErr{}
}
func (timeoutIPv6UDPConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }
func (timeoutIPv6UDPConn) Close() error                              { return nil }
func (timeoutIPv6UDPConn) LocalAddr() net.Addr                       { return &net.UDPAddr{} }
func (timeoutIPv6UDPConn) SetDeadline(time.Time) error               { return nil }
func (timeoutIPv6UDPConn) SetReadDeadline(time.Time) error           { return nil }
func (timeoutIPv6UDPConn) SetWriteDeadline(time.Time) error          { return nil }

func TestProxyIPv6UDPExitCallerDeadlineIsIncomplete(t *testing.T) {
	base := time.Now()
	oldNow := proxyIPv6UDPNow
	proxyIPv6UDPNow = func() time.Time { return base }
	t.Cleanup(func() { proxyIPv6UDPNow = oldNow })
	ctx, cancel := context.WithDeadline(context.Background(), base.Add(time.Second))
	defer cancel()
	dst := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3478}
	_, err := proxyIPv6UDPExit(ctx, timeoutIPv6UDPConn{}, dst)
	if err == nil || !isProxyIPv6STUNIncomplete(err) {
		t.Fatalf("caller-capped timeout err = %v, want STUN incomplete", err)
	}
	// Without a caller cap the full reply window elapsed and the result is
	// the ordinary no-reply error, not an incomplete exchange.
	_, err = proxyIPv6UDPExit(context.Background(), timeoutIPv6UDPConn{}, dst)
	if err == nil || isProxyIPv6STUNIncomplete(err) {
		t.Fatalf("full-window timeout err = %v, want ordinary no-reply error", err)
	}
}
