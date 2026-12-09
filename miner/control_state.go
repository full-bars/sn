package miner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// control_state.go ports the 3.23-fix v33 provider's control-state store
// (provider/control_state.go) onto the miner. It is the one record of every
// runtime setting an operator can change through the control socket
// (control_socket.go). The provider process is the only writer, so there is
// none of the read-modify-write trouble of the legacy per-key override files
// the resolve* functions in the miner's proxy manager still read as a
// fallback.
//
// The file format is the v33 format (provider_state.json, version 2 envelope
// with per-key metadata) and it lives in the miner's state directory, so
// URNETWORK_STATE_DIR keeps working and a state directory written by a
// 3.23-fix provider is adopted as-is.

// Source identifies where a control setting value originated.
type Source string

const (
	SourceSocket  Source = "socket"
	SourceEnv     Source = "env"
	SourcePending Source = "pending"
	SourceLegacy  Source = "legacy"
	SourceDefault Source = "default"
)

// configMeta records the provenance of a single control setting.
type configMeta struct {
	Source Source    `json:"source"`
	SetAt  time.Time `json:"set_at,omitempty"`
}

// controlClaimReceipt identifies a claimed queue file whose effects have been
// persisted. Sequence numbers establish ordering; IDs prevent a different
// file with the same sequence from being mistaken for an applied claim.
type controlClaimReceipt struct {
	Seq uint64 `json:"seq"`
	ID  string `json:"id"`
}

type controlAppliedClaims struct {
	HighWater uint64                `json:"high_water"`
	Receipts  []controlClaimReceipt `json:"receipts,omitempty"`
}

// supersededControlOp records that a socket mutation persisted a value after op
// Index of the claimed batch (Seq, ID) was read but not committed, and wrote the
// same key. The op must never be applied later: its batch may still be on disk
// and would otherwise replay the older value over the acknowledged one. The
// pair (seq, index) is the op's identity, so the record survives restarts, retries
// and a refused archive without needing the queue lock.
type supersededControlOp struct {
	Seq   uint64 `json:"seq"`
	ID    string `json:"id"`
	Index int    `json:"index"`
	Key   string `json:"key"`
}

// controlStateEnvelope is the v2 on-disk format for provider_state.json.
type controlStateEnvelope struct {
	Version       int                   `json:"version"`
	Values        map[string]string     `json:"values"`
	Meta          map[string]configMeta `json:"meta,omitempty"`
	AppliedClaims *controlAppliedClaims `json:"applied_claims,omitempty"`
	// Superseded keeps the queued ops a later socket write overrode, so a
	// claimed batch that lands after that write cannot replay them.
	Superseded []supersededControlOp `json:"superseded_claims,omitempty"`
}

// controlState is the provider's own in-memory record of every runtime
// setting an operator can change via the control socket. All access goes
// through this type's methods, which hold mu for their whole body.
type controlState struct {
	mu            sync.RWMutex
	values        map[string]string
	meta          map[string]configMeta
	appliedClaims *controlAppliedClaims
	// superseded holds the queued ops a socket mutation wrote over. They are
	// persisted with the values, so a claimed batch that survives a failed
	// commit cannot replay them at the next start.
	superseded []supersededControlOp
	// passthrough preserves unrecognized keys from v2 envelopes across
	// load to persist round-trips so a rollback does not drop them.
	passthroughValues map[string]string
	passthroughMeta   map[string]configMeta
	// txMu serializes the read-modify-write-persist-rollback sequence that
	// makes up one logical set/clear operation; the per-method mu does not
	// span that sequence.
	txMu sync.Mutex
	// serveGate holds socket mutations back until the listen-time queue merge
	// and the live effects it starts have finished. A set or clear served
	// between the listener binding and that merge used to be acknowledged and
	// persisted and then overwritten by the older queued op, and the queued
	// op's live effects could run after the newer change. Socket mutations
	// take it for reading; the merge holds it for writing. txMu alone cannot
	// order these, because the socket transaction can finish before the merge
	// reads the queue.
	serveGate sync.RWMutex
	// queueStuckMu guards queueStuck. It is separate from mu because the
	// recovery retry writes files and must not hold the value lock while it
	// does.
	queueStuckMu sync.Mutex
	// queueStuck is set when the merge can neither archive the ops it refused
	// nor rewrite the queue down to just them. The queue then still holds ops
	// the merge applied, so the next start would replay them over any newer
	// acknowledged write. Socket mutations retry the rewrite once and are
	// refused until it works; reads are never blocked.
	queueStuck *stuckControlQueue
	// shutdownFn triggers the same graceful shutdown path as SIGTERM: it is
	// set by the provide run before the socket is opened.
	shutdownFn func()
	// lifetimeCtx is the provider run's context, set by startControlSocket.
	// Commands that start background work derive from it so that work ends
	// with the provider instead of outliving a clean shutdown.
	lifetimeCtx context.Context
}

// setLifetimeContext records the run context a control command's background
// work must follow. It is set once when the socket opens.
func (s *controlState) setLifetimeContext(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lifetimeCtx = ctx
}

// lifetimeContext returns the run context for control commands. Callers that
// have no socket (tests, direct entry points) get nil and fall back to their
// own context.
func (s *controlState) lifetimeContext() context.Context {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lifetimeCtx
}

// holdMutations blocks socket mutations until the returned function is
// called. The listen-time merge holds it across the bind, the merge and the
// live effects, so no set or clear can land in the middle of the backlog.
func (s *controlState) holdMutations() func() {
	s.serveGate.Lock()
	return s.serveGate.Unlock
}

// beginMutation marks one socket mutation (set, clear, audit switch) as in
// progress, waiting out a listen-time merge and its live effects.
func (s *controlState) beginMutation() { s.serveGate.RLock() }

// endMutation releases the mutation mark.
func (s *controlState) endMutation() { s.serveGate.RUnlock() }

// stuckControlQueue is a batch the merge could not finalize: the file a
// refusal names, the refused ops the retry writes back into it, and the head of
// the file the merge read (how many ops, and their hash) so the retry can tell
// those apart from a command a client appended after the read. The ops this
// merge already applied stay in the queue until that write lands.
type stuckControlQueue struct {
	queuePath string
	// claim is the claimed queue file a failed batch left behind, with the ops
	// it holds. The retry finalizes exactly that batch: the archive, the
	// receipt and the persist are one transaction, so a command must not be
	// acknowledged while an older batch is uncommitted.
	claim    *controlClaimFile
	ops      []pendingControlOp
	rejected []rejectedPendingOverride
	// consumed is how many ops at the head of the queue the merge read, and
	// consumedHash is those ops. The retry drops exactly them, so a command
	// appended after the merge read survives the recovery write.
	consumed     int
	consumedHash [sha256.Size]byte
}

// markClaimStuck records a claimed batch the merge could not finalize. Every
// socket mutation from then on retries the batch before it changes anything,
// because the batch holds the operator's queued values and a newer
// acknowledged write would be replayed over by it on the next start.
func (s *controlState) markClaimStuck(claim *controlClaimFile, ops []pendingControlOp, rejected []rejectedPendingOverride) {
	s.queueStuckMu.Lock()
	defer s.queueStuckMu.Unlock()
	s.queueStuck = &stuckControlQueue{
		queuePath: claim.Path,
		claim:     claim,
		ops:       ops,
		rejected:  rejected,
	}
}

// markQueueStuck records a queue the merge could not finalize. Every socket
// mutation from then on retries the recovery rewrite before it changes
// anything, because the queue still holds ops the merge applied and the next
// start would replay them over the newer write. consumed is the whole queue
// the merge read.
func (s *controlState) markQueueStuck(queuePath string, rejected []rejectedPendingOverride, consumed []pendingControlOp) {
	if len(rejected) == 0 {
		return
	}
	s.queueStuckMu.Lock()
	defer s.queueStuckMu.Unlock()
	s.queueStuck = &stuckControlQueue{
		queuePath:    queuePath,
		rejected:     rejected,
		consumed:     len(consumed),
		consumedHash: pendingControlOpsHash(consumed),
	}
}

// clearQueueStuck drops the mark once the queue no longer holds applied ops.
func (s *controlState) clearQueueStuck() {
	s.queueStuckMu.Lock()
	defer s.queueStuckMu.Unlock()
	s.queueStuck = nil
}

// resolveStuckQueue is the mutation class's gate on a queue the merge could
// not finalize. It retries the recovery rewrite once, under the same
// cross-process lock the merge and urnet-tools take, and clears the condition
// when that works: the queue then holds the refused ops plus anything queued
// after the merge read it, and none of the ops this process applied, so a
// later write cannot be replayed over. A non-nil error names the queue file and
// the state directory, and the caller must refuse its command without applying
// or persisting anything. Reads never call this, so get, status and diag keep
// answering while the queue is stuck.
func (s *controlState) resolveStuckQueue() error {
	s.queueStuckMu.Lock()
	stuck := s.queueStuck
	s.queueStuckMu.Unlock()
	if stuck == nil {
		return nil
	}
	if stuck.claim != nil {
		applied, ok := s.finalizeControlClaim(stuck.claim, stuck.ops)
		if !ok {
			tlog("❌ [control] the claimed queue file %s in %s still cannot be saved, refusing the change\n",
				stuck.queuePath, filepath.Dir(stuck.queuePath))
			return fmt.Errorf("the control queue file %s in state directory %s holds overrides this process already applied and cannot be saved (%d refused); the change was refused and not applied. Fix the state directory and repeat the command",
				stuck.queuePath, filepath.Dir(stuck.queuePath), len(stuck.rejected))
		}
		s.clearQueueStuck()
		tlog("⚙️ [control] saved the queued overrides in %s and cleared the stuck queue\n", stuck.queuePath)
		applyMergedControlOverrideEffects(applied)
		return nil
	}
	err := rewriteStuckControlQueue(stuck)
	if err != nil {
		tlog("❌ [control] the queue %s in %s still cannot be saved, refusing the change: %s\n",
			stuck.queuePath, filepath.Dir(stuck.queuePath), err)
		return fmt.Errorf("the control queue %s in state directory %s holds overrides this process already applied and cannot be rewritten (%v); the change was refused and not applied. Fix the state directory and repeat the command",
			stuck.queuePath, filepath.Dir(stuck.queuePath), err)
	}
	s.clearQueueStuck()
	tlog("⚙️ [control] saved the refused overrides in %s and cleared the stuck queue\n", stuck.queuePath)
	return nil
}

// rewriteStuckControlQueue performs the recovery write. It takes the queue's
// cross-process lock and re-reads the file first, because a client whose socket
// command got ENOENT can append to the queue after the merge read it and
// writing the refused ops alone would drop that command. The write keeps the
// refused ops and every op after the head the merge consumed, and drops only
// that head, which the merge already applied. It is a var so a test can prove
// the gate retries exactly once per mutation.
var rewriteStuckControlQueue = func(stuck *stuckControlQueue) error {
	release, err := acquireFileLock(stuck.queuePath)
	if err != nil {
		return err
	}
	defer release()
	kept, err := keptStuckQueueOps(stuck)
	if err != nil {
		return err
	}
	if appended := len(kept) - len(stuck.rejected); appended > 0 {
		tlog("[control] kept %d override(s) queued in %s after the merge read it\n", appended, stuck.queuePath)
	}
	return writePendingControlOverridesFile(stuck.queuePath, kept)
}

// controlKeys are the settings the socket accepts. This is the v33 key
// surface, unchanged, so the unmodified urnet-tools client validates and
// sends exactly the keys it sends to a 3.23-fix provider. Every key is
// persisted and reported; controlKeyEffect (control_socket.go) says what a
// write can actually do in this build, and node_name/ip_version in particular
// are persisted but have no consumer here.
var controlKeys = map[string]bool{
	"extender":                    true,
	"node_name":                   true,
	"fast_auth":                   true,
	"baseline":                    true,
	"proxy_self_heal":             true,
	"proxy_url_max":               true,
	"proxy_url_refresh":           true,
	"proxy_dead_cleanup_scope":    true,
	"proxy_dead_cleanup_interval": true,
	"hot_restart":                 true,
	"gomemlimit":                  true,
	"gogc":                        true,
	"profile":                     true,
	"ramlogs":                     true,
	"metrics":                     true,
	"metrics_listen":              true,
	"proxy_audit":                 true,
	"pprof":                       true,
	"smart_dialer":                true,
	"h3":                          true,
	"tls_hello":                   true,
	"p2p_source_binding":          true,
	"p2p_forged_source_drop":      true,
	"h3_datagram":                 true,
	"h3_datagram_send":            true,
	"ip_version":                  true,
	"h1_plus":                     true,
	"oom_cap":                     true,
	"extender_discovery":          true,
	"extender_udp443":             true,
	"extender_udp4053":            true,
	"extender_udp53":              true,
}

// globalControlState is the single provider-wide instance, set by
// loadControlState during provider startup, before the control socket or any
// resolve* function can be reached.
var globalControlState = newControlState()

func newControlState() *controlState {
	return &controlState{
		values:            map[string]string{},
		meta:              map[string]configMeta{},
		passthroughValues: map[string]string{},
		passthroughMeta:   map[string]configMeta{},
	}
}

// get returns a setting raw string value and whether it has been set via
// the control socket. found=false means the socket has no opinion on this
// key and the caller should fall back to its legacy file or startup default.
func (s *controlState) get(key string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.values[key]
	return v, ok
}

// getWithMeta returns a setting value, its metadata, and whether it was found.
func (s *controlState) getWithMeta(key string) (string, configMeta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.values[key]
	return v, s.meta[key], ok
}

// set validates key against controlKeys and stores value with SourceSocket.
// It does not persist; callers that want durability call persist().
func (s *controlState) set(key, value string) error {
	return s.setWithValue(key, value, SourceSocket)
}

// setWithValue validates key and stores value plus meta under the write lock.
func (s *controlState) setWithValue(key, value string, src Source) error {
	if !controlKeys[key] {
		return fmt.Errorf("unknown control key %q", key)
	}
	if key == "tls_hello" {
		var ok bool
		value, ok = canonicalTlsHelloValue(value)
		if !ok {
			return tlsHelloValueError
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = value
	s.meta[key] = configMeta{Source: src, SetAt: time.Now()}
	// Remove from passthrough if it was there - prevents stale passthrough
	// values from clobbering a live set at persist time.
	delete(s.passthroughValues, key)
	delete(s.passthroughMeta, key)
	return nil
}

// clear validates key against controlKeys and removes it, so a later get
// reports found=false and every reader falls back to its legacy file or
// startup default exactly as if it had never been set.
func (s *controlState) clear(key string) error {
	if !controlKeys[key] {
		return fmt.Errorf("unknown control key %q", key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, key)
	delete(s.meta, key)
	delete(s.passthroughValues, key)
	delete(s.passthroughMeta, key)
	return nil
}

// snapshotV2 returns the full v2 envelope with values and meta, suitable for
// serializing to the v2 on-disk format.
func (s *controlState) snapshotV2() controlStateEnvelope {
	s.mu.RLock()
	defer s.mu.RUnlock()
	vals := make(map[string]string, len(s.values)+len(s.passthroughValues))
	for k, v := range s.values {
		vals[k] = v
	}
	for k, v := range s.passthroughValues {
		vals[k] = v
	}
	meta := make(map[string]configMeta, len(s.meta)+len(s.passthroughMeta))
	for k, m := range s.meta {
		meta[k] = m
	}
	for k, m := range s.passthroughMeta {
		meta[k] = m
	}
	var claims *controlAppliedClaims
	if s.appliedClaims != nil {
		claims = &controlAppliedClaims{HighWater: s.appliedClaims.HighWater,
			Receipts: append([]controlClaimReceipt(nil), s.appliedClaims.Receipts...)}
	}
	return controlStateEnvelope{Version: 2, Values: vals, Meta: meta, AppliedClaims: claims,
		Superseded: append([]supersededControlOp(nil), s.superseded...)}
}

// statusSnapshot returns every known setting with its value and metadata so
// the operator always sees the full picture, not just socket-overridden keys.
func (s *controlState) statusSnapshot() map[string]struct {
	Value string
	Meta  configMeta
} {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Pre-populate with env or code defaults for all known keys.
	envDefaults := map[string]string{
		"ramlogs":    os.Getenv("URNETWORK_RAMLOGS"),
		"fast_auth":  os.Getenv("URNETWORK_FAST_AUTH"),
		"metrics":    os.Getenv("URNETWORK_METRICS"),
		"profile":    os.Getenv("URNETWORK_PROFILE"),
		"gogc":       os.Getenv("GOGC"),
		"gomemlimit": os.Getenv("GOMEMLIMIT"),
	}

	out := make(map[string]struct {
		Value string
		Meta  configMeta
	}, len(controlKeys))
	for k := range controlKeys {
		if v, ok := s.values[k]; ok {
			out[k] = struct {
				Value string
				Meta  configMeta
			}{Value: v, Meta: s.meta[k]}
		} else if v := envDefaults[k]; v != "" {
			out[k] = struct {
				Value string
				Meta  configMeta
			}{Value: v, Meta: configMeta{Source: SourceEnv}}
		} else {
			out[k] = struct {
				Value string
				Meta  configMeta
			}{Value: "", Meta: configMeta{Source: SourceDefault}}
		}
	}
	return out
}

// startupValues returns the env-var values for restart-required keys - the
// values the running process actually started with. The dashboard compares
// these against the current control-state values to decide whether a restart
// banner is warranted.
func startupValues() map[string]string {
	out := map[string]string{
		"ramlogs": os.Getenv("URNETWORK_RAMLOGS"),
		"profile": os.Getenv("URNETWORK_PROFILE"),
	}
	return out
}

// controlStatePath returns <state>/provider_state.json, the provider's own
// private, atomically-written record of every socket-set control key. The
// state directory honours URNETWORK_STATE_DIR through providerStatePath.
func controlStatePath() (string, error) {
	return providerStatePath("provider_state.json")
}

// loadControlState reads controlStatePath() into a fresh controlState. A
// missing file means no setting has ever been changed via the socket. It
// handles both v2 envelopes and legacy flat maps.
func loadControlState() (*controlState, error) {
	path, err := controlStatePath()
	if err != nil {
		return nil, err
	}
	s := newControlState()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if len(data) == 0 {
		return s, nil
	}

	// Try the v2 envelope first (detected by the version field).
	var envelope controlStateEnvelope
	if err := json.Unmarshal(data, &envelope); err == nil && envelope.Version > 0 {
		s.appliedClaims = envelope.AppliedClaims
		s.superseded = envelope.Superseded
		for k, v := range envelope.Values {
			if controlKeys[k] {
				s.values[k] = v
				if m, ok := envelope.Meta[k]; ok {
					s.meta[k] = m
				}
			} else {
				// Unrecognized keys in v2 are preserved in a passthrough
				// section so a rollback does not drop them.
				s.passthroughValues[k] = v
				if m, ok := envelope.Meta[k]; ok {
					s.passthroughMeta[k] = m
				}
			}
		}
		for k, m := range envelope.Meta {
			if !controlKeys[k] {
				s.passthroughMeta[k] = m
			}
		}
		return s, nil
	}

	// Legacy flat map (no version field).
	var values map[string]string
	if err := json.Unmarshal(data, &values); err != nil {
		return nil, fmt.Errorf("provider_state.json: %w", err)
	}
	for k, v := range values {
		if controlKeys[k] {
			s.values[k] = v
			// Legacy-loaded values get SourceLegacy with zero time.
			s.meta[k] = configMeta{Source: SourceLegacy}
		}
		// Silently drop any key this binary no longer recognizes rather
		// than failing startup over it.
	}
	return s, nil
}

// pendingControlOp is one entry in <state>/pending_overrides.json, the queue
// urnet-tools writes when the provider is not running.
type pendingControlOp struct {
	Op    string `json:"op"` // "set" or "clear"
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
}

// mergedControlOverride is one queued op the merge applied to the state. The
// caller uses it to run the op's live part, because a queued op must reach a
// running miner the same way a socket set/clear does, not wait for the next
// restart. The merge itself cannot run it: the live side effects and a carrier
// restart must not hold txMu.
type mergedControlOverride struct {
	Op    string
	Key   string
	Value string
	// RestartCarrier is true when this op changes whether the extender
	// carriers should be running, the same decision the socket's set/clear
	// makes (carrierChangeOnSet, carrierChangeOnClear).
	RestartCarrier bool
}

// loadPendingControlOps reads the queue urnet-tools writes while the provider is
// stopped, without applying, persisting, or removing anything. Callers that need
// a resolved value before the normal control-state load (the baseline flag at
// startup runs before the manager can write its start mark) replay the keys they
// care about from this list; mergePendingControlOverrides still owns consuming
// the queue later in the same start.
func loadPendingControlOps() ([]pendingControlOp, error) {
	path, err := providerStatePath("pending_overrides.json")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var ops []pendingControlOp
	if err := json.Unmarshal(data, &ops); err != nil {
		return nil, err
	}
	return ops, nil
}

// pendingOverridesAfterReadHook is nil in production. Tests set it to queue an
// op between the merge's read and its delete, the window the lock closes.
var pendingOverridesAfterReadHook func()

// controlClaimStageHook is nil in production. Tests set it to observe or to
// fault-inject the durable steps of a claimed batch: the merge calls it with
// "after-claim" and the batch commit with "after-apply", "after-archive" and
// "after-persist". A non-nil error stops the commit at that point with nothing
// undone, the way a process crash does, so the test can restart and prove the
// next start neither loses nor replays the batch.
var controlClaimStageHook func(stage string, claim *controlClaimFile) error

// controlClaimStages names the injection points in the order they run.
const (
	controlClaimAfterClaim   = "after-claim"
	controlClaimAfterApply   = "after-apply"
	controlClaimAfterArchive = "after-archive"
	controlClaimAfterPersist = "after-persist"
	// controlClaimBeforeDelete stops the commit after the receipt is durable
	// and before the claimed file is removed: the state a failed delete leaves
	// behind.
	controlClaimBeforeDelete = "before-delete"
)

func runControlClaimStageHook(stage string, claim *controlClaimFile) error {
	if controlClaimStageHook == nil {
		return nil
	}
	return controlClaimStageHook(stage, claim)
}

// mergePendingControlOverrides applies the queue urnet-tools writes while the
// provider was stopped, then removes it. A malformed queue is left on disk
// for inspection rather than silently discarded. The log lines are the v33
// mergePendingOverrides ones verbatim (provider/pending_overrides.go), so the
// daemon log reads the same under either binary.
//
// The whole read-apply-persist-delete runs under the same cross-process lock
// urnet-tools holds while it appends to the queue
// (internal/urnettools/queuePendingOverrideIn takes pending_overrides.json.lock;
// acquireFileLock takes the same path+".lock"). A command queued and reported
// as accepted after this read but before the delete would otherwise be deleted
// with the file and never applied.
//
// The queue file is never applied in place. It is claimed by a rename to
// pending_overrides.claimed.<seq>.<id> first (claimControlQueue), and that
// claimed file is the record of the batch until its receipt is persisted: a
// crash between the rename and the persist leaves a file the next start
// applies, and a crash after the persist leaves a file the next start deletes
// without applying it again. Claimed files are applied in sequence order, and
// no new batch is claimed while an older claimed file is still on disk.
func mergePendingControlOverrides(state *controlState) []mergedControlOverride {
	path, err := providerStatePath(controlQueueFile)
	if err != nil {
		return nil
	}
	dir := filepath.Dir(path)
	// The lock file lives in the state dir; create it first so the acquire does
	// not fail on a home that has none yet, mirroring the client's MkdirAll.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		tlog("[control] failed to create %s dir, skipping merge: %s\n", dir, err)
		return nil
	}
	release, err := acquireFileLock(path)
	if err != nil {
		tlog("[control] failed to acquire pending_overrides.json lock, skipping merge: %s\n", err)
		return nil
	}
	defer release()
	return state.drainControlQueue(path).Effects
}

// controlUnappliedQueuedOp is one op a drain left on disk: the batch it sits in
// (Claim nil for the fresh queue) and its index inside that batch. It is what a
// socket mutation uses to tell whether a queued value survives its own write.
type controlUnappliedQueuedOp struct {
	Claim *controlClaimFile
	Index int
	Op    pendingControlOp
}

// controlDrain is what one pass over the queue did: the live effects it
// collected for the caller to run after releasing txMu, and the ops it could
// not commit. Nothing in a drain renames, applies or deletes anything the plan
// did not name.
type controlDrain struct {
	Effects   []mergedControlOverride
	Unapplied []controlUnappliedQueuedOp
	// FreshClaimFailed is set when the fresh queue itself could not be claimed,
	// so its ops are still in pending_overrides.json rather than in a claim.
	FreshClaimFailed bool
}

// recordUnapplied keeps every op of a batch the drain could not commit.
func (d *controlDrain) recordUnapplied(claim *controlClaimFile, ops []pendingControlOp) {
	for i, op := range ops {
		d.Unapplied = append(d.Unapplied, controlUnappliedQueuedOp{Claim: claim, Index: i, Op: op})
	}
}

// drainControlQueue executes the overlay plan under the queue lock the caller
// holds. It is the one code path that consumes the queue: the startup merge and
// every control socket mutation call it, so a socket write can never be ordered
// differently from a start.
//
// A batch it cannot commit stops the drain: its claimed file stays on disk and
// no newer batch is applied over it, because applying a newer value over an
// uncommitted older one is how a queued value gets reordered. The caller still
// proceeds with its own write (a mutation is never refused because the queue
// could not be settled); the unapplied ops are returned so it can supersede
// them durably.
func (s *controlState) drainControlQueue(path string) controlDrain {
	dir := filepath.Dir(path)

	// Forget the receipts of claimed files that are already gone, so the
	// envelope stays bounded by the live claims rather than growing with every
	// batch this state directory has ever applied. The prune does not persist;
	// the next persist writes the shortened list.
	s.pruneClaimReceipts(dir)
	s.pruneSupersededOps(dir)

	var drain controlDrain
	plan := planControlOverlay(dir, s.claimReceipts())
	if plan.StopErr != nil {
		tlog("[control] %s, leaving %s in place for inspection\n", plan.StopErr, filepath.Base(plan.StopPath))
		return drain
	}
	// The old merge queued an op between its read and its delete; the plan is
	// that read, so the hook fires here, before anything is claimed.
	if pendingOverridesAfterReadHook != nil && planHasFreshQueue(plan) {
		pendingOverridesAfterReadHook()
	}
	for _, batch := range plan.Batches {
		if batch.Claim == nil {
			claim, err := claimControlQueue(path, s.claimReceipts())
			if err != nil {
				tlog("[control] failed to claim pending_overrides.json, leaving it in place to retry next start: %s\n", err)
				drain.FreshClaimFailed = true
				drain.recordUnapplied(nil, batch.Ops)
				return drain
			}
			tlog("[control] claimed %s as %s\n", filepath.Base(path), filepath.Base(claim.Path))
			if err := runControlClaimStageHook(controlClaimAfterClaim, claim); err != nil {
				tlog("[control] left the claimed queue file %s in place: %s\n", claim.Path, err)
				drain.recordUnapplied(claim, batch.Ops)
				return drain
			}
			applied, ok := s.finalizeControlClaim(claim, batch.Ops)
			drain.Effects = append(drain.Effects, applied...)
			if !ok {
				drain.recordUnapplied(claim, batch.Ops)
				return drain
			}
			// Nothing is left to replay from this queue.
			s.clearQueueStuck()
			continue
		}
		if batch.Landed {
			if err := s.dropClaimedFile(*batch.Claim); err != nil {
				tlog("[control] could not remove the claimed queue file %s whose receipt is already persisted: %s\n", batch.Claim.Path, err)
				continue
			}
			tlog("[control] removed the claimed queue file %s, already applied\n", batch.Claim.Path)
			continue
		}
		applied, ok := s.finalizeControlClaim(batch.Claim, batch.Ops)
		drain.Effects = append(drain.Effects, applied...)
		if !ok {
			drain.recordUnapplied(batch.Claim, batch.Ops)
			return drain
		}
	}
	if !planHasFreshQueue(plan) {
		// Nothing is left to replay: every claimed batch is committed or
		// receipted, and there is no fresh queue. A mark from an earlier
		// failed batch no longer describes this state directory.
		s.clearQueueStuck()
	}
	return drain
}

// controlMutationDrain is the queue side of one socket mutation: the queue lock
// held from the final drain through the caller's persist, the live effects the
// drain applied, and the ops it could not commit. The lock must be released
// only after the mutation's own persist, so the queue and the state file record
// the same order every other process sees.
type controlMutationDrain struct {
	QueuePath string
	Dir       string
	Effects   []mergedControlOverride
	Unapplied []controlUnappliedQueuedOp
	// FreshClaimFailed is set when the queue file itself could not be claimed.
	FreshClaimFailed bool
	release          func()
}

// beginQueueDrain takes the control queue's cross-process lock and drains the
// backlog, so the socket write that follows is newer than every queued value.
// The keys are the ones the mutation is about to write: a queued op for one of
// them that the drain could not commit is dropped from the queue file (the
// socket value supersedes it by key), which is safe because the drain's failure
// means nothing newer than the queue was written yet.
//
// The caller must call finish after its own persist, and must run Effects
// outside txMu, before its own live effect: a drained value must never take
// effect over the newer value this command writes.
func (s *controlState) beginQueueDrain(keys map[string]bool) (*controlMutationDrain, error) {
	path, err := providerStatePath(controlQueueFile)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot prepare state directory %s: %w", dir, err)
	}
	release, err := acquireFileLock(path)
	if err != nil {
		return nil, fmt.Errorf("cannot lock the control queue %s in state directory %s: %w", path, dir, err)
	}
	drain := s.drainControlQueue(path)
	// A queued op the drain left in the queue file itself has no claim seq to
	// be ordered by, so it is superseded by rewriting the file without the ops
	// for the keys this mutation writes.
	if changed, err := supersedeFreshQueueOps(path, keys); err != nil {
		release()
		return nil, fmt.Errorf("the control queue %s in state directory %s holds overrides this process could not settle or rewrite: %w", path, dir, err)
	} else if changed {
		tlog("[control] dropped the queued override(s) for the key(s) this change writes from %s: the socket value is newer\n", filepath.Base(path))
	}
	return &controlMutationDrain{
		QueuePath:        path,
		Dir:              dir,
		Effects:          drain.Effects,
		Unapplied:        drain.Unapplied,
		FreshClaimFailed: drain.FreshClaimFailed,
		release:          release,
	}, nil
}

// supersedeFreshQueueOps removes the queued ops for keys from the queue file.
// The caller holds the queue lock. A missing or malformed file is left alone:
// neither can be applied at a later start (a malformed queue never parses), so
// neither can replay over the mutation. It reports whether the file changed.
func supersedeFreshQueueOps(path string, keys map[string]bool) (bool, error) {
	if len(keys) == 0 {
		return false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var ops []pendingControlOp
	if err := json.Unmarshal(data, &ops); err != nil {
		// Unparseable: the planner never applies it, so it cannot replay.
		return false, nil
	}
	kept := make([]pendingControlOp, 0, len(ops))
	for _, op := range ops {
		if keys[op.Key] {
			continue
		}
		kept = append(kept, op)
	}
	if len(kept) == len(ops) {
		return false, nil
	}
	if len(kept) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return false, err
		}
		return true, nil
	}
	return true, writePendingControlOverridesFile(path, kept)
}

// supersede records, under txMu and with the mutation's own persist, the queued
// ops in a claimed batch that could not be committed and that this key write
// overrides. It returns how many records were added.
func (d *controlMutationDrain) supersede(s *controlState, key string) int {
	recorded := s.supersedeUnappliedOps(map[string]bool{key: true}, d.Unapplied)
	if recorded > 0 {
		tlog("[control] %s supersedes %d unapplied queued override(s) for the same key\n", key, recorded)
	}
	return recorded
}

// finish releases the queue lock once the mutation's value is durable.
func (d *controlMutationDrain) finish() {
	if d.release != nil {
		d.release()
		d.release = nil
	}
}

// planHasFreshQueue reports whether the plan ends with the fresh queue, which is
// the batch the merge has to claim.
func planHasFreshQueue(plan controlOverlayPlan) bool {
	return len(plan.Batches) > 0 && plan.Batches[len(plan.Batches)-1].Claim == nil
}

// finalizeControlClaim commits one claimed batch: it applies the ops under
// txMu, archives the refusals, records the batch's receipt and persists values
// and receipt together, then removes the claimed file. It reports the live
// effects for the caller to run after txMu is released, never inside it.
//
// ok=false means the batch is not committed: its values are rolled back in
// memory, its claimed file stays on disk and the caller must not claim a newer
// batch. The batch's ops are recalled so a later mutation in this process
// retries them before it acknowledges anything (markClaimStuck).
func (s *controlState) finalizeControlClaim(claim *controlClaimFile, ops []pendingControlOp) ([]mergedControlOverride, bool) {
	s.txMu.Lock()
	defer s.txMu.Unlock()
	before := s.snapshotValues()
	// Name each key that lands, not just the count: an operator who ran
	// `urnet-tools set` while the provider was stopped needs to see THEIR
	// setting registered on the next start.
	appliedOps, appliedDesc, rejected := applyPendingControlOps(s, ops, claim)
	if err := runControlClaimStageHook(controlClaimAfterApply, claim); err != nil {
		tlog("[control] stopped after applying the claimed queue file %s; nothing was persisted: %s\n", claim.Path, err)
		s.markClaimStuck(claim, ops, rejected)
		return nil, false
	}
	// A refused op exists nowhere else once the claimed file is removed, so
	// the archive has to land before the receipt does. Recorded against the
	// claim's id and position, so a retry of this same batch cannot duplicate
	// an entry it already wrote.
	if len(rejected) > 0 {
		if err := recordRejectedPendingOverrides(claim.Path, rejected); err != nil {
			tlog("[control] could not archive the refused overrides in %s, leaving the claimed queue file in place to retry next start: %s\n", claim.Path, err)
			s.markClaimStuck(claim, ops, rejected)
			return appliedOps, false
		}
	}
	if err := runControlClaimStageHook(controlClaimAfterArchive, claim); err != nil {
		tlog("[control] stopped after archiving the refusals of %s; the batch is not committed and its values are left in memory: %s\n", claim.Path, err)
		s.markClaimStuck(claim, ops, rejected)
		return nil, false
	}
	s.recordClaimReceipt(claim.Seq, claim.ID)
	if err := s.persist(); err != nil {
		// Never leave values or a receipt in memory that a later persist
		// could write without the other half of the pair.
		s.restoreValues(before)
		tlog("[control] applied %d queued override(s) in memory but failed to persist, rolled the values back and left the claimed queue file %s in place to retry next start: %s\n", len(appliedOps), claim.Path, err)
		s.markClaimStuck(claim, ops, rejected)
		return nil, false
	}
	if err := runControlClaimStageHook(controlClaimAfterPersist, claim); err != nil {
		tlog("[control] stopped after persisting the claimed queue file %s; the receipt is durable and the next merge removes the file without replaying it: %s\n", claim.Path, err)
		return nil, false
	}
	if len(appliedOps) > 0 {
		tlog("⚙️ [control] applied %d queued override(s) from %s: %s\n",
			len(appliedOps), filepath.Base(claim.Path), strings.Join(appliedDesc, ", "))
	}
	// The receipt is durable now, so the file is only cleanup: a failed
	// delete leaves a receipted file the next merge removes without replaying
	// it.
	if err := runControlClaimStageHook(controlClaimBeforeDelete, claim); err != nil {
		tlog("[control] applied queued overrides but left the claimed queue file %s in place; its receipt stops a replay and the next merge removes it: %s\n", claim.Path, err)
		return appliedOps, true
	}
	if err := s.dropClaimedFile(*claim); err != nil {
		tlog("[control] applied queued overrides but could not remove the claimed queue file %s; its receipt stops a replay and the next merge removes it: %s\n", claim.Path, err)
	}
	return appliedOps, true
}

// applyPendingControlOps applies a batch in order while the caller holds txMu.
// It reports live effects for the caller to run after releasing txMu. claim is
// the claimed file this batch came from: its id and the op's index are stamped
// on every refusal, so the archive can tell a retry of the same batch from a
// new one, and they are what a supersession record names.
func applyPendingControlOps(state *controlState, ops []pendingControlOp, claim *controlClaimFile) ([]mergedControlOverride, []string, []rejectedPendingOverride) {
	var appliedOps []mergedControlOverride
	var appliedDesc []string
	var rejected []rejectedPendingOverride
	claimID := ""
	if claim != nil {
		claimID = claim.ID
	}
	for i, op := range ops {
		// Validate first, then whether a later socket write supersedes the op.
		// An invalid op is refused and archived even when its key was written
		// later: the operator's record of the value they queued must survive
		// the supersession, and an invalid op could never apply anyway.
		var applyErr error
		switch op.Op {
		case "set":
			// The socket path validates before it persists; the queue has to
			// hold to the same grammar. The client's check is looser for h3
			// ("auto", empty) and absent for keys like node_name, and a value
			// that only the queue accepted would be reported by get as set
			// while its reader quietly fell back to the default.
			if len(op.Value) > maxControlSetValue {
				applyErr = fmt.Errorf("value too large (max %d bytes)", maxControlSetValue)
			} else {
				applyErr = validateControlValue(op.Key, op.Value)
			}
		case "clear":
			if !controlKeys[op.Key] {
				applyErr = fmt.Errorf("unknown control key %q", op.Key)
			}
		default:
			applyErr = fmt.Errorf("unknown op %q", op.Op)
		}
		if applyErr == nil && claim != nil && state.opSuperseded(*claim, i) {
			// A socket mutation that persisted after this batch was read wrote
			// this key. Applying the queued value now would replay it over the
			// acknowledged one.
			tlog("[control] skipped queued override (key=%q op=%q) from %s: a later socket write changed the same key\n",
				op.Key, op.Op, filepath.Base(claim.Path))
			continue
		}
		// The old value decides whether the op flips the extender carriers,
		// exactly as the socket's set/clear computes it, so read it before
		// the op lands.
		oldValue, _, hadOld := state.getWithMeta(op.Key)
		restartCarrier := false
		if applyErr == nil {
			switch op.Op {
			case "set":
				if applyErr = state.setWithValue(op.Key, op.Value, SourcePending); applyErr == nil {
					restartCarrier = carrierChangeOnSet(op.Key, op.Value, oldValue, hadOld)
				}
			case "clear":
				if applyErr = state.clear(op.Key); applyErr == nil {
					restartCarrier = carrierChangeOnClear(op.Key, oldValue, hadOld)
				}
			}
		}
		if applyErr != nil {
			tlog("[control] rejected queued override (key=%q op=%q): %s. Kept in %s\n", op.Key, op.Op, applyErr, pendingOverridesRejectedFile)
			rejected = append(rejected, rejectedPendingOverride{
				Op:      op.Op,
				Key:     op.Key,
				Value:   op.Value,
				Reason:  applyErr.Error(),
				At:      time.Now().UTC().Format(time.RFC3339),
				ClaimID: claimID,
				Index:   i,
			})
			continue
		}
		appliedOps = append(appliedOps, mergedControlOverride{
			Op:             op.Op,
			Key:            op.Key,
			Value:          op.Value,
			RestartCarrier: restartCarrier,
		})
		if op.Op == "clear" {
			appliedDesc = append(appliedDesc, "cleared "+op.Key)
		} else {
			appliedDesc = append(appliedDesc, op.Key+"="+op.Value)
		}
	}
	return appliedOps, appliedDesc, rejected
}

// rewritePendingControlOverrides replaces the queue with the ops the merge
// refused, so a start that could not record them in
// pending_overrides.rejected.json still retries exactly those. Only the merge
// calls this, and it holds the lock for its whole body, so no command can have
// been appended since its read; the mutation gate uses keptStuckQueueOps
// instead. The write is temp-file-and-rename.
func rewritePendingControlOverrides(queuePath string, rejected []rejectedPendingOverride) error {
	ops := make([]pendingControlOp, 0, len(rejected))
	for _, r := range rejected {
		ops = append(ops, pendingControlOp{Op: r.Op, Key: r.Key, Value: r.Value})
	}
	return writePendingControlOverridesFile(queuePath, ops)
}

// pendingControlOpsHash is the identity of a run of queued ops: the merge
// records it for the head of the queue it consumed, and the recovery retry
// checks it before dropping that head, so an op appended after the merge read
// is never mistaken for one the merge already applied. The ops are hashed after
// parsing, so a re-encoded file with the same ops still matches.
func pendingControlOpsHash(ops []pendingControlOp) [sha256.Size]byte {
	encoded, err := json.Marshal(ops)
	if err != nil {
		// Every field is a string, so Marshal cannot fail; a zero hash then
		// matches the empty head and the retry keeps the whole file.
		return [sha256.Size]byte{}
	}
	return sha256.Sum256(encoded)
}

// keptStuckQueueOps re-reads the queue for the recovery write and returns every
// op it must keep: the refused ops, then anything a client appended after the
// merge read the file. It drops the head the merge consumed, and only when that
// head still holds exactly the ops the merge read. If the file changed
// underneath (a hand edit, or a second process), nothing is dropped: an error
// says so and the caller leaves the queue alone, because the applied ops can no
// longer be told apart from new ones. The caller holds the queue lock.
func keptStuckQueueOps(stuck *stuckControlQueue) ([]pendingControlOp, error) {
	kept := make([]pendingControlOp, 0, len(stuck.rejected))
	for _, r := range stuck.rejected {
		kept = append(kept, pendingControlOp{Op: r.Op, Key: r.Key, Value: r.Value})
	}
	data, err := os.ReadFile(stuck.queuePath)
	if err != nil {
		if os.IsNotExist(err) {
			// The queue was removed after the merge failed to finalize it, so
			// the refused ops are all that is left to save.
			return kept, nil
		}
		return nil, err
	}
	var ops []pendingControlOp
	if err := json.Unmarshal(data, &ops); err != nil {
		return nil, fmt.Errorf("%s is not readable as a list of overrides (%w); left untouched", stuck.queuePath, err)
	}
	if len(ops) < stuck.consumed || pendingControlOpsHash(ops[:stuck.consumed]) != stuck.consumedHash {
		return nil, fmt.Errorf("%s changed since the merge read it: it does not start with the %d override(s) this process consumed, so the ones it applied cannot be told apart from newer ones; left untouched", stuck.queuePath, stuck.consumed)
	}
	return append(kept, ops[stuck.consumed:]...), nil
}

// writePendingControlOverridesFile replaces the queue file with ops. The caller
// holds the queue's cross-process lock; the write is temp-file-and-rename so a
// reader never sees a half-written queue.
func writePendingControlOverridesFile(queuePath string, ops []pendingControlOp) error {
	if ops == nil {
		ops = []pendingControlOp{}
	}
	encoded, err := json.MarshalIndent(ops, "", "  ")
	if err != nil {
		return err
	}
	tmp := queuePath + ".retry.tmp"
	if err := os.WriteFile(tmp, append(encoded, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, queuePath); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// controlLiveEffectHook is nil in production. Tests set it to record the live
// effects a merge hands back: it is called once per applied op, in plan order,
// before that op's live part runs.
var controlLiveEffectHook func(op mergedControlOverride)

// applyMergedControlOverrideEffects gives each op the merge just applied the
// same live part the socket's set or clear runs after it persists: the live
// side effect for a set, the runtime default for a cleared live key, and the
// extender carrier restart a carrier-key change asks for. It is the miner's
// answer to the v33 applyPersistedRuntimeTuning replay: the startup merge is
// followed by that replay, but the re-read at listen time has nothing after
// it, so a queued live setting would otherwise wait for the next restart. The
// merge holds txMu for its whole body, so this runs after it returns: a
// carrier restart drains roles and must not happen under that lock.
func applyMergedControlOverrideEffects(ops []mergedControlOverride) {
	restartCarrier := false
	for _, op := range ops {
		if controlLiveEffectHook != nil {
			controlLiveEffectHook(op)
		}
		var err error
		if op.Op == "clear" {
			// The socket only reapplies a default for a live key; a clear of
			// a restart-only key means "back to what startup reads", which the
			// next start does.
			if controlLiveEffectKeys[op.Key] {
				err = applyControlLiveDefault(op.Key)
			}
		} else {
			// The socket calls this for every set: it is where the live keys
			// act and where a restart-only or no-effect key says so in one
			// line, so the queued path reports the same thing.
			err = applyControlLiveSideEffect(op.Key, op.Value)
		}
		if err != nil {
			// Persisted and in memory, so the next restart still applies it;
			// say so rather than failing a command nobody is waiting on.
			tlog("⚠️ [control] queued %s %s: live apply failed, takes effect on restart: %s\n", op.Op, op.Key, err)
		}
		if op.RestartCarrier {
			restartCarrier = true
		}
	}
	if !restartCarrier {
		return
	}
	if err := restartExtenderRoleCarriers(); err != nil {
		tlog("⚠️ [control] carrier live apply failed: %s\n", err)
	}
}

// restartExtenderRoleCarriers replaces the running extender role after a queued
// op changed a carrier key. A var so the listen-time apply can be proven to
// ask for it, and only when the key's on/off actually moved.
var restartExtenderRoleCarriers = func() error {
	return globalExtenderToggle.RestartCarriers()
}

// pendingOverridesRejectedFile holds the queued ops the merge refused. It sits
// beside pending_overrides.json in the state dir, and is a plain JSON array a
// person can read and edit: op, key, value, the reason the provider refused it,
// and when.
const pendingOverridesRejectedFile = "pending_overrides.rejected.json"

// maxRejectedPendingOverrides bounds the file. A queue that is retried by a
// script could otherwise grow it without limit, and the newest entries are the
// ones an operator needs.
const maxRejectedPendingOverrides = 50

// maxRejectedPendingReasonBytes keeps one long validation error (a value echo)
// from dominating a hand-read file.
const maxRejectedPendingReasonBytes = 200

// truncatePendingReasonBytes shortens s to at most max bytes without splitting
// a UTF-8 rune. The reason is the provider's own validation message, which can
// echo the value an operator wrote; a cut inside a multi-byte rune leaves
// invalid UTF-8, which a hand reader sees as mojibake and strict consumers
// reject. Back up to the rune's first byte instead.
func truncatePendingReasonBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	// s[max] is inside the string (max < len(s)), so it is a valid index; a
	// continuation byte there means the rune that starts before it would be
	// split.
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// rejectedPendingOverride is one queued op the merge refused, with the reason
// and the time it was seen. ClaimID and Index identify the op inside the claimed
// file it came from, so a retried batch can be archived idempotently: replaying
// the same claim must not append its refusals twice.
type rejectedPendingOverride struct {
	Op      string `json:"op"`
	Key     string `json:"key"`
	Value   string `json:"value,omitempty"`
	Reason  string `json:"reason"`
	At      string `json:"at"`
	ClaimID string `json:"claim_id,omitempty"`
	Index   int    `json:"index,omitempty"`
}

// recordRejectedPendingOverrides appends the ops this merge refused to
// pending_overrides.rejected.json, keeping the newest
// maxRejectedPendingOverrides entries. The caller already holds the queue lock,
// so no second lock is needed; the write is temp-file-and-rename so a reader
// never sees a half-written file.
//
// A failure is returned, not only logged: the caller still holds the queue and
// has to keep the refused ops there, or the refusal exists nowhere. An archive
// that cannot be read counts as a failure too — overwriting it would lose the
// earlier rejections, so only a missing file is empty history.
func recordRejectedPendingOverrides(queuePath string, rejected []rejectedPendingOverride) error {
	if len(rejected) == 0 {
		return nil
	}
	path := filepath.Join(filepath.Dir(queuePath), pendingOverridesRejectedFile)
	var existing []rejectedPendingOverride
	data, err := os.ReadFile(path)
	switch {
	case err == nil && len(data) > 0:
		if uerr := json.Unmarshal(data, &existing); uerr != nil {
			// Never overwrite a file we cannot read: it may hold entries an
			// operator still needs. Say so and leave it alone.
			tlog("[control] not appending to %s: it is not readable as a list of rejected overrides: %s\n", pendingOverridesRejectedFile, uerr)
			return fmt.Errorf("%s is not readable as a list of rejected overrides: %w", pendingOverridesRejectedFile, uerr)
		}
	case err != nil && !os.IsNotExist(err):
		tlog("[control] not appending to %s: the archive cannot be read: %s\n", pendingOverridesRejectedFile, err)
		return fmt.Errorf("read %s: %w", pendingOverridesRejectedFile, err)
	}
	for _, r := range rejected {
		if r.ClaimID != "" && archivedClaimOpSeen(existing, r.ClaimID, r.Index) {
			// A retry of the same claimed batch (the archive landed, the
			// persist did not) must not append its refusals a second time.
			continue
		}
		if len(r.Reason) > maxRejectedPendingReasonBytes {
			r.Reason = truncatePendingReasonBytes(r.Reason, maxRejectedPendingReasonBytes) + "..."
		}
		existing = append(existing, r)
	}
	if len(existing) > maxRejectedPendingOverrides {
		existing = existing[len(existing)-maxRejectedPendingOverrides:]
	}
	encoded, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		tlog("[control] failed to encode %s: %s\n", pendingOverridesRejectedFile, err)
		return fmt.Errorf("encode %s: %w", pendingOverridesRejectedFile, err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(encoded, '\n'), 0o600); err != nil {
		tlog("[control] failed to write %s: %s\n", pendingOverridesRejectedFile, err)
		return fmt.Errorf("write %s: %w", pendingOverridesRejectedFile, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		tlog("[control] failed to replace %s: %s\n", pendingOverridesRejectedFile, err)
		return fmt.Errorf("replace %s: %w", pendingOverridesRejectedFile, err)
	}
	return nil
}

// archivedClaimOpSeen reports whether the archive already holds the refusal for
// this op of this claimed batch. The pair (claim id, index) is the identity: the
// id is unique to one claimed file and the index pins the op inside it, so a
// retried batch cannot archive the same refusal twice.
func archivedClaimOpSeen(archive []rejectedPendingOverride, claimID string, index int) bool {
	for _, entry := range archive {
		if entry.ClaimID == claimID && entry.Index == index {
			return true
		}
	}
	return false
}

// persist atomically writes the current snapshot to controlStatePath() in v2
// envelope format: temp file in the same directory, fsync, rename, then
// fsync the parent directory. No flock is needed: the provider is the only
// process that ever writes this file.
func (s *controlState) persist() error {
	path, err := controlStatePath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	envelope := s.snapshotV2()
	data, err := json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".provider_state.json.tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename below succeeds

	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	// Best-effort directory fsync - do not fail after a successful rename.
	if parent, err := os.Open(filepath.Dir(path)); err == nil {
		parent.Sync()
		parent.Close()
	}
	return nil
}
