package miner

// UDP sweep substrate shared by the one-shot capability scan and a background
// tick. The miner's IPv6 pin controller owns every IPv6 verdict and schedule
// (proxy_v6_pin_controller.go), so the candidate here carries only UDP timing:
// an added v6 field would be a second registry reading different state.

import (
	"context"
	"math/bits"
	"math/rand/v2"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
	"golang.org/x/net/proxy"
)

const (
	udpProbeWorkers = 2
	// At full pressure the grade pipeline already runs at its one-worker
	// floor; defer this optional sweep to preserve capacity for that work.
	udpProbeSkipPressure  = 1.0
	udpProbeRecheckWindow = 24 * time.Hour
)

// udpPaidDesiredSet resolves the trusted primary proxy source. A missing or
// unreadable source leaves ownership unknown, so a tick skips rather than
// dialing identities whose credentials may be stale.
func udpPaidDesiredSet(state *ProxyState) (map[string]*connect.ProxySettings, bool) {
	out := make(map[string]*connect.ProxySettings)
	if state == nil {
		return nil, false
	}
	if state.Source != "" {
		settings, _, err := readProxySettingsFromFile(state.Source)
		if err != nil || len(settings) == 0 {
			return nil, false
		}
		for _, ps := range settings {
			out[ps.Key()] = ps
		}
		return out, true
	}
	cfg, err := loadProxyConfig()
	if err != nil {
		return nil, false
	}
	for address, key := range cfg.Servers {
		ps := internalServerSettings(cfg, address, key)
		if _, exists := out[ps.Key()]; !exists {
			out[ps.Key()] = ps
		}
	}
	return out, true
}

// urlUDPProbeSettings resolves online URL identities, respecting primary-source
// address ownership. If ownership is uncertain, skip rather than use stale auth.
func urlUDPProbeSettings(online []string, paid map[string]*connect.ProxySettings, url *ProxyURLState) []*connect.ProxySettings {
	primaryAddrs := make(map[string]bool, len(paid))
	for _, settings := range paid {
		primaryAddrs[settings.Address] = true
	}
	byKey := make(map[string]*connect.ProxySettings, len(url.Cache))
	for addr, entry := range url.Cache {
		if primaryAddrs[addr] {
			continue
		}
		settings := &connect.ProxySettings{Network: "tcp", Address: addr}
		if entry.User != "" || entry.Password != "" {
			settings.Auth = &proxy.Auth{User: entry.User, Password: entry.Password}
		}
		byKey[settings.Key()] = settings
	}
	var result []*connect.ProxySettings
	for _, key := range online {
		if settings := byKey[key]; settings != nil {
			result = append(result, settings)
		}
	}
	return result
}

// udpProbeEnabled controls optional background sweeps, not client safety checks.
func udpProbeEnabled(state *controlState) bool {
	if state == nil {
		return true
	}
	value, found := state.get("udp_probe")
	return !found || strings.EqualFold(value, "on")
}

// proxyIPv6ProbeEnabled controls whether the scan runs the v6 probe half.
// The v6 pin controller itself stays authoritative for verdicts.
func proxyIPv6ProbeEnabled(state *controlState) bool {
	if state != nil {
		if value, found := state.get("proxy_ipv6_probe"); found {
			return strings.EqualFold(value, "on")
		}
	}
	if env := strings.TrimSpace(os.Getenv("URNETWORK_PROXY_IPV6_PROBE")); env != "" {
		return strings.EqualFold(env, "on") || env == "1" || strings.EqualFold(env, "true") || strings.EqualFold(env, "yes")
	}
	return true
}

type udpTickRunner func(context.Context, *proxyUDPCheckStore, []*connect.ProxySettings, time.Time, time.Duration, time.Duration, float64, bool)

// A UDP probe tick can take up to its whole interval, so it runs beside the
// grading or reaper pass it belongs to, never in front of it.
var paidUDPProbeRunning, urlUDPProbeRunning atomic.Bool

func startUDPProbeTick(running *atomic.Bool, ctx context.Context, run func(context.Context)) {
	if !running.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer running.Store(false)
		run(ctx)
	}()
}

// onlineProxyKeys are the trusted online identities of this run: live health
// up or degraded, with cap-parked entries excluded once the process has
// published its running set. The source of the identity is resolved separately
// from the desired set, so a missing credential never becomes an anonymous dial.
func onlineProxyKeys() []string {
	live := liveProxyHealthByKey()
	running := map[string]struct{}{}
	if desired, cap, _, ok := currentTrimSelection(); ok && 0 < cap && cap < desired {
		for _, key := range controlRuntime.runningKeySnapshot() {
			running[key] = struct{}{}
		}
	}
	keys := make([]string, 0, len(live))
	for key, status := range live {
		if len(running) > 0 {
			if _, isRunning := running[key]; !isRunning {
				continue
			}
		}
		switch proxyPoolMemberBucket(status.Health) {
		case proxyPoolHealthUp, proxyPoolHealthDegraded:
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func runURLUDPProbeTick(ctx context.Context) {
	runURLUDPProbeTickWith(ctx, runUDPProbeTick)
}

func runURLUDPProbeTickWith(ctx context.Context, run udpTickRunner) {
	if !udpProbeEnabled(globalControlState) || !resolveProxyTableProbeConfig().Enabled || ctx.Err() != nil {
		return
	}
	online := onlineProxyKeys()
	proxyStateMu.Lock()
	state, err := readProxyState()
	if err != nil {
		proxyStateMu.Unlock()
		return
	}
	paid, trusted := udpPaidDesiredSet(state)
	proxyStateMu.Unlock()
	if !trusted {
		return
	}
	release, err := acquireProxyLock()
	if err != nil {
		return
	}
	url, err := readProxyURLState()
	release()
	if err != nil {
		return
	}
	settings := urlUDPProbeSettings(online, paid, url)
	run(ctx, globalProxyUDPCheck, settings, time.Now(), udpProbeRecheckWindow, proxyReaperInterval, currentPressure(), true)
}

func runPaidUDPProbeTick(ctx context.Context) {
	runPaidUDPProbeTickWith(ctx, runUDPProbeTick)
}

func runPaidUDPProbeTickWith(ctx context.Context, run udpTickRunner) {
	if !udpProbeEnabled(globalControlState) || !resolveProxyTableProbeConfig().Enabled || ctx.Err() != nil {
		return
	}
	online := onlineProxyKeys()
	proxyStateMu.Lock()
	state, err := readProxyState()
	if err != nil {
		proxyStateMu.Unlock()
		return
	}
	paid, trusted := udpPaidDesiredSet(state)
	proxyStateMu.Unlock()
	if !trusted {
		return
	}
	settings := make([]*connect.ProxySettings, 0, len(online))
	for _, key := range online {
		if ps := paid[key]; ps != nil && ps.Network != "" {
			settings = append(settings, ps)
		}
	}
	run(ctx, globalProxyUDPCheck, settings, time.Now(), udpProbeRecheckWindow, proxyReaperInterval, currentPressure(), true)
}

// runUDPProbeTick checks a bounded batch and joins every worker before
// returning. The supplied settings are a snapshot of online identities, not
// state entries.
func runUDPProbeTick(ctx context.Context, store *proxyUDPCheckStore, online []*connect.ProxySettings, now time.Time, recheckWindow, tick time.Duration, pressure float64, enabled bool) {
	if !enabled || pressure >= udpProbeSkipPressure || ctx.Err() != nil {
		return
	}
	if tick > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, tick)
		defer cancel()
	}
	workers := min(udpProbeWorkers, scaledProbeConcurrency(pressure), cap(store.slots))
	if workers <= 0 {
		return
	}
	settingsByKey := make(map[string]*connect.ProxySettings, len(online))
	candidates := make([]udpProbeCandidate, 0, len(online))
	store.mu.Lock()
	store.prune(now)
	for _, settings := range online {
		if settings == nil {
			continue
		}
		key := settings.Key()
		if _, exists := settingsByKey[key]; exists {
			continue
		}
		settingsByKey[key] = settings
		candidates = append(candidates, store.probeCandidateLocked(key, now))
	}
	store.prune(now)
	store.mu.Unlock()
	batch := selectUDPProbeBatch(now, candidates, recheckWindow, tick, rand.New(rand.NewPCG(uint64(now.UnixNano()), 0)))
	workers = min(workers, len(batch))
	if workers == 0 {
		return
	}
	jobs := make(chan udpProbeCandidate)
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for candidate := range jobs {
				if ctx.Err() != nil {
					return
				}
				store.Check(ctx, settingsByKey[candidate.key], now)
			}
		}()
	}
	for _, candidate := range batch {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return
		case jobs <- candidate:
		}
	}
	close(jobs)
	wg.Wait()
}

type udpProbeCandidate struct {
	key         string
	online      bool
	status      proxyUDPStatus
	lastChecked time.Time
	// eligibilityAt keeps the wall clock alone: entry times may carry a
	// monotonic reading, and a comparator mixing the two clocks is not
	// transitive. The freshness test uses the entry stamp itself.
	eligibilityAt time.Time
	// ipv6 fields exist so the shared selector shape stays recognizable, but
	// sn's v6 ledger owns IPv6 scheduling: probeCandidateLocked leaves them
	// zero.
	ipv6Due   bool
	ipv6DueAt time.Time
	// attemptedAt is when the store last dispatched a check that was cancelled
	// before it published. Zero when there is no such attempt.
	attemptedAt time.Time
	// dueAt is filled by the selector: the earlier due time, never earlier
	// than attemptedAt.
	dueAt time.Time
}

// probeCandidateLocked builds the selector's view of one online identity.
// Called with the lock held.
func (self *proxyUDPCheckStore) probeCandidateLocked(key string, now time.Time) udpProbeCandidate {
	candidate := udpProbeCandidate{key: key, online: true}
	if entry := self.cachedEntryLocked(key); entry != nil {
		if entry.done != nil {
			candidate.lastChecked = now.Round(0)
			candidate.eligibilityAt = now
		} else {
			candidate.lastChecked = entry.at.Round(0)
			candidate.eligibilityAt = entry.at
			candidate.status = entry.result.Status
		}
	}
	return candidate
}

// selectUDPProbeBatch selects due online candidates without modifying the
// input. Invalid intervals return no batch. A nil rng disables jitter. Jitter
// is a whole number of candidates, up to floor(20% of the batch size).
func selectUDPProbeBatch(now time.Time, candidates []udpProbeCandidate, recheckWindow, tick time.Duration, rng *rand.Rand) []udpProbeCandidate {
	if recheckWindow <= 0 || tick <= 0 {
		return nil
	}
	var due []udpProbeCandidate
	online := 0
	for _, candidate := range candidates {
		if !candidate.online {
			continue
		}
		online++
		refreshWindow := proxyUDPTTL(candidate.status) / 2
		checked := candidate.eligibilityAt
		if checked.IsZero() {
			checked = candidate.lastChecked
		}
		if candidate.ipv6Due || checked.IsZero() || !now.Before(checked.Add(refreshWindow)) {
			switch {
			case candidate.lastChecked.IsZero():
				candidate.dueAt = time.Time{}
			case candidate.ipv6Due:
				candidate.dueAt = candidate.ipv6DueAt.Round(0)
				if candidate.dueAt.IsZero() {
					candidate.dueAt = candidate.lastChecked.Round(0)
				}
				if udpDueAt := candidate.lastChecked.Add(refreshWindow).Round(0); udpDueAt.Before(candidate.dueAt) {
					candidate.dueAt = udpDueAt
				}
			default:
				candidate.dueAt = candidate.lastChecked.Add(refreshWindow).Round(0)
			}
			if candidate.attemptedAt.After(candidate.dueAt) {
				candidate.dueAt = candidate.attemptedAt.Round(0)
			}
			due = append(due, candidate)
			if !candidate.lastChecked.IsZero() && refreshWindow < recheckWindow {
				recheckWindow = refreshWindow
			}
		}
	}
	if len(due) == 0 {
		return nil
	}
	sort.Slice(due, func(i, j int) bool {
		a, b := due[i], due[j]
		aDue, bDue := a.dueAt.Round(0), b.dueAt.Round(0)
		if !aDue.Equal(bDue) {
			return aDue.Before(bDue)
		}
		aChecked, bChecked := a.lastChecked.Round(0), b.lastChecked.Round(0)
		if !aChecked.Equal(bChecked) {
			return aChecked.Before(bChecked)
		}
		return a.key < b.key
	})
	hi, lo := bits.Mul64(uint64(online), uint64(tick))
	if hi >= uint64(recheckWindow) {
		return due
	}
	quotient, remainder := bits.Div64(hi, lo, uint64(recheckWindow))
	if quotient >= 2*uint64(online) {
		return due
	}
	if remainder != 0 {
		quotient++
	}
	if quotient > uint64(^uint(0)>>1) {
		return due
	}
	batch := int(quotient)
	if rng != nil {
		span := batch / 5
		if span > 0 {
			delta := rng.IntN(2*span+1) - span
			if delta > 0 && delta > len(due)-batch {
				batch = len(due)
			} else {
				batch += delta
			}
		}
	}
	if batch < 1 {
		batch = 1
	}
	if batch > len(due) {
		batch = len(due)
	}
	return due[:batch]
}
