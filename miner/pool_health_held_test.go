package miner

import (
	"strings"
	"testing"
)

func heldReading(counts proxyPoolMemberCounts, target int) proxyPoolHealthReading {
	w := newProxyPoolHealthWindow(proxyPoolHealthInterval)
	return w.observeFor(counts, target, proxyPoolHealthInterval)
}

// A pool whose every admitted member is on a platform hold is neither starting
// up nor down: nothing failed and nothing is connecting.
func TestPoolVerdictAllHeldReadsHeld(t *testing.T) {
	r := heldReading(proxyPoolMemberCounts{Held: 7, PlatformHeld: 7}, 0)
	if r.Verdict != poolVerdictHeld {
		t.Fatalf("verdict=%q, want %q", r.Verdict, poolVerdictHeld)
	}
	got := proxyPoolVerdictSentence(r)
	want := "❤️ [health] Verdict: held — all 7 proxies are on a platform client limit hold (not a proxy fault); nothing can earn until it lifts."
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if strings.Contains(proxyPoolHealthLine(r), "verdict=\"down\"") {
		t.Fatal("a fully held pool must not be reported down")
	}
}

// Trim-held members are a pool decision, not a platform hold, so they alone
// never produce the held rung or the clause.
func TestPoolVerdictTrimHeldOnlyIsNotAPlatformHold(t *testing.T) {
	r := heldReading(proxyPoolMemberCounts{Up: 5, Held: 3}, 5)
	if r.Verdict != poolVerdictHealthy {
		t.Fatalf("verdict=%q, want healthy", r.Verdict)
	}
	if strings.Contains(proxyPoolVerdictSentence(r), "platform client limit hold") {
		t.Fatalf("trim-held members must not be called a platform hold: %q", proxyPoolVerdictSentence(r))
	}
}

// Held members count in the total the sentence names, and the sentence says N
// of M are on a platform hold, so half a pool on a hold never reads as "all up".
func TestPoolVerdictNamesPlatformHeldMembers(t *testing.T) {
	r := heldReading(proxyPoolMemberCounts{Up: 1000, Held: 1000, PlatformHeld: 1000}, 0)
	got := proxyPoolVerdictSentence(r)
	if !strings.Contains(got, "1000 of 2000 on a platform client limit hold (not a proxy fault).") {
		t.Fatalf("held clause missing: %q", got)
	}
	// down: one dead, rest held
	r = heldReading(proxyPoolMemberCounts{Dead: 2, Held: 3, PlatformHeld: 3}, 0)
	if r.Verdict != poolVerdictDown {
		t.Fatalf("verdict=%q, want down", r.Verdict)
	}
	if got := proxyPoolVerdictSentence(r); !strings.HasSuffix(got, "3 of 5 on a platform client limit hold (not a proxy fault).") {
		t.Fatalf("down verdict lacks the held clause: %q", got)
	}
	// connecting members keep the starting-up rung, with the clause
	r = heldReading(proxyPoolMemberCounts{Connecting: 2, Held: 2, PlatformHeld: 2}, 0)
	if r.Verdict != poolVerdictStartingUp {
		t.Fatalf("verdict=%q, want starting up", r.Verdict)
	}
}

// With nothing held the sentences are the ones the ladder always produced.
func TestPoolVerdictWithoutHeldIsUnchanged(t *testing.T) {
	r := heldReading(proxyPoolMemberCounts{Up: 4}, 0)
	want := "❤️ [health] Verdict: healthy — all 4 wanted proxies up, nothing needs attention."
	if got := proxyPoolVerdictSentence(r); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestEarningReasonHeld(t *testing.T) {
	for _, tc := range []struct {
		name    string
		earning bool
		up      int
		warmup  bool
		held    int
		want    string
	}{
		{"nothing up and held", false, 0, false, 3, "held"},
		{"nothing up and none held", false, 0, false, 0, "no_proxies"},
		{"held but proxies up", false, 2, false, 3, "idle"},
		{"warmup beats held", false, 0, true, 3, "warmup"},
		{"earning beats held", true, 0, false, 3, "-"},
	} {
		if got := earningReasonHeld(tc.earning, tc.up, 0, tc.warmup, tc.held); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
	if got := earningReason(false, 0, 0, false); got != "no_proxies" {
		t.Errorf("earningReason wrapper changed: %q", got)
	}
}

func TestProfitLineReasonHeld(t *testing.T) {
	line := profitLine(false, profitSample{population: 3, held: 3}, 0, 1, 0, trafficPeak{})
	if !strings.Contains(line, "reason=held") {
		t.Fatalf("profit line lacks reason=held: %q", line)
	}
}
