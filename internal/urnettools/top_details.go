package urnettools

import (
	"fmt"
	"strings"

	"github.com/urfoundation/sn/internal/tui"
)

// drawDetails shows the selected diagnostics or side-box popup without
// changing the underlying panel layout.
func (m *topModel) drawDetails(b *tui.Buffer) {
	w, h := min(b.Width(), 76), min(b.Height(), 18)
	switch m.panel {
	case "goroutines":
		w, h = min(b.Width(), 100), min(b.Height(), 30)
	case "now":
		w, h = min(b.Width(), 78), min(b.Height(), 32)
	case "extender":
		w, h = min(b.Width(), 82), min(b.Height(), 30)
	case "internals":
		w, h = min(b.Width(), 82), min(b.Height(), 24)
	case "events":
		w, h = min(b.Width(), 90), min(b.Height(), 24)
	case "resources":
		w, h = min(b.Width(), 78), min(b.Height(), 16)
	}
	if w < 4 || h < 4 {
		return
	}
	r := tui.Rect{X: (b.Width() - w) / 2, Y: (b.Height() - h) / 2, W: w, H: h}
	title := map[string]string{
		"alerts":     "Alerts",
		"gauges":     "Resource gauges",
		"carriers":   "Extender carriers",
		"goroutines": "Goroutines",
		"now":        "Now",
		"extender":   "Extender",
		"internals":  "Internals",
		"events":     "Events",
		"resources":  "Resources",
	}[m.panel]
	if m.panel == "now" && m.snap != nil && m.snap.H3Mode != "" && m.snap.H3Mode != "direct" {
		title += "  h3:" + m.snap.H3Mode
	}
	if m.panel == "internals" && m.rt.showing {
		title = "Goroutines"
	}

	in := tui.DrawBox(b.Sub(r), title, m.theme.Frame, m.theme.Border, m.theme.Accent, m.theme.ASCII)
	in.Fill(in.Rect(), ' ', tui.Style{})
	if in.Height() < 2 {
		return
	}
	content := in.Sub(tui.Rect{W: in.Width(), H: in.Height() - 1})
	closeHint := "Esc closes"
	switch m.panel {
	case "alerts":
		if m.alertRows() == 0 {
			content.Put("No active alerts", 0, 0, m.theme.Dim)
		} else {
			m.drawAlertBanner(content)
		}
	case "gauges":
		m.drawGauges(content)
	case "carriers":
		m.drawCarriers(content)
	case "goroutines":
		m.drawGoroutineGroups(content)
	case "now":
		closeHint = "N or Esc closes"
		m.drawNowPopup(content)
	case "extender":
		closeHint = m.drawExtenderPopup(content)
	case "internals":
		closeHint = "I or Esc closes"
		m.drawInternals(content)
	case "events":
		closeHint = "E or Esc closes"
		m.drawEvents(content)
	case "resources":
		closeHint = "S or Esc closes"
		m.drawResources(content)
	}
	in.Put(tui.Truncate(closeHint, in.Width(), m.theme.ASCII), 0, in.Height()-1, m.theme.Dim)
}

// drawNowPopup renders the full Now box inside a popup, keeping every optional
// section when the height allows and dropping peaks or the family line before
// they can push the state reason out of the box.
func (m *topModel) drawNowPopup(content *tui.Buffer) {
	prevPeaks := m.showPeaks
	prevFamily := m.showFamilyRates
	prevLifetime := m.showLifetimeTraffic
	prevEncryption := m.showEncryption
	defer func() {
		m.showPeaks = prevPeaks
		m.showFamilyRates = prevFamily
		m.showLifetimeTraffic = prevLifetime
		m.showEncryption = prevEncryption
	}()

	encRows := 0
	if m.snap != nil {
		encRows = len(encryptionPopupLines(m.snap, content.Width(), m.theme.ASCII))
	}
	m.showEncryption = encRows > 0
	m.showLifetimeTraffic = m.hasTraffic()
	_, _, _, _, haveFamily := m.familyRates()
	canFamily := m.hasTraffic() && haveFamily
	canPeaks := m.hasTraffic() && m.peaks.watching()

	// Fixed rows before the state reason: the traffic block (header, two
	// rate rows, gap, bytes header, two byte rows, gap) or the three plain
	// rate rows, then clients, the encryption breakdown, pressure and the
	// reserved restart row.
	fixed := 6 + encRows
	if m.hasTraffic() {
		fixed = 11 + encRows
	}
	whyLines := 0
	if m.snap != nil {
		if _, text, ok := m.snap.whyRow(); ok {
			whyLines = len(wrapText(text, content.Width(), 2, m.theme.ASCII))
		}
	}
	used := fixed + whyLines
	// The sessions row already carries the encryption counts, so the table
	// gives way before the state reason or the family rates do.
	familyRows := 0
	if canFamily {
		familyRows = 1
	}
	if m.showEncryption && used+familyRows > content.Height() {
		m.showEncryption = false
		used += 1 - encRows
	}
	m.showFamilyRates = canFamily && used+1 <= content.Height()
	if m.showFamilyRates {
		used++
	}
	m.showPeaks = canPeaks && used+topPeakRows <= content.Height()
	m.drawNow(content)
}

// drawExtenderPopup renders every Extender row with scrolling so no port,
// family state, probe state, DOWN warning or carrier ipv4/ipv6 row is ever
// dropped.
func (m *topModel) drawExtenderPopup(content *tui.Buffer) string {
	rows := extenderPopupRows(m.extender, -1)
	if len(rows) == 0 {
		content.Put("no data", 0, 0, m.theme.Dim)
		return "X or Esc closes"
	}
	// A long value continues on the next line, so nothing is cut.
	type line struct {
		col        int
		key, value string
		level      topLevel
	}
	var lines []line
	for _, row := range rows {
		col := 10
		if len(row.key) >= col {
			col = len(row.key) + 1
		}
		for i, part := range wrapFull(row.value, content.Width()-col) {
			key := ""
			if i == 0 {
				key = row.key
			}
			lines = append(lines, line{col, key, part, row.level})
		}
	}
	maxScroll := max(0, len(lines)-content.Height())
	m.panelScroll = min(max(m.panelScroll, 0), maxScroll)
	start := m.panelScroll
	for i := start; i < len(lines) && i-start < content.Height(); i++ {
		l := lines[i]
		content.Put(l.key, 0, i-start, m.theme.Dim)
		content.Put(l.value, l.col, i-start, m.style(l.level))
	}
	if maxScroll > 0 {
		return fmt.Sprintf("X or Esc closes   Up/Down scroll (%d-%d/%d)", start+1, min(len(lines), start+content.Height()), len(lines))
	}
	return "X or Esc closes"
}

// extenderPopupRow is one line of the Extender popup.
type extenderPopupRow struct {
	key   string
	value string
	level topLevel
}

// extenderPopupRows is the content of the Extender popup, with a level per row
// so a blocked port reads bad and a working family reads good. Empty when the
// provider could not report the extender. A negative maxRows sizes the list to
// its content.
func extenderPopupRows(r ExtenderReading, maxRows int) []extenderPopupRow {
	if r.Source != SourceControlSocket {
		return nil
	}
	if !r.Running {
		rows := []extenderPopupRow{{"state", "OFF", topWarn}}
		rows = append(rows, extenderPopupRow{"turn on", "urnet-tools extender on", topInfo})
		if r.Served.ProcessServed > 0 {
			rows = append(rows, extenderPopupRow{"served", extenderServedText(r.Served), topInfo})
		}
		return rows
	}

	webRtcOffering := false
	for _, port := range r.Ports {
		if port.Name == "webrtc" && port.Up {
			webRtcOffering = true
			break
		}
	}
	state, level := strings.ReplaceAll(r.RoleState, "_", " "), topGood
	switch r.RoleState {
	case "tcp_unavailable":
		if webRtcOffering {
			state, level = "tcp 443 blocked: webrtc active", topGood
		} else {
			state, level = "tcp 443 blocked: NOT listed", topBad
		}
	case "unavailable", "error":
		level = topBad
	case "starting":
		level = topInfo
	}
	rows := []extenderPopupRow{{"state", state, level}}
	if d := r.Discovery; d != nil {
		level := topInfo
		switch d.State {
		case "running":
			level = topGood
			if d.Peers == 0 {
				level = topWarn
			}
		case "failed":
			level = topBad
		case "waiting":
			level = topWarn
		}
		value := d.State
		if d.State == "running" {
			value = fmt.Sprintf("%s %d peers %d feeds", d.State, d.Peers, d.FeedSubscribers)
			if d.MessagesAccepted != nil {
				value += fmt.Sprintf(" %d msgs", *d.MessagesAccepted)
			}
		}
		if d.State == "failed" && d.Failure != "" {
			value += ": " + d.Failure
		}
		rows = append(rows, extenderPopupRow{"gossip", value, level})
	}

	// Keep each port on its own row: a single concatenated row is clipped in
	// the side panel, and discarding the port number makes both DNS ports alike.
	seen53 := false
	for _, port := range r.Ports {
		if port.Name == "dns 53" || port.Name == "udp 53" {
			seen53 = true
		}
		value, level := "bound", topGood
		if port.Name == "webrtc" && port.Up && !port.Disabled {
			value, level = "active", topGood
		}
		if port.Disabled {
			value, level = "off by setting", topInfo
		} else if !port.Up {
			value, level = "DOWN", topWarn
			if strings.HasPrefix(port.Name, "tcp") {
				level = topBad
			}
			if text, informational := extenderPortReasonText(port.Reason); text != "" {
				if informational {
					value, level = text, topInfo
				} else {
					value = "DOWN: " + text
				}
			} else if port.Error != "" {
				value = "DOWN: " + port.Error
			}
		}
		rows = append(rows, extenderPopupRow{port.Name, value, level})
	}
	if !seen53 {
		// Older providers omit 53 when it is not bound; omission does not tell
		// us whether it was disabled, failed to bind, or is not supported.
		rows = append(rows, extenderPopupRow{"dns 53", "not reported", topInfo})
	}

	for _, f := range r.Families {
		key := strings.ToLower(extenderFamilyName(f.IpVersion))
		switch f.State {
		case "activated":
			value := "ACTIVE"
			if f.Ip != "" {
				value += " " + f.Ip
			}
			rows = append(rows, extenderPopupRow{key, value, topGood})
		case "held":
			rows = append(rows, extenderPopupRow{key, "held: needs tcp 443", topBad})
		case "waiting":
			rows = append(rows, extenderPopupRow{key, "waiting", topInfo})
		default:
			value := "not active"
			if f.Detail != "" {
				value += ": " + f.Detail
			}
			rows = append(rows, extenderPopupRow{key, value, topWarn})
		}
		for _, port := range f.Ports {
			level := topInfo
			// "left out" is the wording of older providers.
			if strings.Contains(port.State, "probe failed") || strings.Contains(port.State, "left out") {
				level = topWarn
			}
			rows = append(rows, extenderPopupRow{key, port.Name + ": " + port.State, level})
		}
	}
	rows = append(rows, extenderPopupRow{"conns", fmt.Sprintf("%d open", r.LiveClients), topInfo})
	// The traffic this extender relayed, one row per carrier that has carried any:
	// the bytes in from clients and out to them since the provider started.
	down, up := "↓", "↑"
	carriers := make([]ExtenderCarrierBytes, 0, len(r.CarrierBytes))
	for _, c := range r.CarrierBytes {
		if c.IngressBytes == 0 && c.EgressBytes == 0 && c.LiveConns == 0 {
			continue
		}
		carriers = append(carriers, c)
	}
	// everything the extender moved, its own services included
	services := extenderServiceRows(r.ServiceBytes, down, up)
	for i, c := range carriers {
		rows = append(rows, extenderPopupRow{strings.ReplaceAll(c.Carrier, "-", ""),
			down + tui.Bytes(float64(c.IngressBytes)) + " " + up + tui.Bytes(float64(c.EgressBytes)), topInfo})
		if c.IngressBytesV4 == 0 && c.EgressBytesV4 == 0 && c.LiveConnsV4 == 0 &&
			c.IngressBytesV6 == 0 && c.EgressBytesV6 == 0 && c.LiveConnsV6 == 0 {
			continue
		}
		// The pair is optional: it is drawn only while the rows left still hold
		// one row for every carrier after this one and the total rows.
		if 0 <= maxRows && len(rows)+2+len(carriers)-i-1+len(services) > maxRows {
			continue
		}
		rows = append(rows, extenderPopupRow{"  ipv4",
			down + tui.Bytes(float64(c.IngressBytesV4)) + " " + up + tui.Bytes(float64(c.EgressBytesV4)), topInfo})
		rows = append(rows, extenderPopupRow{"  ipv6",
			down + tui.Bytes(float64(c.IngressBytesV6)) + " " + up + tui.Bytes(float64(c.EgressBytesV6)), topInfo})
	}
	rows = append(rows, services...)
	rows = append(rows, extenderPopupRow{"served", extenderServedText(r.Served), topInfo})
	return rows
}

// togglePanel opens the named popup, or closes it when it is already open.
func (m *topModel) togglePanel(name string) {
	if m.panel == name {
		if m.panel == "goroutines" {
			m.rt.showing = false
		}
		m.panel = ""
		m.panelScroll = 0
		return
	}
	m.panel = name
	m.panelScroll = 0
}

// scrollPopup moves the active popup's scroll offset by delta rows.
func (m *topModel) scrollPopup(delta int) {
	switch m.panel {
	case "events":
		m.scrollEvents(delta)
	case "goroutines":
		m.scrollGoroutines(delta)
	case "internals":
		if m.rt.showing {
			m.scrollGoroutines(delta)
		} else {
			m.panelScroll = max(0, m.panelScroll+delta)
		}
	default:
		m.panelScroll = max(0, m.panelScroll+delta)
	}
}

func (m *topModel) scrollGoroutines(delta int) {
	if m.rt.groups == nil {
		return
	}
	maxOff := max(0, len(m.rt.groups.Groups)-m.gorHeight)
	m.gorScroll = min(max(0, m.gorScroll+delta), maxOff)
}
