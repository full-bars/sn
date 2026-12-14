package urnettools

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/internal/tui"
)

// The throughput frames are the burst readability change: a cold-start ramp, a
// steady line, spikes and a gap must all stay readable and stay inside the
// terminal. The mono case also proves NO_COLOR frames carry no styled cell.
func TestTopThroughputFrames(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pattern string
		w, h    int
		mono    bool
		symbols tui.GraphSymbols
	}{
		{"steady", "steady", 120, 32, false, tui.GraphBraille},
		{"bursty", "bursty", 120, 32, false, tui.GraphBraille},
		{"idle", "idle", 120, 32, false, tui.GraphBraille},
		{"spike", "spike", 120, 32, false, tui.GraphBraille},
		{"restart_gap", "restart", 120, 32, false, tui.GraphBraille},
		{"narrow_80", "bursty", 80, 24, false, tui.GraphBraille},
		{"wide_200", "bursty", 200, 40, false, tui.GraphBraille},
		{"no_color_80", "restart", 80, 24, true, tui.GraphBraille},
		{"block_80", "bursty", 80, 24, false, tui.GraphBlock},
		{"tty_80", "bursty", 80, 24, false, tui.GraphTTY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, clock := liveModel(t, time.Second)
			if tc.mono {
				m.theme = tui.ThemeFromEnv(func(key string) string {
					if key == "NO_COLOR" {
						return "1"
					}
					return ""
				})
			}
			m.graph = tc.symbols
			const mib = 1 << 20
			snap := topFlowing(t)
			billable := make([]float64, 60)
			total := make([]float64, 60)
			for i := 0; i < 60; i++ {
				rate := (2 + float64((i/3)%5)/8) * mib
				switch tc.pattern {
				case "bursty":
					rate = burst(int64(i + 20))
				case "idle":
					rate = 0
				case "spike":
					if i == 26 {
						rate = 200 * mib
					}
				case "restart":
					if i >= 23 && i < 33 {
						billable[i], total[i] = math.NaN(), math.NaN()
						continue
					}
					if i >= 33 {
						rate *= 2
					}
				}
				billable[i], total[i] = rate, rate*1.6
			}
			snap.Rate.HistoryBps = billable
			snap.Traffic.TotalHistoryBps = total
			snap.Now = topBase.Add(time.Minute).Format(time.RFC3339)
			m.apply(0, snap, nil)
			clock.t = topBase.Add(time.Minute)
			got, _ := showOnSim(t, m, tc.w, tc.h)
			assertGolden(t, "top_throughput_"+tc.name, got)
			for _, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
				if tui.StringWidth(line) > tc.w {
					t.Fatalf("frame exceeds %d columns: %q", tc.w, line)
				}
			}
			if tc.mono {
				frame := tui.New(tc.w, tc.h)
				frame.Fill(frame.Rect(), ' ', tui.Style{})
				m.render(frame)
				for y := 0; y < frame.Height(); y++ {
					for x := 0; x < frame.Width(); x++ {
						cell := frame.Cell(x, y)
						if cell.Style != (tui.Style{}) {
							t.Fatalf("NO_COLOR frame has styled cell at (%d, %d): %+v", x, y, cell)
						}
					}
				}
			}
		})
	}
}
