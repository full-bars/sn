package miner

// lifetime_clients.go tracks distinct source client IDs observed while serving
// traffic and persists them in provider_state.db (bbolt).
//
// Storage layout inside provider_state.db:
//   - bucket "state", key "lifetime_clients_meta": JSON metadata carrying
//     schema version, tracking start timestamp (Since), monotonic ResetEpoch,
//     and a bounded set of already-replayed hotswap handoff delta IDs.
//   - bucket "lifetime_clients": raw 32-byte SHA-256(lowercase(source_id)) ->
//     8-byte big-endian int64 unix last-seen timestamp. Raw client IDs are
//     never written to disk, and flushes only write dirty keys (O(dirty) puts)
//     rather than rewriting the whole client set.
//
// During a hotswap drain after provider_state.db is released to the successor
// (errProviderStoreReleased), the draining parent publishes ephemeral
// idempotent handoff delta files (lifetime-clients-delta-<id>.json) which the
// bbolt owner replays transactionally and deletes.

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/sdk"
	"go.etcd.io/bbolt"
)

const (
	clientTrackerShards        = 256
	clientKeyCacheMaxPerShd    = 64
	clientIdentityFlushEvery   = 10 * time.Second
	clientIdentityClockSkewSec = 60
	zeroClientIDString         = "00000000-0000-0000-0000-000000000000"
)

// clientIdentityStampAhead reports whether storedUnix is far enough ahead of
// atUnix to be residue from a backward clock step rather than a later sighting.
func clientIdentityStampAhead(storedUnix, atUnix int64) bool {
	return storedUnix-atUnix > clientIdentityClockSkewSec
}

// resetCutoffRejectsObservation reports whether an observation at at predates
// the last reset and must not be counted. The boundary is a wall-clock instant,
// so a backward clock correction can leave it in the future: when this
// process's own clock has been corrected below the boundary, an observation
// stamped by that clock is new rather than pre-reset residue. Only a timestamp
// the corrected clock cannot vouch for (outside the skew window around it) is
// still rejected. Journal replay keeps its own persisted boundary, so a
// pre-reset entry still cannot return through that path.
func resetCutoffRejectsObservation(since, at, now time.Time) bool {
	if since.IsZero() || !at.Before(since) {
		return false
	}
	if !now.Before(since) {
		return true
	}
	skew := time.Duration(clientIdentityClockSkewSec) * time.Second
	return at.Before(now.Add(-skew)) || at.After(now.Add(skew))
}

// journalClientObservationRejects reports whether a journaled observation must
// be dropped at replay. A journal carries the reset generation that admitted its
// entries, and the live path can admit a timestamp below the boundary after a
// backward clock correction. So a current-generation journal is kept as it was
// counted, whatever the clock reads at replay; an older generation's entries
// are pre-reset residue and never return. A journal written before the field
// existed decodes as generation zero and stays subject to the boundary.
func journalClientObservationRejects(meta lifetimeClientsMeta, journalEpoch uint64, tsUnix int64) bool {
	if meta.ResetEpoch == 0 || meta.Since.IsZero() || tsUnix >= meta.Since.Unix() {
		return false
	}
	return journalEpoch != meta.ResetEpoch
}

type lifetimeClientsMeta struct {
	Version    int                `json:"version"`
	Since      time.Time          `json:"since"`
	ResetEpoch uint64             `json:"reset_epoch,omitempty"`
	Applied    lifetimeAppliedMap `json:"applied,omitempty"`
}

type lifetimeClientsJournal struct {
	Version     int              `json:"version"`
	ID          string           `json:"id"`
	ClientEpoch uint64           `json:"client_epoch,omitempty"`
	Clients     map[string]int64 `json:"clients"`
}

type cachedClientKey struct {
	digest   [32]byte
	lastUnix int64
}

type clientIdentityShard struct {
	keysMu sync.Mutex
	keys   map[string]cachedClientKey

	mu     sync.Mutex
	seen   map[[32]byte]int64
	recent map[[32]byte]int64
	dirty  map[[32]byte]int64
	// recentFloor is the highest day cutoff this shard has evicted at. A
	// snapshot asking for a window that starts before it is a clock that ran
	// ahead and came back, so `recent` no longer holds what that window needs.
	recentFloor int64
}

type clientIdentitySnapshotCache struct {
	gen  uint64
	sec  int64
	snap snapshotUniqueClients
}

type clientIdentityTracker struct {
	shards [clientTrackerShards]clientIdentityShard

	gen       atomic.Uint64
	published atomic.Pointer[clientIdentitySnapshotCache]

	// resetMu coordinates Observe and Snapshot (RLock) against Reset (Lock)
	// so throttle keys, digests and reset metadata flip atomically.
	resetMu sync.RWMutex

	metaMu     sync.RWMutex
	since      time.Time
	resetEpoch uint64

	flushMu        sync.Mutex
	dir            string
	useProcessDir  bool
	flushEvery     time.Duration
	lastFlush      time.Time
	initialized    bool
	replayDone     bool
	metaPersisted  bool
	cleanupPending bool
	pendingFile    *lifetimeClientsJournal

	// Injectable hooks for deterministic and concurrent hotswap testing.
	openStore func() (*providerStore, error)
	now       func() time.Time

	warnMu           sync.Mutex
	warnedCorrupt    bool
	warnedCorruptRow bool
	warnedStoreErr   bool
}

func newProcessClientIdentityTracker() *clientIdentityTracker {
	return &clientIdentityTracker{
		useProcessDir: true,
		flushEvery:    clientIdentityFlushEvery,
		openStore:     openProviderStoreForProcess,
		now:           time.Now,
	}
}

// newClientIdentityTracker creates a unique-client tracker bound to dir
// (empty dir runs in memory only).
func newClientIdentityTracker(dir string) *clientIdentityTracker {
	return &clientIdentityTracker{
		dir:        dir,
		flushEvery: clientIdentityFlushEvery,
		openStore:  openProviderStoreForProcess,
		now:        time.Now,
	}
}

// uniqueClients is the process-wide distinct source client tracker.
var uniqueClients = newProcessClientIdentityTracker()

func (c *clientIdentityTracker) effectiveDir() string {
	if c.useProcessDir {
		dir, err := providerStateDir()
		if err != nil {
			return ""
		}
		return dir
	}
	return c.dir
}

func (c *clientIdentityTracker) clockNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *clientIdentityTracker) openStoreHandle() (*providerStore, error) {
	if c.openStore != nil {
		return c.openStore()
	}
	return openProviderStoreForProcess()
}

func (c *clientIdentityTracker) warnCorruptMetaOnce(err error) {
	c.warnMu.Lock()
	defer c.warnMu.Unlock()
	if c.warnedCorrupt {
		return
	}
	c.warnedCorrupt = true
	tlog("⚠️ [lifetime] corrupt unique-client metadata in %s; degrading to zero: %v\n", providerStoreFileName, err)
}

func (c *clientIdentityTracker) warnCorruptEntryOnce(count int) {
	c.warnMu.Lock()
	defer c.warnMu.Unlock()
	if c.warnedCorruptRow {
		return
	}
	c.warnedCorruptRow = true
	tlog("⚠️ [lifetime] skipped %d corrupt unique-client entry(ies) in %s\n", count, providerStoreFileName)
}

func (c *clientIdentityTracker) warnStoreErrOnce(err error) {
	c.warnMu.Lock()
	defer c.warnMu.Unlock()
	if c.warnedStoreErr {
		return
	}
	c.warnedStoreErr = true
	tlog("⚠️ [lifetime] unique-client store unavailable; continuing in memory: %v\n", err)
}

func (c *clientIdentityTracker) warnHandoff(format string, args ...any) {
	tlog("⚠️ [lifetime] "+format+"\n", args...)
}

func normalizeClientSourceID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == zeroClientIDString {
		return ""
	}
	return s
}

func keyCacheShardIndex(norm string) uint8 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(norm))
	return uint8(h.Sum32())
}

// Observe records activity from a remote client source ID at the given time.
// Repeat observations for the same ID within the same second are throttled
// ahead of SHA-256 and never dirty the shard.
func (c *clientIdentityTracker) Observe(clientID string, at time.Time) {
	if c == nil {
		return
	}
	norm := normalizeClientSourceID(clientID)
	if norm == "" {
		return
	}

	c.resetMu.RLock()
	defer c.resetMu.RUnlock()

	if at.IsZero() {
		at = c.clockNow()
	}
	c.metaMu.RLock()
	resetEpoch := c.resetEpoch
	since := c.since
	c.metaMu.RUnlock()
	if resetEpoch > 0 && resetCutoffRejectsObservation(since, at, c.clockNow()) {
		return
	}
	atUnix := at.Unix()

	cacheShard := &c.shards[keyCacheShardIndex(norm)]
	cacheShard.keysMu.Lock()
	cached, ok := cacheShard.keys[norm]
	stale := ok && clientIdentityStampAhead(cached.lastUnix, atUnix)
	if ok && !stale && atUnix <= cached.lastUnix {
		cacheShard.keysMu.Unlock()
		return
	}
	var digest [32]byte
	if ok {
		digest = cached.digest
		cached.lastUnix = atUnix
		cacheShard.keys[norm] = cached
	} else {
		digest = sha256.Sum256([]byte(norm))
		if cacheShard.keys == nil {
			cacheShard.keys = make(map[string]cachedClientKey, 16)
		} else if len(cacheShard.keys) >= clientKeyCacheMaxPerShd {
			clear(cacheShard.keys)
		}
		cacheShard.keys[norm] = cachedClientKey{digest: digest, lastUnix: atUnix}
	}
	cacheShard.keysMu.Unlock()

	c.recordDigest(digest, atUnix, true)
}

func (c *clientIdentityTracker) recordDigest(digest [32]byte, atUnix int64, markDirty bool) {
	s := &c.shards[digest[0]]
	s.mu.Lock()
	prev, exists := s.seen[digest]
	stale := exists && clientIdentityStampAhead(prev, atUnix)
	if exists && !stale && prev >= atUnix {
		s.mu.Unlock()
		return
	}
	if s.seen == nil {
		s.seen = make(map[[32]byte]int64, 16)
	}
	s.seen[digest] = atUnix
	if s.recent == nil {
		s.recent = make(map[[32]byte]int64, 16)
	}
	// A stamp below the high-water cutoff is outside the day window already,
	// so it must not enter the map Snapshot counts from.
	// It still replaces any ahead stamp the map holds for this client.
	if atUnix >= s.recentFloor {
		s.recent[digest] = atUnix
	} else {
		delete(s.recent, digest)
	}
	if markDirty {
		if s.dirty == nil {
			s.dirty = make(map[[32]byte]int64, 8)
		}
		if prevDirty, exists := s.dirty[digest]; !exists || atUnix > prevDirty || clientIdentityStampAhead(prevDirty, atUnix) {
			s.dirty[digest] = atUnix
		}
	}
	s.mu.Unlock()
	c.gen.Add(1)
}

// Snapshot returns lifetime distinct source IDs and rolling 1h/24h counts.
func (c *clientIdentityTracker) Snapshot(now time.Time) snapshotUniqueClients {
	if c == nil {
		return snapshotUniqueClients{}
	}
	if now.IsZero() {
		now = c.clockNow()
	}
	nowSec := now.Unix()

	c.resetMu.RLock()
	defer c.resetMu.RUnlock()

	gen := c.gen.Load()
	if cached := c.published.Load(); cached != nil && cached.gen == gen && cached.sec == nowSec {
		return cached.snap
	}

	hourCutoff := now.Add(-time.Hour).Unix()
	dayCutoff := now.Add(-24 * time.Hour).Unix()

	var lifetime, hour, day int
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		lifetime += len(s.seen)
		if dayCutoff >= s.recentFloor {
			for k, ts := range s.recent {
				if ts < dayCutoff {
					delete(s.recent, k)
					continue
				}
				if clientIdentityStampAhead(ts, nowSec) {
					continue
				}
				day++
				if ts >= hourCutoff {
					hour++
				}
			}
			if dayCutoff > s.recentFloor {
				s.recentFloor = dayCutoff
			}
		} else {
			// A forward clock step evicted entries this window still needs, so
			// count from the full last-seen set instead of the evicted map.
			for _, ts := range s.seen {
				if clientIdentityStampAhead(ts, nowSec) {
					continue
				}
				if ts >= dayCutoff {
					day++
				}
				if ts >= hourCutoff {
					hour++
				}
			}
		}
		s.mu.Unlock()
	}

	c.metaMu.RLock()
	since := c.since
	c.metaMu.RUnlock()
	if since.IsZero() {
		since = now.UTC()
	}

	snap := snapshotUniqueClients{
		Lifetime: lifetime,
		Hour:     hour,
		Day:      day,
		Since:    since,
	}
	if c.gen.Load() == gen {
		c.published.Store(&clientIdentitySnapshotCache{
			gen:  gen,
			sec:  nowSec,
			snap: snap,
		})
	}
	return snap
}

func (c *clientIdentityTracker) collectDirty() map[[32]byte]int64 {
	var out map[[32]byte]int64
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		if len(s.dirty) > 0 {
			if out == nil {
				out = make(map[[32]byte]int64, len(s.dirty))
			}
			for k, ts := range s.dirty {
				out[k] = ts
			}
			clear(s.dirty)
		}
		s.mu.Unlock()
	}
	return out
}

func (c *clientIdentityTracker) restoreDirty(deltas map[[32]byte]int64) {
	for digest, ts := range deltas {
		s := &c.shards[digest[0]]
		s.mu.Lock()
		if s.dirty == nil {
			s.dirty = make(map[[32]byte]int64, 8)
		}
		if prev, exists := s.dirty[digest]; !exists || (ts > prev && !clientIdentityStampAhead(ts, prev)) {
			s.dirty[digest] = ts
		}
		s.mu.Unlock()
	}
}

func (c *clientIdentityTracker) hasDirty() bool {
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		n := len(s.dirty)
		s.mu.Unlock()
		if n > 0 {
			return true
		}
	}
	return false
}

// pendingClientCount reports how many client records still wait for
// persistence: dirty entries in the shards plus any entries captured in an
// unpublished handoff journal. Counts only, so it is safe in a log line.
func (c *clientIdentityTracker) pendingClientCount() int {
	if c == nil {
		return 0
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	n := 0
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		n += len(s.dirty)
		s.mu.Unlock()
	}
	if c.pendingFile != nil {
		n += len(c.pendingFile.Clients)
	}
	return n
}

func (c *clientIdentityTracker) mergeLoaded(entries map[[32]byte]int64, now time.Time) {
	if len(entries) == 0 {
		return
	}
	dayCutoff := now.Add(-24 * time.Hour).Unix()
	changed := false
	for digest, ts := range entries {
		s := &c.shards[digest[0]]
		s.mu.Lock()
		if prev, exists := s.seen[digest]; !exists || ts > prev || (clientIdentityStampAhead(prev, now.Unix()) && !clientIdentityStampAhead(ts, now.Unix())) {
			if s.seen == nil {
				s.seen = make(map[[32]byte]int64, 16)
			}
			s.seen[digest] = ts
			if ts >= dayCutoff && ts >= s.recentFloor {
				if s.recent == nil {
					s.recent = make(map[[32]byte]int64, 16)
				}
				s.recent[digest] = ts
			} else {
				// The replacement is outside the day window, so the recent
				// copy of the replaced stamp must go with it: Snapshot skips an
				// ahead stamp only until the clock reaches it, and would then
				// count a client nothing has observed.
				delete(s.recent, digest)
				// Leaving an entry out of recent is an eviction at this
				// cutoff, so a corrected clock must count from seen.
				if ts < dayCutoff && dayCutoff > s.recentFloor {
					s.recentFloor = dayCutoff
				}
			}
			changed = true
		}
		s.mu.Unlock()
	}
	if changed {
		c.gen.Add(1)
	}
}

func (c *clientIdentityTracker) clearAllShards() {
	for i := range c.shards {
		s := &c.shards[i]
		s.keysMu.Lock()
		clear(s.keys)
		s.keysMu.Unlock()
		s.mu.Lock()
		clear(s.seen)
		clear(s.recent)
		clear(s.dirty)
		// Nothing has been evicted yet, so no window is ahead of the maps.
		s.recentFloor = math.MinInt64
		s.mu.Unlock()
	}
	c.gen.Add(1)
	c.published.Store(nil)
}

func (c *clientIdentityTracker) currentEpoch() uint64 {
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	return c.resetEpoch
}

func (c *clientIdentityTracker) setMeta(since time.Time, epoch uint64) {
	c.metaMu.Lock()
	if !since.IsZero() {
		c.since = since.UTC()
	}
	c.resetEpoch = epoch
	c.metaMu.Unlock()
	c.gen.Add(1)
	c.published.Store(nil)
}

func (c *clientIdentityTracker) initialize() {
	if c == nil {
		return
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	if c.effectiveDir() == "" || (c.initialized && c.replayDone) {
		return
	}
	if err := c.writeLocked(); err != nil {
		c.warnStoreErrOnce(err)
	}
}

func (c *clientIdentityTracker) refresh() {
	if c == nil {
		return
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	if c.effectiveDir() == "" {
		return
	}
	if err := c.writeLocked(); err != nil && !errors.Is(err, errProviderStoreReleased) {
		c.warnStoreErrOnce(err)
	}
}

func (c *clientIdentityTracker) prepareHandoff() error {
	if c == nil {
		return nil
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	if c.effectiveDir() == "" {
		return nil
	}
	return c.writeLocked()
}

func (c *clientIdentityTracker) MaybeFlush(now time.Time) bool {
	if c == nil {
		return false
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	if c.effectiveDir() == "" {
		return false
	}
	needsRecovery := !c.initialized || !c.replayDone
	if !c.hasDirty() && c.pendingFile == nil && !needsRecovery && !c.cleanupPending {
		return false
	}
	if !needsRecovery && !c.lastFlush.IsZero() && now.Sub(c.lastFlush) < c.flushEvery {
		return false
	}
	if err := c.writeLocked(); err != nil {
		return false
	}
	c.lastFlush = now
	return true
}

func (c *clientIdentityTracker) FlushErr() error {
	if c == nil {
		return nil
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	if c.effectiveDir() == "" {
		return nil
	}
	if !c.hasDirty() && c.pendingFile == nil && c.initialized && c.replayDone && !c.cleanupPending {
		return nil
	}
	return c.writeLocked()
}

func (c *clientIdentityTracker) Flush() {
	if err := c.FlushErr(); err != nil {
		c.warnStoreErrOnce(err)
	}
}

func (c *clientIdentityTracker) publishPendingClientJournalLocked(dir string) error {
	for c.pendingFile != nil || c.hasDirty() {
		if c.pendingFile == nil {
			dirty := c.collectDirty()
			if len(dirty) == 0 {
				break
			}
			j, jerr := newLifetimeClientsJournal(dirty, c.currentEpoch())
			if jerr != nil {
				c.restoreDirty(dirty)
				return jerr
			}
			c.pendingFile = &j
		}
		if _, perr := publishLifetimeClientsJournal(dir, *c.pendingFile); perr != nil {
			return perr
		}
		c.pendingFile = nil
	}
	return nil
}

func (c *clientIdentityTracker) flushForHandoffFallback() error {
	if c == nil {
		return nil
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	dir := c.effectiveDir()
	if dir == "" || (!c.hasDirty() && c.pendingFile == nil) {
		return nil
	}
	err := c.writeLocked()
	if err == nil {
		return nil
	}
	if !c.initialized {
		return err
	}
	if jerr := c.publishPendingClientJournalLocked(dir); jerr != nil {
		return errors.Join(err, jerr)
	}
	return nil
}

func (c *clientIdentityTracker) loadFromBboltLocked(store *providerStore, now time.Time) error {
	var (
		meta        lifetimeClientsMeta
		hasMeta     bool
		corruptMeta error
		corruptKeys [][]byte
		loaded      map[[32]byte]int64
	)
	err := store.view(func(tx *bbolt.Tx) error {
		if sb := tx.Bucket([]byte(providerStoreBucketState)); sb != nil {
			if raw := sb.Get([]byte(providerStoreKeyLifetimeClientsMeta)); raw != nil {
				if uerr := json.Unmarshal(raw, &meta); uerr != nil {
					corruptMeta = uerr
				} else {
					hasMeta = true
				}
			}
		}
		if corruptMeta != nil {
			return nil
		}
		cb := tx.Bucket([]byte(providerStoreBucketLifetimeClients))
		if cb == nil {
			return nil
		}
		loaded = make(map[[32]byte]int64)
		return cb.ForEach(func(k, v []byte) error {
			if len(k) != 32 || len(v) != 8 {
				corruptKeys = append(corruptKeys, append([]byte(nil), k...))
				return nil
			}
			var digest [32]byte
			copy(digest[:], k)
			ts := int64(binary.BigEndian.Uint64(v))
			loaded[digest] = ts
			return nil
		})
	})
	if err != nil {
		return err
	}

	if corruptMeta != nil {
		c.warnCorruptMetaOnce(corruptMeta)
		fresh := lifetimeClientsMeta{Version: 1, Since: now.UTC()}
		if uerr := store.update(func(tx *bbolt.Tx) error {
			if delErr := tx.DeleteBucket([]byte(providerStoreBucketLifetimeClients)); delErr != nil && !errors.Is(delErr, bbolt.ErrBucketNotFound) {
				return delErr
			}
			if _, berr := tx.CreateBucket([]byte(providerStoreBucketLifetimeClients)); berr != nil {
				return berr
			}
			sb, serr := tx.CreateBucketIfNotExists([]byte(providerStoreBucketState))
			if serr != nil {
				return serr
			}
			raw, merr := json.Marshal(fresh)
			if merr != nil {
				return merr
			}
			return sb.Put([]byte(providerStoreKeyLifetimeClientsMeta), raw)
		}); uerr != nil {
			return uerr
		}
		c.setMeta(fresh.Since, fresh.ResetEpoch)
		c.initialized = true
		c.metaPersisted = true
		return nil
	}

	if len(corruptKeys) > 0 {
		c.warnCorruptEntryOnce(len(corruptKeys))
		_ = store.update(func(tx *bbolt.Tx) error {
			cb := tx.Bucket([]byte(providerStoreBucketLifetimeClients))
			if cb == nil {
				return nil
			}
			for _, k := range corruptKeys {
				_ = cb.Delete(k)
			}
			return nil
		})
	}

	c.resetMu.Lock()
	defer c.resetMu.Unlock()
	if hasMeta {
		if meta.Since.IsZero() {
			meta.Since = now.UTC()
		}
		if meta.ResetEpoch > c.currentEpoch() {
			cutoff := meta.Since.Unix()
			for i := range c.shards {
				s := &c.shards[i]
				s.keysMu.Lock()
				for key, cached := range s.keys {
					if cached.lastUnix < cutoff {
						delete(s.keys, key)
					}
				}
				s.keysMu.Unlock()
				s.mu.Lock()
				for _, entries := range []map[[32]byte]int64{s.seen, s.recent, s.dirty} {
					for digest, ts := range entries {
						if ts < cutoff {
							delete(entries, digest)
						}
					}
				}
				s.mu.Unlock()
			}
		}
		c.setMeta(meta.Since, meta.ResetEpoch)
		c.metaPersisted = true
	}
	c.mergeLoaded(loaded, now)
	c.initialized = true
	return nil
}

func decodeClientJournalMap(clients map[string]int64) (map[[32]byte]int64, error) {
	out := make(map[[32]byte]int64, len(clients))
	for hexDigest, ts := range clients {
		raw, err := hex.DecodeString(hexDigest)
		if err != nil || len(raw) != 32 {
			return nil, errors.New("invalid client digest in handoff delta")
		}
		var digest [32]byte
		copy(digest[:], raw)
		if prev, exists := out[digest]; !exists || ts > prev {
			out[digest] = ts
		}
	}
	return out, nil
}

func encodeClientJournalMap(deltas map[[32]byte]int64) map[string]int64 {
	out := make(map[string]int64, len(deltas))
	for digest, ts := range deltas {
		out[hex.EncodeToString(digest[:])] = ts
	}
	return out
}

func newLifetimeClientsJournal(deltas map[[32]byte]int64, epoch uint64) (lifetimeClientsJournal, error) {
	id, err := newHandoffID()
	if err != nil {
		return lifetimeClientsJournal{}, err
	}
	return lifetimeClientsJournal{
		Version:     1,
		ID:          id,
		ClientEpoch: epoch,
		Clients:     encodeClientJournalMap(deltas),
	}, nil
}

func publishLifetimeClientsJournal(dir string, j lifetimeClientsJournal) (string, error) {
	if j.Version != 1 || !validHandoffID(j.ID) {
		return "", errors.New("invalid client handoff delta")
	}
	return publishHandoffFile(dir, lifetimeClientsJournalPrefix, j.ID, j)
}

func (c *clientIdentityTracker) applyClientJournalLocked(store *providerStore, j lifetimeClientsJournal, now time.Time, pinned map[string]struct{}, canPrune bool) (map[[32]byte]int64, error) {
	if j.Version != 1 || !validHandoffID(j.ID) {
		return nil, errors.New("invalid client handoff delta")
	}
	decoded, err := decodeClientJournalMap(j.Clients)
	if err != nil {
		return nil, err
	}
	var appliedClients map[[32]byte]int64
	var finalMeta lifetimeClientsMeta
	err = store.update(func(tx *bbolt.Tx) error {
		sb, err := tx.CreateBucketIfNotExists([]byte(providerStoreBucketState))
		if err != nil {
			return err
		}
		var meta lifetimeClientsMeta
		if raw := sb.Get([]byte(providerStoreKeyLifetimeClientsMeta)); raw != nil {
			if uerr := json.Unmarshal(raw, &meta); uerr != nil {
				c.warnCorruptMetaOnce(uerr)
				if delErr := tx.DeleteBucket([]byte(providerStoreBucketLifetimeClients)); delErr != nil && !errors.Is(delErr, bbolt.ErrBucketNotFound) {
					return delErr
				}
				meta = lifetimeClientsMeta{Version: 1, Since: now.UTC()}
			}
		} else {
			c.metaMu.RLock()
			since := c.since
			c.metaMu.RUnlock()
			if since.IsZero() {
				since = now.UTC()
			}
			meta = lifetimeClientsMeta{Version: 1, Since: since}
		}
		if meta.Version == 0 {
			meta.Version = 1
		}
		if meta.Since.IsZero() {
			meta.Since = now.UTC()
		}
		if meta.Applied == nil {
			meta.Applied = make(lifetimeAppliedMap)
		}
		if _, already := meta.Applied[j.ID]; already {
			finalMeta = meta
			return nil
		}
		if len(decoded) > 0 {
			cb, err := tx.CreateBucketIfNotExists([]byte(providerStoreBucketLifetimeClients))
			if err != nil {
				return err
			}
			appliedClients = make(map[[32]byte]int64, len(decoded))
			for digest, ts := range decoded {
				// Observations have second resolution. Include the reset second;
				// cross-process clock skew can shift attribution by that skew.
				if journalClientObservationRejects(meta, j.ClientEpoch, ts) {
					continue
				}
				if existing := cb.Get(digest[:]); len(existing) == 8 {
					prev := int64(binary.BigEndian.Uint64(existing))
					if prev >= ts && !(clientIdentityStampAhead(prev, now.Unix()) && !clientIdentityStampAhead(ts, now.Unix())) {
						appliedClients[digest] = prev
						continue
					}
				}
				key := make([]byte, 32)
				copy(key, digest[:])
				val := make([]byte, 8)
				binary.BigEndian.PutUint64(val, uint64(ts))
				if err := cb.Put(key, val); err != nil {
					return err
				}
				appliedClients[digest] = ts
			}
		}
		meta.Applied[j.ID] = now.Unix()
		if canPrune {
			meta.Applied = pruneLifetimeApplied(meta.Applied, now, pinned)
		}
		raw, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		if err := sb.Put([]byte(providerStoreKeyLifetimeClientsMeta), raw); err != nil {
			return err
		}
		finalMeta = meta
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.setMeta(finalMeta.Since, finalMeta.ResetEpoch)
	c.metaPersisted = true
	return appliedClients, nil
}

func (c *clientIdentityTracker) replayClientJournalsLocked(store *providerStore, dir string, now time.Time) (applyErr, cleanupErr error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return err, nil
	}
	pinned := make(map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if id, ok := parseHandoffJournalFilename(entry.Name(), lifetimeClientsJournalPrefix); ok {
			pinned[id] = struct{}{}
		}
	}
	var applyFailures []error
	var cleanupFailures []error
	canPrune := true
	if err := lifetimeJournalSyncDir(dir); err != nil {
		cleanupFailures = append(cleanupFailures, err)
		canPrune = false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if _, ok := parseHandoffJournalFilename(name, lifetimeClientsJournalPrefix); !ok {
			continue
		}
		path := filepath.Join(dir, name)
		data, readErr := lifetimeJournalReadFile(path)
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			applyFailures = append(applyFailures, readErr)
			continue
		}
		var j lifetimeClientsJournal
		parseErr := json.Unmarshal(data, &j)
		if parseErr == nil && (j.Version != 1 || !validHandoffID(j.ID) || name != lifetimeClientsJournalPrefix+j.ID+".json") {
			parseErr = errors.New("invalid client handoff delta envelope or filename mismatch")
		}
		if parseErr == nil {
			_, parseErr = decodeClientJournalMap(j.Clients)
		}
		if parseErr != nil {
			quarantineCorruptLifetimeFile(path, c.warnHandoff, parseErr)
			continue
		}
		replayed, err := c.applyClientJournalLocked(store, j, now, pinned, canPrune)
		if err != nil {
			applyFailures = append(applyFailures, fmt.Errorf("%s: %w", name, err))
			continue
		}
		c.mergeLoaded(replayed, now)
		if rmErr := lifetimeJournalRemove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			cleanupFailures = append(cleanupFailures, rmErr)
		} else if err := lifetimeJournalSyncDir(dir); err != nil {
			cleanupFailures = append(cleanupFailures, err)
			canPrune = false
		} else {
			delete(pinned, j.ID)
		}
	}
	return errors.Join(applyFailures...), errors.Join(cleanupFailures...)
}

func (c *clientIdentityTracker) writeLocked() error {
	dir := c.effectiveDir()
	if dir == "" {
		return nil
	}
	now := c.clockNow()
	store, err := c.openStoreHandle()
	if errors.Is(err, errProviderStoreReleased) {
		return c.publishPendingClientJournalLocked(dir)
	}
	if err != nil {
		return err
	}

	if !c.initialized {
		if err := c.loadFromBboltLocked(store, now); err != nil {
			return err
		}
	}
	applyErr, cleanupErr := c.replayClientJournalsLocked(store, dir, now)
	if cleanupErr != nil {
		c.cleanupPending = true
		c.warnHandoff("applied client handoff delta could not be removed (will retry): %v", cleanupErr)
	} else {
		c.cleanupPending = false
	}
	if applyErr != nil {
		c.replayDone = false
		return applyErr
	}
	c.replayDone = true
	if c.pendingFile != nil {
		pinned, canPrune := presentHandoffIDs(dir, lifetimeClientsJournalPrefix)
		replayed, err := c.applyClientJournalLocked(store, *c.pendingFile, now, pinned, canPrune)
		if err != nil {
			return err
		}
		c.mergeLoaded(replayed, now)
		c.pendingFile = nil
	}

	dirty := c.collectDirty()
	if len(dirty) == 0 && c.metaPersisted {
		return nil
	}

	c.metaMu.RLock()
	since := c.since
	epoch := c.resetEpoch
	c.metaMu.RUnlock()
	if since.IsZero() {
		since = now.UTC()
	}

	var committedMeta lifetimeClientsMeta
	err = store.update(func(tx *bbolt.Tx) error {
		sb, err := tx.CreateBucketIfNotExists([]byte(providerStoreBucketState))
		if err != nil {
			return err
		}
		var meta lifetimeClientsMeta
		metaExists := false
		if raw := sb.Get([]byte(providerStoreKeyLifetimeClientsMeta)); raw != nil {
			if uerr := json.Unmarshal(raw, &meta); uerr != nil {
				c.warnCorruptMetaOnce(uerr)
				if delErr := tx.DeleteBucket([]byte(providerStoreBucketLifetimeClients)); delErr != nil && !errors.Is(delErr, bbolt.ErrBucketNotFound) {
					return delErr
				}
				meta = lifetimeClientsMeta{Version: 1, Since: since, ResetEpoch: epoch}
			} else {
				metaExists = true
			}
		} else {
			meta = lifetimeClientsMeta{Version: 1, Since: since, ResetEpoch: epoch}
		}
		if meta.Version == 0 {
			meta.Version = 1
		}
		if meta.Since.IsZero() {
			meta.Since = since
		}

		if len(dirty) > 0 {
			cb, err := tx.CreateBucketIfNotExists([]byte(providerStoreBucketLifetimeClients))
			if err != nil {
				return err
			}
			for digest, ts := range dirty {
				if existing := cb.Get(digest[:]); len(existing) == 8 {
					existingTs := int64(binary.BigEndian.Uint64(existing))
					if existingTs >= ts && !clientIdentityStampAhead(existingTs, ts) {
						continue
					}
				}
				key := make([]byte, 32)
				copy(key, digest[:])
				val := make([]byte, 8)
				binary.BigEndian.PutUint64(val, uint64(ts))
				if err := cb.Put(key, val); err != nil {
					return err
				}
			}
		}

		if !metaExists {
			raw, err := json.Marshal(meta)
			if err != nil {
				return err
			}
			if err := sb.Put([]byte(providerStoreKeyLifetimeClientsMeta), raw); err != nil {
				return err
			}
		}
		committedMeta = meta
		return nil
	})
	if err != nil {
		c.restoreDirty(dirty)
		return err
	}
	c.setMeta(committedMeta.Since, committedMeta.ResetEpoch)
	c.metaPersisted = true
	c.lastFlush = now
	return nil
}

// Reset clears all observed client digests and advances the reset epoch in
// bbolt so a draining pre-reset parent cannot resurrect old client IDs.
func (c *clientIdentityTracker) Reset(now time.Time) error {
	if c == nil {
		return nil
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	if now.IsZero() {
		now = c.clockNow()
	}

	dir := c.effectiveDir()
	if dir == "" {
		c.resetMu.Lock()
		c.clearAllShards()
		c.metaMu.Lock()
		nextSince := now.UTC()
		if c.resetEpoch > 0 && !c.since.IsZero() && nextSince.Before(c.since) {
			nextSince = c.since
		}
		c.resetEpoch++
		c.since = nextSince
		c.metaMu.Unlock()
		c.gen.Add(1)
		c.published.Store(nil)
		c.resetMu.Unlock()
		c.pendingFile = nil
		return nil
	}

	store, err := c.openStoreHandle()
	if err != nil {
		return err
	}

	pinned, canPrune := presentHandoffIDs(dir, lifetimeClientsJournalPrefix)
	var nextMeta lifetimeClientsMeta
	err = store.update(func(tx *bbolt.Tx) error {
		sb, err := tx.CreateBucketIfNotExists([]byte(providerStoreBucketState))
		if err != nil {
			return err
		}
		var prev lifetimeClientsMeta
		if raw := sb.Get([]byte(providerStoreKeyLifetimeClientsMeta)); raw != nil {
			if uerr := json.Unmarshal(raw, &prev); uerr != nil {
				c.warnCorruptMetaOnce(uerr)
				prev = lifetimeClientsMeta{}
			}
		}
		if delErr := tx.DeleteBucket([]byte(providerStoreBucketLifetimeClients)); delErr != nil && !errors.Is(delErr, bbolt.ErrBucketNotFound) {
			return delErr
		}
		if _, err := tx.CreateBucket([]byte(providerStoreBucketLifetimeClients)); err != nil {
			return err
		}
		nextSince := now.UTC()
		if prev.ResetEpoch > 0 && !prev.Since.IsZero() && nextSince.Before(prev.Since) {
			nextSince = prev.Since
		}
		applied := prev.Applied
		if canPrune {
			applied = pruneLifetimeApplied(prev.Applied, now, pinned)
		}
		nextMeta = lifetimeClientsMeta{
			Version:    1,
			Since:      nextSince,
			ResetEpoch: prev.ResetEpoch + 1,
			Applied:    applied,
		}
		raw, err := json.Marshal(nextMeta)
		if err != nil {
			return err
		}
		return sb.Put([]byte(providerStoreKeyLifetimeClientsMeta), raw)
	})
	if err != nil {
		return err
	}
	c.resetMu.Lock()
	c.clearAllShards()
	c.setMeta(nextMeta.Since, nextMeta.ResetEpoch)
	c.resetMu.Unlock()
	c.pendingFile = nil
	c.initialized = true
	c.metaPersisted = true
	c.lastFlush = now
	return nil
}

// contractSourceClientID extracts the remote peer's client ID from a provider
// contract detail. On an ingress (receive) contract the peer is SourceId; on
// an egress (send) contract the peer is DestinationId.
func contractSourceClientID(details *sdk.ContractDetails, ingress bool) string {
	if details == nil || details.ContractTransferPath == nil {
		return ""
	}
	var id *sdk.Id
	if ingress {
		id = details.ContractTransferPath.SourceId
	} else {
		id = details.ContractTransferPath.DestinationId
	}
	if id == nil {
		return ""
	}
	return normalizeClientSourceID(id.String())
}

// observeContractUniqueClient feeds a provider contract's remote client source
// ID into the process-wide unique-client tracker.
func observeContractUniqueClient(ingress bool, details *sdk.ContractDetails) {
	if uniqueClients == nil {
		return
	}
	if id := contractSourceClientID(details, ingress); id != "" {
		uniqueClients.Observe(id, time.Now())
	}
}

func uniqueClientSnapshot(now time.Time) *snapshotUniqueClients {
	if uniqueClients == nil {
		return nil
	}
	snap := uniqueClients.Snapshot(now)
	return &snap
}

func resetUniqueClients() error {
	if uniqueClients == nil {
		return nil
	}
	return uniqueClients.Reset(time.Time{})
}
