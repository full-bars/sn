package urnettools

import (
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/urfoundation/sn/internal/tui"
)

// The proxy grid: one colored dot per proxy, drawn into the Proxies panel.
//
// The provider answers the compact "proxy_cells" command with 4 packed bytes
// per proxy (index, state, throughput bucket, clients). This file decodes
// that payload and draws it as a heatmap. Sparse grids use one cell per proxy.
// Dense grids use two dot-rows per text cell.

// proxyCell is one decoded grid cell from the provider's proxy_cells reply.

// Proxy grid cell state codes. They are the wire values the provider sends for
// each proxy and the client decodes; keep them in step with proxyCellStateName.
const (
	ProxyCellUp uint8 = iota
	ProxyCellDegraded
	ProxyCellConnecting
	ProxyCellDead
	ProxyCellParked
	ProxyCellHeld
)

type proxyCell struct {
	index   int
	state   uint8 // ProxyCellUp .. ProxyCellParked
	bucket  uint8 // 0..7 throughput bucket
	clients uint8 // capped at 255
}

type proxyHeatmapPoint struct{ x, y int }

// proxyCellStateName maps a state code to its legend label.
func proxyCellStateName(state uint8) string {
	switch state {
	case ProxyCellUp:
		return "up"
	case ProxyCellDegraded:
		return "dropped"
	case ProxyCellConnecting:
		return "connecting"
	case ProxyCellDead:
		return "dead"
	case ProxyCellParked:
		return "parked"
	case ProxyCellHeld:
		return "held"
	}
	return "unknown"
}

// proxyCellSeverity ranks states for the worst-state rule: dead is worst,
// parked is best (it is resting on purpose, not broken).
func proxyCellSeverity(state uint8) int {
	switch state {
	case ProxyCellDead:
		return 4
	case ProxyCellDegraded:
		return 3
	case ProxyCellConnecting:
		return 2
	case ProxyCellParked:
		return 0
	case ProxyCellHeld:
		return 1
	}
	return 1 // up
}

// decodeProxyCells unpacks the provider's 4-bytes-per-proxy wire format.
// Extra trailing bytes are ignored.
func decodeProxyCells(b []byte) []proxyCell {
	n := len(b) / 4
	out := make([]proxyCell, 0, n)
	for i := 0; i+4 <= len(b); i += 4 {
		out = append(out, proxyCell{
			index:   int(b[i]) | int(b[i+1])<<8,
			state:   b[i+2] >> 5,
			bucket:  b[i+2] & 0x07,
			clients: b[i+3],
		})
	}
	return out
}

// gridCells decodes the grid reply. V2 has a little-endian 64-bit index
// followed by the original state and client bytes; a legacy grid whose index
// saturates at 65535 is ambiguous and is rejected before any detail join.
func gridCells(resp controlResponse) []proxyCell {
	if len(resp.ProxyCellsV2) == 0 {
		cells := decodeProxyCells(resp.ProxyCells)
		for _, c := range cells {
			if c.index == 65535 {
				return nil
			}
		}
		return cells
	}
	b := resp.ProxyCellsV2
	if len(b)%10 != 0 {
		return nil
	}
	cells := make([]proxyCell, 0, len(b)/10)
	for len(b) > 0 {
		id := binary.LittleEndian.Uint64(b)
		if id > math.MaxInt || (len(cells) > 0 && int(id) <= cells[len(cells)-1].index) {
			return nil
		}
		cells = append(cells, proxyCell{index: int(id), state: b[8] >> 5, bucket: b[8] & 7, clients: b[9]})
		b = b[10:]
	}
	return cells
}

// fetchProxyCells asks the provider for the compact grid payload. A provider
// that predates the command (or has no proxies) leaves the field empty; the
// caller treats that as "no grid" and falls back to the bars.
func fetchProxyCells(p Provider) ([]proxyCell, error) {
	if p.StateDir == "" {
		return nil, errSnapshotUnavailable
	}
	sockPath := filepath.Join(p.StateDir, "provider.sock")
	resp, err := sendSocketRequestTimeout(sockPath, controlRequest{Cmd: "proxy_cells"}, topLightTimeout)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSnapshotUnavailable, err)
	}
	if !resp.OK {
		if len(resp.Error) >= 15 && resp.Error[:15] == "unknown command" {
			return nil, errTrafficUnsupported
		}
		return nil, fmt.Errorf("%w: %s", errSnapshotUnavailable, resp.Error)
	}
	return gridCells(resp), nil
}

const defaultProxyAfterglowSeconds = 5

type proxyGlowSample struct {
	bucket float64
	at     time.Time
}

func (m *topModel) proxyGlowBucket(c proxyCell, now time.Time) uint8 {
	seconds := m.proxyAfterglowSeconds
	if seconds <= 0 {
		seconds = defaultProxyAfterglowSeconds
	}
	level := float64(c.bucket)
	if previous, ok := m.proxyGlow[c.index]; ok {
		age := now.Sub(previous.at).Seconds()
		if age >= 0 {
			level = max(level, previous.bucket*max(0, 1-age/float64(seconds)))
		}
	}
	return uint8(level + 0.5)
}

// applyProxyCells folds a fetched grid into the model. A nil payload clears
// the grid (provider predates the command) so the panel falls back to bars.
func (m *topModel) applyProxyCells(gen int, cells []proxyCell, err error) {
	if gen != m.gen {
		return
	}
	if err != nil || cells == nil {
		m.proxyCells = nil
		m.proxyHeatmapHits = nil
		m.proxyGlow = nil
		return
	}
	m.proxyHeatmapHits = nil
	now := m.now()
	previousCells := make(map[int]proxyCell, len(m.proxyCells))
	for _, c := range m.proxyCells {
		previousCells[c.index] = c
	}
	flashes := make(map[int]time.Time, len(m.proxyFlashes))
	for index, at := range m.proxyFlashes {
		if now.Sub(at) < 2*time.Second {
			flashes[index] = at
		}
	}
	next := make(map[int]proxyGlowSample, len(cells))
	for _, c := range cells {
		lastFlash := m.proxyFlashes[c.index]
		previousCell, havePrevious := previousCells[c.index]
		if proxyFlashEligible(previousCell, c, lastFlash, now, havePrevious) {
			lastFlash = now
		}
		if !lastFlash.IsZero() && now.Sub(lastFlash) < 2*time.Second {
			flashes[c.index] = lastFlash
		}
		if c.state != ProxyCellUp {
			continue
		}
		previous, ok := m.proxyGlow[c.index]
		if ok && m.proxyGlowBucket(c, now) > c.bucket {
			next[c.index] = previous
		} else if c.bucket > 0 {
			next[c.index] = proxyGlowSample{bucket: float64(c.bucket), at: now}
		}
	}
	m.proxyGlow = next
	m.proxyFlashes = flashes
	m.proxyCells = cells
	m.proxyCellsAt = now
}

// proxyGridLayout maps text cells to proxy positions. Sparse grids give each
// proxy a text cell. Dense grids retain the two dot-rows per text cell.
type proxyGridLayout struct {
	width, height, cols, rows int
	sparse                    bool
}

func newProxyGridLayout(n, w, h int) proxyGridLayout {
	l := proxyGridLayout{width: w, height: h}
	if n <= 0 || w <= 0 || h <= 0 {
		return l
	}
	if n < w*h {
		l.sparse = true
		l.cols = min(w, max(1, int(math.Ceil(math.Sqrt(float64(n)*float64(w)/float64(h))))))
		l.rows = (n + l.cols - 1) / l.cols
		if l.rows > h {
			l.rows = h
			l.cols = (n + h - 1) / h
		}
	} else {
		l.cols, l.rows = w, 2*h
	}
	return l
}

func gridCoordinate(i, count, size int) int {
	if count <= 1 {
		return (size - 1) / 2
	}
	return i * (size - 1) / (count - 1)
}

// indices returns the two dense dot positions or the single sparse position.
func (l proxyGridLayout) indices(x, y int) (int, int) {
	if x < 0 || y < 0 || x >= l.width || y >= l.height || l.cols == 0 {
		return -1, -1
	}
	if !l.sparse {
		return x*l.rows + 2*y, x*l.rows + 2*y + 1
	}
	col, row := -1, -1
	for i := 0; i < l.cols; i++ {
		if gridCoordinate(i, l.cols, l.width) == x {
			col = i
			break
		}
	}
	for i := 0; i < l.rows; i++ {
		if gridCoordinate(i, l.rows, l.height) == y {
			row = i
			break
		}
	}
	if col < 0 || row < 0 {
		return -1, -1
	}
	return row*l.cols + col, -1
}

func (l proxyGridLayout) cellFor(index int) (x, y int, upper bool) {
	if index < 0 || index >= l.cols*l.rows || l.cols == 0 {
		return -1, -1, false
	}
	if l.sparse {
		return gridCoordinate(index%l.cols, l.cols, l.width), gridCoordinate(index/l.cols, l.rows, l.height), true
	}
	return index / l.rows, (index % l.rows) / 2, index%2 == 0
}

// drawProxyGrid draws the proxy heatmap into b: a grid of colored cells plus a
// legend row of state counts. It reads only the model, so a frame is a pure
// function of (model, size).
func (m *topModel) drawProxyGrid(b *tui.Buffer) {
	th := m.theme
	cells := m.proxyCells
	if len(cells) == 0 {
		b.Put("no proxies", 0, 0, th.Dim)
		return
	}
	w, h := b.Width(), b.Height()
	gridH := h - 1 // one row for the legend
	if gridH < 1 {
		gridH = 1
	}
	// record the drawn grid size for hit testing
	m.proxyGridW, m.proxyGridH = w, gridH
	layout := newProxyGridLayout(len(cells), w, gridH)
	capacity := layout.cols * layout.rows
	// Grouping: when there are more proxies than dot-positions, several
	// proxies share one dot-position and the cell shows the worst state.
	group := (len(cells) + capacity - 1) / capacity
	if group < 1 {
		group = 1
	}

	ascii := th.ASCII
	now := m.now()
	if m.proxyHeatmapIPv6 {
		for y := 0; y < gridH; y++ {
			for x := 0; x < w; x++ {
				upperIdx, lowerIdx := layout.indices(x, y)
				upperV6, lowerV6, worstV6 := proxyIPv6ClassDead, proxyIPv6ClassDead, proxyIPv6ClassDead
				hasUpper, hasLower := false, false
				for k := 0; k < group; k++ {
					if ui := upperIdx + k*capacity; upperIdx >= 0 && ui < len(cells) {
						cls := m.proxyIPv6ClassFor(cells[ui])
						if !hasUpper || cls > upperV6 {
							upperV6 = cls
						}
						if (!hasUpper && !hasLower) || cls > worstV6 {
							worstV6 = cls
						}
						hasUpper = true
					}
					if li := lowerIdx + k*capacity; lowerIdx >= 0 && li < len(cells) {
						cls := m.proxyIPv6ClassFor(cells[li])
						if !hasLower || cls > lowerV6 {
							lowerV6 = cls
						}
						if (!hasUpper && !hasLower) || cls > worstV6 {
							worstV6 = cls
						}
						hasLower = true
					}
				}
				if !hasUpper && !hasLower {
					continue
				}
				st := m.proxyIPv6Style(worstV6)
				if ascii || th.Name == "mono" || th.Name == "colorblind" {
					b.Set(x, y, tui.Cell{Rune: proxyIPv6ASCII(worstV6), Style: st})
					continue
				}
				if layout.sparse {
					b.Set(x, y, tui.Cell{Rune: '∙', Style: st})
					continue
				}
				upperStyle := m.proxyIPv6Style(upperV6)
				lowerStyle := m.proxyIPv6Style(lowerV6)
				glyph := '▀'
				if !hasUpper {
					glyph = '▄'
					upperStyle = lowerStyle
				}
				if hasUpper && hasLower {
					if upperStyle.FG.Kind == tui.ColorDefault || lowerStyle.FG.Kind == tui.ColorDefault {
						glyph = '█'
						upperStyle = st
					} else {
						upperStyle.BG = lowerStyle.FG
					}
				}
				b.Set(x, y, tui.Cell{Rune: glyph, Style: upperStyle})
			}
		}
		m.drawProxyIPv6Legend(b, gridH)
		return
	}
	type gridSlot struct {
		x, y          int
		worst         uint8
		worstBucket   uint8
		worstUDP      proxyUDPClass
		worstPhaseIdx int
		worstFlash    bool
		upperState    uint8
		upperBucket   uint8
		upperUDP      proxyUDPClass
		upperPhaseIdx int
		upperFlash    bool
		lowerState    uint8
		lowerBucket   uint8
		lowerUDP      proxyUDPClass
		lowerPhaseIdx int
		lowerFlash    bool
		hasUpper      bool
		hasLower      bool
	}
	slots := make([]gridSlot, 0, w*gridH)
	visibleUp, flashingCells := 0, 0
	for y := 0; y < gridH; y++ {
		for x := 0; x < w; x++ {
			upperIdx, lowerIdx := layout.indices(x, y)
			var worst uint8 = ProxyCellUp
			var worstBucket uint8
			var worstUDP proxyUDPClass
			hasWorstUp := false
			worstPhaseIdx := 0
			worstFlash := false
			upperState, lowerState := uint8(ProxyCellUp), uint8(ProxyCellUp)
			var upperBucket, lowerBucket uint8
			var upperUDP, lowerUDP proxyUDPClass
			upperPhaseIdx, lowerPhaseIdx := 0, 0
			upperFlash, lowerFlash := false, false
			hasUpper, hasLower := false, false
			hasUpperUp, hasLowerUp := false, false
			for k := 0; k < group; k++ {
				if ui := upperIdx + k*capacity; upperIdx >= 0 && ui < len(cells) {
					c := cells[ui]
					if !hasUpper {
						upperPhaseIdx = c.index
					}
					if !hasUpper && !hasLower {
						worstPhaseIdx = c.index
					}
					hasUpper = true
					if proxyCellSeverity(c.state) > proxyCellSeverity(upperState) {
						upperState = c.state
					}
					if c.state == ProxyCellUp {
						u := m.proxyUDPClassFor(c.index)
						if !hasUpperUp || u > upperUDP {
							upperUDP, hasUpperUp = u, true
						}
						if !hasWorstUp || u > worstUDP {
							worstUDP, hasWorstUp = u, true
						}
						if m.proxyCellFlashing(c.index, c.state, now) {
							upperFlash = true
							worstFlash = true
						}
					}
					bucket := m.proxyGlowBucket(c, now)
					upperBucket = max(upperBucket, bucket)
					if proxyCellSeverity(c.state) > proxyCellSeverity(worst) {
						worst = c.state
					}
					if bucket > worstBucket {
						worstBucket = bucket
					}
				}
				if li := lowerIdx + k*capacity; lowerIdx >= 0 && li < len(cells) {
					c := cells[li]
					if !hasLower {
						lowerPhaseIdx = c.index
					}
					if !hasUpper && !hasLower {
						worstPhaseIdx = c.index
					}
					hasLower = true
					if proxyCellSeverity(c.state) > proxyCellSeverity(lowerState) {
						lowerState = c.state
					}
					if c.state == ProxyCellUp {
						u := m.proxyUDPClassFor(c.index)
						if !hasLowerUp || u > lowerUDP {
							lowerUDP, hasLowerUp = u, true
						}
						if !hasWorstUp || u > worstUDP {
							worstUDP, hasWorstUp = u, true
						}
						if m.proxyCellFlashing(c.index, c.state, now) {
							lowerFlash = true
							worstFlash = true
						}
					}
					bucket := m.proxyGlowBucket(c, now)
					lowerBucket = max(lowerBucket, bucket)
					if proxyCellSeverity(c.state) > proxyCellSeverity(worst) {
						worst = c.state
					}
					if bucket > worstBucket {
						worstBucket = bucket
					}
				}
			}
			if !hasUpper && !hasLower {
				continue
			}
			slots = append(slots, gridSlot{
				x:             x,
				y:             y,
				worst:         worst,
				worstBucket:   worstBucket,
				worstUDP:      worstUDP,
				worstPhaseIdx: worstPhaseIdx,
				worstFlash:    worstFlash,
				upperState:    upperState,
				upperBucket:   upperBucket,
				upperUDP:      upperUDP,
				upperPhaseIdx: upperPhaseIdx,
				upperFlash:    upperFlash,
				lowerState:    lowerState,
				lowerBucket:   lowerBucket,
				lowerUDP:      lowerUDP,
				lowerPhaseIdx: lowerPhaseIdx,
				lowerFlash:    lowerFlash,
				hasUpper:      hasUpper,
				hasLower:      hasLower,
			})
			packed := !layout.sparse && !(ascii && (th.Name != "mono" || layout.sparse)) &&
				hasUpper && hasLower && th.Name != "colorblind" && th.Name != "mono" && th.OK.FG.Kind != tui.ColorDefault
			if packed {
				if upperState == ProxyCellUp {
					visibleUp++
					if upperFlash {
						flashingCells++
					}
				}
				if lowerState == ProxyCellUp {
					visibleUp++
					if lowerFlash {
						flashingCells++
					}
				}
			} else if worst == ProxyCellUp {
				visibleUp++
				if worstFlash {
					flashingCells++
				}
			}
		}
	}
	allowFlash := m.motionMode() != "off" && proxyFlashFrameAllowed(flashingCells, visibleUp)
	for _, s := range slots {
		st := m.proxyCellStyleWithUDP(s.worst, s.worstBucket, s.worstUDP)
		st = m.applyProxyMotionStyle(st, s.worstPhaseIdx, s.worst, s.worstBucket, allowFlash && s.worstFlash, now)
		if ascii && (th.Name != "mono" || layout.sparse) {
			glyph := proxyCellASCII(s.worst)
			if s.worst == ProxyCellUp {
				glyph = []rune{'.', ':', '+', '*'}[min(int(s.worstBucket)/2, 3)]
			}
			b.Set(s.x, s.y, tui.Cell{Rune: glyph, Style: st})
			continue
		}
		if layout.sparse {
			b.Set(s.x, s.y, tui.Cell{Rune: '∙', Style: st})
			continue
		}
		upperStyle := m.proxyCellStyleWithUDP(s.upperState, s.upperBucket, s.upperUDP)
		upperStyle = m.applyProxyMotionStyle(upperStyle, s.upperPhaseIdx, s.upperState, s.upperBucket, allowFlash && s.upperFlash, now)
		lowerStyle := m.proxyCellStyleWithUDP(s.lowerState, s.lowerBucket, s.lowerUDP)
		lowerStyle = m.applyProxyMotionStyle(lowerStyle, s.lowerPhaseIdx, s.lowerState, s.lowerBucket, allowFlash && s.lowerFlash, now)
		glyph := '▀'
		if !s.hasUpper {
			glyph = '▄'
			upperStyle = lowerStyle
		}
		if s.hasUpper && s.hasLower {
			if th.Name == "colorblind" || th.Name == "mono" || upperStyle.FG.Kind == tui.ColorDefault || lowerStyle.FG.Kind == tui.ColorDefault {
				glyph = '█'
				upperStyle = st
			} else {
				upperStyle.BG = lowerStyle.FG
			}
		}
		b.Set(s.x, s.y, tui.Cell{Rune: glyph, Style: upperStyle})
	}
	// Legend row: counts per state, zero states dimmed. Held cells have their
	// own code and are shown once by the held phrase below, never as parked.
	counts := [5]int{}
	cellHeld := 0
	for _, c := range cells {
		if c.index == 0 {
			continue
		}
		if c.state == ProxyCellHeld {
			cellHeld++
			continue
		}
		if int(c.state) < len(counts) {
			counts[c.state]++
		}
	}
	names := []string{"up", "dropped", "connecting", "dead", "parked"}
	shortNames := []string{"up", "drop", "conn", "dead", "park"}
	compactNames := []string{"up", "dr", "cn", "dd", "pk"}
	microNames := []string{"u", "d", "c", "x", "p"}
	// The direct connection (index 0) precedes the summary counts on the row.
	direct := ""
	for _, c := range cells {
		if c.index == 0 {
			direct = "direct " + proxyCellStateName(c.state) + "  "
			break
		}
	}
	// Held proxies are not in the grid cells (the platform's client limit
	// holds them before they connect), so their count comes from the snapshot.
	// Show it only when there is one, and shorten or drop it on narrow rows.
	held := 0
	if m.snap != nil {
		held = m.snap.Proxies.Held
	}
	if held == 0 {
		held = cellHeld
	}
	type legendChoice struct {
		names  []string
		sep    string
		tight  bool
		held   string
		direct bool
	}
	renderLegend := func(c legendChoice) string {
		parts := make([]string, 0, len(c.names)+1)
		for i, name := range c.names {
			if c.tight {
				parts = append(parts, fmt.Sprintf("%d%s", counts[i], name))
			} else {
				parts = append(parts, fmt.Sprintf("%d %s", counts[i], name))
			}
		}
		if c.held != "" {
			parts = append(parts, c.held)
		}
		line := strings.Join(parts, c.sep)
		if direct != "" && c.direct {
			line = direct + c.sep + line
		}
		return line
	}
	heldFull, heldShort := "", ""
	if held > 0 {
		heldFull = fmt.Sprintf("%d held by the platform", held)
		heldShort = fmt.Sprintf("%d held", held)
	}
	// The whole row decides, the "direct" prefix included. The order keeps the
	// existing wide rows (and the held phrase) first, then falls back to
	// tighter label sets until every state count fits, never clipping a label.
	choices := []legendChoice{{names: names, sep: "  ", held: heldFull, direct: true}}
	if heldFull != "" {
		choices = append(choices, legendChoice{names: shortNames, sep: "  ", held: heldFull, direct: true})
	}
	if heldShort != "" && heldShort != heldFull {
		choices = append(choices, legendChoice{names: shortNames, sep: "  ", held: heldShort, direct: true})
	}
	choices = append(choices,
		legendChoice{names: shortNames, sep: "  ", direct: true},
		legendChoice{names: compactNames, sep: " ", held: heldShort, direct: true},
		legendChoice{names: compactNames, sep: " ", direct: true},
		legendChoice{names: compactNames, sep: " ", held: heldShort},
		legendChoice{names: compactNames, sep: " "},
		legendChoice{names: compactNames, sep: " ", tight: true, held: heldShort},
		legendChoice{names: compactNames, sep: " ", tight: true},
		legendChoice{names: microNames, sep: " ", tight: true},
		legendChoice{names: microNames, sep: "", tight: true},
	)
	chosen := choices[len(choices)-1]
	for _, candidate := range choices {
		if tui.StringWidth(renderLegend(candidate)) <= w {
			chosen = candidate
			break
		}
	}
	x := 0
	if direct != "" && chosen.direct {
		x = b.Put(direct, 0, gridH, th.Dim)
	}
	for i, name := range chosen.names {
		st := m.proxyLegendStateStyle(uint8(i))
		if counts[i] == 0 {
			st = th.Dim
		}
		if x > 0 {
			x = b.Put(chosen.sep, x, gridH, tui.Style{})
		}
		label := fmt.Sprintf("%d %s", counts[i], name)
		if chosen.tight {
			label = fmt.Sprintf("%d%s", counts[i], name)
		}
		x = b.Put(label, x, gridH, st)
	}
	if chosen.held != "" {
		if x > 0 {
			x = b.Put(chosen.sep, x, gridH, tui.Style{})
		}
		b.Put(chosen.held, x, gridH, th.Dim)
	}
}

// proxyCellStyle picks the style for a grid cell: state color, with up cells
// brightened by their throughput bucket.
func (m *topModel) proxyCellStyle(state, bucket uint8) tui.Style {
	return m.proxyCellStyleWithUDP(state, bucket, proxyUDPClassUnchecked)
}

// proxyCellStyleWithUDP adds the up proxy's UDP relay class, so the three up
// shades of Palette A say whether the proxy can carry UDP. Themes without a
// color of their own keep their marks and ignore the class.
func (m *topModel) proxyCellStyleWithUDP(state, bucket uint8, udp proxyUDPClass) tui.Style {
	th := m.theme
	if m.usesPaletteA() {
		return paletteAHealthStyle(m.heatmapDepth(), state, bucket, udp)
	}
	switch state {
	case ProxyCellDead:
		return th.Bad
	case ProxyCellDegraded:
		return th.Warn
	case ProxyCellConnecting:
		if th.ASCII {
			return tui.Style{}
		}
		return tui.Style{FG: tui.Ansi(4)} // blue
	case ProxyCellParked, ProxyCellHeld:
		return th.Dim
	}
	// up: brightness by throughput bucket.
	if th.OK.FG.Kind == tui.ColorDefault {
		return th.OK // mono theme carries no color
	}
	if th.Name == "colorblind" {
		st := th.OK
		if bucket >= 4 {
			st.Attrs |= tui.AttrBold
		} else if bucket == 0 {
			st.Attrs |= tui.AttrDim
		}
		return st
	}
	return th.OK
}

// proxyUDPClass groups per-proxy UDP check verdicts into the three Palette A
// up shades. Ordering matches worst-case priority for grouped cells: a proxy
// with no UDP relay surfaces over unchecked, which surfaces over ok.
type proxyUDPClass uint8

const (
	proxyUDPClassOK proxyUDPClass = iota
	proxyUDPClassUnchecked
	proxyUDPClassNoUDP
)

func (m *topModel) proxyUDPClassFor(index int) proxyUDPClass {
	d, ok := m.proxyDetail[index]
	if !ok {
		return proxyUDPClassUnchecked
	}
	switch d.UDP {
	case "ok", "direct":
		return proxyUDPClassOK
	case "no_relay", "mismatch":
		return proxyUDPClassNoUDP
	}
	return proxyUDPClassUnchecked
}

// heatmapDepth is the color depth the heatmap draws at: the neon theme carries
// the depth it was built in on its colors, every other theme uses the
// terminal's own.
func (m *topModel) heatmapDepth() tui.Depth {
	if m.theme.Name == "neon" {
		switch m.theme.OK.FG.Kind {
		case tui.Color256:
			return tui.Depth256
		case tui.Color16:
			return tui.Depth16
		}
	}
	return m.colorDepth
}

// usesPaletteA reports whether the heatmap draws palette A: every theme that
// carries a color of its own, except colorblind, whose hues are chosen for
// red-green perception and must not be replaced. Mono and ASCII keep their
// symbols and no color.
func (m *topModel) usesPaletteA() bool {
	th := m.theme
	return th.OK.FG.Kind != tui.ColorDefault && th.Name != "colorblind" && !th.ASCII
}

// proxyLegendStateStyle picks a readable style for the health legend row.
// Palette A dead cells sit in dark slate on the grid so live cells pop, so the
// dead label uses Dim text to stay legible on dark terminals.
func (m *topModel) proxyLegendStateStyle(state uint8) tui.Style {
	if m.usesPaletteA() {
		if state == ProxyCellDead {
			return m.theme.Dim
		}
		if state == ProxyCellUp {
			return m.proxyCellStyleWithUDP(ProxyCellUp, 0, proxyUDPClassOK)
		}
		return m.proxyCellStyleWithUDP(state, 0, proxyUDPClassUnchecked)
	}
	return m.proxyCellStyle(state, 4)
}

// proxyCellStyleFor picks the style for one proxy cell, folding in its cached
// UDP or IPv6 check status for the active heatmap layer.
func (m *topModel) proxyCellStyleFor(c proxyCell, bucket uint8) tui.Style {
	if m.proxyHeatmapIPv6 {
		return m.proxyIPv6Style(m.proxyIPv6ClassFor(c))
	}
	return m.proxyCellStyleWithUDP(c.state, bucket, m.proxyUDPClassFor(c.index))
}

// proxyIPv6Class ranks IPv6 layer states from lowest (dead) to highest (live
// IPv6 with working UDP). Higher values surface in grouped dots so live IPv6
// proxies stay visible on dense pools.
type proxyIPv6Class uint8

const (
	proxyIPv6ClassDead proxyIPv6Class = iota
	proxyIPv6ClassUnknown
	proxyIPv6ClassNo
	proxyIPv6ClassYesUnchecked
	proxyIPv6ClassYesNoUDP
	proxyIPv6ClassYesUDPOK
)

// proxyIPv6ClassFor folds one proxy's state and its cached IPv6 verdict into a
// layer class. A proxy with no live verdict of its own reads unknown, so an
// unprobed pool stays visibly distinct from a pool that answered no.
func (m *topModel) proxyIPv6ClassFor(c proxyCell) proxyIPv6Class {
	if c.state == ProxyCellDead {
		return proxyIPv6ClassDead
	}
	if c.state == ProxyCellConnecting || c.state == ProxyCellParked || c.state == ProxyCellHeld {
		return proxyIPv6ClassUnknown
	}
	d, ok := m.proxyDetail[c.index]
	if !ok {
		return proxyIPv6ClassUnknown
	}
	switch d.IPv6 {
	case "yes":
		switch d.IPv6UDP {
		case "yes":
			return proxyIPv6ClassYesUDPOK
		case "no", "mismatch":
			return proxyIPv6ClassYesNoUDP
		}
		return proxyIPv6ClassYesUnchecked
	case "no":
		return proxyIPv6ClassNo
	}
	return proxyIPv6ClassUnknown
}

// proxyIPv6Style colors one IPv6 layer class: palette A where the heatmap uses
// it, the theme's own roles otherwise.
func (m *topModel) proxyIPv6Style(cls proxyIPv6Class) tui.Style {
	th := m.theme
	if m.usesPaletteA() {
		return paletteAIPv6Style(m.heatmapDepth(), cls)
	}
	if th.OK.FG.Kind == tui.ColorDefault {
		return th.OK
	}
	switch cls {
	case proxyIPv6ClassYesUDPOK:
		return th.OK.With(tui.AttrBold)
	case proxyIPv6ClassYesUnchecked:
		return th.OK
	case proxyIPv6ClassYesNoUDP:
		return th.Warn.With(tui.AttrBold)
	case proxyIPv6ClassDead:
		return th.Bad
	}
	return th.Dim
}

// proxyIPv6ASCII is the ASCII/mono symbol for one IPv6 layer state.
func proxyIPv6ASCII(cls proxyIPv6Class) rune {
	switch cls {
	case proxyIPv6ClassYesUDPOK:
		return '6'
	case proxyIPv6ClassYesUnchecked:
		return 'v'
	case proxyIPv6ClassYesNoUDP:
		return '!'
	case proxyIPv6ClassNo:
		return '.'
	case proxyIPv6ClassDead:
		return 'x'
	}
	return '?'
}

// proxyIPv6Counts tallies the IPv6 layer from the live proxy cells and the
// detail map, so the legend describes the same pool the grid draws.
func (m *topModel) proxyIPv6Counts() (yes, no, unknown, notProbed, udpYes, udpNo, udpUnknown int) {
	for _, c := range m.proxyCells {
		if c.index == 0 || c.state == ProxyCellDead || c.state == ProxyCellConnecting || c.state == ProxyCellParked {
			continue
		}
		d, ok := m.proxyDetail[c.index]
		if !ok || d.IPv6 == "" {
			notProbed++
			continue
		}
		switch d.IPv6 {
		case "yes":
			yes++
			switch d.IPv6UDP {
			case "yes":
				udpYes++
			case "no", "mismatch":
				udpNo++
			default:
				udpUnknown++
			}
		case "no":
			no++
		case "unknown":
			unknown++
		default:
			notProbed++
		}
	}
	return yes, no, unknown, notProbed, udpYes, udpNo, udpUnknown
}

// ipv6UDPUnchecked returns the IPv6 yes proxies whose UDP relay result is not
// settled: explicit unknown results plus never-tried proxies that the detail
// fallback leaves in the Yes total with no UDP result.
func ipv6UDPUnchecked(yes, udpYes, udpNo, udpUnknown int) int {
	neverTried := yes - udpYes - udpNo - udpUnknown
	if neverTried < 0 {
		neverTried = 0
	}
	return udpUnknown + neverTried
}

// drawProxyIPv6Legend draws the IPv6 layer counts and UDP split on row y in
// colors matching the IPv6 heatmap layer. Segments are dropped from the end
// when the row is too narrow, so the counts that matter survive a small panel.
func (m *topModel) drawProxyIPv6Legend(b *tui.Buffer, y int) {
	if y < 0 || y >= b.Height() {
		return
	}
	th := m.theme
	yes, no, unknown, notProbed, udpYes, udpNo, udpUnknown := m.proxyIPv6Counts()
	unch := ipv6UDPUnchecked(yes, udpYes, udpNo, udpUnknown)
	yesStyle := m.proxyIPv6Style(proxyIPv6ClassYesUDPOK)
	unchStyle := m.proxyIPv6Style(proxyIPv6ClassYesUnchecked)
	noUDPStyle := m.proxyIPv6Style(proxyIPv6ClassYesNoUDP)
	noStyle := m.proxyIPv6Style(proxyIPv6ClassNo)
	unkStyle := m.proxyIPv6Style(proxyIPv6ClassUnknown)
	if yes == 0 {
		yesStyle = th.Dim
	}
	if no == 0 {
		noStyle = th.Dim
	}
	showSwatch := !th.ASCII && m.usesPaletteA()

	type piece struct {
		text  string
		style tui.Style
	}
	type seg struct {
		parts    []piece
		keep     bool
		optional bool
	}
	segWidth := func(sg seg) int {
		w := 0
		for _, p := range sg.parts {
			w += tui.StringWidth(p.text)
		}
		return w
	}
	build := func(short bool) (string, []seg) {
		prefix := "IPv6: "
		unkLabel, npLabel := "unknown", "not probed"
		if short {
			prefix = "v6: "
			unkLabel, npLabel = "unk", "unprobed"
		}
		var segs []seg
		yesParts := []piece{{fmt.Sprintf("%d yes", yes), yesStyle}}
		if showSwatch && !short {
			yesParts = append([]piece{{"■ ", m.proxyIPv6Style(proxyIPv6ClassYesUDPOK)}}, yesParts...)
		}
		segs = append(segs, seg{parts: yesParts, keep: true})
		// The UDP split only means something once a provider measured IPv6 UDP.
		// Left out otherwise, so the legend never reads as zero IPv6 UDP OK
		// when nothing was probed.
		if udpYes+udpNo > 0 {
			udpParts := []piece{{"(udp: ", th.Dim}}
			okSt := yesStyle
			if udpYes == 0 {
				okSt = th.Dim
			}
			udpParts = append(udpParts, piece{fmt.Sprintf("%d ok", udpYes), okSt})
			if unch > 0 {
				udpParts = append(udpParts, piece{", ", th.Dim}, piece{fmt.Sprintf("%d unch", unch), unchStyle})
			}
			if udpNo > 0 {
				udpParts = append(udpParts, piece{", ", th.Dim}, piece{fmt.Sprintf("%d no", udpNo), noUDPStyle})
			}
			udpParts = append(udpParts, piece{")", th.Dim})
			segs = append(segs, seg{parts: udpParts, keep: true, optional: true})
		}
		noParts := []piece{{fmt.Sprintf("%d no", no), noStyle}}
		if showSwatch && !short {
			noParts = append([]piece{{"■ ", m.proxyIPv6Style(proxyIPv6ClassNo)}}, noParts...)
		}
		segs = append(segs, seg{parts: noParts})
		unkParts := []piece{{fmt.Sprintf("%d %s", unknown, unkLabel), th.Dim}}
		if showSwatch {
			unkParts = append([]piece{{"■ ", unkStyle}}, unkParts...)
		}
		segs = append(segs, seg{parts: unkParts})
		if notProbed > 0 {
			segs = append(segs, seg{parts: []piece{{fmt.Sprintf("%d %s", notProbed, npLabel), th.Dim}}})
		}
		return prefix, segs
	}

	gap := 2
	if b.Width() < 60 {
		gap = 1
	}
	totalWidth := func(prefix string, segs []seg) int {
		w := tui.StringWidth(prefix)
		for i, sg := range segs {
			if i > 0 {
				w += gap
			}
			w += segWidth(sg)
		}
		return w
	}
	prefix, segs := build(b.Width() < 60)
	if totalWidth(prefix, segs) > b.Width() {
		gap = 1
		prefix, segs = build(true)
	}
	for totalWidth(prefix, segs) > b.Width() {
		drop := -1
		for i := len(segs) - 1; i >= 0; i-- {
			if !segs[i].keep {
				drop = i
				break
			}
		}
		if drop < 0 {
			for i := len(segs) - 1; i >= 0; i-- {
				if segs[i].optional {
					drop = i
					break
				}
			}
		}
		if drop < 0 {
			break
		}
		segs = append(segs[:drop], segs[drop+1:]...)
	}
	x := b.Put(prefix, 0, y, th.Dim)
	for i, sg := range segs {
		if i > 0 {
			x += gap
		}
		for _, p := range sg.parts {
			x = b.Put(p.text, x, y, p.style)
		}
	}
}

// formatIPv6Pct formats num/den as a compact percentage that never rounds a
// non-zero share down to "0%": values in (0, 1) print "<1%", values in
// [1, 9.95) print one decimal place, and larger values print a rounded integer.
func formatIPv6Pct(num, den int) string {
	if den <= 0 {
		return "n/a"
	}
	if num <= 0 {
		return "0%"
	}
	pct := float64(num) * 100 / float64(den)
	if pct < 1 {
		return "<1%"
	}
	if pct < 9.95 {
		return fmt.Sprintf("%.1f%%", pct)
	}
	return fmt.Sprintf("%d%%", int(math.Round(pct)))
}

// drawIPv6LayerFooter fills the extra coverage rows under the IPv6 heatmap
// with the IPv6 UDP split and dead count in matching colors.
func (m *topModel) drawIPv6LayerFooter(b *tui.Buffer, y int) {
	if y >= b.Height() {
		return
	}
	th := m.theme
	yes, no, unknown, notProbed, udpYes, udpNo, udpUnknown := m.proxyIPv6Counts()
	unch := ipv6UDPUnchecked(yes, udpYes, udpNo, udpUnknown)
	okSt := m.proxyIPv6Style(proxyIPv6ClassYesUDPOK)
	unchSt := m.proxyIPv6Style(proxyIPv6ClassYesUnchecked)
	noUDPSt := m.proxyIPv6Style(proxyIPv6ClassYesNoUDP)
	if udpYes == 0 {
		okSt = th.Dim
	}
	if unch == 0 {
		unchSt = th.Dim
	}
	if udpNo == 0 {
		noUDPSt = th.Dim
	}
	x := b.Put("IPv6 UDP: ", 0, y, th.Dim)
	if udpYes+udpNo == 0 {
		// No IPv6 UDP measurement exists, so the row says so instead of
		// reading as a pool that answers nothing.
		b.Put("not probed", x, y, th.Dim)
	} else {
		x = b.Put(fmt.Sprintf("%d ok", udpYes), x, y, okSt)
		x = b.Put("  ", x, y, tui.Style{})
		x = b.Put(fmt.Sprintf("%d unchecked", unch), x, y, unchSt)
		x = b.Put("  ", x, y, tui.Style{})
		b.Put(fmt.Sprintf("%d no UDP", udpNo), x, y, noUDPSt)
	}
	if y+1 < b.Height() {
		dead := 0
		for _, c := range m.proxyCells {
			if c.index != 0 && c.state == ProxyCellDead {
				dead++
			}
		}
		online := yes + no + unknown + notProbed
		yesShare := formatIPv6Pct(yes, online)
		var line string
		if online > 0 && yes > 0 {
			if udpYes+udpNo > 0 {
				udpShare := formatIPv6Pct(udpYes, yes)
				line = fmt.Sprintf("%s IPv6 yes (of %d online)  UDP ok %s (of %d yes)  %d dead  h health layer",
					yesShare, online, udpShare, yes, dead)
				if tui.StringWidth(line) > b.Width() {
					line = fmt.Sprintf("%s v6 yes (%d)  UDP %s (%d)  %d dead  h health",
						yesShare, online, udpShare, yes, dead)
				}
			} else {
				line = fmt.Sprintf("%s IPv6 yes (of %d online)  %d dead  h health layer",
					yesShare, online, dead)
				if tui.StringWidth(line) > b.Width() {
					line = fmt.Sprintf("%s v6 yes (%d)  %d dead  h health", yesShare, online, dead)
				}
			}
		} else if online > 0 {
			line = fmt.Sprintf("%s IPv6 yes (of %d online)  %d dead  h health layer",
				yesShare, online, dead)
		} else {
			line = fmt.Sprintf("n/a IPv6 yes  %d dead  h health layer", dead)
		}
		b.Put(line, 0, y+1, th.Dim)
	}
}

// proxyCellASCII is the ASCII-theme glyph for a state.
func proxyCellASCII(state uint8) rune {
	switch state {
	case ProxyCellDegraded:
		return 'o'
	case ProxyCellConnecting:
		return '-'
	case ProxyCellDead:
		return 'x'
	case ProxyCellParked, ProxyCellHeld:
		return ' '
	}
	return '.'
}

// ProxyCellDetail is the full per-proxy record from the provider's
// "proxy_cell_detail" command, used for the hover/click popup.
type ProxyCellDetail struct {
	Index         int    `json:"index"`
	Addr          string `json:"addr"`
	State         uint8  `json:"state"`
	Clients       int64  `json:"clients"`
	IntervalBytes uint64 `json:"interval_bytes"`
	AgeSeconds    int64  `json:"age_seconds"`
	// UDP is the provider's last relay check: ok, no_relay, mismatch or
	// unchecked, and direct for the direct slot, which has no proxy to check.
	UDP     string `json:"udp,omitempty"`
	TCPExit string `json:"tcp_exit,omitempty"`
	UDPExit string `json:"udp_exit,omitempty"`
	// IPv6 is the provider's IPv6 verdict for the proxy: yes or no. Empty
	// means it has no live verdict, which reads as not probed. The provider
	// dials with a SOCKS5 CONNECT, so this is the TCP route.
	IPv6 string `json:"ipv6,omitempty"`
	// IPv6UDP is an IPv6 UDP verdict for a proxy whose IPv6 verdict is yes:
	// yes, no or mismatch. A provider reports it only after measuring IPv6 UDP
	// itself; one that has no such measurement leaves it out, and the layer
	// then reads the proxy as IPv6 yes with UDP unchecked.
	IPv6UDP string `json:"ipv6_udp,omitempty"`
}

// fetchProxyCellDetail asks the provider for the full per-proxy records. It is
// called only when the popup opens, never on the grid's poll cadence.
func fetchProxyCellDetail(p Provider) (map[int]ProxyCellDetail, error) {
	if p.StateDir == "" {
		return nil, errSnapshotUnavailable
	}
	sockPath := filepath.Join(p.StateDir, "provider.sock")
	resp, err := sendSocketRequestTimeout(sockPath, controlRequest{Cmd: "proxy_cell_detail"}, topLightTimeout)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSnapshotUnavailable, err)
	}
	if !resp.OK {
		return nil, fmt.Errorf("%w: %s", errSnapshotUnavailable, resp.Error)
	}
	out := make(map[int]ProxyCellDetail, len(resp.ProxyCellDetail))
	for _, d := range resp.ProxyCellDetail {
		out[d.Index] = d
	}
	return out, nil
}

// applyProxyCellDetail folds a fetched detail record set into the model.
func (m *topModel) applyProxyCellDetail(gen int, detail map[int]ProxyCellDetail, err error) {
	if gen != m.gen {
		return
	}
	if err != nil || detail == nil {
		m.proxyDetail = nil
		return
	}
	m.proxyDetail = detail
	if m.proxyPopup {
		if indices := m.proxyCellAt(m.proxyPopupX-m.proxyPopupRect.X, m.proxyPopupY-m.proxyPopupRect.Y); len(indices) > 0 {
			m.proxyPopupIndices = indices
		}
	}
}

// proxyCellAt maps a buffer position (text cell) to the proxy index that owns
// it. Hit testing is by text cell: a cell holding two dot-rows returns the
// upper proxy's index (the first of its group when grouped). ok is false when
// the position holds no proxy. Pure: reads only the model.
func (m *topModel) proxyCellFirstAt(x, y int) (int, bool) {
	cells := m.proxyCells
	if len(cells) == 0 || m.proxyGridW <= 0 || m.proxyGridH <= 0 {
		return 0, false
	}
	if x < 0 || x >= m.proxyGridW || y < 0 || y >= m.proxyGridH {
		return 0, false
	}
	layout := newProxyGridLayout(len(cells), m.proxyGridW, m.proxyGridH)
	upperIdx, _ := layout.indices(x, y)
	if upperIdx < 0 || upperIdx >= len(cells) {
		return 0, false
	}
	return cells[upperIdx].index, true
}

// proxyCellInfo builds the detail lines for one proxy index: address, state,
// clients, bytes in the interval, age. Reads the model's detail map; a proxy
// the detail fetch has not seen reads "?" for the fields only detail carries.
// Pure: reads only the model.
func (m *topModel) proxyCellInfo(index int) []string {
	var c proxyCell
	found := false
	for _, cell := range m.proxyCells {
		if cell.index == index {
			c, found = cell, true
			break
		}
	}
	if !found {
		return nil
	}
	st := proxyCellStateName(c.state)
	addr, intervalBytes, age, udp := "?", "?", "?", "?"
	clients := fmt.Sprint(c.clients)
	if c.clients == 255 {
		clients += "+"
	}
	if d, ok := m.proxyDetail[c.index]; ok {
		addr = proxyDisplayAddress(d.Addr)
		intervalBytes = fmt.Sprint(d.IntervalBytes)
		clients = fmt.Sprint(d.Clients)
		age = tui.Duration(time.Duration(d.AgeSeconds) * time.Second)
		udp = proxyUDPDisplay(d.UDP)
	}
	if index == 0 {
		addr = "direct (this host)"
	}
	lines := []string{
		fmt.Sprintf("proxy[%d] %s", c.index, addr),
		fmt.Sprintf("state %s", st),
		fmt.Sprintf("udp %s", udp),
		"clients " + clients,
		fmt.Sprintf("bytes in interval %s", intervalBytes),
		fmt.Sprintf("oldest session age %s", age),
	}
	if d, ok := m.proxyDetail[c.index]; ok && index != 0 {
		st := d.IPv6
		if st == "" {
			st = "unknown"
		}
		lines = append(lines, fmt.Sprintf("IPv6 %s", st))
		if d.IPv6 == "yes" {
			lines = append(lines, fmt.Sprintf("IPv6 UDP: %s", proxyIPv6UDPDisplay(d.IPv6UDP)))
		}
		// Keep the exit address lines last: the short-popup fitter trims the
		// status lines before either exit address.
		for _, exit := range []struct{ name, address string }{{"TCP", d.TCPExit}, {"UDP", d.UDPExit}} {
			if ip := net.ParseIP(exit.address); ip != nil {
				family := "IPv6"
				if ip.To4() != nil {
					family = "IPv4"
				}
				lines = append(lines, fmt.Sprintf("%s exit (%s) %s", exit.name, family, ip.String()))
			}
		}
	} else if index != 0 {
		lines = append(lines, "IPv6: ?")
	}
	return lines
}

// proxyCellExitCount counts the trailing exit-address lines of one proxy's
// popup info; the IPv6 status lines are not exits.
func proxyCellExitCount(info []string) int {
	n := 0
	for i := len(info) - 1; i >= 0; i-- {
		line := info[i]
		if strings.HasPrefix(line, "TCP exit (") || strings.HasPrefix(line, "UDP exit (") {
			n++
			continue
		}
		break
	}
	return n
}

// proxyIPv6Compact returns a short inline IPv6 + IPv6-UDP summary for grouped
// hover popup rows.
func (m *topModel) proxyIPv6Compact(index int) string {
	if index == 0 {
		return ""
	}
	d, ok := m.proxyDetail[index]
	if !ok {
		return "v6 ?"
	}
	switch d.IPv6 {
	case "yes":
		switch d.IPv6UDP {
		case "yes":
			return "v6 yes (udp ok)"
		case "no":
			return "v6 yes (no udp)"
		case "mismatch":
			return "v6 yes (udp mismatch)"
		default:
			return "v6 yes (udp unch)"
		}
	case "no":
		return "v6 no"
	case "unknown":
		return "v6 unknown"
	}
	return "v6 unprobed"
}

func proxyIPv6UDPDisplay(state string) string {
	switch state {
	case "yes":
		return "ok"
	case "no":
		return "no UDP"
	case "mismatch":
		return "mismatch"
	case "unknown":
		return "unknown"
	}
	return "unchecked"
}

// proxyUDPDisplay names a provider UDP check state the way the UDP row does.
// An empty value is a provider that predates the field.
func proxyUDPDisplay(state string) string {
	switch state {
	case "ok":
		return "ok"
	case "no_relay":
		return "no UDP"
	case "mismatch":
		return "mismatch"
	case "unknown":
		return "unknown"
	case "unchecked":
		return "unchecked"
	case "direct":
		return "native (no relay)"
	}
	return "?"
}

// proxyCellIndices returns all proxies represented by a text cell.
func (m *topModel) proxyCellAt(x, y int) []int {
	if m.proxyHeatmapHits != nil {
		indices := append([]int(nil), m.proxyHeatmapHits[proxyHeatmapPoint{x: x, y: y}]...)
		if (m.proxyHeatmapIPv6 && len(indices) > 1) || len(indices) > 2 {
			cellsByIndex := make(map[int]proxyCell, len(m.proxyCells))
			for _, cell := range m.proxyCells {
				cellsByIndex[cell.index] = cell
			}
			sort.SliceStable(indices, func(i, j int) bool {
				left, right := cellsByIndex[indices[i]], cellsByIndex[indices[j]]
				if m.proxyHeatmapIPv6 {
					leftV6, rightV6 := m.proxyIPv6ClassFor(left), m.proxyIPv6ClassFor(right)
					if leftV6 != rightV6 {
						return leftV6 > rightV6
					}
				}
				return proxyCellSeverity(left.state) > proxyCellSeverity(right.state)
			})
		}
		return indices
	}
	if m.proxyGridW <= 0 || m.proxyGridH <= 0 || len(m.proxyCells) == 0 {
		return nil
	}
	l := newProxyGridLayout(len(m.proxyCells), m.proxyGridW, m.proxyGridH)
	upper, lower := l.indices(x, y)
	capacity := l.cols * l.rows
	if capacity == 0 {
		return nil
	}
	var positions []int
	for _, pos := range []int{upper, lower} {
		if pos < 0 {
			continue
		}
		for i := pos; i < len(m.proxyCells); i += capacity {
			positions = append(positions, i)
		}
	}
	// On the IPv6 layer, show highest IPv6 class first (matching the cell color).
	// On the health layer, show most severe states first in grouped cells.
	if m.proxyHeatmapIPv6 && len(positions) > 1 {
		sort.SliceStable(positions, func(i, j int) bool {
			left, right := m.proxyCells[positions[i]], m.proxyCells[positions[j]]
			leftV6, rightV6 := m.proxyIPv6ClassFor(left), m.proxyIPv6ClassFor(right)
			if leftV6 != rightV6 {
				return leftV6 > rightV6
			}
			return proxyCellSeverity(left.state) > proxyCellSeverity(right.state)
		})
	} else if len(positions) > 2 {
		sort.SliceStable(positions, func(i, j int) bool {
			return proxyCellSeverity(m.proxyCells[positions[i]].state) > proxyCellSeverity(m.proxyCells[positions[j]].state)
		})
	}
	out := make([]int, 0, len(positions))
	for _, i := range positions {
		out = append(out, m.proxyCells[i].index)
	}
	return out
}

func (m *topModel) proxyPopupAt(x, y int) bool {
	r := m.proxyPopupRect
	indices := m.proxyCellAt(x-r.X, y-r.Y)
	if len(indices) == 0 {
		m.proxyPopup = false
		return false
	}
	if !m.proxyPopup || x != m.proxyPopupX || y != m.proxyPopupY || !slices.Equal(m.proxyPopupIndices, indices) {
		m.proxyPopupFetch = true
	}
	m.proxyPopup, m.proxyPopupX, m.proxyPopupY, m.proxyPopupIndices = true, x, y, indices
	return true
}

func (m *topModel) drawProxyPopup(b *tui.Buffer) {
	r := m.proxyPopupRect.Intersect(b.Rect())
	if r.W < 3 || r.H < 3 {
		return
	}
	lines := []string{}
	// exitCount is the number of trailing lines that are the exit details of
	// one proxy; a popup too short to show every line keeps those.
	exitCount := 0
	if len(m.proxyPopupIndices) > 1 {
		if m.proxyHeatmapIPv6 {
			lines = append(lines, fmt.Sprintf("%d proxies. IPv6 first", len(m.proxyPopupIndices)))
		} else if len(m.proxyPopupIndices) > 2 {
			lines = append(lines, fmt.Sprintf("%d proxies. Worst first", len(m.proxyPopupIndices)))
		} else {
			lines = append(lines, fmt.Sprintf("%d proxies", len(m.proxyPopupIndices)))
		}
	}
	for _, index := range m.proxyPopupIndices {
		info := m.proxyCellInfo(index)
		if len(info) < 2 {
			continue
		}
		lines = append(lines, info[0]+" "+info[1])
		if len(m.proxyPopupIndices) == 1 {
			lines = append(lines, info[2:]...)
			exitCount = proxyCellExitCount(info)
		} else {
			prefix := lines[len(lines)-1]
			if len(info) > 2 {
				prefix += "  " + info[2]
			}
			if v6 := m.proxyIPv6Compact(index); v6 != "" {
				full := prefix + "  " + v6
				maxInner := r.W - 2
				v6W := tui.StringWidth(v6)
				if tui.StringWidth(full) > maxInner && maxInner > v6W+2 {
					prefix = tui.Truncate(prefix, maxInner-v6W-2, m.theme.ASCII)
					full = prefix + "  " + v6
				}
				lines[len(lines)-1] = full
			} else {
				lines[len(lines)-1] = prefix
			}
		}
		if len(lines) >= 5 {
			break
		}
	}
	if len(lines) == 0 {
		return
	}
	// A short popup has too few rows for every line, and the exits are the last
	// lines, so they would be the ones clipped. Keep the title and the exits and
	// drop the middle fields that do not fit.
	if inner := r.H - 2; exitCount > 0 && inner > 0 && len(lines) > inner {
		lines = fitPopupLines(lines, inner, exitCount)
	}
	w := 0
	for _, line := range lines {
		w = max(w, tui.StringWidth(line))
	}
	w, h := min(r.W, w+2), min(r.H, len(lines)+2)
	x := min(max(m.proxyPopupX+1, r.X), r.X+r.W-w)
	y := min(max(m.proxyPopupY+1, r.Y), r.Y+r.H-h)
	panel := b.Sub(tui.Rect{X: x, Y: y, W: w, H: h})
	panel.Fill(panel.Rect(), ' ', tui.Style{})
	in := tui.DrawBox(panel, "Proxy", m.theme.Frame, m.theme.Border, m.theme.Accent, m.theme.ASCII)
	for i, line := range lines {
		in.Put(tui.Truncate(line, in.Width(), m.theme.ASCII), 0, i, tui.Style{})
	}
}

// fitPopupLines cuts lines to fit rows rows: the first line (the title) and the
// last exitCount lines (the exit details) stay, and the fields between them keep
// what room is left, in order. When the exits alone do not fit, the last ones
// stay, so the result never has more than rows lines.
func fitPopupLines(lines []string, rows int, exitCount int) []string {
	if rows <= 0 || len(lines) <= rows || exitCount <= 0 || exitCount >= len(lines) {
		return lines
	}
	exits := lines[len(lines)-exitCount:]
	if rows <= exitCount {
		return append([]string(nil), exits[exitCount-rows:]...)
	}
	middle := lines[1 : len(lines)-exitCount]
	room := min(rows-1-exitCount, len(middle))
	out := make([]string, 0, rows)
	out = append(out, lines[0])
	out = append(out, middle[:room]...)
	out = append(out, exits...)
	return out
}

// proxyDisplayAddress also protects the screen when an older provider sends a URL.
func proxyDisplayAddress(raw string) string {
	if !strings.Contains(raw, "://") {
		raw = "//" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Port() == "" {
		return "?"
	}
	address := net.JoinHostPort(u.Hostname(), u.Port())
	if !plainProxyHostPort(address) {
		return "?"
	}
	return address
}
