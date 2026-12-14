package miner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// This file ports the 3.23-fix v33 provider's OOM-aware start cap
// (provider/oom_cap.go): when the kernel OOM-killed this box since the
// previous start, the next start runs fewer proxies instead of the same load
// that just died, and relaxes slowly once it has been stable.
//
// It defaults to SHADOW mode: it decides and logs what it would do, and only
// URNETWORK_OOM_CAP=on (or `urnet-tools set oom-cap on`) enforces the cap,
// through effectiveTrimCapSource (the tightest of the operator trim and this
// cap). The decision logic below is pure so it can be tested without a kernel.
//
// Two pieces of the relay's file:
//
//   - The thrash cap (thrash_cap.go) is combined in automaticTrimCapSource
//     exactly as the relay does: the tighter of the OOM cap and the thrash cap,
//     each reported with its own source so a shed is attributed to the rung
//     that caused it.
//   - The action ledger (action_ledger.go) records each decision: the miner
//     writes the same {t,actor,action,from,to,mode,reason} line the relay does,
//     so `urnet-tools autopilot log` reads one timeline on either build. The
//     returned log lines still go to the ramlog and events.log through
//     importantLogf, and a thrash escalation adds its restart/alert entry to
//     the same ledger from thrash_escalation.go and thrash_watchdog.go.

const (
	oomCapReduceFactor   = 0.8            // next cap = 80% of the proxies that were running at death
	oomCapMinFloor       = 50             // never below this many proxies
	oomCapMaxReductions  = 3              // per window; then freeze and say so
	oomCapReductionWin   = 24 * time.Hour // sliding window for the reduction budget
	oomCapRelaxAfter     = 24 * time.Hour // clean time before relaxing
	oomCapRelaxNumerator = 11             // +10% per clean window
	oomCapRelaxDenom     = 10
)

type oomCapModeKind int

const (
	oomCapShadow oomCapModeKind = iota // default: decide and log, enforce nothing
	oomCapOff
	oomCapOn
)

func parseOOMCapMode(v string) (oomCapModeKind, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "0", "false", "no":
		return oomCapOff, true
	case "on", "1", "true", "yes":
		return oomCapOn, true
	case "shadow":
		return oomCapShadow, true
	}
	return oomCapShadow, false
}

// oomCapModeName is parseOOMCapMode's inverse for logging: the canonical name
// of a mode value.
func oomCapModeName(m oomCapModeKind) string {
	switch m {
	case oomCapOff:
		return "off"
	case oomCapOn:
		return "on"
	default:
		return "shadow"
	}
}

// oomCapMode combines the URNETWORK_OOM_CAP environment variable with the
// persisted control value (`urnet-tools set oom-cap on|off|shadow`). ANY source
// saying off wins, so the kill switch always works even against an env "on";
// otherwise any source saying on wins; otherwise shadow, the safe default of
// deciding and logging without enforcing.
func oomCapMode() oomCapModeKind {
	sources := []string{os.Getenv("URNETWORK_OOM_CAP")}
	if v, ok := globalControlState.get("oom_cap"); ok {
		sources = append(sources, v)
	} else if v, _ := oomCapPersistedMode.Load().(string); v != "" {
		// No live value yet: at the startup decision run.go has not loaded the
		// control state, so the value persisted in provider_state.json is the
		// only control-socket opinion there is (see oomCapLoadPersistedMode).
		sources = append(sources, v)
	}
	mode := oomCapShadow
	for _, v := range sources {
		m, ok := parseOOMCapMode(v)
		if !ok {
			continue
		}
		if m == oomCapOff {
			return oomCapOff
		}
		if m == oomCapOn {
			mode = oomCapOn
		}
	}
	return mode
}

// oomCapModeWithValue combines the environment with one explicit control value
// instead of reading the live control state. A listen-time merge applies a
// whole queue before it runs the live effects, so reading the state there gives
// the LAST op's value to every op's effect: a queued off-then-on would run the
// off effect under the final on and never forget the standing cap, which two
// socket commands do clear. The per-op value is the state that op lands under.
func oomCapModeWithValue(value string) oomCapModeKind {
	sources := []string{os.Getenv("URNETWORK_OOM_CAP"), value}
	mode := oomCapShadow
	for _, v := range sources {
		m, ok := parseOOMCapMode(v)
		if !ok {
			continue
		}
		if m == oomCapOff {
			return oomCapOff
		}
		if m == oomCapOn {
			mode = oomCapOn
		}
	}
	return mode
}

// trimCapOOM names the automatic cap as the binding source. Its partner
// trimCapOperator lives with the operator trim file (proxy_manager_trim.go).
const trimCapOOM = "oomcap"

// automaticTrimCapSource returns the tighter of the AUTOMATIC caps alone,
// independent of the operator's trim file, with 0/"" when none is standing. A
// caller that must not claim "no automatic cap" while an operator cap merely
// masks one reads this instead of re-deriving the pair.
//
// The relay combines two automatic caps here: the OOM cap (only in "on" mode)
// and the thrash cap (written by a thrash escalation or a liveness stall, and
// live until it expires 24h after the last one). The tighter binding cap wins
// and the source names it, so a shed driven by a restart cap is not attributed
// to the OOM rung.
func automaticTrimCapSource() (int, string) {
	return automaticTrimCapSourceFor(oomCapMode())
}

// automaticTrimCapSourceFor is automaticTrimCapSource under a mode the caller
// supplies instead of the live state. A listen-time merge applies a whole queue
// before it runs any effect, so the live state holds the last op's mode; an
// earlier op's report has to use the mode that op landed under, or an on-then-
// shadow queue reports no automatic cap while the cap still stands.
func automaticTrimCapSourceFor(mode oomCapModeKind) (int, string) {
	auto := 0
	autoSource := ""
	if mode == oomCapOn {
		var st oomCapState
		if dir, derr := oomCapDir(); derr == nil {
			oomReadJSON(filepath.Join(dir, "oom_cap.json"), &st)
		}
		if st.Cap > 0 {
			auto, autoSource = st.Cap, trimCapOOM
		}
	}
	if cap, ok := activeThrashCap(time.Now()); ok && (auto <= 0 || cap < auto) {
		auto, autoSource = cap, trimCapThrash
	}
	// The memory shed: its standing cap, only in mode on.
	if sc, ok := activeMemShedCap(time.Now()); ok && sc > 0 && (auto <= 0 || sc < auto) {
		auto, autoSource = sc, trimCapMemShed
	}
	return auto, autoSource
}

// effectiveTrimCapSource is the cap the launch and reload paths enforce and the
// source that binds: the tightest positive of the operator's trim file (never
// written by the auto logic) and the automatic cap (the OOM cap, only in "on"
// mode). cap 0 means no cap and the source is "". Logs and the snapshot use the
// source so a shed driven by an automatic cap is not attributed to the
// operator.
//
// The automatic cap is evaluated FIRST and independently of the operator's
// file: the two come from different places and one unreadable file must not
// silence the other. A proxy_trim that cannot be read for any reason other than
// "not there" (permissions, a directory where a file belongs, a broken disk)
// used to return an error here, and a caller that skips capping on an error
// silently disabled the OOM protection on exactly the boxes short of memory.
// Here the operator cap reads as 0, says so once, and the automatic cap still
// applies.
func effectiveTrimCapSource() (int, string, error) {
	return effectiveTrimCapSourceFor(oomCapMode())
}

// effectiveTrimCapSourceFor is effectiveTrimCapSource under a mode the caller
// supplies instead of the live state, for the same reason as
// automaticTrimCapSourceFor.
func effectiveTrimCapSourceFor(mode oomCapModeKind) (int, string, error) {
	auto, autoSource := automaticTrimCapSourceFor(mode)
	operator, err := readTrimTarget()
	if err != nil {
		// Same shape as the invalid-value warning in readTrimTarget: the ramlog
		// line is immediate, the events.log write is queued for after whatever
		// lock this caller holds, and a repeat of the same error says nothing
		// at all (not even a blank line).
		if w := trimUnreadableWarning(err); w != "" {
			tlog("%s\n", w)
			deferCritWrite(w)
		}
		if auto > 0 {
			return auto, autoSource, nil
		}
		return 0, "", nil
	}
	switch {
	case auto > 0 && (operator == 0 || auto < operator):
		return auto, autoSource, nil
	case operator > 0:
		return operator, trimCapOperator, nil
	}
	return 0, "", nil
}

// trimUnreadableSeen is the proxy_trim read error already warned about, so a
// file that stays unreadable is reported once instead of on every read.
var trimUnreadableSeen atomic.Value

// trimUnreadableReset clears the warned-on error. Tests only: without it one
// test's unreadable file silences the warning in every test after it.
func trimUnreadableReset() { trimUnreadableSeen.Store("") }

// trimUnreadableWarning returns the warning line for an unreadable proxy_trim
// the first time that exact error is seen, and "" for a repeat.
func trimUnreadableWarning(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if prev, _ := trimUnreadableSeen.Load().(string); prev == msg {
		return ""
	}
	trimUnreadableSeen.Store(msg)
	return fmt.Sprintf("[proxy][trim] warn: cannot read proxy_trim (%s); ignoring the operator cap, the automatic cap still applies", msg)
}

// oomMarker is written at every start and read at the next one.
type oomMarker struct {
	// BootID is the counter's epoch (see oomKillEpoch): the boot id, plus the
	// cgroup scope when OOMKills was read from a cgroup's memory.events.
	BootID      string `json:"boot_id"`
	OOMKills    int64  `json:"oom_kills"` // the oom_kill counter at that start
	Proxies     int    `json:"proxies"`   // proxies launched at that start
	StartedUnix int64  `json:"started_unix"`
	// LastSeenUnix is a heartbeat refreshed by the periodic pressure-loop path
	// (oomCapUpdatePeak) at most once per oomHeartbeatInterval, while this
	// process is alive. StartedUnix alone freezes at process start, so a
	// long-running provider's marker looked stale (see oomMarkerMaxAge) and any
	// OOM kill after oomMarkerMaxAge of uptime was silently never blamed. Zero
	// means an old marker written before this field existed; age-checks fall
	// back to StartedUnix in that case.
	LastSeenUnix int64 `json:"last_seen_unix,omitempty"`
}

// oomHeartbeatInterval bounds how often oomCapUpdatePeak refreshes
// LastSeenUnix: often enough that oomMarkerMaxAge age-checks the process's
// actual uptime, not so often that a routine pool-controller tick becomes a
// disk write.
const oomHeartbeatInterval = time.Hour

// oomMarkerMaxAge is how old a marker may be before an OOM kill since it is no
// longer attributed to this provider. A marker older than this is stale: the
// box may have been down for days (or running with the cap off) while ANY other
// workload on the same boot bumped the counter (the host-wide one where no
// cgroup counter is readable; see oomKillEpoch), and the marker's proxy count
// no longer describes this process's load. Staleness is judged against the
// heartbeat (how recently this process was last seen running), not
// StartedUnix (when it started): a long-running process refreshes the
// heartbeat and is never blamed for a kill that happened while it was
// legitimately still up. A marker with no heartbeat (written before this field
// existed) falls back to StartedUnix.
const oomMarkerMaxAge = 72 * time.Hour

// oomKilledSinceMarker reports whether an OOM kill happened since the previous
// start. A different boot id means a reboot (the counter reset), which is never
// attributed to an OOM; an unknown reading never claims one.
func oomKilledSinceMarker(m *oomMarker, bootID string, oomKills int64, now time.Time) bool {
	if m == nil || bootID == "" || m.BootID != bootID || oomKills < 0 || m.OOMKills < 0 {
		return false
	}
	lastSeen := m.LastSeenUnix
	if lastSeen == 0 {
		lastSeen = m.StartedUnix
	}
	if lastSeen > 0 && now.Sub(time.Unix(lastSeen, 0)) > oomMarkerMaxAge {
		return false
	}
	return oomKills > m.OOMKills
}

// oomCapState persists between starts.
type oomCapState struct {
	Cap        int     `json:"cap"`        // 0 = no auto cap
	Reductions []int64 `json:"reductions"` // unix times of recent reductions
	SinceUnix  int64   `json:"since_unix"` // last reduction or relax
}

type oomCapDecision struct {
	Action string // none | reduce | frozen | relax | clear
	From   int
	To     int
}

func recentReductions(rs []int64, now time.Time) []int64 {
	var out []int64
	for _, r := range rs {
		if now.Sub(time.Unix(r, 0)) < oomCapReductionWin {
			out = append(out, r)
		}
	}
	return out
}

// oomCapOnOOM decides the cap after a start that followed an OOM kill.
// proxiesAtDeath is what the previous process had launched; desired is the
// current desired pool size (bounds the floor).
func oomCapOnOOM(st oomCapState, proxiesAtDeath, desired int, now time.Time) (oomCapState, oomCapDecision) {
	recent := recentReductions(st.Reductions, now)
	st.Reductions = recent
	if len(recent) >= oomCapMaxReductions {
		// Frozen: no more reductions today, but the box was OOM-killed NOW.
		// The clean-day clock must restart from this OOM, or a start after
		// the original window would relax (grow) the cap immediately after
		// a fresh kill.
		st.SinceUnix = now.Unix()
		return st, oomCapDecision{Action: "frozen", From: st.Cap, To: st.Cap}
	}
	floor := max(oomCapMinFloor, desired/4)
	base := proxiesAtDeath
	if st.Cap > 0 && st.Cap < base {
		base = st.Cap // never reduce from a number larger than the standing cap
	}
	next := max(floor, int(float64(base)*oomCapReduceFactor))
	if next >= proxiesAtDeath || (st.Cap > 0 && next >= st.Cap) {
		// Either already at or below what this reduction would set (e.g. at
		// the floor), or the floor itself (max(oomCapMinFloor, desired/4)) is
		// not tighter than what actually died -- a small pool (desired under
		// roughly 4x the floor) would otherwise get a cap AT OR ABOVE its
		// death size, an "applied: reduce" that changes nothing or grows the
		// cap. Still an OOM kill: restart the clean-day clock so the cap does
		// not relax immediately after the box died.
		st.SinceUnix = now.Unix()
		return st, oomCapDecision{Action: "none", From: st.Cap, To: st.Cap}
	}
	d := oomCapDecision{Action: "reduce", From: st.Cap, To: next}
	st.Cap = next
	st.Reductions = append(st.Reductions, now.Unix())
	st.SinceUnix = now.Unix()
	return st, d
}

// oomCapOnCleanStart relaxes the cap by 10% once a full clean window has passed
// since the last change, and clears it when it reaches the desired size.
func oomCapOnCleanStart(st oomCapState, desired int, now time.Time) (oomCapState, oomCapDecision) {
	if st.Cap <= 0 {
		return st, oomCapDecision{Action: "none"}
	}
	if now.Sub(time.Unix(st.SinceUnix, 0)) < oomCapRelaxAfter {
		return st, oomCapDecision{Action: "none", From: st.Cap, To: st.Cap}
	}
	next := max(st.Cap+1, st.Cap*oomCapRelaxNumerator/oomCapRelaxDenom)
	st.SinceUnix = now.Unix()
	if desired > 0 && next >= desired {
		d := oomCapDecision{Action: "clear", From: st.Cap, To: 0}
		st.Cap = 0
		return st, d
	}
	d := oomCapDecision{Action: "relax", From: st.Cap, To: next}
	st.Cap = next
	return st, d
}

// oomCapDir is where the cap state and the start marker live. The relay used
// ~/.urnetwork directly; every miner provider file resolves through
// providerStateDir, so URNETWORK_STATE_DIR keeps working and oom_cap.json sits
// beside proxy_trim and proxy.state.
func oomCapDir() (string, error) {
	return providerStateDir()
}

func oomReadJSON(path string, v any) bool {
	b, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(b, v) == nil
}

// oomReadJSONChecked is oomReadJSON that also says when the file EXISTS but
// could not be read or parsed (torn, hand-edited, disk full). A missing file is
// normal (first start) and returns no warning. The caller proceeds as if there
// were no state, so without the warning a standing cap or an OOM attribution
// would silently vanish.
func oomReadJSONChecked(path string, v any) (ok bool, warning string) {
	if oomReadJSON(path, v) {
		return true, ""
	}
	// Only a genuinely absent file is normal. Any OTHER stat failure (EACCES on
	// a parent directory, EIO, ENOTDIR) means the file may well be there and we
	// simply could not look, so the warning has to stand: a standing cap or an
	// OOM kill recorded there is not applied, and saying so is the whole point
	// of this check.
	if _, err := os.Stat(path); err != nil && os.IsNotExist(err) {
		return false, ""
	}
	return false, "[oomcap] warn: " + filepath.Base(path) + " exists but could not be read, so it is treated as empty (a standing cap or an OOM kill recorded there is not applied)"
}

func oomWriteJSON(path string, v any) error {
	// A HotSwap parent and candidate both write these files at start. Without
	// the lock one can truncate the shared .tmp while the other renames it, and
	// the state file ends up holding a partial write.
	release, err := acquireJWTStoreLock(path)
	if err != nil {
		return err
	}
	defer release()
	return oomWriteJSONLocked(path, v)
}

func oomWriteJSONLocked(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// readVmstatOOMKills returns the kernel's oom_kill counter since boot, -1 if
// unreadable.
func readVmstatOOMKills() int64 {
	b, err := os.ReadFile("/proc/vmstat")
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, " "); ok && k == "oom_kill" {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return n
			}
		}
	}
	return -1
}

func readBootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// parseCgroupOOMKills reads the oom_kill field out of a cgroup v2 memory.events
// file. ok is false when the field is absent or unparseable.
func parseCgroupOOMKills(events string) (int64, bool) {
	for _, line := range strings.Split(events, "\n") {
		if k, v, ok := strings.Cut(line, " "); ok && k == "oom_kill" {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n >= 0 {
				return n, true
			}
		}
	}
	return 0, false
}

// readCgroupOOMKills returns the OOM-kill counter of the cgroup subtree this
// process runs in, and a scope label naming which cgroup it was read from.
//
// memory.events is hierarchical, so a cgroup's counter includes every kill in
// its descendants. The process's own cgroup is not used: systemd removes a
// service's cgroup when it stops and creates a new one on restart, so its
// counter resets exactly when we need to compare across a restart. The parent
// (or the nearest ancestor with a readable file) persists, and still counts only
// kills inside that subtree, not the whole host's. When the process IS the mount
// root (a container), its own file is the persistent one and is used.
//
// What the subtree covers, honestly: for a system unit that parent is
// /system.slice, which also holds every OTHER service on the box, and with the
// systemd Docker driver it holds the containers too. A beta provider container
// running on the same host can therefore bump the counter this provider reads
// and be blamed on it here. That is a deliberate trade for a counter that
// survives a restart; the scope label travels with the reading so an operator
// reading the log can see which subtree the number covered.
// ok is false when no memory.events can be read (cgroup v1, no cgroup).
func readCgroupOOMKills(mount, selfCgroup string) (kills int64, scope string, ok bool) {
	rel := ""
	for _, line := range strings.Split(selfCgroup, "\n") {
		if strings.HasPrefix(line, "0::") {
			rel = strings.TrimSpace(strings.TrimPrefix(line, "0::"))
			break
		}
	}
	if rel == "" {
		return 0, "", false
	}
	mount = filepath.Clean(mount)
	dir := filepath.Join(mount, rel)
	if dir != mount {
		dir = filepath.Dir(dir) // start at the parent: it outlives our own cgroup
	}
	for {
		if b, err := os.ReadFile(filepath.Join(dir, "memory.events")); err == nil {
			if n, found := parseCgroupOOMKills(string(b)); found {
				at := strings.TrimPrefix(dir, mount)
				if at == "" {
					at = "/"
				}
				return n, "cgroup:" + at, true
			}
		}
		if dir == mount || len(dir) <= len(mount) {
			return 0, "", false
		}
		dir = filepath.Dir(dir)
	}
}

// oomKillEpoch returns the (epoch, counter) pair the marker stores and compares.
// The epoch is the boot id, plus the scope the counter covers when it comes from
// a cgroup: a reading is only comparable to a marker taken from the same counter
// on the same boot, and oomKilledSinceMarker already refuses to compare across
// different epochs. With a readable cgroup file the counter covers this
// process's ANCESTOR cgroup's subtree (see readCgroupOOMKills on what that
// subtree includes: for a system unit, /system.slice and everything under it),
// so a kill anywhere in that subtree counts, and a kill elsewhere on the host
// does not. Otherwise it is the host-wide /proc/vmstat counter with the plain
// boot id, as before. The first start after an upgrade has a plain-boot-id
// marker, so it is not compared (never a false attribution).
func oomKillEpoch(bootID, mount, selfCgroup string, vmstatKills int64) (string, int64) {
	if bootID != "" {
		if n, scope, ok := readCgroupOOMKills(mount, selfCgroup); ok {
			return bootID + "|" + scope, n
		}
	}
	return bootID, vmstatKills
}

// readOOMKillEpoch is oomKillEpoch for the running process.
func readOOMKillEpoch() (string, int64) {
	self, _ := os.ReadFile("/proc/self/cgroup")
	return oomKillEpoch(readBootID(), "/sys/fs/cgroup", string(self), readVmstatOOMKills())
}

// oomCapResetOnOff forgets the standing automatic cap. Turning the kill switch
// off has to mean the automatic cap is GONE, not merely not enforced while off:
// nothing ages the cap while off (the reduce and relax logic never runs), so a
// cap set days ago is still there, still binding the moment the switch goes back
// on, and it can shed proxies on the very start the operator turned the switch
// back on to let the pool grow. The reduction history is kept: it is what stops
// a flapping box from cutting the pool again on the very next OOM.
//
// Deliberately NOT an age check on SinceUnix. A long-running provider
// legitimately holds the same cap for days (SinceUnix only moves at a reduction
// or a relax, and a relax is evaluated at start), so dropping a cap merely
// because it is old would shed proxies mid-run on a healthy box. "off" is the
// operator saying stop, and stop means no standing cap.
func oomCapResetOnOff(now time.Time) []string {
	dir, err := oomCapDir()
	if err != nil {
		return nil
	}
	statePath := filepath.Join(dir, "oom_cap.json")
	var st oomCapState
	if !oomReadJSON(statePath, &st) || st.Cap <= 0 {
		return nil
	}
	from := st.Cap
	st.Cap = 0
	if werr := oomWriteJSON(statePath, st); werr != nil {
		importantLogf("[oomcap] warn: could not clear the automatic cap %d (%v); it stays in place and is not enforced while the mode is off\n", from, werr)
		return nil
	}
	ledgerRecord(ledgerEntry{Actor: "oomcap", Action: "clear", From: from, To: 0, Mode: oomCapModeName(oomCapOff),
		Reason: "kill switch off"}, now)
	return []string{"[oomcap] cleared the automatic start cap " + strconv.Itoa(from) + " -> none (the kill switch forgets the standing cap)"}
}

// oomCapStartupDecision is what the once-per-start decision concluded: the log
// lines it produced, the decision itself, and the condition it was made under.
// The decision is carried out of oomCapDecide so decideOOMCapStartup can report
// it (and capture evidence) without re-deriving the state it already read.
type oomCapStartupDecision struct {
	Lines     []string
	Decision  oomCapDecision
	Condition string
}

// oomCapDecide runs once per start BEFORE the launch selection: it reads the
// previous marker, decides what an OOM-aware cap does, persists the cap state and
// returns the log lines. In "on" mode the persisted cap is then enforced by
// effectiveTrimCapSource for this very start; otherwise it is only reported.
func oomCapDecide(desired int, bootID string, oomKills int64, now time.Time) []string {
	return oomCapDecideDetailed(desired, bootID, oomKills, now).Lines
}

// oomCapDecideDetailed is oomCapDecide that also reports what it decided, so the
// caller can write the decision into an incident bundle instead of parsing it
// back out of the log line.
func oomCapDecideDetailed(desired int, bootID string, oomKills int64, now time.Time) oomCapStartupDecision {
	mode := oomCapMode()
	if mode == oomCapOff {
		// The operator's kill switch, not an OOM event: the cap is forgotten and
		// no evidence is due. Action stays empty so nothing captures a bundle.
		return oomCapStartupDecision{Lines: oomCapResetOnOff(now), Condition: "the OOM cap is off"}
	}
	dir, err := oomCapDir()
	if err != nil {
		return oomCapStartupDecision{}
	}
	_ = os.MkdirAll(dir, 0o700)
	statePath := filepath.Join(dir, "oom_cap.json")

	var warnings []string
	var prev oomMarker
	havePrev, w := oomReadJSONChecked(filepath.Join(dir, "run.marker"), &prev)
	if w != "" {
		warnings = append(warnings, w)
	}
	var st oomCapState
	if _, w := oomReadJSONChecked(statePath, &st); w != "" {
		warnings = append(warnings, w)
	}

	var d oomCapDecision
	var msg string
	prevSince := st.SinceUnix
	if havePrev && oomKilledSinceMarker(&prev, bootID, oomKills, now) {
		st, d = oomCapOnOOM(st, prev.Proxies, desired, now)
		msg = "OOM kill since the last start (peak running " + strconv.Itoa(prev.Proxies) + ")"
	} else {
		st, d = oomCapOnCleanStart(st, desired, now)
		msg = "no OOM since the last start"
	}
	werr := oomWriteJSON(statePath, st)

	if d.Action == "none" || d.Action == "" {
		// No cap moved, but the state may still have: an OOM the cap cannot
		// answer restarts the clean-window clock (oomCapOnOOM), and that
		// reset exists only if this write lands. A failure here is reported
		// like any other, or the next start relaxes a cap this one meant to
		// hold - the silent half of the same reader/writer disagreement.
		if werr != nil {
			// A clean start with no standing cap changes nothing, so do not claim a
			// clock reset that was never due; say which of the two was lost.
			msg := "[oomcap] warn: could not persist the cap state (" + werr.Error() + ")"
			if st.SinceUnix != prevSince {
				msg += "; the clean-window reset could not be recorded"
			}
			warnings = append(warnings, msg)
		}
		return oomCapStartupDecision{Lines: warnings, Decision: d, Condition: msg}
	}
	modeName := "shadow"
	if mode == oomCapOn {
		modeName = "on"
	}
	// Persistence is what makes the cap exist: effectiveTrimCapSource reads
	// this file, so an unpersisted decision is enforced by nothing. Recording
	// it anyway would put an "applied" line in the audit trail for a cap the
	// next read cannot find - the reader/writer disagreement the ledger exists
	// to prevent. Say so instead, and leave the timeline to the last cap that
	// really was persisted.
	if werr != nil {
		// Nothing was written, so no decision is reported and no bundle is due:
		// captureOOMCapIncident skips an empty action, which is why this line
		// says it in the log rather than in a Condition nothing would render.
		return oomCapStartupDecision{
			Lines: append(warnings, "[oomcap] warn: could not persist the cap state ("+werr.Error()+"); the decision ("+oomCapActionPhrase(d, mode == oomCapOn)+") was neither applied nor recorded"),
		}
	}
	ledgerRecord(ledgerEntry{Actor: "oomcap", Action: d.Action, From: d.From, To: d.To, Mode: modeName, Reason: msg}, now)
	verb, tail := "shadow: "+msg+": ", " (not enforced; set URNETWORK_OOM_CAP=on to enforce)"
	if mode == oomCapOn {
		verb, tail = "applied: "+msg+": ", ""
	}
	return oomCapStartupDecision{
		Lines:     append(warnings, "[oomcap] "+verb+oomCapActionPhrase(d, mode == oomCapOn)+tail),
		Decision:  d,
		Condition: msg,
	}
}

// oomCapActionPhrase words a decision for the log: "would reduce ..." in shadow,
// "reduced ..." when enforced. A frozen decision changes nothing, so it reads as
// holding the cap rather than as a move between two equal numbers.
func oomCapActionPhrase(d oomCapDecision, applied bool) string {
	from := "none"
	if d.From > 0 {
		from = strconv.Itoa(d.From)
	}
	verb := map[bool]map[string]string{
		false: {"reduce": "would reduce", "relax": "would relax", "clear": "would clear", "frozen": "would hold"},
		true:  {"reduce": "reduced", "relax": "relaxed", "clear": "cleared", "frozen": "held"},
	}[applied][d.Action]
	if verb == "" {
		verb = d.Action
	}
	if d.Action == "frozen" {
		return verb + " the automatic start cap at " + strconv.Itoa(d.To) + " (reduction limit reached)"
	}
	to := "none"
	if d.To > 0 {
		to = strconv.Itoa(d.To)
	}
	return verb + " the automatic start cap " + from + " -> " + to
}

// oomMarkerWithPeak raises the marker's proxy count to the observed running
// count when that is higher (the peak within this start), and reports whether it
// changed. The count only ever rises, so a partial ramp never lowers it.
func oomMarkerWithPeak(m oomMarker, running int) (oomMarker, bool) {
	if running <= m.Proxies {
		return m, false
	}
	m.Proxies = running
	return m, true
}

// oomMarkerWithHeartbeat refreshes the marker's LastSeenUnix to now when it has
// never been set or oomHeartbeatInterval has passed since it was last
// refreshed, and reports whether it changed. Bounding the rate keeps this off
// the hot path of the periodic pool-controller tick that calls it.
func oomMarkerWithHeartbeat(m oomMarker, now time.Time) (oomMarker, bool) {
	if m.LastSeenUnix != 0 && now.Sub(time.Unix(m.LastSeenUnix, 0)) < oomHeartbeatInterval {
		return m, false
	}
	m.LastSeenUnix = now.Unix()
	return m, true
}

// oomCapUpdatePeak records a higher running count in this start's marker and
// refreshes its heartbeat at a bounded rate, so a long-running provider's
// marker is never judged stale by oomKilledSinceMarker just because it started
// more than oomMarkerMaxAge ago. Cheap: it only writes when the peak rises or
// the heartbeat is due.
//
// The heartbeat runs even with the kill switch off, and only the peak update is
// skipped. The heartbeat exists to prove "this process is still up", and
// oomKilledSinceMarker ages the marker against oomMarkerMaxAge. Gating the
// heartbeat on the mode meant a box left off for a maintenance weekend came
// back with a frozen marker, and the first real OOM kill after re-enabling was
// refused as stale: no reduction, no log line. Refusing a kill is the one
// failure this whole mechanism must never make.
func oomCapUpdatePeak(running int, now time.Time) {
	off := oomCapMode() == oomCapOff
	dir, err := oomCapDir()
	if err != nil {
		return
	}
	path := filepath.Join(dir, "run.marker")
	var m oomMarker
	if !oomReadJSON(path, &m) {
		return
	}
	next := m
	var peakChanged bool
	if !off {
		next, peakChanged = oomMarkerWithPeak(next, running)
	}
	next, heartbeatChanged := oomMarkerWithHeartbeat(next, now)
	if peakChanged || heartbeatChanged {
		_ = oomWriteJSON(path, next)
	}
}

// oomCapRecordStart writes this start's marker (after the launch selection, so
// it records what was actually launched).
//
// It writes in every mode, including off. The marker only observes state, and
// oomCapUpdatePeak keeps refreshing its heartbeat while the kill switch is off,
// so skipping the write here left an OLD marker alive with the OOMKills
// baseline and peak of the last start that ran with the switch on. A kill that
// happened while the switch was off was then blamed, with that stale peak, on
// the first clean start after it went back on.
func oomCapRecordStart(launching int, bootID string, oomKills int64, now time.Time) {
	dir, err := oomCapDir()
	if err != nil {
		return
	}
	_ = os.MkdirAll(dir, 0o700)
	_ = oomWriteJSON(filepath.Join(dir, "run.marker"), oomMarker{BootID: bootID, OOMKills: oomKills, Proxies: launching, StartedUnix: now.Unix()})
}

// oomCapRunningProxies is how many proxies this process launched at start: the
// count the pool controller raises the marker's peak from and the count the
// live `set oom-cap on` reports the shed against. The relay reads the same
// number from its pool (runningProxyCountForPressure); the miner opens its pool
// once from desired(), so the launch count is what is running until the reload
// budget admits more, and this bookkeeping must not walk the state files on
// every pressure tick.
var oomCapRunningProxies atomic.Int64

// setOOMCapRunningProxies records the launch count start() opened the pool with.
func setOOMCapRunningProxies(n int) { oomCapRunningProxies.Store(int64(n)) }

// oomCapRunning is the proxy count start() launched.
func oomCapRunning() int { return int(oomCapRunningProxies.Load()) }

// oomCapEpoch is this process's (boot id, oom_kill counter) reading, taken once:
// the startup decision and the marker it records must compare the same
// baseline, and the counter must not move between the two reads.
var oomCapEpoch = sync.OnceValues(readOOMKillEpoch)

// oomCapPersistedMode is the control value the startup decision read from
// provider_state.json before the control socket existed (see
// oomCapLoadPersistedMode). oomCapMode consults it only when the live in-process
// state has no oom_cap value, so a runtime set always wins and a stale file can
// never override one.
var oomCapPersistedMode atomic.Value // string

// oomCapLoadPersistedMode makes a persisted `set oom-cap on|off|shadow` visible
// to the startup decision. run.go loads the control state after the proxy
// manager starts (it is the socket's store, opened later), so at the decision
// globalControlState is still empty and only URNETWORK_OOM_CAP would be read:
// an operator's persisted kill switch would miss the one decision that has to
// apply it to this very start. The file is read, never adopted: run.go still
// merges the queue urnet-tools wrote while the provider was stopped, and the
// live in-process state still outranks this value once it exists.
func oomCapLoadPersistedMode() {
	if _, ok := globalControlState.get("oom_cap"); ok {
		return
	}
	loaded, err := loadControlState()
	if err != nil || loaded == nil {
		return
	}
	if v, ok := loaded.get("oom_cap"); ok {
		oomCapPersistedMode.Store(v)
	}
}

var (
	// oomCapStartupOnce gates the startup decision to one per process.
	// desired() is also the read the command paths and the provide loop use
	// (importLegacy false), and a command must never re-decide the cap for a
	// running process.
	oomCapStartupOnce sync.Once
	// oomCapStartupMarkerOnce gates this start's marker write the same way.
	oomCapStartupMarkerOnce sync.Once
)

// decideOOMCapStartup runs the startup decision and logs its lines, once per
// process, at the point desired() is about to read the cap.
func decideOOMCapStartup(desired int) {
	oomCapStartupOnce.Do(func() {
		oomCapLoadPersistedMode()
		bootID, oomKills := oomCapEpoch()
		decision := oomCapDecideDetailed(desired, bootID, oomKills, time.Now())
		for _, line := range decision.Lines {
			importantLogf("%s\n", line)
		}
		// An OOM-cap action that moved the cap (or held it at the reduction
		// limit) is the one moment the decision is visible before the pool it
		// sizes is built: capture there, not from a sampler that would have to
		// guess which start was the OOM one.
		captureOOMCapIncident(decision)
	})
}

// recordOOMCapStartup writes this start's marker once the launch selection has
// settled, so oomCapUpdatePeak has a peak to raise and the next start has a
// baseline to compare the OOM counter against.
func recordOOMCapStartup(launching int) {
	oomCapStartupMarkerOnce.Do(func() {
		bootID, oomKills := oomCapEpoch()
		oomCapRecordStart(launching, bootID, oomKills, time.Now())
	})
}

// resetOOMCapStartupForTest forgets that this process decided and recorded its
// start, re-reads the epoch and drops the persisted-mode fallback, so a test
// can drive a second start through desired(). Tests only.
func resetOOMCapStartupForTest() {
	oomCapStartupOnce = sync.Once{}
	oomCapStartupMarkerOnce = sync.Once{}
	oomCapEpoch = sync.OnceValues(readOOMKillEpoch)
	oomCapPersistedMode.Store("")
}
