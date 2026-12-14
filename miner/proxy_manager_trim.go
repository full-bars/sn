package miner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// This file ports the 3.23-fix v33 provider's operator trim model
// (proxy_trim.go): the persisted `proxy trim <N>` hard cap on running proxies
// and the worst-first shed ranking that startup uses to hold proxies back.
//
// The GRADE resolver is the real v33 unifier (proxyGradeFor,
// proxy_manager_grade_report.go, ported in P1(c)): the paid/file store wins
// over the address-keyed URL cache. The EARNINGS half of the ranking is the
// real store too (runningProxyEarnings below): what a running proxy has
// earned decides whether a shed touches an idle proxy or a revenue stream,
// and a proxy that earned before this process started keeps its protection
// through the decayed score.

// trimCapOperator is the source label for a cap the operator set by hand.
const trimCapOperator = "operator"

// proxyTrimPath returns the operator trim-target file path.
func proxyTrimPath() (string, error) {
	return providerStatePath("proxy_trim")
}

// readTrimTarget returns the operator hard cap on running proxies (0 = no cap).
// A missing, empty, "off", or unparseable file means no cap.
func readTrimTarget() (int, error) {
	path, err := proxyTrimPath()
	if err != nil {
		return 0, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	s := strings.ToLower(strings.TrimSpace(string(b)))
	if s == "" || s == "off" || s == "0" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		// Treat unparseable as no cap, never a false cap, but say so once: a
		// cap the operator believes is set has silently stopped applying.
		// The ramlog line is immediate, but the events.log copy is an
		// open+write+fsync and this runs while the caller may hold its lock
		// (the proxy manager's start() holds m.mu), so it is queued for after
		// the lock is released. Callers with no deferred queue drain it
		// themselves.
		if w := trimGarbageWarning(s); w != "" {
			tlog("%s\n", w)
			deferCritWrite(w)
		}
		return 0, nil
	}
	return n, nil
}

// deferredCrit holds critical-log lines produced while a caller holds a lock
// it must not block on. Drained by drainDeferredCrit after the lock is gone.
var deferredCrit struct {
	sync.Mutex
	lines []string
}

// deferCritWrite queues a line for the post-unlock critical-log write.
func deferCritWrite(line string) {
	deferredCrit.Lock()
	defer deferredCrit.Unlock()
	deferredCrit.lines = append(deferredCrit.lines, line)
}

// drainDeferredCrit returns and clears the queued lines without writing them.
// Used where the caller wants the lines itself (tests, and writeDeferredCrit
// which writes them directly). It does NOT participate in batch ordering, so
// only one such caller may run at a time: the startup path drains once, then
// the single flusher goroutine owns it. critLogMu serialises the appends, so
// lines reach events.log in queue order.
func drainDeferredCrit() []string {
	deferredCrit.Lock()
	defer deferredCrit.Unlock()
	out := deferredCrit.lines
	deferredCrit.lines = nil
	return out
}

// writeDeferredCrit writes the lines queued by deferCritWrite to events.log.
// This is the startup consumer: the proxy manager's start() has returned, so
// no reload lock is held and the blocking open+write+fsync of critLog is fine.
func writeDeferredCrit() {
	for _, line := range drainDeferredCrit() {
		critLog("%s", line)
	}
}

// deferredCritFlushInterval is how often the running process writes lines
// queued after startup. Startup has its own one-shot drain; producers that run
// later (the control socket's oom-cap apply, and the reload cycles that call
// noteTrimSelection) queue into the same slice, and without this loop those
// lines would sit in memory until process exit.
const deferredCritFlushInterval = 30 * time.Second

// runDeferredCritFlusher drains the deferred critical log on a cadence and once
// more when ctx ends, so a line queued at runtime reaches events.log whether
// the process runs for days or stops first. writeDeferredCrit is a no-op when
// the queue is empty, so the idle cost is one ticker wake.
func runDeferredCritFlusher(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			writeDeferredCrit()
			return
		case <-ticker.C:
			writeDeferredCrit()
		}
	}
}

// trimGarbageSeen is every unparseable proxy_trim value already warned about,
// so a bad file is reported once instead of on every reload. A SET, keyed by
// the FULL value.
var trimGarbageSeen struct {
	sync.Mutex
	seen map[string]bool
}

// trimGarbageReset clears the warned set. Tests only.
func trimGarbageReset() {
	trimGarbageSeen.Lock()
	defer trimGarbageSeen.Unlock()
	trimGarbageSeen.seen = nil
}

// trimGarbageWarning returns the warning line for unparseable proxy_trim
// content the first time that exact value is seen, and "" for any repeat.
// Truncation happens only when formatting the message, never in the key.
func trimGarbageWarning(content string) string {
	trimGarbageSeen.Lock()
	if trimGarbageSeen.seen == nil {
		trimGarbageSeen.seen = map[string]bool{}
	}
	if trimGarbageSeen.seen[content] {
		trimGarbageSeen.Unlock()
		return ""
	}
	trimGarbageSeen.seen[content] = true
	trimGarbageSeen.Unlock()

	shown := content
	if len(shown) > 40 {
		shown = shown[:40] + "..."
	}
	return fmt.Sprintf("[proxy][trim] warn: proxy_trim holds %q, which is not a proxy count, so no operator cap applies; set one with `urnet-tools proxy trim <count>`", shown)
}

// writeTrimTarget sets the operator cap. n <= 0 clears it.
func writeTrimTarget(n int) error {
	path, err := proxyTrimPath()
	if err != nil {
		return err
	}
	if n <= 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// Write to a unique temp file and rename over the target. A plain WriteFile
	// truncates first, so a reader (or a crash) between truncate and write sees
	// an empty file, which reads as "no cap", and the cap silently lapses.
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(strconv.Itoa(n)); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

// trimPreviewText renders what `proxy trim <count>` would do to the given
// running set. It is pure so it can be tested and so the running provider (the
// only process that knows its running set) can produce it for the CLI.
func trimPreviewText(state *ProxyState, urlState *ProxyURLState, running []string, traffic map[string]uint64, count int) string {
	if len(running) <= count {
		return fmt.Sprintf("preview: running=%d <= %d, nothing to shed\n", len(running), count)
	}
	gradeFor := buildTrimGradeResolver(state, urlState)
	shed := selectWorstRunningProxies(state.Proxies, gradeFor, traffic, running, len(running)-count)
	var b strings.Builder
	fmt.Fprintf(&b, "preview: %d running; would shed %d worst-graded to reach %d:\n", len(running), len(shed), count)
	for _, key := range shed {
		fmt.Fprintf(&b, "  %s\n", proxyKeyDisplay(key))
	}
	return b.String()
}

// startupTrimHeldKeys is the held-set half of startupTrimSelection, split out so
// every caller that must agree with admission asks the one function: the keys
// the worst-first ranking holds back to bring len(keys) down to cap. A cap <= 0
// or >= len(keys) holds nothing.
func startupTrimHeldKeys(keys []string, cap int, state map[string]ProxyEntry, gradeFor func(string) (float64, bool), earnings func(string) float64) map[string]bool {
	if cap <= 0 || len(keys) <= cap {
		return nil
	}
	traffic := make(map[string]uint64, len(keys))
	for _, k := range keys {
		// Port hardening: v33 always passes a real earnings function (its own
		// tests use a no-op), but a caller without the earnings store (tests,
		// or a path that has not loaded it) passes nil. Treat nil as "no
		// earnings" rather than panicking on the first key.
		if earnings != nil {
			if e := earnings(k); e > 0 {
				traffic[k] = uint64(e)
			}
		}
	}
	heldSet := make(map[string]bool, len(keys)-cap)
	for _, k := range selectWorstRunningProxies(state, gradeFor, traffic, keys, len(keys)-cap) {
		heldSet[k] = true
	}
	return heldSet
}

// startupTrimSelection splits the desired list into the proxies to launch and
// the proxies to hold back so a fresh provider never launches more than the
// operator's trim cap. Nothing is running yet, so the "worst" are chosen from
// persisted health, decayed earnings (a proven earner is protected) and grade,
// with the same ranking a live trim uses. Launch order is preserved; held
// proxies stay desired and are admitted by the reload budget when the cap
// rises. A cap <= 0 or >= len(all) launches everything.
func startupTrimSelection(all []*connect.ProxySettings, cap int, state map[string]ProxyEntry, gradeFor func(string) (float64, bool), earnings func(string) float64) (launch, held []*connect.ProxySettings) {
	if cap <= 0 || len(all) <= cap {
		return all, nil
	}
	keys := make([]string, 0, len(all))
	for _, p := range all {
		keys = append(keys, p.Key())
	}
	heldSet := startupTrimHeldKeys(keys, cap, state, gradeFor, earnings)
	launch = make([]*connect.ProxySettings, 0, cap)
	held = make([]*connect.ProxySettings, 0, len(all)-cap)
	for _, p := range all {
		if heldSet[p.Key()] {
			held = append(held, p)
		} else {
			launch = append(launch, p)
		}
	}
	return launch, held
}

// trimCapSeen is the last effective trim cap the reload loop acknowledged
// (0 = none). It lets the reload log a receipt exactly once per change.
// trimCapSourceSeen is the source (trimCapOperator/trimCapOOM) that cap came
// from, so a later change away from it (in particular a clear) can attribute
// the ledger entry correctly instead of guessing.
var (
	trimCapSeen       atomic.Int64
	trimCapSourceSeen atomic.Value // string
)

// primeTrimCapSeen seeds trimCapSeen/trimCapSourceSeen with the cap this
// process's startup already read and acted on (startupTrimSelection), without
// logging anything.
func primeTrimCapSeen(trimCap int, source string) {
	trimCapSeen.Store(int64(trimCap))
	trimCapSourceSeen.Store(source)
}

// noteTrimCap records the cap and source the reload just read and reports the
// previous cap and source and whether the cap differs, so a new or cleared cap
// is acknowledged in the log once instead of on every periodic reload.
func noteTrimCap(cur int, source string) (prev int, prevSource string, changed bool) {
	prev = int(trimCapSeen.Swap(int64(cur)))
	if v, ok := trimCapSourceSeen.Load().(string); ok {
		prevSource = v
	}
	trimCapSourceSeen.Store(source)
	return prev, prevSource, prev != cur
}

func resetTrimCapSeen() {
	trimCapSeen.Store(0)
	trimCapSourceSeen.Store("")
}

// trimSelection is the last trim decision this process made: the configured
// pool size before the cap, the effective cap, and which source set it. The
// control socket's snapshot reports it, so `urnet-tools proxy trim` and
// `urnet-tools status` can show a reduced-capacity box from the provider's own
// numbers instead of inferring it from the proxy count.
var trimSelection struct {
	mu      sync.Mutex
	desired int
	cap     int
	source  string
	set     bool
}

// noteTrimSelection records the trim decision for a desired pool of `desired`
// proxies. The cap is the effective cap, clamped to the desired count because
// nothing can hold back more proxies than are configured, and the source is
// whichever of the operator file and the automatic caps (OOM, thrash) bound it
// (effectiveTrimCapSource), so a shed driven by an automatic cap is not
// reported as the operator's.
func noteTrimSelection(desired int) {
	cap, source, err := effectiveTrimCapSource()
	if err != nil {
		cap, source = 0, ""
	}
	if cap > desired {
		cap = desired
	}
	// A zero cap has no source: reporting one would read as "trimmed by X" on
	// an untrimmed box.
	if cap <= 0 {
		source = ""
	}
	trimSelection.mu.Lock()
	trimSelection.desired = desired
	trimSelection.cap = cap
	trimSelection.source = source
	trimSelection.set = true
	trimSelection.mu.Unlock()
}

// currentTrimSelection returns the recorded selection. ok is false before the
// first decision, so the snapshot omits the fields instead of reporting a zero
// cap that reads as "this provider runs its full pool".
func currentTrimSelection() (desired, cap int, source string, ok bool) {
	trimSelection.mu.Lock()
	defer trimSelection.mu.Unlock()
	return trimSelection.desired, trimSelection.cap, trimSelection.source, trimSelection.set
}

// resetTrimSelection clears the record, so one test's decision cannot leak into
// the next. Tests only.
func resetTrimSelection() {
	trimSelection.mu.Lock()
	trimSelection.desired, trimSelection.cap, trimSelection.source, trimSelection.set = 0, 0, "", false
	trimSelection.mu.Unlock()
}

// effectiveTrimCap is effectiveTrimCapSource without the source: the tightest
// positive of the operator trim file and the automatic caps
// (proxy_manager_oom_cap.go). 0 means no cap.
func effectiveTrimCap() (int, error) {
	c, _, err := effectiveTrimCapSource()
	return c, err
}

// trimmedConfiguredCount is the number of proxies this provider will actually
// run: the desired count, capped by the effective trim cap. The status line
// uses it as its denominator, so a healthy box trimmed to N reads N/N, not
// N/desired (which reads "critical" and teaches operators to ignore it).
func trimmedConfiguredCount(desired int) int {
	if cap, err := effectiveTrimCap(); err == nil && cap > 0 && desired > cap {
		return cap
	}
	return desired
}

// healthRank orders the shed priority by last-known health (lower = shed first),
// mirroring the URL pool controller's ranking.
func healthRank(health string) int {
	switch health {
	case "dead":
		return 0
	case "inactive":
		return 1
	case "long_offline":
		return 2
	case "offline":
		return 3
	case "recently_offline":
		return 4
	case "up", "held":
		return 5
	default: // unknown sheds last
		return 5
	}
}

// trimRank captures the sort key for a running proxy: shed the A-F-worst first.
type trimRank struct {
	addr    string
	health  int
	grade   float64 // -1 = never graded (shed before any graded proxy)
	traffic uint64
	caps    int // 0 to 2: one point for a confirmed UDP relay, one for confirmed IPv6
}

// trimCapabilityScore is a seam for the tie-break that keeps UDP-capable and dual-stack
// proxies. It scores one point for a fresh, confirmed UDP relay and one for a confirmed
// IPv6 path, so a proxy with both is kept over a proxy with one, and a proxy with one is
// kept over a proxy with neither. An unchecked or unknown result scores nothing, so a
// proxy is never shed for lacking a check that has not run. Tests replace it.
var trimCapabilityScore = func(key string) int {
	if globalProxyUDPCheck == nil {
		return 0
	}
	return globalProxyUDPCheck.capabilityScore(key, time.Now())
}

// trimGradeFor resolves the grade for a proxy identity key through the real
// v33 unifier (proxyGradeFor, proxy_manager_grade_report.go): the paid/file
// store (proxy.state, ProxyEntry) wins over the URL cache (proxy_url.json,
// ProxyURLEntry, looked up by the key's address part); the second return is
// false when neither store has a graded entry. P1(c) replaced the P1(a)
// stand-in that re-read the persisted fields here, so the trim ranking can no
// longer drift from the report/summary resolution.
func trimGradeFor(key string, state *ProxyState, urlState *ProxyURLState) (float64, bool) {
	if info, ok := proxyGradeFor(key, state, urlState); ok {
		return info.Score, true
	}
	return 0, false
}

// buildTrimGradeResolver returns a per-identity-key A-F grade resolver backed by
// the proxyGradeFor unifier: the paid/file store wins, else the URL cache. A nil
// urlState degrades to the paid store only.
func buildTrimGradeResolver(state *ProxyState, urlState *ProxyURLState) func(key string) (float64, bool) {
	return func(key string) (float64, bool) {
		return trimGradeFor(key, state, urlState)
	}
}

// effectiveTrimScore maps the probe grade score to an effective reputation for
// trim eviction. Confirmed F-tier proxies (score < 0.6) are proven broken/failing
// and shed before unverified/probationary (ungraded) proxies. Ungraded proxies
// are assigned an effective score of 0.595 (sitting between F < 0.6 and D >= 0.6),
// so proven failures shed first, while proven healthy D/C/B/A are retained.
func effectiveTrimScore(grade float64) float64 {
	if grade < 0 {
		return 0.595 // ungraded / probationary
	}
	return grade
}

// selectWorstRunningProxies ranks the given running addresses worst-first using
// health, active billable traffic protection, and reachability grade score, and
// returns the worst `n` to shed.
//
// Eviction Hierarchy:
//  1. Unhealthy/Dead First: Dead, inactive, and offline proxies always shed first.
//  2. Earning Protection: Proxies with active billable traffic (traffic > 0) are
//     protected against idle proxies (traffic == 0).
//  3. Idle Proxies (traffic == 0): F-tier (proven failing, score < 0.6) sheds first
//     then Ungraded / Probationary (0.595), then D-tier (0.6), C, B, A.
//  4. Active Earners (traffic > 0): Smaller traffic earners shed before larger
//     earners (preserving high revenue streams), with grade as secondary tiebreak.
func selectWorstRunningProxies(state map[string]ProxyEntry, gradeFor func(addr string) (float64, bool), traffic map[string]uint64, running []string, n int) []string {
	var cands []trimRank
	for _, addr := range running {
		e := state[addr]
		rank := trimRank{addr: addr, health: healthRank(e.Health), grade: -1, traffic: traffic[addr], caps: trimCapabilityScore(addr)}
		if gradeFor != nil {
			if score, graded := gradeFor(addr); graded {
				rank.grade = score
			}
		} else if e.Graded {
			rank.grade = e.Score
		}
		cands = append(cands, rank)
	}
	slices.SortFunc(cands, func(a, b trimRank) int {
		if a.health != b.health {
			return a.health - b.health
		}

		hasTrafficA := a.traffic > 0
		hasTrafficB := b.traffic > 0
		if hasTrafficA != hasTrafficB {
			if !hasTrafficA {
				return -1 // A is idle, B is earning -> shed A first
			}
			return 1 // A is earning, B is idle -> shed B first
		}

		if hasTrafficA && hasTrafficB {
			// Both are active earners: preserve larger traffic streams.
			if a.traffic != b.traffic {
				if a.traffic < b.traffic {
					return -1
				}
				return 1
			}
		}

		// Among same traffic level (e.g. both idle, or equal traffic):
		// Higher reputation score wins (F < Ungraded < D < C < B < A).
		effA := effectiveTrimScore(a.grade)
		effB := effectiveTrimScore(b.grade)
		if effA != effB {
			if effA < effB {
				return -1
			}
			return 1
		}

		// Still tied on health, traffic and grade: keep the proxy that carries more of the
		// network's traffic types (UDP relay, IPv6), so the shed one is the narrower proxy.
		if a.caps != b.caps {
			return a.caps - b.caps
		}

		return strings.Compare(a.addr, b.addr)
	})
	if n > len(cands) {
		n = len(cands)
	}
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = cands[i].addr
	}
	return out
}

// runningProxyEarnings builds a per-identity map of what each running proxy has
// EARNED, in billable bytes (keyed by ProxySettings.Key(): address, or
// address+user for a credentialed proxy), for the shed rankings. The key MUST
// match the running list and proxy.state keys the rankings look it up with;
// keying by the bare address made a credentialed proxy's earnings invisible, so
// an active earner ranked as idle and could be shed first.
//
// It is billable bytes, never total bytes: total includes the platform's
// non-billable traffic, which on a measured provider was about 17x the billable
// figure, so a proxy that moved a lot of total traffic and earned nothing
// ranked as a protected earner while a small real earner could be shed first.
// Each value is the larger of this run's billable bytes and the decayed
// earnings score: a proxy that earned heavily last week but has been idle since
// this process started is still a proven earner and must not look idle. The
// score already includes this run's billable bytes (Observe credits them), so
// the larger of the two is the score except right after a restart cleared it.
func runningProxyEarnings() map[string]uint64 {
	return runningProxyEarningsAt(time.Now())
}

// runningProxyEarningsAt is runningProxyEarnings at a given instant, which is
// what the decayed score is evaluated at; the tests pin it so no assertion
// depends on the wall clock.
func runningProxyEarningsAt(now time.Time) map[string]uint64 {
	earnings := map[string]uint64{}
	score := func(key string, billable uint64) {
		earned := billable
		if s := proxyEarningsScore(key, now); 0 < s {
			earned = max(earned, uint64(s))
		}
		if 0 < earned {
			earnings[key] = earned
		}
	}
	// The miner's identity-keyed bandwidth publication (the same counters the
	// earnings recorder folds in) stands in for v33's
	// connect.ProxyBandwidthSnapshotByKey().
	snapshot := proxyEarnBandwidthSnapshot()
	for key, bw := range snapshot {
		if bw == nil {
			continue
		}
		score(key, bw.BillableRx.Load()+bw.BillableTx.Load())
	}
	// A running proxy has no bandwidth record until it finishes launching, so
	// it is absent from the snapshot. Walk the running identity keys as well,
	// or it reads zero and can be shed ahead of a proxy with a lower stored
	// score.
	for _, key := range runningProxyAddresses() {
		if bw, ok := snapshot[key]; ok && bw != nil {
			continue
		}
		score(key, 0)
	}
	return earnings
}

// runningProxyAddresses returns the currently RUNNING proxies as identity keys
// (ProxySettings.Key(): address, or address+user for a credentialed proxy), so
// the trim preview and the shed ranking report the running pool rather than the
// larger desired set in proxy.state. The keys must match the ones proxy.state
// and runningProxyEarnings use, or the preview ranks a credentialed proxy as
// unknown and idle.
//
// Sources, in order: the slots this process's provide loop published
// (controlRuntime), the identities with live per-identity counters, and — when
// neither is populated, for example in a state dir whose slots this process
// never launched — the live health registry.
func runningProxyAddresses() []string {
	seen := map[string]bool{}
	var out []string
	add := func(key string) {
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, key)
	}
	for _, key := range controlRuntime.runningKeySnapshot() {
		add(key)
	}
	for key := range proxyEarnBandwidthSnapshot() {
		add(key)
	}
	if len(out) == 0 {
		for _, key := range proxyLiveHealthKeys() {
			add(key)
		}
	}
	sort.Strings(out)
	return out
}

// triggerProxyReload pokes the running provider's reload watcher so it applies
// a state change (trim target) immediately.
func triggerProxyReload() {
	if reloadPath, err := proxyReloadPath(); err == nil {
		if err := writeReloadTrigger(reloadPath); err != nil {
			tlog("[proxy][trim] warn: reload trigger write failed: %v\n", err)
		}
	}
}
