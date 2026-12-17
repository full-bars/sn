package miner

import (
	"sync"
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

// Many readers at once never inflate the totals. The counters are read under
// the same lock that folds them in, so no reader applies an older reading after
// a newer one, which the tally would take for a counter reset.
func TestExtenderBytesObserveProcessNeverInflates(t *testing.T) {
	extenderBytesProcess.Lock()
	extenderBytesProcess.tally, extenderBytesProcess.loaded = nil, false
	extenderBytesProcess.Unlock()
	saved := extenderProcessStats
	var mu sync.Mutex
	var counter uint64
	extenderProcessStats = func(time.Time) map[string]extender.ExtenderCarrierByteStats {
		mu.Lock()
		counter += 10
		v := counter
		mu.Unlock()
		// Slow readers are the ones that used to apply an old value late.
		time.Sleep(time.Duration(v%3) * time.Millisecond)
		return map[string]extender.ExtenderCarrierByteStats{"tcp-443": {Carrier: "tcp-443", IngressBytes: v, EgressBytes: v, IngressBytesV4: v, EgressBytesV4: v}}
	}
	defer func() {
		extenderProcessStats = saved
		extenderBytesProcess.Lock()
		extenderBytesProcess.tally, extenderBytesProcess.loaded = nil, false
		extenderBytesProcess.Unlock()
	}()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				extenderBytesObserveProcess(time.Unix(1_800_000_000, 0))
			}
		}()
	}
	wg.Wait()
	_, _, lifetime := extenderBytesObserveProcess(time.Unix(1_800_000_001, 0))
	mu.Lock()
	want := counter
	mu.Unlock()
	if got := lifetime["tcp-443"].IngressBytes; got != want {
		t.Fatalf("lifetime ingress = %d, want the last counter %d", got, want)
	}
}
