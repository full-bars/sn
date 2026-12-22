package urnettools

import (
	"strings"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

// The dashboard draws the strip with a second page registered, and the page
// keys reach both pages from it. The Traffic page's own chart keeps its
// rectangle: hiding the strip only gives the row back to the content.
func TestTopDashboardFrameWithPagesRegistered(t *testing.T) {
	m, _, text := pageModel(t, 120, 40)
	if pages, _ := m.pageStrip(m.pageArea()); len(pages) < 2 {
		t.Fatalf("the fixture should offer both pages, got %v", pages)
	}
	if m.contentRect.Y != 2 || m.contentRect.H != 37 {
		t.Fatalf("content rect = %+v, want the band under the strip at y=2 h=37", m.contentRect)
	}
	for _, label := range []string{"[1 Overview]", "[4 Traffic]", "[/] page", "p tabs"} {
		if !strings.Contains(text, label) {
			t.Fatalf("the dashboard frame is missing %q:\n%s", label, text)
		}
	}
}

// The strip draws both tabs, in order, with the current page marked and the
// content starting below it.
func TestTopPageStripDrawsBothTabs(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	m.page = pageByID("remote")
	renderFresh(m, b)
	lines := strings.Split(b.String(), "\n")
	if len(lines) < 3 {
		t.Fatalf("frame too short: %d lines", len(lines))
	}
	strip := lines[1]
	if !strings.Contains(strip, "[1 Overview]") || !strings.Contains(strip, "[4 Traffic]") {
		t.Fatalf("strip line %q is missing a tab", strip)
	}
	if strings.Index(strip, "[1 Overview]") > strings.Index(strip, "[4 Traffic]") {
		t.Fatalf("tabs are out of order: %q", strip)
	}
	if m.contentRect.Y != 2 || m.contentRect.H != 37 {
		t.Fatalf("content rect = %+v, want y=2 h=37 under the strip", m.contentRect)
	}
	// The current tab is drawn in reverse video and the other one is not.
	remote := regionRect(t, m, "page:remote")
	if got := b.Cell(remote.X, remote.Y).Style.Attrs; got&tui.AttrReverse == 0 {
		t.Fatalf("current tab style attrs = %v, want reverse", got)
	}
	overview := regionRect(t, m, "page:overview")
	if got := b.Cell(overview.X, overview.Y).Style.Attrs; got&tui.AttrReverse != 0 {
		t.Fatalf("the other tab must not be reversed")
	}
}

// A theme with no color and no attributes marks the current tab with a star
// instead, and carries no attributes anywhere.
func TestTopPageStripMonoAndASCII(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.MonoTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	m.page = pageByID("remote")
	b := tui.New(100, 30)
	renderFresh(m, b)
	strip := strings.Split(b.String(), "\n")[1]
	if !strings.Contains(strip, "*[4 Traffic]") {
		t.Fatalf("mono strip %q must mark the current tab with a star", strip)
	}
	if !strings.Contains(strip, "[1 Overview]") {
		t.Fatalf("mono strip %q lost the other tab", strip)
	}
	for y := 0; y < b.Height(); y++ {
		for x := 0; x < b.Width(); x++ {
			if a := b.Cell(x, y).Style.Attrs; a != 0 {
				t.Fatalf("cell (%d,%d) carries attrs %v in the mono theme", x, y, a)
			}
		}
	}
}

// The Traffic page draws the transfer chart and none of the dashboard's other
// panels, and a provider with no history never offers the page.
func TestTopRemotePage(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	m.page = pageByID("remote")
	renderFresh(m, b)
	text := b.String()
	for _, want := range []string{"Traffic", "billable", "total"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the Traffic page is missing %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"Proxies", "Events", "Resources"} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("the Traffic page drew the dashboard's %s panel:\n%s", unwanted, text)
		}
	}
	if regionByName(m.regions, "box:remote") == nil {
		t.Fatalf("the Traffic page recorded no hit region")
	}

	// No snapshot: the Traffic page is not offered at all. Lanes and Transports
	// stay to say the miner does not report its block yet.
	clock := &fakeClock{t: topBase}
	empty := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	b2 := tui.New(120, 40)
	renderFresh(empty, b2)
	if pages, _ := empty.pageStrip(empty.pageArea()); len(pages) != 3 {
		t.Fatalf("a provider with no history offers %v, want Overview, Lanes and Transports", pages)
	} else {
		for _, i := range pages {
			if topPages[i].id == "remote" {
				t.Fatal("a provider with no history must not offer the Traffic page")
			}
		}
	}
}

// The blend Traffic page must keep the chart's waiting/disconnected message
// when no transfer history is available instead of drawing zero bands.
func TestTopBlendTrafficPageShowsEmptyState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		conn   topConn
		errMsg string
		want   string
	}{
		{"waiting", topConnecting, "", "waiting for the provider"},
		{"disconnected", topDisconnected, "connection refused", "no data: connection refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{t: topBase}
			m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
			m.viewStyle = topStyleBlend
			m.conn = tc.conn
			m.lastErr = tc.errMsg
			m.page = pageByID("remote")
			b := tui.New(120, 40)
			renderFresh(m, b)
			out := b.String()
			if !strings.Contains(out, "Traffic") || !strings.Contains(out, tc.want) {
				t.Fatalf("blend Traffic empty state missing %q:\n%s", tc.want, out)
			}
			if strings.Contains(out, "3 MINUTES") {
				t.Fatalf("blend Traffic empty state drew zero-valued bands:\n%s", out)
			}
		})
	}
}

// A snapshot with empty Rate.HistoryBps but nonempty per-direction histories
// still has traffic for the blend page; the guard must not show the waiting
// message and hide it.
func TestTopBlendTrafficPageShowsDirectionsWithoutRateHistory(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.viewStyle = topStyleBlend
	snap := blendTestSnapshot(true)
	snap.Rate.HistoryBps = nil
	snap.Traffic.TotalHistoryBps = nil
	m.apply(0, snap, nil)
	if _, _, _, _, _, ok := m.remoteChartData(); ok {
		t.Fatal("test setup: remoteChartData should reject the empty rate history")
	}
	m.selectPageID("remote")
	b := tui.New(140, 40)
	renderFresh(m, b)
	out := b.String()
	if strings.Contains(out, "waiting for the provider") {
		t.Fatalf("blend Traffic hid direction histories behind the waiting message:\n%s", out)
	}
	for _, want := range []string{"3 MINUTES", "↑ TOTAL", "↓ TOTAL"} {
		if !strings.Contains(out, want) {
			t.Fatalf("blend Traffic missing %q for a directions-only snapshot:\n%s", want, out)
		}
	}
	if !m.remotePageAvailable(m.pageArea()) {
		t.Fatal("remote page was not offered in blend style with direction histories")
	}
}
