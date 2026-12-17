package urnettools

import (
	"strings"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

func bytesPageModelWithExtender(t *testing.T, r ExtenderReading) *topModel {
	t.Helper()
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	snap, lt := topFlowingWithFamily(t)
	m.apply(0, snap, nil)
	m.applyTraffic(0, lt, nil)
	m.extender = r
	return m
}

// The bytes page lists every extender carrier, including the ones that have
// moved nothing yet, so the per-port breakdown is there before traffic arrives.
// A provider that sends no lifetime totals is counted since it started.
func TestBytesPageExtenderCarriers(t *testing.T) {
	r := ExtenderReading{
		Source: SourceControlSocket,
		CarrierBytes: []ExtenderCarrierBytes{
			{Carrier: "tcp-443", IngressBytes: 3 << 20, EgressBytes: 5 << 20, LiveConns: 2, RateInBps: 1 << 20,
				IngressBytesV4: 2 << 20, EgressBytesV4: 4 << 20, IngressBytesV6: 1 << 20, EgressBytesV6: 1 << 20},
			{Carrier: "udp-443"}, {Carrier: "udp-4053"}, {Carrier: "udp-53"},
		},
	}
	m := bytesPageModelWithExtender(t, r)
	b := tui.New(100, 30)
	m.drawBytesPage(b, b.Rect())
	got := b.String()
	for _, want := range []string{
		"Extender since start", "8.0 MiB relayed",
		"tcp-443", "2 live", "all ports", "ipv4 75%  ipv6 25%",
		"udp-443", "udp-4053", "udp-53", "0 B", "idle",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}

// With saved lifetime totals the page counts over the lifetime, says when the
// count began, and the e key switches it to the count since the provider started.
func TestBytesPageExtenderLifetimeAndToggle(t *testing.T) {
	r := ExtenderReading{
		Source: SourceControlSocket, CarrierBytesSinceUnixMs: 1_790_000_000_000,
		CarrierBytes: []ExtenderCarrierBytes{{
			Carrier: "tcp-443", IngressBytes: 1 << 20, EgressBytes: 1 << 20,
			LifetimeIngressBytes: 6 << 30, LifetimeEgressBytes: 2 << 30,
			LifetimeIngressBytesV4: 6 << 30, LifetimeEgressBytesV4: 2 << 30,
		}},
	}
	m := bytesPageModelWithExtender(t, r)
	for i, p := range topPages {
		if p.id == "bytes" {
			m.page = i
		}
	}
	draw := func() string {
		b := tui.New(100, 30)
		m.drawBytesPage(b, b.Rect())
		return b.String()
	}
	got := draw()
	for _, want := range []string{"Extender lifetime", "8.0 GiB relayed", "counting since 2026-09-21", "e: since start"} {
		if !strings.Contains(got, want) {
			t.Errorf("lifetime view is missing %q:\n%s", want, got)
		}
	}
	pressRune(m, 'e')
	got = draw()
	for _, want := range []string{"Extender since start", "2.0 MiB relayed", "e: lifetime"} {
		if !strings.Contains(got, want) {
			t.Errorf("since-start view is missing %q:\n%s", want, got)
		}
	}
}

// The stacked bars say which glyph is IPv4 and which is IPv6 when the terminal
// cannot draw the blocks or colors.
func TestBytesPageExtenderASCIIBars(t *testing.T) {
	r := ExtenderReading{
		Source: SourceControlSocket,
		CarrierBytes: []ExtenderCarrierBytes{{Carrier: "tcp-443", IngressBytes: 4 << 20,
			IngressBytesV4: 3 << 20, IngressBytesV6: 1 << 20}},
	}
	m := bytesPageModelWithExtender(t, r)
	m.theme.ASCII = true
	b := tui.New(100, 30)
	m.drawBytesPage(b, b.Rect())
	got := b.String()
	if !strings.Contains(got, "# ipv4 75%  = ipv6 25%") || !strings.Contains(got, "#") || !strings.Contains(got, "=") {
		t.Errorf("the ASCII bar does not name its glyphs:\n%s", got)
	}
	for _, r := range got {
		if r > 0x7e && r != '\n' && r != '╭' && r != '╮' && r != '╰' && r != '╯' && r != '│' && r != '─' && r != '↓' && r != '↑' {
			t.Errorf("a non-ASCII glyph %q drew in ASCII mode:\n%s", r, got)
			break
		}
	}
}

// With the extender off, or with no reading, the page is as it was.
func TestBytesPageExtenderHiddenWhenOff(t *testing.T) {
	for name, r := range map[string]ExtenderReading{
		"off":        {Source: SourceUnknown, CarrierBytes: []ExtenderCarrierBytes{{Carrier: "tcp-443"}}},
		"no reading": {},
	} {
		t.Run(name, func(t *testing.T) {
			m := bytesPageModelWithExtender(t, r)
			b := tui.New(60, 24)
			m.drawBytesPage(b, b.Rect())
			if got := b.String(); strings.Contains(got, "extender relayed") || strings.Contains(got, "tcp-443") {
				t.Fatalf("extender block drew:\n%s", got)
			}
		})
	}
}

// A short box keeps one row per carrier before it draws the notes or the bar of
// all ports, and never draws past the box.
func TestBytesPageExtenderShortBox(t *testing.T) {
	carrier := func(name string) ExtenderCarrierBytes {
		return ExtenderCarrierBytes{Carrier: name, IngressBytes: 1 << 20, IngressBytesV4: 1 << 20, LiveConnsV4: 1}
	}
	r := ExtenderReading{
		Source:       SourceControlSocket,
		CarrierBytes: []ExtenderCarrierBytes{carrier("tcp-443"), carrier("udp-443"), carrier("udp-4053"), carrier("udp-53")},
	}
	m := bytesPageModelWithExtender(t, r)
	// The box has 2 frame rows. The totals take rows 0 to 8 and the headline row
	// 10, so a height of 17 leaves rows 11 to 16 for 4 carriers and one note.
	b := tui.New(60, 19)
	m.drawBytesPage(b, b.Rect())
	got := b.String()
	for _, want := range []string{"tcp-443", "udp-443", "udp-4053", "udp-53"} {
		if !strings.Contains(got, want) {
			t.Errorf("carrier %q was dropped:\n%s", want, got)
		}
	}
	if strings.Contains(got, "all ports") {
		t.Errorf("the all-ports bar drew while a carrier row would not fit:\n%s", got)
	}
	// One row fewer and the note goes before any carrier does.
	b = tui.New(60, 18)
	m.drawBytesPage(b, b.Rect())
	got = b.String()
	for _, want := range []string{"tcp-443", "udp-443", "udp-4053", "udp-53"} {
		if !strings.Contains(got, want) {
			t.Errorf("carrier %q was dropped for a note in a box of height 16:\n%s", want, got)
		}
	}
}
