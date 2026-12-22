package urnettools

import "github.com/urfoundation/sn/internal/tui"

// topRegion is one named hit-test area recorded for a frame. The renderer
// fills m.regions while it draws; hitRegion maps a cell to the region under it.
type topRegion struct {
	Name string
	Rect tui.Rect
}

// hitRegion returns the name of the region containing (x, y), or "".
// Regions recorded later win over earlier ones, so titles beat boxes and
// dividers beat both.
func hitRegion(regions []topRegion, x, y int) string {
	for i := len(regions) - 1; i >= 0; i-- {
		r := regions[i]
		if x >= r.Rect.X && x < r.Rect.X+r.Rect.W && y >= r.Rect.Y && y < r.Rect.Y+r.Rect.H {
			return r.Name
		}
	}
	return ""
}

// record is a helper for the renderer: records a named region with its rect.
func (m *topModel) record(name string, rect tui.Rect) {
	m.regions = append(m.regions, topRegion{Name: name, Rect: rect})
}

// topFooterHint is one clickable footer hint.
type topFooterHint struct {
	name  string
	label string
}

// footerHints returns the clickable hints at the bottom of the screen, in
// draw order.
func (m *topModel) footerHints() []topFooterHint {
	if m.isBlendStyle() && m.blendStyleAppliesToPage() {
		hints := []topFooterHint{
			{"footer:now", "N now"},
			{"footer:extender", "X extender"},
			{"footer:internals", "I internals"},
			{"footer:events", "E events"},
			{"footer:resources", "S resources"},
			{"footer:style", "V style " + m.styleName()},
		}
		if pages, _ := m.pageStrip(m.pageArea()); len(pages) > 1 {
			hints = append(hints, topFooterHint{"footer:pages", "[/] page"})
		}
		mouse := "mouse off"
		if m.mouse {
			mouse = "mouse on"
		}
		hints = append(hints, topFooterHint{"footer:mouse", "M " + mouse})
		hints = append(hints, topFooterHint{"footer:menu", "m menu"}, topFooterHint{"footer:quit", "q quit"})
		return hints
	}
	hints := []topFooterHint{{"footer:quit", "q quit"}}
	if len(m.providers) > 1 {
		hints = append(hints, topFooterHint{"footer:provider", "tab provider"})
	}
	// The page hints are on every page with more than one to offer, whether the
	// strip row is drawn or hidden: the hints are the way back to both the
	// pages and the tabs.
	if pages, _ := m.pageStrip(m.pageArea()); len(pages) > 1 {
		hints = append(hints, topFooterHint{"footer:pages", "[/] page"}, topFooterHint{"footer:tabs", "p tabs"})
	}
	if m.selectedPage().id == familyPageID {
		hints = append(hints, topFooterHint{"footer:family-split", m.familySplitHint()})
	}
	// The banner's own hint is the main way to the fix; this footer hint names
	// the key while it applies and drops off with the banner.
	if m.lingerBannerActive() && m.lingerFixable {
		hints = append(hints, topFooterHint{"footer:linger", "L fix"})
	}
	hints = append(hints, topFooterHint{"footer:help", "? help"}, topFooterHint{"footer:menu", "m menu"})
	if m.trafficOK {
		hints = append(hints, topFooterHint{"footer:zoom", "w zoom " + topGraphWindowNames[m.winLevel]})
	}
	if m.rt.ok && m.rt.gOK && m.hasInternals() {
		hints = append(hints, topFooterHint{"footer:goroutines", "g goroutines"})
	}
	hints = append(hints, topFooterHint{"footer:interval", "- " + topIntervalText(m.interval) + " +"})
	mouse := "mouse off"
	if m.mouse {
		mouse = "mouse on"
	}
	hints = append(hints, topFooterHint{"footer:mouse", "M " + mouse})
	return hints
}

// footerHintsForWidth picks the hint list that fits the footer row. The blend
// page style's six panel and style hints otherwise crowd out navigation, mouse,
// menu and quit at 80 columns, so a narrow row keeps only the essential hints
// and the drawn row and hit rectangles come from this same selection.
func (m *topModel) footerHintsForWidth(width int) []topFooterHint {
	hints := m.footerHints()
	if !m.isBlendStyle() || !m.blendStyleAppliesToPage() {
		return hints
	}
	total := 0
	for i, h := range hints {
		if i > 0 {
			total += 3
		}
		total += tui.StringWidth(h.label)
	}
	if total <= width-1 {
		return hints
	}
	compact := make([]topFooterHint, 0, 4)
	for _, h := range hints {
		switch h.name {
		case "footer:pages", "footer:mouse", "footer:menu", "footer:quit":
			compact = append(compact, h)
		}
	}
	return compact
}

// footerHintRects returns the rect of each footer hint in absolute terminal
// cells. The hints start at column 1 with three spaces between them.
func footerHintRects(f tui.Rect, hints []topFooterHint) []topRegion {
	out := make([]topRegion, len(hints))
	x := 1
	for i, h := range hints {
		w := tui.StringWidth(h.label)
		if x >= f.W {
			break
		}
		out[i] = topRegion{Name: h.name, Rect: tui.Rect{X: f.X + x, Y: f.Y, W: min(w, f.W-x), H: 1}}
		x += w + 3
	}
	return out
}

// blendStyleAppliesToPage reports whether the active page is one of the pages
// that the style selector controls (page 1 Overview, pages 4/5/6 Traffic,
// Billable, Total). Pages 2, 3, 7, 8, 9, 0 are always unchanged.
func (m *topModel) blendStyleAppliesToPage() bool {
	switch m.selectedPage().id {
	case "overview", "remote", "billable", "total":
		return true
	}
	return false
}
