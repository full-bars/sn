package urnettools

import (
	"sort"

	"github.com/urfoundation/sn/internal/tui"
)

// heatmapHilbert maps an ordinal to a point in a square Hilbert curve.
func heatmapHilbert(side, ordinal int) (int, int) {
	x, y := 0, 0
	for s, t := 1, ordinal; s < side; s *= 2 {
		rx, ry := (t/2)&1, (t^(t/2))&1
		if ry == 0 {
			if rx == 1 {
				x, y = s-1-x, s-1-y
			}
			x, y = y, x
		}
		x += s * rx
		y += s * ry
		t /= 4
	}
	return x, y
}

// drawProxyLocality places adjacent proxy indices along a Hilbert curve.
func (m *topModel) drawProxyLocality(b *tui.Buffer) {
	w, h := b.Width(), b.Height()-1
	if w < 1 || h < 1 || len(m.proxyCells) == 0 {
		return
	}
	m.proxyHeatmapHits = make(map[proxyHeatmapPoint][]int)
	m.proxyGridW, m.proxyGridH = 0, 0
	cells := append([]proxyCell(nil), m.proxyCells...)
	sort.Slice(cells, func(i, j int) bool { return cells[i].index < cells[j].index })
	side := 1
	for side*side < len(cells) {
		side *= 2
	}
	now := m.now()
	type aggregate struct {
		state   uint8
		bucket  uint8
		udp     proxyUDPClass
		ipv6    proxyIPv6Class
		indices []int
		count   int
	}
	aggregates := make(map[proxyHeatmapPoint]*aggregate)
	for i, c := range cells {
		x, y := heatmapHilbert(side, i)
		x, y = x*w/side, y*h/side
		point := proxyHeatmapPoint{x: x, y: y}
		a := aggregates[point]
		if a == nil {
			a = &aggregate{state: c.state, bucket: m.proxyGlowBucket(c, now), udp: m.proxyUDPClassFor(c.index), ipv6: m.proxyIPv6ClassFor(c)}
			aggregates[point] = a
		} else {
			if proxyCellSeverity(c.state) > proxyCellSeverity(a.state) {
				a.state = c.state
			}
			a.bucket = max(a.bucket, m.proxyGlowBucket(c, now))
			if c.state == ProxyCellUp && m.proxyUDPClassFor(c.index) > a.udp {
				a.udp = m.proxyUDPClassFor(c.index)
			}
			if cls := m.proxyIPv6ClassFor(c); cls > a.ipv6 {
				a.ipv6 = cls
			}
		}
		a.indices = append(a.indices, c.index)
		a.count++
	}
	for point, a := range aggregates {
		var glyph rune
		var style tui.Style
		if m.proxyHeatmapIPv6 {
			glyph, style = proxyIPv6ASCII(a.ipv6), m.proxyIPv6Style(a.ipv6)
		} else {
			glyph, style = proxyCellASCII(a.state), m.proxyCellStyleWithUDP(a.state, a.bucket, a.udp)
		}
		if a.count == 1 && !m.theme.ASCII && m.theme.Name != "mono" && m.theme.Name != "colorblind" {
			glyph = []rune{'░', '▒', '▓', '█'}[min(3, int(a.bucket)/2)]
		}
		if m.theme.ASCII && m.theme.Name != "mono" && m.theme.Name != "colorblind" {
			if m.proxyHeatmapIPv6 {
				glyph = proxyIPv6ASCII(a.ipv6)
			} else if a.state == ProxyCellUp {
				glyph = []rune{'.', ':', '+', '#'}[min(3, int(a.bucket)/2)]
			} else {
				glyph = proxyCellASCII(a.state)
			}
		}
		m.proxyHeatmapHits[point] = a.indices
		b.Set(point.x, point.y, tui.Cell{Rune: glyph, Style: style})
	}
	if m.proxyHeatmapIPv6 {
		m.drawProxyIPv6Legend(b, h)
		return
	}
	b.Put("Locality", 0, h, m.theme.Dim)
}
