package urnettools

import (
	"math"
	"sort"

	"github.com/urfoundation/sn/internal/tui"
)

// drawProxySonar maps index order to angles and throughput to distance.
func (m *topModel) drawProxySonar(b *tui.Buffer) {
	w, h := b.Width(), b.Height()
	if w < 1 || h < 2 || len(m.proxyCells) == 0 {
		return
	}
	m.proxyHeatmapHits = make(map[proxyHeatmapPoint][]int)
	m.proxyGridW, m.proxyGridH = 0, 0
	cells := append([]proxyCell(nil), m.proxyCells...)
	sort.Slice(cells, func(i, j int) bool { return cells[i].index < cells[j].index })
	cx, cy := float64(w-1)/2, float64(h-2)/2
	rx, ry := float64(w-1)/2, float64(h-2)/2
	if rx > ry*2 {
		rx = ry * 2
	}
	if ry > rx/2 {
		ry = rx / 2
	}
	put := func(x, y int, r rune, s tui.Style) {
		if x >= 0 && x < w && y >= 0 && y < h-1 {
			b.Set(x, y, tui.Cell{Rune: r, Style: s})
		}
	}
	ring := '·'
	if m.theme.ASCII {
		ring = '.'
	}
	for y := 0; y < h-1; y++ {
		for x := 0; x < w; x++ {
			if rx == 0 || ry == 0 {
				continue
			}
			d := math.Hypot((float64(x)-cx)/rx, (float64(y)-cy)/ry)
			for k := 1; k <= 3; k++ {
				if math.Abs(d-float64(k)/3) < 1/math.Max(rx, ry) {
					put(x, y, ring, m.theme.Dim)
				}
			}
		}
	}
	now := m.now()
	phase := float64(now.UnixNano()) / 1e9 * 0.65
	for r := 0.0; r <= 1; r += 0.025 {
		x := int(math.Round(cx + math.Cos(phase)*rx*r))
		y := int(math.Round(cy + math.Sin(phase)*ry*r))
		put(x, y, ring, m.theme.Dim)
	}
	type sonarAggregate struct {
		cell    proxyCell
		udp     proxyUDPClass
		ipv6    proxyIPv6Class
		indices []int
		angle   float64
		bucket  uint8
	}
	aggregates := make(map[proxyHeatmapPoint]*sonarAggregate)
	for i, c := range cells {
		a := float64(i) * 2 * math.Pi / float64(len(cells))
		r := 0.2 + 0.8*float64(c.bucket)/7
		x := int(math.Round(cx + math.Cos(a)*rx*r))
		y := int(math.Round(cy + math.Sin(a)*ry*r))
		point := proxyHeatmapPoint{x: x, y: y}
		aggregate := aggregates[point]
		if aggregate == nil {
			aggregate = &sonarAggregate{cell: c, udp: m.proxyUDPClassFor(c.index), ipv6: m.proxyIPv6ClassFor(c), angle: a, bucket: c.bucket}
			aggregates[point] = aggregate
		} else {
			if proxyCellSeverity(c.state) > proxyCellSeverity(aggregate.cell.state) {
				aggregate.cell, aggregate.angle = c, a
			}
			if c.state == ProxyCellUp && m.proxyUDPClassFor(c.index) > aggregate.udp {
				aggregate.udp = m.proxyUDPClassFor(c.index)
			}
			if cls := m.proxyIPv6ClassFor(c); cls > aggregate.ipv6 {
				aggregate.ipv6 = cls
			}
			aggregate.bucket = max(aggregate.bucket, c.bucket)
		}
		aggregate.indices = append(aggregate.indices, c.index)
	}
	for point, aggregate := range aggregates {
		age := math.Mod(phase-aggregate.angle, 2*math.Pi)
		if age < 0 {
			age += 2 * math.Pi
		}
		glyph := '•'
		if aggregate.cell.state == ProxyCellDead {
			glyph = '○'
		} else if age >= 1 {
			glyph = '·'
		}
		if m.theme.ASCII || m.theme.Name == "mono" || m.theme.Name == "colorblind" {
			if m.proxyHeatmapIPv6 {
				glyph = proxyIPv6ASCII(aggregate.ipv6)
			} else {
				glyph = proxyCellASCII(aggregate.cell.state)
			}
		}
		style := m.proxyCellStyleWithUDP(aggregate.cell.state, aggregate.bucket, aggregate.udp)
		if m.proxyHeatmapIPv6 {
			style = m.proxyIPv6Style(aggregate.ipv6)
		}
		put(point.x, point.y, glyph, style)
		m.proxyHeatmapHits[point] = aggregate.indices
	}
	if m.proxyHeatmapIPv6 {
		m.drawProxyIPv6Legend(b, h-1)
		return
	}
	b.Put("Sonar", 0, h-1, m.theme.Dim)
}
