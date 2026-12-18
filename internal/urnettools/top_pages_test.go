package urnettools

import (
	"strings"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
	"github.com/urfoundation/sn/internal/tui/tcellui"
)

// pageModel is a model with a provider that reports history, rendered once at
// the given size.
func pageModel(t *testing.T, w, h int) (*topModel, *tui.Buffer, string) {
	t.Helper()
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	b := tui.New(w, h)
	b.Fill(b.Rect(), ' ', tui.Style{})
	m.render(b)
	return m, b, b.String()
}

// renderFresh renders m into a cleared buffer, so one screen is not confused
// with the one before it.
func renderFresh(m *topModel, b *tui.Buffer) {
	b.Fill(b.Rect(), ' ', tui.Style{})
	m.render(b)
}

// pressRune feeds one printable key to the model.
func pressRune(m *topModel, r rune) {
	pressKey(m, r)
}

// The dashboard draws the strip row too: the pages are visible without
// switching to one, so the content starts under the tabs.
func TestTopDashboardDrawsThePageStrip(t *testing.T) {
	m, _, text := pageModel(t, 120, 40)
	if m.contentRect.Y != 2 || m.contentRect.H != 37 {
		t.Fatalf("content rect = %+v, want the band under the strip at y=2 h=37", m.contentRect)
	}
	for _, label := range []string{"[1 Overview]", "[4 Traffic]", "[5 Transports]", "[6 Bytes]", "[/] page", "p tabs"} {
		if !strings.Contains(text, label) {
			t.Fatalf("the dashboard frame is missing %q:\n%s", label, text)
		}
	}
}

// The bracket keys and PgUp/PgDn move between the pages and wrap, and the
// digits jump straight to one.
func TestTopPageKeysSwitchPages(t *testing.T) {
	m, _, _ := pageModel(t, 120, 40)
	if m.page != 0 {
		t.Fatalf("a new model starts on page %d", m.page)
	}
	pressRune(m, ']')
	if got := m.selectedPage().id; got != "flow" {
		t.Fatalf("] selected %q", got)
	}
	pressRune(m, ']')
	if got := m.selectedPage().id; got != "panel" {
		t.Fatalf("the second ] selected %q", got)
	}
	pressRune(m, ']')
	if got := m.selectedPage().id; got != "remote" {
		t.Fatalf("the third ] selected %q", got)
	}
	pressRune(m, ']')
	// The direction and family pages need a provider block this snapshot does
	// not carry, so the strip skips from Traffic to Transports.
	if got := m.selectedPage().id; got != "transports" {
		t.Fatalf("the second ] selected %q", got)
	}
	pressRune(m, ']')
	if got := m.selectedPage().id; got != "bytes" {
		t.Fatalf("the third ] selected %q", got)
	}
	pressRune(m, ']')
	if got := m.selectedPage().id; got != "system" {
		t.Fatalf("the fourth ] selected %q", got)
	}
	pressRune(m, ']')
	if got := m.selectedPage().id; got != "overview" {
		t.Fatalf("] did not wrap, selected %q", got)
	}
	pressRune(m, '[')
	if got := m.selectedPage().id; got != "system" {
		t.Fatalf("[ selected %q", got)
	}
	pressRune(m, '[')
	if got := m.selectedPage().id; got != "bytes" {
		t.Fatalf("the second [ selected %q", got)
	}
	pressRune(m, '1')
	if got := m.selectedPage().id; got != "overview" {
		t.Fatalf("1 selected %q", got)
	}
	pressRune(m, '2')
	if got := m.selectedPage().id; got != "flow" {
		t.Fatalf("2 selected %q", got)
	}
	pressRune(m, '3')
	if got := m.selectedPage().id; got != "panel" {
		t.Fatalf("3 selected %q", got)
	}
	pressRune(m, '4')
	if got := m.selectedPage().id; got != "remote" {
		t.Fatalf("4 selected %q", got)
	}
	pressRune(m, '5')
	if got := m.selectedPage().id; got != "transports" {
		t.Fatalf("5 selected %q", got)
	}
	pressRune(m, '6')
	if got := m.selectedPage().id; got != "bytes" {
		t.Fatalf("6 selected %q", got)
	}
	pressRune(m, '9')
	// Only seven pages are offered, so the digit changes nothing.
	if got := m.selectedPage().id; got != "bytes" {
		t.Fatalf("9 selected an unavailable page: %q", got)
	}
	// The page keys belong to the overview, the help and the menu.
	m.help = true
	pressRune(m, '1')
	if got := m.selectedPage().id; got != "bytes" {
		t.Fatalf("a page key acted with help open, selected %q", got)
	}
	m.help = false
}

// p hides the strip for the session and gives its row back to the page. The
// hints stay, because they are the way back to both the pages and the tabs.
func TestTopPageStripToggle(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	pressRune(m, 'p')
	b.Fill(b.Rect(), ' ', tui.Style{})
	m.render(b)
	text := b.String()
	if strings.Contains(text, "[1 Overview]") {
		t.Fatalf("the strip is still drawn after p:\n%s", text)
	}
	if m.contentRect.Y != 1 || m.contentRect.H != 38 {
		t.Fatalf("content rect = %+v, want the strip row back at y=1 h=38", m.contentRect)
	}
	for _, label := range []string{"[/] page", "p tabs"} {
		if !strings.Contains(text, label) {
			t.Fatalf("hidden tabs lost the %q hint:\n%s", label, text)
		}
	}
	pressRune(m, 'p')
	b.Fill(b.Rect(), ' ', tui.Style{})
	m.render(b)
	if !strings.Contains(b.String(), "[4 Traffic]") {
		t.Fatal("p did not bring the strip back")
	}
}

// The compact view below the full layout's minimum keeps every row for its
// graph: no strip, and the page keys do nothing.
func TestTopPageStripNeedsTheFullLayout(t *testing.T) {
	m, _, text := pageModel(t, 70, 18)
	if strings.Contains(text, "[1 Overview]") {
		t.Fatalf("the compact view drew a page strip:\n%s", text)
	}
	pressRune(m, ']')
	if m.page != 0 {
		t.Fatalf("a page key moved the compact view to page %d", m.page)
	}
}

// Clicking a tab selects that page and clicking the hint steps to the next.
func TestTopPageTabsAreClickable(t *testing.T) {
	m, _, _ := pageModel(t, 120, 40)
	var tab tui.Rect
	for _, r := range m.regions {
		if r.Name == "page:transports" {
			tab = r.Rect
			break
		}
	}
	if tab.W == 0 {
		t.Fatal("no page:transports hit region")
	}
	m.handle(mouseEv(tcellui.MousePress, tcellui.MouseLeft, tab.X+1, tab.Y))
	if got := m.selectedPage().id; got != "transports" {
		t.Fatalf("the tab click selected %q", got)
	}
	m.handle(mouseEv(tcellui.MousePress, tcellui.MouseLeft, tab.X+1, tab.Y))
	if got := m.selectedPage().id; got != "transports" {
		t.Fatalf("a second click on the selected tab selected %q", got)
	}
}
