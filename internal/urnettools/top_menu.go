package urnettools

import (
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/urfoundation/sn/internal/tui"
	"github.com/urfoundation/sn/internal/tui/tcellui"
)

// The `m` menu: pick the color theme and the graph style. Changes apply at once,
// so the screen behind the menu is the preview, and are saved as they are made.

const (
	topMenuTheme = iota
	topMenuGraph
	topMenuAfterglow
	topMenuMotion
	topMenuHeatmap
	topMenuView
	topMenuScan
	topMenuResetLifetime
	topMenuResetClients
	topMenuRows
)

// applySettings adopts saved settings. The theme is left alone when the
// environment forced one (NO_COLOR, a dumb terminal): that is the user's
// explicit request and outranks a saved preference.
func (m *topModel) applySettings(s topSettings) {
	m.savedTheme = s.Theme
	if s.Theme != "" && !m.themeLocked {
		if th, ok := tui.ThemeByName(s.Theme); ok {
			m.theme = th
		}
	}
	if g, ok := tui.GraphSymbolsByName(s.Graph); ok {
		m.graph = g
	}
	if id, ok := topStyleByName(s.Style); ok {
		m.viewStyle = id
	}
	if level, ok := topGraphWindowIndex(s.GraphWindow); ok {
		m.winLevel = level
	}
	m.proxyAfterglowSeconds = s.ProxyAfterglowSeconds
	m.proxyMotion = s.ProxyMotion
	m.proxyHeatmapStyle = s.ProxyHeatmapStyle
	m.proxyHeatmapView = s.ProxyHeatmapView
	m.setHeatmapView(s.ProxyHeatmapView)
	m.layout = topLayout{SideWidth: s.LayoutSideWidth, Dividers: s.LayoutDividers}
	m.logoSetting = s.Logo
}

// settings is what a save writes. When the theme is forced by the environment
// (NO_COLOR, a dumb terminal) it is deliberately OMITTED: writing m.theme.Name
// would persist the environment's choice as the user's preference, so the
// forced theme would outlive the terminal that forced it. Omitting it leaves
// any previously saved theme untouched.
func (m *topModel) settings() topSettings {
	theme := m.theme.Name
	if m.themeLocked {
		theme = m.savedTheme
	}
	return topSettings{Theme: theme, Graph: m.graph.String(), Style: string(m.viewStyle), GraphWindow: topGraphWindowNames[m.winLevel], ProxyAfterglowSeconds: m.proxyAfterglowSeconds, ProxyMotion: m.proxyMotion, ProxyHeatmapStyle: m.proxyHeatmapStyle, ProxyHeatmapView: m.proxyHeatmapView, LayoutSideWidth: m.layout.SideWidth, LayoutDividers: m.layout.Dividers, Logo: m.logoSetting}
}

// motionMode is the dot motion in force, with the default filled in.
func (m *topModel) motionMode() string {
	if m.proxyMotion == "" {
		return "pulse"
	}
	return m.proxyMotion
}

// menuHandle applies one input event while the menu is open. It reports whether
// the menu consumed it; quit keys pass through so q and Ctrl-C always work.
func (m *topModel) menuHandle(ev tcellui.Event) (consumed bool) {
	switch ev.Kind {
	case tcellui.EventMouse:
		// The menu takes every mouse event, so a click never leaks a zoom
		// toggle or a quit from under the overlay.
		if ev.Action == tcellui.MousePress {
			m.menuClick(ev)
		}
		return true
	case tcellui.EventKey:
		// Ctrl-C quits even while a reset waits for confirmation: the guard
		// below would otherwise swallow it as a cancellation.
		if ev.Key == tcellui.KeyCtrlC {
			return false
		}
		if m.resetLifetimeConfirm {
			m.resetLifetimeConfirm = false
			m.menuNote = "reset cancelled"
			return true
		}
		switch ev.Key {
		case tcellui.KeyCtrlC:
			return false
		case tcellui.KeyEsc:
			m.menu = false
		case tcellui.KeyUp, tcellui.KeyBacktab:
			m.menuMove(-1)
		case tcellui.KeyDown, tcellui.KeyTab:
			m.menuMove(1)
		case tcellui.KeyLeft:
			m.menuCycle(-1)
		case tcellui.KeyRight, tcellui.KeyEnter:
			m.menuCycle(1)
		}
		return true
	case tcellui.EventRune:
		if m.resetLifetimeConfirm {
			m.resetLifetimeConfirm = false
			if ev.Rune == 'R' {
				if m.menuSel == topMenuResetClients {
					m.resetLifetimeClients()
				} else {
					m.resetLifetimeTraffic()
				}
			} else {
				m.menuNote = "reset cancelled"
			}
			return true
		}
		switch ev.Rune {
		case 'q', 'Q':
			return false
		case 'm':
			m.menu = false
		case 'M':
			m.mouse = !m.mouse
		case 'k', 'K':
			m.menuMove(-1)
		case 'j', 'J':
			m.menuMove(1)
		case 'h', 'H':
			m.menuCycle(-1)
		case 'l', 'L', ' ':
			m.menuCycle(1)
		}
		return true
	}
	return false
}

func (m *topModel) menuClick(ev tcellui.Event) {
	r := m.menuRect
	if ev.X < r.X || ev.X >= r.X+r.W || ev.Y < r.Y || ev.Y >= r.Y+r.H {
		m.menu = false
		m.resetLifetimeConfirm = false
		return
	}
	// The last inner line holds the key hints, which cover a row on a very
	// short terminal.
	row := ev.Y - r.Y - 1
	if ev.Button != tcellui.MouseLeft || ev.X == r.X || ev.X == r.X+r.W-1 || row < 0 || row >= topMenuRows || row >= r.H-3 {
		return
	}
	// A click only ever asks for a reset. Confirming stays on the keyboard.
	m.resetLifetimeConfirm = false
	m.menuSel = row
	step := 1
	if x := m.menuArrowX[row]; ev.X >= x && ev.X < x+2 {
		step = -1
	}
	m.menuCycle(step)
}

func (m *topModel) menuMove(d int) {
	m.menuSel = ((m.menuSel+d)%topMenuRows + topMenuRows) % topMenuRows
	m.menuNote = ""
}

// menuCycle steps the selected row one choice along its list, wrapping.
func (m *topModel) menuCycle(d int) {
	m.menuNote = ""
	switch m.menuSel {
	case topMenuTheme:
		if m.themeLocked {
			m.menuNote = "theme fixed by NO_COLOR or TERM"
			return
		}
		names := tui.ThemeNames()
		i := slices.Index(names, m.theme.Name)
		th, _ := tui.ThemeByName(names[((i+d)%len(names)+len(names))%len(names)])
		m.theme = th
	case topMenuGraph:
		n := len(tui.GraphSymbolNames)
		m.graph = tui.GraphSymbols(((int(m.graph)+d)%n + n) % n)
	case topMenuAfterglow:
		seconds := m.proxyAfterglowSeconds
		if seconds == 0 {
			seconds = defaultProxyAfterglowSeconds
		}
		m.proxyAfterglowSeconds = (seconds-1+d+60)%60 + 1
	case topMenuMotion:
		modes := []string{"off", "flash", "pulse"}
		i := slices.Index(modes, m.motionMode())
		m.proxyMotion = modes[((i+d)%len(modes)+len(modes))%len(modes)]
	case topMenuHeatmap:
		n := len(heatmapStyles)
		i := slices.Index(heatmapStyles[:], m.proxyHeatmapStyle)
		if i < 0 {
			i = 0
		}
		m.proxyHeatmapStyle = heatmapStyles[((i+d)%n+n)%n]
	case topMenuView:
		n := len(heatmapViews)
		i := slices.Index(heatmapViews[:], m.activeHeatmapView())
		if i < 0 {
			i = 0
		}
		v := heatmapViews[((i+d)%n+n)%n]
		m.proxyHeatmapView = v
		m.setHeatmapView(v)
	case topMenuScan:
		// An action row, not a setting: start the scan and leave saved top
		// settings alone.
		m.triggerProxyScan()
		return
	case topMenuResetLifetime:
		m.resetLifetimeConfirm = true
		m.menuNote = "Press uppercase R to reset lifetime traffic"
		return
	case topMenuResetClients:
		m.resetLifetimeConfirm = true
		m.menuNote = "Press uppercase R to reset unique clients"
		return
	}
	m.saveSettings()
}

// resetLifetimeClients asks the provider to start its distinct client history
// over. The provider requires the value RESET, and the menu asks for an
// uppercase R first, so a stray Enter cannot clear anything.
func (m *topModel) resetLifetimeClients() {
	p := m.provider()
	if p.StateDir == "" {
		m.menuNote = "no provider selected"
		return
	}
	resp, err := sendSocketRequestTimeout(filepath.Join(p.StateDir, "provider.sock"), controlRequest{Cmd: "reset_unique_clients", Value: "RESET"}, 500*time.Millisecond)
	switch {
	case err != nil:
		m.menuNote = "reset failed: " + err.Error()
	case !resp.OK:
		m.menuNote = "reset failed: " + resp.Error
	default:
		m.menuNote = "unique clients reset"
	}
}

// resetLifetimeTraffic asks the provider to zero its saved lifetime totals and
// start a new traffic generation.
func (m *topModel) resetLifetimeTraffic() {
	p := m.provider()
	if p.StateDir == "" {
		m.menuNote = "no provider selected"
		return
	}
	resp, err := sendSocketRequestTimeout(filepath.Join(p.StateDir, "provider.sock"), controlRequest{Cmd: "reset_lifetime_traffic", Value: "RESET"}, 500*time.Millisecond)
	switch {
	case err != nil:
		m.menuNote = "reset failed: " + err.Error()
	case !resp.OK:
		m.menuNote = "reset failed: " + resp.Error
	default:
		m.menuNote = "lifetime traffic reset"
	}
}

// saveSettings writes the choice just made, so the next run starts on the same
// graph window. A failure is reported on the footer row, never a stop.
func (m *topModel) saveSettings() {
	if err := saveTopSettings(m.settingsPath, m.settings()); err != nil {
		m.menuNote = "could not save: " + err.Error()
	}
}

// drawMenu draws the menu centered over the screen.
func (m *topModel) drawMenu(b *tui.Buffer) {
	th := m.theme
	type row struct{ label, value string }
	seconds := m.proxyAfterglowSeconds
	if seconds == 0 {
		seconds = defaultProxyAfterglowSeconds
	}
	rows := [topMenuRows]row{
		topMenuTheme:         {"Theme", m.theme.Name},
		topMenuGraph:         {"Graph style", m.graph.String()},
		topMenuAfterglow:     {"Proxy afterglow", strconv.Itoa(seconds) + " s"},
		topMenuMotion:        {"Dot motion", m.motionMode()},
		topMenuHeatmap:       {"Heatmap style", m.proxyHeatmapStyle.String()},
		topMenuView:          {"Heatmap view", m.activeHeatmapView().String()},
		topMenuScan:          {"Capability scan", "press Enter"},
		topMenuResetLifetime: {"Reset lifetime traffic", "confirm"},
		topMenuResetClients:  {"Reset unique clients", "confirm"},
	}
	const w = 46
	h := topMenuRows + 6
	note := m.menuNote
	switch {
	case note != "":
	case m.themeLocked:
		note = "theme fixed by NO_COLOR or TERM"
	case th.ASCII && m.graph != tui.GraphTTY:
		note = "this terminal draws graphs as tty"
	}
	rect := tui.Rect{X: max((b.Width()-w)/2, 0), Y: max((b.Height()-h)/2, 0), W: min(w, b.Width()), H: min(h, b.Height())}
	m.menuRect = rect
	panel := b.Sub(rect)
	panel.Fill(panel.Rect(), ' ', tui.Style{})
	in := tui.DrawBox(panel, "Menu", th.Frame, th.Border, th.Accent, th.ASCII)

	marker, left, right := "▸ ", "◂ ", " ▸"
	if th.ASCII {
		marker, left, right = "> ", "< ", " >"
	}
	for i, r := range rows {
		style, lead := th.Dim, "  "
		if i == m.menuSel {
			style, lead = th.Accent, marker
		}
		x := in.Put(lead+r.label, 0, i, style)
		// The value column starts after the label when the label is long, so a
		// reset row never has its value written over its last word.
		vx := max(x+1, 20)
		m.menuArrowX[i] = rect.X + 1 + vx
		in.Put(tui.Truncate(left+r.value+right, max(in.Width()-vx, 0), th.ASCII), vx, i, tui.Style{})
	}
	// The palette as the screen will use it: one word per role, in its own style.
	y := topMenuRows + 1
	x := in.Put("  ", 0, y, tui.Style{})
	for _, sw := range []struct {
		word  string
		style tui.Style
	}{{"ok", th.OK}, {"warn", th.Warn}, {"bad", th.Bad}, {"accent", th.Accent}, {"graph", th.Graph}, {"dim", th.Dim}} {
		x = in.Put(sw.word+" ", x, y, sw.style)
	}
	if note != "" {
		in.Put(tui.Truncate(" "+note, in.Width(), th.ASCII), 0, y+1, th.Warn)
	}
	keys := " ↑↓ select   ←→ change   Esc close"
	if th.ASCII {
		keys = " j/k select   h/l change   Esc close"
	}
	in.Put(tui.Truncate(keys, in.Width(), th.ASCII), 0, in.Height()-1, th.Dim)
}
