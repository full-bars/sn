package urnettools

import (
	"strings"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

const (
	testKiB = 1024
	testMiB = 1024 * testKiB
	testGiB = 1024 * testMiB
	testTiB = 1024 * testGiB
)

// The traffic table prints every size in a human unit and sums the carriers.
func TestFormatExtenderTrafficHumanUnits(t *testing.T) {
	var b strings.Builder
	formatExtenderTraffic(&b, []ExtenderCarrierBytes{
		{Carrier: "tcp-443", IngressBytes: 1536, EgressBytes: 5 * testMiB, RateInBps: 2 * testKiB, RateOutBps: 3 * testMiB, LiveConns: 4, ConnsTotal: 90},
		{Carrier: "udp-443", IngressBytes: 3 * testGiB, EgressBytes: 2 * testTiB},
		{Carrier: "udp-4053"},
		{Carrier: "udp-53", IngressBytes: 7},
	})
	out := b.String()
	for _, want := range []string{
		"Traffic relayed", "carrier", "rate in", "connections",
		"tcp-443:", "1.5 KiB", "5.0 MiB", "2.0 KiB/s", "3.0 MiB/s", "4 now, 90 total",
		"udp-443:", "3.0 GiB", "2.0 TiB",
		"udp-53:", "7 B",
		"all:", // the totals row
	} {
		if !strings.Contains(out, want) {
			t.Errorf("traffic table is missing %q:\n%s", want, out)
		}
	}
	var none strings.Builder
	formatExtenderTraffic(&none, nil)
	if none.Len() != 0 {
		t.Errorf("no carriers must print nothing, got %q", none.String())
	}
}

// The Extender box of top shows one row per carrier that has carried traffic,
// with the ipv4 and ipv6 rows under a carrier that counted the family split.
func TestTopExtenderBoxShowsCarrierTraffic(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := internalsModel(t, clock)
	m.applyExtender(m.gen, ExtenderReading{Source: SourceControlSocket, RoleState: "active", Bound: true,
		CarrierBytes: []ExtenderCarrierBytes{
			{Carrier: "tcp-443", IngressBytes: 1200 * testMiB, EgressBytes: 4 * testGiB, LiveConns: 3},
			{Carrier: "udp-443", IngressBytes: 12 * testMiB, EgressBytes: 3 * testMiB},
			{Carrier: "udp-4053"},
		}})
	got, _ := showOnSim(t, m, 150, 50)
	for _, want := range []string{"tcp443", "1.2 GiB", "4.0 GiB", "udp443", "12.0 MiB"} {
		if !strings.Contains(got, want) {
			t.Errorf("top is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "udp4053") {
		t.Errorf("a carrier with no traffic must not take a row:\n%s", got)
	}
	for i, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
		if w := tui.StringWidth(line); w > 150 {
			t.Fatalf("row %d is %d cells wide", i, w)
		}
	}
}

// A carrier's family figures get their own rows under it, and only when one of
// them is non-zero.
func TestTopExtenderBoxShowsFamilyRows(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := internalsModel(t, clock)
	m.applyExtender(m.gen, ExtenderReading{Source: SourceControlSocket, RoleState: "active", Bound: true,
		CarrierBytes: []ExtenderCarrierBytes{
			{Carrier: "tcp-443", IngressBytes: 300 * testMiB, EgressBytes: 100 * testMiB, LiveConns: 3,
				IngressBytesV4: 200 * testMiB, IngressBytesV6: 100 * testMiB,
				EgressBytesV4: 80 * testMiB, EgressBytesV6: 20 * testMiB,
				LiveConnsV4: 2, LiveConnsV6: 1},
			{Carrier: "udp-443", IngressBytes: 12 * testMiB, EgressBytes: 3 * testMiB},
		}})
	lines := m.extenderLines()
	var tcpAt = -1
	for i, l := range lines {
		if l.key == "tcp443" {
			tcpAt = i
		}
	}
	if tcpAt < 0 || tcpAt+2 >= len(lines) {
		t.Fatalf("no family rows under tcp443: %+v", lines)
	}
	if lines[tcpAt+1].key != "  ipv4" || !strings.Contains(lines[tcpAt+1].value, "200.0 MiB") {
		t.Fatalf("expected an ipv4 row under tcp443, got %+v", lines[tcpAt+1])
	}
	if lines[tcpAt+2].key != "  ipv6" || !strings.Contains(lines[tcpAt+2].value, "100.0 MiB") {
		t.Fatalf("expected an ipv6 row under tcp443, got %+v", lines[tcpAt+2])
	}
	// The carrier with no family figures takes only its own row.
	count := 0
	for _, l := range lines {
		if l.key == "  ipv4" || l.key == "  ipv6" {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("expected exactly one ipv4 and one ipv6 row, got %d family rows: %+v", count, lines)
	}
}

// In a box too short for every row, a carrier's family pair is dropped before
// another carrier's total: a clipped pair hides one carrier's split, a clipped
// total hides the carrier.
func TestTopExtenderShortBoxKeepsEveryCarrierTotal(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := internalsModel(t, clock)
	m.applyExtender(m.gen, ExtenderReading{
		Source: SourceControlSocket, RoleState: "active", Bound: true, ActivatedV4: true, ActivatedV6: true,
		Ipv4: "198.51.100.7", Ipv6: "2001:db8::7",
		CarrierBytes: []ExtenderCarrierBytes{
			{Carrier: "tcp-443", IngressBytes: 1200 * testMiB, EgressBytes: 4 * testGiB,
				IngressBytesV4: 1000 * testMiB, IngressBytesV6: 200 * testMiB,
				EgressBytesV4: 3 * testGiB, EgressBytesV6: testGiB},
			{Carrier: "tcp-8443", IngressBytes: 12 * testMiB, EgressBytes: 3 * testMiB,
				IngressBytesV4: 10 * testMiB, IngressBytesV6: 2 * testMiB,
				EgressBytesV4: 2 * testMiB, EgressBytesV6: testMiB},
		},
	})

	// Four status rows plus two carrier totals need six. At exactly six rows no
	// family pair fits, and both carrier totals stay visible.
	b := tui.New(26, 6)
	m.drawExtender(b)
	out := b.String()
	for _, want := range []string{"tcp443", "tcp8443"} {
		if !strings.Contains(out, want) {
			t.Fatalf("a six row box hid the %s total:\n%s", want, out)
		}
	}
	if strings.Contains(out, "  ipv4") || strings.Contains(out, "  ipv6") {
		t.Fatalf("a six row box spent rows on a family pair before another carrier's total:\n%s", out)
	}

	// Two more rows: the first carrier's pair fits and the second carrier's
	// total still does.
	b = tui.New(26, 8)
	m.drawExtender(b)
	out = b.String()
	for _, want := range []string{"tcp443", "tcp8443", "  ipv4", "  ipv6"} {
		if !strings.Contains(out, want) {
			t.Fatalf("an eight row box hid %q:\n%s", want, out)
		}
	}
}

// The extender status table prints the family split as indented rows under the
// carrier, with no rate of its own, and only when a family figure is non-zero.
func TestFormatExtenderTrafficFamilyRows(t *testing.T) {
	var b strings.Builder
	formatExtenderTraffic(&b, []ExtenderCarrierBytes{
		{Carrier: "tcp-443", IngressBytes: 300 * testMiB, EgressBytes: 100 * testMiB, RateInBps: testMiB, RateOutBps: testKiB,
			LiveConns: 3, ConnsTotal: 40,
			IngressBytesV4: 200 * testMiB, IngressBytesV6: 100 * testMiB,
			EgressBytesV4: 80 * testMiB, EgressBytesV6: 20 * testMiB,
			LiveConnsV4: 2, LiveConnsV6: 1, ConnsTotalV4: 30, ConnsTotalV6: 10},
		{Carrier: "udp-443", IngressBytes: 5 * testMiB, EgressBytes: testMiB},
	})
	out := b.String()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	var carrier, v4, v6 int
	for i, line := range lines {
		switch {
		case strings.Contains(line, "tcp-443:"):
			carrier = i
		case strings.Contains(line, "  ipv4:"):
			v4 = i
		case strings.Contains(line, "  ipv6:"):
			v6 = i
		}
	}
	if !(carrier < v4 && v4 < v6) || v4 != carrier+1 || v6 != carrier+2 {
		t.Fatalf("expected ipv4 and ipv6 rows directly under tcp-443, got:\n%s", out)
	}
	if !strings.Contains(lines[v4], "200.0 MiB") || !strings.Contains(lines[v4], "80.0 MiB") ||
		!strings.Contains(lines[v4], "2 now, 30 total") {
		t.Fatalf("ipv4 row = %q", lines[v4])
	}
	if !strings.Contains(lines[v6], "100.0 MiB") || !strings.Contains(lines[v6], "20.0 MiB") ||
		!strings.Contains(lines[v6], "1 now, 10 total") {
		t.Fatalf("ipv6 row = %q", lines[v6])
	}
	if strings.Contains(lines[v4], "/s") || strings.Contains(lines[v6], "/s") {
		t.Fatalf("a family row must not claim a rate of its own:\n%s", out)
	}
	// The carrier with no family figures takes only its own row.
	if strings.Count(out, "  ipv4:") != 1 || strings.Count(out, "  ipv6:") != 1 {
		t.Fatalf("expected one family pair only:\n%s", out)
	}
}
