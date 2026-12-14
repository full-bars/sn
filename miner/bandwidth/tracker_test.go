package bandwidth

import (
	"bytes"
	"net"
	"sync"
	"testing"
	"time"
)

// mockConn is a minimal net.Conn for testing.
type mockConn struct {
	net.Conn
	readBuf  *bytes.Buffer
	writeBuf *bytes.Buffer
}

func newMockConn() *mockConn {
	return &mockConn{
		readBuf:  &bytes.Buffer{},
		writeBuf: &bytes.Buffer{},
	}
}

func (m *mockConn) Read(b []byte) (int, error) {
	return m.readBuf.Read(b)
}

func (m *mockConn) Write(b []byte) (int, error) {
	return m.writeBuf.Write(b)
}

func (m *mockConn) Close() error                       { return nil }
func (m *mockConn) LocalAddr() net.Addr                { return &net.TCPAddr{} }
func (m *mockConn) RemoteAddr() net.Addr               { return &net.TCPAddr{} }
func (m *mockConn) SetDeadline(_ time.Time) error      { return nil }
func (m *mockConn) SetReadDeadline(_ time.Time) error  { return nil }
func (m *mockConn) SetWriteDeadline(_ time.Time) error { return nil }

// mockPacketConn is a minimal net.PacketConn for testing.
type mockPacketConn struct {
	net.PacketConn
	readBuf  *bytes.Buffer
	writeBuf *bytes.Buffer
}

func newMockPacketConn() *mockPacketConn {
	return &mockPacketConn{
		readBuf:  &bytes.Buffer{},
		writeBuf: &bytes.Buffer{},
	}
}

func (m *mockPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := m.readBuf.Read(p)
	return n, &net.UDPAddr{}, err
}

func (m *mockPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return m.writeBuf.Write(p)
}

func (m *mockPacketConn) Close() error                       { return nil }
func (m *mockPacketConn) LocalAddr() net.Addr                { return &net.UDPAddr{} }
func (m *mockPacketConn) SetDeadline(_ time.Time) error      { return nil }
func (m *mockPacketConn) SetReadDeadline(_ time.Time) error  { return nil }
func (m *mockPacketConn) SetWriteDeadline(_ time.Time) error { return nil }

func TestConnReadCountsBytes(t *testing.T) {
	mock := newMockConn()
	mock.readBuf.WriteString("hello world")

	bw := &ProxyBandwidth{}
	conn := NewConn(mock, bw, "proxy-1")

	buf := make([]byte, 1024)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if n != 11 {
		t.Fatalf("expected 11 bytes read, got %d", n)
	}
	if bw.TotalRx.Load() != 11 {
		t.Fatalf("TotalRx: expected 11, got %d", bw.TotalRx.Load())
	}
}

func TestConnWriteCountsBytes(t *testing.T) {
	mock := newMockConn()
	bw := &ProxyBandwidth{}
	conn := NewConn(mock, bw, "proxy-1")

	data := []byte("test data here")
	n, err := conn.Write(data)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if n != len(data) {
		t.Fatalf("expected %d bytes written, got %d", len(data), n)
	}
	if bw.TotalTx.Load() != uint64(len(data)) {
		t.Fatalf("TotalTx: expected %d, got %d", len(data), bw.TotalTx.Load())
	}
}

func TestPacketConnReadFromCountsBytes(t *testing.T) {
	mock := newMockPacketConn()
	mock.readBuf.Write([]byte("quic payload"))

	bw := &ProxyBandwidth{}
	pc := NewPacketConn(mock, bw, "proxy-2")

	buf := make([]byte, 1024)
	n, _, err := pc.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if n != 12 {
		t.Fatalf("expected 12 bytes, got %d", n)
	}
	if bw.TotalRx.Load() != 12 {
		t.Fatalf("TotalRx: expected 12, got %d", bw.TotalRx.Load())
	}
}

func TestPacketConnWriteToCountsBytes(t *testing.T) {
	mock := newMockPacketConn()
	bw := &ProxyBandwidth{}
	pc := NewPacketConn(mock, bw, "proxy-2")

	data := []byte("quic outbound")
	n, err := pc.WriteTo(data, &net.UDPAddr{})
	if err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if n != len(data) {
		t.Fatalf("expected %d, got %d", len(data), n)
	}
	if bw.TotalTx.Load() != uint64(len(data)) {
		t.Fatalf("TotalTx: expected %d, got %d", len(data), bw.TotalTx.Load())
	}
}

// sizedPacketConn is a net.PacketConn that also exposes the socket buffer
// setters, the way the conns this wrapper is put around do: *net.UDPConn, and
// the proxy's relay (provider/socks5_udp.go, socks5PacketConn).
type sizedPacketConn struct {
	net.PacketConn
	readBuffer  int
	writeBuffer int
}

func (c *sizedPacketConn) SetReadBuffer(bytes int) error {
	c.readBuffer = bytes
	return nil
}

func (c *sizedPacketConn) SetWriteBuffer(bytes int) error {
	c.writeBuffer = bytes
	return nil
}

// The counting wrapper must not hide the socket buffer sizing. quic-go asks for
// larger buffers by type-asserting these methods and silently skips a conn that
// does not expose them, and connect's own wrappers forward them for the same
// reason (net_extender_memory.go, platform_packet_conn.go). Embedding
// net.PacketConn hides them, so a proxied slot's H3 endpoint — the proxy's
// relay, wrapped here — would keep the OS default buffers while the direct
// path, which is not wrapped, gets the size the caller asked for.
func TestPacketConnForwardsSocketBuffers(t *testing.T) {
	sized := &sizedPacketConn{PacketConn: newMockPacketConn()}
	bw := &ProxyBandwidth{}
	pc := NewPacketConn(sized, bw, "proxy-2")

	var _ interface{ SetReadBuffer(int) error } = pc
	var _ interface{ SetWriteBuffer(int) error } = pc

	if err := pc.SetReadBuffer(4 << 20); err != nil {
		t.Fatalf("SetReadBuffer: %v", err)
	}
	if err := pc.SetWriteBuffer(2 << 20); err != nil {
		t.Fatalf("SetWriteBuffer: %v", err)
	}
	if sized.readBuffer != 4<<20 {
		t.Fatalf("read buffer = %d, want %d: the request did not reach the socket", sized.readBuffer, 4<<20)
	}
	if sized.writeBuffer != 2<<20 {
		t.Fatalf("write buffer = %d, want %d: the request did not reach the socket", sized.writeBuffer, 2<<20)
	}

	// Sizing the socket must not disturb the accounting.
	if _, err := pc.WriteTo([]byte("after sizing"), &net.UDPAddr{}); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if got := bw.TotalTx.Load(); got != uint64(len("after sizing")) {
		t.Fatalf("TotalTx = %d, want %d", got, len("after sizing"))
	}
}

// A conn with no socket of its own to size is not an error: the caller asked
// for larger buffers and QUIC works with the defaults. The alternative — an
// error — would make quic-go treat a working endpoint as unusable.
func TestPacketConnBufferForwardingWithoutSupportIsANoOp(t *testing.T) {
	bw := &ProxyBandwidth{}
	pc := NewPacketConn(newMockPacketConn(), bw, "proxy-2")

	if err := pc.SetReadBuffer(4 << 20); err != nil {
		t.Fatalf("SetReadBuffer on an unsizable conn: %v", err)
	}
	if err := pc.SetWriteBuffer(4 << 20); err != nil {
		t.Fatalf("SetWriteBuffer on an unsizable conn: %v", err)
	}
	if _, err := pc.WriteTo([]byte("still counted"), &net.UDPAddr{}); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if got := bw.TotalTx.Load(); got != uint64(len("still counted")) {
		t.Fatalf("TotalTx = %d, want %d", got, len("still counted"))
	}
}

func TestRegistryRegisterCreatesOnce(t *testing.T) {
	reg := NewRegistry()
	bw1 := reg.Register(0)
	bw2 := reg.Register(0)
	if bw1 != bw2 {
		t.Fatal("expected same pointer for same index")
	}
	bw3 := reg.Register(1)
	if bw1 == bw3 {
		t.Fatal("expected different pointer for different index")
	}
}

func TestRegistryConcurrentRegister(t *testing.T) {
	reg := NewRegistry()
	var wg sync.WaitGroup
	results := make([]*ProxyBandwidth, 100)
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = reg.Register(idx % 5)
		}(i)
	}
	wg.Wait()
	// All goroutines using the same index should get the same pointer.
	for i := 0; i < 5; i++ {
		count := 0
		for j := 0; j < 100; j++ {
			if results[j] == reg.Register(i) {
				count++
			}
		}
		if count != 20 {
			t.Fatalf("index %d: expected 20 matches, got %d", i, count)
		}
	}
}

func TestProxyBandwidthSessionTracking(t *testing.T) {
	bw := &ProxyBandwidth{}
	start := time.Now()
	bw.AddSession("session-1", start)
	bw.AddSession("session-2", start)

	age := bw.MaxAge()
	if age < 0 || age > time.Second {
		t.Fatalf("unexpected age: %v", age)
	}

	bw.RemoveSession("session-1")
	bw.RemoveSession("session-2")

	// After removing all sessions, age should still reflect presenceSince.
	age = bw.MaxAge()
	if age < 0 {
		t.Fatalf("unexpected negative age: %v", age)
	}
}

func TestRegistrySnapshot(t *testing.T) {
	reg := NewRegistry()
	bw0 := reg.Register(0)
	bw0.TotalRx.Add(100)
	bw1 := reg.Register(1)
	bw1.TotalTx.Add(200)

	snap := reg.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(snap))
	}
	if snap[0].TotalRx.Load() != 100 {
		t.Fatalf("snapshot[0].TotalRx: expected 100, got %d", snap[0].TotalRx.Load())
	}
	if snap[1].TotalTx.Load() != 200 {
		t.Fatalf("snapshot[1].TotalTx: expected 200, got %d", snap[1].TotalTx.Load())
	}
}

// SetSeed preloads a newly created entry with the totals a previous process
// recorded, and leaves entries that already existed untouched: the miner arms
// it before registration begins, and a live entry must never be rewritten.
func TestProxyRegistrySetSeedAppliesToNewEntries(t *testing.T) {
	registry := NewRegistry()
	existing := registry.Register(1)
	existing.TotalRx.Add(5)

	registry.SetSeed(func(index int) ProxySeed {
		if index != 2 {
			t.Fatalf("seed called for index %d, want 2", index)
		}
		return ProxySeed{
			TotalRx:             10,
			TotalTx:             20,
			BillableRx:          30,
			BillableTx:          40,
			ContractUsedIngress: 50,
			ContractUsedEgress:  60,
		}
	})

	if got := existing.TotalRx.Load(); got != 5 {
		t.Fatalf("SetSeed changed an existing entry: total_rx = %d, want 5", got)
	}
	seeded := registry.Register(2)
	if got := seeded.TotalRx.Load(); got != 10 {
		t.Fatalf("seeded total_rx = %d, want 10", got)
	}
	if got := seeded.TotalTx.Load(); got != 20 {
		t.Fatalf("seeded total_tx = %d, want 20", got)
	}
	if got := seeded.BillableRx.Load(); got != 30 {
		t.Fatalf("seeded billable_rx = %d, want 30", got)
	}
	if got := seeded.BillableTx.Load(); got != 40 {
		t.Fatalf("seeded billable_tx = %d, want 40", got)
	}
	// The contract totals ride along with billable: a restart that resumed one
	// and reset the other would publish drift that never happened.
	if got := seeded.ContractUsedIngress.Load(); got != 50 {
		t.Fatalf("seeded contract_used_ingress = %d, want 50", got)
	}
	if got := seeded.ContractUsedEgress.Load(); got != 60 {
		t.Fatalf("seeded contract_used_egress = %d, want 60", got)
	}
}

func TestProxyBandwidthLocalBytesAndLanesAfterSeedAndCatchUp(t *testing.T) {
	registry := NewRegistry()
	registry.SetSeed(func(index int) ProxySeed {
		return ProxySeed{
			BillableRx: 600,
			BillableTx: 400,
			TotalRx:    2000,
			TotalTx:    1000,
		}
	})

	bw := registry.Register(1)

	// Right after seeding, cumulative counters carry the seed while local bytes are zero.
	if bRx, bTx, tRx, tTx := bw.LocalBytes(); bRx != 0 || bTx != 0 || tRx != 0 || tTx != 0 {
		t.Fatalf("LocalBytes after seed = (%d, %d, %d, %d), want (0, 0, 0, 0)", bRx, bTx, tRx, tTx)
	}
	if lanes := bw.LocalTrafficLanes(); lanes != (TrafficLanes{}) {
		t.Fatalf("LocalTrafficLanes after seed = %+v, want zero", lanes)
	}

	// Process-local traffic (including IPv6) shows up in LocalBytes and LocalTrafficLanes.
	bw.BillableRx.Add(150)
	bw.BillableTx.Add(50)
	bw.WithTrafficUpdate(func() {
		bw.TotalRx.Add(500)
		bw.TotalRxV6.Add(120)
		bw.TotalTx.Add(300)
		bw.TotalTxV6.Add(80)
	})
	if bRx, bTx, tRx, tTx := bw.LocalBytes(); bRx != 150 || bTx != 50 || tRx != 500 || tTx != 300 {
		t.Fatalf("LocalBytes after local traffic = (%d, %d, %d, %d), want (150, 50, 500, 300)", bRx, bTx, tRx, tTx)
	}
	wantLanes := TrafficLanes{
		BillableRx: 150,
		BillableTx: 50,
		TotalRx:    500,
		TotalTx:    300,
		TotalRxV6:  120,
		TotalTxV6:  80,
	}
	if lanes := bw.LocalTrafficLanes(); lanes != wantLanes {
		t.Fatalf("LocalTrafficLanes after local traffic = %+v, want %+v", lanes, wantLanes)
	}

	// A hot-swap catch-up adds inherited bytes to the raw counters and records
	// them as inherited: cumulative counters rise while local figures stay flat.
	bw.WithTrafficUpdate(func() {
		bw.BillableRx.Add(5000)
		bw.BillableTx.Add(2000)
		bw.TotalRx.Add(20000)
		bw.TotalTx.Add(10000)
		bw.RecordInherited(5000, 2000, 20000, 10000)
	})
	if bw.BillableRx.Load() != 5750 || bw.TotalRx.Load() != 22500 {
		t.Fatalf("raw cumulative counters = billable_rx %d total_rx %d, want 5750 / 22500",
			bw.BillableRx.Load(), bw.TotalRx.Load())
	}
	if bRx, bTx, tRx, tTx := bw.LocalBytes(); bRx != 150 || bTx != 50 || tRx != 500 || tTx != 300 {
		t.Fatalf("LocalBytes after catch-up = (%d, %d, %d, %d), want (150, 50, 500, 300)", bRx, bTx, tRx, tTx)
	}
	if lanes := bw.LocalTrafficLanes(); lanes != wantLanes {
		t.Fatalf("LocalTrafficLanes after catch-up = %+v, want %+v", lanes, wantLanes)
	}

	// Detached Snapshot keeps inherited offsets so LocalBytes matches the live entry.
	snap := bw.Snapshot()
	if bRx, bTx, tRx, tTx := snap.LocalBytes(); bRx != 150 || bTx != 50 || tRx != 500 || tTx != 300 {
		t.Fatalf("Snapshot.LocalBytes = (%d, %d, %d, %d), want (150, 50, 500, 300)", bRx, bTx, tRx, tTx)
	}

	// Genuine traffic after catch-up continues to count normally.
	bw.BillableRx.Add(25)
	bw.TotalTx.Add(75)
	if bRx, bTx, tRx, tTx := bw.LocalBytes(); bRx != 175 || bTx != 50 || tRx != 500 || tTx != 375 {
		t.Fatalf("LocalBytes after post-catch-up traffic = (%d, %d, %d, %d), want (175, 50, 500, 375)", bRx, bTx, tRx, tTx)
	}
}

func TestProxyBandwidthLocalBytesFloorsAtZero(t *testing.T) {
	var nilBW *ProxyBandwidth
	nilBW.RecordInherited(1, 2, 3, 4)
	if bRx, bTx, tRx, tTx := nilBW.LocalBytes(); bRx != 0 || bTx != 0 || tRx != 0 || tTx != 0 {
		t.Fatalf("nil LocalBytes = (%d, %d, %d, %d), want all zero", bRx, bTx, tRx, tTx)
	}
	if lanes := nilBW.LocalTrafficLanes(); lanes != (TrafficLanes{}) {
		t.Fatalf("nil LocalTrafficLanes = %+v, want zero", lanes)
	}

	bw := &ProxyBandwidth{}
	bw.BillableRx.Store(10)
	bw.BillableTx.Store(20)
	bw.TotalRx.Store(30)
	bw.TotalTx.Store(40)
	bw.RecordInherited(100, 200, 300, 400)

	if bRx, bTx, tRx, tTx := bw.LocalBytes(); bRx != 0 || bTx != 0 || tRx != 0 || tTx != 0 {
		t.Fatalf("LocalBytes below inherited = (%d, %d, %d, %d), want all zero", bRx, bTx, tRx, tTx)
	}
	if lanes := bw.LocalTrafficLanes(); lanes != (TrafficLanes{}) {
		t.Fatalf("LocalTrafficLanes below inherited = %+v, want zero", lanes)
	}
}

func TestProxyBandwidthLocalBytesConcurrent(t *testing.T) {
	bw := &ProxyBandwidth{}
	const (
		catchUpIters = 200
		localIters   = 200
		readers      = 4
	)

	var wg sync.WaitGroup
	done := make(chan struct{})

	// Writer 1: repeated catch-up jumps that must never appear in LocalBytes.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < catchUpIters; i++ {
			bw.WithTrafficUpdate(func() {
				bw.BillableRx.Add(1000)
				bw.BillableTx.Add(1000)
				bw.TotalRx.Add(5000)
				bw.TotalTx.Add(5000)
				bw.RecordInherited(1000, 1000, 5000, 5000)
			})
		}
	}()

	// Writer 2: genuine local traffic (total 200 bytes per lane).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < localIters; i++ {
			bw.BillableRx.Add(1)
			bw.BillableTx.Add(1)
			bw.TotalRx.Add(1)
			bw.TotalTx.Add(1)
		}
	}()

	var readWG sync.WaitGroup
	for r := 0; r < readers; r++ {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			for {
				select {
				case <-done:
					return
				default:
					bRx, bTx, tRx, tTx := bw.LocalBytes()
					if bRx > localIters || bTx > localIters || tRx > localIters || tTx > localIters {
						t.Errorf("LocalBytes observed inherited jump: (%d, %d, %d, %d) > %d",
							bRx, bTx, tRx, tTx, localIters)
						return
					}
					lanes := bw.LocalTrafficLanes()
					if lanes.BillableRx > localIters || lanes.BillableTx > localIters ||
						lanes.TotalRx > localIters || lanes.TotalTx > localIters {
						t.Errorf("LocalTrafficLanes observed inherited jump: %+v > %d", lanes, localIters)
						return
					}
					sbRx, sbTx, stRx, stTx := bw.Snapshot().LocalBytes()
					if sbRx > localIters || sbTx > localIters || stRx > localIters || stTx > localIters {
						t.Errorf("Snapshot.LocalBytes observed inherited jump: (%d, %d, %d, %d) > %d",
							sbRx, sbTx, stRx, stTx, localIters)
						return
					}
				}
			}
		}()
	}

	wg.Wait()
	close(done)
	readWG.Wait()

	if bRx, bTx, tRx, tTx := bw.LocalBytes(); bRx != localIters || bTx != localIters || tRx != localIters || tTx != localIters {
		t.Fatalf("final LocalBytes = (%d, %d, %d, %d), want all %d", bRx, bTx, tRx, tTx, localIters)
	}
}
