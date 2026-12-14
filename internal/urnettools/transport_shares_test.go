package urnettools

import (
	"encoding/json"
	"testing"
	"time"
)

// The shares come from the difference of two cumulative readings, in the fixed
// kind order, and the whole percents always add up to 100.
func TestTransportWindowShares(t *testing.T) {
	const mb = 1 << 20
	prev := transportBlock(10*mb, 5*mb, 0, 0, 0)
	cur := transportBlock(70*mb, 25*mb, 4*mb, 1*mb, 0)
	shares := transportWindowShares(prev, cur)
	if len(shares) != 5 {
		t.Fatalf("shares = %d, want one per enabled kind", len(shares))
	}
	want := map[string]int{"h3": 71, "h1_websocket": 23, "h1_plus": 5, "dns": 1, "dns_pump": 0}
	sum := 0
	for _, s := range shares {
		if s.Percent != want[s.Kind] {
			t.Fatalf("%s = %d%%, want %d", s.Kind, s.Percent, want[s.Kind])
		}
		sum += s.Percent
	}
	if sum != 100 {
		t.Fatalf("percents sum to %d", sum)
	}
}

// A kind the provider does not run is left out of the shares entirely.
func TestTransportWindowSharesSkipsAbsentKinds(t *testing.T) {
	cur := &LiveTransports{H3: &LiveTransport{BytesTx: 100}}
	shares := transportWindowShares(nil, cur)
	if len(shares) != 1 || shares[0].Kind != "h3" {
		t.Fatalf("shares = %+v, want only h3", shares)
	}
	if shares[0].Percent != 100 || !shares[0].Used {
		t.Fatalf("h3 share = %+v", shares[0])
	}
	if got := transportWindowShares(nil, nil); got != nil {
		t.Fatalf("shares for no block = %+v, want nil", got)
	}
}

// A counter that went backwards is skipped, never read as negative traffic.
func TestTransportWindowSharesSkipsADecrease(t *testing.T) {
	prev := &LiveTransports{H3: &LiveTransport{BytesTx: 1000}}
	cur := &LiveTransports{H3: &LiveTransport{BytesTx: 400}, H1WebSocket: &LiveTransport{BytesTx: 100}}
	shares := transportWindowShares(prev, cur)
	for _, s := range shares {
		switch s.Kind {
		case "h3":
			if s.Bytes != 0 || s.Used || s.Percent != 0 {
				t.Fatalf("decreased h3 = %+v", s)
			}
		case "h1_websocket":
			if s.Bytes != 100 || !s.Used || s.Percent != 100 {
				t.Fatalf("h1 = %+v", s)
			}
		}
	}
}

// apportionPercents gives the leftover points to the largest remainders and
// never exceeds 100 in total.
func TestApportionPercents(t *testing.T) {
	shares := []TransportWindowShare{{Bytes: 1}, {Bytes: 1}, {Bytes: 1}}
	got := apportionPercents(shares, 3)
	if got[0]+got[1]+got[2] != 100 {
		t.Fatalf("percents = %v", got)
	}
	if got[0] != 34 || got[1] != 33 || got[2] != 33 {
		t.Fatalf("percents = %v, want 34 33 33 with the tie to the earlier kind", got)
	}
}

// The block decodes from the wire names the provider will send.
func TestLiveTrafficTransportsDecode(t *testing.T) {
	const body = `{"at_unix_nano":1,"billable_bytes":2,"total_bytes":3,` +
		`"transports":{"h3":{"bytes_tx":10,"bytes_rx":20,"frames_tx":1,"frames_rx":2,"up":3},` +
		`"h1_websocket":{"bytes_tx":1,"bytes_rx":1},"h1_plus":{"bytes_tx":1,"bytes_rx":1,"up":0}}}`
	var lt LiveTraffic
	if err := json.Unmarshal([]byte(body), &lt); err != nil {
		t.Fatal(err)
	}
	if lt.Transports == nil || lt.Transports.H3 == nil || lt.Transports.H3.Up == nil || *lt.Transports.H3.Up != 3 {
		t.Fatalf("h3 block = %+v", lt.Transports)
	}
	if lt.Transports.H3.BytesTx != 10 || lt.Transports.H3.BytesRx != 20 {
		t.Fatalf("h3 counters = %+v", lt.Transports.H3)
	}
	if lt.Transports.DNS != nil {
		t.Fatal("an absent kind decoded as present")
	}
	if lt.Transports.H1Plus.Up == nil || *lt.Transports.H1Plus.Up != 0 {
		t.Fatal("an explicit zero gauge did not decode")
	}
}

// The history keeps the pair the page differences and resets with the provider.
func TestTopTransportHistory(t *testing.T) {
	var h topTransportHistory
	block := transportBlock(1, 0, 0, 0, 0)
	h.push(transportTestBase, block)
	if _, ok := h.newest(); !ok {
		t.Fatal("newest lost a reading")
	}
	if _, _, ok := h.window(); ok {
		t.Fatal("one reading already produced a window")
	}
	h.push(transportTestBase+int64(2*time.Minute), block)
	prev, cur, ok := h.window()
	if !ok || cur.at != transportTestBase+int64(2*time.Minute) {
		t.Fatalf("window = %+v %+v ok=%v", prev, cur, ok)
	}
	if prev.at > cur.at-int64(topTransportWindow) {
		t.Fatalf("the reference reading is %v before the newest, want at least a window", time.Duration(cur.at-prev.at))
	}
	// A reading older than two windows is dropped, and a backward clock is
	// ignored.
	h.push(transportTestBase+int64(10*time.Minute), block)
	if len(h.readings) > 3 {
		t.Fatalf("readings = %d, want the ring trimmed", len(h.readings))
	}
	last := h.readings[len(h.readings)-1].at
	h.push(transportTestBase, block)
	if got := h.readings[len(h.readings)-1].at; got != last {
		t.Fatal("a backwards clock replaced the newest reading")
	}
	h.reset()
	if len(h.readings) != 0 {
		t.Fatal("reset left readings")
	}
}

// A reply with no transports block is a provider that stopped reporting one,
// so the page must not keep differencing the readings from before it.
func TestTopTransportHistoryClearsWhenTheBlockIsAbsent(t *testing.T) {
	var h topTransportHistory
	block := transportBlock(1, 0, 0, 0, 0)
	h.push(transportTestBase, block)
	h.push(transportTestBase+int64(time.Minute), block)
	if _, _, ok := h.window(); !ok {
		t.Fatal("two readings did not make a window")
	}
	h.push(transportTestBase+int64(2*time.Minute), nil)
	if _, ok := h.newest(); ok {
		t.Fatal("an absent block left the old readings in place")
	}
}
