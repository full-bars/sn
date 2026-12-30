package miner

import (
	"encoding/binary"
	"math/bits"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// Proxy grid cell state codes. They are the wire values the provider sends for
// each proxy and the client decodes; keep them in step with proxyCellStateName.
const (
	ProxyCellUp uint8 = iota
	ProxyCellDegraded
	ProxyCellConnecting
	ProxyCellDead
	ProxyCellParked
	ProxyCellHeld
)

// ProxyCellDetail is the full per-proxy record from the provider's
// "proxy_cell_detail" command, used for the hover/click popup.
type ProxyCellDetail struct {
	Index         int    `json:"index"`
	Addr          string `json:"addr"`
	State         uint8  `json:"state"`
	Clients       int64  `json:"clients"`
	IntervalBytes uint64 `json:"interval_bytes"`
	AgeSeconds    int64  `json:"age_seconds"`
	// UDP is the last completed relay check: ok, no_relay, mismatch or
	// unknown, and direct for the direct slot, which has no proxy to check.
	UDP     string `json:"udp,omitempty"`
	TCPExit string `json:"tcp_exit,omitempty"`
	UDPExit string `json:"udp_exit,omitempty"`
	// IPv6 is the pin ledger's trusted verdict for the proxy's TCP route:
	// yes or no. Absent means no live verdict, which the client shows as not
	// probed. The ledger probes with a SOCKS5 CONNECT, so this is TCP only and
	// no field here claims IPv6 UDP.
	IPv6 string `json:"ipv6,omitempty"`
}

type proxyCellRaw struct {
	Index   int
	Key     string
	Addr    string
	State   uint8
	Total   uint64
	Clients int64
	Age     time.Duration
}

// proxyCellStore serves compact per-proxy grid cells from the provider control
// socket. It holds the computed wire bytes for one second so repeated polls
// (top draws every frame) reuse them instead of re-scanning the proxy registry
// and recomputing throughput buckets on every tick.
//
// Packed wire format, 4 bytes per proxy:
//
//	[indexLo, indexHi, state<<5|bucket, clients]
//
// state is one of ProxyCellUp..ProxyCellParked; bucket is 0..7; clients
// is capped at 255. The whole slice is a base64 string on the JSON wire.
type proxyCellStore struct {
	mu      sync.Mutex
	at      time.Time
	raw     []proxyCellRaw
	deltas  map[int]uint64
	wide    bool
	cells   []byte
	prev    map[int]uint64
	prevKey map[int]string
	prevAt  time.Time
}

// proxyCellCacheTTL is how long the computed grid cells stay valid. A second
// matches top's snapshot cadence and keeps throughput buckets meaningful.
const proxyCellCacheTTL = time.Second

// Allow three times top's slowest built-in polling step (10s), while still
// discarding traffic accumulated during a long-closed top session.
const proxyCellMaxBaselineAge = 30 * time.Second

var (
	proxyCellStoreMu sync.Mutex
	proxyCellStore_  *proxyCellStore
)

func getProxyCellStore() *proxyCellStore {
	proxyCellStoreMu.Lock()
	defer proxyCellStoreMu.Unlock()
	if proxyCellStore_ == nil {
		proxyCellStore_ = &proxyCellStore{prev: map[int]uint64{}}
	}
	return proxyCellStore_
}

func resetProxyCellStoreForTest() {
	proxyCellStoreMu.Lock()
	defer proxyCellStoreMu.Unlock()
	proxyCellStore_ = &proxyCellStore{prev: map[int]uint64{}}
}

// proxyInactiveAfter is how long a proxy stays down before it counts as
// inactive: top shows it as dead and `proxy remove-dead` collects it.
const proxyInactiveAfter = 7 * 24 * time.Hour

// proxyDownLongEnough reports whether the down_since stamp is at least
// proxyInactiveAfter old. A missing or unreadable stamp is not.
func proxyDownLongEnough(downSince string, now time.Time) bool {
	t, err := time.Parse(time.RFC3339, downSince)
	return err == nil && !t.IsZero() && now.Sub(t) >= proxyInactiveAfter
}

// proxyMemberCellState is the grid state of a pool member bucket.
func proxyMemberCellState(bucket string) uint8 {
	switch bucket {
	case proxyPoolHealthUp:
		return ProxyCellUp
	case proxyPoolHealthDegraded:
		return ProxyCellDegraded
	case proxyPoolHealthDead:
		return ProxyCellDead
	case proxyPoolHealthParked:
		return ProxyCellParked
	case proxyPoolHealthHeld:
		return ProxyCellHeld
	}
	return ProxyCellConnecting
}

func sampleProxyCellsRaw(now time.Time) []proxyCellRaw {
	state, err := readProxyState()
	if err != nil || state == nil || len(state.Proxies) == 0 {
		return nil
	}
	members := proxyRunMembers(state, now)
	// The direct slot is drawn whenever it has a row. It is not counted.
	if entry, ok := state.Proxies[directProxyKey]; ok {
		if _, member := members[directProxyKey]; !member {
			members[directProxyKey] = proxyMember{bucket: proxyPoolMemberBucket(entry.Health)}
		}
	}
	liveBw := proxyEarnBandwidthSnapshot()

	// A member without a saved row yet gets an index after the saved ones.
	nextIndex := 1
	for _, entry := range state.Proxies {
		nextIndex = max(nextIndex, entry.ID+1)
	}
	unsaved := []string{}
	for key := range members {
		if _, ok := state.Proxies[key]; !ok {
			unsaved = append(unsaved, key)
		}
	}
	sort.Strings(unsaved)
	ids := map[string]int{}
	for i, key := range unsaved {
		ids[key] = nextIndex + i
	}

	out := make([]proxyCellRaw, 0, len(members))
	for key, member := range members {
		index, ok := ids[key]
		if !ok {
			index = state.Proxies[key].ID
		}
		c := proxyCellRaw{
			Index: index,
			Key:   key,
			State: proxyMemberCellState(member.bucket),
		}
		addr, _ := connect.SplitProxyKey(key)
		if addr == "" {
			addr = key
		}
		c.Addr = addr

		if liveBw != nil {
			if bw := liveBw[key]; bw != nil {
				c.Total = bw.TotalRx.Load() + bw.TotalTx.Load()
				c.Clients = bw.Clients.Load()
				c.Age = bw.MaxAge()
			}
		}
		out = append(out, c)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Index != out[j].Index {
			return out[i].Index < out[j].Index
		}
		return out[i].Key < out[j].Key
	})
	return out
}

var readProxyCellsRawFunc = sampleProxyCellsRaw

// sample refreshes the cache if expired and returns the raw pool plus the
// per-index interval-byte deltas. Callers hold c.mu.
func (c *proxyCellStore) sample(now time.Time) ([]proxyCellRaw, map[int]uint64) {
	if len(c.raw) > 0 && !now.Before(c.at) && now.Sub(c.at) < proxyCellCacheTTL {
		return c.raw, c.deltas
	}
	raw := readProxyCellsRawFunc(now)
	deltas := make(map[int]uint64, len(raw))
	nextPrev := make(map[int]uint64, len(raw))
	nextKey := make(map[int]string, len(raw))
	// 65535 is ambiguous on old providers. Send the whole grid in v2
	// when any index needs it, leaving old readers on their bar fallback.
	c.wide = len(raw) > 0 && raw[len(raw)-1].Index >= 65535 // cells are index sorted
	stride := 4
	if c.wide {
		stride = 10
	}
	buf := make([]byte, 0, stride*len(raw))
	elapsed := now.Sub(c.at)
	validBaseline := !c.at.IsZero() && elapsed > 0 && elapsed <= proxyCellMaxBaselineAge
	for _, p := range raw {
		delta := uint64(0)
		if last, ok := c.prev[p.Index]; validBaseline && ok && c.prevKey[p.Index] == p.Key && p.Total >= last {
			delta = p.Total - last
		}
		deltas[p.Index] = delta
		bucket := proxyThroughputBucket(proxyBytesPerSecond(delta, elapsed))
		state := p.State
		if state > 7 {
			state = 7 // guard: state codes fit in 3 bits
		}
		clients := p.Clients
		if clients < 0 {
			clients = 0
		} else if clients > 255 {
			clients = 255
		}
		if c.wide {
			buf = binary.LittleEndian.AppendUint64(buf, uint64(p.Index))
		} else {
			buf = binary.LittleEndian.AppendUint16(buf, uint16(p.Index))
		}
		buf = append(buf,
			state<<5|bucket,
			byte(clients),
		)
		nextPrev[p.Index] = p.Total
		nextKey[p.Index] = p.Key
	}
	c.prev, c.prevKey = nextPrev, nextKey
	c.prevAt = c.at
	c.at = now
	c.raw = raw
	c.deltas = deltas
	c.cells = buf
	return raw, deltas
}

func (c *proxyCellStore) gridReply(now time.Time) controlResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sample(now)
	if c.wide {
		return controlResponse{OK: true, ProxyCellsV2: c.cells}
	}
	return controlResponse{OK: true, ProxyCells: c.cells}
}

// Cells returns the packed grid-cell wire bytes for now, recomputing at most
// once per proxyCellCacheTTL.
func (c *proxyCellStore) Cells(now time.Time) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sample(now)
	return c.cells
}

// Detail returns the full per-proxy records for the hover/click popup. It
// shares the cached sample with Cells so the popup describes the same pool the
// grid shows. Not polled; called only when the popup opens.
func (c *proxyCellStore) Detail(now time.Time) []ProxyCellDetail {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, deltas := c.sample(now)
	out := make([]ProxyCellDetail, 0, len(raw))
	for _, p := range raw {
		clients := p.Clients
		if clients < 0 {
			clients = 0
		}
		udp, tcpExit, udpExit, ipv6 := proxyCellCheckDetail(p)
		out = append(out, ProxyCellDetail{
			Index:         p.Index,
			Addr:          proxyCellSafeAddress(p.Index, p.Addr),
			State:         p.State,
			Clients:       clients,
			IntervalBytes: deltas[p.Index],
			AgeSeconds:    int64(p.Age / time.Second),
			UDP:           udp,
			TCPExit:       tcpExit,
			UDPExit:       udpExit,
			IPv6:          ipv6,
		})
	}
	return out
}

// proxyCellCheckDetail reads the read-only check state for one proxy: the last
// UDP relay verdict with its exits, and the IPv6 pin ledger's verdict. The
// direct slot has no proxy to check, so its UDP row reads direct and it carries
// no exits or IPv6 verdict.
//
// The relay check sends STUN to an IPv4 destination, so it says nothing about
// IPv6 UDP and nothing here reports an IPv6 UDP verdict. A proxy that answers
// IPv6 TCP over a working relay still carries no IPv6 UDP measurement, which
// the client shows as not probed.
func proxyCellCheckDetail(p proxyCellRaw) (udp, tcpExit, udpExit, ipv6 string) {
	if p.Index == 0 {
		return "direct", "", "", ""
	}
	detail := globalProxyUDPCheck.detailFor(p.Key)
	udp, tcpExit, udpExit = detail.Status, detail.TCPExit, detail.UDPExit
	switch currentV6Pins().verdict(p.Key) {
	case v6Yes:
		ipv6 = "yes"
	case v6No:
		ipv6 = "no"
	}
	return udp, tcpExit, udpExit, ipv6
}

// proxyCellSafeAddress limits the detail response to a dial host and port.
func proxyCellSafeAddress(index int, address string) string {
	if index == 0 {
		return "direct (this host)"
	}
	raw := strings.TrimSpace(address)
	if !strings.Contains(raw, "://") {
		raw = "//" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || !proxyHostAllowed(u.Hostname()) || !proxyPortAllowed(u.Port()) {
		return "?"
	}
	return net.JoinHostPort(u.Hostname(), u.Port())
}

// proxyBytesPerSecond scales without overflowing even for very large counters.
func proxyBytesPerSecond(delta uint64, elapsed time.Duration) uint64 {
	if elapsed <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(delta, uint64(time.Second))
	denom := uint64(elapsed)
	if hi >= denom {
		return ^uint64(0)
	}
	rate, _ := bits.Div64(hi, lo, denom)
	return rate
}

// proxyThroughputBucket buckets bytes per second into
// eight logarithmic levels so the heatmap can shade cells by activity:
//
//	0 idle, 1 <1KiB, 2 <8KiB, 3 <64KiB, 4 <512KiB,
//	5 <4MiB, 6 <32MiB, 7 >=32MiB
func proxyThroughputBucket(delta uint64) uint8 {
	switch {
	case delta == 0:
		return 0
	case delta < 1<<10:
		return 1
	case delta < 8<<10:
		return 2
	case delta < 64<<10:
		return 3
	case delta < 512<<10:
		return 4
	case delta < 4<<20:
		return 5
	case delta < 32<<20:
		return 6
	default:
		return 7
	}
}
