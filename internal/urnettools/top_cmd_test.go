package urnettools

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/internal/tui/tcellui"
)

// stubTopCmd swaps the terminal and screen seams and isolates HOME, returning
// counters for how often discovery ran and a screen was opened.
func stubTopCmd(t *testing.T, isTTY bool, providers []Provider, openErr error) (discovered, opened *int) {
	t.Helper()
	stubStatus(t, providers, nil, false)
	origTTY, origOpen := topStdoutIsTerminal, topOpenScreen
	t.Cleanup(func() { topStdoutIsTerminal, topOpenScreen = origTTY, origOpen })
	discovered, opened = new(int), new(int)
	origDisc := discoverStatusFn
	discoverStatusFn = func() []Provider { *discovered++; return origDisc() }
	topStdoutIsTerminal = func() bool { return isTTY }
	topOpenScreen = func() (tcellui.Screen, error) {
		*opened++
		return nil, openErr
	}
	return discovered, opened
}

// `urtop` from cron, a pipe or a redirect has no terminal to draw on. It must
// say so and point at the scriptable command, and it must do so before it
// discovers providers or touches the terminal.
func TestCmdTopRefusesWithoutATerminalBeforeDoingAnythingElse(t *testing.T) {
	discovered, opened := stubTopCmd(t, false, []Provider{{Unit: "a", Running: true}}, nil)

	err := cmdTop(nil)
	if err == nil {
		t.Fatal("top without a terminal must fail")
	}
	for _, want := range []string{"interactive terminal", "urnet-tools status", "--json"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q should mention %q", err, want)
		}
	}
	if *discovered != 0 || *opened != 0 {
		t.Fatalf("nothing else may run first: discovery=%d screenOpens=%d", *discovered, *opened)
	}
}

// A bad flag is the operator's mistake and is reported as such, even without a
// terminal, since it would fail the same way on one.
func TestCmdTopRejectsABadIntervalBeforeTheTerminalCheck(t *testing.T) {
	stubTopCmd(t, false, nil, nil)
	err := cmdTop([]string{"--interval", "10ms"})
	if err == nil || !strings.Contains(err.Error(), "at least") {
		t.Fatalf("a too-small --interval should be rejected, got %v", err)
	}
}

// An explicitly empty --style value is rejected instead of falling back to
// the saved or default style, while omitting the flag keeps the saved style.
func TestCmdTopRejectsEmptyStyleFlag(t *testing.T) {
	for _, args := range [][]string{{"--style="}, {"--style", ""}} {
		stubTopCmd(t, false, nil, nil)
		err := cmdTop(args)
		if err == nil || !strings.Contains(err.Error(), `unknown style ""`) {
			t.Fatalf("cmdTop(%v) = %v, want unknown style error", args, err)
		}
	}
}

// If the terminal cannot be opened (a dumb terminal, a broken TERM), the error
// names the alternative rather than dumping a tcell error alone.
func TestCmdTopReportsAScreenThatCannotOpen(t *testing.T) {
	_, opened := stubTopCmd(t, true, []Provider{{Unit: "a", Running: true}}, errors.New("terminal too dumb"))

	err := cmdTop(nil)
	if err == nil {
		t.Fatal("an unopenable screen must fail")
	}
	if *opened != 1 {
		t.Fatalf("the screen should be tried once, got %d", *opened)
	}
	for _, want := range []string{"cannot open the terminal", "terminal too dumb", "urnet-tools status"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q should mention %q", err, want)
		}
	}
}

// --demo feeds synthetic snapshots so the screen can be looked at (and
// captured in tmux) without a provider. It must not discover providers: it is
// for a box that has none, and it must never read or write real state.
func TestCmdTopDemoSkipsDiscoveryAndNeedsNoProvider(t *testing.T) {
	discovered, opened := stubTopCmd(t, true, nil, errors.New("stop before drawing"))

	err := cmdTop([]string{"--demo"})
	if err == nil || !strings.Contains(err.Error(), "stop before drawing") {
		t.Fatalf("--demo with no providers should reach the screen, got %v", err)
	}
	if *discovered != 0 {
		t.Fatalf("--demo must not discover providers, discovery ran %d times", *discovered)
	}
	if *opened != 1 {
		t.Fatalf("the screen should be opened once, got %d", *opened)
	}
}

// The top command help must not promise the Resources popup key in split
// style, where S starts a capability scan.
func TestTopCobraHelpQualifiesBlendPopupKeys(t *testing.T) {
	long := newTopCmd().Long
	for _, want := range []string{
		"in blend style N X I E S open the Now, Extender, Internals, Events and Resources popups",
		"in split style N X I E open their popups and S starts a UDP and IPv6 capability scan",
	} {
		if !strings.Contains(long, want) {
			t.Fatalf("top help missing %q:\n%s", want, long)
		}
	}
}

func TestStripDemoFlag(t *testing.T) {
	cases := []struct {
		in       []string
		demo     bool
		wantRest []string
	}{
		{nil, false, nil},
		{[]string{"--demo"}, true, nil},
		{[]string{"--interval", "2s", "--demo", "--unit", "x"}, true, []string{"--interval", "2s", "--unit", "x"}},
		{[]string{"--unit", "x"}, false, []string{"--unit", "x"}},
	}
	for _, c := range cases {
		demo, rest := stripDemoFlag(c.in)
		if demo != c.demo || strings.Join(rest, " ") != strings.Join(c.wantRest, " ") {
			t.Errorf("stripDemoFlag(%v) = %v, %v; want %v, %v", c.in, demo, rest, c.demo, c.wantRest)
		}
	}
}

func TestDemoSourceProducesValidSnapshotsThatMove(t *testing.T) {
	t0 := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	now := t0
	src := newDemoTopSource(func() time.Time { return now })

	first, err := src.Fetch(Provider{})
	if err != nil || first == nil {
		t.Fatalf("demo fetch: %v %v", first, err)
	}
	if got := len(first.Rate.HistoryBps); got != 600 {
		t.Fatalf("history should be a full 10 minute ring of 600, got %d", got)
	}
	for i, v := range first.Rate.HistoryBps {
		if v < 0 {
			t.Fatalf("history[%d] = %v is negative", i, v)
		}
	}
	switch first.State {
	case "starting", "degraded", "idle", "flowing":
	default:
		t.Fatalf("state %q is not one the real snapshot uses", first.State)
	}
	if first.Proxies.Up+first.Proxies.Degraded+first.Proxies.Connecting+first.Proxies.Dead == 0 {
		t.Fatal("demo needs proxies to draw the pool panel")
	}
	if first.H3Mode != "on" {
		t.Fatalf("demo H3 mode = %q, want on", first.H3Mode)
	}
	if first.Sessions.Handshake == nil || len(first.Sessions.Handshake.Curves) == 0 {
		t.Fatalf("demo has no handshake funnel: %+v", first.Sessions)
	}

	tr, ok := src.(interface {
		FetchTraffic(Provider) (*LiveTraffic, error)
	})
	if !ok {
		t.Fatal("the demo source does not serve the light traffic reply")
	}
	lt, _ := tr.FetchTraffic(Provider{})
	now = t0.Add(37 * time.Second)
	moved, err := tr.FetchTraffic(Provider{})
	if err != nil {
		t.Fatal(err)
	}
	shares := transportWindowShares(lt.Transports, moved.Transports)
	if len(shares) != 4 || shares[0].Kind != "h3" || shares[0].Bytes == 0 || transportShareLabel(shares[0]) != "<1%" {
		t.Fatalf("demo did not produce a tiny H3 share: %+v", shares)
	}
	if got := transportConns("h3", moved.Transports); got != "1" {
		t.Fatalf("demo H3 conns = %q, want 1", got)
	}
	var carried uint64
	for _, share := range shares {
		carried += share.Bytes
	}
	if carried != moved.TotalBytes-lt.TotalBytes {
		t.Fatalf("demo transport bytes do not sum to total bytes: %+v", shares)
	}
	if dns := moved.Transports.DNS; dns.NextRetryMS == nil || dns.Failures == nil || dns.LastErrorClass != "timeout" {
		t.Fatalf("demo WhoDis has no retry details: %+v", dns)
	}

	later, _ := src.Fetch(Provider{})
	if later.UptimeSeconds <= first.UptimeSeconds {
		t.Fatal("uptime must advance with the clock")
	}
	if later.Rate.NowBps == first.Rate.NowBps && later.Rate.HistoryBps[599] == first.Rate.HistoryBps[599] {
		t.Fatal("the demo rate must move over time or the graph shows nothing")
	}
	// Deterministic: the same instant gives the same picture (goldens and
	// screen captures depend on it).
	again, _ := src.Fetch(Provider{})
	if again.Rate.NowBps != later.Rate.NowBps {
		t.Fatal("demo output must be a pure function of the clock")
	}
}
