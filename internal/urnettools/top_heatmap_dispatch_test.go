package urnettools

import (
	"slices"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

func TestHeatmapTimelineDraws(t *testing.T) {
	for _, n := range []int{1, 3, 50, 1001, 4000, 20000} {
		m := topHeatGridModel(t, tui.DefaultTheme(), n)
		m.proxyHeatmapStyle = heatmapTimeline
		got, glow := tui.New(80, 20), tui.New(80, 20)
		m.drawProxyHeatmap(got)
		m.drawProxyGrid(glow)
		if got.String() == glow.String() {
			t.Fatalf("n=%d: Timeline must differ from Glow", n)
		}
	}
}

func TestNonGlowHeatmapCellsSupportProxyDetails(t *testing.T) {
	styles := []heatmapStyle{heatmapAurora, heatmapSonar, heatmapLocality, heatmapBlocks, heatmapTimeline}
	for _, style := range styles {
		t.Run(style.String(), func(t *testing.T) {
			m := topHeatGridModel(t, tui.DefaultTheme(), 12)
			m.proxyHeatmapStyle = style
			m.proxyPopupRect = tui.Rect{X: 0, Y: 0, W: 80, H: 20}
			m.drawProxyHeatmap(tui.New(80, 20))
			if len(m.proxyHeatmapHits) == 0 {
				t.Fatal("renderer did not provide hit-test cells")
			}
			var point proxyHeatmapPoint
			var expected []int
			for p, indices := range m.proxyHeatmapHits {
				point, expected = p, indices
				break
			}
			if !slices.Equal(m.proxyCellAt(point.x, point.y), expected) {
				t.Fatalf("proxyCellAt(%d,%d) = %v, want %v", point.x, point.y, m.proxyCellAt(point.x, point.y), expected)
			}
			if !m.proxyPopupAt(point.x, point.y) || !slices.Equal(m.proxyPopupIndices, expected) {
				t.Fatalf("popup indices = %v, want %v", m.proxyPopupIndices, expected)
			}
		})
	}
}

func TestHeatmapLocalityAggregatesCollidingCells(t *testing.T) {
	m := topHeatGridModel(t, tui.MonoTheme(), 2)
	m.proxyHeatmapStyle = heatmapLocality
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellDead, bucket: 1},
		{index: 2, state: ProxyCellUp, bucket: 1},
	}
	b := tui.New(1, 2)
	m.drawProxyHeatmap(b)
	got := m.proxyCellAt(0, 0)
	if !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("colliding proxies = %v, want [1 2]", got)
	}
	if gotStyle, wantStyle := b.Cell(0, 0).Style, m.proxyCellStyle(ProxyCellDead, 1); gotStyle != wantStyle {
		t.Fatalf("collision style = %+v, want worst-state style %+v", gotStyle, wantStyle)
	}
}

func TestHeatmapBlocksPartitionsEveryProxyAcrossTiles(t *testing.T) {
	m := topHeatGridModel(t, tui.MonoTheme(), 80)
	m.proxyHeatmapStyle = heatmapBlocks
	m.proxyCells[0].state = ProxyCellDead
	b := tui.New(32, 8)
	m.drawProxyHeatmap(b)

	seen := make(map[int]bool, len(m.proxyCells))
	deadPointFound := false
	for point, indices := range m.proxyHeatmapHits {
		for _, index := range indices {
			seen[index] = true
			if index == 0 && b.Cell(point.x, point.y).Rune == proxyCellASCII(ProxyCellDead) {
				deadPointFound = true
			}
		}
	}
	if len(seen) != len(m.proxyCells) {
		t.Fatalf("Blocks rendered %d of %d proxies", len(seen), len(m.proxyCells))
	}
	if !deadPointFound {
		t.Fatal("Blocks did not preserve or expose the dead proxy in its aggregate tile")
	}
}

func TestNonGlowGroupedPopupListsWorstFirst(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 4)
	m.proxyHeatmapStyle = heatmapAurora
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellUp},
		{index: 2, state: ProxyCellUp},
		{index: 3, state: ProxyCellUp},
		{index: 4, state: ProxyCellDead},
	}
	m.drawProxyHeatmap(tui.New(4, 3))
	got := m.proxyCellAt(0, 0)
	want := []int{4, 1, 2, 3}
	if !slices.Equal(got, want) {
		t.Fatalf("grouped popup order = %v, want worst first %v", got, want)
	}
}

func TestNonGlowGroupedPopupListsWorstFirstInIPv6Layer(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 4)
	m.proxyHeatmapStyle = heatmapAurora
	m.proxyHeatmapIPv6 = true
	m.proxyHeatmapHits = map[proxyHeatmapPoint][]int{{x: 0, y: 0}: {1, 2, 3, 4}}
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellUp},
		{index: 2, state: ProxyCellUp},
		{index: 3, state: ProxyCellDead},
		{index: 4, state: ProxyCellDegraded},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
		2: {Index: 2, IPv6: "no"},
		3: {Index: 3, IPv6: "yes", IPv6UDP: "yes"},
		4: {Index: 4, IPv6: "no"},
	}

	got := m.proxyCellAt(0, 0)
	want := []int{1, 4, 2, 3}
	if !slices.Equal(got, want) {
		t.Fatalf("IPv6 grouped popup order = %v, want IPv6 class first with health severity as tie-breaker %v", got, want)
	}
}

// Two proxies can land on one radar cell. The dot must show the worst state
// under it and the popup must still reach every proxy there.
func TestSonarCollisionKeepsWorstStateVisible(t *testing.T) {
	m := topHeatGridModel(t, tui.MonoTheme(), 400)
	m.proxyHeatmapStyle = heatmapSonar
	b := tui.New(100, 30)
	m.drawProxyHeatmap(b)

	var point proxyHeatmapPoint
	var indices []int
	for p, idx := range m.proxyHeatmapHits {
		if len(idx) > 1 {
			point, indices = p, idx
			break
		}
	}
	if len(indices) < 2 {
		t.Fatal("a 400-proxy radar frame put every proxy on its own cell")
	}
	worst := ProxyCellUp
	for _, index := range indices {
		if s := m.proxyCells[index].state; proxyCellSeverity(s) > proxyCellSeverity(worst) {
			worst = s
		}
	}
	if got, want := b.Cell(point.x, point.y).Rune, proxyCellASCII(worst); got != want {
		t.Fatalf("colliding Sonar glyph = %q, want the worst state %q", got, want)
	}
	if got := m.proxyCellAt(point.x, point.y); len(got) != len(indices) {
		t.Fatalf("colliding Sonar hit = %v, want %v", got, indices)
	}
}

// A panel too small for the radar draws the grid instead of a blank cell.
func TestSonarTinyPanelDrawsGrid(t *testing.T) {
	m := topHeatGridModel(t, tui.MonoTheme(), 2)
	m.proxyHeatmapStyle = heatmapSonar
	got, glow := tui.New(1, 2), tui.New(1, 2)
	m.drawProxyHeatmap(got)
	m.drawProxyGrid(glow)
	if got.String() != glow.String() {
		t.Fatalf("tiny Sonar panel = %q, want the grid %q", got.String(), glow.String())
	}
	if m.sonarVisible {
		t.Fatal("a tiny panel asked the run loop for the motion tick")
	}
}

func TestASCIINonGlowStylesKeepNonUpStateSymbols(t *testing.T) {
	styles := []heatmapStyle{heatmapAurora, heatmapSonar, heatmapLocality, heatmapBlocks, heatmapTimeline}
	for _, style := range styles {
		t.Run(style.String(), func(t *testing.T) {
			theme := tui.DefaultTheme()
			theme.ASCII = true
			m := topHeatGridModel(t, theme, 1)
			m.proxyHeatmapStyle = style
			m.proxyCells = []proxyCell{{index: 1, state: ProxyCellDead, bucket: 7}}
			b := tui.New(80, 20)
			m.drawProxyHeatmap(b)
			for point := range m.proxyHeatmapHits {
				if got := b.Cell(point.x, point.y).Rune; got != proxyCellASCII(ProxyCellDead) {
					t.Fatalf("ASCII dead glyph = %q at (%d,%d), want %q", got, point.x, point.y, proxyCellASCII(ProxyCellDead))
				}
				return
			}
			t.Fatal("renderer did not report its proxy cell")
		})
	}
}

func TestHeatmapBlocksDraws(t *testing.T) {
	for _, n := range []int{1, 3, 50, 1001, 4000, 20000} {
		m := topHeatGridModel(t, tui.DefaultTheme(), n)
		m.proxyHeatmapStyle = heatmapBlocks
		got, glow := tui.New(80, 20), tui.New(80, 20)
		m.drawProxyHeatmap(got)
		m.drawProxyGrid(glow)
		if got.String() == glow.String() {
			t.Fatalf("n=%d: Blocks must differ from Glow", n)
		}
	}
}

func TestHeatmapLocalityDraws(t *testing.T) {
	for _, n := range []int{1, 3, 50, 1001, 4000, 20000} {
		m := topHeatGridModel(t, tui.DefaultTheme(), n)
		m.proxyHeatmapStyle = heatmapLocality
		got, glow := tui.New(80, 20), tui.New(80, 20)
		m.drawProxyHeatmap(got)
		m.drawProxyGrid(glow)
		if got.String() == glow.String() {
			t.Fatalf("n=%d: Locality must differ from Glow", n)
		}
	}
}

func TestHeatmapSonarDraws(t *testing.T) {
	for _, n := range []int{1, 3, 50, 1001, 4000, 20000} {
		m := topHeatGridModel(t, tui.DefaultTheme(), n)
		m.proxyHeatmapStyle = heatmapSonar
		got, glow := tui.New(80, 20), tui.New(80, 20)
		m.drawProxyHeatmap(got)
		m.drawProxyGrid(glow)
		if got.String() == glow.String() {
			t.Fatalf("n=%d: Sonar must differ from Glow", n)
		}
	}
}

func TestHeatmapAuroraDraws(t *testing.T) {
	for _, n := range []int{1, 3, 50, 1001, 4000, 20000} {
		m := topHeatGridModel(t, tui.DefaultTheme(), n)
		m.proxyHeatmapStyle = heatmapAurora
		got, glow := tui.New(80, 20), tui.New(80, 20)
		m.drawProxyHeatmap(got)
		m.drawProxyGrid(glow)
		if got.String() == glow.String() {
			t.Fatalf("n=%d: Aurora must differ from Glow", n)
		}
	}
}

func TestHeatmapGlowMatchesGrid(t *testing.T) {
	for _, n := range []int{1, 3, 50, 1001, 4000, 20000} {
		m := topHeatGridModel(t, tui.DefaultTheme(), n)
		want, got := tui.New(80, 20), tui.New(80, 20)
		m.drawProxyGrid(want)
		m.drawProxyHeatmap(got)
		for y := 0; y < got.Height(); y++ {
			for x := 0; x < got.Width(); x++ {
				if got.Cell(x, y) != want.Cell(x, y) {
					t.Fatalf("n=%d at %d,%d: got %+v, want %+v", n, x, y, got.Cell(x, y), want.Cell(x, y))
				}
			}
		}
	}
}
