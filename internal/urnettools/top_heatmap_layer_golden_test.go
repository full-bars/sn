package urnettools

import (
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

// heatLayerGoldenModel is a pool with a known mix of UDP and IPv6 states, so
// the two layer goldens differ in exactly the ways the layers differ.
func heatLayerGoldenModel(t *testing.T) *topModel {
	t.Helper()
	m := topHeatGridModel(t, tui.DefaultTheme(), 900)
	m.colorDepth = tui.DepthTrue
	m.proxyDetail = make(map[int]ProxyCellDetail, len(m.proxyCells))
	for _, c := range m.proxyCells {
		if c.index == 0 {
			continue
		}
		d := ProxyCellDetail{Index: c.index, UDP: "unchecked"}
		switch c.index % 10 {
		case 0, 1, 2, 3, 4, 5:
			d.UDP = "ok"
		case 6:
			d.UDP = "no_relay"
		}
		switch c.index % 7 {
		case 0:
			d.IPv6, d.IPv6UDP = "yes", "yes"
		case 1:
			d.IPv6, d.IPv6UDP = "yes", "no"
		case 2:
			d.IPv6, d.IPv6UDP = "yes", "unknown"
		case 3, 4, 5:
			d.IPv6 = "no"
		}
		m.proxyDetail[c.index] = d
	}
	return m
}

func TestTopProxyGridLayersGolden120x40(t *testing.T) {
	mHealth := heatLayerGoldenModel(t)
	healthGot, _ := showOnSim(t, mHealth, 120, 40)
	assertGolden(t, "top_proxy_grid_health_120x40", healthGot)

	mIPv6 := heatLayerGoldenModel(t)
	pressKey(mIPv6, 'h')
	ipv6Got, _ := showOnSim(t, mIPv6, 120, 40)
	assertGolden(t, "top_proxy_grid_ipv6_120x40", ipv6Got)
}
