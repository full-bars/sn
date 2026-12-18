package urnettools

import (
	"strings"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

// bytesModel renders the Bytes page over the flowing fixture, with the proxy
// counter sums the live reply carries.
func bytesModel(t *testing.T, w, h int) (*topModel, string) {
	t.Helper()
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	m.liveFamilyBytes = topFamilyBytes{
		ok:         true,
		billableV4: 80 << 20,
		billableV6: 20 << 20,
		totalV4:    130 << 20,
		totalV6:    30 << 20,
	}
	m.page = pageByID("bytes")
	if m.page < 0 {
		t.Fatal("the bytes page is not in the table")
	}
	b := tui.New(w, h)
	b.Fill(b.Rect(), ' ', tui.Style{})
	m.render(b)
	return m, b.String()
}

func TestTopBytesPageShowsSessionAndLifetime(t *testing.T) {
	_, text := bytesModel(t, 120, 40)
	for _, want := range []string{
		"Bytes",
		"session billable",
		"session moved",
		"lifetime billable",
		"lifetime moved",
		"proxy counter sums, restored history included",
		"billable ",
		"moved ",
		"ipv4 80.0 MiB (80%)",
		"ipv6 20.0 MiB (20%)",
		"moved counts every socket byte",
		"[6 Bytes]",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("the bytes page is missing %q:\n%s", want, text)
		}
	}
	// The family shares add up to 100.
	if !strings.Contains(text, "(80%)") || !strings.Contains(text, "(20%)") {
		t.Fatalf("family shares are not whole and split:\n%s", text)
	}
	assertGolden(t, "top_page_bytes", text)
}

// A provider that predates the directional counters says so instead of
// drawing zeros that read as no traffic.
func TestTopBytesPageUnavailableFamilySums(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	m.page = pageByID("bytes")
	b := tui.New(100, 30)
	b.Fill(b.Rect(), ' ', tui.Style{})
	m.render(b)
	if text := b.String(); !strings.Contains(text, "unavailable") {
		t.Fatalf("no unavailable line without the family counters:\n%s", text)
	}
}

// The page is offered only when the provider reports traffic, and b opens it.
func TestTopBytesPageAvailabilityAndKey(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, topIdle(t), nil)
	strip, _ := m.pageStrip(m.pageArea())
	for _, i := range strip {
		if topPages[i].id == "bytes" {
			t.Fatal("the bytes page is offered without traffic")
		}
	}
	m.apply(0, topFlowing(t), nil)
	pressRune(m, 'b')
	if got := m.selectedPage().id; got != "bytes" {
		t.Fatalf("b selected %q", got)
	}
}
