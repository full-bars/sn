package miner

import (
	"context"
	"encoding/json"
	"errors"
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

// supersededKeyOp records that a socket mutation wrote Key after every claimed
// batch up to sequence Seq, without needing to read or list that batch's ops.
// Any op for Key in a claimed file whose sequence is at or below Seq is dead on
// replay, even when the file could not be read when the mutation ran. This is
// the durable supersession that covers a transient read error and a rename the
// drain misreported as failed; the (seq, id, index) records stay for the exact
// ops a drain did read.
type supersededKeyOp struct {
	Key string `json:"key"`
	Seq uint64 `json:"seq"`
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
	// SupersededKeys records a key written after every claim up to Seq. It
	// needs no readable claim file, so it covers a read error and a rename the
	// drain could not list when the write landed.
	SupersededKeys []supersededKeyOp `json:"superseded_keys,omitempty"`
}

// controlQueueNotice reports a persistent queue problem. It is tlog in
// production and a var so a test can count the lines.
var controlQueueNotice = tlog

// noticeQueueProblemOnce reports one queue problem per file per process. The
// same malformed or unprovable file is seen by every drain (each socket
// mutation runs one), and a line per mutation would drown the log; the restart
// is the unit an operator cares about.
func (s *controlState) noticeQueueProblemOnce(path, format string, args ...any) {
	s.queueNoticeMu.Lock()
	if s.queueNotices == nil {
		s.queueNotices = map[string]bool{}
	}
	if s.queueNotices[path] {
		s.queueNoticeMu.Unlock()
		return
	}
	s.queueNotices[path] = true
	s.queueNoticeMu.Unlock()
	controlQueueNotice(format, args...)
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
	// supersededKeys holds a key written after every claim up to a sequence.
	// It is the supersession that needs no readable claim file.
	supersededKeys []supersededKeyOp
	// queueNoticeMu guards queueNotices, the queue files already reported to
	// the log in this process.
	queueNoticeMu sync.Mutex
	queueNotices  map[string]bool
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
	handoff   bool // protected by serveGate
	// shutdownFn triggers the same graceful shutdown path as SIGTERM: it is
	// set by the provide run before the socket is opened.
	shutdownFn func()
	// lifetimeCtx is the provider run's context, set by startControlSocket.
	// Commands that start background work derive from it so that work ends
	// with the provider instead of outliving a clean shutdown.
	lifetimeCtx context.Context
}

// replaceAllWithMetaAndClaims swaps the persisted record of this state for a
// freshly loaded one while keeping the same pointer, so concurrent readers of
// globalControlState see the new values and provenance without a data race.
// The passthrough sections ride along: a rollback by hot swap can hand over a
// key this build does not know, and the next save must write its new value
// rather than the spawn-time one.
func (s *controlState) replaceAllWithMetaAndClaims(values map[string]string, meta map[string]configMeta, claims *controlAppliedClaims, superseded []supersededControlOp, supersededKeys []supersededKeyOp, passthroughValues map[string]string, passthroughMeta map[string]configMeta) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values = values
	s.meta = meta
	s.appliedClaims = claims
	s.superseded = superseded
	s.supersededKeys = supersededKeys
	s.passthroughValues = passthroughValues
	s.passthroughMeta = passthroughMeta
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

// controlKeys are the settings the socket accepts. This is the v33 key
// surface, unchanged, so the unmodified urnet-tools client validates and
// sends exactly the keys it sends to a 3.23-fix provider. Every key is
// persisted and reported; controlKeyEffect (control_socket.go) says what a
// write can actually do in this build, and node_name/ip_version in particular
// are persisted but have no consumer here.
var controlKeys = map[string]bool{
	"extender":                    true,
	"identity_self_heal":          true,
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
	"platform_auth":               true,
	"dns_backup":                  true,
	"connection_region":           true,
	"connection_recovery":         true,
	"p2p_source_binding":          true,
	"p2p_forged_source_drop":      true,
	"h3_datagram":                 true,
	"h3_datagram_send":            true,
	"ip_version":                  true,
	"h1_plus":                     true,
	"oom_cap":                     true,
	"mem_shed":                    true,
	"metrics_proxy_series":        true,
	"metrics_cache_seconds":       true,
	"extender_discovery":          true,
	"extender_tcp443":             true,
	"extender_udp443":             true,
	"extender_udp4053":            true,
	"extender_udp53":              true,
	"log_level":                   true,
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
		Superseded:     append([]supersededControlOp(nil), s.superseded...),
		SupersededKeys: append([]supersededKeyOp(nil), s.supersededKeys...)}
}

// snapshotV2WithSet returns a candidate v2 envelope with key set to value
// without mutating the live in-memory state, so callers can persist before
// publishing to concurrent readers.
func (s *controlState) snapshotV2WithSet(key, value string, src Source) (controlStateEnvelope, error) {
	if !controlKeys[key] {
		return controlStateEnvelope{}, fmt.Errorf("unknown control key %q", key)
	}
	if key == "tls_hello" {
		var ok bool
		value, ok = canonicalTlsHelloValue(value)
		if !ok {
			return controlStateEnvelope{}, tlsHelloValueError
		}
	}
	env := s.snapshotV2()
	env.Values[key] = value
	env.Meta[key] = configMeta{Source: src, SetAt: time.Now()}
	return env, nil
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
		"log_level":  os.Getenv("URNETWORK_LOG_LEVEL"),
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
	return loadControlStateFrom(path)
}

func loadControlStateFrom(path string) (*controlState, error) {
	s := newControlState()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if len(data) == 0 || strings.TrimSpace(string(data)) == "null" {
		return nil, fmt.Errorf("provider_state.json: %w: empty state", errControlStateCorrupt)
	}

	// Try the v2 envelope first (detected by the version field).
	var envelope controlStateEnvelope
	if err := json.Unmarshal(data, &envelope); err == nil && envelope.Version > 0 {
		s.appliedClaims = envelope.AppliedClaims
		s.superseded = envelope.Superseded
		s.supersededKeys = envelope.SupersededKeys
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
		return nil, fmt.Errorf("provider_state.json: %w: %w", errControlStateCorrupt, err)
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

// errControlStateCorrupt marks a provider_state.json that was read but cannot
// be parsed.
var errControlStateCorrupt = errors.New("the file is damaged")

// loadStartupControlState is loadControlState for the provide run. A damaged
// file would refuse every start, so it is moved to <name>.corrupt and the run
// starts on defaults. The damaged file is still reported (errControlStateCorrupt)
// so a stored connection_region fails closed instead of reading as off. Every
// other error is returned.
func loadStartupControlState() (*controlState, error) {
	state, err := loadControlState()
	if !errors.Is(err, errControlStateCorrupt) {
		return state, err
	}
	path, pathErr := controlStatePath()
	if pathErr != nil {
		return nil, err
	}
	if renameErr := os.Rename(path, path+".corrupt"); renameErr != nil {
		return nil, errors.Join(err, renameErr)
	}
	importantLogf("[control] WARNING: %v. Settings changed with `set` are back to their defaults. The damaged file is kept as %s\n", err, path+".corrupt")
	return newControlState(), err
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
	// Stopped is set when the plan could not be completed (an unreadable or
	// unprovable claim, a malformed fresh queue) or the drain gave up on a
	// batch. A mutation records a key-and-sequence supersession so an op the
	// stop hid cannot replay.
	Stopped bool
}

// recordUnapplied keeps every op of a batch the drain could not commit, and
// marks the drain as stopped there. The batch can hold no ops while newer claims
// behind it were never looked at, so the op count cannot say that.
func (d *controlDrain) recordUnapplied(claim *controlClaimFile, ops []pendingControlOp) {
	d.Stopped = true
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
	s.pruneSupersededKeys(dir)

	var drain controlDrain
	plan := planControlOverlay(dir, s.claimReceipts())
	for _, name := range plan.Invalid {
		// A name in the claim namespace that does not parse is not a batch
		// this provider wrote: report it once and plan around it rather than
		// letting a hand-made or truncated name stop the queue.
		s.noticeQueueProblemOnce(filepath.Join(dir, name),
			"[control] ignoring %s in %s: its name is not a claimed queue file, and it holds no batch this provider can apply\n",
			name, dir)
	}
	for _, skipped := range plan.Skipped {
		// Provably malformed, so it can never apply; it stays for inspection
		// and is reported once per process rather than once per drain.
		s.noticeQueueProblemOnce(skipped.Path,
			"[control] %s, leaving %s in place; it is not a batch this provider can apply\n",
			skipped.Err, filepath.Base(skipped.Path))
	}
	if plan.StopErr != nil {
		// Unprovable: it may hold a value, so nothing newer is applied over it.
		// It never blocks a socket mutation or the provider, only the queue.
		// Everything the plan found before the stop is older and still in
		// order, so it is applied below: a stop at the fresh queue cannot
		// reorder an older claimed batch, and the seed folds those batches too,
		// so the read-only path and the merge agree.
		s.noticeQueueProblemOnce(plan.StopPath,
			"[control] %s, leaving %s in place for inspection\n",
			plan.StopErr, filepath.Base(plan.StopPath))
		drain.Stopped = true
	}
	// The old merge queued an op between its read and its delete; the plan is
	// that read, so the hook fires here, before anything is claimed.
	if pendingOverridesAfterReadHook != nil && planHasFreshQueue(plan) {
		pendingOverridesAfterReadHook()
	}
	// A permanent archive failure used to cost one attempt and one log line per
	// kept file on every drain. Probe the archive once under the queue lock:
	// when it cannot be used, every refused batch is still committed and kept,
	// and one notice says why, however many files there are.
	archiveErr := checkRejectedOverridesArchive(dir)
	if archiveErr != nil {
		s.noticeQueueProblemOnce(filepath.Join(dir, pendingOverridesRejectedFile),
			"[control] keeping the claimed override files whose refusals are not archived yet: %s\n", archiveErr)
	}
	for _, batch := range plan.Batches {
		if batch.Claim == nil {
			claim, err := claimControlQueue(path, s.claimReceipts(), s.supersededSnapshot().keys)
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
			applied, ok := s.finalizeControlClaim(claim, batch.Ops, &archiveErr)
			drain.Effects = append(drain.Effects, applied...)
			if !ok {
				drain.recordUnapplied(claim, batch.Ops)
				return drain
			}
			continue
		}
		if batch.Landed {
			if batch.ReadErr != nil {
				// The receipt proves the values landed, but the file cannot be
				// read, so its refusals cannot be archived. Keep it and go on.
				s.noticeQueueProblemOnce(batch.Claim.Path,
					"[control] keeping the claimed queue file %s: it is already applied but cannot be read to archive its refusals: %s\n",
					batch.Claim.Path, batch.ReadErr)
				continue
			}
			// A landed file kept because its refusals were not archived is
			// removed only once they are. Its receipt proves the values landed,
			// so no op is applied again here.
			ops, err := readControlClaimOps(batch.Claim.Path)
			if err != nil {
				s.noticeQueueProblemOnce(batch.Claim.Path,
					"[control] keeping the claimed queue file %s: it is already applied but cannot be read to archive its refusals: %s\n",
					batch.Claim.Path, err)
				continue
			}
			if refusals := pendingClaimRefusals(batch.Claim, ops); len(refusals) > 0 {
				if archiveErr != nil {
					// The drain's one notice already names the archive; an
					// attempt per kept file cannot succeed and only grows the
					// log with the number of files.
					continue
				}
				if err := recordRejectedPendingOverrides(batch.Claim.Path, refusals); err != nil {
					archiveErr = err
					s.noticeQueueProblemOnce(batch.Claim.Path+"#refusals",
						"[control] keeping the claimed queue file %s: its refusals are not archived yet: %s\n",
						batch.Claim.Path, err)
					continue
				}
			}
			if err := s.dropClaimedFile(*batch.Claim); err != nil {
				tlog("[control] could not remove the claimed queue file %s whose receipt is already persisted: %s\n", batch.Claim.Path, err)
				continue
			}
			tlog("[control] removed the claimed queue file %s, already applied\n", batch.Claim.Path)
			continue
		}
		applied, ok := s.finalizeControlClaim(batch.Claim, batch.Ops, &archiveErr)
		drain.Effects = append(drain.Effects, applied...)
		if !ok {
			drain.recordUnapplied(batch.Claim, batch.Ops)
			return drain
		}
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
	// freshQueueChanged is set when the drain rewrote the fresh queue file to
	// drop the ops for the mutation's keys. freshQueueBackup and
	// freshQueueExisted keep the bytes so a failed persist can put them back.
	freshQueueChanged bool
	freshQueueExisted bool
	freshQueueBackup  []byte
	// SeqBound is the highest claim sequence that exists or could exist when
	// the drain ran. NeedsSupersession is set when a surviving claim could
	// still replay an op this mutation writes, including one the drain could
	// not read.
	SeqBound          uint64
	NeedsSupersession bool
	release           func()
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
	// The claim namespace is the proof that nothing older can replay over this
	// mutation. List it under the queue lock, before the drain writes anything:
	// a directory this process cannot list means the mutation cannot prove that
	// no older unapplied claim survives, so it must be refused rather than
	// acknowledged with no record at all. Only this process changes the
	// namespace while it holds the lock, so this listing still covers every
	// claim the drain leaves behind; a batch the drain itself claims and cannot
	// commit is recorded exactly in Unapplied.
	seqBound, hasClaim, err := s.claimSeqBound(dir)
	if err != nil {
		release()
		return nil, fmt.Errorf("the control queue %s in state directory %s cannot settle this change: the claimed override files cannot be listed, so nothing older can be proven gone: %w", path, dir, err)
	}
	drain := s.drainControlQueue(path)
	// Keep the bytes the rewrite is about to remove: if this mutation's own
	// persist fails, the queued value it superseded must come back. A mutation
	// nobody acknowledged must not take a queued value with it.
	//
	// From here on, older claimed batches may already have committed: their
	// values and receipts are durable and no later drain replays them. A
	// refusal therefore hands back the effects with the queue lock still held,
	// and the caller runs them through refuse().
	refused := &controlMutationDrain{Effects: drain.Effects, release: release}
	backup, existed, err := readControlQueueFile(path)
	if err != nil {
		return refused, fmt.Errorf("the control queue %s in state directory %s cannot be read safely: %w", path, dir, err)
	}
	changed, err := supersedeFreshQueueOps(path, keys)
	if err != nil {
		return refused, fmt.Errorf("the control queue %s in state directory %s holds overrides this process could not settle or rewrite: %w", path, dir, err)
	}
	if changed {
		tlog("[control] dropped the queued override(s) for the key(s) this change writes from %s: the socket value is newer\n", filepath.Base(path))
	}
	return &controlMutationDrain{
		QueuePath:         path,
		Dir:               dir,
		Effects:           drain.Effects,
		Unapplied:         drain.Unapplied,
		FreshClaimFailed:  drain.FreshClaimFailed,
		freshQueueChanged: changed,
		freshQueueExisted: existed,
		freshQueueBackup:  backup,
		SeqBound:          seqBound,
		NeedsSupersession: hasClaim && (len(drain.Unapplied) > 0 || drain.Stopped),
		release:           release,
	}, nil
}

// controlQueueBackupRead is a variable so a test can fail this one read, which
// sits between two other reads of the same file.
var controlQueueBackupRead = readRegularControlFile

// readControlQueueFile returns the fresh queue file's bytes, the restore point
// a mutation whose own persist fails needs. Only a missing file means there is
// no queue: any other read error is returned, because a restore that believed
// there had been no queue would delete it.
func readControlQueueFile(path string) ([]byte, bool, error) {
	data, err := controlQueueBackupRead(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// restoreFreshQueue puts the fresh queue file back the way the drain found it.
// The drain removed the queued ops for the mutation's keys before the mutation
// persisted; if that persist fails the mutation never happened, so the queued
// value must not be lost. The caller still holds the queue lock.
//
// A restore that fails must not drop the value. The backup is written and
// fsynced to a temp file first. If only the final rename fails, the temp file
// is kept under a named file next to the queue, logged, and the error names it
// so the operator can move it back. If the backup cannot be written at all, the
// error says which keys the queue lost. Callers put the error in their reply.
func (d *controlMutationDrain) restoreFreshQueue() error {
	if !d.freshQueueChanged {
		return nil
	}
	base := filepath.Base(d.QueuePath)
	if !d.freshQueueExisted {
		if err := os.Remove(d.QueuePath); err != nil && !os.IsNotExist(err) {
			tlog("[control] could not clear %s after a failed change: %s\n", base, err)
			return fmt.Errorf("could not clear %s after the failed change: %w", base, err)
		}
		return nil
	}
	tmp := d.QueuePath + ".restore.tmp"
	if err := writeSyncedFile(tmp, d.freshQueueBackup, 0o600); err != nil {
		keys := queuedKeysOf(d.freshQueueBackup)
		tlog("[control] could not restore the queued overrides in %s after a failed change, and no copy could be kept (keys: %s): %s\n", base, keys, err)
		return fmt.Errorf("could not restore the queued overrides in %s (keys: %s) and could not keep a copy: %w", base, keys, err)
	}
	if err := renameSynced(tmp, d.QueuePath); err != nil {
		kept := d.QueuePath + ".restore.kept"
		if kerr := atomicFileRename(tmp, kept); kerr != nil {
			kept = tmp
		}
		tlog("[control] could not restore the queued overrides in %s after a failed change: %s. The original queue is kept in %s\n", base, err, filepath.Base(kept))
		return fmt.Errorf("could not restore the queued overrides in %s: %w. The original queue is kept in %s", base, err, filepath.Base(kept))
	}
	return nil
}

// queuedKeysOf lists the keys of the ops in a queue file's bytes, for a log or
// an error. Values are left out because they can be secrets.
func queuedKeysOf(data []byte) string {
	var ops []pendingControlOp
	if json.Unmarshal(data, &ops) != nil {
		return "unreadable"
	}
	seen := map[string]bool{}
	var keys []string
	for _, op := range ops {
		if !seen[op.Key] {
			seen[op.Key] = true
			keys = append(keys, op.Key)
		}
	}
	return strings.Join(keys, ", ")
}

// supersedeFreshQueueOps removes the queued ops for keys from the queue file.
// The caller holds the queue lock. A missing or malformed file is left alone:
// neither can be applied at a later start (a malformed queue never parses), so
// neither can replay over the mutation. It reports whether the file changed.
func supersedeFreshQueueOps(path string, keys map[string]bool) (bool, error) {
	if len(keys) == 0 {
		return false, nil
	}
	data, err := readRegularControlFile(path)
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
		// An invalid op can never apply, so it cannot replay over the socket
		// value. Keep it: the next drain refuses and archives it, and the
		// operator sees why the value they queued never landed.
		if keys[op.Key] && validateQueuedControlOp(op) == nil {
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
	if d.NeedsSupersession {
		recorded += s.supersedeKeysBySeq(map[string]bool{key: true}, d.SeqBound)
	}
	if recorded > 0 {
		tlog("[control] %s supersedes %d unapplied queued override(s) for the same key\n", key, recorded)
	}
	return recorded
}

// refuse ends a drain whose mutation is being refused. The live effects of the
// batches the drain committed run first, under the queue lock, so no later
// change of the same key can apply before them. The carrier restart waits for
// the lock to go, as on the success path. It accepts a nil drain: a refusal
// that happened before anything was drained has nothing to run.
func (d *controlMutationDrain) refuse() {
	if d == nil {
		return
	}
	restart := applyMergedControlOverrideEffectsDeferringRestart(d.Effects)
	d.finish()
	if restart {
		if err := restartExtenderRoleCarriers(); err != nil {
			tlog("⚠️ [control] carrier live apply failed: %s\n", err)
		}
	}
}

// finish releases the queue lock once the mutation's value is durable. It is
// idempotent, so a caller releases the lock as soon as its persist lands and
// leaves the deferred call to cover the refusal and rollback paths.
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
// memory, its claimed file stays on disk and the caller must not apply a newer
// batch. A socket mutation that lands afterwards supersedes the ops for the keys
// it writes, so nothing replays over it.
func (s *controlState) finalizeControlClaim(claim *controlClaimFile, ops []pendingControlOp, archiveErr *error) ([]mergedControlOverride, bool) {
	s.txMu.Lock()
	defer s.txMu.Unlock()
	before := s.snapshotValues()
	// Name each key that lands, not just the count: an operator who ran
	// `urnet-tools set` while the provider was stopped needs to see THEIR
	// setting registered on the next start.
	appliedOps, appliedDesc, rejected := applyPendingControlOps(s, ops, claim)
	if err := runControlClaimStageHook(controlClaimAfterApply, claim); err != nil {
		tlog("[control] stopped after applying the claimed queue file %s; nothing was persisted: %s\n", claim.Path, err)
		return nil, false
	}
	// A refused op exists nowhere else once the claimed file is removed, so
	// the archive has to land before the receipt does. Recorded against the
	// claim's id and position, so a retry of this same batch cannot duplicate
	// an entry it already wrote.
	archiveFailed := false
	if len(rejected) > 0 {
		if *archiveErr != nil {
			// The drain probed the archive once and it cannot be used, so
			// this batch is committed and kept without a second attempt and
			// without a second line: every kept file shares the one notice.
			archiveFailed = true
		} else if err := recordRejectedPendingOverrides(claim.Path, rejected); err != nil {
			// The archive is the operator's record of a refusal, never a reason
			// to hold back a value a command queued. A permanently unwritable
			// or malformed archive (a directory at its path, an unparseable
			// file) used to leave the batch in memory and block the queue for
			// good, so every later CLI value was dropped. Commit the batch with
			// its receipt and keep the claimed file: a later drain retries the
			// archive and removes it once the refusal lands.
			archiveFailed = true
			// The failure is the archive's, so the rest of this drain skips it.
			*archiveErr = err
			tlog("[control] could not archive the refused overrides from %s (%s); committing the batch and keeping the claimed file until the refusals are archived\n",
				filepath.Base(claim.Path), err)
		}
	}
	if err := runControlClaimStageHook(controlClaimAfterArchive, claim); err != nil {
		tlog("[control] stopped after archiving the refusals of %s; the batch is not committed and its values are left in memory: %s\n", claim.Path, err)
		return nil, false
	}
	s.recordClaimReceipt(claim.Seq, claim.ID)
	if err := s.persist(); err != nil {
		// Never leave values or a receipt in memory that a later persist
		// could write without the other half of the pair.
		s.restoreValues(before)
		tlog("[control] applied %d queued override(s) in memory but failed to persist, rolled the values back and left the claimed queue file %s in place to retry next start: %s\n", len(appliedOps), claim.Path, err)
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
	if archiveFailed {
		// The receipt is durable, so nothing can replay; the file stays as the
		// record of the refusals a later drain archives and then removes.
		tlog("[control] applied queued overrides but kept the claimed queue file %s: its refusals are not archived yet, and its receipt stops a replay\n", claim.Path)
		return appliedOps, true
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
		//
		// The socket path validates before it persists; the queue has to hold
		// to the same grammar. The client's check is looser for h3 ("auto",
		// empty) and absent for keys like node_name, and a value that only the
		// queue accepted would be reported by get as set while its reader
		// quietly fell back to the default.
		applyErr := validateQueuedControlOp(op)
		if applyErr == nil && claim != nil && state.opSuperseded(*claim, i, op) {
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

// validateQueuedControlOp is the queue's validation, the same grammar the
// socket enforces before it persists. Shared with the refusal builder so a
// claimed file kept for an unarchived refusal can recompute that refusal on a
// later drain without re-applying the batch.
func validateQueuedControlOp(op pendingControlOp) error {
	switch op.Op {
	case "set":
		if len(op.Value) > maxControlSetValue {
			return fmt.Errorf("value too large (max %d bytes)", maxControlSetValue)
		}
		if !controlKeys[op.Key] {
			return fmt.Errorf("unknown control key %q", op.Key)
		}
		return validateControlValue(op.Key, op.Value)
	case "clear":
		if !controlKeys[op.Key] {
			return fmt.Errorf("unknown control key %q", op.Key)
		}
		return nil
	default:
		return fmt.Errorf("unknown op %q", op.Op)
	}
}

// pendingClaimRefusals builds the archive entries for one claimed batch's
// invalid ops. It is what a claimed file kept because its archive write failed
// retries on later drains: the refusal is recomputed from the file and archived
// idempotently by (claim id, index), so nothing is applied or duplicated.
func pendingClaimRefusals(claim *controlClaimFile, ops []pendingControlOp) []rejectedPendingOverride {
	if claim == nil {
		return nil
	}
	var rejected []rejectedPendingOverride
	for i, op := range ops {
		err := validateQueuedControlOp(op)
		if err == nil {
			continue
		}
		rejected = append(rejected, rejectedPendingOverride{
			Op:      op.Op,
			Key:     op.Key,
			Value:   op.Value,
			Reason:  err.Error(),
			At:      time.Now().UTC().Format(time.RFC3339),
			ClaimID: claim.ID,
			Index:   i,
		})
	}
	return rejected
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
	if applyMergedControlOverrideEffectsDeferringRestart(ops) {
		if err := restartExtenderRoleCarriers(); err != nil {
			tlog("⚠️ [control] carrier live apply failed: %s\n", err)
		}
	}
}

// applyMergedControlOverrideEffectsDeferringRestart runs the per-op live
// effects and reports whether the drained ops need an extender carrier restart,
// without running it. A socket mutation runs the restart itself once the queue
// lock and txMu are released, because a role restart binds sockets and can take
// seconds. The restart reads the final state, so running it after the
// mutation's own persist is correct.
func applyMergedControlOverrideEffectsDeferringRestart(ops []mergedControlOverride) bool {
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
	return restartCarrier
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

// maxRejectedPendingKeyBytes and maxRejectedPendingOpBytes bound the other two
// strings a queue file controls. Every real key and op is far shorter. A value
// is kept up to maxControlSetValue, the most the socket would accept. The
// timestamp and claim id are read back from the archive on every rewrite; the
// ones the provider writes are 20 and 32 bytes. Together these keep a full
// archive, even with every byte escaped to six, well inside the 4 MiB
// urnet-tools reads.
const (
	maxRejectedPendingKeyBytes     = 256
	maxRejectedPendingOpBytes      = 32
	maxRejectedPendingAtBytes      = 64
	maxRejectedPendingClaimIDBytes = 64
)

// boundRejectedPendingOverride cuts the strings of one archive entry to their
// limits. Applying it twice changes nothing.
func boundRejectedPendingOverride(r rejectedPendingOverride) rejectedPendingOverride {
	cut := func(s string, max int) string {
		const mark = "..."
		if len(s) <= max+len(mark) {
			return s
		}
		return truncatePendingReasonBytes(s, max) + mark
	}
	r.Op = cut(r.Op, maxRejectedPendingOpBytes)
	r.Key = cut(r.Key, maxRejectedPendingKeyBytes)
	r.Value = cut(r.Value, maxControlSetValue)
	r.Reason = cut(r.Reason, maxRejectedPendingReasonBytes)
	r.At = cut(r.At, maxRejectedPendingAtBytes)
	r.ClaimID = cut(r.ClaimID, maxRejectedPendingClaimIDBytes)
	return r
}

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

// checkRejectedOverridesArchive reports whether the refusal archive can be read
// as a list of rejected overrides. recordRejectedPendingOverrides makes the same
// check before appending; the drain probes it once so a permanently broken
// archive costs one attempt and one line per drain, not one per kept file.
func checkRejectedOverridesArchive(dir string) error {
	data, err := readRegularControlFile(filepath.Join(dir, pendingOverridesRejectedFile))
	switch {
	case err == nil && len(data) > 0:
		var existing []rejectedPendingOverride
		if uerr := json.Unmarshal(data, &existing); uerr != nil {
			return fmt.Errorf("%s is not readable as a list of rejected overrides: %w", pendingOverridesRejectedFile, uerr)
		}
	case err != nil && !os.IsNotExist(err):
		return fmt.Errorf("read %s: %w", pendingOverridesRejectedFile, err)
	}
	return nil
}

// recordRejectedPendingOverrides appends the ops this merge refused to
// pending_overrides.rejected.json, keeping the newest
// maxRejectedPendingOverrides entries. The caller already holds the queue lock,
// so no second lock is needed; the write is temp file, fsync, rename and
// directory fsync, so a reader never sees a half-written file. The directory
// fsync is best effort: its failure is not reported, so a power loss right
// after can still lose the new entry.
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
	// Only the newest entries survive the trim below, so older ones of this
	// batch are never written. A retry then finds every entry it would write
	// already archived, and the identity scan stays bounded however large the
	// batch is.
	if len(rejected) > maxRejectedPendingOverrides {
		rejected = rejected[len(rejected)-maxRejectedPendingOverrides:]
	}
	var existing []rejectedPendingOverride
	data, err := readRegularControlFile(path)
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
		existing = append(existing, r)
	}
	if len(existing) > maxRejectedPendingOverrides {
		existing = existing[len(existing)-maxRejectedPendingOverrides:]
	}
	// Every retained entry is bounded, including ones an earlier build wrote.
	for i := range existing {
		existing[i] = boundRejectedPendingOverride(existing[i])
	}
	encoded, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		tlog("[control] failed to encode %s: %s\n", pendingOverridesRejectedFile, err)
		return fmt.Errorf("encode %s: %w", pendingOverridesRejectedFile, err)
	}
	tmp := path + ".tmp"
	// The file and its directory entry are fsynced: the caller removes the
	// refused ops from the queue once this returns, so the archive must be on
	// disk before it does.
	if err := writeSyncedFile(tmp, append(encoded, '\n'), 0o600); err != nil {
		tlog("[control] failed to write %s: %s\n", pendingOverridesRejectedFile, err)
		return fmt.Errorf("write %s: %w", pendingOverridesRejectedFile, err)
	}
	if err := renameSynced(tmp, path); err != nil {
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

// persistControlStateEnvelopeFn is a seam so tests can observe or fail the
// atomic write without touching the filesystem.
var persistControlStateEnvelopeFn = persistControlStateEnvelope

// persist atomically writes the current snapshot to controlStatePath() in v2
// envelope format: temp file in the same directory, fsync, rename, then
// fsync the parent directory. No flock is needed: the provider is the only
// process that ever writes this file.
func (s *controlState) persist() error {
	return persistControlStateEnvelopeFn(s.snapshotV2())
}

func persistControlStateEnvelope(envelope controlStateEnvelope) error {
	path, err := controlStatePath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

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

// mergePendingOverridesAtStartup is the startup path's merge. It runs no live
// effects in general: the replays that follow it (applyStartupMemoryTuning for
// gomemlimit and gogc, the tls_hello apply, replayDnsBackupAtStartup,
// replayH3ModeAtStartup, replaySmartDialerAtStartup and
// replayP2PSourcePolicyAtStartup) and the later
// readers of the state all see the final stored values.
//
// The one effect a final value cannot reproduce is the reset an oom_cap off
// performs: it forgets the standing automatic cap, so a queued off followed by
// on or a clear has to run it here, in queue order, before the start decision
// reads the cap.
func mergePendingOverridesAtStartup(state *controlState) {
	for _, op := range mergePendingControlOverrides(state) {
		if op.Op == "set" && op.Key == "oom_cap" && oomCapModeWithValue(op.Value) == oomCapOff {
			for _, line := range oomCapResetOnOff(time.Now()) {
				importantLogf("%s\n", line)
			}
		}
	}
}

// prepareStartupOverrides is the startup settings path: it takes the doubt
// before the merge consumes the queue, merges, and settles what the merge could
// not clear. A hot swap candidate takes nothing at spawn: the parent still
// writes the state during preflight, and the candidate reads it as shared
// until its control socket binds on takeover.
func prepareStartupOverrides(state *controlState, loadErr error, candidate bool) {
	if candidate {
		return
	}
	doubt := readConnectionDoubt(state, loadErr)
	mergePendingOverridesAtStartup(state)
	doubt.settle(state)
}
