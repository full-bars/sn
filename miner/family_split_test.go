package miner

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/extender"
	"github.com/urnetwork/sdk"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// Tests for the IPv4 / IPv6 split of the traffic counters: the v6 lanes the
// socket wrappers fill, the billable v6 share folded from the SDK readings, the
// per-direction sampler that derives IPv4 from the base counters, the control
// replies and the /metrics series. A v6 counter is written only for IPv6, so
// every reader derives IPv4 as base minus v6 and must never go negative.

// setV6 adds the IPv6 share to the current packet reading.
func (f *fakeBillingSource) setV6(relayIngressV6, relayEgressV6 int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.packet == nil {
		f.packet = &sdk.PacketStats{}
	}
	f.packet.RemoteIngressByteCountV6 = relayIngressV6
	f.packet.RemoteEgressByteCountV6 = relayEgressV6
}

// The billable v6 share follows the same direction mapping as the base pair:
// relay ingress is billable tx, relay egress is billable rx.
func TestProxyBillingSamplerFoldsIPv6Share(t *testing.T) {
	bw := &bandwidth.ProxyBandwidth{}
	src := &fakeBillingSource{}
	sampler := &proxyBillingSampler{bw: bw}

	src.set(1_000, 2_000, 0, 0)
	src.setV6(400, 600)
	sampler.sample(src)
	if got := bw.BillableTxV6.Load(); got != 400 {
		t.Errorf("billable tx v6 (relay ingress) = %d, want 400", got)
	}
	if got := bw.BillableRxV6.Load(); got != 600 {
		t.Errorf("billable rx v6 (relay egress) = %d, want 600", got)
	}
	if bw.BillableTxV6.Load() > bw.BillableTx.Load() || bw.BillableRxV6.Load() > bw.BillableRx.Load() {
		t.Fatalf("v6 exceeds its base: tx %d/%d rx %d/%d",
			bw.BillableTxV6.Load(), bw.BillableTx.Load(), bw.BillableRxV6.Load(), bw.BillableRx.Load())
	}

	// Cumulative readings: only the growth is added.
	src.set(1_500, 2_750, 0, 0)
	src.setV6(500, 700)
	sampler.sample(src)
	if got := bw.BillableTxV6.Load(); got != 500 {
		t.Errorf("billable tx v6 after growth = %d, want 500", got)
	}
	if got := bw.BillableRxV6.Load(); got != 700 {
		t.Errorf("billable rx v6 after growth = %d, want 700", got)
	}

	// A rebuilt provider starts over: the counters keep their bytes and the
	// marks follow the readings down, so the next growth is counted.
	src.set(40, 80, 0, 0)
	src.setV6(10, 20)
	sampler.sample(src)
	if got := bw.BillableTxV6.Load(); got != 500 {
		t.Fatalf("a rebuilt provider subtracted v6 bytes: %d, want 500", got)
	}
	src.set(140, 180, 0, 0)
	src.setV6(110, 220)
	sampler.sample(src)
	if got := bw.BillableTxV6.Load(); got != 600 {
		t.Errorf("billable tx v6 after rebuild growth = %d, want 600", got)
	}
	if got := bw.BillableRxV6.Load(); got != 900 {
		t.Errorf("billable rx v6 after rebuild growth = %d, want 900", got)
	}

	// The SDK's negative sentinel carries no reading: it must not rebaseline.
	src.setV6(-1, -1)
	sampler.sample(src)
	if got := bw.BillableTxV6.Load(); got != 600 {
		t.Errorf("a negative v6 sentinel added bytes: %d, want 600", got)
	}
	src.set(240, 280, 0, 0)
	src.setV6(210, 320)
	sampler.sample(src)
	if got := bw.BillableTxV6.Load(); got != 700 {
		t.Errorf("billable tx v6 after the sentinel = %d, want 700", got)
	}
	if got := bw.BillableRxV6.Load(); got != 1000 {
		t.Errorf("billable rx v6 after the sentinel = %d, want 1000", got)
	}
}

// IPv4 is derived from the base minus the v6 share. When a v6 credit lands
// before the base catches up, the IPv4 lane must read zero rather than wrap,
// and the deferred bytes are paid back by that proxy alone.
func TestDirectionSamplerIPv4NeverNegativeWhenV6Leads(t *testing.T) {
	var sampler controlDirectionSampler
	t0 := time.Unix(1_800_000_000, 0)
	step := func(rx, rxV6 uint64, at time.Duration) {
		sampler.sample(map[int]trafficLanes{
			1: {BillableRx: rx, BillableRxV6: rxV6},
		}, t0.Add(at))
	}

	step(1_000, 100, 0)
	// v6 grows by 300 while the base grows by 100: IPv4 has nothing new, and
	// its 200-byte deficit waits for this proxy's base to catch up.
	step(1_100, 400, time.Second)
	if got := sampler.direction(dirBillableRxV6).NowBps; got != 300 {
		t.Fatalf("v6 rate = %v, want 300", got)
	}
	if got := sampler.direction(dirBillableRxV4).NowBps; got != 0 {
		t.Fatalf("IPv4 rate = %v, want 0 (clamped, never negative)", got)
	}
	if got := sampler.direction(dirBillableRx).NowBps; got != 100 {
		t.Fatalf("parent rate = %v, want 100", got)
	}

	// The base grows by 350 with no new v6: 200 pays the deficit, 150 is IPv4.
	step(1_450, 400, 2*time.Second)
	if got := sampler.direction(dirBillableRxV4).NowBps; got != 150 {
		t.Fatalf("IPv4 rate after the catch-up = %v, want 150", got)
	}
	if got := sampler.direction(dirBillableRxV6).NowBps; got != 0 {
		t.Fatalf("v6 rate after the catch-up = %v, want 0", got)
	}

	// The debt is spent: the next split is a plain difference.
	step(1_550, 450, 3*time.Second)
	if got := sampler.direction(dirBillableRxV4).NowBps; got != 50 {
		t.Fatalf("IPv4 rate after the debt was paid = %v, want 50", got)
	}
	if got := sampler.direction(dirBillableRxV6).NowBps; got != 50 {
		t.Fatalf("v6 rate after the debt was paid = %v, want 50", got)
	}
}

// One block comes from one sampler generation: every lane it carries is read
// under a single lock acquisition, so a sample() landing between two lane reads
// cannot put the billable row on one tick and the IPv4 / IPv6 rows on the next.
// The lanes share a ring position, so a mixed block is visible as lanes with
// different history lengths.
func TestDirectionSamplerBlockReadsOneGeneration(t *testing.T) {
	var sampler controlDirectionSampler
	t0 := time.Unix(1_800_000_000, 0)
	sampler.sample(map[int]trafficLanes{1: {BillableRx: 1}}, t0)

	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			sampler.sample(map[int]trafficLanes{1: {BillableRx: uint64(i)}}, t0.Add(time.Duration(i)*time.Second))
		}
	}()
	defer func() {
		close(stop)
		writer.Wait()
	}()

	for blocks := 0; blocks < 4000; blocks++ {
		b := sampler.block()
		type lane struct {
			name string
			d    snapshotTrafficDirection
		}
		lanes := []lane{
			{"billable rx", b.BillableRx},
			{"billable tx", b.BillableTx},
			{"total rx", b.TotalRx},
			{"total tx", b.TotalTx},
		}
		if b.Families == nil {
			t.Fatal("block carried no family rows")
		}
		for _, f := range []struct {
			name string
			s    snapshotFamilySplit
		}{
			{"billable rx", b.Families.BillableRx},
			{"billable tx", b.Families.BillableTx},
			{"total rx", b.Families.TotalRx},
			{"total tx", b.Families.TotalTx},
		} {
			lanes = append(lanes, lane{f.name + " v4", f.s.V4}, lane{f.name + " v6", f.s.V6})
		}
		want := len(b.BillableRx.HistoryBps)
		for _, l := range lanes {
			if got := len(l.d.HistoryBps); got != want {
				t.Fatalf("block %d mixes two sampler generations: the %s lane holds %d samples, the billable rx lane %d",
					blocks, l.name, got, want)
			}
		}
	}
}

// A deficit belongs to the proxy that ran it up: another proxy's IPv4 growth
// cannot pay it, and a proxy that leaves the sampler takes its debt with it.
func TestDirectionSamplerFamilyDebtStaysWithItsProxy(t *testing.T) {
	var sampler controlDirectionSampler
	t0 := time.Unix(1_800_000_000, 0)

	// Proxy 1 runs a 200-byte v6 deficit.
	sampler.sample(map[int]trafficLanes{
		1: {BillableRx: 1_000, BillableRxV6: 100},
		2: {BillableRx: 500},
	}, t0)
	sampler.sample(map[int]trafficLanes{
		1: {BillableRx: 1_100, BillableRxV6: 400},
		2: {BillableRx: 500},
	}, t0.Add(time.Second))
	// Proxy 2 adds 500 IPv4 bytes. If proxy 1's deficit were paid from the
	// aggregate, this would read 300.
	sampler.sample(map[int]trafficLanes{
		1: {BillableRx: 1_100, BillableRxV6: 400},
		2: {BillableRx: 1_000},
	}, t0.Add(2*time.Second))
	if got := sampler.direction(dirBillableRxV4).NowBps; got != 500 {
		t.Fatalf("IPv4 rate = %v, want 500 (another proxy must not pay the deficit)", got)
	}
	if got := sampler.direction(dirBillableRxV6).NowBps; got != 0 {
		t.Fatalf("v6 rate = %v, want 0", got)
	}

	// Proxy 1 leaves; its outstanding deficit goes with it. When the key comes
	// back it is a new record and its first tick is only a baseline.
	sampler.sample(map[int]trafficLanes{2: {BillableRx: 1_000}}, t0.Add(3*time.Second))
	sampler.sample(map[int]trafficLanes{
		1: {BillableRx: 2_000, BillableRxV6: 500},
		2: {BillableRx: 1_000},
	}, t0.Add(4*time.Second))
	sampler.sample(map[int]trafficLanes{
		1: {BillableRx: 2_100, BillableRxV6: 550},
		2: {BillableRx: 1_000},
	}, t0.Add(5*time.Second))
	if got := sampler.direction(dirBillableRxV4).NowBps; got != 50 {
		t.Fatalf("IPv4 rate after the proxy returned = %v, want 50", got)
	}
	if got := sampler.direction(dirBillableRxV6).NowBps; got != 50 {
		t.Fatalf("v6 rate after the proxy returned = %v, want 50", got)
	}
}

// A respawned proxy reports its counters from zero. That tick carries no
// traffic, and the old deficit belongs to the previous record rather than to
// the bytes that follow.
func TestDirectionSamplerRespawnResetsDebt(t *testing.T) {
	var sampler controlDirectionSampler
	t0 := time.Unix(1_800_000_000, 0)

	sampler.sample(map[int]trafficLanes{1: {TotalRx: 1_000, TotalRxV6: 100}}, t0)
	sampler.sample(map[int]trafficLanes{1: {TotalRx: 1_100, TotalRxV6: 400}}, t0.Add(time.Second))
	if got := sampler.direction(dirTotalRxV4).NowBps; got != 0 {
		t.Fatalf("IPv4 total rate = %v, want 0", got)
	}
	// Respawn: every counter is below its previous reading.
	sampler.sample(map[int]trafficLanes{1: {TotalRx: 50, TotalRxV6: 10}}, t0.Add(2*time.Second))
	if got := sampler.direction(dirTotalRx).NowBps; got != 0 {
		t.Fatalf("parent rate on the respawn tick = %v, want 0", got)
	}
	if got := sampler.direction(dirTotalRxV4).NowBps; got != 0 {
		t.Fatalf("IPv4 rate on the respawn tick = %v, want 0", got)
	}
	if got := sampler.direction(dirTotalRxV6).NowBps; got != 0 {
		t.Fatalf("v6 rate on the respawn tick = %v, want 0", got)
	}
	// Growth after the respawn diffs against the new baseline, with no debt:
	// the base grew by 100 and v6 by 50, so IPv4 is 50.
	sampler.sample(map[int]trafficLanes{1: {TotalRx: 150, TotalRxV6: 60}}, t0.Add(3*time.Second))
	if got := sampler.direction(dirTotalRxV4).NowBps; got != 50 {
		t.Fatalf("IPv4 rate after the respawn = %v, want 50", got)
	}
	if got := sampler.direction(dirTotalRxV6).NowBps; got != 50 {
		t.Fatalf("v6 rate after the respawn = %v, want 50", got)
	}
}

// The light traffic reply carries the directional sums and their v6 shares,
// all from one read.
func TestControlTrafficReplyCarriesDirectionAndFamily(t *testing.T) {
	withTempHome(t)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)

	registry := bandwidth.NewRegistry()
	bw := registry.Register(0)
	bw.BillableRx.Store(1_000)
	bw.BillableRxV6.Store(400)
	bw.BillableTx.Store(2_000)
	bw.BillableTxV6.Store(900)
	bw.TotalRx.Store(3_000)
	bw.TotalRxV6.Store(1_000)
	bw.TotalTx.Store(4_000)
	bw.TotalTxV6.Store(1_200)
	controlRuntime.setBandwidthRegistry(registry)

	reply, err := buildMinerTraffic()
	if err != nil {
		t.Fatalf("buildMinerTraffic: %v", err)
	}
	for _, tc := range []struct {
		name string
		got  uint64
		want uint64
	}{
		{"billable_bytes", reply.BillableBytes, 3_000},
		{"total_bytes", reply.TotalBytes, 7_000},
		{"billable_rx_bytes", reply.BillableRxBytes, 1_000},
		{"billable_tx_bytes", reply.BillableTxBytes, 2_000},
		{"total_rx_bytes", reply.TotalRxBytes, 3_000},
		{"total_tx_bytes", reply.TotalTxBytes, 4_000},
		{"billable_rx_bytes_v6", reply.BillableRxBytesV6, 400},
		{"billable_tx_bytes_v6", reply.BillableTxBytesV6, 900},
		{"total_rx_bytes_v6", reply.TotalRxBytesV6, 1_000},
		{"total_tx_bytes_v6", reply.TotalTxBytesV6, 1_200},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, tc.got, tc.want)
		}
	}
}

// The node snapshot carries the directional block and its family split, and
// the byte totals keep counting the whole traffic, family split or not.
func TestMinerSnapshotCarriesDirectionsAndFamilies(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	resetControlRuntimeForTest()
	resetProxyLiveHealthRegistryForTest()
	saved := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() {
		globalControlState = saved
		resetControlRuntimeForTest()
		resetProxyLiveHealthRegistryForTest()
	})

	registry := bandwidth.NewRegistry()
	bw := registry.Register(0)
	steps := []struct {
		rx, rxV6, tx, txV6 uint64
	}{
		{1_000, 100, 2_000, 200},
		{2_400, 400, 3_600, 600},
	}
	controlRuntime.setBandwidthRegistry(registry)
	for i, s := range steps {
		bw.BillableRx.Store(s.rx)
		bw.BillableRxV6.Store(s.rxV6)
		bw.BillableTx.Store(s.tx)
		bw.BillableTxV6.Store(s.txV6)
		bw.TotalRx.Store(s.rx * 2)
		bw.TotalRxV6.Store(s.rxV6 * 2)
		bw.TotalTx.Store(s.tx * 2)
		bw.TotalTxV6.Store(s.txV6 * 2)
		controlRuntime.directions.sample(controlRuntime.liveTrafficLanes(), time.Unix(1_800_000_000, 0).Add(time.Duration(i)*time.Second))
	}

	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatalf("buildMinerSnapshot: %v", err)
	}
	if snap.Traffic == nil || snap.Traffic.Directions == nil {
		t.Fatalf("snapshot traffic has no directions: %+v", snap.Traffic)
	}
	d := snap.Traffic.Directions
	if got := d.BillableRx.NowBps; got != 1_400 {
		t.Errorf("billable rx rate = %v, want 1400", got)
	}
	if got := d.BillableTx.NowBps; got != 1_600 {
		t.Errorf("billable tx rate = %v, want 1600", got)
	}
	if d.Families == nil {
		t.Fatal("directions carry no family split")
	}
	if got := d.Families.BillableRx.V6.NowBps; got != 300 {
		t.Errorf("billable rx v6 rate = %v, want 300", got)
	}
	if got := d.Families.BillableRx.V4.NowBps; got != 1_100 {
		t.Errorf("billable rx v4 rate = %v, want 1100", got)
	}
	if got := d.Families.TotalTx.V6.NowBps; got != 800 {
		t.Errorf("total tx v6 rate = %v, want 800", got)
	}
	if got := snap.Traffic.BillableBytes; got != 6_000 {
		t.Errorf("session billable bytes = %d, want 6000", got)
	}
}

// The scrape publishes the v6 share of the same counters as a monotonic total.
func TestTrafficMetricsPublishIPv6Totals(t *testing.T) {
	withTempHome(t)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)

	registry := bandwidth.NewRegistry()
	bw := registry.Register(0)
	bw.BillableRx.Store(1_000)
	bw.BillableRxV6.Store(400)
	bw.BillableTx.Store(2_000)
	bw.BillableTxV6.Store(900)
	bw.TotalRx.Store(3_000)
	bw.TotalRxV6.Store(1_000)
	bw.TotalTx.Store(4_000)
	bw.TotalTxV6.Store(1_200)
	controlRuntime.setBandwidthRegistry(registry)

	var b strings.Builder
	writeTrafficMetrics(&b)
	out := b.String()
	for _, want := range []string{
		"# TYPE urnet_traffic_v6_bytes_total counter",
		`urnet_traffic_v6_bytes_total{kind="billable",direction="in"} 400`,
		`urnet_traffic_v6_bytes_total{kind="billable",direction="out"} 900`,
		`urnet_traffic_v6_bytes_total{kind="total",direction="in"} 1000`,
		`urnet_traffic_v6_bytes_total{kind="total",direction="out"} 1200`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape is missing %q:\n%s", want, out)
		}
	}
}

// The control reply's carrier traffic carries the family split beside the
// totals it sums.
func TestExtenderCarrierBytesReadingCarriesFamilySplit(t *testing.T) {
	stats := map[string]extender.ExtenderCarrierByteStats{
		extender.ExtenderCarrierTcp443: {
			IngressBytes: 180, EgressBytes: 120, LiveConns: 3, ConnsTotal: 8,
			IngressBytesV4: 120, IngressBytesV6: 60,
			EgressBytesV4: 80, EgressBytesV6: 40,
			LiveConnsV4: 1, LiveConnsV6: 2,
			ConnsTotalV4: 3, ConnsTotalV6: 5,
		},
	}
	readings := extenderCarrierBytesReadingsFrom(stats)
	var tcp *extenderCarrierBytesReading
	for i := range readings {
		if readings[i].Carrier == extender.ExtenderCarrierTcp443 {
			tcp = &readings[i]
		}
	}
	if tcp == nil {
		t.Fatalf("no reading for %s: %+v", extender.ExtenderCarrierTcp443, readings)
	}
	if tcp.IngressBytes != tcp.IngressBytesV4+tcp.IngressBytesV6 ||
		tcp.EgressBytes != tcp.EgressBytesV4+tcp.EgressBytesV6 {
		t.Errorf("family split does not sum to the totals: %+v", *tcp)
	}
	if tcp.LiveConnsV4 != 1 || tcp.LiveConnsV6 != 2 || tcp.ConnsTotalV4 != 3 || tcp.ConnsTotalV6 != 5 {
		t.Errorf("connection split not copied: %+v", *tcp)
	}
}
