package urnettools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/internal/tui"
	"github.com/urfoundation/sn/internal/tui/tcellui"
)

func uint64Ptr(v uint64) *uint64 { return &v }

func blendTestSnapshot(withV6 bool) *NodeSnapshot {
	const mib = 1024.0 * 1024.0
	n := 180
	mkSeries := func(base, amp, v6Frac float64) (SnapshotTrafficDirection, SnapshotFamilySplit) {
		tot := make([]float64, n)
		v4 := make([]float64, n)
		v6 := make([]float64, n)
		for i := 0; i < n; i++ {
			wave := base + amp*float64((i*7)%19)/18.0
			if i%37 >= 30 && i%37 <= 33 {
				wave *= 2.1
			}
			tot[i] = wave * mib
			v6[i] = tot[i] * v6Frac
			v4[i] = tot[i] - v6[i]
		}
		last := n - 1
		dir := SnapshotTrafficDirection{
			NowBps:     tot[last],
			Avg1mBps:   base * mib,
			Avg5mBps:   base * 0.9 * mib,
			HistoryBps: tot,
		}
		fam := SnapshotFamilySplit{
			V4: SnapshotTrafficDirection{NowBps: v4[last], HistoryBps: v4},
			V6: SnapshotTrafficDirection{NowBps: v6[last], HistoryBps: v6},
		}
		return dir, fam
	}

	totTx, totTxFam := mkSeries(10.5, 6.2, 0.38)
	totRx, totRxFam := mkSeries(14.0, 9.5, 0.44)
	billTx, billTxFam := mkSeries(0.85, 0.9, 0.42)
	billRx, billRxFam := mkSeries(4.5, 3.8, 0.41)

	dirs := &SnapshotTrafficDirections{
		TotalTx:    totTx,
		TotalRx:    totRx,
		BillableTx: billTx,
		BillableRx: billRx,
	}
	if withV6 {
		dirs.Families = &SnapshotTrafficFamilies{
			TotalTx:    totTxFam,
			TotalRx:    totRxFam,
			BillableTx: billTxFam,
			BillableRx: billRxFam,
		}
	}

	memLim := uint64(4 * 1024 * 1024 * 1024)
	rss := uint64(2100 * 1024 * 1024)
	fds := 310
	fdLim := 65536
	cpuSec := 142.5
	ltBill := uint64(256 * 1024 * 1024 * 1024 * 1024)
	ltTot := uint64(390 * 1024 * 1024 * 1024 * 1024)

	tlsOnlyLive := 3
	blendLtPQE, blendLtClas, blendLtTLS := uint64(2081), uint64(270), uint64(341)
	snap := &NodeSnapshot{
		Version:       "v3.23.0-fix",
		State:         "flowing",
		H3Mode:        "hybrid",
		UptimeSeconds: 86400,
		Clients:       212,
		Pressure:      0.42,
		Proxies:       SnapshotProxies{Up: 58, Degraded: 2, Connecting: 0, Dead: 0},
		Sessions: SnapshotSessions{
			PQE: 200, Classical: 12, TLSOnly: &tlsOnlyLive,
			Lifetime: &SnapshotSessionLifetime{PQE: &blendLtPQE, Classical: &blendLtClas, TLSOnly: &blendLtTLS},
		},
		Rate: SnapshotRate{
			NowBps:                 billTx.NowBps + billRx.NowBps,
			Avg1mBps:               (billTx.Avg1mBps + billRx.Avg1mBps),
			Avg5mBps:               (billTx.Avg5mBps + billRx.Avg5mBps),
			HistoryIntervalSeconds: 1,
			HistoryBps:             billRx.HistoryBps,
		},
		Traffic: &SnapshotTraffic{
			DirectSession:         &SessionBytes{},
			BillableBytes:         45 * 1024 * 1024 * 1024,
			TotalBytes:            90 * 1024 * 1024 * 1024,
			LifetimeBillableBytes: &ltBill,
			LifetimeTotalBytes:    &ltTot,
			TotalNowBps:           totTx.NowBps + totRx.NowBps,
			TotalAvg1mBps:         totTx.Avg1mBps + totRx.Avg1mBps,
			TotalAvg5mBps:         totTx.Avg5mBps + totRx.Avg5mBps,
			TotalHistoryBps:       totRx.HistoryBps,
			Directions:            dirs,
		},
		Resources: SnapshotResources{
			HeapInuseBytes: 1800 * 1024 * 1024,
			MemLimitBytes:  &memLim,
			RSSBytes:       &rss,
			OpenFDs:        &fds,
			FDLimit:        &fdLim,
			CPUSeconds:     &cpuSec,
			Goroutines:     412,
		},
	}
	return snap
}

func blendTestExtender() ExtenderReading {
	msgs := uint64(748)
	return ExtenderReading{
		Source:      SourceControlSocket,
		Running:     true,
		RoleState:   "serving",
		LiveClients: 37,
		Served:      ExtenderServed{Last24h: 912, Last7d: 5820, ProcessServed: 41032},
		Discovery: &ExtenderDiscovery{
			State:            "running",
			Peers:            9,
			FeedSubscribers:  3,
			MessagesAccepted: &msgs,
		},
		Ports: []ExtenderPort{
			{Name: "tcp 443", Up: true},
			{Name: "udp 443", Up: true},
			{Name: "dns 4053", Up: false, Reason: "address_in_use"},
			{Name: "dns 53", Up: false, Disabled: true},
		},
		Families: []ExtenderFamily{
			{
				IpVersion: 4,
				State:     "activated",
				Ip:        "203.0.113.5",
				Ports:     []ExtenderFamilyPort{{Name: "dns 4053", State: "left out"}},
			},
			{
				IpVersion: 6,
				State:     "not_active",
				Detail:    "no route",
				Ports:     []ExtenderFamilyPort{{Name: "tcp 443", State: "probe failed"}},
			},
		},
		CarrierBytes: []ExtenderCarrierBytes{
			{
				Carrier:        "tcp-443",
				IngressBytes:   800 * 1024 * 1024,
				EgressBytes:    200 * 1024 * 1024,
				IngressBytesV4: 480 * 1024 * 1024,
				EgressBytesV4:  120 * 1024 * 1024,
				IngressBytesV6: 320 * 1024 * 1024,
				EgressBytesV6:  80 * 1024 * 1024,
			},
			{
				Carrier:        "udp-443",
				IngressBytes:   320 * 1024 * 1024,
				EgressBytes:    80 * 1024 * 1024,
				IngressBytesV4: 240 * 1024 * 1024,
				EgressBytesV4:  60 * 1024 * 1024,
				IngressBytesV6: 80 * 1024 * 1024,
				EgressBytesV6:  20 * 1024 * 1024,
			},
			{
				Carrier:        "udp-4053",
				IngressBytes:   48 * 1024 * 1024,
				EgressBytes:    12 * 1024 * 1024,
				IngressBytesV4: 24 * 1024 * 1024,
				EgressBytesV4:  6 * 1024 * 1024,
				IngressBytesV6: 24 * 1024 * 1024,
				EgressBytesV6:  6 * 1024 * 1024,
			},
			{
				Carrier:        "udp-53",
				IngressBytes:   16 * 1024 * 1024,
				EgressBytes:    4 * 1024 * 1024,
				IngressBytesV4: 8 * 1024 * 1024,
				EgressBytesV4:  2 * 1024 * 1024,
				IngressBytesV6: 8 * 1024 * 1024,
				EgressBytesV6:  2 * 1024 * 1024,
			},
		},
	}
}

func newBlendTestModel(t *testing.T, withV6 bool) (*topModel, *fakeClock) {
	t.Helper()
	clock := &fakeClock{t: topBase}
	m := newTestModel(mustTheme(t, "default"), topProviders(1), clock)
	m.viewStyle = topStyleBlend
	m.apply(0, blendTestSnapshot(withV6), nil)
	m.extender = blendTestExtender()
	return m, clock
}

func bufferToANSI(b *tui.Buffer) string {
	var sb strings.Builder
	for y := 0; y < b.Height(); y++ {
		var prev tui.Style
		for x := 0; x < b.Width(); x++ {
			c := b.Cell(x, y)
			if c.Style != prev {
				sb.WriteString("\x1b[0m")
				if c.Style.FG.Kind == tui.ColorRGB {
					r, g, bl := c.Style.FG.Components()
					fmt.Fprintf(&sb, "\x1b[38;2;%d;%d;%dm", r, g, bl)
				} else if c.Style.FG.Kind == tui.Color16 {
					idx := c.Style.FG.Value
					if idx < 8 {
						fmt.Fprintf(&sb, "\x1b[%dm", 30+idx)
					} else {
						fmt.Fprintf(&sb, "\x1b[%dm", 90+idx-8)
					}
				} else if c.Style.FG.Kind == tui.Color256 {
					fmt.Fprintf(&sb, "\x1b[38;5;%dm", c.Style.FG.Value)
				}
				if c.Style.Attrs&tui.AttrBold != 0 {
					sb.WriteString("\x1b[1m")
				}
				if c.Style.Attrs&tui.AttrDim != 0 {
					sb.WriteString("\x1b[2m")
				}
				if c.Style.Attrs&tui.AttrReverse != 0 {
					sb.WriteString("\x1b[7m")
				}
				prev = c.Style
			}
			r := c.Rune
			if r == 0 {
				r = ' '
			}
			sb.WriteRune(r)
		}
		sb.WriteString("\x1b[0m\n")
	}
	return sb.String()
}

func TestTopBlendGoldens(t *testing.T) {
	cases := []struct {
		name   string
		pageID string
		withV6 bool
		w, h   int
	}{
		{name: "top_blend_p1_80x24", pageID: "overview", withV6: true, w: 80, h: 24},
		{name: "top_blend_p1_140x40", pageID: "overview", withV6: true, w: 140, h: 40},
		{name: "top_blend_p1_fallback_140x40", pageID: "overview", withV6: false, w: 140, h: 40},
		{name: "top_blend_p4_140x40", pageID: "remote", withV6: true, w: 140, h: 40},
		{name: "top_blend_p5_140x40", pageID: "billable", withV6: true, w: 140, h: 40},
		{name: "top_blend_p6_140x40", pageID: "total", withV6: true, w: 140, h: 40},
	}

	ansiDir := os.Getenv("URTOP_WRITE_ANSI_DIR")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := newBlendTestModel(t, tc.withV6)
			m.selectPageID(tc.pageID)
			b := tui.New(tc.w, tc.h)
			m.render(b)
			got := b.String()
			assertGolden(t, tc.name, got)

			if ansiDir != "" && tc.pageID == "overview" && tc.withV6 {
				if err := os.MkdirAll(ansiDir, 0o755); err != nil {
					t.Fatalf("mkdir ansi dir: %v", err)
				}
				p := filepath.Join(ansiDir, tc.name+".ansi")
				if err := os.WriteFile(p, []byte(bufferToANSI(b)), 0o644); err != nil {
					t.Fatalf("write ansi dump: %v", err)
				}
			}
		})
	}
}

// TestTopBlendUpCountExcludesDegraded checks the summary strip counts only up
// proxies in the numerator while keeping the whole pool in the denominator.
func TestTopBlendUpCountExcludesDegraded(t *testing.T) {
	m, _ := newBlendTestModel(t, true)
	m.selectPageID("overview")
	b := tui.New(140, 40)
	m.render(b)
	out := b.String()
	if !strings.Contains(out, "Connected") || !strings.Contains(out, "58 / 60") {
		t.Fatalf("summary strip missing Connected 58 / 60:\n%s", out)
	}
	if strings.Contains(out, "60 / 60") {
		t.Fatalf("summary strip still includes degraded proxies in Connected:\n%s", out)
	}
}

func TestTopBlendV6MinimumCellAndThinStrip(t *testing.T) {
	v4Style, v6Style, fallbackStyle, _ := blendPalette(mustTheme(t, "default"))
	if v4Style.FG != tui.RGB(0x50, 0x8C, 0xEE) {
		t.Fatalf("expected IPv4 #508CEE, got %+v", v4Style.FG)
	}
	if v6Style.FG != tui.RGB(0xC1, 0xF2, 0x8C) {
		t.Fatalf("expected IPv6 #C1F28C, got %+v", v6Style.FG)
	}

	// Column 0: dominant IPv4 (100 MiB/s) + tiny IPv6 (0.001 MiB/s) -> v6 MUST still get >=1 cell on top AND thin strip cell.
	// Column 1: pure IPv4 (50 MiB/s) + zero IPv6 -> NO v6 cell anywhere.
	// Column 2: pure IPv6 (10 MiB/s) -> v6 cells + thin strip cell.
	// Column 3: idle (0, 0) -> blank.
	bTot := []float64{100.001, 50.0, 10.0, 0.0}
	bV4 := []float64{100.0, 50.0, 0.0, 0.0}
	bV6 := []float64{0.001, 0.0, 10.0, 0.0}

	b := tui.New(4, 6)
	drawBlendStackedGraph(b, bTot, bV4, bV6, true, 100.001, v4Style, v6Style, fallbackStyle, false)

	// Column 0: rows 0..4 are stacked area, row 5 is thin v6 strip.
	v6StackCount := 0
	v4StackCount := 0
	highestV6Y := 99
	lowestV4Y := -1
	for y := 0; y < 5; y++ {
		c := b.Cell(0, y)
		if c.Style.FG == blendIPv6Color && c.Rune != ' ' && c.Rune != 0 {
			v6StackCount++
			if y < highestV6Y {
				highestV6Y = y
			}
		}
		if c.Style.FG == blendIPv4Color && c.Rune != ' ' && c.Rune != 0 {
			v4StackCount++
			if y > lowestV4Y {
				lowestV4Y = y
			}
		}
	}
	if v6StackCount < 1 {
		t.Fatalf("dominant IPv4 hid tiny IPv6: expected >= 1 v6 cell in stacked area, got 0")
	}
	if v4StackCount < 1 {
		t.Fatalf("expected IPv4 base cells in column 0, got 0")
	}
	if highestV6Y >= lowestV4Y {
		t.Fatalf("expected IPv6 (y=%d) drawn on top of IPv4 (y=%d)", highestV6Y, lowestV4Y)
	}
	strip0 := b.Cell(0, 5)
	if strip0.Style.FG != blendIPv6Color || strip0.Rune == ' ' || strip0.Rune == 0 {
		t.Fatalf("expected non-blank thin v6 strip cell for tiny v6>0, got rune=%q fg=%+v", strip0.Rune, strip0.Style.FG)
	}

	// Column 1 (v6 == 0): must have zero v6 cells in stack and blank strip.
	for y := 0; y < 6; y++ {
		c := b.Cell(1, y)
		if c.Style.FG == blendIPv6Color {
			t.Fatalf("column 1 has v6==0 but row %d has v6 color", y)
		}
	}
	if c := b.Cell(1, 5); c.Rune != ' ' && c.Rune != 0 {
		t.Fatalf("column 1 has v6==0 but strip row is %q", c.Rune)
	}

	// Column 2 (pure v6): strip must be full block █ (10/10 = maxV6).
	if c := b.Cell(2, 5); c.Rune != '█' || c.Style.FG != blendIPv6Color {
		t.Fatalf("expected full block on thin v6 strip for maxV6 column, got rune=%q fg=%+v", c.Rune, c.Style.FG)
	}
}

// TestTopBlendNarrowTrafficBandsKeepBothRates checks 80-column blend bands
// retain both formatted IPv4 and IPv6 live rates instead of truncating v6.
func TestTopBlendNarrowTrafficBandsKeepBothRates(t *testing.T) {
	m, _ := newBlendTestModel(t, true)
	m.selectPageID("remote")
	b := tui.New(80, 24)
	m.render(b)
	out := b.String()
	for _, want := range []string{
		"v4 21.74 / v6 13.33",
		"v4 27.64 / v6 21.71",
		"v4 2.13 / v6 1.54",
		"v4 10.28 / v6 7.15",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("80x24 blend Traffic bands missing full rate pair %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "v6 …") {
		t.Errorf("80x24 blend Traffic bands truncated the IPv6 rate:\n%s", out)
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := tui.StringWidth(line); w > 80 {
			t.Fatalf("row %d is %d cells in an 80 wide screen", i, w)
		}
	}
}

// TestPanelScrollResetsWhenAnotherPanelOpens checks every path that changes
// the active panel starts the new panel at the top instead of the previous
// panel's scroll offset.
func TestPanelScrollResetsWhenAnotherPanelOpens(t *testing.T) {
	m, _ := newBlendTestModel(t, true)
	for _, tc := range []struct {
		name  string
		key   rune
		panel string
	}{
		{"alerts", 'a', "alerts"},
		{"gauges", 'i', "gauges"},
		{"carriers", 'v', "carriers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.panel = "extender"
			m.panelScroll = 4
			m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: tc.key})
			if m.panel != tc.panel || m.panelScroll != 0 {
				t.Fatalf("key %c: panel=%q scroll=%d, want %q at 0", tc.key, m.panel, m.panelScroll, tc.panel)
			}
		})
	}

	t.Run("mouse dismiss", func(t *testing.T) {
		m.panel = "extender"
		m.panelScroll = 2
		m.handle(tcellui.Event{Kind: tcellui.EventMouse, Action: tcellui.MousePress, Button: tcellui.MouseLeft})
		if m.panel != "" || m.panelScroll != 0 {
			t.Fatalf("mouse dismiss: panel=%q scroll=%d, want empty at 0", m.panel, m.panelScroll)
		}
	})
}

func TestTopBlendNilV6Fallback(t *testing.T) {
	m, _ := newBlendTestModel(t, false)
	b := tui.New(140, 40)
	m.render(b)
	txt := b.String()

	if !strings.Contains(txt, "no IPv6 counters") {
		t.Fatalf("expected fallback legend 'no IPv6 counters', got:\n%s", txt)
	}
	if !strings.Contains(txt, "combined rate") {
		t.Fatalf("expected 'combined rate' label in nil-v6 fallback")
	}
	if strings.Contains(txt, "v6 strip") {
		t.Fatalf("nil-v6 fallback must not show v6 strip")
	}
	// Verify no graph cell uses blendIPv6Color (extender ribbon may still have v4/v6 if extender has family bytes).
	for y := 3; y < 32; y++ {
		for x := 0; x < b.Width(); x++ {
			if b.Cell(x, y).Style.FG == blendIPv6Color {
				t.Fatalf("nil-v6 fallback drew IPv6 color in card area at (%d,%d)", x, y)
			}
		}
	}
}

func TestTopBlendPopupsContainAllFields(t *testing.T) {
	m, clock := newBlendTestModel(t, true)
	m.snap.RestartPending = true
	m.addEvent(clock.Now().Add(-15*time.Second), "proxy pool recovered", topGood)
	m.addEvent(clock.Now().Add(-5*time.Second), "dns 4053 bind failed", topBad)
	m.addEvent(clock.Now().Add(-2*time.Second), "dns 4053 bind failed", topBad)
	m.rt.ok = true
	m.rt.cur = &NodeInternals{
		Goroutines:       412,
		HeapObjectsBytes: 1800 * 1024 * 1024,
		HeapStacksBytes:  24 * 1024 * 1024,
		HeapGoalBytes:    2200 * 1024 * 1024,
		GCCycles:         120,
		GCCPUFraction:    0.015,
		GCPauseP99Ms:     1.4,
		SchedLatP99Ms:    0.8,
		Transport: &NodeTransportStats{
			H3Up:             48,
			H3TxSharePercent: 72,
			H3Drops:          2,
			H3BytesTx:        12 * 1024 * 1024 * 1024,
			H1BytesTx:        4 * 1024 * 1024 * 1024,
		},
	}

	renderPopup := func(r rune, w, h int) string {
		m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: r})
		b := tui.New(w, h)
		m.render(b)
		return b.String()
	}

	// N = Now popup
	nowTxt := renderPopup('N', 120, 40)
	for _, want := range []string{"Now", "h3:hybrid", "RATE", "billable", "total", "family", "BYTES", "session", "lifetime", "clients", "212", "ENCRYPTION", "post-quantum sessions", "2081", "classical sessions", "270", "TLS only peers", "341", "pressure", "RESTART PENDING"} {
		if !strings.Contains(nowTxt, want) {
			t.Errorf("Now popup missing %q:\n%s", want, nowTxt)
		}
	}

	// X = Extender popup (every real Extender box field!)
	extTxt := renderPopup('X', 120, 40)
	for _, want := range []string{
		"Extender", "serving", "gossip", "9 peers 3 feeds 748 msgs",
		"tcp 443", "udp 443", "dns 4053", "DOWN: address already in use", "dns 53", "off by setting",
		"ACTIVE 203.0.113.5", "dns 4053: left out", "not active: no route", "tcp 443: probe failed",
		"clients", "37 now", "tcp443", "udp443", "udp4053", "udp53", "ipv4", "ipv6",
		"912 24h 5820 7d 41032 process",
	} {
		if !strings.Contains(extTxt, want) {
			t.Errorf("Extender popup missing %q:\n%s", want, extTxt)
		}
	}

	// Verify Extender popup scrolls cleanly at 80x24
	b80 := tui.New(80, 24)
	m.render(b80)
	if !strings.Contains(b80.String(), "Up/Down scroll") {
		t.Errorf("expected scroll hint in Extender popup at 80x24")
	}
	m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyDown})
	if m.panelScroll != 1 {
		t.Errorf("expected Down key to scroll Extender popup to 1, got %d", m.panelScroll)
	}

	// I = Internals popup
	intTxt := renderPopup('I', 120, 40)
	for _, want := range []string{"Internals", "gor", "412", "objects", "stacks", "goal", "gc cpu", "sched", "h3", "up 48 tx 72% drops 2", "h3/all"} {
		if !strings.Contains(intTxt, want) {
			t.Errorf("Internals popup missing %q:\n%s", want, intTxt)
		}
	}

	// E = Events popup
	evTxt := renderPopup('E', 120, 40)
	for _, want := range []string{"Events", "proxy pool recovered", "dns 4053 bind failed", "x2"} {
		if !strings.Contains(evTxt, want) {
			t.Errorf("Events popup missing %q:\n%s", want, evTxt)
		}
	}

	// S = Resources popup
	resTxt := renderPopup('S', 120, 40)
	for _, want := range []string{"Resources", "heap", "fds", "310/65536", "rss"} {
		if !strings.Contains(resTxt, want) {
			t.Errorf("Resources popup missing %q:\n%s", want, resTxt)
		}
	}
}

// The help overlay must not direct blend-style users to press S for a scan,
// because S opens Resources there and lowercase s runs the scan.
func TestTopHelpIsStyleAwareForScanAndResources(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, blendTestSnapshot(true), nil)

	split := strings.Join(m.helpText(), "\n")
	if !strings.Contains(split, "S                start a UDP and IPv6 capability scan on the selected provider") {
		t.Fatalf("split help lost the S scan binding:\n%s", split)
	}
	if strings.Contains(split, "open the Resources popup") {
		t.Fatalf("split help offered S for Resources:\n%s", split)
	}

	m.viewStyle = topStyleBlend
	blend := strings.Join(m.helpText(), "\n")
	if !strings.Contains(blend, "S                open the Resources popup") {
		t.Fatalf("blend help lost the S Resources binding:\n%s", blend)
	}
	if !strings.Contains(blend, "s starts a capability scan") {
		t.Fatalf("blend help did not name the available scan key:\n%s", blend)
	}
	if strings.Contains(blend, "S                start a UDP and IPv6 capability scan") {
		t.Fatalf("blend help still says S starts a scan:\n%s", blend)
	}
}

func TestTopBlendKeyHandlingAndPersistence(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(mustTheme(t, "default"), topProviders(1), clock)
	m.settingsPath = filepath.Join(t.TempDir(), "top.conf")
	m.apply(0, blendTestSnapshot(true), nil)

	// Default style is split.
	if m.currentStyle() != topStyleSplit {
		t.Fatalf("expected default style split, got %q", m.currentStyle())
	}

	// V cycles split -> blend and saves to top.conf.
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'V'})
	if m.currentStyle() != topStyleBlend {
		t.Fatalf("expected V to cycle to blend, got %q", m.currentStyle())
	}
	loaded := loadTopSettings(m.settingsPath)
	if loaded.Style != "blend" {
		t.Fatalf("expected persisted style=blend, got %q", loaded.Style)
	}

	// Popup keys toggle on/off and Esc closes without quitting.
	for _, tc := range []struct {
		key   rune
		panel string
	}{
		{'N', "now"},
		{'X', "extender"},
		{'I', "internals"},
		{'E', "events"},
		{'S', "resources"},
	} {
		m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: tc.key})
		if m.panel != tc.panel {
			t.Fatalf("key %c: expected panel %q, got %q", tc.key, tc.panel, m.panel)
		}
		// Pressing same key toggles off.
		m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: tc.key})
		if m.panel != "" {
			t.Fatalf("key %c second press: expected panel closed, got %q", tc.key, m.panel)
		}
		// Open again and close with Esc.
		m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: tc.key})
		eff := m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyEsc})
		if eff == topQuit || m.panel != "" {
			t.Fatalf("Esc on %s popup: eff=%v panel=%q", tc.panel, eff, m.panel)
		}
	}

	// R stays the Traffic chart toggle.
	if m.remote {
		t.Fatalf("expected remote initially false")
	}
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'R'})
	if !m.remote {
		t.Fatalf("expected R to toggle remote Traffic chart on")
	}
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'R'})
	if m.remote {
		t.Fatalf("expected second R to toggle remote Traffic chart off")
	}

	// V cycles blend -> split.
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'V'})
	if m.currentStyle() != topStyleSplit {
		t.Fatalf("expected V to cycle back to split, got %q", m.currentStyle())
	}

	// In split style, S does not open the resources popup.
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'S'})
	if m.panel == "resources" {
		t.Fatalf("split style should keep S for proxy scan, not resources popup")
	}

	// --style flag parsing.
	st, rest, err := stripStyleFlag([]string{"--style", "blend", "--interval", "2s"})
	if err != nil || st != "blend" || len(rest) != 2 {
		t.Fatalf("stripStyleFlag space form: st=%q rest=%v err=%v", st, rest, err)
	}
	st, rest, err = stripStyleFlag([]string{"--style=scoreboard"})
	if err != nil || st != "scoreboard" || len(rest) != 0 {
		t.Fatalf("stripStyleFlag eq form: st=%q rest=%v err=%v", st, rest, err)
	}
	if id, ok := topStyleByName("scoreboard"); !ok || id != topStyleBlend {
		t.Fatalf("expected scoreboard alias to resolve to blend, got %q %v", id, ok)
	}
	if _, _, err := stripStyleFlag([]string{"--style"}); err == nil {
		t.Fatalf("expected error for missing --style value")
	}
}

func TestTopBlendLeavesOtherPagesUnchanged(t *testing.T) {
	// Pages 2 (flow), 3 (panel), 7 (transports), 8 (family), 9 (bytes), 0 (system)
	// must render identically regardless of split vs blend style.
	for _, pageID := range []string{"flow", "panel", "transports", familyPageID, "bytes", "system"} {
		t.Run(pageID, func(t *testing.T) {
			clock := &fakeClock{t: topBase}
			snap := blendTestSnapshot(true)
			mSplit := newTestModel(mustTheme(t, "default"), topProviders(1), clock)
			mSplit.apply(0, snap, nil)
			mSplit.page = pageByID(pageID)
			bSplit := tui.New(120, 40)
			mSplit.render(bSplit)

			mBlend := newTestModel(mustTheme(t, "default"), topProviders(1), clock)
			mBlend.viewStyle = topStyleBlend
			mBlend.apply(0, snap, nil)
			mBlend.page = pageByID(pageID)
			bBlend := tui.New(120, 40)
			mBlend.render(bBlend)

			if bSplit.String() != bBlend.String() {
				t.Fatalf("page %q changed between split and blend styles", pageID)
			}
		})
	}
}

func TestTopBlendPopupGoroutinesScroll(t *testing.T) {
	m, _ := newBlendTestModel(t, true)
	groups := make([]GoroutineGroup, 11)
	for i := range groups {
		groups[i] = GoroutineGroup{Count: 11 - i, Func: fmt.Sprintf("pkg.fn%d", i)}
	}
	m.rt.ok, m.rt.gOK, m.rt.showing = true, true, true
	m.rt.groups = &GoroutineGroups{Total: 66, Groups: groups}
	m.gorHeight = 10

	// Internals popup showing goroutines must scroll gorScroll up to the final group (offset 1).
	m.panel = "internals"
	m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyDown})
	if m.gorScroll != 1 {
		t.Fatalf("expected internals goroutines popup Down to reach offset 1, got %d", m.gorScroll)
	}
	m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyUp})
	if m.gorScroll != 0 {
		t.Fatalf("expected Up to return to offset 0, got %d", m.gorScroll)
	}
}

// A provider without per-direction blocks has only combined total and
// billable rates. The blend style must label those as combined and not hang
// combined rates on upload/download series leaving the other side zero.
func TestTopBlendFallbackLabelsCombinedSeries(t *testing.T) {
	m, _ := newBlendTestModel(t, false)
	m.snap.Traffic.Directions = nil
	m.selectPageID("overview")
	b := tui.New(140, 40)
	m.render(b)
	out := b.String()
	for _, want := range []string{"COMBINED TOTAL", "COMBINED BILLABLE"} {
		if !strings.Contains(out, want) {
			t.Fatalf("combined fallback missing %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"↑ TOTAL", "↓ TOTAL", "↑ BILLABLE", "↓ BILLABLE"} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("combined fallback still labels a directional series %q:\n%s", unwanted, out)
		}
	}
	series, _, combined := m.blendSeriesSet()
	if !combined || series[0].label != "COMBINED TOTAL" || series[1].label != "COMBINED BILLABLE" {
		t.Fatalf("fallback series = %+v combined=%t", series[:2], combined)
	}
	if series[0].nowTotal <= 0 || series[1].nowTotal <= 0 {
		t.Fatalf("combined fallback lost rates: total=%v billable=%v", series[0].nowTotal, series[1].nowTotal)
	}
	// The Traffic, Billable and Total pages draw two combined bands and one
	// combined band instead of directional zeros.
	for _, tc := range []struct{ id, want string }{
		{"remote", "COMBINED BILLABLE"},
		{"billable", "COMBINED BILLABLE"},
		{"total", "COMBINED TOTAL"},
	} {
		m.selectPageID(tc.id)
		b := tui.New(140, 40)
		m.render(b)
		if got := b.String(); !strings.Contains(got, tc.want) {
			t.Fatalf("page %s fallback missing %q:\n%s", tc.id, tc.want, got)
		}
	}
}

// At 80x24 the linger banner takes one row and leaves the first Traffic band
// a two-row interior. The band still shows its label and rate instead of
// disappearing.
func TestTopBlendTrafficFirstBandWithLingerBanner(t *testing.T) {
	m, _ := newBlendTestModel(t, true)
	m.providers[0].User, m.providers[0].Unit = "alice", "urnetwork.service"
	m.linger = []topLingerReading{{User: "alice", Enabled: false, CheckedAt: topBase}}
	m.lingerFixable = true
	m.selectPageID("remote")
	b := tui.New(80, 24)
	renderFresh(m, b)
	out := b.String()
	if !strings.Contains(out, "LINGERING IS OFF") {
		t.Fatalf("linger banner not drawn:\n%s", out)
	}
	lines := strings.Split(out, "\n")
	found := false
	for i, line := range lines {
		if !strings.Contains(line, "↑ TOTAL") {
			continue
		}
		if i+1 >= len(lines) {
			t.Fatalf("first band label on last row:\n%s", out)
		}
		series, _, _ := m.blendSeriesSet()
		wantRate := blendFormatRate(series[0].nowTotal)
		if strings.Contains(lines[i+1], wantRate) {
			found = true
		}
	}
	if !found {
		t.Fatalf("first Traffic band did not render its rate row with the linger banner at 80x24:\n%s", out)
	}
}

func TestBlendPeakAgeAdvancesWhenSnapshotStalls(t *testing.T) {
	now := time.Unix(1_790_000_000, 0)
	s := blendSeriesData{intervalSec: 1, histTotal: []float64{1, 5, 2, 3}, newest: now.Add(-30 * time.Second)}
	computeBlendStats(&s, 180, now)
	if s.peak != 5 || s.peakAgeSec != 32 {
		t.Fatalf("stalled peak = %v age %ds, want 5 age 32s (two sample steps plus 30s stall)", s.peak, s.peakAgeSec)
	}
	fresh := blendSeriesData{intervalSec: 1, histTotal: []float64{1, 5, 2, 3}, newest: now}
	computeBlendStats(&fresh, 180, now)
	if fresh.peakAgeSec != 2 {
		t.Fatalf("fresh peak age = %d, want 2s", fresh.peakAgeSec)
	}
}

// Summary stats expire with the sample clock and the 30-second figures use a
// stricter cutoff than the 3-minute window.
func TestBlendStatsExpireWithSampleClock(t *testing.T) {
	now := time.Unix(1_790_000_000, 0)
	stalled := blendSeriesData{intervalSec: 1, histTotal: []float64{100, 0}, newest: now.Add(-181 * time.Second)}
	computeBlendStats(&stalled, 180, now)
	if stalled.volTotal != 0 || stalled.mean != 0 || stalled.last30Mean != 0 || stalled.last30Peak != 0 || stalled.p95 != 0 || stalled.peak != 0 || stalled.peakAgeSec != 0 {
		t.Fatalf("stalled stats survived the 3m window: %+v", stalled)
	}

	separate := blendSeriesData{
		intervalSec: 1,
		histTotal:   []float64{10, 20, 30, 40, 50, 60, 70},
		newest:      now.Add(-27 * time.Second),
	}
	computeBlendStats(&separate, 180, now)
	if separate.volTotal != 280 || separate.mean != 40 || separate.p95 != 70 || separate.peak != 70 {
		t.Fatalf("3m stats = %+v, want all seven samples inside the window", separate)
	}
	if separate.last30Mean != 60 || separate.last30Peak != 70 {
		t.Fatalf("30s stats = mean %v peak %v, want the last three samples only", separate.last30Mean, separate.last30Peak)
	}

	old := blendSeriesData{intervalSec: 1, histTotal: []float64{1, 2, 3, 4, 5}, newest: now.Add(-100 * time.Second)}
	computeBlendStats(&old, 180, now)
	if old.volTotal != 15 || old.mean != 3 || old.last30Mean != 0 || old.last30Peak != 0 {
		t.Fatalf("old-but-in-window stats = %+v, want 3m window without 30s samples", old)
	}
}

// A stale snapshot's current rate must not restore a peak after its history
// has aged out, while a fresh current-rate peak keeps its elapsed age.
func TestBlendPeakExpiresCurrentRateWithSampleClock(t *testing.T) {
	now := time.Unix(1_790_000_000, 0)
	stalled := blendSeriesData{
		intervalSec: 1,
		nowTotal:    50,
		histTotal:   []float64{100, 50},
		newest:      now.Add(-181 * time.Second),
	}
	computeBlendStats(&stalled, 180, now)
	if stalled.peak != 0 || stalled.peakAgeSec != 0 {
		t.Fatalf("stalled current-rate peak = %v age %ds, want expired", stalled.peak, stalled.peakAgeSec)
	}
	fresh := blendSeriesData{
		intervalSec: 1,
		nowTotal:    50,
		histTotal:   []float64{10, 20},
		newest:      now.Add(-10 * time.Second),
	}
	computeBlendStats(&fresh, 180, now)
	if fresh.peak != 50 || fresh.peakAgeSec != 10 {
		t.Fatalf("fresh current-rate peak = %v age %ds, want 50 age 10s", fresh.peak, fresh.peakAgeSec)
	}
}

// Both directional and combined blend series expire the stale current-rate
// peak when the snapshot stops updating.
func TestBlendSeriesPeakExpiresWhenSnapshotStalls(t *testing.T) {
	for _, tc := range []struct {
		name       string
		directions bool
	}{
		{"directional", true},
		{"combined", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{t: topBase}
			m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
			snap := blendTestSnapshot(true)
			if !tc.directions {
				snap.Traffic.Directions = nil
			}
			m.apply(0, snap, nil)
			clock.Advance(181 * time.Second)
			series, _, combined := m.blendSeriesSet()
			if combined == tc.directions {
				t.Fatalf("combined = %t, want directions=%t", combined, tc.directions)
			}
			limit := 4
			if combined {
				limit = 2
			}
			for i := 0; i < limit; i++ {
				if series[i].peak != 0 || series[i].peakAgeSec != 0 {
					t.Fatalf("series %d stale peak = %v age %ds, want expired", i, series[i].peak, series[i].peakAgeSec)
				}
			}
		})
	}
}

// An explicit --style must win over the saved top.conf style, while a run
// without --style keeps the saved style.
func TestCmdTopStyleFlagWinsOverSavedSettings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		saved string
		args  []string
	}{
		{"explicit blend over saved split", "split", []string{"--style", "blend"}},
		{"saved blend kept without flag", "blend", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scr := newFrameScreenAt(80, 24)
			stubTopDiscovery(t, scr, func() []Provider {
				return []Provider{{Unit: "urnetwork.service", Running: true, PID: 42}}
			})
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("USERPROFILE", dir)
			t.Setenv("APPDATA", filepath.Join(dir, ".config"))
			t.Setenv("LOCALAPPDATA", filepath.Join(dir, ".config"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
			confPath := topSettingsPath()
			if err := os.MkdirAll(filepath.Dir(confPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(confPath, []byte("style = "+tc.saved+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			topSourceFn = func() topSource {
				return topSourceFunc(func(Provider) (*NodeSnapshot, error) {
					return topFlowing(t), nil
				})
			}
			result := make(chan error, 1)
			go func() { result <- cmdTop(tc.args) }()
			scr.waitForFrame(t, "style: blend")
			finishTop(t, scr, result)
		})
	}
}

// Blend graph buckets follow sample time, not the array's right edge: a
// stalled provider's newest sample moves left as now advances and leaves the
// unsampled interval empty.
func TestBucketBlendSeriesPlacesSamplesByTime(t *testing.T) {
	now := time.Unix(1_790_000_000, 0)
	interval := time.Second
	hist := []float64{1, 2, 3, 4, 5, 6}
	newest := now.Add(-30 * time.Second) // samples at now-35 .. now-30
	cols := 60
	bTot, _, _ := bucketBlendSeries(hist, nil, nil, false, cols, 60, newest, now, interval)
	if bTot[25] != 1 || bTot[30] != 6 {
		t.Fatalf("dated buckets = %v, want sample 1 at col 25 and sample 6 at col 30", bTot)
	}
	for x := 31; x < cols; x++ {
		if bTot[x] != 0 {
			t.Fatalf("unsampled interval col %d = %v, want 0", x, bTot[x])
		}
	}
	// The same stalled history in a later frame moves further left.
	later := now.Add(25 * time.Second)
	bLater, _, _ := bucketBlendSeries(hist, nil, nil, false, cols, 60, newest, later, interval)
	if bLater[0] != 1 || bLater[5] != 6 || bLater[6] != 0 {
		t.Fatalf("later dated buckets = %v, want samples at cols 0..5", bLater)
	}
	// Once the newest sample leaves the window every column is empty.
	expired, _, _ := bucketBlendSeries(hist, nil, nil, false, cols, 60, newest, now.Add(40*time.Second), interval)
	for x, v := range expired {
		if v != 0 {
			t.Fatalf("expired sample left at col %d = %v", x, v)
		}
	}
}

// At 80 columns the blend footer keeps page, mouse, menu and quit hints
// visible instead of spending the row on panel and style hints.
func TestTopBlendFooterKeepsEssentialHintsAt80(t *testing.T) {
	m, _ := newBlendTestModel(t, true)
	m.selectPageID("overview")
	b := tui.New(80, 24)
	renderFresh(m, b)
	out := b.String()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	footer := lines[len(lines)-1]
	for _, want := range []string{"[/] page", "M mouse ", "m menu", "q quit"} {
		if !strings.Contains(footer, want) {
			t.Fatalf("80-col blend footer missing %q: %q", want, footer)
		}
	}
	for _, region := range []string{"footer:pages", "footer:mouse", "footer:menu", "footer:quit"} {
		if regionByName(m.regions, region) == nil {
			t.Fatalf("80-col blend footer recorded no hit region %q", region)
		}
	}
	if strings.Contains(footer, "X extender") {
		t.Fatalf("80-col blend footer kept panel hints ahead of essentials: %q", footer)
	}
}
