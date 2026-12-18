package urnettools

import (
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/internal/tui"
)

// transportTestBase is the provider clock the transport goldens are drawn at.
var transportTestBase = topBase.Add(time.Hour).UnixNano()

// transportBlock builds a full transport block: every kind is reported, so a
// kind that carried nothing in the window is still an enabled kind.
func transportBlock(h3, h1, h1plus, dns, pump uint64) *LiveTransports {
	return &LiveTransports{
		H3:          &LiveTransport{BytesTx: h3, BytesRx: h3},
		H1WebSocket: &LiveTransport{BytesTx: h1, BytesRx: h1},
		H1Plus:      &LiveTransport{BytesTx: h1plus, BytesRx: h1plus},
		DNS:         &LiveTransport{BytesTx: dns, BytesRx: dns},
		DNSPump:     &LiveTransport{BytesTx: pump, BytesRx: pump},
	}
}

// transportsModel renders the Transports page over one window: prev is the
// reading a window back and cur the newest one.
func transportsModel(t *testing.T, th tui.Theme, w, h int, span time.Duration, prev, cur *LiveTransports) (*topModel, string) {
	t.Helper()
	clock := &fakeClock{t: topBase}
	m := newTestModel(th, topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	m.transportsHistory.push(transportTestBase, prev)
	m.transportsHistory.push(transportTestBase+int64(span), cur)
	i := pageByID("transports")
	if i < 0 {
		t.Fatal("the transports page is not in the table")
	}
	m.page = i
	b := tui.New(w, h)
	b.Fill(b.Rect(), ' ', tui.Style{})
	m.render(b)
	return m, b.String()
}

// mixedWindow is the app's shape: H3 carries most of it, H1 a third, the
// separate H1+ carrier a small share, WhoDis a trace, and the pump nothing.
func mixedWindow() (prev, cur *LiveTransports) {
	const mb = 1 << 20
	prev = transportBlock(0, 0, 0, 0, 0)
	cur = transportBlock(60*mb, 30*mb, 9*mb, mb, 0)
	h1, plus := int64(20), int64(5)
	cur.H1WebSocket.Up = &h1
	cur.H1Plus.Up = &plus
	return prev, cur
}

// Without a transport block the page still renders, says what is missing and
// what brings it in, and draws nothing else that could be read as data.
func TestTopTransportsPageNoDataYet(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	if _, _, _, _, ok := m.transportsData(); ok {
		t.Fatal("a provider without the block reported transport data")
	}
	m.page = pageByID("transports")
	b := tui.New(120, 40)
	b.Fill(b.Rect(), ' ', tui.Style{})
	m.render(b)
	text := b.String()
	for _, want := range []string{
		"Transports",
		"no transport data yet",
		"does not report transport counters",
		"when the miner reports its per-transport block",
		"[1 Overview] [2 Lanes] [3 Gauges] [4 Traffic] [5 Transports]",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("the no-data page is missing %q:\n%s", want, text)
		}
	}
	assertGolden(t, "top_page_transports_no_data", text)
}

// The page shows the window's share as a bar, a legend, the unused footer and
// the table, and the percents add up to 100.
func TestTopTransportsPageDrawsTheWindowShares(t *testing.T) {
	prev, cur := mixedWindow()
	m, text := transportsModel(t, tui.DefaultTheme(), 120, 40, time.Minute, prev, cur)

	for _, want := range []string{
		"Transports",
		"last 60s",
		"● H3 60%",
		"● H1 30%",
		"● H1+ 9%",
		"● whodis 1%",
		"unused ",
		"○ whodis pump",
		"transport",
		"share",
		"rate",
		"conns",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("page does not show %q:\n%s", want, text)
		}
	}
	shares, _, _, ready, ok := m.transportsData()
	if !ok || !ready {
		t.Fatalf("data ok=%v ready=%v, want both", ok, ready)
	}
	sum := 0
	for _, s := range shares {
		sum += s.Percent
	}
	if sum != 100 {
		t.Fatalf("whole percents sum to %d, want 100", sum)
	}
	assertGolden(t, "top_page_transports_mixed", text)
}

// A kind that carried less than a percent is still named, as <1%, rather than
// rounded down to a share of zero.
func TestTopTransportsPageShowsTinyShares(t *testing.T) {
	const mb = 1 << 20
	prev := transportBlock(0, 0, 0, 0, 0)
	cur := transportBlock(999*mb, mb, 0, 0, 0)
	shares := transportWindowShares(prev, cur)
	for _, s := range shares {
		if s.Kind == "h1_websocket" && transportShareLabel(s) != "<1%" {
			t.Fatalf("a tiny share is labelled %q, want <1%%", transportShareLabel(s))
		}
	}
}

// An idle window says so and lists every enabled kind as unused, because none
// of them carried anything.
func TestTopTransportsPageIdleWindow(t *testing.T) {
	block := transportBlock(1<<20, 2<<20, 0, 0, 0)
	_, text := transportsModel(t, tui.DefaultTheme(), 120, 40, time.Minute, block, block)
	if !strings.Contains(text, "idle") {
		t.Fatalf("an idle window does not say idle:\n%s", text)
	}
	for _, kind := range []string{"H3", "H1", "H1+", "whodis", "whodis pump"} {
		if !strings.Contains(text, "○ "+kind) {
			t.Fatalf("an idle window leaves %s out of the unused footer:\n%s", kind, text)
		}
	}
	if strings.Contains(text, "●") {
		t.Fatalf("an idle window shows a used marker:\n%s", text)
	}
}

// A counter that went down is skipped rather than read as negative traffic: the
// kind is unused and the rest of the window keeps its own shares.
func TestTopTransportsPageSkipsADecrease(t *testing.T) {
	const mb = 1 << 20
	prev := transportBlock(100*mb, 0, 0, 0, 0)
	cur := transportBlock(50*mb, 10*mb, 0, 0, 0)
	m, text := transportsModel(t, tui.DefaultTheme(), 120, 40, time.Minute, prev, cur)
	shares, _, _, _, ok := m.transportsData()
	if !ok {
		t.Fatal("no data")
	}
	for _, s := range shares {
		switch s.Kind {
		case "h3":
			if s.Used || s.Percent != 0 {
				t.Fatalf("h3 read as %d%% after its counter went down", s.Percent)
			}
		case "h1_websocket":
			if !s.Used || s.Percent != 100 {
				t.Fatalf("h1 read as %d%%, want the whole window", s.Percent)
			}
		}
	}
	if !strings.Contains(text, "○ H3") {
		t.Fatalf("a decreased counter is not in the unused footer:\n%s", text)
	}
	if !strings.Contains(text, "● H1 100%") {
		t.Fatalf("the kind that carried the window is not the whole legend:\n%s", text)
	}
}

// H1 and H1+ are two carriers: they take separate segments and separate rows,
// and the H1 line says how many live H1 connections run on the H1+ carrier.
func TestTopTransportsPageSplitsH1FromH1Plus(t *testing.T) {
	const mb = 1 << 20
	prev := transportBlock(0, 0, 0, 0, 0)
	cur := transportBlock(0, 50*mb, 50*mb, 0, 0)
	h1, plus := int64(15), int64(5)
	cur.H1WebSocket.Up = &h1
	cur.H1Plus.Up = &plus
	_, text := transportsModel(t, tui.DefaultTheme(), 120, 40, time.Minute, prev, cur)
	for _, want := range []string{"● H1 50%", "● H1+ 50%", "H1 connections: 20, of them 5 on the H1+ carrier (25%)"} {
		if !strings.Contains(text, want) {
			t.Fatalf("page does not show %q:\n%s", want, text)
		}
	}
	shares := transportWindowShares(prev, cur)
	cells := transportBarCells(shares, 40)
	for i, s := range shares {
		if (s.Kind == "h1_websocket" || s.Kind == "h1_plus") && cells[i] < 1 {
			t.Fatalf("%s has no bar segment", s.Kind)
		}
	}
}

// The bar covers the content width exactly, with at least one cell for every
// kind that carried traffic, at every size.
func TestTopTransportsPageBarTilesTheWidthExactly(t *testing.T) {
	prev, cur := mixedWindow()
	shares := transportWindowShares(prev, cur)
	for _, width := range []int{8, 20, 40, 78, 118} {
		cells := transportBarCells(shares, width)
		sum := 0
		for i, n := range cells {
			if n < 0 {
				t.Fatalf("width %d: negative cells for kind %d", width, i)
			}
			sum += n
		}
		if sum != width {
			t.Fatalf("width %d: cells sum to %d", width, sum)
		}
		if width >= 4 {
			for i, s := range shares {
				if s.Bytes > 0 && cells[i] == 0 {
					t.Fatalf("width %d: %s carried traffic but got no cell", width, s.Kind)
				}
			}
		}
	}
	for _, c := range []struct {
		name string
		w, h int
	}{
		{"120x40", 120, 40},
		{"80x24", 80, 24},
		{"72x20", 72, 20},
	} {
		_, text := transportsModel(t, tui.DefaultTheme(), c.w, c.h, time.Minute, prev, cur)
		for i, row := range strings.Split(text, "\n") {
			if tui.StringWidth(row) > c.w {
				t.Fatalf("%s: row %d is %d cells wide: %q", c.name, i, tui.StringWidth(row), row)
			}
		}
	}
}

// The caption names the effective H3 mode the snapshot reports, so the page
// that splits H3 from H1 also says which mode H3 is in.
func TestTopTransportsPageShowsH3Mode(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"on", "H3 mode: on (beside H1 on the direct slot)"},
		{"off", "H3 mode: off (H1 only)"},
		{"direct", "H3 mode: direct (fallbacks on the direct slot only)"},
		{"7", "H3 mode: top 7 (fallbacks on the direct slot and highest-ranked proxies)"},
		{"", ""},
	} {
		clock := &fakeClock{t: topBase}
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		snap := topFlowing(t)
		snap.H3Mode = tc.mode
		m.apply(0, snap, nil)
		m.page = pageByID("transports")
		b := tui.New(120, 40)
		b.Fill(b.Rect(), ' ', tui.Style{})
		m.render(b)
		text := b.String()
		if tc.want == "" {
			if strings.Contains(text, "H3 mode:") {
				t.Fatalf("an empty mode still printed a description:\n%s", text)
			}
			continue
		}
		if !strings.Contains(text, tc.want) {
			t.Fatalf("mode %q: page does not show %q:\n%s", tc.mode, tc.want, text)
		}
	}
}

// Mono and ASCII draw the same page with the plain glyphs.
func TestTopTransportsPageThemes(t *testing.T) {
	prev, cur := mixedWindow()
	for _, name := range []string{"mono", "colorblind"} {
		th := mustTheme(t, name)
		_, text := transportsModel(t, th, 100, 30, time.Minute, prev, cur)
		want := "● H3 60%"
		if th.ASCII {
			want = "* H3 60%"
		}
		if !strings.Contains(text, want) {
			t.Fatalf("%s: no legend entry %q:\n%s", name, want, text)
		}
		if th.ASCII && strings.ContainsAny(text, "█▌▐●○") {
			t.Fatalf("%s: an ASCII theme drew a block or dot glyph:\n%s", name, text)
		}
	}
}
