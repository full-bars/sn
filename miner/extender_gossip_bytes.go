package miner

import (
	"net"
	"sync/atomic"

	"github.com/urnetwork/connect/extender"
	"github.com/urnetwork/sdk"
)

// extender_gossip_bytes.go counts the bytes the sdk gossip node dials out on
// this host: its operator link and every extender gossip carrier it opens.
// Those connections never pass through an extender server, so connect's
// process wide service counts do not see them (extender/extender_byte_count.go).
// They are the extender's own outgoing gossip and belong under service gossip,
// carrier outbound, beside the server's own outbound connections.
//
// The node gets a copy of the space's ConnectSettings with this wrapper
// (sdk.SetExtenderNodeConnWrapper), so the space's API, auth and tunnel dials
// are not counted here; those keep their existing bandwidth accounting.

// extenderGossipNodeBytes is the process wide gossip node dial count. The sdk
// node reads it through the wrapper installed below.
type extenderGossipNodeBytes struct {
	ingress atomic.Uint64
	egress  atomic.Uint64
}

func (self *extenderGossipNodeBytes) WrapConn(conn net.Conn) net.Conn {
	if conn == nil {
		return nil
	}
	return &extenderGossipNodeConn{Conn: conn, counts: self}
}

func (self *extenderGossipNodeBytes) Count() extender.ExtenderByteCount {
	return extender.ExtenderByteCount{
		IngressBytes: self.ingress.Load(),
		EgressBytes:  self.egress.Load(),
	}
}

func (self *extenderGossipNodeBytes) reset() {
	self.ingress.Store(0)
	self.egress.Store(0)
}

type extenderGossipNodeConn struct {
	net.Conn
	counts *extenderGossipNodeBytes
}

func (self *extenderGossipNodeConn) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	if 0 < n {
		self.counts.ingress.Add(uint64(n))
	}
	return n, err
}

func (self *extenderGossipNodeConn) Write(b []byte) (int, error) {
	n, err := self.Conn.Write(b)
	if 0 < n {
		self.counts.egress.Add(uint64(n))
	}
	return n, err
}

var extenderGossipNodeByteCounts extenderGossipNodeBytes

func extenderGossipNodeConnWrapper(conn net.Conn) net.Conn {
	return extenderGossipNodeByteCounts.WrapConn(conn)
}

func init() {
	sdk.SetExtenderNodeConnWrapper(extenderGossipNodeConnWrapper)
}

// extenderLiveServiceByteCounts adds the gossip node's outbound bytes to the
// process wide service counts. The input map is not changed.
func extenderLiveServiceByteCounts(process map[extender.ExtenderByteKey]extender.ExtenderByteCount) extenderServiceByteCounts {
	counts := extenderServiceByteCounts(process)
	gossip := extenderGossipNodeByteCounts.Count()
	if gossip == (extender.ExtenderByteCount{}) {
		return counts
	}
	merged := make(extenderServiceByteCounts, len(counts)+1)
	for key, count := range counts {
		merged[key] = count
	}
	key := extender.ExtenderByteKey{
		Service: extender.ExtenderByteServiceGossip,
		Carrier: extender.ExtenderByteOutbound,
	}
	merged[key] = merged[key].Add(gossip)
	return merged
}
