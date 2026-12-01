package urnettools

import (
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

// A provider switch must drop the Timeline history. The old grid used to
// survive whenever the new provider had the same row count, so the new
// provider opened on the previous provider's columns.
func TestSelectProviderIndexClearsTimeline(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(2), clock)
	m.proxyHeatmapStyle = heatmapTimeline

	cells := make([]proxyCell, 8)
	for i := range cells {
		cells[i] = proxyCell{index: i, state: ProxyCellUp, bucket: 6}
	}
	m.proxyCells = cells
	b := tui.New(80, 20)
	m.drawProxyTimeline(b)
	if len(m.proxyTimeline) != 1 {
		t.Fatalf("first provider recorded %d samples, want 1", len(m.proxyTimeline))
	}

	if eff := m.selectProviderIndex(1); eff != topRefetch {
		t.Fatalf("provider switch -> %v", eff)
	}
	if len(m.proxyTimeline) != 0 || m.proxyTimelineGroups != 0 {
		t.Fatalf("switch kept %d samples at %d groups, want none",
			len(m.proxyTimeline), m.proxyTimelineGroups)
	}

	// The new provider reports the same row count, the case that used to keep
	// the old history: the drawn columns must be the new provider's alone.
	cells = make([]proxyCell, 8)
	for i := range cells {
		cells[i] = proxyCell{index: i, state: ProxyCellDead}
	}
	m.proxyCells = cells
	m.drawProxyTimeline(b)
	if len(m.proxyTimeline) != 1 {
		t.Fatalf("new provider has %d samples, want 1", len(m.proxyTimeline))
	}
	for g, c := range m.proxyTimeline[0].cells {
		if c.state != ProxyCellDead || c.bucket != 0 {
			t.Fatalf("row %d still shows the previous provider: %+v", g, c)
		}
	}

	// A switch back must not merge the two providers' histories either.
	m.proxyCells = make([]proxyCell, 8)
	m.drawProxyTimeline(b)
	if eff := m.selectProviderIndex(0); eff != topRefetch {
		t.Fatalf("switch back -> %v", eff)
	}
	if len(m.proxyTimeline) != 0 {
		t.Fatalf("switch back kept %d samples", len(m.proxyTimeline))
	}
}

func TestHeatmapTimelineResetsWhenProxyIndexSetChanges(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapStyle = heatmapTimeline
	m.proxyCells = []proxyCell{
		{index: 1, state: ProxyCellUp, bucket: 6},
		{index: 2, state: ProxyCellUp, bucket: 6},
		{index: 3, state: ProxyCellUp, bucket: 6},
		{index: 4, state: ProxyCellUp, bucket: 6},
	}
	b := tui.New(80, 20)
	m.drawProxyTimeline(b)
	if len(m.proxyTimeline) != 1 {
		t.Fatalf("initial sample count = %d, want 1", len(m.proxyTimeline))
	}

	// Keep the row count and time fixed while replacing every proxy index.
	m.proxyCells = []proxyCell{
		{index: 21, state: ProxyCellDead},
		{index: 22, state: ProxyCellDead},
		{index: 23, state: ProxyCellDead},
		{index: 24, state: ProxyCellDead},
	}
	m.drawProxyTimeline(b)
	if len(m.proxyTimeline) != 1 {
		t.Fatalf("changed index set kept %d samples, want a fresh sample", len(m.proxyTimeline))
	}
	for g, cell := range m.proxyTimeline[0].cells {
		if cell.state != ProxyCellDead {
			t.Fatalf("row %d kept old proxy history: %+v", g, cell)
		}
	}
}
