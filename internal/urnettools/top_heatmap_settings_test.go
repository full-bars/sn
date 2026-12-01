package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfoundation/sn/internal/tui"
)

func TestHeatmapStyleMenuCycles(t *testing.T) {
	m, path := menuModel(t)
	m.menuSel = topMenuHeatmap
	m.menuCycle(-1)
	if got := m.proxyHeatmapStyle; got != heatmapTimeline {
		t.Fatalf("left from Glow = %v, want Timeline", got)
	}
	m.menuCycle(1)
	if got := m.proxyHeatmapStyle; got != heatmapGlow {
		t.Fatalf("right from Timeline = %v, want Glow", got)
	}
	m.menuCycle(1)
	if got := loadTopSettings(path).ProxyHeatmapStyle; got != heatmapAurora {
		t.Fatalf("saved style = %v, want Aurora", got)
	}
}

func TestHeatmapStyleSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "top.conf")
	for _, style := range heatmapStyles {
		if err := saveTopSettings(path, topSettings{ProxyHeatmapStyle: style}); err != nil {
			t.Fatal(err)
		}
		loaded := loadTopSettings(path)
		if loaded.ProxyHeatmapStyle != style {
			t.Fatalf("got %v, want %v", loaded.ProxyHeatmapStyle, style)
		}
		var model topModel
		model.applySettings(loaded)
		if got := model.settings().ProxyHeatmapStyle; got != style {
			t.Fatalf("model got %v, want %v", got, style)
		}
	}
	if err := os.WriteFile(path, []byte("proxy.heatmap_style = invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadTopSettings(path).ProxyHeatmapStyle; got != heatmapGlow {
		t.Fatalf("unknown style = %v, want Glow", got)
	}
}

func TestHeatmapStyleMenuRowShowsTheChosenStyle(t *testing.T) {
	m, _ := menuModel(t)
	m.menuSel = topMenuHeatmap
	m.menuCycle(1)
	if m.proxyHeatmapStyle != heatmapAurora {
		t.Fatalf("menus cycle gave %v, want Aurora", m.proxyHeatmapStyle)
	}
	b := tui.New(100, 30)
	m.drawMenu(b)
	text := b.String()
	for _, want := range []string{"Heatmap style", "Aurora"} {
		if !strings.Contains(text, want) {
			t.Fatalf("menu does not show %q:\n%s", want, text)
		}
	}
}
