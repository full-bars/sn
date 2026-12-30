package urnettools

import (
	"strings"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

// The panel cannot render counts whose availability or direct-slot provenance
// is unknown.
func TestPanelRefusesUnknownOrInclusiveCounts(t *testing.T) {
	running := Provider{Running: true}
	stubPanelSnapshot(t, &NodeSnapshot{Proxies: SnapshotProxies{Up: 1}})
	if got := panelProxyText(running); !strings.Contains(got, "n/a") || !strings.Contains(got, "direct connection") {
		t.Fatalf("inclusive counts rendered: %q", got)
	}
	known := false
	stubPanelSnapshot(t, &NodeSnapshot{
		ProxiesKnown: &known,
		Proxies:      SnapshotProxies{Up: 5, DirectExcluded: true},
	})
	if got := panelProxyText(running); !strings.Contains(got, "n/a") || !strings.Contains(got, "could not read") {
		t.Fatalf("unknown counts rendered: %q", got)
	}
}

// The overview divides by the configured pool, held and trim capped included.
func TestOverviewTotalIncludesHeldAndTrimCapped(t *testing.T) {
	rows := buildOverviewRows([]Provider{{}}, []*NodeSnapshot{{Proxies: SnapshotProxies{
		Up: 100, Held: 20, Parked: 880, DirectExcluded: true,
	}}}, nil, tui.Theme{})
	if rows[0].proxiesUp != 100 || rows[0].proxiesTotal != 1000 {
		t.Fatalf("overview = %d/%d, want 100/1000", rows[0].proxiesUp, rows[0].proxiesTotal)
	}
}

// The status panel names the trim-parked proxies instead of omitting them from
// the not-connected breakdown.
func TestPanelProxyTextIncludesParked(t *testing.T) {
	stubPanelSnapshot(t, &NodeSnapshot{Proxies: SnapshotProxies{
		Up: 100, Held: 20, Parked: 880, DirectExcluded: true,
	}})
	got := panelProxyText(Provider{Running: true})
	if !strings.Contains(got, "900 not connected") || !strings.Contains(got, "20 held by the platform") || !strings.Contains(got, "880 parked") {
		t.Fatalf("panel = %q, want held and parked in the breakdown", got)
	}
}
