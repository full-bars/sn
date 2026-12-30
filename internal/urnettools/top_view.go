package urnettools

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/urfoundation/sn/internal/tui"
)

// Drawing for `urnet-tools top`. Every function here paints into a tui.Buffer
// from the model alone, so a frame is a pure function of (model, size) and the
// golden tests can compare it as text.

// Panel geometry. The right column is fixed so the numbers in it do not jump
// as the window is resized; the left column takes the rest.
const (
	topSideWidth    = 30
	topSideMaxWidth = 46
	topProxiesRows  = 6 // frame plus four bars
	// topProxiesCompactRows is the Proxies panel for a small pool: frame plus one
	// line. Four bars for one proxy is a lot of box for one number.
	topProxiesCompactRows = 3
	// topProxiesCompactMax is the largest pool drawn as one line.
	topProxiesCompactMax = 3
	// topProxiesGridRows is the total height of the Proxies box when the proxy
	// heatmap grid replaces the bars: frame plus grid rows plus the legend.
	topProxiesGridRows = 15
	// proxyGridMinH is the minimum box height at which the grid is used; below
	// it the bars stay.
	proxyGridMinH = 8
	// proxyGridMinW is the minimum box width at which the grid is used.
	proxyGridMinW = 20
	// minProxyIPv6FooterRows is the box height at which the IPv6 layer keeps
	// two rows under the grid for the UDP split and the dead count. A shorter
	// box gives those rows to the grid instead.
	minProxyIPv6FooterRows = 12
	// topGraphMinRows is the height the throughput graphs must keep even when
	// the Proxies box grows to show the grid.
	topGraphMinRows = 4
	// topEventsMin and topEventsMax bound the Events panel's content rows: it
	// takes what the events need, so a quiet node does not reserve blank rows.
	topEventsMin = 1
	topEventsMax = 4
	topNowRows   = 11
	// topExtenderMinRows is the least the Extender box is drawn with (frame, role and
	// listen rows). topResourcesMinRows is the least Resources shrinks to for it.
	topExtenderMinRows  = 4
	topResourcesMinRows = 3
	// topNowRowsTraffic is the Now panel when the provider reports traffic
	// totals: the RATE block, an optional family share line, the BYTES block,
	// then clients, sessions and the pressure bar. 16 leaves the two interior
	// rows needed to render the state reason inside the box.
	topNowRowsTraffic = 16
	// topTwoGraphsMinRows is how tall the throughput area must be to stack a
	// billable graph and a total-traffic graph; shorter shows billable only.
	topTwoGraphsMinRows = 14
	topKeyColumn        = 10
	topHelpMinWidth     = 40
	// topGraphCapacity is the most samples a graph holds: the provider's ten
	// minute ring of per-second samples plus the live column. A fixed capacity
	// keeps the graph's column width still while a young series fills.
	topGraphCapacity = 601
)

// render draws the whole screen into b.
func (m *topModel) render(b *tui.Buffer) {
	m.expireReadings(m.now())
	m.sonarVisible, m.scanViewShown = false, false
	if !m.scanRunning() {
		m.scanHidden = false
	}
	m.heatmapVisible = false
	m.proxyLinkedState = linkedMapsState{}
	m.regions = m.regions[:0]
	m.proxyGridW, m.proxyGridH = 0, 0
	m.proxyHeatmapHits = nil
	m.compact = false
	if m.splashActive(b.Rect()) {
		// The splash is the whole frame. The polls run behind it as usual.
		m.drawSplash(b)
		return
	}
	if m.overview {
		m.drawOverview(b)
		if m.about {
			m.drawAbout(b)
		}
		return
	}
	if !topMin.FitsRect(b.Rect()) {
		m.compact = true
		m.drawCompact(b)
		if m.help {
			m.drawHelp(b)
		}
		if m.menu {
			m.drawMenu(b)
		}
		if m.about {
			m.drawAbout(b)
		}
		if m.lingerFix.dialog {
			m.drawLingerDialog(b)
		}
		m.drawNotice(b)
		return
	}
	if m.wantScanView() {
		m.drawScanView(b)
	} else {
		m.drawFrame(b)
		if m.proxyPopup {
			if m.proxyHeatmapLinked && len(m.proxyLinkedState.panes) > 0 {
				m.drawLinkedProxyPopup(b)
			} else {
				m.drawProxyPopup(b)
			}
		}
		if m.extTipY > 0 && m.panel == "" {
			m.drawExtenderTip(b)
		}
	}
	if m.panel != "" {
		m.drawDetails(b)
	}
	if m.help {
		m.drawHelp(b)
	}
	if m.menu {
		m.drawMenu(b)
	}
	if m.about {
		m.drawAbout(b)
	}
	if m.lingerFix.dialog {
		m.drawLingerDialog(b)
	}
	m.drawNotice(b)
}

// topSideCols sizes the right column from the terminal width: 30 cells up to
// 120 columns so narrow and standard screens keep their layout, then growing
// by half the extra width up to topSideMaxWidth so wide terminals fit IPv6
// addresses and longer values without cutting them.
func topSideCols(width int) int {
	if width <= 120 {
		return topSideWidth
	}
	return min(topSideWidth+(width-120)/2, topSideMaxWidth)
}

// drawFrame draws the chrome every page shares and then the selected page
// inside the content rectangle it leaves. The strip takes a row of its own on
// every page when it is shown, so the pages are visible without switching.
func (m *topModel) drawFrame(b *tui.Buffer) {
	r := b.Rect()
	if r.H < 1 {
		return
	}
	// The banner is the row under the header while lingering is off, so it
	// cannot be missed and the rest of the layout keeps its shape.
	m.drawHeader(b.Sub(tui.Rect{X: r.X, Y: r.Y, W: r.W, H: 1}))
	rest := tui.Rect{X: r.X, Y: r.Y + 1, W: r.W, H: r.H - 1}
	if m.lingerBannerActive() && rest.H > 1 {
		band := tui.Rect{X: rest.X, Y: rest.Y, W: rest.W, H: 1}
		m.drawLingerBanner(b.Sub(band), band)
		rest = tui.Rect{X: rest.X, Y: rest.Y + 1, W: rest.W, H: rest.H - 1}
	}
	footerRows, _ := m.footerPlan(rest.W, rest.H)
	rows := tui.SplitRows(rest, tui.Flex(1), tui.Fixed(footerRows))
	content, footer := rows[0], rows[1]
	pages, current := m.pageStrip(content)
	m.paintedPages = pages
	if m.stripShown(r, len(pages)) {
		frame := tui.SplitRows(rest, tui.Fixed(topPageStripRows), tui.Flex(1), tui.Fixed(footerRows))
		content = frame[1]
		m.drawPageStrip(frame[0], b, pages, current)
	}
	m.drawFooter(b.Sub(footer))
	// The footer hints are clickable: record one region per hint.
	for _, hint := range footerHintRects(footer, m.footerHintsForWidth(footer.W)) {
		if hint.Rect.W > 0 {
			m.record(hint.Name, hint.Rect)
		}
	}
	m.contentRect = content
	m.extRect, m.extCuts = tui.Rect{}, nil
	m.selectedPage().draw(m, b, content)
}

// drawDashboard is page 1: the layout every earlier version of top drew.
func (m *topModel) drawDashboard(b *tui.Buffer, content tui.Rect) {
	if m.isBlendStyle() {
		m.drawBlendDashboard(b, content)
		return
	}
	th := m.theme

	sideW := m.sideCols(content.W)
	cols := tui.SplitCols(content, tui.Flex(1), tui.Fixed(sideW))
	left := m.splitLeft(cols[0])
	// The side column is Now over Resources; when the provider reports runtime
	// internals and the column is tall enough, Resources shrinks to its three
	// rows and Internals takes the rest.
	resRows := m.resourceRows() + 2
	nowRows := topNowRows
	m.showPeaks = false
	m.showFamilyRates = false
	m.showLifetimeTraffic = false
	if m.hasTraffic() {
		nowRows = topNowRowsTraffic
		m.showLifetimeTraffic = true
		_, _, _, _, haveFamilyRates := m.familyRates()
		reserved := resRows + m.internalsReserve(cols[1].H, nowRows, resRows)
		if m.hasExtender() {
			reserved += m.extenderBudget(cols[1].H, nowRows, resRows)
		}
		m.showFamilyRates = haveFamilyRates && cols[1].H >= nowRows+1+reserved
		if m.showFamilyRates {
			nowRows++
		}
	}
	// The peaks block takes three rows from the side column only when the
	// column has them to spare, so the panels below never lose a figure to it.
	peakReserve := resRows + m.internalsReserve(cols[1].H, nowRows, resRows)
	if m.hasExtender() {
		peakReserve += m.extenderBudget(cols[1].H, nowRows, resRows)
	}
	if m.hasTraffic() && m.peaks.watching() && cols[1].H >= nowRows+topPeakRows+peakReserve {
		m.showPeaks = true
		nowRows += topPeakRows
	}
	withExtender := m.hasExtender()
	// The Extender box has priority over Internals: whether the extender is up and
	// listening is what an operator opens top to check, so it never gives way. It
	// gets its full height, or all the room there is, and Resources gives up rows
	// before it is dropped. Internals takes what is left and is left out only when
	// that is below topInternalsRows.
	if withExtender && cols[1].H-nowRows-resRows < topExtenderMinRows {
		resRows = max(cols[1].H-nowRows-topExtenderMinRows, topResourcesMinRows)
	}
	avail := max(cols[1].H-nowRows-resRows, 0)
	// Internals keeps its rows when the column can hold it next to at least a
	// minimum Extender box, so a tall Extender list does not push it out.
	extBudget := max(avail-m.internalsReserve(cols[1].H, nowRows, resRows), 0)
	extRows := 0
	if withExtender && extBudget >= topExtenderMinRows {
		extRows = min(m.extenderRows(), extBudget)
	}
	showExtender := extRows >= topMinBoxRows
	if !showExtender {
		extRows = 0
	}
	withInternals := m.hasInternals() && avail-extRows >= topInternalsRows
	m.nowRows, m.resRows, m.extRows = nowRows, resRows, extRows
	m.showExtender, m.withInternals = showExtender, withInternals
	side := m.splitSide(cols[1])
	box := func(r tui.Rect, name, title string) *tui.Buffer {
		return tui.DrawBox(b.Sub(r), title, th.Frame, th.Border, m.hoverStyle("title:"+name, th.Accent), th.ASCII)
	}

	sr := m.series()
	// [remote chart] The Remote panel takes the bottom of the graph band when
	// it is on and the band can hold both, so the rest of the layout is
	// untouched. See top_remote_panel.go.
	graphArea, remoteArea, showRemote := m.remoteSplit(left[0])
	secondGraphTitle := -1
	if sr.total != nil && graphArea.H >= topTwoGraphsMinRows {
		graphs := tui.SplitRows(graphArea, tui.Flex(1), tui.Flex(1))
		if m.directionHasSamples() {
			// Upload above and download below one center line, filled and
			// shaded, with the peaks labelled: the same chart as the Billable
			// and Total pages.
			m.drawOverviewDirection(b.Sub(graphs[0]), "Billable", "billable", true, sr)
			m.drawOverviewDirection(b.Sub(graphs[1]), "Total traffic", "total", false, sr)
		} else {
			m.drawThroughputBox(b.Sub(graphs[0]), "Billable", sr, sr.billable, sr.scaleB, sr.tailBillable, th.Graph)
			m.drawThroughputBox(b.Sub(graphs[1]), "Total traffic", sr, sr.total, sr.scaleT, sr.tailTotal, th.Accent)
		}
		secondGraphTitle = graphs[1].Y
	} else {
		title := "Throughput"
		if sr.total != nil {
			title = "Billable"
		}
		m.drawThroughputBox(b.Sub(graphArea), title, sr, sr.billable, sr.scaleB, sr.tailBillable, th.Graph)
	}
	if showRemote {
		m.drawRemote(box(remoteArea, "remote", "Traffic"))
		m.recordBox("remote", remoteArea)
	}
	proxiesTitle := "Proxies"
	if _, _, gridOK := m.proxiesGridLayout(max(0, left[1].W-2), max(0, left[1].H-2)); gridOK {
		if m.proxyHeatmapLinked {
			proxiesTitle = "Proxies [Linked]"
		} else if m.proxyHeatmapProbeCoverage {
			proxiesTitle = "Proxies [Probe coverage]"
		} else if m.proxyHeatmapIPv6 {
			proxiesTitle = "Proxies [IPv6]"
		}
	}
	if m.snap != nil {
		if suffix := NotBackYetShort(m.snap.Proxies.SavedUnreached); suffix != "" {
			proxiesTitle += " · " + suffix
		}
		if why := heldWhyCounts(m.snap.Proxies.HeldWhy); why != "" {
			proxiesTitle += " · held: " + why
		}
	}
	m.drawProxies(box(left[1], "proxies", proxiesTitle))
	m.proxyPopupRect = tui.Rect{X: left[1].X + 1, Y: left[1].Y + 1, W: max(0, left[1].W-2), H: max(0, left[1].H-2)}
	m.drawEvents(box(left[2], "events", "Events"))
	nowTitle := "Now"
	if m.snap != nil && m.snap.H3Mode != "" && m.snap.H3Mode != "direct" {
		nowTitle += "  h3:" + m.snap.H3Mode
	}
	m.drawNow(box(side[0], "now", nowTitle))
	m.drawResources(box(side[1], "resources", "Resources"))
	internalsAt := 2
	if showExtender {
		m.extRect = tui.Rect{X: side[2].X + 1, Y: side[2].Y + 1, W: max(0, side[2].W-2), H: max(0, side[2].H-2)}
		m.drawExtender(box(side[2], "extender", "Extender"))
		internalsAt = 3
	}
	if withInternals {
		title := "Internals"
		if m.rt.showing {
			title = "Goroutines"
		}
		m.drawInternals(box(side[internalsAt], "internals", title))
	}

	// Hit regions: every box, its title row, and the dividers between them.
	m.recordBox("graph", left[0])
	if secondGraphTitle >= 0 {
		m.record("title:graph", tui.Rect{X: left[0].X, Y: secondGraphTitle, W: left[0].W, H: 1})
	}
	m.recordBox("proxies", left[1])
	m.recordBox("events", left[2])
	m.recordBox("now", side[0])
	m.recordBox("resources", side[1])
	if showExtender {
		m.recordBox("extender", side[2])
	}
	if withInternals {
		m.recordBox("internals", side[internalsAt])
	}
	// The vertical divider between the main column and the side column.
	m.record("side", tui.Rect{X: cols[1].X, Y: content.Y, W: 1, H: content.H})
	// The horizontal dividers between the boxes of each column.
	m.record("left:proxies", tui.Rect{X: left[0].X, Y: left[1].Y - 1, W: left[0].W, H: 1})
	m.record("left:events", tui.Rect{X: left[0].X, Y: left[2].Y - 1, W: left[0].W, H: 1})
	m.record("side:resources", tui.Rect{X: side[0].X, Y: side[1].Y - 1, W: side[0].W, H: 1})
	if showExtender {
		m.record("side:extender", tui.Rect{X: side[0].X, Y: side[2].Y - 1, W: side[0].W, H: 1})
	}
	if withInternals {
		m.record("side:internals", tui.Rect{X: side[0].X, Y: side[internalsAt].Y - 1, W: side[0].W, H: 1})
	}
	// An operator hovering a divider sees it is draggable.
	m.drawHover(b)
}

// recordBox adds the box and title regions of one drawn panel.
func (m *topModel) recordBox(name string, r tui.Rect) {
	m.record("box:"+name, r)
	m.record("title:"+name, tui.Rect{X: r.X, Y: r.Y, W: r.W, H: 1})
}

func (m *topModel) drawHeader(h *tui.Buffer) {
	th := m.theme
	verdict, lvl := m.verdict()
	flag := ""
	if m.conn == topConnected && m.snap.RestartPending {
		flag = "  RESTART PENDING"
	}
	if m.isSlow() {
		flag += "  SLOW"
		if m.failStreak > 0 {
			flag += " no answer " + tui.Duration(m.now().Sub(m.lastAnswer))
		}
	}
	clock := m.now().Format("15:04:05")
	right := verdict + flag + "    " + clock + " "
	rx := h.Width() - tui.StringWidth(right)
	x := h.Put(verdict, rx, 0, m.style(lvl))
	x = h.Put(flag, x, 0, th.Warn)
	h.Put("    "+clock+" ", x, 0, th.Dim)

	// The node details give way (ellipsis) when the terminal is narrow; the
	// verdict and clock keep their place. The details area is the clickable
	// provider tab, so a click cycles providers.
	left := h.Put(" urnet-tools top", 0, 0, th.Accent)
	if n := len(m.providers); n > 1 {
		m.record("tab:provider", tui.Rect{X: left, Y: 0, W: max(rx-left, 0), H: 1})
	}
	details := "   " + topNodeLabel(m.provider())
	if n := len(m.providers); n > 1 {
		details += fmt.Sprintf(" [%d/%d]", m.cur+1, n)
	}
	if m.snap != nil {
		details += "   " + orDash(m.snap.Version) + "   up " + tui.Duration(time.Duration(m.snap.UptimeSeconds*float64(time.Second)))
	}
	h.Put(tui.Truncate(details, rx-left-1, th.ASCII), left, 0, m.hoverStyle("tab:provider", th.Dim))
}

func (m *topModel) drawFooter(f *tui.Buffer) {
	note := m.discoveryNote
	if note != "" {
		lines := wrapText(note, f.Width(), max(1, f.Height()-1), m.theme.ASCII)
		// A one-line warning shares its row with a compact key line when both
		// fit, so the table keeps every row it had without the warning.
		if len(lines) == 1 {
			keys := m.footerKeys(true)
			if len(note)+1+len(keys) <= f.Width() {
				f.Put(note+" ", 0, 0, m.theme.Warn)
				f.Put(keys, len(note)+1, 0, m.theme.Dim)
				return
			}
		}
		y := 0
		for _, line := range lines {
			f.Put(line, 0, y, m.theme.Warn)
			y++
		}
		if y < f.Height() {
			f.Put(tui.Truncate(m.footerKeys(false), f.Width(), m.theme.ASCII), 0, y, m.theme.Dim)
		}
		return
	}
	hints := m.footerHintsForWidth(f.Width())
	// The drawn line and the hit map come from the same list, so a click lands
	// where the operator sees the label.
	x := 1
	for i, h := range hints {
		if i > 0 {
			x += 3 // the gap between hints
		}
		x = f.Put(h.label, x, 0, m.hoverStyle(h.name, m.theme.Dim))
	}
}

// footerKeys is the key line. compact uses single spaces so a one-line warning
// and the keys can share the footer row without shrinking the table.
func (m *topModel) footerKeys(compact bool) string {
	sep := "   "
	if compact {
		sep = " "
	}
	keys := " q quit"
	if len(m.providers) > 1 {
		keys += sep + "tab provider"
	}
	keys += sep + "? help" + sep + "m menu"
	if m.trafficOK {
		// The graph window is built from the live counters; z keeps the older
		// fifteen second live zoom.
		keys += sep + "w zoom " + topGraphWindowNames[m.winLevel]
	}
	if m.rt.ok && m.rt.gOK && m.hasInternals() {
		keys += sep + "g goroutines"
	}
	keys += sep + "- " + topIntervalText(m.interval) + " +"
	if !compact {
		if m.mouse {
			keys += sep + "M mouse on"
		} else {
			keys += sep + "M mouse off"
		}
	}
	return keys
}

// footerPlan reports how many rows the footer needs and whether a one-line
// warning shares its row with the keys. Sharing is what keeps the table from
// losing a row when a warning appears on a wide layout.
func (m *topModel) footerPlan(width, height int) (int, bool) {
	if m.discoveryNote == "" {
		return 1, false
	}
	lines := wrapText(m.discoveryNote, width, max(1, height-1), m.theme.ASCII)
	if len(lines) == 1 && len(m.discoveryNote)+1+len(m.footerKeys(true)) <= width {
		return 1, true
	}
	return 1 + max(1, len(lines)), false
}

// topIntervalText is 100ms, 250ms, 500ms, 1s, 2s.
func topIntervalText(d time.Duration) string {
	if d%time.Second == 0 {
		return strconv.Itoa(int(d/time.Second)) + "s"
	}
	return strconv.Itoa(int(d/time.Millisecond)) + "ms"
}

// throughputTitle says how much history the graph is showing. It shows what
// the snapshot carried, not a fixed ten minutes, so a provider that only just
// started does not claim a window it does not have.
func (m *topModel) throughputTitle(name string, sr topSeries) string {
	if sr.zoom {
		title := name + ", last " + tui.Duration(topZoomWindow)
		if len(sr.billable) == 0 {
			title += " (collecting)"
		}
		return title
	}
	if m.windowHours > 0 {
		title := name + ", " + windowTitle(m.windowHours)
		if m.conn == topDisconnected {
			title += " (stale)"
		}
		return title
	}
	h := m.history()
	if len(h) == 0 {
		return name
	}
	step := 1.0
	if m.snap.Rate.HistoryIntervalSeconds > 0 {
		step = m.snap.Rate.HistoryIntervalSeconds
	}
	title := name + ", " + tui.Duration(time.Duration(float64(len(h))*step*float64(time.Second)))
	if m.conn == topDisconnected {
		title += " (stale)"
	}
	return title
}

// graphColumns matches DrawGraph's axis and symbol geometry.
func (m *topModel) graphColumns(width int, samples []float64, scale *topScale) int {
	g := tui.Graph{Symbols: m.graph, MirroredTrace: true}
	return g.TraceColumns(width, m.theme.ASCII)
}

func (m *topModel) drawThroughputBox(b *tui.Buffer, title string, sr topSeries, samples []float64, scale *topScale, tail float64, live tui.Style) {
	th := m.theme
	inside := tui.DrawBox(b, m.graphTitle(title, sr, samples, scale, b.Width()-2), th.Frame, th.Border, m.hoverStyle("title:graph", th.Accent), th.ASCII)
	peak := m.drawGraph(inside, sr, samples, scale, tail, live)
	if len(samples) == 0 || inside.Height() == 0 {
		return
	}
	legend := "Cube-root scale"
	room := b.Width() - 4
	if peak > 0 {
		marker := "◆"
		if th.ASCII || m.graph == tui.GraphTTY {
			marker = "^"
		}
		legend += "  " + marker + " peak"
		// Window columns keep their highest reading, so this value is also the
		// value of the marked point.
		if value := " " + tui.RateShort(peak); sr.window && tui.StringWidth(legend+value) <= room {
			legend += value
		}
	}
	if tui.StringWidth(legend) > room {
		legend = "Cube-root scale"
	}
	if tui.StringWidth(legend) <= room {
		b.Put(" "+legend+" ", 1, b.Height()-1, th.Dim)
	}
}

func (m *topModel) graphTitle(name string, sr topSeries, samples []float64, scale *topScale, width int) string {
	if sr.window {
		title := name + ", " + topGraphWindowNames[sr.level]
		if !sr.full {
			if sr.covered < time.Second {
				title += " (collecting)"
			} else {
				title += " (collecting " + tui.Duration(sr.covered) + ")"
			}
		}
		if m.conn == topDisconnected {
			title += " (stale)"
		}
		return title
	}
	if !sr.columns {
		return m.throughputTitle(name, sr)
	}
	n := min(m.graphColumns(width, samples, scale), len(sr.spans))
	if n == 0 {
		return name + " (collecting)"
	}
	var span time.Duration
	for _, d := range sr.spans[len(sr.spans)-n:] {
		span += d
	}
	duration := tui.Duration(span)
	if span > 0 && span < time.Second {
		duration = topIntervalText(span)
	}
	title := name + ", " + duration
	if m.conn == topDisconnected {
		title += " (stale)"
	}
	return title
}

// drawGraph draws one rate series. sr.anchor is the absolute index of the newest
// sample (zero when unknown), which keeps completed columns still while the
// graph scrolls; the live rate is the tail, its own newest column. scale holds
// the axis steady: it never sits below what the series needs, and only comes
// down after the peak has stayed low for a while.
func (m *topModel) drawGraph(b *tui.Buffer, sr topSeries, samples []float64, scale *topScale, tail float64, live tui.Style) float64 {
	th := m.theme
	if len(samples) == 0 {
		msg := "waiting for the provider"
		if sr.zoom {
			msg = "collecting live readings"
		}
		if sr.window {
			msg = "collecting readings"
		}
		if m.conn == topDisconnected {
			msg = "no data: " + m.lastErr
		}
		m.drawWatermark(b, 1)
		b.Put(tui.Truncate(msg, b.Width(), th.ASCII), 0, 0, th.Dim)
		return 0
	}
	style := live
	if m.conn == topDisconnected {
		style = th.Dim
	}
	hold := topScaleHold
	if sr.window {
		// A window is placed on a time axis of the plot's own width: readings
		// become step bars when they are fewer than the columns, and the
		// highest reading in each column wins when they are more.
		window := topGraphWindows[sr.level]
		samples = spreadSeries(sr.at, sr.spans, samples, sr.anchor, window, m.graphColumns(b.Width(), samples, scale))
		hold = min(hold, window)
		// The spread series is already one value per column on its own time
		// axis. The graph must not bucket it again on an absolute index: the
		// anchor here is a nanosecond time, which loses its precision as a
		// float64 sample index and folded the whole window into one column.
		sr.anchor, sr.capacity, sr.live = 0, len(samples), false
	} else if sr.columns {
		n := min(m.graphColumns(b.Width(), samples, scale), len(samples))
		if sr.live && n > 0 {
			n = min(m.graphColumns(b.Width(), samples, scale)-1, len(samples))
		}
		samples = samples[len(samples)-n:]
		sr.anchor, sr.capacity = 0, len(samples)
	}
	peak := seriesPeak(samples)
	if sr.live && tail > peak {
		peak = tail
	}
	top := 0.0
	if scale != nil {
		top = scale.updateHold(peak, m.now(), !tui.DecimalUnits(), hold)
	}
	if p := tui.NiceCeil(peak, !tui.DecimalUnits()); p > top {
		top = p
	}
	tui.DrawGraph(b, tui.Graph{
		Samples: samples, Binary: !tui.DecimalUnits(), Format: tui.RateShort, Style: style, AxisStyle: th.Dim,
		Anchor: sr.anchor, Capacity: sr.capacity, Tail: tail, HasTail: sr.live, Max: top, Symbols: m.graph, MirroredTrace: true,
	}, th.ASCII)
	return peak
}

// hasTraffic reports whether the provider sends billable-versus-total figures.
func (m *topModel) hasTraffic() bool {
	return m.snap != nil && m.snap.Traffic != nil
}

// proxiesRows is the height of the Proxies panel: one line for a small pool
// (a direct-only node has none or one), four bars for a real one. The rows this
// gives back go to the graphs.
func (m *topModel) proxiesRows() int {
	if m.snap != nil {
		p := m.snap.Proxies
		if p.Up+p.Degraded+p.Connecting+p.Dead+p.Held <= topProxiesCompactMax {
			return topProxiesCompactRows
		}
	}
	return topProxiesRows
}

// hasProxyGridData reports whether the provider answered proxy_cells with a
// non-empty grid. Without it the heatmap cannot draw and the panel keeps the
// bars (a provider that predates the command, or a direct-only node).
func (m *topModel) hasProxyGridData() bool {
	return len(m.proxyCells) > 0
}

// proxiesBoxMode reports how the Proxies box of h rows by w cols should be
// drawn: proxyBoxGrid (compact legend plus the heatmap grid) or proxyBoxBars
// (the classic four bars). The box must be tall and wide enough for the grid
// to read; anything smaller keeps the bars.
func proxiesBoxMode(h, w int) int {
	if h >= proxyGridMinH && w >= proxyGridMinW {
		return proxyBoxGrid
	}
	return proxyBoxBars
}

// The two Proxies panel modes.
const (
	proxyBoxBars = iota
	proxyBoxGrid
)

// eventsRows is the height of the Events panel: its content, at least one row
// (which says there are none) and at most topEventsMax.
func (m *topModel) eventsRows() int {
	views := collapseEvents(filterEvents(m.sortedEvents(), m.eventFilter))
	return 2 + min(max(len(views), topEventsMin), topEventsMax)
}

// proxyScanSummary is the capability scan state as one compact phrase, for a
// panel that draws no proxy cells and so has no other place to show it.
func proxyScanSummary(scan *SnapshotProxyScan, direct *SnapshotDirectCapability) string {
	parts := make([]string, 0, 2)
	if scan != nil {
		switch {
		case scan.Running:
			parts = append(parts, fmt.Sprintf("scan %d/%d", scan.Checked, scan.Total))
		case scan.Reason != "":
			parts = append(parts, "scan "+scan.Reason)
		}
	}
	if direct != nil {
		segs := make([]string, 0, 2)
		if direct.UDP != "" {
			segs = append(segs, "udp "+direct.UDP)
		}
		if direct.IPv6 != "" {
			segs = append(segs, "ipv6 "+direct.IPv6)
		}
		if len(segs) > 0 {
			parts = append(parts, "direct "+strings.Join(segs, " "))
		}
	}
	return strings.Join(parts, " · ")
}

// drawProxiesCompact is the one-line pool summary: every state with its count,
// a zero dimmed so the states that matter stand out.
func (m *topModel) drawProxiesCompact(b *tui.Buffer) {
	th := m.theme
	p := m.snap.Proxies
	if p.Up+p.Degraded+p.Connecting+p.Dead+p.Held == 0 {
		// With no proxy cells there is no heatmap, and this line is the only
		// place the panel can report the scan and the native result.
		line := "no proxies: direct only"
		if summary := proxyScanSummary(p.Scan, p.Direct); summary != "" {
			line += " · " + summary
		}
		b.Put(tui.Truncate(line, b.Width(), th.ASCII), 0, 0, th.Dim)
		return
	}
	pool := proxyPoolBreakdown(p)
	connectedStyle := th.OK
	if pool.Connected == 0 {
		connectedStyle = th.Dim
	}
	x := b.Put(pool.ConnectedLine(), 0, 0, connectedStyle)
	if line := pool.NotConnectedLine(); line != "" {
		style := th.Dim
		if p.Degraded > 0 || p.Dead > 0 {
			style = th.Warn
		}
		x = b.Put("   ", x, 0, tui.Style{})
		b.Put(line, x, 0, style)
	}
}

func (m *topModel) proxiesGridLayout(innerW, innerH int) (gridH, footerRows int, ok bool) {
	if m.snap == nil || innerH < topProxiesRows-2 {
		return 0, 0, false
	}
	gridH = innerH
	// The IPv6 layer asks for two footer rows under the grid on a tall box.
	// A short box keeps the rows for the grid and shows the layer legend only.
	if m.proxyHeatmapIPv6 && gridH >= minProxyIPv6FooterRows {
		footerRows = 2
	}
	if !m.hasProxyGridData() || proxiesBoxMode(gridH-footerRows, innerW) != proxyBoxGrid {
		return 0, 0, false
	}
	return gridH, footerRows, true
}

func (m *topModel) drawProxies(b *tui.Buffer) {
	th := m.theme
	if m.snap == nil {
		b.Put("no data", 0, 0, th.Dim)
		return
	}
	if b.Height() < topProxiesRows-2 {
		m.drawProxiesCompact(b)
		return
	}
	// Grid mode: the provider feeds proxy_cells and the box is tall enough.
	if gridH, footerRows, ok := m.proxiesGridLayout(b.Width(), b.Height()); ok {
		m.heatmapVisible = true
		scanRunning := m.snap != nil && m.snap.Proxies.Scan != nil && m.snap.Proxies.Scan.Running
		if m.proxyHeatmapLinked && !scanRunning {
			m.drawProxyLinkedMaps(b)
			return
		}
		if m.proxyHeatmapProbeCoverage && !scanRunning {
			m.drawProbeCoverage(b, true)
			return
		}
		if footerRows == 0 {
			m.drawProxyHeatmap(b)
		} else {
			m.drawProxyHeatmap(b.Sub(tui.Rect{W: b.Width(), H: gridH - footerRows}))
			m.drawIPv6LayerFooter(b, gridH-footerRows)
		}
		return
	}
	if m.proxyHeatmapProbeCoverage {
		m.heatmapVisible = false
		m.drawProbeCoverage(b, false)
		return
	}
	p := m.snap.Proxies
	total := p.Up + p.Degraded + p.Connecting + p.Dead + p.Held
	bars := []struct {
		label string
		n     int
		fill  tui.Style
	}{
		{"connected", p.Up, th.OK}, {"connecting", p.Connecting, th.Dim},
		{"dropped", p.Degraded, th.Warn}, {"dead", p.Dead, th.Bad},
	}
	if p.Held > 0 {
		bars = append(bars, struct {
			label string
			n     int
			fill  tui.Style
		}{"held", p.Held, th.Dim})
	}
	for i, bar := range bars {
		frac := 0.0
		if total > 0 {
			frac = float64(bar.n) / float64(total)
		}
		tui.DrawBar(b.Sub(tui.Rect{Y: i, W: b.Width(), H: 1}), tui.Bar{
			Label: bar.label, LabelWidth: 10, Value: strconv.Itoa(bar.n), Frac: frac,
			LabelStyle: th.Dim, Fill: bar.fill, Empty: th.Dim,
		}, th.ASCII)
	}
}

func (m *topModel) drawEvents(b *tui.Buffer) {
	th := m.theme
	now := m.now()
	m.eventHeight = b.Height()
	if len(m.events) == 0 {
		b.Put("no events yet", 0, 0, th.Dim)
		return
	}
	views := collapseEvents(filterEvents(m.sortedEvents(), m.eventFilter))
	if len(views) == 0 {
		b.Put("no events match filter", 0, 0, th.Dim)
		m.eventScroll = 0
		return
	}
	m.eventScroll = min(m.eventScroll, max(0, len(views)-b.Height()))
	start := m.eventScroll
	for i, v := range views {
		if i < start {
			continue
		}
		if i-start >= b.Height() {
			break
		}
		y := i - start
		x := b.Put(eventTime(v.At, now, m.eventZoom)+" ", 0, y, th.Dim)
		x = b.Put(string(eventIcon(v.Level, th))+" ", x, y, m.style(v.Level))
		text := v.Text
		if v.Count > 1 {
			text += "  x" + strconv.Itoa(v.Count)
		}
		b.Put(tui.Truncate(text, b.Width()-x, th.ASCII), x, y, m.style(v.Level))
	}
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// kv draws "key   value" on row y with a fixed key column.
func (m *topModel) kv(b *tui.Buffer, y int, key, value string, valueStyle tui.Style) {
	m.kvAt(b, topKeyColumn, y, key, value, valueStyle)
}

// kvAt is kv with the value starting at column col, so a panel's plain rows
// line up with the labels of the bars beside them. Long values keep both ends
// and join them with an ellipsis so addresses and units stay readable.
func (m *topModel) kvAt(b *tui.Buffer, col, y int, key, value string, valueStyle tui.Style) {
	b.Put(key, 0, y, m.theme.Dim)
	b.Put(tui.TruncateMiddle(value, b.Width()-col, m.theme.ASCII), col, y, valueStyle)
}

// kvFamilyRow draws one indented IP family row ("  ipv4", "  ipv6" or the
// "  live" pair under the session byte totals) with its value right-aligned in a
// column of width valColW starting at topKeyColumn, and an optional
// whole-number share right-aligned to the box's right edge. The percent is
// omitted when it would not fit with at least one space after the value, and
// the value is never truncated.
func (m *topModel) kvFamilyRow(b *tui.Buffer, y int, key, value, pct string, valColW int, valueStyle tui.Style) {
	b.Put(key, 0, y, m.theme.Dim)
	avail := b.Width() - topKeyColumn
	if avail <= 0 {
		return
	}
	valW := tui.StringWidth(value)
	effColW := min(valColW, avail)
	valX := topKeyColumn + max(0, effColW-valW)
	b.Put(value, valX, y, valueStyle)
	if pct == "" {
		return
	}
	pctW := tui.StringWidth(pct)
	pctX := b.Width() - pctW
	if pctX >= valX+valW+1 {
		b.Put(pct, pctX, y, valueStyle)
	}
}

// familyRowKeys names the two rows of a split. The byte split under the
// session totals is labelled live, because its figures are the live proxies'
// sums and its shares are of those sums, not of the session total above it.
type familyRowKeys struct {
	v4, v6 string
}

var (
	familyRateRowKeys = familyRowKeys{v4: "  ipv4", v6: "  ipv6"}
	familyLiveRowKeys = familyRowKeys{v4: "  live v4", v6: "  live v6"}
)

// kvFamilySplit draws the v4 and v6 rows under a parent figure, aligning both
// values to the right edge of the widest figure in the group and showing each
// family's share of their sum using the same rounding as familyShare.
func (m *topModel) kvFamilySplit(b *tui.Buffer, y int, parentText string, v4, v6 float64, keys familyRowKeys, format func(float64) string, v4Style, v6Style tui.Style) int {
	v4Text, v6Text := format(v4), format(v6)
	valColW := max(tui.StringWidth(parentText), max(tui.StringWidth(v4Text), tui.StringWidth(v6Text)))
	v4Pct, v6Pct := "", ""
	if p4, p6, idle := familyShare(v4, v6); !idle {
		v4Pct = fmt.Sprintf("%d%%", p4)
		v6Pct = fmt.Sprintf("%d%%", p6)
		maxPctW := max(tui.StringWidth(v4Pct), tui.StringWidth(v6Pct))
		if b.Width()-maxPctW < topKeyColumn+valColW+1 {
			v4Pct, v6Pct = "", ""
		}
	}
	m.kvFamilyRow(b, y, keys.v4, v4Text, v4Pct, valColW, v4Style)
	m.kvFamilyRow(b, y+1, keys.v6, v6Text, v6Pct, valColW, v6Style)
	return y + 2
}

// familyShare is the whole-percentage split of two byte figures. idle reports
// a window with no traffic at all, which has no share to state. The two
// percentages always sum to 100: IPv6 takes the remainder, so rounding cannot
// leave the pair at 99 or 101.
func familyShare(v4, v6 float64) (v4pct, v6pct int, idle bool) {
	total := v4 + v6
	if !(total > 0) {
		return 0, 0, true
	}
	pct := int(math.Round(v4 / total * 100))
	pct = min(max(pct, 0), 100)
	return pct, 100 - pct, false
}

// familyPalette is the pair of row colours: the light green the other panels
// use for bytes for IPv4, and the URnetwork blue for IPv6. A theme with neither
// colour nor attributes leaves both styles empty and the row labels tell the
// pair apart. The colourblind theme uses its own two roles so the pair stays
// distinguishable.
func familyPalette(th tui.Theme) (v4, v6 tui.Style) {
	if th.ASCII {
		return tui.Style{}, tui.Style{}
	}
	if th.Name == "colorblind" {
		return th.OK, th.Accent
	}
	return tui.Style{FG: tui.Xterm(120)}, tui.Style{FG: tui.RGB(0x00, 0x99, 0xFF)}
}

func (m *topModel) drawNow(b *tui.Buffer) {
	th := m.theme
	s := m.snap
	if s == nil {
		if !m.hasExtender() {
			b.Put("no data", 0, 0, th.Dim)
			return
		}
		p := m.provider()
		y := 0
		row := func(key, value string, style tui.Style) {
			if y < b.Height() {
				m.kv(b, y, key, value, style)
				y++
			}
		}
		statusVal := "socket offline"
		if !p.Running {
			statusVal = "stopped"
		}
		row("status", statusVal, th.Warn)
		if p.Unit != "" {
			row("unit", p.Unit, th.Dim)
		}
		if p.PID > 0 {
			row("pid", strconv.Itoa(p.PID), th.Dim)
		}
		if p.User != "" {
			row("user", p.User, th.Dim)
		}
		if p.Network != "" {
			row("network", p.Network, th.Dim)
		}
		if p.StateDir != "" {
			row("state-dir", p.StateDir, th.Dim)
		}
		return
	}
	stale := m.conn == topDisconnected
	rates := m.rates()
	rateStyle := func(v float64) tui.Style {
		if stale || v <= 0 {
			return th.Dim
		}
		return th.OK
	}
	v4Base, v6Base := familyPalette(th)
	familyStyle := func(v float64, base tui.Style) tui.Style {
		if stale || v <= 0 {
			return th.Dim
		}
		return base
	}
	y := 0
	row := func(key, value string, style tui.Style) {
		m.kv(b, y, key, value, style)
		y++
	}
	if tr := s.Traffic; tr != nil {
		short := func(v float64) string {
			return strings.ReplaceAll(strings.ReplaceAll(strings.TrimSuffix(tui.RateShort(v), "/s"), "iB", ""), " ", "")
		}
		billNow, totalNow := tui.Rate(rates.billable), tui.Rate(rates.total)
		b1, b5 := short(s.Rate.Avg1mBps), short(s.Rate.Avg5mBps)
		t1, t5 := short(tr.TotalAvg1mBps), short(tr.TotalAvg5mBps)
		nowWidth := max(tui.StringWidth(billNow), tui.StringWidth(totalNow))
		oneWidth := max(2, max(tui.StringWidth(b1), tui.StringWidth(t1)))
		fiveWidth := max(2, max(tui.StringWidth(b5), tui.StringWidth(t5)))
		base := 10 + nowWidth
		showOne := base+1+oneWidth <= b.Width()
		showFive := showOne && base+1+oneWidth+1+fiveWidth <= b.Width()
		putRight := func(text string, right int, style tui.Style) {
			b.Put(text, max(0, right-tui.StringWidth(text)), y, style)
		}
		b.Put("RATE", 0, y, th.Dim)
		putRight("now", base, th.Dim)
		if showOne {
			putRight("1m", base+1+oneWidth, th.Dim)
		}
		if showFive {
			putRight("5m", base+1+oneWidth+1+fiveWidth, th.Dim)
		}
		y++
		rateRow := func(label, now, one, five string, style tui.Style) {
			b.Put(label, 1, y, th.Dim)
			putRight(now, base, style)
			if showOne {
				putRight(one, base+1+oneWidth, style)
			}
			if showFive {
				putRight(five, base+1+oneWidth+1+fiveWidth, style)
			}
			y++
		}
		rateRow("billable", billNow, b1, b5, rateStyle(rates.billable))
		rateRow("total", totalNow, t1, t5, tui.Style{})
		v4, v6, _, _, have := m.familyRates()
		if m.showFamilyRates && have {
			p4, p6, _ := familyShare(v4, v6)
			b.Put(" family", 0, y, th.Dim)
			x := b.Put(fmt.Sprintf("v4 %d%%", p4), 10, y, familyStyle(v4, v4Base))
			b.Put(fmt.Sprintf(" v6 %d%%", p6), x, y, familyStyle(v6, v6Base))
			y++
		}
		y++
		byteValue := func(v *uint64) string {
			if v == nil {
				return "-"
			}
			return short(float64(*v))
		}
		sessionWidth := max(7, max(tui.StringWidth(short(float64(tr.BillableBytes))), tui.StringWidth(short(float64(tr.TotalBytes)))))
		lifetimeWidth := max(8, max(tui.StringWidth(byteValue(tr.LifetimeBillableBytes)), tui.StringWidth(byteValue(tr.LifetimeTotalBytes))))
		sessionEnd := 10 + sessionWidth
		lifetimeEnd := sessionEnd + 1 + lifetimeWidth
		b.Put("BYTES", 0, y, th.Dim)
		heading := "session"
		if tr.DirectSession == nil {
			heading = "counter"
		}
		putRight(heading, sessionEnd, th.Dim)
		if m.showLifetimeTraffic {
			putRight("lifetime", lifetimeEnd, th.Dim)
		}
		y++
		byteRow := func(label string, session uint64, lifetime *uint64) {
			b.Put(label, 1, y, th.Dim)
			putRight(short(float64(session)), sessionEnd, tui.Style{})
			if m.showLifetimeTraffic {
				putRight(byteValue(lifetime), lifetimeEnd, tui.Style{})
			}
			y++
		}
		byteRow("billable", tr.BillableBytes, tr.LifetimeBillableBytes)
		byteRow("moved", tr.TotalBytes, tr.LifetimeTotalBytes)
		if m.showLifetimeTraffic && tr.LifetimeTotalBytes != nil {
			b.Put(trafficStartLine(tr), 0, y, th.Dim)
		}
		y++
		if m.showPeaks {
			m.drawPeaks(b, y)
			y += topPeakRows
		}
	} else {
		row("current", tui.Rate(rates.billable), rateStyle(rates.billable))
		row("1m avg", tui.Rate(s.Rate.Avg1mBps), tui.Style{})
		row("5m avg", tui.Rate(s.Rate.Avg5mBps), tui.Style{})
	}
	row("clients", strconv.Itoa(s.Clients), tui.Style{})
	if m.showEncryption {
		lines := encryptionPopupLines(s, b.Width(), th.ASCII)
		for i, ln := range lines {
			if y >= b.Height() {
				break
			}
			style := tui.Style{}
			switch {
			case i == 0:
				style = th.Accent
			case i > len(encryptionRows(s)):
				style = th.Dim
			}
			b.Put(tui.Truncate(ln, b.Width(), th.ASCII), 0, y, style)
			y++
		}
	} else {
		// The counts are never cut: a narrow panel first closes the gap after
		// the label, then drops the label, which the three words make plain.
		counts := fmt.Sprintf("pqe %d cl %d tls %s", s.Sessions.PQE, s.Sessions.Classical, encryptionShortCount(s))
		switch {
		case topKeyColumn+tui.StringWidth(counts) <= b.Width():
			row("sessions", counts, tui.Style{})
		case len("sessions ")+tui.StringWidth(counts) <= b.Width():
			b.Put("sessions", 0, y, th.Dim)
			b.Put(counts, len("sessions "), y, tui.Style{})
			y++
		default:
			b.Put(tui.Truncate(counts, b.Width(), th.ASCII), 0, y, tui.Style{})
			y++
		}
	}
	tui.DrawBar(b.Sub(tui.Rect{Y: y, W: b.Width(), H: 1}), tui.Bar{
		Label: "pressure", LabelWidth: topKeyColumn - 1, Value: fmt.Sprintf("%.2f", s.Pressure), Frac: s.Pressure,
		LabelStyle: th.Dim, Fill: th.Level(s.Pressure, 0.7, 0.9), Empty: th.Dim,
	}, th.ASCII)
	y++
	if s.RestartPending {
		b.Put("RESTART PENDING", 0, y, th.Warn)
	}
	y++ // the row stays reserved so the reason below does not jump when it appears
	// The reason can be a whole sentence; wrap it onto the rows left.
	if _, text, ok := s.whyRow(); ok {
		for i, ln := range wrapText(text, b.Width(), 2, th.ASCII) {
			b.Put(ln, 0, y+i, th.Warn)
		}
	}
}

// resourceRows is how many rows drawResources fills, so its box can fit them.
// It mirrors drawResources's conditions, one row per figure the platform gave.
func (m *topModel) resourceRows() int {
	if m.snap == nil {
		return 1 // "no data"
	}
	r := m.snap.Resources
	n := 0
	if (r.MemLimitBytes != nil && *r.MemLimitBytes > 0) || r.HeapInuseBytes > 0 {
		n++
	}
	if r.OpenFDs != nil {
		n++
	}
	if r.CPUSeconds != nil {
		n++
	}
	if r.RSSBytes != nil {
		n++
	}
	if r.Goroutines > 0 && !m.hasInternals() {
		n++
	}
	return max(n, 1)
}

func (m *topModel) drawResources(b *tui.Buffer) {
	th := m.theme
	if m.snap == nil {
		if !m.hasExtender() {
			b.Put("no data", 0, 0, th.Dim)
			return
		}
		p := m.provider()
		if p.PID > 0 {
			m.kvAt(b, 6, 0, "pid", strconv.Itoa(p.PID), th.Dim)
		} else {
			b.Put("socket offline", 0, 0, th.Dim)
		}
		return
	}
	r := m.snap.Resources
	// Bars and plain rows share one label column, sized for "heap" plus a gap.
	const col = 6
	bar := func(y int, label, value string, frac float64) {
		tui.DrawBar(b.Sub(tui.Rect{Y: y, W: b.Width(), H: 1}), tui.Bar{
			Label: label, LabelWidth: col - 1, Value: value, Frac: frac,
			LabelStyle: th.Dim, Fill: th.Level(frac, 0.7, 0.9), Empty: th.Dim,
		}, th.ASCII)
	}
	y := 0
	// Fields the platform could not supply are left out, not drawn as zero.
	switch {
	case r.MemLimitBytes != nil && *r.MemLimitBytes > 0:
		bar(y, "heap", topBytesPair(float64(r.HeapInuseBytes), float64(*r.MemLimitBytes)),
			float64(r.HeapInuseBytes)/float64(*r.MemLimitBytes))
		y++
	case r.HeapInuseBytes > 0:
		m.kvAt(b, col, y, "heap", tui.Bytes(float64(r.HeapInuseBytes)), tui.Style{})
		y++
	}
	switch {
	case r.OpenFDs != nil && r.FDLimit != nil && *r.FDLimit > 0:
		bar(y, "fds", fmt.Sprintf("%d/%d", *r.OpenFDs, *r.FDLimit), float64(*r.OpenFDs)/float64(*r.FDLimit))
		y++
	case r.OpenFDs != nil:
		m.kvAt(b, col, y, "fds", strconv.Itoa(*r.OpenFDs), tui.Style{})
		y++
	}
	if r.CPUSeconds != nil {
		// 100% is one core. The load shows once two readings are in.
		if len(m.cpu.hist) == 0 {
			m.kvAt(b, col, y, "cpu", "...", th.Dim)
		} else {
			pct := fmt.Sprintf("%.0f%%", m.cpu.load*100)
			m.kvAt(b, col, y, "cpu", pct, tui.Style{})
			if room := b.Width() - col - len(pct) - 1; room >= 4 && len(m.cpu.hist) > 1 {
				vals := make([]uint64, len(m.cpu.hist))
				for i, v := range m.cpu.hist {
					vals[i] = uint64(max(v*1000, 0))
				}
				b.Put(tui.Spark(vals, min(room, 16), th.ASCII), col+len(pct)+1, y, th.Graph)
			}
		}
		y++
	}
	if r.RSSBytes != nil {
		rss := tui.Bytes(float64(*r.RSSBytes))
		m.kvAt(b, col, y, "rss", rss, tui.Style{})
		// The trend after the figure, scaled from the history's own low so a
		// slow climb shows as a slope and a flat process as a flat line.
		if room := b.Width() - col - len(rss) - 1; room >= 4 && len(m.rssHist) > 1 {
			lo := m.rssHist[0]
			for _, v := range m.rssHist {
				lo = min(lo, v)
			}
			vals := make([]uint64, len(m.rssHist))
			for i, v := range m.rssHist {
				vals[i] = uint64(max(v-lo, 0))
			}
			b.Put(tui.Spark(vals, min(room, 16), th.ASCII), col+len(rss)+1, y, th.Graph)
		}
		y++
	}
	if r.Goroutines > 0 && !m.hasInternals() {
		m.kvAt(b, col, y, "gor", strconv.Itoa(r.Goroutines), tui.Style{})
	}
}

// drawInternals is the runtime panel: what the Go runtime says about the
// provider process. Goroutines lead, with their trend; the rest is heap, GC and
// scheduler figures. With g pressed it lists where the goroutines are parked.
func (m *topModel) drawInternals(b *tui.Buffer) {
	th := m.theme
	r := &m.rt
	if r.showing {
		m.drawGoroutineGroups(b)
		return
	}
	in := r.cur
	if in == nil {
		b.Put("no data", 0, 0, th.Dim)
		return
	}
	const col = 8
	y := 0
	row := func(key, value string, style tui.Style) {
		m.kvAt(b, col, y, key, value, style)
		y++
	}
	// The trend fits what is left of the row after the count.
	gor := strconv.FormatUint(in.Goroutines, 10)
	m.kvAt(b, col, y, "gor", gor, tui.Style{})
	if room := b.Width() - col - len(gor) - 1; room >= 4 && len(r.gor) > 1 {
		// Scaled from the window's own minimum: a count that moves between 1000
		// and 1170 would otherwise read as a flat line at the top.
		lo := r.gor[0]
		for _, v := range r.gor {
			lo = min(lo, v)
		}
		history := r.gor
		if m.interval <= time.Second && len(history) > min(room, 12) {
			history = history[len(history)-min(room, 12):]
		}
		vals := make([]uint64, len(history))
		for i, v := range history {
			vals[i] = uint64(max(v-lo, 0))
		}
		b.Put(tui.Spark(vals, min(room, 12), th.ASCII), col+len(gor)+1, y, th.Graph)
	}
	y++
	row("objects", tui.Bytes(float64(in.HeapObjectsBytes)), tui.Style{})
	row("stacks", tui.Bytes(float64(in.HeapStacksBytes)), tui.Style{})
	if in.HeapGoalBytes > 0 {
		row("goal", tui.Bytes(float64(in.HeapGoalBytes)), th.Dim)
	}
	if v, ok := r.internalsRate(func(n *NodeInternals) uint64 { return n.AllocBytes }); ok {
		row("alloc", tui.Rate(v), tui.Style{})
	}
	// The pause and latency quantiles are only figures once a full window
	// completes; before that the provider reports IntervalSeconds 0 and p99
	// 0.0, which would read as a real measurement. Show a placeholder instead.
	ready := in.IntervalSeconds > 0
	if v, ok := r.internalsRate(func(n *NodeInternals) uint64 { return n.GCCycles }); ok {
		p99 := "--"
		if ready {
			p99 = topMillis(in.GCPauseP99Ms)
		}
		row("gc", fmt.Sprintf("%.0f/min p99 %s", v*60, p99), tui.Style{})
	}
	row("gc cpu", fmt.Sprintf("%.1f%%", in.GCCPUFraction*100), m.style(topLevelFor(in.GCCPUFraction, 0.10, 0.25)))
	sched := "--"
	if ready {
		sched = topMillis(in.SchedLatP99Ms)
	}
	row("sched", "p99 "+sched, m.style(topLevelFor(in.SchedLatP99Ms, 10, 50)))
	// The transport split, once the provider has run H3. Both rows are drawn
	// only when the box that is left can hold them: on a terminal where the
	// panel fits its runtime figures but not these two, the panel keeps the
	// figures instead of vanishing whole.
	if t := in.Transport; t != nil && y+2 <= b.Height() {
		share := "--"
		if t.H3TxSharePercent >= 0 {
			share = fmt.Sprintf("%d%%", t.H3TxSharePercent)
		}
		// Colour on the state an operator can act on. Drops are cumulative for
		// the life of the process, so thresholding them would latch this row
		// yellow after a single drop ever while H3 sat connected, and would show
		// nothing for H3 sitting down with a clean drop count.
		level := topInfo
		if t.H3Up <= 0 {
			level = topWarn
		}
		row("h3", fmt.Sprintf("up %d tx %s drops %d", t.H3Up, share, t.H3Drops), m.style(level))
		row("h3/all", topBytePair(t.H3BytesTx, t.TxBytesTotal()), th.Dim)
	}
}

// topBytePair renders "one/all" in one unit, e.g. "12.3/57.0 GiB". The h3/all
// row reads it as how much of all outbound payload one mode carried. The unit
// follows the larger side and the binary or decimal choice of the u key, so a
// long-running node stays inside the panel at TiB scale instead of truncating
// the unit off the end of the value.
func topBytePair(one, all uint64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	if tui.DecimalUnits() {
		units = []string{"B", "kB", "MB", "GB", "TB"}
	}
	base := tui.UnitBase()
	unit, scale := units[0], float64(1)
	for i := 1; i < len(units); i++ {
		next := scale * base
		if float64(all) < next {
			break
		}
		scale, unit = next, units[i]
	}
	return fmt.Sprintf("%.1f/%.1f %s", float64(one)/scale, float64(all)/scale, unit)
}

// topLevelFor is topWarn past warn and topBad past bad, else no color.
func topLevelFor(v, warn, bad float64) topLevel {
	switch {
	case v >= bad:
		return topBad
	case v >= warn:
		return topWarn
	}
	return topInfo
}

// topMillis is "0.4ms", "12ms" or "1.2s".
func topMillis(ms float64) string {
	switch {
	case ms >= 1000:
		return fmt.Sprintf("%.1fs", ms/1000)
	case ms >= 10:
		return fmt.Sprintf("%.0fms", ms)
	}
	return fmt.Sprintf("%.1fms", ms)
}

// drawGoroutineGroups lists where the goroutines are parked, largest first.
func (m *topModel) drawGoroutineGroups(b *tui.Buffer) {
	th := m.theme
	g := m.rt.groups
	if g == nil {
		b.Put("collecting the goroutine profile", 0, 0, th.Dim)
		return
	}
	b.Put(tui.Truncate(fmt.Sprintf("%d total", g.Total), b.Width(), th.ASCII), 0, 0, th.Dim)
	const countW = 7
	// The wheel moves the window down the list; the largest group stays on top.
	m.gorHeight = max(b.Height()-1, 0)
	m.gorScroll = min(m.gorScroll, max(0, len(g.Groups)-m.gorHeight))
	start := m.gorScroll
	for i, grp := range g.Groups[start:] {
		y := i + 1
		if y >= b.Height() {
			break
		}
		cnt := strconv.Itoa(grp.Count)
		b.Put(cnt, max(countW-len(cnt), 0), y, tui.Style{})
		b.Put(tui.Truncate(shortFunc(grp.Func), b.Width()-countW-1, th.ASCII), countW+1, y, th.Dim)
	}
}

// topBytesPair is "1.8/4.0 GiB": both numbers in the unit of the limit, so the
// pair stays short enough for a bar's value column. The unit follows the
// binary or decimal choice of the u key.
func topBytesPair(used, limit float64) string {
	base, mega, giga := tui.UnitBase(), "MiB", "GiB"
	if tui.DecimalUnits() {
		mega, giga = "MB", "GB"
	}
	if limit >= base*base*base {
		return fmt.Sprintf("%.1f/%.1f %s", used/(base*base*base), limit/(base*base*base), giga)
	}
	return fmt.Sprintf("%.0f/%.0f %s", used/(base*base), limit/(base*base), mega)
}

// extenderLine is one key/value row of the Extender box.
type extenderLine struct {
	key, value string
	style      tui.Style
}

// extenderLines is every row the Extender box can show for the current
// reading, in priority order (addresses before counters), so the box height
// and its content come from one place and cannot disagree.
func (m *topModel) extenderLines() []extenderLine {
	return m.extenderLinesFor(-1)
}

// extenderLinesFor is extenderLines for a box that can show maxRows rows; a
// negative maxRows sizes the list to its content. The ipv4 and ipv6 rows under
// a carrier are optional, and one row is kept for every carrier's total before
// any pair is drawn: a clipped pair hides the split of a carrier that is still
// named, while a clipped total hides a carrier.
func (m *topModel) extenderLinesFor(maxRows int) []extenderLine {
	th := m.theme
	ex := m.extender
	if ex.Source != SourceControlSocket {
		return []extenderLine{{"status", "unavailable", th.Dim}}
	}
	roleStyle := th.OK
	if ex.RoleState == "stopped" || ex.RoleState == "disabled" || ex.RoleState == "unknown" {
		roleStyle = th.Dim
	} else if strings.Contains(ex.RoleState, "refused") || strings.Contains(ex.RoleState, "failed") || ex.RoleState == "revoked" {
		roleStyle = th.Bad
	}
	addr := func(active bool, ip string) string {
		switch {
		case active && ip != "":
			return "up " + ip
		case active:
			return "up"
		case ip != "":
			return "off " + ip
		}
		return "off"
	}
	lines := []extenderLine{
		{"role", ex.RoleState, roleStyle},
		{"listen", strconv.FormatBool(ex.Bound), th.Dim},
		{"ipv4", addr(ex.ActivatedV4, ex.Ipv4), th.Dim},
		{"ipv6", addr(ex.ActivatedV6, ex.Ipv6), th.Dim},
	}
	if ex.DnsPorts != "" {
		lines = append(lines, extenderLine{"dns", ex.DnsPorts, th.Dim})
	}
	ports := ex.Ports
	if len(ports) == 0 && ex.Dns53State != "" {
		p := ExtenderPort{Name: "dns 53"}
		switch ex.Dns53State {
		case "bound":
			p.Up = true
		case "disabled":
			p.Disabled = true
		default:
			p.Reason = ex.Dns53State
		}
		ports = []ExtenderPort{p}
	}
	seen53 := false
	for _, port := range ports {
		if port.Name == "dns 53" || port.Name == "udp 53" {
			seen53 = true
			value, style := "bound", th.OK
			if port.Disabled {
				value, style = "off by setting", th.Dim
			} else if !port.Up {
				value, style = "DOWN", th.Warn
				if text, informational := extenderPortReasonText(port.Reason); text != "" {
					if informational {
						value, style = text, th.Dim
					} else {
						value = "DOWN: " + text
						style = th.Warn
					}
				} else if port.Error != "" {
					value = "DOWN: " + port.Error
					style = th.Warn
				}
			}
			lines = append(lines, extenderLine{"dns 53", value, style})
		}
	}
	if !seen53 && len(ports) > 0 {
		lines = append(lines, extenderLine{"dns 53", "not reported", th.Dim})
	}
	if ex.LastRefusal != "" && ex.LastRefusal != "none" {
		lines = append(lines, extenderLine{"error", ex.LastRefusal, th.Warn})
	}
	if ex.ConnectionCount > 0 {
		lines = append(lines, extenderLine{"conns", strconv.Itoa(ex.ConnectionCount) + " open", th.Dim})
	}
	// The traffic this extender relayed, one row per carrier, in human units: the
	// bytes in from clients and the bytes out to them since the provider started.
	// A carrier that counted any family figures gets the ipv4 and ipv6 rows
	// under it, so an operator can see which family the extender is serving.
	down, up := "↓", "↑"
	if th.ASCII {
		down, up = "v", "^"
	}
	carriers := make([]ExtenderCarrierBytes, 0, len(ex.CarrierBytes))
	for _, c := range ex.CarrierBytes {
		if c.IngressBytes == 0 && c.EgressBytes == 0 && c.LiveConns == 0 {
			continue
		}
		carriers = append(carriers, c)
	}
	for i, c := range carriers {
		lines = append(lines, extenderLine{topCarrierShort(c.Carrier),
			down + tui.Bytes(float64(c.IngressBytes)) + " " + up + tui.Bytes(float64(c.EgressBytes)), th.Dim})
		if c.IngressBytesV4 == 0 && c.EgressBytesV4 == 0 && c.LiveConnsV4 == 0 &&
			c.IngressBytesV6 == 0 && c.EgressBytesV6 == 0 && c.LiveConnsV6 == 0 {
			continue
		}
		// The pair is optional: it is drawn only while the rows left still
		// hold one row for every carrier after this one.
		if 0 <= maxRows && len(lines)+2+len(carriers)-i-1 > maxRows {
			continue
		}
		lines = append(lines, extenderLine{"  ipv4",
			down + tui.Bytes(float64(c.IngressBytesV4)) + " " + up + tui.Bytes(float64(c.EgressBytesV4)), th.Dim})
		lines = append(lines, extenderLine{"  ipv6",
			down + tui.Bytes(float64(c.IngressBytesV6)) + " " + up + tui.Bytes(float64(c.EgressBytesV6)), th.Dim})
		if in, out, _, _ := c.unknownFamily(); in > 0 || out > 0 {
			lines = append(lines, extenderLine{"  other",
				down + tui.Bytes(float64(in)) + " " + up + tui.Bytes(float64(out)) + " family unknown", th.Dim})
		}
	}
	return lines
}

// topCarrierShort is a carrier name that fits the narrow key column of the side box.
func topCarrierShort(carrier string) string {
	return strings.ReplaceAll(carrier, "-", "")
}

// drawCompact is the single-panel view for terminals below topMin.
func (m *topModel) drawCompact(b *tui.Buffer) {
	// The banner keeps its row at the top even here: a terminal too small for
	// the full layout is exactly where the provider stopping at logout is
	// easiest to miss.
	if r := b.Rect(); m.lingerBannerActive() && r.H > 2 {
		band := tui.Rect{X: r.X, Y: r.Y, W: r.W, H: 1}
		m.drawLingerBanner(b.Sub(band), band)
		b = b.Sub(tui.Rect{X: r.X, Y: r.Y + 1, W: r.W, H: r.H - 1})
	}
	th := m.theme
	in := tui.DrawBox(b, "urnet-tools top", th.Frame, th.Border, th.Accent, th.ASCII)
	if in.Height() == 0 {
		return
	}
	verdict, lvl := m.verdict()
	x := in.Put(tui.Truncate(verdict, in.Width(), th.ASCII), 0, 0, m.style(lvl))
	if m.snap != nil && in.Height() > 1 {
		in.Put(" "+tui.Rate(m.rates().billable), x, 0, tui.Style{})
		p := m.snap.Proxies
		pool := proxyPoolBreakdown(p)
		in.Put(tui.Truncate(fmt.Sprintf("clients %d  connected %d/%d", m.snap.Clients, pool.Connected, pool.Connected+pool.NotConnected), in.Width(), th.ASCII), 0, 1, th.Dim)
		if in.Height() > 2 {
			history := m.history()
			if len(m.trafficHistory.billable) > 0 {
				history = m.trafficHistory.billable
			}
			if len(history) > in.Width() {
				history = history[len(history)-in.Width():]
			}
			vals := make([]uint64, len(history))
			for i, v := range history {
				vals[i] = uint64(max(v, 0))
			}
			in.Put(tui.Spark(vals, in.Width(), th.ASCII), 0, 2, th.Graph)
		}
	}
	if m.hasExtender() && in.Height() > 3 {
		in.Put(tui.Truncate(fmt.Sprintf("extender: %s (%s)", m.extender.RoleState, m.extender.Source), in.Width(), th.ASCII), 0, in.Height()-2, th.Dim)
	}
	if in.Height() > 3 {
		in.Put(tui.Truncate("q quit, enlarge for the full view", in.Width(), th.ASCII), 0, in.Height()-1, th.Dim)
	}
	if m.discoveryNote != "" {
		// Keep the quit hint when there is room, and give the warning the
		// remaining rows even if it must replace compact statistics.
		end := in.Height()
		if end > 3 {
			end--
		}
		lines := wrapText(m.discoveryNote, in.Width(), end, th.ASCII)
		for i, line := range lines {
			row := in.Sub(tui.Rect{Y: end - len(lines) + i, W: in.Width(), H: 1})
			row.Fill(row.Rect(), ' ', tui.Style{})
			row.Put(line, 0, 0, th.Warn)
		}
	}
}

// helpLines is the key reference the ? overlay shows.
var helpLines = []string{
	"q, Esc, Ctrl-C   quit",
	"Tab, Shift-Tab   next or previous provider",
	"]  [             next or previous page   1 - 9, 0   go to a page",
	"p                show or hide page tabs",
	"+  -             change refresh interval, down to 100ms",
	"w  W             graph time scale: 10s, 1m, 5m, 15m   z  live zoom 15s",
	"u                switch units between GiB (binary) and GB (decimal)",
	"m                menu: theme, graph style, heatmap style, view (health/IPv6/linked/coverage)",
	"S                start a UDP and IPv6 capability scan on the selected provider",
	"M                mouse on/off (Shift+drag selects text in most terminals)",
	"t                cycle graph history: 10m, 1h, 24h",
	"r                show or hide the mirrored Traffic transfer chart",
	"s                IPv4 / IPv6 page: one combined IPv4/IPv6 chart or one chart per family",
	"L                enable lingering for the provider's user",
	"c                copy the screen to the clipboard",
	"A                about: logo, version and build",
	"o                show all providers",
	"a / i / v        alerts / resource gauges / carriers",
	"g                list where goroutines are parked",
	"h                toggle Proxies heatmap between health and IPv6",
	"x                toggle three linked maps (health, IPv6, UDP; arrows move, Enter popup)",
	"Transports page  share of the window's traffic by transport (H3, H1, H1+, WhoDis)",
	"b                bytes page: session, lifetime, proxy counter sums, moved counts socket bytes",
	"billable, moved  billable bytes versus every socket byte moved",
	"?                show or hide this help",
	"The page tabs need a 20 row terminal. Smaller screens keep the compact view.",
	"Grid state: up green (UDP ok bright, unch mid, no UDP lime), dead slate.",
	"Connecting/dropped blue, parked dim. Green brightness is throughput.",
	"IPv6 layer (h): yes+UDP leaf green, unch green, no UDP amber, no blue, unk slate.",
	"A bright dot fades after recent traffic. proxy.afterglow_seconds sets the time.",
	"One dot is one proxy. A cell has upper and lower dots.",
	"Groups show the worst state. Hover or click for addresses.",
	"Linked maps (x): 1-9+ counts, steady cells. Shared location does not prove shared identity.",
	"Mono uses blocks. Colorblind uses blocks and the worst state style.",
	"Colorblind uses bold and dim. Hover for each state.",
	"ASCII uses symbols for state and activity.",
}

// helpText is the key reference the ? overlay shows, less the copy line when
// this run has no clipboard to copy to. In blend style S opens the Resources
// popup, so the scan moves to lowercase s there.
func (m *topModel) helpText() []string {
	blend := m.isBlendStyle()
	out := make([]string, 0, len(helpLines))
	for _, l := range helpLines {
		if m.clip == nil && strings.HasPrefix(l, "c ") {
			continue
		}
		if blend && strings.HasPrefix(l, "S ") {
			l = "S                open the Resources popup; s starts a capability scan off the IPv4/IPv6 page"
		}
		out = append(out, l)
	}
	return out
}

// drawHelp draws the key reference centered over whatever is on screen.
func (m *topModel) drawHelp(b *tui.Buffer) {
	th := m.theme
	lines := m.helpText()
	w := 0
	for _, l := range lines {
		w = max(w, tui.StringWidth(l))
	}
	w += 4
	h := len(lines) + 2
	if b.Width() < topHelpMinWidth || b.Height() < h {
		w, h = min(w, b.Width()), min(h, b.Height())
	}
	r := tui.Rect{X: (b.Width() - w) / 2, Y: (b.Height() - h) / 2, W: w, H: h}
	panel := b.Sub(r)
	panel.Fill(panel.Rect(), ' ', tui.Style{})
	in := tui.DrawBox(panel, "Keys", th.Frame, th.Border, th.Accent, th.ASCII)
	for i, l := range lines {
		in.Put(tui.Truncate(" "+l, in.Width(), th.ASCII), 0, i, tui.Style{})
	}
}

// wrapText breaks s into at most maxLines lines no wider than width, on word
// boundaries where it can. What does not fit is cut with an ellipsis on the
// last line.
func wrapText(s string, width, maxLines int, ascii bool) []string {
	if width < 1 || maxLines < 1 {
		return nil
	}
	var lines []string
	cur := ""
	for _, word := range strings.Fields(s) {
		next := word
		if cur != "" {
			next = cur + " " + word
		}
		if tui.StringWidth(next) <= width {
			cur = next
			continue
		}
		if cur != "" {
			lines = append(lines, cur)
		}
		cur = word
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	if len(lines) > maxLines {
		lines = lines[:maxLines]
		lines[maxLines-1] = tui.Truncate(lines[maxLines-1]+" ...", width, ascii)
	}
	for i, l := range lines {
		lines[i] = tui.Truncate(l, width, ascii)
	}
	return lines
}
