package urnettools

import (
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

func TestHeatmapPopupRefreshesWhenCellGroupChanges(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 2)
	p := proxyHeatmapPoint{x: 0, y: 0}
	m.proxyHeatmapHits = map[proxyHeatmapPoint][]int{p: {0}}
	if !m.proxyPopupAt(p.x, p.y) {
		t.Fatal("popup did not open for the first proxy")
	}
	m.proxyPopupFetch = false
	m.proxyHeatmapHits[p] = []int{0, 1}
	if !m.proxyPopupAt(p.x, p.y) {
		t.Fatal("popup closed after its cell group changed")
	}
	if !m.proxyPopupFetch {
		t.Fatal("popup did not request details after its proxy group changed")
	}
}

func TestHeatmapHitsClearWithProxyCells(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 2)
	m.proxyHeatmapHits = map[proxyHeatmapPoint][]int{{x: 0, y: 0}: {0}}
	m.applyProxyCells(m.gen, nil, nil)
	if m.proxyHeatmapHits != nil {
		t.Fatal("hit map survived a cleared proxy grid")
	}
	m.proxyHeatmapHits = map[proxyHeatmapPoint][]int{{x: 0, y: 0}: {0}}
	m.applyProxyCells(m.gen, []proxyCell{}, nil)
	if m.proxyHeatmapHits != nil {
		t.Fatal("hit map survived an empty proxy refresh")
	}
}

func TestHeatmapHitsClearWhenProviderChanges(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 2)
	m.providers = topProviders(2)
	m.proxyHeatmapHits = map[proxyHeatmapPoint][]int{{x: 0, y: 0}: {0}}
	m.selectProviderIndex(1)
	if m.proxyHeatmapHits != nil {
		t.Fatal("hit map survived a provider change")
	}
}
