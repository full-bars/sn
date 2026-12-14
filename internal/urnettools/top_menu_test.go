package urnettools

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
	"github.com/urfoundation/sn/internal/tui/tcellui"
)

func pressSpecial(m *topModel, k tcellui.Key) topEffect {
	return m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: k})
}

func menuModel(t *testing.T) (*topModel, string) {
	t.Helper()
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	m.settingsPath = filepath.Join(t.TempDir(), "urnet-tools", "top.conf")
	return m, m.settingsPath
}

func TestTopMenuOpensAndClosesWithoutQuitting(t *testing.T) {
	m, _ := menuModel(t)
	pressKey(m, 'm')
	if !m.menu {
		t.Fatal("m must open the menu")
	}
	if eff := pressSpecial(m, tcellui.KeyEsc); eff != topNone || m.menu || m.quit {
		t.Fatalf("Esc must close the menu and stay in top (eff=%v menu=%v quit=%v)", eff, m.menu, m.quit)
	}
	pressKey(m, 'm')
	pressKey(m, 'm')
	if m.menu {
		t.Fatal("m again must close it")
	}
}

func TestTopMenuStillQuitsWithQAndCtrlC(t *testing.T) {
	for name, ev := range map[string]tcellui.Event{
		"q":      {Kind: tcellui.EventRune, Rune: 'q'},
		"ctrl-c": {Kind: tcellui.EventKey, Key: tcellui.KeyCtrlC},
	} {
		m, _ := menuModel(t)
		pressKey(m, 'm')
		if eff := m.handle(ev); eff != topQuit {
			t.Errorf("%s in the menu must quit, got %v", name, eff)
		}
	}
}

// The menu owns the keyboard while it is open: a stray w, W or z must not
// change the graph behind it.
func TestTopMenuSwallowsOtherKeys(t *testing.T) {
	m, _ := menuModel(t)
	m.rt.gOK = true
	m.rt.ok = true
	level := m.winLevel
	pressKey(m, 'm')
	for _, r := range []rune{'w', 'W', 'z', 'g', '?', '+', '-'} {
		pressKey(m, r)
	}
	pressSpecial(m, tcellui.KeyTab)
	if m.winLevel != level || m.zoomOn || m.rt.showing || m.help || m.interval != topDefaultInterval || m.cur != 0 {
		t.Fatalf("keys leaked through the menu: level=%d zoom=%v goroutines=%v help=%v interval=%v", m.winLevel, m.zoomOn, m.rt.showing, m.help, m.interval)
	}
}

func TestTopMenuCyclesTheme(t *testing.T) {
	m, path := menuModel(t)
	pressKey(m, 'm')
	names := tui.ThemeNames()
	if m.theme.Name != names[0] {
		t.Fatalf("test starts on %q", m.theme.Name)
	}
	pressSpecial(m, tcellui.KeyRight)
	if m.theme.Name != names[1] {
		t.Fatalf("Right -> %q, want %q", m.theme.Name, names[1])
	}
	pressSpecial(m, tcellui.KeyLeft)
	pressSpecial(m, tcellui.KeyLeft) // wraps to the last
	if m.theme.Name != names[len(names)-1] {
		t.Fatalf("Left from the first must wrap to %q, got %q", names[len(names)-1], m.theme.Name)
	}
	if got := loadTopSettings(path); got.Theme != names[len(names)-1] {
		t.Fatalf("the choice was not saved: %+v", got)
	}
}

func TestTopMenuCyclesGraphStyleAndItShowsOnScreen(t *testing.T) {
	m, path := menuModel(t)
	pressKey(m, 'm')
	pressKey(m, 'j') // select the graph row
	if m.menuSel != topMenuGraph {
		t.Fatalf("sel = %d", m.menuSel)
	}
	pressKey(m, 'l')
	if m.graph != tui.GraphBlock {
		t.Fatalf("graph = %v, want block", m.graph)
	}
	pressSpecial(m, tcellui.KeyEsc)
	txt, _ := showOnSim(t, m, 120, 40)
	if !strings.Contains(txt, "█") || strings.ContainsAny(txt, "⣀⣿⣴") {
		t.Fatalf("block style not drawn:\n%s", txt)
	}
	m.graph = tui.GraphBraille
	txt, _ = showOnSim(t, m, 120, 40)
	if !strings.ContainsAny(txt, "⣀⣿⣴") {
		t.Fatal("braille not drawn")
	}
	if got := loadTopSettings(path); got.Graph != "block" {
		t.Fatalf("saved graph = %+v", got)
	}
}

func TestTopMenuSelectionWraps(t *testing.T) {
	m, _ := menuModel(t)
	pressKey(m, 'm')
	pressKey(m, 'k')
	if m.menuSel != topMenuRows-1 {
		t.Fatalf("up from the first row = %d", m.menuSel)
	}
	pressKey(m, 'j')
	if m.menuSel != 0 {
		t.Fatalf("down from the last row = %d", m.menuSel)
	}
}

func TestTopMenuThemeChangeRecolorsTheScreen(t *testing.T) {
	m, _ := menuModel(t)
	before := tui.New(120, 40)
	m.render(before)
	pressKey(m, 'm')
	pressSpecial(m, tcellui.KeyRight) // default -> nord
	pressSpecial(m, tcellui.KeyEsc)
	after := tui.New(120, 40)
	m.render(after)
	// A theme changes color, not layout: the text is the same.
	if before.String() != after.String() {
		t.Fatal("changing the theme changed the text on screen")
	}
	th, _ := tui.ThemeByName("nord")
	found := false
	w, h := after.Width(), after.Height()
	for y := 0; y < h && !found; y++ {
		for x := 0; x < w; x++ {
			if c := after.Cell(x, y); c.Style.FG == th.Graph.FG && c.Rune != ' ' {
				found = true
				break
			}
		}
	}
	if !found {
		t.Fatal("nord's graph color appears nowhere on the screen")
	}
}

func TestTopMenuThemeLockedByEnvironment(t *testing.T) {
	m, path := menuModel(t)
	m.theme = tui.MonoTheme()
	m.themeLocked = true
	pressKey(m, 'm')
	pressSpecial(m, tcellui.KeyRight)
	if m.theme.Name != "mono" {
		t.Fatalf("NO_COLOR must not be overridden by the menu, theme = %q", m.theme.Name)
	}
	if m.menuNote == "" {
		t.Error("the menu must say why nothing changed")
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a refused change must not be saved")
	}
	// A saved theme must not override the environment either.
	m.applySettings(topSettings{Theme: "nord"})
	if m.theme.Name != "mono" {
		t.Fatalf("saved theme overrode the environment: %q", m.theme.Name)
	}
}

func TestTopMenuSaveFailureIsReported(t *testing.T) {
	m, _ := menuModel(t)
	// A path under a regular file cannot be created.
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	m.settingsPath = filepath.Join(f, "sub", "top.conf")
	pressKey(m, 'm')
	pressSpecial(m, tcellui.KeyRight)
	if !strings.HasPrefix(m.menuNote, "could not save") {
		t.Fatalf("note = %q", m.menuNote)
	}
	if m.theme.Name == "default" {
		t.Fatal("a failed save must not undo the change on screen")
	}
}

func TestTopMenuNoPathMeansNoPersistence(t *testing.T) {
	m, _ := menuModel(t)
	m.settingsPath = ""
	pressKey(m, 'm')
	pressSpecial(m, tcellui.KeyRight)
	if m.menuNote != "" {
		t.Fatalf("no path is not an error: %q", m.menuNote)
	}
}

func TestTopSettingsRoundTripAndForgiveness(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a", "top.conf")
	if got := loadTopSettings(path); !reflect.DeepEqual(got, topSettings{}) {
		t.Fatalf("missing file = %+v", got)
	}
	if err := saveTopSettings(path, topSettings{Theme: "dracula", Graph: "tty"}); err != nil {
		t.Fatal(err)
	}
	if got := loadTopSettings(path); !reflect.DeepEqual(got, topSettings{Theme: "dracula", Graph: "tty"}) {
		t.Fatalf("round trip = %+v", got)
	}
	// No temp files left beside it.
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("leftovers: %v", entries)
	}
	// Garbage, stale names and comments are ignored, valid lines kept.
	os.WriteFile(path, []byte("# hi\n\nnonsense\ntheme = vaporwave\ngraph = \"block\"\nunknown = 1\ntheme=nord\n"), 0o644)
	if got := loadTopSettings(path); !reflect.DeepEqual(got, topSettings{Theme: "nord", Graph: "block"}) {
		t.Fatalf("forgiving read = %+v", got)
	}
	os.WriteFile(path, []byte{0xff, 0x00, '='}, 0o644)
	if got := loadTopSettings(path); !reflect.DeepEqual(got, topSettings{}) {
		t.Fatalf("binary garbage = %+v", got)
	}
}

func TestTopSettingsApplyAtStart(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.applySettings(topSettings{Theme: "gruvbox", Graph: "tty"})
	if m.theme.Name != "gruvbox" || m.graph != tui.GraphTTY {
		t.Fatalf("theme=%q graph=%v", m.theme.Name, m.graph)
	}
	m.applySettings(topSettings{Theme: "nope", Graph: "nope"})
	if m.theme.Name != "gruvbox" || m.graph != tui.GraphTTY {
		t.Fatal("unknown names must leave the current choice alone")
	}
}

func TestTopMenuGoldenScreens(t *testing.T) {
	clock := &fakeClock{t: topBase}
	cases := []struct {
		name string
		th   tui.Theme
		set  func(m *topModel)
	}{
		{"top_menu_100x30", tui.DefaultTheme(), func(m *topModel) { pressKey(m, 'm') }},
		{"top_menu_graph_block_100x30", tui.DefaultTheme(), func(m *topModel) {
			pressKey(m, 'm')
			pressKey(m, 'j')
			pressKey(m, 'l')
		}},
		{"top_menu_mono_100x30", tui.MonoTheme(), func(m *topModel) {
			m.themeLocked = true
			pressKey(m, 'm')
			pressKey(m, 'l')
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clock.t = topBase
			m := newTestModel(c.th, topProviders(1), clock)
			m.apply(0, topFlowing(t), nil)
			c.set(m)
			got, _ := showOnSim(t, m, 100, 30)
			assertGolden(t, c.name, got)
		})
	}
}

func TestTopMenuFitsSmallTerminals(t *testing.T) {
	clock := &fakeClock{t: topBase}
	for _, sz := range [][2]int{{40, 8}, {50, 12}, {72, 20}, {30, 6}} {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, topFlowing(t), nil)
		pressKey(m, 'm')
		got, _ := showOnSim(t, m, sz[0], sz[1])
		for i, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
			if w := tui.StringWidth(line); w > sz[0] {
				t.Fatalf("%dx%d: row %d is %d wide", sz[0], sz[1], i, w)
			}
		}
	}
}

// The menu's save only reaches disk when the model carries a settings path, and
// a chosen theme or graph style only survives a restart if startup loads them
// back. This exercises both halves against a real file, so a regression that
// leaves either unwired fails here rather than silently resetting every run.
func TestTopSettingsRoundTripThroughMenu(t *testing.T) {
	dir := t.TempDir()

	// Startup goes through the SAME helper the command uses, with HOME pointed
	// at a temp dir so topSettingsPath resolves inside it. Calling applySettings
	// directly would test the helper and not the wiring that was missing.
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	applySavedTopSettings(m)
	if m.settingsPath == "" {
		t.Fatal("settingsPath is empty: the menu save would be a silent no-op")
	}

	// The operator picks a different theme and graph style in the menu.
	names := tui.ThemeNames()
	target := ""
	for _, n := range names {
		if n != m.theme.Name {
			target = n
			break
		}
	}
	if target == "" {
		t.Skip("only one theme available")
	}
	m.menu = true
	m.menuSel = topMenuTheme
	th, _ := tui.ThemeByName(target)
	m.theme = th
	graphName := tui.GraphSymbolNames[(int(m.graph)+1)%len(tui.GraphSymbolNames)]
	g, _ := tui.GraphSymbolsByName(graphName)
	m.graph = g

	if err := saveTopSettings(m.settingsPath, m.settings()); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Restart: a fresh model, wired the same way, must pick both choices up.
	m2 := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	applySavedTopSettings(m2)

	if m2.theme.Name != target {
		t.Errorf("theme after reload = %q, want the saved %q", m2.theme.Name, target)
	}
	if m2.graph.String() != graphName {
		t.Errorf("graph after reload = %q, want the saved %q", m2.graph.String(), graphName)
	}
}

// An environment-forced theme must not be written into the saved settings: it
// is the terminal's choice, not the operator's, and persisting it would
// outlive the terminal that forced it.
func TestTopSettingsOmitForcedTheme(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "top.conf")

	m := newTestModel(tui.MonoTheme(), topProviders(1), &fakeClock{t: topBase})
	m.settingsPath = path
	m.themeLocked = true

	s := m.settings()
	if s.Theme != "" {
		t.Fatalf("a forced theme must not be saved, got theme %q", s.Theme)
	}

	// A previously saved theme must survive a forced-theme save. The loader
	// validates names, so use a real theme and graph style here.
	savedTheme := tui.ThemeNames()[0]
	savedGraph := tui.GraphSymbolNames[0]
	if err := os.WriteFile(path, []byte("theme = "+savedTheme+"\ngraph = "+savedGraph+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveTopSettings(path, s); err != nil {
		t.Fatalf("save: %v", err)
	}
	got := loadTopSettings(path)
	if got.Theme != savedTheme {
		t.Errorf("saved theme = %q, want the pre-existing %q left untouched", got.Theme, savedTheme)
	}
	if got.Graph != savedGraph {
		t.Errorf("saved graph = %q, want the pre-existing %q left untouched", got.Graph, savedGraph)
	}
}

// The reset rows wait for an uppercase R: Enter only arms the row, and any
// other key or Esc cancels without a request.
func TestTopLifetimeResetRequiresConfirmation(t *testing.T) {
	m, _ := menuModel(t)
	pressKey(m, 'm')
	m.menuSel = topMenuResetLifetime
	pressSpecial(m, tcellui.KeyEnter)
	if !m.resetLifetimeConfirm {
		t.Fatal("reset should require confirmation")
	}
	if !strings.Contains(m.menuNote, "uppercase R") {
		t.Fatalf("confirm note = %q", m.menuNote)
	}
	pressKey(m, 'r')
	if m.resetLifetimeConfirm || m.menuNote != "reset cancelled" {
		t.Fatalf("lowercase confirmation must cancel: %q", m.menuNote)
	}
	pressSpecial(m, tcellui.KeyEnter)
	pressSpecial(m, tcellui.KeyEsc)
	if m.resetLifetimeConfirm || m.menuNote != "reset cancelled" {
		t.Fatalf("escape must cancel: %q", m.menuNote)
	}
	// Selecting anything else after arming cancels with the arrow keys too.
	pressSpecial(m, tcellui.KeyEnter)
	pressSpecial(m, tcellui.KeyDown)
	if m.resetLifetimeConfirm || m.menuNote != "reset cancelled" {
		t.Fatalf("an arrow key must cancel: %q", m.menuNote)
	}
}

func TestTopCtrlCQuitsDuringResetConfirmation(t *testing.T) {
	m, _ := menuModel(t)
	pressKey(m, 'm')
	m.menuSel = topMenuResetLifetime
	pressSpecial(m, tcellui.KeyEnter)
	if !m.resetLifetimeConfirm {
		t.Fatal("reset should require confirmation")
	}
	if eff := pressSpecial(m, tcellui.KeyCtrlC); eff != topQuit || !m.quit {
		t.Fatalf("Ctrl-C during confirmation must quit: eff=%v quit=%v", eff, m.quit)
	}
}

// resetSocketMock answers reset commands on a provider socket and reports the
// request it received, so the menu's guarded reset path is exercised end to
// end without a provider.
func resetSocketMock(t *testing.T, sockPath string) <-chan controlRequest {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	got := make(chan controlRequest, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		scanner := bufio.NewScanner(conn)
		if scanner.Scan() {
			var req controlRequest
			if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
				return
			}
			got <- req
			_ = json.NewEncoder(conn).Encode(controlResponse{OK: true})
		}
	}()
	return got
}

func TestTopResetRowsSendGuardedRequest(t *testing.T) {
	for _, tc := range []struct {
		name, cmd, note string
		sel             int
	}{
		{"lifetime", "reset_lifetime_traffic", "lifetime traffic reset", topMenuResetLifetime},
		{"clients", "reset_unique_clients", "unique clients reset", topMenuResetClients},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := menuModel(t)
			dir := t.TempDir()
			m.providers[0].StateDir = dir
			got := resetSocketMock(t, filepath.Join(dir, "provider.sock"))
			pressKey(m, 'm')
			m.menuSel = tc.sel
			pressSpecial(m, tcellui.KeyEnter)
			pressKey(m, 'R')
			req := <-got
			if req.Cmd != tc.cmd || req.Value != "RESET" {
				t.Fatalf("request = %+v", req)
			}
			if m.menuNote != tc.note {
				t.Fatalf("note = %q", m.menuNote)
			}
		})
	}
}

// A provider socket that is not there is a definite failure, not an unconfirmed
// reset, so the note says the reset failed.
func TestTopResetWithoutASocketFails(t *testing.T) {
	m, _ := menuModel(t)
	m.providers[0].StateDir = t.TempDir()
	pressKey(m, 'm')
	m.menuSel = topMenuResetClients
	pressSpecial(m, tcellui.KeyEnter)
	pressKey(m, 'R')
	if !strings.HasPrefix(m.menuNote, "reset failed: ") {
		t.Fatalf("note = %q, want a definite failure", m.menuNote)
	}
}
