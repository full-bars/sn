package urnettools

import (
	"testing"
)

// The Internals box keeps its rows while the Extender list grows, because the
// Extender box takes what is left after Internals when the column can hold both.
func TestTopInternalsKeepsRowsWhenExtenderGrows(t *testing.T) {
	short := ExtenderReading{Source: SourceControlSocket, RoleState: "active", Bound: true,
		ActivatedV4: true, Ipv4: "198.51.100.7"}
	tall := short
	tall.ActivatedV6, tall.Ipv6 = true, "2001:db8:0:2b00::a"
	tall.DnsPorts = "53,5353"
	tall.Ports = []ExtenderPort{{Name: "tcp 443", Up: true}, {Name: "tcp 8443", Up: true}, {Name: "udp 443"}, {Name: "dns 53", Up: true}}

	for _, h := range []int{38, 40, 44, 52} {
		for name, rd := range map[string]ExtenderReading{"short": short, "tall": tall} {
			clock := &fakeClock{t: topBase}
			m := internalsModel(t, clock)
			m.applyExtender(m.gen, rd)
			got, _ := showOnSim(t, m, 120, h)
			if !m.withInternals {
				t.Fatalf("%s extender at 120x%d: Internals dropped\n%s", name, h, got)
			}
			if !m.showExtender {
				t.Fatalf("%s extender at 120x%d: Extender dropped\n%s", name, h, got)
			}
		}
	}
}
