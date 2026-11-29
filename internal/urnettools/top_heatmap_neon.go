package urnettools

import "github.com/urfoundation/sn/internal/tui"

// neonProxyCellStyle maps a proxy state and UDP class onto Palette A at the
// depth the neon theme was built for.
func neonProxyCellStyle(th tui.Theme, state, bucket uint8) tui.Style {
	depth := tui.DepthTrue
	switch th.OK.FG.Kind {
	case tui.Color256:
		depth = tui.Depth256
	case tui.Color16:
		depth = tui.Depth16
	}
	return paletteAHealthStyle(depth, state, bucket, proxyUDPClassUnchecked)
}

// paletteAHealthStyle colors one health-layer cell with Palette A: dead proxies
// recede into dark slate while live ones carry the bright accents, and the three
// up shades say whether the proxy can carry UDP.
func paletteAHealthStyle(depth tui.Depth, state, bucket uint8, udp proxyUDPClass) tui.Style {
	pal := tui.HeatmapPaletteDepth(depth)
	switch state {
	case ProxyCellDead:
		return tui.Style{FG: pal.Dead}
	case ProxyCellDegraded:
		return tui.Style{FG: pal.Degraded}
	case ProxyCellConnecting:
		return tui.Style{FG: pal.Connecting}
	case ProxyCellParked:
		st := tui.Style{FG: pal.Parked}
		if depth == tui.Depth16 {
			st.Attrs |= tui.AttrDim
		}
		return st
	}
	if int(bucket) >= len(pal.UpUDPOKRamp) {
		bucket = uint8(len(pal.UpUDPOKRamp) - 1)
	}
	switch udp {
	case proxyUDPClassOK:
		st := tui.Style{FG: pal.UpUDPOKRamp[bucket]}
		if depth == tui.Depth16 && bucket >= 4 {
			st.Attrs |= tui.AttrBold
		}
		return st
	case proxyUDPClassNoUDP:
		st := tui.Style{FG: pal.UpNoUDP}
		if bucket >= 4 {
			st.Attrs |= tui.AttrBold
		}
		return st
	default:
		st := tui.Style{FG: pal.UpUncheckedRamp[bucket]}
		if depth == tui.Depth16 && bucket >= 4 {
			st.Attrs |= tui.AttrBold
		}
		return st
	}
}

// paletteAIPv6Style colors one IPv6 layer class with Palette A.
func paletteAIPv6Style(depth tui.Depth, cls proxyIPv6Class) tui.Style {
	pal := tui.HeatmapPaletteDepth(depth)
	switch cls {
	case proxyIPv6ClassYesUDPOK:
		return tui.Style{FG: pal.IPv6YesUDPOK}
	case proxyIPv6ClassYesUnchecked:
		return tui.Style{FG: pal.IPv6YesUnchecked}
	case proxyIPv6ClassYesNoUDP:
		return tui.Style{FG: pal.IPv6YesNoUDP}
	case proxyIPv6ClassNo:
		return tui.Style{FG: pal.IPv6No}
	case proxyIPv6ClassUnknown:
		return tui.Style{FG: pal.IPv6Unknown}
	default:
		return tui.Style{FG: pal.Dead}
	}
}
