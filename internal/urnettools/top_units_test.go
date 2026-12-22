package urnettools

import (
	"strings"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
	"github.com/urfoundation/sn/internal/tui/tcellui"
)

func TestTopUnitsKeyTogglesBetweenBinaryAndDecimal(t *testing.T) {
	t.Cleanup(func() { tui.SetDecimalUnits(false) })
	tui.SetDecimalUnits(false)
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	press := func(r rune) { m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: r}) }

	if tui.DecimalUnits() {
		t.Fatal("top starts in decimal units, want binary")
	}
	press('u')
	if !tui.DecimalUnits() {
		t.Fatal("u did not switch to decimal units")
	}
	press('U')
	if tui.DecimalUnits() {
		t.Fatal("U did not switch back to binary units")
	}
	found := false
	for _, line := range helpLines {
		found = found || strings.HasPrefix(line, "u ")
	}
	if !found {
		t.Fatal("the ? help does not list the u key")
	}
}

func TestTopBytesPairFollowsTheUnitChoice(t *testing.T) {
	t.Cleanup(func() { tui.SetDecimalUnits(false) })
	tui.SetDecimalUnits(false)
	if got := topBytesPair(1.8*1024*1024*1024, 4*1024*1024*1024); got != "1.8/4.0 GiB" {
		t.Fatalf("binary pair = %q", got)
	}
	if got := topBytesPair(512*1024*1024, 768*1024*1024); got != "512/768 MiB" {
		t.Fatalf("binary MiB pair = %q", got)
	}
	tui.SetDecimalUnits(true)
	if got := topBytesPair(1.8e9, 4e9); got != "1.8/4.0 GB" {
		t.Fatalf("decimal pair = %q", got)
	}
	if got := topBytesPair(512e6, 768e6); got != "512/768 MB" {
		t.Fatalf("decimal MB pair = %q", got)
	}
}
func TestTopBytePairFollowsTheUnitChoice(t *testing.T) {
	t.Cleanup(func() { tui.SetDecimalUnits(false) })
	tui.SetDecimalUnits(false)
	if got := topBytePair(1<<30, 4<<30); got != "1.0/4.0 GiB" {
		t.Fatalf("binary pair = %q", got)
	}
	if got := topBytePair(512<<20, 2<<30); got != "0.5/2.0 GiB" {
		t.Fatalf("binary pair keeps both sides in the selected unit: %q", got)
	}
	tui.SetDecimalUnits(true)
	if got := topBytePair(1e9, 4e9); got != "1.0/4.0 GB" {
		t.Fatalf("decimal pair = %q", got)
	}
	if got := topBytePair(500e6, 1e9); got != "0.5/1.0 GB" {
		t.Fatalf("decimal pair keeps both sides in the selected unit: %q", got)
	}
	if got := topBytePair(500e3, 750e3); got != "500.0/750.0 kB" {
		t.Fatalf("decimal kB pair = %q", got)
	}
}
