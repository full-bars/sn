package urnettools

import (
	"reflect"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
	"github.com/urfoundation/sn/internal/tui/tcellui"
)

func TestTopScanKeySendsCommand(t *testing.T) {
	prev := sendTopScanRequest
	t.Cleanup(func() { sendTopScanRequest = prev })
	var got controlRequest
	sendTopScanRequest = func(sockPath string) (controlResponse, error) {
		got = controlRequest{Cmd: "proxy_scan"}
		return controlResponse{OK: true, Value: "started"}, nil
	}
	m := topHeatGridModel(t, tui.DefaultTheme(), 3)
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 's'})
	if got.Cmd != "proxy_scan" {
		t.Fatalf("command=%q, want proxy_scan", got.Cmd)
	}
}

func TestTopScanMenuRowSendsCommandWithoutSavingSettings(t *testing.T) {
	prev := sendTopScanRequest
	t.Cleanup(func() { sendTopScanRequest = prev })
	calls := 0
	sendTopScanRequest = func(sockPath string) (controlResponse, error) {
		calls++
		return controlResponse{OK: true, Value: "started"}, nil
	}
	m := topHeatGridModel(t, tui.DefaultTheme(), 3)
	before := m.settings()
	m.menuSel = topMenuScan
	m.menuCycle(1)
	if calls != 1 {
		t.Fatalf("scan command calls=%d, want 1", calls)
	}
	if !reflect.DeepEqual(m.settings(), before) {
		t.Fatalf("an action row changed saved settings: before=%+v after=%+v", before, m.settings())
	}
}
