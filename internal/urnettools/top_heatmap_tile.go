package urnettools

// proxyTileTally counts the proxies that share one heat map tile.
type proxyTileTally struct {
	up, degraded, connecting, held, parked, dead int
}

func (t *proxyTileTally) add(state uint8) {
	switch state {
	case ProxyCellDegraded:
		t.degraded++
	case ProxyCellConnecting:
		t.connecting++
	case ProxyCellHeld:
		t.held++
	case ProxyCellParked:
		t.parked++
	case ProxyCellDead:
		t.dead++
	default:
		t.up++
	}
}

// state is the one state a shared tile shows. A large pool puts dozens of
// proxies on a tile, so a worst-state rule paints the whole map dead. Live
// proxies come first: dropped wins when it is at least as common as up. Then
// connecting, held and parked. Dead shows only when the whole tile is dead.
// The legend carries the exact count of every state.
func (t proxyTileTally) state() uint8 {
	switch {
	case t.degraded > 0 && t.degraded >= t.up:
		return ProxyCellDegraded
	case t.up > 0:
		return ProxyCellUp
	case t.connecting > 0:
		return ProxyCellConnecting
	case t.held > 0:
		return ProxyCellHeld
	case t.parked > 0:
		return ProxyCellParked
	}
	return ProxyCellDead
}
