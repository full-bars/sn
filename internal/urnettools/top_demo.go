package urnettools

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// Demo mode (`urnet-tools top --demo`, deliberately not in the help text) draws
// the screen from synthetic snapshots so it can be looked at, or captured in
// tmux, on a box with no provider. Every value is a pure function of the clock
// it is given, so the same instant always gives the same picture and tests can
// assert on it. It never discovers providers and never touches real state.

const (
	demoHistoryLen     = 600
	demoMiB            = 1 << 20
	demoProxyCellCount = 4400
)

// demoAnchor is the fixed instant demo uptime counts from, so uptime advances
// with the clock without any state.
var demoAnchor = time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)

// demoProvider is the one provider a demo session shows.
func demoProvider() Provider {
	return Provider{Unit: "urnetwork-demo.service", User: "demo", Network: "demo", Running: true}
}

// stripDemoFlag removes --demo from args and reports whether it was there. It
// runs before the real flag parsers so they never see it.
func stripDemoFlag(args []string) (demo bool, rest []string) {
	for _, a := range args {
		if a == "--demo" {
			demo = true
			continue
		}
		rest = append(rest, a)
	}
	return demo, rest
}

// demoRateAt is the billable rate in bytes per second at instant t: two
// overlapping waves, and a short quiet spell every 15 minutes so the idle state
// and its hint get drawn too.
func demoRateAt(t time.Time) float64 {
	s := float64(t.Unix())
	if int64(s)%900 >= 780 && int64(s)%900 < 840 {
		return 0
	}
	r := 22*demoMiB + 14*demoMiB*math.Sin(2*math.Pi*s/180) + 5*demoMiB*math.Sin(2*math.Pi*s/37)
	if r < 0 {
		r = 0
	}
	return math.Round(r)
}

// demoRateAtF is demoRateAt at a fractional instant, so the live counters move
// smoothly between whole seconds. It agrees with demoRateAt on whole seconds.
func demoRateAtF(t time.Time) float64 {
	s := float64(t.UnixNano()) / 1e9
	if m := int64(s) % 900; m >= 780 && m < 840 {
		return 0
	}
	return 22*demoMiB + 14*demoMiB*math.Sin(2*math.Pi*s/180) + 5*demoMiB*math.Sin(2*math.Pi*s/37)
}

// demoTotalFactor is how much more total traffic there is than billable in the
// demo: everything moved is billable plus 60%.
const demoTotalFactor = 1.6

// The demo's directional and family shape: billable and total are split 68/32
// between receive and transmit, and IPv6 carries a share that moves with the
// clock so the family rows and their percentages are visibly live.
const demoTxShare = 0.32

func demoV6Share(t time.Time) float64 {
	s := float64(t.UnixNano()) / 1e9
	return 0.22 + 0.08*math.Sin(2*math.Pi*s/240)
}

// demoLive integrates the demo rate into cumulative counters for the light
// traffic poll, the way a real provider's byte counters grow.
type demoLive struct {
	mu       sync.Mutex
	last     time.Time
	billable float64
	v6       float64
}

// demoTopSource serves synthetic snapshots computed from now(), and live
// counters that grow with it.
type demoTopSource struct {
	now  func() time.Time
	live *demoLive
}

func newDemoTopSource(now func() time.Time) topSource {
	return demoTopSource{now: now, live: &demoLive{}}
}

// FetchTraffic advances the counters to now in 100ms steps and reports them,
// with the directional sums and their IPv6 shares from the same counters.
func (d demoTopSource) FetchTraffic(Provider) (*LiveTraffic, error) {
	now := d.now()
	d.live.mu.Lock()
	defer d.live.mu.Unlock()
	if d.live.last.IsZero() {
		d.live.last = now
	}
	for t := d.live.last; t.Before(now); {
		step := min(100*time.Millisecond, now.Sub(t))
		rate := demoRateAtF(t.Add(step / 2))
		d.live.billable += rate * step.Seconds()
		d.live.v6 += rate * demoV6Share(t.Add(step/2)) * step.Seconds()
		t = t.Add(step)
	}
	d.live.last = now
	billable := uint64(d.live.billable)
	total := uint64(d.live.billable * demoTotalFactor)
	v6 := uint64(d.live.v6)
	v6Total := uint64(d.live.v6 * demoTotalFactor)
	rx := uint64(float64(billable) * (1 - demoTxShare))
	tx := billable - rx
	rxV6 := uint64(float64(v6) * (1 - demoTxShare))
	txV6 := v6 - rxV6
	rxTotal := uint64(float64(total) * (1 - demoTxShare))
	txTotal := total - rxTotal
	rxTotalV6 := uint64(float64(v6Total) * (1 - demoTxShare))
	txTotalV6 := v6Total - rxTotalV6
	// Give the direct H3 connection a small share of the demo traffic.
	h3Rx, h3Tx := rxTotal/200, txTotal/200
	minutes := uint64(max(now.Sub(demoAnchor)/time.Minute, 0))
	return &LiveTraffic{
		AtUnixNano:        now.UnixNano(),
		BillableBytes:     billable,
		TotalBytes:        total,
		BillableRxBytes:   &rx,
		BillableTxBytes:   &tx,
		TotalRxBytes:      &rxTotal,
		TotalTxBytes:      &txTotal,
		BillableRxBytesV6: &rxV6,
		BillableTxBytesV6: &txV6,
		TotalRxBytesV6:    &rxTotalV6,
		TotalTxBytesV6:    &txTotalV6,
		Transports: &LiveTransports{
			H3: &LiveTransport{
				BytesRx: h3Rx, BytesTx: h3Tx, Up: new(int64(1)),
				Attempts: new(31 + minutes/6), Failures: new(7 + minutes/30),
				OldestSessionMS: new(int64(1_460_000)), LastErrorClass: "timeout",
				DatagramDrops: new(2 + minutes/10),
			},
			H1WebSocket: &LiveTransport{
				Up: new(int64(1)), Attempts: new(45 + minutes/5), Failures: new(3 + minutes/20),
				OldestSessionMS: new(int64(822_000)),
			},
			H1Plus: &LiveTransport{
				BytesRx: rxTotal - h3Rx, BytesTx: txTotal - h3Tx, Up: new(int64(60)),
				Attempts: new(102 + minutes), Failures: new(6 + minutes/15),
				OldestSessionMS: new(int64(7_380_000)), LastErrorClass: "io",
			},
			DNS: &LiveTransport{
				Up: new(int64(0)), Attempts: new(18 + minutes/4), Failures: new(9 + minutes/4),
				LastErrorClass: "timeout", NextRetryMS: new((30*time.Second - time.Duration(now.Second()%30)*time.Second).Milliseconds()),
			},
		},
	}, nil
}

// demoDirection builds one directional rate figure from a per-second series.
func demoDirection(series []float64) SnapshotTrafficDirection {
	var sum1, sum5 float64
	for i, v := range series {
		if i >= len(series)-60 {
			sum1 += v
		}
		if i >= len(series)-300 {
			sum5 += v
		}
	}
	dir := SnapshotTrafficDirection{HistoryBps: series}
	if len(series) > 0 {
		dir.NowBps = series[len(series)-1]
		dir.Avg1mBps = math.Round(sum1 / 60)
		dir.Avg5mBps = math.Round(sum5 / 300)
	}
	return dir
}

// demoFamilyDirections splits one per-second series into the receive and
// transmit family series the snapshot carries. Every sample is split by the
// directional share and then by the IPv6 share at that sample's own second, so
// the series agree with the live counters the demo poll reports.
func demoFamilyDirections(series []float64, now time.Time) (rx, tx SnapshotFamilySplit) {
	v6 := make([]float64, len(series))
	for i := range series {
		v6[i] = demoV6Share(now.Add(-time.Duration(len(series)-1-i) * time.Second))
	}
	// scaled multiplies each sample by its directional share and its family
	// fraction: v4 gets (1 - v6), v6 gets v6.
	scaled := func(share float64, v6f func(i int) float64) []float64 {
		out := make([]float64, len(series))
		for i, v := range series {
			out[i] = math.Round(v * share * v6f(i))
		}
		return out
	}
	rxShare := 1 - demoTxShare
	v4 := func(i int) float64 { return 1 - v6[i] }
	v6f := func(i int) float64 { return v6[i] }
	return SnapshotFamilySplit{V4: demoDirection(scaled(rxShare, v4)), V6: demoDirection(scaled(rxShare, v6f))},
		SnapshotFamilySplit{V4: demoDirection(scaled(demoTxShare, v4)), V6: demoDirection(scaled(demoTxShare, v6f))}
}

// demoShare multiplies one per-second series by a constant share.
func demoShare(series []float64, share float64) []float64 {
	out := make([]float64, len(series))
	for i, v := range series {
		out[i] = math.Round(v * share)
	}
	return out
}

func (d demoTopSource) Fetch(Provider) (*NodeSnapshot, error) {
	now := d.now().UTC().Truncate(time.Second)

	hist := make([]float64, demoHistoryLen)
	var sum1, sum5 float64
	for i := range hist {
		hist[i] = demoRateAt(now.Add(-time.Duration(demoHistoryLen-1-i) * time.Second))
		if i >= demoHistoryLen-60 {
			sum1 += hist[i]
		}
		if i >= demoHistoryLen-300 {
			sum5 += hist[i]
		}
	}
	nowBps := hist[demoHistoryLen-1]

	state := "flowing"
	var hint *string
	if nowBps == 0 {
		state = "idle"
		h := "no traffic assigned by the platform right now (demo)"
		hint = &h
	}
	s := float64(now.Unix())
	prev := "v3.23.0-fix.32.0"
	memLimit := uint64(4 * 1024 * demoMiB)
	rss := uint64((2300 + 220*math.Sin(s/19)) * demoMiB)
	fds, fdLimit := 310+int(20*math.Sin(s/50)), 65536

	totalHist := make([]float64, len(hist))
	for i, v := range hist {
		totalHist[i] = math.Round(v * demoTotalFactor)
	}
	billableRx, billableTx := demoFamilyDirections(hist, now)
	totalRx, totalTx := demoFamilyDirections(totalHist, now)
	directions := &SnapshotTrafficDirections{
		BillableRx: demoDirection(demoShare(hist, 1-demoTxShare)),
		BillableTx: demoDirection(demoShare(hist, demoTxShare)),
		TotalRx:    demoDirection(demoShare(totalHist, 1-demoTxShare)),
		TotalTx:    demoDirection(demoShare(totalHist, demoTxShare)),
		Families: &SnapshotTrafficFamilies{
			BillableRx: billableRx,
			BillableTx: billableTx,
			TotalRx:    totalRx,
			TotalTx:    totalTx,
		},
	}
	uptime := now.Sub(demoAnchor).Seconds()
	lifetime := uint64(281 * 1024 * 1024 * 1024 * 1024)
	traffic := &SnapshotTraffic{
		BillableBytes:         uint64(22 * demoMiB * uptime),
		TotalBytes:            uint64(22 * demoMiB * uptime * demoTotalFactor),
		LifetimeBillableBytes: &lifetime,
		TotalNowBps:           math.Round(nowBps * demoTotalFactor),
		TotalAvg1mBps:         math.Round(sum1 / 60 * demoTotalFactor),
		TotalAvg5mBps:         math.Round(sum5 / 300 * demoTotalFactor),
		TotalHistoryBps:       totalHist,
		Directions:            directions,
	}

	// The load swings between 0.3 and 0.9 of a core, so the CPU seconds are its
	// running total.
	cpuSeconds := 0.6*s - 15*math.Cos(s/50)
	liveTLSOnly := int(1120+30*math.Sin(s/75)) - int(90+20*math.Sin(s/70)) - 60
	if liveTLSOnly < 0 {
		liveTLSOnly = 0
	}
	lifetimePQE, lifetimeClas, lifetimeTLS := uint64(2081), uint64(270), uint64(341)
	return &NodeSnapshot{
		V:               1,
		Version:         "v3.23.0-fix.demo",
		PreviousVersion: &prev,
		StartedAt:       demoAnchor.Format(time.RFC3339),
		Now:             now.Format(time.RFC3339),
		UptimeSeconds:   now.Sub(demoAnchor).Seconds(),
		State:           state,
		H3Mode:          "on",
		Rate: SnapshotRate{
			NowBps:                 nowBps,
			Avg1mBps:               math.Round(sum1 / 60),
			Avg5mBps:               math.Round(sum5 / 300),
			HistoryIntervalSeconds: 1,
			HistorySeq:             uint64(max(now.Unix(), 1)),
			HistoryBps:             hist,
		},
		Clients: 150 + int(60*math.Sin(s/90)),
		Sessions: SnapshotSessions{
			PQE: 90 + int(20*math.Sin(s/70)), Classical: 60,
			TLSOnly:  &liveTLSOnly,
			Lifetime: &SnapshotSessionLifetime{PQE: &lifetimePQE, Classical: &lifetimeClas, TLSOnly: &lifetimeTLS},
			Handshake: &SnapshotHandshake{
				Attempts: new(int64(2743)), TLSOK: new(int64(2607)), TLSFailed: new(int64(128)),
				Verified: new(int64(2351)), IdentityFailed: new(int64(12)),
				PQE: new(int64(2081)), NoPQE: new(int64(270)),
				Curves: []SnapshotHandshakeCurve{
					{Curve: "X25519MLKEM768", Count: new(int64(2292))},
					{Curve: "X25519", Count: new(int64(315))},
				},
			},
		},
		Proxies:  demoProxyCounts(demoProxyCells()),
		Pressure: math.Round((0.21+0.1*math.Sin(s/120))*100) / 100,
		Restart:  SnapshotRestart{Reason: "update", CleanShutdown: true},
		Resources: SnapshotResources{
			HeapInuseBytes: uint64(1800*demoMiB) + uint64(120*demoMiB*(1+math.Sin(s/60))/2),
			MemLimitBytes:  &memLimit,
			RSSBytes:       &rss,
			CPUSeconds:     &cpuSeconds,
			Host:           demoHostResources(s, uptime),
			Goroutines:     1200 + int(40*math.Sin(s/45)),
			OpenFDs:        &fds,
			FDLimit:        &fdLimit,
		},
		IdleHint: hint,
		Traffic:  traffic,
	}, nil
}

// FetchInternals is a runtime reading that follows the clock: the goroutine
// count agrees with the snapshot's, and the counters grow the way a busy
// provider's do.
func (d demoTopSource) FetchInternals(Provider) (*NodeInternals, error) {
	now := d.now().UTC()
	s := float64(now.Unix())
	up := now.Sub(demoAnchor).Seconds()
	return &NodeInternals{
		AtUnixNano:       now.UnixNano(),
		Goroutines:       uint64(1200 + int(40*math.Sin(s/45))),
		HeapObjectsBytes: uint64(1500*demoMiB) + uint64(90*demoMiB*(1+math.Sin(s/60))/2),
		HeapStacksBytes:  uint64(96 * demoMiB),
		HeapGoalBytes:    uint64(2100 * demoMiB),
		GOGC:             100,
		GCCycles:         uint64(up / 6),
		AllocBytes:       uint64(310 * demoMiB * up),
		IntervalSeconds:  1,
		GCPauseP99Ms:     0.4 + 0.3*(1+math.Sin(s/31))/2,
		SchedLatP99Ms:    0.6 + 0.5*(1+math.Sin(s/23))/2,
		GCCPUFraction:    0.03 + 0.02*(1+math.Sin(s/40))/2,
	}, nil
}

func (d demoTopSource) FetchGoroutines(Provider) (*GoroutineGroups, error) {
	in, _ := d.FetchInternals(Provider{})
	total := int(in.Goroutines)
	a, b, c := total*55/100, total*25/100, total*12/100
	return &GoroutineGroups{
		AtUnixNano: in.AtUnixNano,
		Total:      total,
		Groups: []GoroutineGroup{
			{"github.com/urnetwork/connect.(*Client).run", a},
			{"github.com/urnetwork/connect.(*Transfer).loop", b},
			{"github.com/urnetwork/connect.(*ProxyConn).read", c},
			{"net/http.(*persistConn).readLoop", total - a - b - c},
		},
	}, nil
}

func demoHostResources(seconds, uptime float64) *SnapshotHostResources {
	// Integrate the changing busy fraction so successive counter deltas move.
	total := uint64(800 * uptime)
	busy := uint64(max(0, 800*(0.42*uptime+3*(math.Cos(float64(demoAnchor.Unix())/15)-math.Cos(seconds/15)))))
	return &SnapshotHostResources{
		CPUTotalJiffies:   &total,
		CPUBusyJiffies:    &busy,
		CPUCores:          new(uint64(8)),
		MemTotalBytes:     new(uint64(16 * 1024 * demoMiB)),
		MemAvailableBytes: new(uint64((8200 + 900*math.Sin(seconds/33)) * demoMiB)),
		MemFreeBytes:      new(uint64((4200 + 700*math.Sin(seconds/33)) * demoMiB)),
		CachedBytes:       new(uint64((3900 + 300*math.Cos(seconds/25)) * demoMiB)),
		BuffersBytes:      new(uint64(160 * demoMiB)),
		SwapTotalBytes:    new(uint64(2048 * demoMiB)),
		SwapFreeBytes:     new(uint64((1800 + 100*math.Sin(seconds/47)) * demoMiB)),
	}
}

func (d demoTopSource) FetchCPUWindow(Provider) (*panelCPUWindow, error) {
	return panelCPUFixture(), nil
}

func (d demoTopSource) FetchExtender(Provider) ExtenderReading {
	return ExtenderReading{Source: SourceControlSocket, RoleState: "on", CarrierBytes: []ExtenderCarrierBytes{
		{Carrier: "tcp-443", RateInBps: 400000, RateOutBps: 250000, LiveConns: 12},
		{Carrier: "udp-443", RateInBps: 150000, RateOutBps: 90000, LiveConns: 7},
		{Carrier: "udp-4053", RateInBps: 30000, RateOutBps: 12000, LiveConns: 2},
		{Carrier: "udp-53", RateInBps: 8000, RateOutBps: 4000, LiveConns: 1},
	}}
}

// demoProxyBase folds a pool index onto the 64-proxy demo pattern so the
// large synthetic pool keeps the same state and verdict mix at every scale.
func demoProxyBase(index int) int {
	return (index-1)%64 + 1
}

// demoProxyCells returns the deterministic large synthetic pool used by
// --demo: direct index 0 plus 4,399 proxies. It is shared by startup seeding
// and the grid fetch so the pool never shrinks after the first fetch.
func demoProxyCells() []proxyCell {
	cells := make([]proxyCell, demoProxyCellCount)
	cells[0] = proxyCell{index: 0, state: ProxyCellUp, bucket: 4, clients: 12}
	for i := 1; i < len(cells); i++ {
		base := demoProxyBase(i)
		state := uint8(ProxyCellUp)
		bucket := uint8((base*3 + 1) % 7)
		clients := uint8(1 + base%6)
		switch {
		case base == 59 || base == 60:
			state = ProxyCellDegraded
			bucket = 1
		case base == 61:
			state = ProxyCellConnecting
			bucket, clients = 0, 0
		case base >= 62:
			state = ProxyCellDead
			bucket, clients = 0, 0
		}
		cells[i] = proxyCell{index: i, state: state, bucket: bucket, clients: clients}
	}
	return cells
}

// demoProxyCounts derives the snapshot proxy counters from the same pool the
// grid and detail views show, including the direct connection at index 0 as
// the provider health counters do.
func demoProxyCounts(cells []proxyCell) SnapshotProxies {
	var p SnapshotProxies
	for _, c := range cells {
		switch c.state {
		case ProxyCellUp:
			p.Up++
		case ProxyCellDegraded:
			p.Degraded++
		case ProxyCellConnecting:
			p.Connecting++
		case ProxyCellDead:
			p.Dead++
		case ProxyCellParked:
			p.Parked++
		case ProxyCellHeld:
			p.Held++
		}
	}
	return p
}

// FetchProxyCells returns the deterministic large synthetic pool used by
// --demo so a grid fetch never replaces the seeded pool with a small one.
func (d demoTopSource) FetchProxyCells(Provider) ([]proxyCell, error) {
	return demoProxyCells(), nil
}

// FetchProxyCellDetail returns synthetic per-proxy UDP and IPv6 verdicts for
// every cell of the same demo pool, with clients matching the grid.
func (d demoTopSource) FetchProxyCellDetail(Provider) (map[int]ProxyCellDetail, error) {
	cells := demoProxyCells()
	detail := make(map[int]ProxyCellDetail, len(cells))
	for _, c := range cells {
		if c.index == 0 {
			detail[0] = ProxyCellDetail{Index: 0, State: ProxyCellUp, UDP: "direct", Clients: int64(c.clients)}
			continue
		}
		base := demoProxyBase(c.index)
		rec := ProxyCellDetail{
			Index:      c.index,
			Addr:       fmt.Sprintf("198.51.100.%d:%d", (c.index%250)+1, 10000+(c.index%1000)),
			State:      c.state,
			Clients:    int64(c.clients),
			AgeSeconds: int64(3600 + c.index*120),
		}
		if base <= 60 {
			switch {
			case base <= 46:
				rec.UDP = "ok"
			case base <= 54:
				rec.UDP = "no_relay"
			case base <= 56:
				rec.UDP = "mismatch"
			case base <= 59:
				rec.UDP = "unknown"
			default:
				rec.UDP = "unchecked"
			}
			switch {
			case base <= 3:
				rec.IPv6 = "yes"
				rec.IPv6UDP = "yes"
			case base == 4:
				rec.IPv6 = "yes"
				rec.IPv6UDP = "no"
			case base <= 12:
				rec.IPv6 = "yes"
				rec.IPv6UDP = "unknown"
			case base <= 20:
				rec.IPv6 = "no"
			case base <= 58:
				rec.IPv6 = "unknown"
			default:
				// 59, 60: not probed (empty IPv6 field)
			}
		}
		detail[c.index] = rec
	}
	return detail, nil
}
