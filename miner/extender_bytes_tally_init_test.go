package miner

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/extender"
)

// Tests keep the byte tally in memory so they never write the real state
// directory.
func init() {
	extenderBytesTallyPath = func() (string, error) { return "", nil }
}

// The process tally keeps the totals the readings report, and a reading with no
// stats only reads them.
func TestExtenderBytesLifetimeUpdateAccumulates(t *testing.T) {
	extenderBytesProcess.Lock()
	extenderBytesProcess.tally, extenderBytesProcess.loaded = nil, false
	extenderBytesProcess.Unlock()
	defer func() {
		extenderBytesProcess.Lock()
		extenderBytesProcess.tally, extenderBytesProcess.loaded = nil, false
		extenderBytesProcess.Unlock()
	}()
	now := time.Unix(1_800_000_000, 0)
	stat := func(in, out uint64) map[string]extender.ExtenderCarrierByteStats {
		return map[string]extender.ExtenderCarrierByteStats{"tcp-443": {Carrier: "tcp-443", IngressBytes: in, EgressBytes: out, IngressBytesV4: in, EgressBytesV4: out}}
	}
	extenderBytesLifetimeUpdate(stat(100, 200), now)
	since, got := extenderBytesLifetimeUpdate(stat(150, 260), now.Add(time.Second))
	if since.IsZero() {
		t.Fatal("the tally has no start time")
	}
	if c := got["tcp-443"]; c.IngressBytes != 150 || c.EgressBytes != 260 || c.IngressBytesV4 != 150 {
		t.Fatalf("totals = %+v, want 150 in and 260 out", c)
	}
	_, read := extenderBytesLifetimeUpdate(nil, now.Add(2*time.Second))
	if read["tcp-443"].IngressBytes != 150 {
		t.Fatalf("a read with no stats changed the totals: %+v", read["tcp-443"])
	}
}
