package urnettools

import (
	"fmt"
	"strings"
	"testing"
)

// The owner-approved block: N connected, M not connected with its parts, and
// the before-restart line. It replaces the old proxies row and saved up row.
func TestProxyBlockRendersOwnerLayout(t *testing.T) {
	s := &NodeSnapshot{
		State: "flowing",
		Proxies: SnapshotProxies{
			Up: 528, Connecting: 189, Held: 15, Degraded: 1, Dead: 0,
			SavedUnreached: 71,
		},
	}
	got := renderLiveBlock(s, liveOpts{}, "")
	want := "  proxies     528 connected\n" +
		"              205 not connected: 189 connecting, 15 held by the platform, 1 dropped\n" +
		"              Of the proxies that worked before the restart, 71 are not back yet\n"
	if !strings.Contains(got, want) {
		t.Fatalf("block mismatch:\n--- got ---\n%s\n--- want lines ---\n%s", got, want)
	}
	if strings.Contains(got, "saved up") {
		t.Fatalf("old saved up row still rendered:\n%s", got)
	}
}

// Zero parts are left out, including dead; the total is the exact sum of the
// parts that are listed.
func TestProxyBlockOmitsZeroParts(t *testing.T) {
	cases := []struct {
		name string
		p    SnapshotProxies
		want string
		bad  []string
	}{
		{
			name: "dead zero",
			p:    SnapshotProxies{Up: 10, Connecting: 2, Held: 1},
			want: "3 not connected: 2 connecting, 1 held by the platform",
			bad:  []string{"dropped", "dead"},
		},
		{
			name: "dropped zero",
			p:    SnapshotProxies{Up: 10, Dead: 2},
			want: "2 not connected: 2 dead",
			bad:  []string{"connecting", "dropped", "held"},
		},
		{
			name: "sum zero omits second line",
			p:    SnapshotProxies{Up: 10},
			want: "10 connected",
			bad:  []string{"not connected", "Of the proxies"},
		},
		{
			name: "saved zero omits third line",
			p:    SnapshotProxies{Up: 10, Degraded: 2},
			want: "2 not connected: 2 dropped",
			bad:  []string{"Of the proxies", "not back yet"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := renderLiveBlock(&NodeSnapshot{Proxies: c.p}, liveOpts{}, "")
			if !strings.Contains(out, c.want) {
				t.Fatalf("missing %q:\n%s", c.want, out)
			}
			for _, bad := range c.bad {
				if strings.Contains(out, bad) {
					t.Fatalf("unexpected %q:\n%s", bad, out)
				}
			}
			b := proxyPoolBreakdown(c.p)
			partsSum := 0
			for _, part := range b.Parts {
				var n int
				if _, err := fmt.Sscanf(part, "%d", &n); err != nil {
					t.Fatalf("part %q has no leading count: %v", part, err)
				}
				partsSum += n
			}
			if b.NotConnected != partsSum {
				t.Fatalf("not connected %d != sum of parts %d (%v)", b.NotConnected, partsSum, b.Parts)
			}
		})
	}
}

// singular/plural: the third line says "is" for one proxy and parts keep
// their singular form, including every part non-zero at once.
func TestProxyBlockSingularPluralAndDead(t *testing.T) {
	p := SnapshotProxies{
		Up: 1, Connecting: 1, Held: 1, Degraded: 1, Dead: 1,
		SavedUnreached: 1,
	}
	out := renderLiveBlock(&NodeSnapshot{Proxies: p}, liveOpts{}, "")
	for _, want := range []string{
		"1 connected",
		"4 not connected: 1 connecting, 1 held by the platform, 1 dropped, 1 dead",
		"Of the proxies that worked before the restart, 1 is not back yet",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, " are not back yet") {
		t.Fatalf("singular count used plural verb:\n%s", out)
	}
}

func TestProxyBlockWrapsWithinEightyColumns(t *testing.T) {
	s := &NodeSnapshot{Proxies: SnapshotProxies{
		Up: 528, Connecting: 189, Held: 15, Degraded: 1, Dead: 2, SavedUnreached: 71,
	}}
	out := renderLiveBlock(s, liveOpts{Width: 80}, "")
	for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if n := len([]rune(ln)); n > 80 {
			t.Fatalf("line is %d columns, want <= 80: %q", n, ln)
		}
	}
	for _, want := range []string{"528 connected", "207 not connected:", "1 dropped", "2 dead", "71 are not back yet"} {
		if !strings.Contains(out, want) {
			t.Fatalf("wrapped block lost %q:\n%s", want, out)
		}
	}
}

// Direct is never counted as a proxy: the direct capability row stays apart
// and adds nothing to the proxy counts.
func TestProxyBlockNeverCountsDirect(t *testing.T) {
	s := &NodeSnapshot{Proxies: SnapshotProxies{
		Up: 3, Direct: &SnapshotDirectCapability{UDP: "ok", IPv6: "yes"},
	}}
	out := renderLiveBlock(s, liveOpts{}, "")
	if !strings.Contains(out, "  proxies     3 connected\n") {
		t.Fatalf("proxy line wrong:\n%s", out)
	}
	if strings.Contains(out, "4 connected") {
		t.Fatalf("direct was counted as a proxy:\n%s", out)
	}
	if !strings.Contains(out, "  direct") {
		t.Fatalf("direct capability row missing:\n%s", out)
	}
}
