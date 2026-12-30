package miner

import (
	"bufio"
	"errors"
	"net"
	"strings"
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

func serveControlReply(t *testing.T, reply string) {
	t.Helper()
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	path, err := controlSocketPath()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = bufio.NewReader(conn).ReadString('\n')
		_, _ = conn.Write([]byte(reply + "\n"))
	}()
}

// Summary and activity must not render a measured zero pool when the provider
// could not read its proxy state, and must not render an older inclusive
// reply that counted the direct slot as a proxy.
func TestLiveProxyCountsRejectsUnknownOrInclusiveCounts(t *testing.T) {
	t.Run("unknown state", func(t *testing.T) {
		serveControlReply(t, `{"ok":true,"snapshot":{"proxies":{"up":0,"direct_excluded":true},"proxies_known":false}}`)
		got, err := liveProxyCounts()
		if err == nil {
			t.Fatalf("unknown counts accepted: %+v", got)
		}
		if !strings.Contains(liveCountsUnavailable(err), "could not read") {
			t.Fatalf("unknown counts error = %q", err)
		}
		if line := proxySummaryCounts(got, err); !strings.Contains(line, "n/a") {
			t.Fatalf("summary rendered unknown counts:\n%s", line)
		}
		if line := proxyActivityCounts(got, err); !strings.Contains(line, "n/a") {
			t.Fatalf("activity rendered unknown counts: %s", line)
		}
	})
	t.Run("inclusive legacy reply", func(t *testing.T) {
		serveControlReply(t, `{"ok":true,"snapshot":{"proxies":{"up":1},"proxies_known":true}}`)
		got, err := liveProxyCounts()
		if err == nil {
			t.Fatalf("inclusive counts accepted: %+v", got)
		}
		if !strings.Contains(liveCountsUnavailable(err), "direct") {
			t.Fatalf("inclusive counts error = %q", err)
		}
	})
	t.Run("known counts", func(t *testing.T) {
		serveControlReply(t, `{"ok":true,"snapshot":{"proxies":{"up":0,"direct_excluded":true},"proxies_known":true}}`)
		if got, err := liveProxyCounts(); err != nil {
			t.Fatalf("known counts rejected: %v (%+v)", err, got)
		}
	})
}
