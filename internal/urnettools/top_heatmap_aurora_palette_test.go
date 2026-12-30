package urnettools

import (
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

// TestHeatmapAuroraPromotedGroupWithoutUpProxyUsesUncheckedUDP covers the
// Aurora summary: a group that is promoted from Dead to Up carries no UDP
// evidence, so Palette A must not paint it with the UDP-ok ramp. A group that
// holds an Up proxy keeps the class that proxy produced.
func TestHeatmapAuroraPromotedGroupWithoutUpProxyUsesUncheckedUDP(t *testing.T) {
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	inRamp := func(ramp [8]tui.Color, col tui.Color) bool {
		for _, c := range ramp {
			if c == col {
				return true
			}
		}
		return false
	}

	// One Dead and one Parked proxy in a single group: a tile is dead only when
	// every member is dead, so it shows parked and no up color.
	mNoUp := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	mNoUp.colorDepth = tui.DepthTrue
	mNoUp.proxyHeatmapStyle = heatmapAurora
	mNoUp.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellDead, bucket: 0},
		{index: 2, state: ProxyCellParked, bucket: 0},
	}
	bNoUp := tui.New(6, 4)
	mNoUp.drawProxyAurora(bNoUp)
	for y := 0; y < bNoUp.Height()-1; y++ {
		for x := 0; x < bNoUp.Width(); x++ {
			fg := bNoUp.Cell(x, y).Style.FG
			if inRamp(pal.UpUDPOKRamp, fg) || inRamp(pal.UpUncheckedRamp, fg) {
				t.Fatalf("Dead+Parked group painted up color %+v at (%d,%d)", fg, x, y)
			}
			if want := mNoUp.proxyCellStyle(ProxyCellParked, 0).FG; fg != want {
				t.Fatalf("Dead+Parked group painted %+v at (%d,%d), want parked %+v", fg, x, y, want)
			}
		}
	}

	// One Dead and one Up proxy that reported UDP ok: the group keeps that
	// class when the Dead member is promoted.
	mWithUp := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	mWithUp.colorDepth = tui.DepthTrue
	mWithUp.proxyHeatmapStyle = heatmapAurora
	mWithUp.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellDead, bucket: 0},
		{index: 2, state: ProxyCellUp, bucket: 0},
	}
	mWithUp.proxyDetail = map[int]ProxyCellDetail{
		2: {Index: 2, UDP: "ok"},
	}
	bWithUp := tui.New(6, 4)
	mWithUp.drawProxyAurora(bWithUp)
	for y := 0; y < bWithUp.Height()-1; y++ {
		for x := 0; x < bWithUp.Width(); x++ {
			fg := bWithUp.Cell(x, y).Style.FG
			if !inRamp(pal.UpUDPOKRamp, fg) {
				t.Fatalf("promoted Dead+Up(ok) group painted %+v at (%d,%d), want UpUDPOKRamp", fg, x, y)
			}
		}
	}
}

func TestHeatmapAuroraMonoUsesHealthSymbols(t *testing.T) {
	m := newTestModel(tui.MonoTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapStyle = heatmapAurora
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellDead, bucket: 4},
		{index: 2, state: ProxyCellUp, bucket: 4},
	}
	b := tui.New(8, 3)
	m.drawProxyAurora(b)
	if dead, up := b.Cell(0, 0).Rune, b.Cell(4, 0).Rune; dead == up {
		t.Fatalf("same-bucket dead and up cells render identically as %q", dead)
	}
}

func TestHeatmapAuroraMinorityDeadKeepsWorstSurvivorState(t *testing.T) {
	m := newTestModel(tui.MonoTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapStyle = heatmapAurora
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellDead},
		{index: 2, state: ProxyCellDegraded},
		{index: 3, state: ProxyCellDegraded},
	}
	b := tui.New(4, 3)
	m.drawProxyAurora(b)
	if got, want := b.Cell(0, 0).Rune, proxyCellASCII(ProxyCellDegraded); got != want {
		t.Fatalf("minority-dead Aurora glyph = %q, want degraded %q", got, want)
	}
}
