package urnettools

import (
	"strings"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
	"github.com/urfoundation/sn/internal/tui/tcellui"
)

func TestTopDiagnosticPanels(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	for _, tc := range []struct {
		key   rune
		label string
	}{{'a', "Alerts"}, {'i', "Resource gauges"}, {'v', "Extender carriers"}} {
		m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: tc.key})
		b := tui.New(100, 30)
		m.render(b)
		if !strings.Contains(b.String(), tc.label) {
			t.Fatalf("%c did not display %s", tc.key, tc.label)
		}
		m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyEsc})
		if m.panel != "" {
			t.Fatalf("%c: Escape did not close panel", tc.key)
		}
	}
}

func TestTopAlertsPrioritizeFailures(t *testing.T) {
	m := panelGoldenState(t)
	m.extender.RoleState = "error"
	b := tui.New(80, 1)
	m.drawAlertBanner(b)
	if !strings.Contains(b.String(), "Extender refusing") {
		t.Fatalf("severe alert hidden: %s", b.String())
	}
}

func TestTopMissingThreadCountIsNotZero(t *testing.T) {
	m := panelGoldenState(t)
	limit := uint64(512)
	m.snap.Resources.Threads, m.snap.Resources.TasksMax = nil, &limit
	b := tui.New(80, 5)
	m.drawGauges(b)
	if strings.Contains(b.String(), "threads") {
		t.Fatalf("missing threads shown: %s", b.String())
	}
}

// At 80x20 the Now popup has room for the state reason or the optional peaks
// block, never both when the reason wraps. The reason must stay visible, and
// a tall terminal keeps every optional section.
func TestNowPopupKeepsStateReasonAtConstrainedHeight(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	snap, _ := topFlowingWithFamily(t)
	snap.State = "degraded"
	reason := "all proxies down: no route to host and no uplink available for the configured proxy list"
	snap.StateReason = &reason
	m.apply(0, snap, nil)
	m.peaks.billable.live = snap.Rate.NowBps
	m.peaks.total.live = snap.Traffic.TotalNowBps
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'N'})

	short := tui.New(80, 20)
	m.render(short)
	out := short.String()
	for _, want := range []string{"no route to host", "configured proxy list"} {
		if !strings.Contains(out, want) {
			t.Fatalf("80x20 Now popup hid the state reason %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "peak/s") {
		t.Fatalf("80x20 Now popup kept peaks that crowd out the reason:\n%s", out)
	}

	tall := tui.New(120, 40)
	m.render(tall)
	tallOut := tall.String()
	for _, want := range []string{"family", "peak/s", "no route to host", "configured proxy list"} {
		if !strings.Contains(tallOut, want) {
			t.Fatalf("120x40 Now popup dropped optional section %q:\n%s", want, tallOut)
		}
	}
}
