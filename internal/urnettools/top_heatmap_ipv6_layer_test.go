package urnettools

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/internal/tui"
)

// heatDetailModel is a grid model with a detail map, so the layer and palette
// tests read the same fields a live provider sends.
func heatDetailModel(t *testing.T, th tui.Theme, n int) *topModel {
	t.Helper()
	m := topHeatGridModel(t, th, n)
	m.proxyDetail = map[int]ProxyCellDetail{}
	return m
}

func TestHeatmapIPv6LayerToggleRoundTripAndNotPersisted(t *testing.T) {
	m := heatDetailModel(t, tui.DefaultTheme(), 100)
	m.settingsPath = filepath.Join(t.TempDir(), "top.conf")
	if m.proxyHeatmapIPv6 {
		t.Fatal("IPv6 layer should be off by default")
	}

	pressKey(m, 'h')
	if !m.proxyHeatmapIPv6 {
		t.Fatal("first press of h did not enable the IPv6 layer")
	}
	if !m.proxyLayerFetch {
		t.Fatal("turning the layer on should ask for a detail fetch")
	}

	// The layer choice is a view state, not a setting: saving the settings
	// must not write it, and a reload must come back on the health layer.
	if err := saveTopSettings(m.settingsPath, m.settings()); err != nil {
		t.Fatal(err)
	}
	reloaded := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	reloaded.applySettings(loadTopSettings(m.settingsPath))
	if reloaded.proxyHeatmapIPv6 {
		t.Fatal("the IPv6 layer must not be persisted in top.conf")
	}

	pressKey(m, 'h')
	if m.proxyHeatmapIPv6 {
		t.Fatal("second press of h did not return to the health layer")
	}

	// Uppercase toggles too, like every other view key.
	pressKey(m, 'H')
	if !m.proxyHeatmapIPv6 {
		t.Fatal("H did not enable the IPv6 layer")
	}
}

func TestHeatmapIPv6LayerDoesNotStealMenuKey(t *testing.T) {
	m := heatDetailModel(t, tui.DefaultTheme(), 10)
	pressKey(m, 'm')
	if !m.menu {
		t.Fatal("m did not open the menu")
	}
	// h in the menu is the previous-choice key and must not touch the layer.
	before := m.theme.Name
	pressKey(m, 'h')
	if m.proxyHeatmapIPv6 {
		t.Fatal("h inside the menu toggled the IPv6 layer")
	}
	if m.theme.Name == before {
		t.Fatalf("h inside the menu did not step the selected row back: theme still %q", before)
	}
	if !m.menu {
		t.Fatal("h inside the menu closed the menu")
	}
}

func TestHeatmapPaletteAHealthLayerPerStateAndDepth(t *testing.T) {
	for _, themeName := range []string{"default", "neon"} {
		for _, depth := range []tui.Depth{tui.DepthTrue, tui.Depth256, tui.Depth16} {
			t.Run(themeName, func(t *testing.T) {
				var th tui.Theme
				if themeName == "neon" {
					th = tui.NeonThemeDepth(depth)
				} else {
					th = tui.DefaultTheme()
				}
				m := newTestModel(th, topProviders(1), &fakeClock{t: topBase})
				m.colorDepth = depth
				m.proxyDetail = map[int]ProxyCellDetail{
					1: {Index: 1, UDP: "ok"},
					2: {Index: 2, UDP: "unchecked"},
					3: {Index: 3, UDP: "no_relay"},
					4: {Index: 4, UDP: "mismatch"},
					5: {Index: 5, UDP: "unknown"},
					6: {Index: 6, UDP: "direct"},
				}
				pal := tui.HeatmapPaletteDepth(depth)

				cases := []struct {
					name string
					cell proxyCell
					want tui.Color
				}{
					{"up_udp_ok", proxyCell{index: 1, state: ProxyCellUp, bucket: 0}, pal.UpUDPOK},
					{"up_unchecked", proxyCell{index: 2, state: ProxyCellUp, bucket: 0}, pal.UpUnchecked},
					{"up_no_relay", proxyCell{index: 3, state: ProxyCellUp, bucket: 0}, pal.UpNoUDP},
					{"up_mismatch", proxyCell{index: 4, state: ProxyCellUp, bucket: 0}, pal.UpNoUDP},
					{"up_unknown_udp", proxyCell{index: 5, state: ProxyCellUp, bucket: 0}, pal.UpUnchecked},
					{"up_direct", proxyCell{index: 6, state: ProxyCellUp, bucket: 0}, pal.UpUDPOK},
					{"up_no_detail", proxyCell{index: 99, state: ProxyCellUp, bucket: 0}, pal.UpUnchecked},
					{"dead", proxyCell{index: 1, state: ProxyCellDead, bucket: 0}, pal.Dead},
					{"connecting", proxyCell{index: 1, state: ProxyCellConnecting, bucket: 0}, pal.Connecting},
					{"degraded", proxyCell{index: 1, state: ProxyCellDegraded, bucket: 0}, pal.Degraded},
					{"parked", proxyCell{index: 1, state: ProxyCellParked, bucket: 0}, pal.Parked},
				}
				for _, tc := range cases {
					got := m.proxyCellStyleFor(tc.cell, tc.cell.bucket)
					if got.FG != tc.want {
						t.Errorf("depth=%d %s: FG=%+v, want %+v", depth, tc.name, got.FG, tc.want)
					}
				}
			})
		}
	}
}

func TestHeatmapPaletteARampBrightensWithThroughput(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.colorDepth = tui.DepthTrue
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	for bucket := 0; bucket < 8; bucket++ {
		got := m.proxyCellStyleFor(proxyCell{index: 1, state: ProxyCellUp, bucket: uint8(bucket)}, uint8(bucket))
		if got.FG != pal.UpUncheckedRamp[bucket] {
			t.Errorf("bucket %d: FG=%+v, want ramp %+v", bucket, got.FG, pal.UpUncheckedRamp[bucket])
		}
	}
	// A bucket past the ramp clamps to the last entry rather than panicking.
	got := m.proxyCellStyleFor(proxyCell{index: 1, state: ProxyCellUp, bucket: 40}, 40)
	if got.FG != pal.UpUncheckedRamp[len(pal.UpUncheckedRamp)-1] {
		t.Errorf("bucket 40: FG=%+v, want the last ramp entry", got.FG)
	}
}

func TestHeatmapPaletteANoRedDead(t *testing.T) {
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.colorDepth = tui.DepthTrue
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellDead, bucket: 0},
		{index: 2, state: ProxyCellDead, bucket: 0},
		{index: 3, state: ProxyCellUp, bucket: 0},
		{index: 4, state: ProxyCellUp, bucket: 0},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		3: {Index: 3, UDP: "ok"},
		4: {Index: 4, UDP: "no_relay"},
	}
	b := tui.New(60, 12)
	m.drawProxyGrid(b)

	sawDead := false
	for y := 0; y < b.Height()-1; y++ {
		for x := 0; x < b.Width(); x++ {
			c := b.Cell(x, y)
			for _, col := range []tui.Color{c.Style.FG, c.Style.BG} {
				if col == tui.Xterm(196) || col == tui.Ansi(1) || col == tui.Ansi(9) {
					t.Fatalf("grid painted legacy red %+v at (%d,%d)", col, x, y)
				}
				if col == pal.Dead {
					sawDead = true
				}
			}
		}
	}
	if !sawDead {
		t.Errorf("grid did not paint any cell with the palette A dead color %+v", pal.Dead)
	}
}

func TestHeatmapPaletteAPreservesMonoASCIIAndColorblind(t *testing.T) {
	mono := newTestModel(tui.MonoTheme(), topProviders(1), &fakeClock{t: topBase})
	mono.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellUp, bucket: 0},
		{index: 2, state: ProxyCellDead, bucket: 0},
	}
	mono.proxyDetail = map[int]ProxyCellDetail{1: {Index: 1, UDP: "ok"}}
	if mono.usesPaletteA() {
		t.Fatal("mono must not use palette A")
	}
	for _, c := range mono.proxyCells {
		st := mono.proxyCellStyleFor(c, c.bucket)
		if st.FG.Kind != tui.ColorDefault || st.BG.Kind != tui.ColorDefault {
			t.Errorf("mono cell %+v got color %+v", c, st)
		}
	}

	cb, ok := tui.ThemeByName("colorblind")
	if !ok {
		t.Fatal("no colorblind theme")
	}
	cbm := newTestModel(cb, topProviders(1), &fakeClock{t: topBase})
	cbm.proxyDetail = map[int]ProxyCellDetail{1: {Index: 1, UDP: "ok"}}
	if cbm.usesPaletteA() {
		t.Fatal("colorblind must keep its own hues")
	}
	if got := cbm.proxyCellStyleFor(proxyCell{index: 1, state: ProxyCellUp}, 0); got.FG != cbm.theme.OK.FG {
		t.Errorf("colorblind up FG=%+v, want theme OK %+v", got.FG, cbm.theme.OK.FG)
	}
	if got := cbm.proxyCellStyleFor(proxyCell{index: 2, state: ProxyCellDead}, 0); got.FG != cbm.theme.Bad.FG {
		t.Errorf("colorblind dead FG=%+v, want theme Bad %+v", got.FG, cbm.theme.Bad.FG)
	}
}

func TestHeatmapIPv6LayerCellColorsPerStateAndDepth(t *testing.T) {
	for _, themeName := range []string{"default", "neon"} {
		for _, depth := range []tui.Depth{tui.DepthTrue, tui.Depth256, tui.Depth16} {
			t.Run(themeName, func(t *testing.T) {
				var th tui.Theme
				if themeName == "neon" {
					th = tui.NeonThemeDepth(depth)
				} else {
					th = tui.DefaultTheme()
				}
				m := newTestModel(th, topProviders(1), &fakeClock{t: topBase})
				m.colorDepth = depth
				m.proxyHeatmapIPv6 = true
				m.proxyDetail = map[int]ProxyCellDetail{
					1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
					2: {Index: 2, IPv6: "yes", IPv6UDP: ""},
					3: {Index: 3, IPv6: "yes", IPv6UDP: "unknown"},
					4: {Index: 4, IPv6: "yes", IPv6UDP: "no"},
					5: {Index: 5, IPv6: "yes", IPv6UDP: "mismatch"},
					6: {Index: 6, IPv6: "no"},
					7: {Index: 7, IPv6: "unknown"},
					8: {Index: 8, IPv6: "yes", IPv6UDP: "yes"},
				}
				pal := tui.HeatmapPaletteDepth(depth)
				cases := []struct {
					name string
					cell proxyCell
					want tui.Color
				}{
					{"ipv6_yes_udp_ok", proxyCell{index: 1, state: ProxyCellUp}, pal.IPv6YesUDPOK},
					{"ipv6_yes_udp_unchecked", proxyCell{index: 2, state: ProxyCellUp}, pal.IPv6YesUnchecked},
					{"ipv6_yes_udp_unknown", proxyCell{index: 3, state: ProxyCellUp}, pal.IPv6YesUnchecked},
					{"ipv6_yes_no_udp_lime", proxyCell{index: 4, state: ProxyCellUp}, pal.IPv6YesNoUDP},
					{"ipv6_yes_mismatch_lime", proxyCell{index: 5, state: ProxyCellUp}, pal.IPv6YesNoUDP},
					{"ipv6_no", proxyCell{index: 6, state: ProxyCellUp}, pal.IPv6No},
					{"ipv6_unknown", proxyCell{index: 7, state: ProxyCellUp}, pal.IPv6Unknown},
					{"ipv6_not_probed", proxyCell{index: 99, state: ProxyCellUp}, pal.IPv6Unknown},
					{"dead_keeps_dead_color", proxyCell{index: 8, state: ProxyCellDead}, pal.Dead},
				}
				for _, tc := range cases {
					got := m.proxyCellStyleFor(tc.cell, 0)
					if got.FG != tc.want {
						t.Errorf("depth=%d %s: FG=%+v, want %+v", depth, tc.name, got.FG, tc.want)
					}
				}
			})
		}
	}
}

func TestHeatmapIPv6LayerNoColorThemeUsesSymbols(t *testing.T) {
	m := newTestModel(tui.MonoTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapIPv6 = true
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellUp},
		{index: 2, state: ProxyCellUp},
		{index: 3, state: ProxyCellDead},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
		2: {Index: 2, IPv6: "no"},
	}
	b := tui.New(30, 6)
	m.drawProxyGrid(b)
	text := b.String()
	for _, want := range []string{"6", ".", "x"} {
		if !strings.Contains(text, want) {
			t.Fatalf("mono IPv6 layer missing symbol %q:\n%s", want, text)
		}
	}
}

func TestHeatmapIPv6LayerYesNoUDPGetsLimeCellInGrid(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.colorDepth = tui.DepthTrue
	m.proxyHeatmapIPv6 = true
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellUp, bucket: 2},
		{index: 2, state: ProxyCellUp, bucket: 2},
		{index: 3, state: ProxyCellDead, bucket: 0},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "no"},
		2: {Index: 2, IPv6: "yes", IPv6UDP: "yes"},
		3: {Index: 3, IPv6: "yes", IPv6UDP: "yes"},
	}
	b := tui.New(40, 6)
	m.drawProxyGrid(b)

	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	layout := newProxyGridLayout(len(m.proxyCells), 40, 5)
	x1, y1, _ := layout.cellFor(0)
	x2, y2, _ := layout.cellFor(1)
	x3, y3, _ := layout.cellFor(2)
	if got := b.Cell(x1, y1).Style.FG; got != pal.IPv6YesNoUDP {
		t.Fatalf("proxy 1 (IPv6 yes, no UDP) FG = %+v, want lime %+v", got, pal.IPv6YesNoUDP)
	}
	if got := b.Cell(x2, y2).Style.FG; got != pal.IPv6YesUDPOK {
		t.Fatalf("proxy 2 (IPv6 yes, UDP ok) FG = %+v, want blue %+v", got, pal.IPv6YesUDPOK)
	}
	if got := b.Cell(x3, y3).Style.FG; got != pal.Dead {
		t.Fatalf("proxy 3 (dead) FG = %+v, want dead %+v", got, pal.Dead)
	}
}

func TestHeatmapIPv6LayerLegendSwitchesAndMatchesColors(t *testing.T) {
	// Counts are tallied from the cells and the detail map, which is the only
	// source this provider has, so the fixture builds a pool whose mix is known.
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.colorDepth = tui.DepthTrue
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellUp},
		{index: 2, state: ProxyCellUp},
		{index: 3, state: ProxyCellUp},
		{index: 4, state: ProxyCellUp},
		{index: 5, state: ProxyCellUp},
		{index: 6, state: ProxyCellUp},
		{index: 7, state: ProxyCellDegraded},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
		2: {Index: 2, IPv6: "yes", IPv6UDP: "yes"},
		3: {Index: 3, IPv6: "yes", IPv6UDP: "no"},
		4: {Index: 4, IPv6: "yes"},
		5: {Index: 5, IPv6: "no"},
		7: {Index: 7, IPv6: "no"},
	}

	// Health layer legend.
	bHealth := tui.New(88, 9)
	m.drawProxyGrid(bHealth)
	healthRow := strings.Split(bHealth.String(), "\n")[8]
	if !strings.Contains(healthRow, "up") || !strings.Contains(healthRow, "dead") {
		t.Fatalf("health legend missing health states: %q", healthRow)
	}

	m.proxyHeatmapIPv6 = true
	bV6 := tui.New(88, 9)
	m.drawProxyGrid(bV6)
	v6Row := strings.Split(bV6.String(), "\n")[8]
	for _, want := range []string{"IPv6", "4 yes", "2 no", "0 unknown", "1 not probed", "2 ok", "1 unch", "1 no"} {
		if !strings.Contains(v6Row, want) {
			t.Fatalf("IPv6 legend missing %q: %q", want, v6Row)
		}
	}

	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	sawYesBlue, sawLime := false, false
	for x := 0; x < bV6.Width(); x++ {
		switch bV6.Cell(x, 8).Style.FG {
		case pal.IPv6YesUDPOK:
			sawYesBlue = true
		case pal.IPv6YesNoUDP:
			sawLime = true
		}
	}
	if !sawYesBlue || !sawLime {
		t.Fatalf("IPv6 legend missing matching colors: yesBlue=%v lime=%v row=%q", sawYesBlue, sawLime, v6Row)
	}
}

// The IPv6 UDP footer and legend must account for every IPv6 yes proxy as ok,
// unchecked or no UDP. A never-tried UDP result (empty IPv6UDP) is unchecked
// alongside explicit unknown results.
func TestHeatmapIPv6UDPUncheckedIncludesNeverTried(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.colorDepth = tui.DepthTrue
	m.proxyCells = []proxyCell{
		{index: 0, state: ProxyCellUp, bucket: 1},
		{index: 1, state: ProxyCellUp, bucket: 1},
		{index: 2, state: ProxyCellUp, bucket: 1},
		{index: 3, state: ProxyCellUp, bucket: 1},
		{index: 4, state: ProxyCellUp, bucket: 1},
		{index: 5, state: ProxyCellUp, bucket: 1},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		0: {Index: 0, State: ProxyCellUp, UDP: "direct"},
		1: {Index: 1, State: ProxyCellUp, IPv6: "yes", IPv6UDP: "yes"},
		2: {Index: 2, State: ProxyCellUp, IPv6: "yes", IPv6UDP: "unknown"},
		3: {Index: 3, State: ProxyCellUp, IPv6: "yes", IPv6UDP: ""},
		4: {Index: 4, State: ProxyCellUp, IPv6: "yes", IPv6UDP: "no"},
		5: {Index: 5, State: ProxyCellUp, IPv6: "no"},
	}
	fb := tui.New(120, 2)
	m.drawIPv6LayerFooter(fb, 0)
	footer := fb.String()
	for _, want := range []string{"1 ok  2 unchecked  1 no UDP"} {
		if !strings.Contains(footer, want) {
			t.Errorf("IPv6 footer missing %q:\n%s", want, footer)
		}
	}
	lb := tui.New(88, 2)
	m.drawProxyIPv6Legend(lb, 0)
	legend := lb.String()
	for _, want := range []string{"4 yes", "(udp: 1 ok, 2 unch, 1 no)"} {
		if !strings.Contains(legend, want) {
			t.Errorf("IPv6 legend missing %q:\n%s", want, legend)
		}
	}
}

func TestHeatmapIPv6LayerHitTestingMatchesHealthLayer(t *testing.T) {
	m := heatDetailModel(t, tui.DefaultTheme(), 900)
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, Addr: "198.51.100.1:1080", UDP: "ok", IPv6: "yes", IPv6UDP: "no"},
	}
	bHealth := tui.New(120, 40)
	m.drawProxyGrid(bHealth)
	healthW, healthH := m.proxyGridW, m.proxyGridH
	layout := newProxyGridLayout(len(m.proxyCells), healthW, healthH)
	cx, cy, _ := layout.cellFor(1)
	healthHit := m.proxyCellAt(cx, cy)
	if len(healthHit) == 0 {
		t.Fatalf("hit test found no proxy at the cell for index 1 (%d,%d)", cx, cy)
	}

	m.proxyHeatmapIPv6 = true
	bV6 := tui.New(120, 40)
	m.drawProxyGrid(bV6)
	if m.proxyGridW != healthW || m.proxyGridH != healthH {
		t.Fatalf("grid size changed on layer toggle: health=%dx%d ipv6=%dx%d", healthW, healthH, m.proxyGridW, m.proxyGridH)
	}
	v6Hit := m.proxyCellAt(cx, cy)
	if len(v6Hit) == 0 || len(v6Hit) != len(healthHit) || v6Hit[0] != healthHit[0] {
		t.Fatalf("hit test differed between layers: health=%v ipv6=%v", healthHit, v6Hit)
	}
}

func TestHeatmapIPv6LayerPopupShowsUDPAndIPv6(t *testing.T) {
	m := heatDetailModel(t, tui.DefaultTheme(), 40)
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, Addr: "198.51.100.1:1080", UDP: "ok", TCPExit: "203.0.113.7", IPv6: "yes", IPv6UDP: "no"},
		2: {Index: 2, Addr: "198.51.100.2:1080", UDP: "unchecked"},
	}
	info := strings.Join(m.proxyCellInfo(1), "\n")
	for _, want := range []string{"udp ok", "TCP exit (IPv4) 203.0.113.7", "IPv6 yes"} {
		if !strings.Contains(info, want) {
			t.Errorf("popup for a checked proxy missing %q:\n%s", want, info)
		}
	}
	unchecked := strings.Join(m.proxyCellInfo(2), "\n")
	if !strings.Contains(unchecked, "udp unchecked") {
		t.Errorf("popup for an unchecked proxy missing the udp row:\n%s", unchecked)
	}
	if !strings.Contains(unchecked, "IPv6 unknown") {
		t.Errorf("popup for an unprobed proxy should read IPv6 unknown:\n%s", unchecked)
	}
}

func TestHeatmapIPv6LayerDoesNotInventUDPFromTheIPv4Relay(t *testing.T) {
	// The provider's UDP relay check sends STUN to an IPv4 destination, so a
	// proxy that answers IPv6 TCP over a working relay still has no IPv6 UDP
	// measurement. The layer must not count it as IPv6 UDP OK.
	m := heatDetailModel(t, tui.DefaultTheme(), 1)
	m.colorDepth = tui.DepthTrue
	m.proxyHeatmapIPv6 = true
	m.proxyCells = []proxyCell{{index: 1, state: ProxyCellUp}}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, UDP: "ok", TCPExit: "203.0.113.7", UDPExit: "203.0.113.7", IPv6: "yes"},
	}

	if got := m.proxyIPv6ClassFor(m.proxyCells[0]); got != proxyIPv6ClassYesUnchecked {
		t.Fatalf("class = %d, want yes with UDP unchecked", got)
	}
	yes, _, _, _, udpYes, udpNo, udpUnknown := m.proxyIPv6Counts()
	if yes != 1 || udpYes != 0 || udpNo != 0 || udpUnknown != 1 {
		t.Fatalf("counts yes=%d udpYes=%d udpNo=%d udpUnknown=%d, want 1/0/0/1", yes, udpYes, udpNo, udpUnknown)
	}

	legend := tui.New(100, 1)
	m.drawProxyIPv6Legend(legend, 0)
	if text := legend.String(); strings.Contains(text, "(udp:") || !strings.Contains(text, "1 yes") {
		t.Fatalf("legend with no IPv6 UDP measurement = %q, want the yes count and no UDP split", text)
	}

	footer := tui.New(100, 2)
	m.drawIPv6LayerFooter(footer, 0)
	text := footer.String()
	if !strings.Contains(text, "IPv6 UDP: not probed") {
		t.Fatalf("footer = %q, want IPv6 UDP not probed", text)
	}
	if strings.Contains(text, " ok") || strings.Contains(text, "0% of IPv6 yes") {
		t.Fatalf("footer claims an IPv6 UDP result with no measurement: %q", text)
	}
}

func TestHeatmapIPv6LayerCountsAMeasuredUDPVerdict(t *testing.T) {
	// A provider that does measure IPv6 UDP still drives the split.
	m := heatDetailModel(t, tui.DefaultTheme(), 2)
	m.colorDepth = tui.DepthTrue
	m.proxyHeatmapIPv6 = true
	m.proxyCells = []proxyCell{{index: 1, state: ProxyCellUp}, {index: 2, state: ProxyCellUp}}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
		2: {Index: 2, IPv6: "yes"},
	}
	yes, _, _, _, udpYes, udpNo, udpUnknown := m.proxyIPv6Counts()
	if yes != 2 || udpYes != 1 || udpNo != 0 || udpUnknown != 1 {
		t.Fatalf("counts yes=%d udpYes=%d udpNo=%d udpUnknown=%d, want 2/1/0/1", yes, udpYes, udpNo, udpUnknown)
	}
	legend := tui.New(100, 1)
	m.drawProxyIPv6Legend(legend, 0)
	if text := legend.String(); !strings.Contains(text, "1 ok") || !strings.Contains(text, "1 unch") {
		t.Fatalf("legend with a measurement = %q, want 1 ok and 1 unch", text)
	}
}

func TestHeatmapIPv6LayerFooterFillsTwoRowsOnTallPanel(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 40)
	m.colorDepth = tui.DepthTrue
	m.proxyHeatmapIPv6 = true
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellUp},
		{index: 2, state: ProxyCellUp},
		{index: 3, state: ProxyCellDead},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
		2: {Index: 2, IPv6: "yes"},
	}
	b := tui.New(70, minProxyIPv6FooterRows)
	m.drawProxies(b)
	text := b.String()
	for _, want := range []string{"IPv6 UDP:", "1 ok", "1 unchecked", "0 no UDP", "h health"} {
		if !strings.Contains(text, want) {
			t.Fatalf("IPv6 footer missing %q:\n%s", want, text)
		}
	}
}

func TestHeatmapHelpMentionsKeyHAndPalette(t *testing.T) {
	joined := strings.Join(helpLines, "\n")
	for _, want := range []string{
		"h                toggle Proxies heatmap between health and IPv6",
		"IPv6 layer (h):",
		"UDP ok bright",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("helpLines missing %q", want)
		}
	}
}

func TestHeatmapIPv6LayerTitleNamesTheLayer(t *testing.T) {
	m := heatDetailModel(t, tui.DefaultTheme(), 20)
	b := tui.New(120, 40)
	m.render(b)
	if !strings.Contains(b.String(), "Proxies") {
		t.Fatal("the frame does not draw the Proxies panel")
	}
	m.proxyHeatmapIPv6 = true
	bV6 := tui.New(120, 40)
	m.render(bV6)
	if !strings.Contains(bV6.String(), "Proxies [IPv6]") {
		t.Fatalf("IPv6 layer does not name itself in the panel title:\n%s", bV6.String())
	}
}

func TestHeatmapIPv6ASCIIGlyphs(t *testing.T) {
	cases := map[proxyIPv6Class]rune{
		proxyIPv6ClassYesUDPOK:     '6',
		proxyIPv6ClassYesUnchecked: 'v',
		proxyIPv6ClassYesNoUDP:     '!',
		proxyIPv6ClassNo:           '.',
		proxyIPv6ClassUnknown:      '?',
		proxyIPv6ClassDead:         'x',
	}
	for cls, want := range cases {
		if got := proxyIPv6ASCII(cls); got != want {
			t.Errorf("class %d glyph = %q, want %q", cls, got, want)
		}
	}
}

func TestFitPopupLinesKeepsTitleAndExits(t *testing.T) {
	lines := []string{"proxy[1] 198.51.100.1:1080 up", "state up", "udp ok", "clients 2", "bytes in interval 10", "age 5s", "TCP exit (IPv4) 203.0.113.7", "IPv6 yes"}
	got := fitPopupLines(lines, 4, 2)
	if len(got) != 4 {
		t.Fatalf("fitPopupLines kept %d lines, want 4: %v", len(got), got)
	}
	if got[0] != lines[0] || got[len(got)-1] != lines[len(lines)-1] {
		t.Fatalf("fitPopupLines lost the title or the last exit: %v", got)
	}
	// Fewer rows than exits keeps the last exits, never more rows than asked.
	short := fitPopupLines(lines, 1, 2)
	if len(short) != 1 || short[0] != lines[len(lines)-1] {
		t.Fatalf("fitPopupLines with one row = %v, want only the last exit", short)
	}
}

func TestProxyPopupKeepsBothExitLinesOnThreeRowInner(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyPopup = true
	m.proxyPopupX, m.proxyPopupY = 0, 0
	m.proxyPopupIndices = []int{1}
	m.proxyPopupRect = tui.Rect{X: 0, Y: 0, W: 60, H: 5} // frame leaves 3 inner rows
	m.proxyCells = []proxyCell{{index: 1, state: ProxyCellUp}}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {
			Index: 1, Addr: "198.51.100.1:1080", UDP: "ok", IPv6: "yes", IPv6UDP: "yes",
			TCPExit: "2001:db8::1", UDPExit: "2001:db8::2",
		},
	}
	b := tui.New(60, 5)
	m.drawProxyPopup(b)
	out := b.String()
	for _, want := range []string{"TCP exit (IPv6) 2001:db8::1", "UDP exit (IPv6) 2001:db8::2"} {
		if !strings.Contains(out, want) {
			t.Fatalf("three-row popup lost %q:\n%s", want, out)
		}
	}
}

func TestHeatmapIPv6AuroraMonoUsesIPv6Symbols(t *testing.T) {
	m := newTestModel(tui.MonoTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapStyle = heatmapAurora
	m.proxyHeatmapIPv6 = true
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellUp, bucket: 3},
		{index: 2, state: ProxyCellUp, bucket: 3},
		{index: 3, state: ProxyCellDead, bucket: 3},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
		2: {Index: 2, IPv6: "no"},
		3: {Index: 3, IPv6: "yes", IPv6UDP: "yes"},
	}
	b := tui.New(24, 6)
	m.drawProxyAurora(b)
	var body strings.Builder
	for y := 0; y < b.Height()-1; y++ {
		for x := 0; x < b.Width(); x++ {
			body.WriteRune(b.Cell(x, y).Rune)
		}
	}
	got := body.String()
	for _, want := range []rune{'6', '.', 'x'} {
		if !strings.ContainsRune(got, want) {
			t.Fatalf("mono aurora IPv6 layer missing symbol %q in %q", want, got)
		}
	}
	for _, bad := range []rune{':', '+', '#'} {
		if strings.ContainsRune(got, bad) {
			t.Fatalf("mono aurora IPv6 layer used ASCII intensity glyph %q in %q", bad, got)
		}
	}

	// Non-mono ASCII theme still renders ASCII intensity glyphs.
	asciiTheme := tui.DefaultTheme()
	asciiTheme.ASCII = true
	mASCII := newTestModel(asciiTheme, topProviders(1), &fakeClock{t: topBase})
	mASCII.proxyHeatmapStyle = heatmapAurora
	mASCII.proxyHeatmapIPv6 = true
	mASCII.proxyCells = m.proxyCells
	mASCII.proxyDetail = m.proxyDetail
	bASCII := tui.New(24, 6)
	mASCII.drawProxyAurora(bASCII)
	sawWave := false
	for y := 0; y < bASCII.Height()-1; y++ {
		for x := 0; x < bASCII.Width(); x++ {
			switch bASCII.Cell(x, y).Rune {
			case '.', ':', '+', '#':
				sawWave = true
			}
		}
	}
	if !sawWave {
		t.Fatalf("non-mono ASCII aurora IPv6 layer did not use wave intensity glyphs")
	}
}

func TestHeatmapIPv6DenseMonoGridUsesIPv6Symbols(t *testing.T) {
	m := newTestModel(tui.MonoTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapIPv6 = true
	m.proxyCells = make([]proxyCell, 200)
	m.proxyDetail = make(map[int]ProxyCellDetail, 200)
	for i := 0; i < 200; i++ {
		idx := i + 1
		switch {
		case i < 70:
			m.proxyCells[i] = proxyCell{index: idx, state: ProxyCellUp, bucket: 2}
			m.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "yes", IPv6UDP: "yes"}
		case i < 140:
			m.proxyCells[i] = proxyCell{index: idx, state: ProxyCellUp, bucket: 2}
			m.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "no"}
		default:
			m.proxyCells[i] = proxyCell{index: idx, state: ProxyCellDead, bucket: 0}
			m.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "yes", IPv6UDP: "yes"}
		}
	}
	b := tui.New(20, 6)
	m.drawProxyGrid(b)
	var grid strings.Builder
	for y := 0; y < b.Height()-1; y++ {
		for x := 0; x < b.Width(); x++ {
			grid.WriteRune(b.Cell(x, y).Rune)
		}
	}
	got := grid.String()
	for _, want := range []rune{'6', '.', 'x'} {
		if !strings.ContainsRune(got, want) {
			t.Fatalf("dense mono IPv6 grid missing symbol %q in %q", want, got)
		}
	}
	if strings.ContainsRune(got, '█') {
		t.Fatalf("dense mono IPv6 grid fell back to solid block in %q", got)
	}
}

func TestHeatmapIPv6LayerFetchStaysPendingDuringThrottle(t *testing.T) {
	m := heatDetailModel(t, tui.DefaultTheme(), 20)
	m.proxyDetailAt = topBase

	pressKey(m, 'h')
	if !m.proxyLayerFetch {
		t.Fatal("pressing h did not request a proxy detail fetch")
	}

	// At +2s, the 5s throttle blocks dispatch; the request must stay pending.
	if m.wantProxyDetail(topBase.Add(2 * time.Second)) {
		t.Fatal("wantProxyDetail dispatched before 5s throttle elapsed")
	}
	if !m.proxyLayerFetch {
		t.Fatal("proxyLayerFetch was cleared while throttle blocked dispatch")
	}

	// At +5s, the pending request dispatches and clears itself.
	if !m.wantProxyDetail(topBase.Add(5 * time.Second)) {
		t.Fatal("wantProxyDetail did not dispatch once 5s throttle elapsed")
	}
	if m.proxyLayerFetch {
		t.Fatal("proxyLayerFetch remained set after dispatch")
	}
}

func TestHeatmapIPv6TitleMatchesGridFallback(t *testing.T) {
	m := heatDetailModel(t, tui.DefaultTheme(), 100)
	pressKey(m, 'h')

	// When the Proxies box is too short for the grid (interior 4 rows), it falls
	// back to health bars, so the title must stay "Proxies".
	m.layout.Dividers = map[string]int{"left:proxies": 9, "left:events": 15}
	small := tui.New(80, 20)
	m.render(small)
	smallText := small.String()
	if !strings.Contains(smallText, "connected") {
		t.Fatalf("expected short Proxies box to fall back to health summary:\n%s", smallText)
	}
	if strings.Contains(smallText, "Proxies [IPv6]") {
		t.Fatalf("small frame showed IPv6 title despite health-bar fallback:\n%s", smallText)
	}
	if !strings.Contains(smallText, "Proxies") {
		t.Fatalf("small frame missing Proxies title:\n%s", smallText)
	}

	// At 120x40 with default dividers the grid renders, so the IPv6 title must appear.
	m.layout.Dividers = nil
	large := tui.New(120, 40)
	m.render(large)
	if !strings.Contains(large.String(), "Proxies [IPv6]") {
		t.Fatalf("large frame missing Proxies [IPv6] title when grid renders")
	}
}

func TestHeatmapIPv6ColorblindGridUsesIPv6Symbols(t *testing.T) {
	// The colorblind theme maps IPv6 no and unknown to the same dim style, so
	// the symbol branch is what keeps those states apart.
	cb, ok := tui.ThemeByName("colorblind")
	if !ok {
		t.Fatal("no colorblind theme")
	}

	// Sparse grid: the two states must be told apart by glyph, not both drawn
	// as one dim dot.
	mSparse := newTestModel(cb, topProviders(1), &fakeClock{t: topBase})
	mSparse.proxyHeatmapIPv6 = true
	mSparse.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellUp, bucket: 2},
		{index: 2, state: ProxyCellUp, bucket: 2},
		{index: 3, state: ProxyCellUp, bucket: 2},
		{index: 4, state: ProxyCellDead, bucket: 0},
	}
	mSparse.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
		2: {Index: 2, IPv6: "no"},
		3: {Index: 3, IPv6: "unknown"},
		4: {Index: 4, IPv6: "yes", IPv6UDP: "yes"},
	}
	bSparse := tui.New(20, 6)
	mSparse.drawProxyGrid(bSparse)
	gotSparse := proxyGridRunes(bSparse)
	for _, want := range []rune{'6', '.', '?', 'x'} {
		if !strings.ContainsRune(gotSparse, want) {
			t.Fatalf("sparse colorblind IPv6 grid missing symbol %q in %q", want, gotSparse)
		}
	}
	if strings.ContainsRune(gotSparse, '∙') {
		t.Fatalf("sparse colorblind IPv6 grid used ambiguous dot in %q", gotSparse)
	}

	// Dense grid: symbols, never the solid or half blocks that separate states
	// by color alone.
	mDense := newTestModel(cb, topProviders(1), &fakeClock{t: topBase})
	mDense.proxyHeatmapIPv6 = true
	mDense.proxyCells = make([]proxyCell, 200)
	mDense.proxyDetail = make(map[int]ProxyCellDetail, 200)
	for i := 0; i < 200; i++ {
		idx := i + 1
		switch {
		case i < 50:
			mDense.proxyCells[i] = proxyCell{index: idx, state: ProxyCellUp, bucket: 2}
			mDense.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "yes", IPv6UDP: "yes"}
		case i < 100:
			mDense.proxyCells[i] = proxyCell{index: idx, state: ProxyCellUp, bucket: 2}
			mDense.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "no"}
		case i < 150:
			mDense.proxyCells[i] = proxyCell{index: idx, state: ProxyCellUp, bucket: 2}
			mDense.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "unknown"}
		default:
			mDense.proxyCells[i] = proxyCell{index: idx, state: ProxyCellDead, bucket: 0}
			mDense.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "yes", IPv6UDP: "yes"}
		}
	}
	bDense := tui.New(20, 6)
	mDense.drawProxyGrid(bDense)
	gotDense := proxyGridRunes(bDense)
	for _, want := range []rune{'6', '.', '?', 'x'} {
		if !strings.ContainsRune(gotDense, want) {
			t.Fatalf("dense colorblind IPv6 grid missing symbol %q in %q", want, gotDense)
		}
	}
	for _, bad := range []rune{'█', '▀', '▄'} {
		if strings.ContainsRune(gotDense, bad) {
			t.Fatalf("dense colorblind IPv6 grid used block glyph %q in %q", bad, gotDense)
		}
	}
}

// proxyGridRunes reads the drawn grid area of a buffer, excluding the legend
// row the layout keeps at the bottom.
func proxyGridRunes(b *tui.Buffer) string {
	var out strings.Builder
	for y := 0; y < b.Height()-1; y++ {
		for x := 0; x < b.Width(); x++ {
			out.WriteRune(b.Cell(x, y).Rune)
		}
	}
	return out.String()
}
