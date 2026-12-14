package miner

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/miner/bandwidth"
)

func seriesTotals(n int, f func(i int) uint64) map[string]uint64 {
	out := map[string]uint64{}
	for i := 0; i < n; i++ {
		out[fmt.Sprintf("p%03d", i)] = f(i)
	}
	return out
}

func sortedKeep(keep map[string]bool) string {
	var out []string
	for k := range keep {
		out = append(out, k)
	}
	return strings.Join(out, ",")
}

// The top N earners are the members, and every proxy is a member without a limit.
func TestProxySeriesSelectsTopEarners(t *testing.T) {
	s := newProxySeriesSelector()
	now := time.Unix(1_000_000, 0)
	totals := seriesTotals(50, func(i int) uint64 { return uint64(i) * 1000 }) // p049 earns most
	keep, st := s.selectKeys(now, totals, 10)
	if len(keep) != 10 || st.Tracked != 50 || st.Exported != 10 {
		t.Fatalf("selected %d, stats %+v", len(keep), st)
	}
	for i := 40; i < 50; i++ {
		if !keep[fmt.Sprintf("p%03d", i)] {
			t.Fatalf("p%03d is a top earner but is not a member: %s", i, sortedKeep(keep))
		}
	}
	all, _ := newProxySeriesSelector().selectKeys(now, totals, -1)
	if len(all) != 50 {
		t.Fatalf("no limit selected %d, want 50", len(all))
	}
	none, _ := newProxySeriesSelector().selectKeys(now, totals, 0)
	if len(none) != 0 {
		t.Fatalf("limit 0 selected %d, want 0", len(none))
	}
}

// Lowering the limit to 0 immediately drops all per-proxy series and clears
// sticky membership, without waiting for the 24h retention window.
func TestProxySeriesZeroLimitClearsStickyMembers(t *testing.T) {
	s := newProxySeriesSelector()
	now := time.Unix(1_000_000, 0)
	totals := seriesTotals(10, func(i int) uint64 { return uint64(i+1) * 1000 })
	keep, st := s.selectKeys(now, totals, 3)
	if len(keep) != 3 || st.Exported != 3 {
		t.Fatalf("initial limit 3: selected %d, stats %+v", len(keep), st)
	}
	// One minute later (well inside 24h), set limit to 0.
	keep, st = s.selectKeys(now.Add(time.Minute), totals, 0)
	if len(keep) != 0 || st.Exported != 0 {
		t.Fatalf("limit 0 after admission: selected %d, stats %+v, want 0", len(keep), st)
	}
	for key, state := range s.state {
		if state.member {
			t.Fatalf("member flag still set on %s after limit 0", key)
		}
	}
}

// A member that slips just below the cutoff is kept, so its series does not come
// and go. It leaves only after a day and only when its rank is well past N.
func TestProxySeriesMembershipIsSticky(t *testing.T) {
	s := newProxySeriesSelector()
	now := time.Unix(1_000_000, 0)
	totals := seriesTotals(50, func(i int) uint64 { return uint64(i) * 1000 })
	s.selectKeys(now, totals, 10) // members: p040..p049

	// p040 stops earning while p039 and p038 overtake it, so it ranks 11th and 12th.
	now = now.Add(time.Hour)
	totals["p039"] += 5000
	totals["p038"] += 5000
	keep, _ := s.selectKeys(now, totals, 10)
	if !keep["p040"] {
		t.Fatalf("p040 left the members after dropping a few ranks: %s", sortedKeep(keep))
	}
	if !keep["p039"] || !keep["p038"] {
		t.Fatalf("the new earners were not admitted at once: %s", sortedKeep(keep))
	}

	// Many proxies overtake p040, but it was admitted less than a day ago.
	now = now.Add(time.Hour)
	for i := 0; i < 30; i++ {
		totals[fmt.Sprintf("p%03d", i)] += 500_000
	}
	keep, _ = s.selectKeys(now, totals, 10)
	if !keep["p040"] {
		t.Fatalf("p040 was evicted before the minimum membership time")
	}
	// A day later it is far past 1.25 x N and goes.
	now = now.Add(25 * time.Hour)
	keep, _ = s.selectKeys(now, totals, 10)
	if keep["p040"] {
		t.Fatalf("p040 stayed a member far below the cutoff after a day")
	}
}

// A proxy that goes away is forgotten, and a counter that restarts counts from its
// new value instead of producing a huge delta.
func TestProxySeriesForgetsGoneProxiesAndHandlesRestarts(t *testing.T) {
	s := newProxySeriesSelector()
	now := time.Unix(1_000_000, 0)
	s.selectKeys(now, map[string]uint64{"a": 1000, "b": 2000}, -1)
	now = now.Add(time.Minute)
	s.selectKeys(now, map[string]uint64{"a": 1500}, -1)
	if _, ok := s.state["b"]; ok {
		t.Fatalf("b stayed tracked after it left the pool")
	}
	now = now.Add(time.Minute)
	s.selectKeys(now, map[string]uint64{"a": 10}, -1) // restart: counter went down
	if got := s.state["a"].lastTotal; got != 10 {
		t.Fatalf("lastTotal = %d after a restart, want 10", got)
	}
}

// The share gauges describe the lowest earners. Equal earners share equally.
func TestProxySeriesShares(t *testing.T) {
	s := newProxySeriesSelector()
	_, st := s.selectKeys(time.Unix(1, 0), seriesTotals(100, func(i int) uint64 { return 1000 }), 10)
	if st.Share10 < 9.9 || st.Share10 > 10.1 || st.Share50 < 49.9 || st.Share50 > 50.1 {
		t.Fatalf("equal earners: shares %+v, want about 10 and 50", st)
	}
	s = newProxySeriesSelector()
	_, st = s.selectKeys(time.Unix(1, 0), seriesTotals(100, func(i int) uint64 {
		if i < 50 {
			return 0
		}
		return 1000
	}), 10)
	if st.ZeroEarner != 50 || st.Share50 != 0 {
		t.Fatalf("half idle: %+v, want 50 zero earners and a 0 share for the bottom half", st)
	}
}

// A proxy with no billable bytes in the last 24 hours counts as a zero earner
// even while its decayed score stays positive.
func TestProxySeriesZeroEarners24hWindow(t *testing.T) {
	s := newProxySeriesSelector()
	t0 := time.Unix(1_000_000, 0)
	_, st := s.selectKeys(t0, map[string]uint64{"active": 1000, "idle": 1000, "never": 0}, -1)
	if st.ZeroEarner != 1 {
		t.Fatalf("initial ZeroEarner = %d, want 1 (never)", st.ZeroEarner)
	}
	// 23 hours later: idle has not billed since t0, still inside the 24h window.
	_, st = s.selectKeys(t0.Add(23*time.Hour), map[string]uint64{"active": 2000, "idle": 1000, "never": 0}, -1)
	if st.ZeroEarner != 1 {
		t.Fatalf("at 23h ZeroEarner = %d, want 1", st.ZeroEarner)
	}
	// 7 days later: idle still has positive decayed score (~88), but no billable
	// bytes in the last 24h, so both idle and never count as zero earners.
	_, st = s.selectKeys(t0.Add(7*24*time.Hour), map[string]uint64{"active": 3000, "idle": 1000, "never": 0}, -1)
	if st.ZeroEarner != 2 {
		t.Fatalf("at 7d ZeroEarner = %d, want 2 (idle and never)", st.ZeroEarner)
	}
	// When idle earns again, it immediately stops counting as a zero earner.
	_, st = s.selectKeys(t0.Add(7*24*time.Hour+time.Minute), map[string]uint64{"active": 3000, "idle": 1001, "never": 0}, -1)
	if st.ZeroEarner != 1 {
		t.Fatalf("after earning again ZeroEarner = %d, want 1 (never)", st.ZeroEarner)
	}
}

// The scrape shows only the selected proxies, leaves out zero gauges, and keeps
// the aggregate counters.

// The limit setting: unset gives the default, all gives no limit, a number gives N.
func TestMetricsProxySeriesLimitSetting(t *testing.T) {
	t.Cleanup(globalProxyControlState.reset)
	globalProxyControlState.reset()
	if got := metricsProxySeriesLimit(); got != DefaultProxySeriesLimit {
		t.Fatalf("unset = %d", got)
	}
	globalProxyControlState.set("metrics_proxy_series", "all")
	if got := metricsProxySeriesLimit(); got != -1 {
		t.Fatalf("all = %d", got)
	}
	globalProxyControlState.set("metrics_proxy_series", "37")
	if got := metricsProxySeriesLimit(); got != 37 {
		t.Fatalf("37 = %d", got)
	}
	globalProxyControlState.set("metrics_proxy_series", "junk")
	if got := metricsProxySeriesLimit(); got != DefaultProxySeriesLimit {
		t.Fatalf("junk = %d", got)
	}
}

// Scrapes within the cache time share one render, and 0 turns the cache off.
func TestCachedMinerMetrics(t *testing.T) {
	metricsCache.mu.Lock()
	metricsCache.body = ""
	metricsCache.mu.Unlock()
	t0 := time.Unix(2_000_000, 0)
	n := 0
	render := func() string { n++; return fmt.Sprintf("body%d", n) }
	if got := cachedMinerMetrics(t0, 15*time.Second, render); got != "body1" {
		t.Fatalf("first = %q", got)
	}
	if got := cachedMinerMetrics(t0.Add(10*time.Second), 15*time.Second, render); got != "body1" || n != 1 {
		t.Fatalf("within ttl = %q renders %d", got, n)
	}
	if got := cachedMinerMetrics(t0.Add(16*time.Second), 15*time.Second, render); got != "body2" {
		t.Fatalf("after ttl = %q", got)
	}
	if got := cachedMinerMetrics(t0.Add(17*time.Second), 0, render); got != "body3" {
		t.Fatalf("off = %q", got)
	}
	// Re-enabling caching before the previous cached body's TTL expires must
	// render fresh instead of returning stale body2.
	if got := cachedMinerMetrics(t0.Add(18*time.Second), 15*time.Second, render); got != "body4" {
		t.Fatalf("re-enabled = %q, want body4", got)
	}
	if got := cachedMinerMetrics(t0.Add(19*time.Second), 15*time.Second, render); got != "body4" {
		t.Fatalf("cached after re-enable = %q, want body4", got)
	}
}

func TestMetricsCacheTTLSetting(t *testing.T) {
	t.Cleanup(globalProxyControlState.reset)
	globalProxyControlState.reset()
	saved := metricsCacheDefaultSeconds
	t.Cleanup(func() { metricsCacheDefaultSeconds = saved })
	metricsCacheDefaultSeconds = 15
	if got := metricsCacheTTL(); got != 15*time.Second {
		t.Fatalf("unset = %v", got)
	}
	globalProxyControlState.set("metrics_cache_seconds", "0")
	if got := metricsCacheTTL(); got != 0 {
		t.Fatalf("0 = %v", got)
	}
	globalProxyControlState.set("metrics_cache_seconds", "9999")
	if got := metricsCacheTTL(); got != 15*time.Second {
		t.Fatalf("out of range = %v", got)
	}
}

// The package tests scrape twice and expect fresh numbers, so they start with the
// cache off. TestMetricsCacheTTLSetting restores the production default.
func init() { metricsCacheDefaultSeconds = 0 }

// The traffic block writes per-proxy series only for the selected proxies, drops
// zero gauges, and the distribution gauges still describe every tracked proxy.
func TestWriteTrafficMetricsLimitsPerProxySeries(t *testing.T) {
	t.Cleanup(globalProxyControlState.reset)
	globalProxyControlState.reset()
	savedSel := proxySeries
	proxySeries = newProxySeriesSelector()
	t.Cleanup(func() { proxySeries = savedSel })

	reg := bandwidth.NewRegistry()
	keys := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		key := fmt.Sprintf("10.0.0.%d:1080", i+1)
		keys = append(keys, key)
		bw := reg.Register(int(addressHash(key) & 0x7fffffff))
		bw.BillableRx.Store(uint64(i+1) * 1000)
		bw.TotalRx.Store(uint64(i+1) * 2000)
	}
	controlRuntime.mu.Lock()
	prevReg, prevKeys := controlRuntime.registry, controlRuntime.runningKeys
	controlRuntime.registry, controlRuntime.runningKeys = reg, keys
	controlRuntime.mu.Unlock()
	t.Cleanup(func() {
		controlRuntime.mu.Lock()
		controlRuntime.registry, controlRuntime.runningKeys = prevReg, prevKeys
		controlRuntime.mu.Unlock()
	})

	count := func(body, family string) int {
		n := 0
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, family+"{") {
				n++
			}
		}
		return n
	}
	globalProxyControlState.set("metrics_proxy_series", "3")
	var b strings.Builder
	writeTrafficMetrics(&b)
	body := b.String()
	if got := count(body, "urnet_proxy_billable_bytes_total"); got != 6 { // 3 proxies, in and out
		t.Fatalf("billable series = %d, want 6", got)
	}
	if got := count(body, "urnet_proxy_clients"); got != 0 {
		t.Fatalf("zero client gauges were written: %d", got)
	}
	for _, want := range []string{"urnet_proxy_series_tracked 12", "urnet_proxy_series_exported 3"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}

	globalProxyControlState.set("metrics_proxy_series", "all")
	b.Reset()
	writeTrafficMetrics(&b)
	if got := count(b.String(), "urnet_proxy_billable_bytes_total"); got != 24 {
		t.Fatalf("all: billable series = %d, want 24", got)
	}
}

// Sampling billable totals inside proxySeriesMu ensures an older counter read
// cannot be committed after a newer scrape has already advanced lastTotal.
func TestWriteTrafficMetricsSamplesBillableUnderLock(t *testing.T) {
	t.Cleanup(globalProxyControlState.reset)
	globalProxyControlState.reset()
	savedSel := proxySeries
	proxySeries = newProxySeriesSelector()
	t.Cleanup(func() { proxySeries = savedSel })
	t.Cleanup(func() { onBeforeProxySeriesLock = nil })

	reg := bandwidth.NewRegistry()
	key := "10.0.0.1:1080"
	bw := reg.Register(int(addressHash(key) & 0x7fffffff))
	bw.BillableRx.Store(100)

	controlRuntime.mu.Lock()
	prevReg, prevKeys := controlRuntime.registry, controlRuntime.runningKeys
	controlRuntime.registry, controlRuntime.runningKeys = reg, []string{key}
	controlRuntime.mu.Unlock()
	t.Cleanup(func() {
		controlRuntime.mu.Lock()
		controlRuntime.registry, controlRuntime.runningKeys = prevReg, prevKeys
		controlRuntime.mu.Unlock()
	})

	// Simulate a newer scrape advancing the counter and committing 200 right
	// before this scrape takes proxySeriesMu.
	onBeforeProxySeriesLock = func() {
		bw.BillableRx.Store(200)
		proxySeriesMu.Lock()
		proxySeries.selectKeys(time.Now(), map[string]uint64{key: 200}, -1)
		proxySeriesMu.Unlock()
	}

	var b strings.Builder
	writeTrafficMetrics(&b)

	proxySeriesMu.Lock()
	st := proxySeries.state[key]
	proxySeriesMu.Unlock()
	if st == nil {
		t.Fatalf("missing selector state for %s", key)
	}
	if st.lastTotal != 200 {
		t.Fatalf("lastTotal = %d, want 200 (older sample overwrote newer commit)", st.lastTotal)
	}
	if st.score > 200.01 {
		t.Fatalf("score = %v, want <= 200 (stale sample triggered restart inflation)", st.score)
	}
}
