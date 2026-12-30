package miner

import (
	"errors"
	"testing"
)

// The parts of the summary add up to its total, and nothing that is down or
// held is called connecting.
func TestProxySummaryCounts(t *testing.T) {
	got := proxySummaryCounts(snapshotProxies{Up: 100, Degraded: 400, Parked: 500}, nil)
	want := "  Total proxies:      1000\n" +
		"  Up:                 100\n" +
		"  Connecting:         0\n" +
		"  Dropped:            400\n" +
		"  Dead:               0\n" +
		"  Held by platform:   0\n" +
		"  Parked:             500\n"
	if got != want {
		t.Fatalf("got:\n%swant:\n%s", got, want)
	}
	if got := proxySummaryCounts(snapshotProxies{}, errNoProviderControlSocket); got != "  Live counts:        n/a (the provider is not running)\n" {
		t.Fatalf("stopped: %q", got)
	}
	got = proxyActivityCounts(snapshotProxies{}, errors.New("i/o timeout"))
	if got != "Proxy counts: n/a (the provider did not answer: i/o timeout)" {
		t.Fatalf("silent: %q", got)
	}
}
