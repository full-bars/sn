package urnettools

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/internal/tui"
)

// Tests for the IPv4 / IPv6 split of page 1: the ipv4 and ipv6 rows under the
// Now panel's rates and byte totals, their shares, the height budget that
// keeps Resources and the Extender box visible, and the extender rows.

func u64ptr(v uint64) *uint64 { return &v }

// topFlowingWithFamily is topFlowing with a family rate block and live v6
// counters: billable 38.2 MiB/s split 30.5 v4 / 7.7 v6, total 64.1 MiB/s split
// 54.5 v4 / 9.6 v6, and 45 GiB billed (30 v4 / 15 v6) over 90 GiB moved (60 v4 /
// 30 v6).
func topFlowingWithFamily(t *testing.T) (*NodeSnapshot, *LiveTraffic) {
	t.Helper()
	snap := topFlowing(t)
	const mib = 1 << 20
	snap.Traffic.Directions = &SnapshotTrafficDirections{
		Families: &SnapshotTrafficFamilies{
			BillableRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 20.5 * mib},
				V6: SnapshotTrafficDirection{NowBps: 5.2 * mib},
			},
			BillableTx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 10.0 * mib},
				V6: SnapshotTrafficDirection{NowBps: 2.5 * mib},
			},
			TotalRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 36.5 * mib},
				V6: SnapshotTrafficDirection{NowBps: 6.4 * mib},
			},
			TotalTx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 18.0 * mib},
				V6: SnapshotTrafficDirection{NowBps: 3.2 * mib},
			},
		},
	}
	const gib = 1 << 30
	lt := &LiveTraffic{
		AtUnixNano:        topBase.UnixNano(),
		BillableBytes:     45 * gib,
		TotalBytes:        90 * gib,
		BillableRxBytes:   u64ptr(30 * gib),
		BillableTxBytes:   u64ptr(15 * gib),
		TotalRxBytes:      u64ptr(60 * gib),
		TotalTxBytes:      u64ptr(30 * gib),
		BillableRxBytesV6: u64ptr(6 * gib),
		BillableTxBytesV6: u64ptr(3 * gib),
		TotalRxBytesV6:    u64ptr(12 * gib),
		TotalTxBytesV6:    u64ptr(6 * gib),
	}
	return snap, lt
}

func TestFamilyBytesFromLiveMaths(t *testing.T) {
	t.Run("older provider nil fields", func(t *testing.T) {
		if got := familyBytesFromLive(nil); got.ok {
			t.Fatalf("nil LiveTraffic should not be ok, got %+v", got)
		}
		lt := &LiveTraffic{
			BillableBytes:   100,
			TotalBytes:      200,
			BillableRxBytes: u64ptr(60),
			BillableTxBytes: u64ptr(40),
			TotalRxBytes:    u64ptr(120),
			TotalTxBytes:    u64ptr(80),
		}
		if got := familyBytesFromLive(lt); got.ok {
			t.Fatalf("nil v6 fields should not be ok, got %+v", got)
		}
	})

	t.Run("zero traffic", func(t *testing.T) {
		lt := &LiveTraffic{
			BillableRxBytes:   u64ptr(0),
			BillableTxBytes:   u64ptr(0),
			TotalRxBytes:      u64ptr(0),
			TotalTxBytes:      u64ptr(0),
			BillableRxBytesV6: u64ptr(0),
			BillableTxBytesV6: u64ptr(0),
			TotalRxBytesV6:    u64ptr(0),
			TotalTxBytesV6:    u64ptr(0),
		}
		got := familyBytesFromLive(lt)
		if !got.ok || got.billableV4 != 0 || got.billableV6 != 0 || got.totalV4 != 0 || got.totalV6 != 0 {
			t.Fatalf("zero traffic: got %+v", got)
		}
	})

	t.Run("normal split", func(t *testing.T) {
		lt := &LiveTraffic{
			BillableRxBytes:   u64ptr(700),
			BillableTxBytes:   u64ptr(300),
			TotalRxBytes:      u64ptr(1400),
			TotalTxBytes:      u64ptr(600),
			BillableRxBytesV6: u64ptr(150),
			BillableTxBytesV6: u64ptr(50),
			TotalRxBytesV6:    u64ptr(300),
			TotalTxBytesV6:    u64ptr(100),
		}
		got := familyBytesFromLive(lt)
		if !got.ok || got.billableV4 != 800 || got.billableV6 != 200 || got.totalV4 != 1600 || got.totalV6 != 400 {
			t.Fatalf("normal split: got %+v", got)
		}
	})

	t.Run("clamp when v6 exceeds total", func(t *testing.T) {
		lt := &LiveTraffic{
			BillableRxBytes:   u64ptr(100),
			BillableTxBytes:   u64ptr(50),
			TotalRxBytes:      u64ptr(200),
			TotalTxBytes:      u64ptr(100),
			BillableRxBytesV6: u64ptr(120),
			BillableTxBytesV6: u64ptr(80),
			TotalRxBytesV6:    u64ptr(250),
			TotalTxBytesV6:    u64ptr(100),
		}
		got := familyBytesFromLive(lt)
		if !got.ok || got.billableV4 != 0 || got.billableV6 != 200 || got.totalV4 != 0 || got.totalV6 != 350 {
			t.Fatalf("clamp: got %+v", got)
		}
	})
}

func TestFamilyRatesFromSnapshotMaths(t *testing.T) {
	if _, _, _, _, ok := familyRatesFromSnapshot(nil); ok {
		t.Fatal("nil snapshot should not be ok")
	}
	s := topFlowing(t)
	if _, _, _, _, ok := familyRatesFromSnapshot(s); ok {
		t.Fatal("snapshot without Families should not be ok")
	}
	s.Traffic.Directions = &SnapshotTrafficDirections{
		Families: &SnapshotTrafficFamilies{
			BillableRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: -5},
				V6: SnapshotTrafficDirection{NowBps: math.NaN()},
			},
			TotalRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 1024},
				V6: SnapshotTrafficDirection{NowBps: 512},
			},
			TotalTx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 2048},
				V6: SnapshotTrafficDirection{NowBps: 256},
			},
		},
	}
	b4, b6, t4, t6, ok := familyRatesFromSnapshot(s)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if b4 != 0 || b6 != 0 || t4 != 3072 || t6 != 768 {
		t.Fatalf("got b4=%v b6=%v t4=%v t6=%v", b4, b6, t4, t6)
	}
}

// A proxy respawn drops the LiveTraffic sums while the snapshot's session
// totals keep growing. The v4 / v6 byte rows must derive both families from the
// same LiveTraffic sums and never subtract live IPv6 from the snapshot total.
func TestTopNowFamilyBytesRespawnUsesSingleBaseline(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)

	const gib = 1 << 30
	snap := topFlowing(t)
	snap.Traffic.BillableBytes = 100 * gib
	snap.Traffic.TotalBytes = 200 * gib
	m.apply(0, snap, nil)

	// After the respawn the live sums are 10 GiB billable (2 v4, 8 v6) and
	// 20 GiB total (5 v4, 15 v6). Mixing baselines would show 92.0 GiB for
	// billable IPv4 and 185.0 GiB for total IPv4.
	lt := &LiveTraffic{
		AtUnixNano:        topBase.Add(time.Second).UnixNano(),
		BillableBytes:     10 * gib,
		TotalBytes:        20 * gib,
		BillableRxBytes:   u64ptr(6 * gib),
		BillableTxBytes:   u64ptr(4 * gib),
		TotalRxBytes:      u64ptr(12 * gib),
		TotalTxBytes:      u64ptr(8 * gib),
		BillableRxBytesV6: u64ptr(5 * gib),
		BillableTxBytesV6: u64ptr(3 * gib),
		TotalRxBytesV6:    u64ptr(9 * gib),
		TotalTxBytesV6:    u64ptr(6 * gib),
	}
	m.applyTraffic(0, lt, nil)

	got, _ := showOnSim(t, m, 120, 40)
	if !strings.Contains(got, "billed    100.0 GiB") {
		t.Fatalf("expected session billed total 100.0 GiB in output:\n%s", got)
	}
	if !strings.Contains(got, "  live v4   2.0 GiB      20%") || !strings.Contains(got, "  live v6   8.0 GiB      80%") {
		t.Fatalf("expected live-baseline billable split 2.0 GiB (20%%) / 8.0 GiB (80%%):\n%s", got)
	}
	if !strings.Contains(got, "moved     200.0 GiB") {
		t.Fatalf("expected session moved total 200.0 GiB in output:\n%s", got)
	}
	if !strings.Contains(got, "  live v4   5.0 GiB      25%") || !strings.Contains(got, "  live v6  15.0 GiB      75%") {
		t.Fatalf("expected live-baseline total split 5.0 GiB (25%%) / 15.0 GiB (75%%):\n%s", got)
	}
	if strings.Contains(got, "92.0 GiB") || strings.Contains(got, "185.0 GiB") {
		t.Fatalf("mixed-baseline IPv4 figure leaked into output:\n%s", got)
	}
}

func TestTopNowFamilyOlderProviderAndZeroTraffic(t *testing.T) {
	t.Run("older provider draws no ipv4 or ipv6 rows", func(t *testing.T) {
		clock := &fakeClock{t: topBase}
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, topFlowing(t), nil)
		got, _ := showOnSim(t, m, 120, 40)
		if strings.Contains(got, "  ipv4") || strings.Contains(got, "  ipv6") {
			t.Fatalf("older provider should not draw ipv4/ipv6 rows:\n%s", got)
		}
	})

	t.Run("zero traffic draws zero ipv4 and ipv6 rows with no percent", func(t *testing.T) {
		clock := &fakeClock{t: topBase}
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		snap := topFlowing(t)
		snap.Traffic.Directions = &SnapshotTrafficDirections{
			Families: &SnapshotTrafficFamilies{},
		}
		m.apply(0, snap, nil)
		m.applyTraffic(0, &LiveTraffic{
			AtUnixNano:        topBase.UnixNano(),
			BillableRxBytes:   u64ptr(0),
			BillableTxBytes:   u64ptr(0),
			TotalRxBytes:      u64ptr(0),
			TotalTxBytes:      u64ptr(0),
			BillableRxBytesV6: u64ptr(0),
			BillableTxBytesV6: u64ptr(0),
			TotalRxBytesV6:    u64ptr(0),
			TotalTxBytesV6:    u64ptr(0),
		}, nil)
		got, _ := showOnSim(t, m, 120, 40)
		if strings.Count(got, "  ipv4         0 B/s") != 2 || strings.Count(got, "  ipv6         0 B/s") != 2 {
			t.Fatalf("expected two zero rate split pairs:\n%s", got)
		}
		if strings.Count(got, "  live v4      0 B") != 2 || strings.Count(got, "  live v6      0 B") != 2 {
			t.Fatalf("expected two zero byte split pairs:\n%s", got)
		}
		for _, line := range strings.Split(got, "\n") {
			if (strings.Contains(line, "  ipv4") || strings.Contains(line, "  ipv6")) && strings.Contains(line, "%") {
				t.Fatalf("zero traffic row must not show a percent: %q", line)
			}
		}
	})
}

func TestTopNowFamilyShareAndNarrowBox(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	v4Style, v6Style := familyPalette(m.theme)

	t.Run("80/20 rounding agrees with familyShare and styles value and percent", func(t *testing.T) {
		const mib = 1 << 20
		v4, v6 := 30.5*mib, 7.7*mib
		p4, p6, idle := familyShare(v4, v6)
		if idle || p4 != 80 || p6 != 20 {
			t.Fatalf("familyShare(30.5, 7.7) = (%d, %d, %v), want (80, 20, false)", p4, p6, idle)
		}
		b := tui.New(28, 2)
		m.kvFamilySplit(b, 0, "38.2 MiB/s", v4, v6, familyRateRowKeys, tui.Rate, v4Style, v6Style)
		lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 lines, got %d: %q", len(lines), lines)
		}
		if want := "  ipv4    30.5 MiB/s     80%"; lines[0] != want {
			t.Fatalf("row 0 = %q, want %q", lines[0], want)
		}
		if want := "  ipv6     7.7 MiB/s     20%"; lines[1] != want {
			t.Fatalf("row 1 = %q, want %q", lines[1], want)
		}
		if got := b.Cell(10, 0).Style; got != v4Style {
			t.Fatalf("v4 value style = %+v, want %+v", got, v4Style)
		}
		if got := b.Cell(25, 0).Style; got != v4Style {
			t.Fatalf("v4 percent style = %+v, want %+v", got, v4Style)
		}
		if got := b.Cell(11, 1).Style; got != v6Style {
			t.Fatalf("v6 value style = %+v, want %+v", got, v6Style)
		}
		if got := b.Cell(25, 1).Style; got != v6Style {
			t.Fatalf("v6 percent style = %+v, want %+v", got, v6Style)
		}
	})

	t.Run("both zero shows no percent", func(t *testing.T) {
		b := tui.New(28, 2)
		m.kvFamilySplit(b, 0, "0 B/s", 0, 0, familyRateRowKeys, tui.Rate, m.theme.Dim, m.theme.Dim)
		plain := b.String()
		if strings.Contains(plain, "%") {
			t.Fatalf("both zero should show no percent:\n%s", plain)
		}
		if !strings.Contains(plain, "  ipv4    0 B/s") || !strings.Contains(plain, "  ipv6    0 B/s") {
			t.Fatalf("expected zero rows:\n%s", plain)
		}
	})

	t.Run("narrow box drops percent without cutting the number", func(t *testing.T) {
		const mib = 1 << 20
		// 10 (key col) + 10 ("30.5 MiB/s") + 1 (gap) + 3 ("80%") = 24, so at
		// width 23 the percent drops and both numbers stay whole.
		b23 := tui.New(23, 2)
		m.kvFamilySplit(b23, 0, "38.2 MiB/s", 30.5*mib, 7.7*mib, familyRateRowKeys, tui.Rate, v4Style, v6Style)
		plain23 := b23.String()
		if strings.Contains(plain23, "%") {
			t.Fatalf("width 23 should drop percent:\n%s", plain23)
		}
		if !strings.Contains(plain23, "  ipv4    30.5 MiB/s") || !strings.Contains(plain23, "  ipv6     7.7 MiB/s") {
			t.Fatalf("width 23 must keep full numbers intact:\n%s", plain23)
		}

		b24 := tui.New(24, 2)
		m.kvFamilySplit(b24, 0, "38.2 MiB/s", 30.5*mib, 7.7*mib, familyRateRowKeys, tui.Rate, v4Style, v6Style)
		lines24 := strings.Split(strings.TrimRight(b24.String(), "\n"), "\n")
		if want := "  ipv4    30.5 MiB/s 80%"; lines24[0] != want {
			t.Fatalf("width 24 row 0 = %q, want %q", lines24[0], want)
		}
		if want := "  ipv6     7.7 MiB/s 20%"; lines24[1] != want {
			t.Fatalf("width 24 row 1 = %q, want %q", lines24[1], want)
		}
	})

	t.Run("mono theme stays plain", func(t *testing.T) {
		mono := newTestModel(tui.MonoTheme(), topProviders(1), clock)
		mv4, mv6 := familyPalette(mono.theme)
		b := tui.New(28, 2)
		mono.kvFamilySplit(b, 0, "38.2 MiB/s", 30.5*(1<<20), 7.7*(1<<20), familyRateRowKeys, tui.Rate, mv4, mv6)
		if got := b.Cell(10, 0).Style; got != (tui.Style{}) {
			t.Fatalf("mono v4 style = %+v, want plain", got)
		}
		if got := b.Cell(25, 1).Style; got != (tui.Style{}) {
			t.Fatalf("mono v6 percent style = %+v, want plain", got)
		}
	})
}

func TestTopNowFamilyHeightBudgetPreservesResourcesAndExtender(t *testing.T) {
	clock := &fakeClock{t: topBase}
	snap, lt := topFlowingWithFamily(t)

	// At 80x24 the ipv4/ipv6 rows must drop first so Resources stays visible.
	m24 := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m24.apply(0, snap, nil)
	m24.applyTraffic(0, lt, nil)
	got24, _ := showOnSim(t, m24, 80, 24)
	if strings.Contains(got24, "  ipv4") || strings.Contains(got24, "  ipv6") {
		t.Fatalf("80x24 should drop ipv4/ipv6 rows:\n%s", got24)
	}
	if !strings.Contains(got24, "Resources") {
		t.Fatalf("80x24 must keep the Resources box:\n%s", got24)
	}

	// The rate rows come in before the byte rows, two rows each: find the
	// shortest screen that shows rates and check the byte rows wait for four
	// more rows of column height.
	var ratesAt, bytesAt int
	for h := 24; h <= 40; h++ {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, snap, nil)
		m.applyTraffic(0, lt, nil)
		_, _ = showOnSim(t, m, 120, h)
		if m.showFamilyRates && ratesAt == 0 {
			ratesAt = h
		}
		if m.showFamilyBytes && bytesAt == 0 {
			bytesAt = h
		}
	}
	if ratesAt == 0 || bytesAt == 0 {
		t.Fatalf("family rows never appeared (rates at %d, bytes at %d)", ratesAt, bytesAt)
	}
	if bytesAt != ratesAt+topFamilySplitRows {
		t.Fatalf("byte rows appear at height %d, want %d (rate rows at %d plus %d rows)",
			bytesAt, ratesAt+topFamilySplitRows, ratesAt, topFamilySplitRows)
	}

	// With an Extender box at a tight height where Now + Resources + Extender
	// just fit, the family rows must not push Extender off screen.
	extender := func(m *topModel) {
		m.extender = ExtenderReading{
			Source: SourceControlSocket, RoleState: "active", Bound: true,
			CarrierBytes: []ExtenderCarrierBytes{
				{Carrier: "tcp-443", IngressBytes: 1200 * testMiB, EgressBytes: 4 * testGiB, LiveConns: 3},
			},
		}
	}
	mExt := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	mExt.apply(0, snap, nil)
	mExt.applyTraffic(0, lt, nil)
	extender(mExt)
	// Height 31: the side column is 28 rows, which Now (16) + Resources (6)
	// + Extender (6) fill exactly.
	gotExt, _ := showOnSim(t, mExt, 120, 31)
	if !mExt.showExtender {
		t.Fatalf("extender should stay visible at 120x31:\n%s", gotExt)
	}
	if mExt.showFamilyRates || mExt.showFamilyBytes {
		t.Fatalf("ipv4/ipv6 rows should yield to extender when height is tight (rates=%v bytes=%v)", mExt.showFamilyRates, mExt.showFamilyBytes)
	}
	if !strings.Contains(gotExt, "Extender") {
		t.Fatalf("expected the Extender box in output:\n%s", gotExt)
	}

	// At 120x40 the Now panel carries all four pairs and the Extender box and
	// Resources still fit.
	got40, _ := showOnSim(t, mExt, 120, 40)
	if !mExt.showFamilyRates || !mExt.showFamilyBytes || !mExt.showExtender {
		t.Fatalf("expected all family rows and extender at 120x40 (rates=%v bytes=%v ext=%v)", mExt.showFamilyRates, mExt.showFamilyBytes, mExt.showExtender)
	}
	if strings.Count(got40, "  ipv4") != 2 || strings.Count(got40, "  live v4") != 2 ||
		strings.Count(got40, "  ipv6") != 2 || strings.Count(got40, "  live v6") != 2 {
		t.Fatalf("expected 2 rate and 2 live rows per family at 120x40:\n%s", got40)
	}
	if !strings.Contains(got40, "Resources") {
		t.Fatalf("Resources must stay visible at 120x40:\n%s", got40)
	}
}

func TestTopNowFamilyGoldens(t *testing.T) {
	cases := []struct {
		name string
		w, h int
	}{
		{"top_now_family_120x40", 120, 40},
		{"top_now_family_80x24", 80, 24},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clock := &fakeClock{t: topBase}
			m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
			snap, lt := topFlowingWithFamily(t)
			m.apply(0, snap, nil)
			m.applyTraffic(0, lt, nil)
			got, _ := showOnSim(t, m, c.w, c.h)
			assertGolden(t, c.name, got)
			for i, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
				if w := tui.StringWidth(line); w > c.w {
					t.Fatalf("row %d is %d cells in a %d wide screen", i, w, c.w)
				}
			}
		})
	}
}

// Losing the provider forgets the family byte totals, like the live rate window,
// so a split from before the outage never reads as current after a reconnect.
func TestTopNowFamilyBytesClearedWhenProviderLost(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	snap, lt := topFlowingWithFamily(t)
	m.apply(0, snap, nil)
	m.applyTraffic(0, lt, nil)
	if !m.liveFamilyBytes.ok {
		t.Fatal("fixture gave no family byte totals")
	}
	m.lost(clock.t, errSnapshotUnavailable)
	if m.liveFamilyBytes.ok {
		t.Fatalf("family byte totals survived the lost provider: %+v", m.liveFamilyBytes)
	}
}

// The demo source carries the same split a real provider does, so `--demo`
// draws the family rows and they agree with the live counters it reports.
func TestDemoSourceCarriesTheFamilySplit(t *testing.T) {
	now := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	src := newDemoTopSource(func() time.Time { return now })
	now = now.Add(2 * time.Second)

	snap, err := src.Fetch(Provider{})
	if err != nil || snap == nil {
		t.Fatalf("demo fetch: %v %v", snap, err)
	}
	if snap.Traffic == nil || snap.Traffic.Directions == nil || snap.Traffic.Directions.Families == nil {
		t.Fatalf("demo snapshot has no family block: %+v", snap.Traffic)
	}
	f := snap.Traffic.Directions.Families
	if f.BillableRx.V4.NowBps <= 0 || f.BillableRx.V6.NowBps <= 0 {
		t.Fatalf("demo family rates are empty: %+v", f.BillableRx)
	}
	// Each split pair sums to its directional figure (to the rounding of whole
	// bytes per second).
	pair := func(s SnapshotFamilySplit) float64 { return s.V4.NowBps + s.V6.NowBps }
	if got, want := pair(f.BillableRx), snap.Traffic.Directions.BillableRx.NowBps; math.Abs(got-want) > 2 {
		t.Fatalf("billable rx family pair %v does not sum to %v", got, want)
	}
	if got, want := pair(f.TotalTx), snap.Traffic.Directions.TotalTx.NowBps; math.Abs(got-want) > 2 {
		t.Fatalf("total tx family pair %v does not sum to %v", got, want)
	}

	lt, err := src.(topTrafficSource).FetchTraffic(Provider{})
	if err != nil || lt == nil {
		t.Fatalf("demo traffic: %v %v", lt, err)
	}
	fb := familyBytesFromLive(lt)
	if !fb.ok {
		t.Fatalf("demo live reply carries no family split: %+v", lt)
	}
	if fb.billableV4+fb.billableV6 != lt.BillableBytes {
		t.Fatalf("billable split %d+%d does not sum to %d", fb.billableV4, fb.billableV6, lt.BillableBytes)
	}
	if fb.totalV4+fb.totalV6 != lt.TotalBytes {
		t.Fatalf("total split %d+%d does not sum to %d", fb.totalV4, fb.totalV6, lt.TotalBytes)
	}
}

func TestTopNowFamilyRatesFollowLiveWindow(t *testing.T) {
	const kib = 1 << 10
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)

	snap := topFlowing(t)
	snap.Rate.NowBps = 1 * kib
	snap.Traffic.TotalNowBps = 1 * kib
	snap.Traffic.Directions = &SnapshotTrafficDirections{
		Families: &SnapshotTrafficFamilies{
			BillableRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 1 * kib},
				V6: SnapshotTrafficDirection{NowBps: 0},
			},
			TotalRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 1 * kib},
				V6: SnapshotTrafficDirection{NowBps: 0},
			},
		},
	}
	m.apply(0, snap, nil)

	// Two live replies a second apart show an IPv6 burst: billable +5 KiB/s
	// (1 v4, 4 v6 -> 20% / 80%) and total +10 KiB/s (2 v4, 8 v6).
	m.applyTraffic(0, &LiveTraffic{
		AtUnixNano:        topBase.UnixNano(),
		BillableBytes:     100 * kib,
		TotalBytes:        200 * kib,
		BillableRxBytes:   u64ptr(100 * kib),
		BillableTxBytes:   u64ptr(0),
		TotalRxBytes:      u64ptr(200 * kib),
		TotalTxBytes:      u64ptr(0),
		BillableRxBytesV6: u64ptr(10 * kib),
		BillableTxBytesV6: u64ptr(0),
		TotalRxBytesV6:    u64ptr(20 * kib),
		TotalTxBytesV6:    u64ptr(0),
	}, nil)
	clock.t = topBase.Add(time.Second)
	m.applyTraffic(0, &LiveTraffic{
		AtUnixNano:        clock.t.UnixNano(),
		BillableBytes:     105 * kib,
		TotalBytes:        210 * kib,
		BillableRxBytes:   u64ptr(105 * kib),
		BillableTxBytes:   u64ptr(0),
		TotalRxBytes:      u64ptr(210 * kib),
		TotalTxBytes:      u64ptr(0),
		BillableRxBytesV6: u64ptr(12 * kib),
		BillableTxBytesV6: u64ptr(2 * kib),
		TotalRxBytesV6:    u64ptr(25 * kib),
		TotalTxBytesV6:    u64ptr(3 * kib),
	}, nil)

	got, _ := showOnSim(t, m, 120, 40)
	if !strings.Contains(got, "billable  5.0 KiB/s") {
		t.Fatalf("expected live billable rate 5.0 KiB/s:\n%s", got)
	}
	if !strings.Contains(got, "  ipv4    1.0 KiB/s      20%") || !strings.Contains(got, "  ipv6    4.0 KiB/s      80%") {
		t.Fatalf("expected live billable family split 1.0 KiB/s (20%%) / 4.0 KiB/s (80%%):\n%s", got)
	}
	if !strings.Contains(got, "total     10.0 KiB/s") {
		t.Fatalf("expected live total rate 10.0 KiB/s:\n%s", got)
	}
	if !strings.Contains(got, "  ipv4     2.0 KiB/s     20%") || !strings.Contains(got, "  ipv6     8.0 KiB/s     80%") {
		t.Fatalf("expected live total family split 2.0 KiB/s (20%%) / 8.0 KiB/s (80%%):\n%s", got)
	}
}
