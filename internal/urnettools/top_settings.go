package urnettools

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/urfoundation/sn/internal/tui"
)

// What the `top` menu remembers between runs: the color theme and the graph
// style. It lives in one small key=value file under the user's config
// directory. Reading is forgiving (a missing, unreadable or garbled file is
// just "no settings") because a display preference must never stop top from
// starting; writing reports its error so the menu can say the choice did not
// stick.

type topSettings struct {
	Theme                 string       // a tui.ThemeNames entry, or "" for the environment's choice
	Graph                 string       // a tui.GraphSymbolNames entry, or "" for braille
	Style                 string       // a topStyleNames entry, or "" for split
	GraphWindow           string       // a topGraphWindowNames entry, or "" for the default level
	ProxyAfterglowSeconds int          // 0 selects the default
	ProxyMotion           string       // empty selects pulse
	ProxyHeatmapStyle     heatmapStyle // zero selects Glow
	ProxyHeatmapView      heatmapView  // zero selects Health
	// The operator's arrangement of the top screen, drawn by their own hand:
	// how wide the right column is and where the box dividers sit. Zero or a
	// missing value means the default for the terminal size.
	LayoutSideWidth int            // explicit right column width; 0 = auto
	LayoutDividers  map[string]int // divider name -> content row index
	// Logo is the ui.logo setting for the commands that print outside top.
	// nil means the operator never chose, and the default is on.
	Logo *bool
}

// logoOn reports whether the program may draw its logo. The default is on.
func (s topSettings) logoOn() bool { return s.Logo == nil || *s.Logo }

// parseOnOff reads the on/off spellings a settings file or an environment
// variable may hold.
func parseOnOff(value string) (on, ok bool) {
	v := strings.ToLower(strings.TrimSpace(value))
	switch v {
	case "on", "true", "1", "yes":
		return true, true
	case "off", "false", "0", "no":
		return false, true
	}
	return false, false
}

// topSettingsPath is ~/.config/urnet-tools/top.conf (or the platform's
// equivalent). Empty when there is no config directory, which turns
// persistence off.
func topSettingsPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "urnet-tools", "top.conf")
}

// loadTopSettings reads the file. Unknown keys and comments are skipped, and so
// is anything that does not name a real theme or style, so a stale or hand-
// edited file cannot select something that is not there.
func loadTopSettings(path string) topSettings {
	var s topSettings
	if path == "" {
		return s
	}
	f, err := os.Open(path)
	if err != nil {
		return s
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, val = strings.TrimSpace(key), strings.Trim(strings.TrimSpace(val), `"`)
		switch {
		case key == "theme":
			if _, ok := tui.ThemeByName(val); ok {
				s.Theme = val
			}
		case key == "graph":
			if _, ok := tui.GraphSymbolsByName(val); ok {
				s.Graph = val
			}
		case key == "style":
			if id, ok := topStyleByName(val); ok {
				s.Style = string(id)
			}
		case key == "proxy.heatmap_style":
			s.ProxyHeatmapStyle = parseHeatmapStyle(val)
		case key == "proxy.heatmap_view":
			s.ProxyHeatmapView = parseHeatmapView(val)
		case key == "graph.window":
			if _, ok := topGraphWindowIndex(val); ok {
				s.GraphWindow = val
			}
		case key == "proxy.afterglow_seconds":
			if v, err := strconv.Atoi(val); err == nil && v >= 1 && v <= 60 {
				s.ProxyAfterglowSeconds = v
			}
		case key == "proxy.motion":
			if val == "off" || val == "flash" || val == "pulse" {
				s.ProxyMotion = val
			}
		case key == "layout.side_width":
			if v, err := strconv.Atoi(val); err == nil && v >= 0 {
				s.LayoutSideWidth = v
			}
		case strings.HasPrefix(key, "layout.divider."):
			if v, err := strconv.Atoi(val); err == nil && v > 0 {
				if s.LayoutDividers == nil {
					s.LayoutDividers = map[string]int{}
				}
				s.LayoutDividers[strings.TrimPrefix(key, "layout.divider.")] = v
			}
		case key == "ui.logo":
			if on, ok := parseOnOff(val); ok {
				s.Logo = &on
			}
		}
	}
	return s
}

// ensureConfigDir creates the settings directory if it is missing and reports
// whether THIS call created it. The caller uses that to hand a directory it
// owns to the invoking user; an existing directory is never touched, so this
// cannot take over a directory the user created themselves.
func ensureConfigDir(dir string) (created bool, err error) {
	if _, err := os.Stat(dir); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	return true, nil
}

// saveTopSettings writes the file through a temporary file and a rename, so a
// crash mid-write never leaves half a file behind.
func saveTopSettings(path string, s topSettings) error {
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	// MkdirAll leaves a root-owned directory behind when the first save runs
	// under sudo with HOME preserved: chownConfigFdToDirOwner then reads THAT
	// directory's owner, finds root, and changes nothing — so the user's next
	// non-sudo save cannot create a temp file in it. Hand a directory we just
	// created to the owner of the invoking user's home before anything is
	// written into it. Only when we created it, and best-effort.
	created, err := ensureConfigDir(dir)
	if err != nil {
		return err
	}
	if created {
		chownConfigDirToHomeOwner(dir)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".top.conf.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	// An empty field means "leave whatever is already saved alone" — used when
	// the environment forces the theme. Because the save renames a whole new
	// file over the old one, that means carrying the current value forward, not
	// just skipping the line: skipping alone would drop every other saved
	// setting too.
	prev := loadTopSettings(path)
	if s.Theme == "" {
		s.Theme = prev.Theme
	}
	if s.Graph == "" {
		s.Graph = prev.Graph
	}
	var werr error
	if _, err := tmp.WriteString("# urnet-tools top: chosen in the m menu\n"); err != nil {
		werr = err
	}
	if werr == nil && s.Theme != "" {
		if _, err := fmt.Fprintf(tmp, "theme = %s\n", s.Theme); err != nil {
			werr = err
		}
	}
	if werr == nil {
		if _, err := fmt.Fprintf(tmp, "graph = %s\n", s.Graph); err != nil {
			werr = err
		}
	}
	if werr == nil && s.Style != "" {
		if _, err := fmt.Fprintf(tmp, "style = %s\n", s.Style); err != nil {
			werr = err
		}
	}
	if werr == nil && s.GraphWindow != "" {
		if _, err := fmt.Fprintf(tmp, "graph.window = %s\n", s.GraphWindow); err != nil {
			werr = err
		}
	}
	if werr == nil && s.Logo != nil {
		value := "on"
		if !*s.Logo {
			value = "off"
		}
		if _, err := fmt.Fprintf(tmp, "ui.logo = %s\n", value); err != nil {
			werr = err
		}
	}
	if werr == nil {
		if _, err := fmt.Fprintf(tmp, "proxy.heatmap_style = %s\n", s.ProxyHeatmapStyle.String()); err != nil {
			werr = err
		}
	}
	if werr == nil {
		if _, err := fmt.Fprintf(tmp, "proxy.heatmap_view = %s\n", s.ProxyHeatmapView.setting()); err != nil {
			werr = err
		}
	}
	if werr == nil && s.ProxyMotion != "" {
		if _, err := fmt.Fprintf(tmp, "proxy.motion = %s\n", s.ProxyMotion); err != nil {
			werr = err
		}
	}
	if werr == nil && s.ProxyAfterglowSeconds > 0 {
		if _, err := fmt.Fprintf(tmp, "proxy.afterglow_seconds = %d\n", s.ProxyAfterglowSeconds); err != nil {
			werr = err
		}
	}
	if werr == nil && s.LayoutSideWidth > 0 {
		if _, err := fmt.Fprintf(tmp, "layout.side_width = %d\n", s.LayoutSideWidth); err != nil {
			werr = err
		}
	}
	names := make([]string, 0, len(s.LayoutDividers))
	for name := range s.LayoutDividers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if werr != nil {
			break
		}
		if _, err := fmt.Fprintf(tmp, "layout.divider.%s = %d\n", name, s.LayoutDividers[name]); err != nil {
			werr = err
		}
	}
	if cerr := tmp.Chmod(0o644); werr == nil {
		werr = cerr
	}
	if werr != nil {
		tmp.Close()
		return werr
	}
	// Under sudo with HOME preserved, the config would land root-owned in the
	// invoking user's config dir, so that user's next non-sudo save cannot
	// overwrite it. When we are root, hand the temporary file to the owner of
	// its directory (usually the invoking user) while it is still an open fd,
	// before the rename, so a switcheroo to a symlink cannot redirect the
	// ownership change to some other root-owned file.
	chownConfigFdToDirOwner(tmp, filepath.Dir(path))
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	return os.Rename(tmp.Name(), path)
}
