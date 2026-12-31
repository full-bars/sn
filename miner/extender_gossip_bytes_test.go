package miner

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/extender"
	"github.com/urnetwork/sdk"
)

type gossipNodeTestAddr struct{}

func (gossipNodeTestAddr) Network() string { return "tcp" }
func (gossipNodeTestAddr) String() string  { return "test" }

type gossipNodeTestConn struct {
	readBytes []byte
	written   []byte
	closed    bool
}

func (self *gossipNodeTestConn) Read(b []byte) (int, error) {
	if len(self.readBytes) == 0 {
		return 0, io.EOF
	}
	n := copy(b, self.readBytes)
	self.readBytes = self.readBytes[n:]
	return n, nil
}

func (self *gossipNodeTestConn) Write(b []byte) (int, error) {
	self.written = append(self.written, b...)
	return len(b), nil
}

func (self *gossipNodeTestConn) Close() error                       { self.closed = true; return nil }
func (self *gossipNodeTestConn) LocalAddr() net.Addr                { return gossipNodeTestAddr{} }
func (self *gossipNodeTestConn) RemoteAddr() net.Addr               { return gossipNodeTestAddr{} }
func (self *gossipNodeTestConn) SetDeadline(t time.Time) error      { return nil }
func (self *gossipNodeTestConn) SetReadDeadline(t time.Time) error  { return nil }
func (self *gossipNodeTestConn) SetWriteDeadline(t time.Time) error { return nil }

// The miner installs the sdk gossip node dial wrapper, and a connection that
// goes through it counts both directions into the outbound gossip service.
func TestExtenderGossipNodeDialHookCountsBytes(t *testing.T) {
	extenderGossipNodeByteCounts.reset()
	t.Cleanup(extenderGossipNodeByteCounts.reset)

	hook := sdk.SetExtenderNodeConnWrapper(nil)
	t.Cleanup(func() { sdk.SetExtenderNodeConnWrapper(hook) })
	if hook == nil {
		t.Fatal("the miner installed no sdk gossip node dial wrapper")
	}

	raw := &gossipNodeTestConn{readBytes: []byte("from the peer")}
	wrapped := hook(raw)
	if wrapped == nil {
		t.Fatal("the wrapper returned a nil connection")
	}
	in := make([]byte, len("from the peer"))
	if _, err := wrapped.Read(in); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.Write([]byte("to the peer")); err != nil {
		t.Fatal(err)
	}

	count := extenderGossipNodeByteCounts.Count()
	want := extender.ExtenderByteCount{IngressBytes: uint64(len("from the peer")), EgressBytes: uint64(len("to the peer"))}
	if count != want {
		t.Fatalf("gossip node bytes = %+v, want %+v", count, want)
	}
	if string(raw.written) != "to the peer" {
		t.Fatalf("wrapped writes = %q", raw.written)
	}

	process := map[extender.ExtenderByteKey]extender.ExtenderByteCount{
		{Service: extender.ExtenderByteServiceForward, Carrier: extender.ExtenderCarrierTcp443}: {IngressBytes: 100, EgressBytes: 200},
		{Service: extender.ExtenderByteServiceGossip, Carrier: extender.ExtenderByteOutbound}:   {IngressBytes: 1, EgressBytes: 2},
	}
	live := extenderLiveServiceByteCounts(process)
	if live[extender.ExtenderByteKey{Service: extender.ExtenderByteServiceForward, Carrier: extender.ExtenderCarrierTcp443}] != (extender.ExtenderByteCount{IngressBytes: 100, EgressBytes: 200}) {
		t.Fatalf("other service bytes changed: %+v", live)
	}
	gossipOutbound := live[extender.ExtenderByteKey{Service: extender.ExtenderByteServiceGossip, Carrier: extender.ExtenderByteOutbound}]
	if gossipOutbound != (extender.ExtenderByteCount{IngressBytes: 1 + want.IngressBytes, EgressBytes: 2 + want.EgressBytes}) {
		t.Fatalf("gossip outbound = %+v, want the server's plus the node's", gossipOutbound)
	}
	if process[extender.ExtenderByteKey{Service: extender.ExtenderByteServiceGossip, Carrier: extender.ExtenderByteOutbound}] != (extender.ExtenderByteCount{IngressBytes: 1, EgressBytes: 2}) {
		t.Fatalf("the input map was changed: %+v", process)
	}
	if len(live) != len(process) {
		t.Fatalf("live keys = %d, want %d", len(live), len(process))
	}
}

// The reading snapshot folds the node's bytes in as gossip outbound, and does
// not move any other service's or carrier's bytes into gossip.
func TestExtenderGossipNodeBytesEnterTheServiceReading(t *testing.T) {
	extenderGossipNodeByteCounts.reset()
	t.Cleanup(extenderGossipNodeByteCounts.reset)

	savedStats := extenderProcessServiceStats
	extenderProcessServiceStats = func() map[extender.ExtenderByteKey]extender.ExtenderByteCount {
		return map[extender.ExtenderByteKey]extender.ExtenderByteCount{
			{Service: extender.ExtenderByteServiceForward, Carrier: extender.ExtenderCarrierTcp443}: {IngressBytes: 11, EgressBytes: 22},
			{Service: extender.ExtenderByteServiceDns, Carrier: extender.ExtenderByteOutbound}:      {IngressBytes: 3, EgressBytes: 4},
		}
	}
	t.Cleanup(func() { extenderProcessServiceStats = savedStats })

	extenderBytesProcess.Lock()
	extenderBytesProcess.tally, extenderBytesProcess.loaded = nil, false
	extenderBytesProcess.Unlock()
	t.Cleanup(func() {
		extenderBytesProcess.Lock()
		extenderBytesProcess.tally, extenderBytesProcess.loaded = nil, false
		extenderBytesProcess.Unlock()
	})

	now := time.Unix(1_800_000_000, 0)
	live, _, _ := extenderServiceBytesReadingSnapshot(now)
	gossipKey := extender.ExtenderByteKey{Service: extender.ExtenderByteServiceGossip, Carrier: extender.ExtenderByteOutbound}
	if _, ok := live[gossipKey]; ok {
		t.Fatalf("gossip appeared before anything was dialed: %+v", live)
	}
	if _, ok := live[extender.ExtenderByteKey{Service: extender.ExtenderByteServiceGossip, Carrier: extender.ExtenderCarrierTcp443}]; ok {
		t.Fatalf("a gossip carrier appeared from no node traffic: %+v", live)
	}

	raw := &gossipNodeTestConn{}
	wrapped := extenderGossipNodeConnWrapper(raw)
	if _, err := wrapped.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	live, _, _ = extenderServiceBytesReadingSnapshot(now.Add(time.Second))
	if got := live[gossipKey]; got != (extender.ExtenderByteCount{EgressBytes: 5}) {
		t.Fatalf("gossip outbound = %+v, want 5 egress", got)
	}
	if got := live[extender.ExtenderByteKey{Service: extender.ExtenderByteServiceForward, Carrier: extender.ExtenderCarrierTcp443}]; got != (extender.ExtenderByteCount{IngressBytes: 11, EgressBytes: 22}) {
		t.Fatalf("forward bytes moved: %+v", got)
	}
	if got := live[extender.ExtenderByteKey{Service: extender.ExtenderByteServiceDns, Carrier: extender.ExtenderByteOutbound}]; got != (extender.ExtenderByteCount{IngressBytes: 3, EgressBytes: 4}) {
		t.Fatalf("dns bytes moved: %+v", got)
	}
	rows := serviceBytesReadings(live, nil)
	found := false
	for _, row := range rows {
		if row.Service == extender.ExtenderByteServiceGossip {
			found = true
			if row.OutboundEgressBytes != 5 || row.OutboundIngressBytes != 0 || row.EgressBytes != 0 || row.IngressBytes != 0 {
				t.Fatalf("gossip row = %+v", row)
			}
		}
		if row.Service == extender.ExtenderByteServiceForward && row.EgressBytes != 22 {
			t.Fatalf("forward row = %+v", row)
		}
	}
	if !found {
		t.Fatal("the service reading has no gossip row")
	}
}
