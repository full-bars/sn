package urnettools

import (
	"math"
	"sort"
	"time"

	"github.com/urfoundation/sn/internal/tui"
)

var (
	blendBlockRunes = [8]rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}
	blendASCIIRunes = [8]rune{'.', '.', '-', '-', '=', '=', '#', '#'}
)

// blendSeriesData holds one directional series (total or billable, upload or
// download) with optional IPv4/IPv6 splits and 3-minute summary figures.
type blendSeriesData struct {
	label       string
	nowTotal    float64
	nowV4       float64
	nowV6       float64
	histTotal   []float64
	histV4      []float64
	histV6      []float64
	hasV6       bool
	intervalSec float64
	// newest is the sample-clock time of the last history sample. Bucketing
	// places samples against the display clock from it, so a stalled provider
	// ages left instead of staying pinned to the right edge.
	newest time.Time

	peak       float64
	peakAgeSec int
	mean       float64
	last30Mean float64
	last30Peak float64
	p95        float64
	volTotal   float64 // bytes over the 3m window
	volV4      float64
	volV6      float64
}

// computeBlendStats fills the 3-minute summary metrics on s from its history.
// Samples are dated back from s.newest by s.intervalSec, so a stalled provider
// ages out of the 3-minute and 30-second summaries just as it leaves the graph.
func computeBlendStats(s *blendSeriesData, windowSec int, now time.Time) {
	if s.intervalSec <= 0 {
		s.intervalSec = 1
	}
	n := len(s.histTotal)
	winSamples := int(math.Round(float64(windowSec) / s.intervalSec))
	if winSamples < 1 {
		winSamples = 1
	}
	start := max(0, n-winSamples)
	step := time.Duration(s.intervalSec * float64(time.Second))
	aging := !s.newest.IsZero() && !now.IsZero()
	windowStart := now.Add(-time.Duration(windowSec) * time.Second)
	last30Start := now.Add(-30 * time.Second)
	at := func(idx int) time.Time {
		return s.newest.Add(-time.Duration(n-1-idx) * step)
	}

	var sum, sum30, sumV4, sumV6, last30Peak float64
	count, count30 := 0, 0
	var values []float64
	peak, peakIdx := 0.0, -1
	for idx := start; idx < n; idx++ {
		sampleAt := at(idx)
		if aging && sampleAt.Before(windowStart) {
			continue
		}
		v := s.histTotal[idx]
		if v < 0 {
			v = 0
		}
		values = append(values, v)
		sum += v
		count++
		if v >= peak {
			peak = v
			peakIdx = count - 1
		}
		if s.hasV6 {
			v4, v6 := blendSampleSplit(s.histTotal, s.histV4, s.histV6, idx)
			sumV4 += v4
			sumV6 += v6
		}
		if aging && !sampleAt.After(last30Start) {
			continue
		}
		sum30 += v
		count30++
		if v > last30Peak {
			last30Peak = v
		}
	}
	if !aging {
		// Without a sample clock the best available fallback is the trailing
		// count of samples, as before.
		sum30, count30, last30Peak = 0, 0, 0
		n30 := int(math.Round(30.0 / s.intervalSec))
		if n30 < 1 {
			n30 = 1
		}
		start30 := max(0, count-n30)
		for i := start30; i < count; i++ {
			idx := start + i
			v := s.histTotal[idx]
			if v < 0 {
				v = 0
			}
			sum30 += v
			count30++
			if v > last30Peak {
				last30Peak = v
			}
		}
	}
	s.peak = peak
	s.last30Peak = last30Peak
	s.peakAgeSec = 0
	// nowTotal is observed with the snapshot sample clock, so a stalled
	// provider's current-rate override expires with the history instead of
	// restoring a stale peak at age 0.
	includeNow := s.nowTotal > 0
	nowAge := 0.0
	if includeNow && aging {
		elapsed := now.Sub(s.newest).Seconds()
		if elapsed < 0 {
			elapsed = 0
		}
		if s.newest.Before(windowStart) {
			includeNow = false
		} else {
			nowAge = elapsed
		}
	}
	if includeNow && s.nowTotal > s.peak {
		s.peak = s.nowTotal
		s.peakAgeSec = int(math.Round(nowAge))
	} else if peakIdx >= 0 {
		age := float64(count-1-peakIdx) * s.intervalSec
		if aging {
			if elapsed := now.Sub(s.newest).Seconds(); elapsed > 0 {
				age += elapsed
			}
		}
		s.peakAgeSec = int(math.Round(age))
	}
	if count > 0 {
		s.mean = sum / float64(count)
		s.volTotal = sum * s.intervalSec
		s.volV4, s.volV6 = 0, 0
		if s.hasV6 {
			s.volV4 = sumV4 * s.intervalSec
			s.volV6 = sumV6 * s.intervalSec
		}
		sort.Float64s(values)
		p95Idx := int(math.Ceil(0.95*float64(len(values)))) - 1
		p95Idx = max(0, min(p95Idx, len(values)-1))
		s.p95 = values[p95Idx]
	} else {
		s.mean = 0
		s.volTotal, s.volV4, s.volV6 = 0, 0, 0
		s.p95 = 0
	}
	if count30 > 0 {
		s.last30Mean = sum30 / float64(count30)
	} else {
		s.last30Mean = 0
	}
}

// blendSampleSplit reads one index's v4 and v6 values safely, clamping negatives.
func blendSampleSplit(total, v4s, v6s []float64, idx int) (v4, v6 float64) {
	if idx >= 0 && idx < len(v4s) && v4s[idx] > 0 {
		v4 = v4s[idx]
	}
	if idx >= 0 && idx < len(v6s) && v6s[idx] > 0 {
		v6 = v6s[idx]
	}
	// When v4 history is shorter or missing but total and v6 exist, derive v4.
	if v4 == 0 && idx >= 0 && idx < len(total) && total[idx] > v6 {
		v4 = total[idx] - v6
	}
	return v4, v6
}

// bucketBlendSeries maps history samples into cols time buckets ending at
// now. newest is the sample-clock time of the last sample and interval its
// spacing; each sample is dated back from newest and dropped once it leaves
// the window, so a stalled provider's curve moves left and leaves the
// unsampled interval empty. Each column takes the busiest sample in its
// bucket (highest total rate) and keeps the v4/v6 split from that same sample.
func bucketBlendSeries(histTotal, histV4, histV6 []float64, hasV6 bool, cols, windowSamples int, newest, now time.Time, interval time.Duration) (bTotal, bV4, bV6 []float64) {
	if cols <= 0 {
		return nil, nil, nil
	}
	bTotal = make([]float64, cols)
	if hasV6 {
		bV4 = make([]float64, cols)
		bV6 = make([]float64, cols)
	}
	n := len(histTotal)
	if n == 0 || windowSamples <= 0 || interval <= 0 {
		return bTotal, bV4, bV6
	}
	window := time.Duration(windowSamples) * interval
	if window <= 0 {
		return bTotal, bV4, bV6
	}
	windowStart := now.Add(-window)
	for idx := 0; idx < n; idx++ {
		at := newest.Add(-time.Duration(n-1-idx) * interval)
		if at.Before(windowStart) {
			continue
		}
		x := int(math.Floor(float64(at.Sub(windowStart)) / float64(window) * float64(cols)))
		if x < 0 {
			x = 0
		}
		if x >= cols {
			x = cols - 1
		}
		tot := histTotal[idx]
		if tot < 0 {
			tot = 0
		}
		var v4, v6 float64
		if hasV6 {
			v4, v6 = blendSampleSplit(histTotal, histV4, histV6, idx)
			if v4+v6 > tot {
				tot = v4 + v6
			}
		}
		if tot <= 0 || tot <= bTotal[x] {
			continue
		}
		bTotal[x] = tot
		if hasV6 {
			bV4[x] = v4
			bV6[x] = v6
		}
	}
	return bTotal, bV4, bV6
}

// drawBlendStackedGraph paints a Stacks-style stacked two-colour bar chart into
// b, plus a separate 1-row thin IPv6 strip at the bottom of b on its own scale.
//
// Invariants when hasV6 is true:
//  1. IPv4 is drawn at the bottom (#508CEE) and IPv6 is drawn on top (#C1F28C).
//  2. Whenever bV6[x] > 0, IPv6 occupies at least one visible cell in v6Style
//     in the stacked area (never hidden under dominant IPv4).
//  3. Whenever b.Height() >= 2, the bottom row is a dedicated thin IPv6 strip
//     scaled strictly to max(bV6), showing at least a 1/8 block whenever bV6[x] > 0.
//
// When hasV6 is false (provider snapshot has nil IPv6 counters), the full height
// draws combined rates in fallbackStyle with no IPv6 cells and no IPv6 strip.
func drawBlendStackedGraph(b *tui.Buffer, bTotal, bV4, bV6 []float64, hasV6 bool, peak float64, v4Style, v6Style, fallbackStyle tui.Style, ascii bool) {
	w, h := b.Width(), b.Height()
	if w <= 0 || h <= 0 || len(bTotal) == 0 {
		return
	}
	cols := min(w, len(bTotal))
	if peak <= 0 {
		for x := 0; x < cols; x++ {
			if bTotal[x] > peak {
				peak = bTotal[x]
			}
		}
	}
	if peak <= 0 {
		return
	}

	blocks := blendBlockRunes
	fullRune := '█'
	v4Char := '█'
	v6Char := '█'
	if ascii {
		blocks = blendASCIIRunes
		fullRune = '#'
		v4Char = '#'
		v6Char = '+'
	}

	if !hasV6 {
		for x := 0; x < cols; x++ {
			tot := bTotal[x]
			if tot <= 0 {
				continue
			}
			eighths := int(math.Round((tot / peak) * float64(h*8)))
			if eighths < 1 {
				eighths = 1
			}
			if eighths > h*8 {
				eighths = h * 8
			}
			full := eighths / 8
			rem := eighths % 8
			for i := 0; i < full; i++ {
				b.Set(x, h-1-i, tui.Cell{Rune: fullRune, Style: fallbackStyle})
			}
			if rem > 0 && full < h {
				b.Set(x, h-1-full, tui.Cell{Rune: blocks[rem-1], Style: fallbackStyle})
			}
		}
		return
	}

	// Reserve the bottom row for the dedicated thin IPv6 strip when h >= 2.
	stackH := h
	stripY := -1
	if h >= 2 {
		stackH = h - 1
		stripY = h - 1
	}

	maxV6 := 0.0
	for x := 0; x < cols; x++ {
		if x < len(bV6) && bV6[x] > maxV6 {
			maxV6 = bV6[x]
		}
	}

	for x := 0; x < cols; x++ {
		tot := bTotal[x]
		v4 := 0.0
		v6 := 0.0
		if x < len(bV4) {
			v4 = max(bV4[x], 0)
		}
		if x < len(bV6) {
			v6 = max(bV6[x], 0)
		}
		if v4+v6 > tot {
			tot = v4 + v6
		}
		if tot <= 0 {
			continue
		}

		if v6 <= 0 {
			// Pure IPv4 column: sub-cell precision in v4Style.
			eighths := int(math.Round((tot / peak) * float64(stackH*8)))
			if eighths < 1 {
				eighths = 1
			}
			if eighths > stackH*8 {
				eighths = stackH * 8
			}
			full := eighths / 8
			rem := eighths % 8
			for i := 0; i < full; i++ {
				b.Set(x, stackH-1-i, tui.Cell{Rune: v4Char, Style: v4Style})
			}
			if rem > 0 && full < stackH {
				b.Set(x, stackH-1-full, tui.Cell{Rune: blocks[rem-1], Style: v4Style})
			}
		} else {
			// Mixed or pure IPv6 column: guarantee at least 1 visible cell in
			// v6Style on top of IPv4 whenever v6 > 0.
			totalCells := int(math.Round((tot / peak) * float64(stackH)))
			if totalCells < 1 {
				totalCells = 1
			}
			if totalCells > stackH {
				totalCells = stackH
			}
			v6Cells := int(math.Round((v6 / tot) * float64(totalCells)))
			if v6Cells < 1 {
				v6Cells = 1
			}
			if v6Cells > stackH {
				v6Cells = stackH
			}
			v4Cells := totalCells - v6Cells
			if v4 > 0 && v4Cells < 0 {
				v4Cells = 0
			}
			if v4Cells+v6Cells > stackH {
				v4Cells = max(0, stackH-v6Cells)
			}
			for i := 0; i < v4Cells; i++ {
				b.Set(x, stackH-1-i, tui.Cell{Rune: v4Char, Style: v4Style})
			}
			for i := 0; i < v6Cells; i++ {
				y := stackH - 1 - v4Cells - i
				if y >= 0 {
					b.Set(x, y, tui.Cell{Rune: v6Char, Style: v6Style})
				}
			}
		}

		// Thin IPv6 strip on its own scale (maxV6).
		if stripY >= 0 && v6 > 0 && maxV6 > 0 {
			lvl := int(math.Ceil((v6 / maxV6) * 8.0))
			if lvl < 1 {
				lvl = 1
			}
			if lvl > 8 {
				lvl = 8
			}
			b.Set(x, stripY, tui.Cell{Rune: blocks[lvl-1], Style: v6Style})
		}
	}
}
