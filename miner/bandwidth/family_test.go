package bandwidth

import (
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// Tests for the IPv6 lanes of the byte counters: the socket wrappers credit a
// v6 endpoint to both its base counter and the matching v6 counter, and the
// lane snapshot reads the pairs together so a reader never derives a negative
// IPv4 figure.

// familyConn is mockConn with a settable remote address, so one test can drive
// an IPv4 connection and the next an IPv6 one.
type familyConn struct {
	*mockConn
	remote net.Addr
}

func newFamilyConn(remote net.Addr) *familyConn {
	return &familyConn{mockConn: newMockConn(), remote: remote}
}

func (c *familyConn) RemoteAddr() net.Addr { return c.remote }

// familyPacketConn is a PacketConn whose reads and writes report a chosen peer
// address.
type familyPacketConn struct {
	mu       sync.Mutex
	readAddr net.Addr
	readBuf  []byte
	writes   int
}

func (p *familyPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := copy(b, p.readBuf)
	return n, p.readAddr, nil
}

func (p *familyPacketConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writes += len(b)
	return len(b), nil
}

func (p *familyPacketConn) Close() error                       { return nil }
func (p *familyPacketConn) LocalAddr() net.Addr                { return &net.UDPAddr{} }
func (p *familyPacketConn) SetDeadline(_ time.Time) error      { return nil }
func (p *familyPacketConn) SetReadDeadline(_ time.Time) error  { return nil }
func (p *familyPacketConn) SetWriteDeadline(_ time.Time) error { return nil }

func TestAddrIsV6(t *testing.T) {
	for _, tc := range []struct {
		name string
		addr net.Addr
		want bool
	}{
		{"nil", nil, false},
		{"tcp v4", &net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 443}, false},
		{"tcp v6", &net.TCPAddr{IP: net.ParseIP("2001:db8::7"), Port: 443}, true},
		{"udp v4", &net.UDPAddr{IP: net.ParseIP("198.51.100.9"), Port: 1080}, false},
		{"udp v6", &net.UDPAddr{IP: net.ParseIP("2001:db8::9"), Port: 1080}, true},
		{"empty tcp", &net.TCPAddr{}, false},
		{"string v6 with port", stringAddr("[2001:db8::1]:443"), true},
		{"string v6 zone", stringAddr("[fe80::1%eth0]:443"), true},
		{"string v4", stringAddr("192.0.2.1:80"), false},
		{"unparseable", stringAddr("proxy.example:1080"), false},
	} {
		if got := addrIsV6(tc.addr); got != tc.want {
			t.Errorf("%s: addrIsV6 = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// stringAddr is a net.Addr whose String form is the only address it carries,
// the shape a caller-defined address type can have.
type stringAddr string

func (a stringAddr) Network() string { return "custom" }
func (a stringAddr) String() string  { return string(a) }

func TestConnCreditsTheIPv6Lane(t *testing.T) {
	bw := &ProxyBandwidth{}
	conn := NewConn(newFamilyConn(&net.TCPAddr{IP: net.ParseIP("2001:db8::5"), Port: 443}), bw, "")
	buf := make([]byte, 16)
	conn.Conn.(*familyConn).readBuf.WriteString(strings.Repeat("x", 16))
	if _, err := conn.Read(buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if _, err := conn.Write([]byte(strings.Repeat("y", 8))); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := bw.TotalRx.Load(); got != 16 {
		t.Errorf("total rx = %d, want 16", got)
	}
	if got := bw.TotalRxV6.Load(); got != 16 {
		t.Errorf("total rx v6 = %d, want 16", got)
	}
	if got := bw.TotalTx.Load(); got != 8 {
		t.Errorf("total tx = %d, want 8", got)
	}
	if got := bw.TotalTxV6.Load(); got != 8 {
		t.Errorf("total tx v6 = %d, want 8", got)
	}
}

func TestConnLeavesTheIPv4LaneEmpty(t *testing.T) {
	bw := &ProxyBandwidth{}
	conn := NewConn(newFamilyConn(&net.TCPAddr{IP: net.ParseIP("203.0.113.5"), Port: 443}), bw, "")
	conn.Conn.(*familyConn).readBuf.WriteString(strings.Repeat("x", 32))
	buf := make([]byte, 32)
	if _, err := conn.Read(buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := bw.TotalRx.Load(); got != 32 {
		t.Errorf("total rx = %d, want 32", got)
	}
	if got := bw.TotalRxV6.Load(); got != 0 {
		t.Errorf("total rx v6 = %d, want 0 for an IPv4 peer", got)
	}
	// The derived IPv4 share is the whole base figure.
	if lanes := bw.TrafficLanes(); lanes.TotalRx != 32 || lanes.TotalRxV6 != 0 {
		t.Errorf("lanes = %+v", lanes)
	}
}

func TestPacketConnCreditsThePeerFamily(t *testing.T) {
	bw := &ProxyBandwidth{}
	pc := &familyPacketConn{
		readAddr: &net.UDPAddr{IP: net.ParseIP("2001:db8::20"), Port: 443},
		readBuf:  []byte(strings.Repeat("p", 20)),
	}
	conn := NewPacketConn(pc, bw, "")
	buf := make([]byte, 64)
	if _, _, err := conn.ReadFrom(buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if _, err := conn.WriteTo([]byte(strings.Repeat("q", 10)), &net.UDPAddr{IP: net.ParseIP("192.0.2.20"), Port: 443}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := bw.TotalRxV6.Load(); got != 20 {
		t.Errorf("total rx v6 = %d, want 20 (peer was IPv6)", got)
	}
	if got := bw.TotalTxV6.Load(); got != 0 {
		t.Errorf("total tx v6 = %d, want 0 (destination was IPv4)", got)
	}
	if got := bw.TotalTx.Load(); got != 10 {
		t.Errorf("total tx = %d, want 10", got)
	}
}

func TestTrafficLanesAndSnapshotCopyThePairs(t *testing.T) {
	bw := &ProxyBandwidth{}
	bw.addTraffic(&bw.BillableRx, &bw.BillableRxV6, 40, true)
	bw.addTraffic(&bw.BillableTx, &bw.BillableTxV6, 10, true)
	bw.addTraffic(&bw.TotalRx, &bw.TotalRxV6, 100, false)
	bw.addTraffic(&bw.TotalTx, &bw.TotalTxV6, 60, true)

	lanes := bw.TrafficLanes()
	want := TrafficLanes{
		BillableRx: 40, BillableRxV6: 40,
		BillableTx: 10, BillableTxV6: 10,
		TotalRx: 100, TotalRxV6: 0,
		TotalTx: 60, TotalTxV6: 60,
	}
	if lanes != want {
		t.Fatalf("lanes = %+v, want %+v", lanes, want)
	}

	copied := bw.Snapshot().TrafficLanes()
	if copied != want {
		t.Fatalf("snapshot lanes = %+v, want %+v", copied, want)
	}
}

// An IPv6 credit writes the base and the v6 counter under the traffic lock, so
// a lane read can never show more v6 bytes than its base.
func TestTrafficLanesNeverSeesV6AboveBase(t *testing.T) {
	bw := &ProxyBandwidth{}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 2_000; i++ {
			bw.addTraffic(&bw.TotalRx, &bw.TotalRxV6, 64, true)
		}
		close(stop)
	}()
	for {
		select {
		case <-stop:
			wg.Wait()
			return
		default:
		}
		if lanes := bw.TrafficLanes(); lanes.TotalRxV6 > lanes.TotalRx {
			t.Fatalf("v6 above base: %+v", lanes)
		}
	}
}
