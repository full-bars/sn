package urnettools

import (
	"strings"
	"testing"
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
