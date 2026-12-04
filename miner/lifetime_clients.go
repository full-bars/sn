package miner

// How many remote clients the miner served. Client IDs stay in memory and are
// dropped 24 hours after their last observation. The provider state store and
// the hot swap handoff files hold counts and dates only, so neither records
// which clients used this miner.
//
// The count is of sightings: a client counts again when it returns after 24
// hours without a contract, or after a restart.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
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
	clientIdentityFlushEvery   = 10 * time.Second
	clientIdentityPruneEvery   = time.Minute
	clientIdentityRetention    = 24 * time.Hour
	clientIdentityClockSkewSec = 60
	zeroClientIDString         = "00000000-0000-0000-0000-000000000000"

	// A temporary handoff file this old was left by a crash. A younger one may
	// still be on its way to a rename by a draining parent.
	clientHandoffTempAge = time.Hour

	lifetimeClientsJournalVersion = 2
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
// still rejected.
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

// lifetimeClientsMeta is the whole saved client state.
type lifetimeClientsMeta struct {
	Version    int       `json:"version"`
	Since      time.Time `json:"since"`
	ResetEpoch uint64    `json:"reset_epoch,omitempty"`
	// Count is absent until the records of earlier builds have been counted.
	// An older build also drops it when it rewrites this value.
	Count   *uint64            `json:"count,omitempty"`
	Applied lifetimeAppliedMap `json:"applied,omitempty"`
}

func (m lifetimeClientsMeta) count() uint64 {
	if m.Count == nil {
		return 0
	}
	return *m.Count
}

// lifetimeClientsJournal carries the clients a draining parent found after it
// released the store.
type lifetimeClientsJournal struct {
	Version     int    `json:"version"`
	ID          string `json:"id"`
	ClientEpoch uint64 `json:"client_epoch,omitempty"`
	Found       uint64 `json:"found"`
}

type clientIdentityShard struct {
	mu   sync.Mutex
	seen map[string]int64 // client ID to the Unix second it was last observed
}

type clientIdentitySnapshotCache struct {
	gen  uint64
	sec  int64
	snap snapshotUniqueClients
}

type clientIdentityTracker struct {
	shards [clientTrackerShards]clientIdentityShard

	found     atomic.Uint64
	gen       atomic.Uint64
	published atomic.Pointer[clientIdentitySnapshotCache]

	// resetMu coordinates Observe and Snapshot (RLock) against a reset (Lock)
	// so the clients, the count and the reset metadata change together.
	resetMu sync.RWMutex

	metaMu     sync.RWMutex
	since      time.Time
	resetEpoch uint64
	committed  uint64 // the saved count, or the count handed to a journal
	counted    uint64 // the part of found already in committed

	flushMu        sync.Mutex
	dir            string
	useProcessDir  bool
	flushEvery     time.Duration
	lastFlush      time.Time
	lastPrune      time.Time
	initialized    bool
	replayDone     bool
	cleanupPending bool
	pendingFile    *lifetimeClientsJournal

	// Injectable hooks for deterministic and concurrent hotswap testing.
	openStore func() (*providerStore, error)
	now       func() time.Time

	warnMu         sync.Mutex
	warnedCorrupt  bool
	warnedStoreErr bool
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

func (c *clientIdentityTracker) shardFor(id string) *clientIdentityShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return &c.shards[uint8(h.Sum32())]
}

// Observe records activity from a remote client source ID at the given time.
func (c *clientIdentityTracker) Observe(clientID string, at time.Time) {
	if c == nil {
		return
	}
	id := normalizeClientSourceID(clientID)
	if id == "" {
		return
	}

	c.resetMu.RLock()
	defer c.resetMu.RUnlock()

	if at.IsZero() {
		at = c.clockNow()
	}
	c.metaMu.RLock()
	resetEpoch, since := c.resetEpoch, c.since
	c.metaMu.RUnlock()
	if resetEpoch > 0 && resetCutoffRejectsObservation(since, at, c.clockNow()) {
		return
	}
	atUnix := at.Unix()

	s := c.shardFor(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	last, known := s.seen[id]
	if known && !clientIdentityStampAhead(last, atUnix) {
		if atUnix <= last {
			return
		}
		if atUnix-last >= int64(clientIdentityRetention/time.Second) {
			known = false // back after a day without a contract
		}
	}
	if s.seen == nil {
		s.seen = make(map[string]int64, 16)
	}
	s.seen[id] = atUnix
	if !known {
		c.found.Add(1)
	}
	c.gen.Add(1)
}

// Snapshot returns the client count and the rolling 1h and 24h counts.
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
	dayCutoff := now.Add(-clientIdentityRetention).Unix()
	var hour, day int
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		for _, ts := range s.seen {
			if ts < dayCutoff || clientIdentityStampAhead(ts, nowSec) {
				continue
			}
			day++
			if ts >= hourCutoff {
				hour++
			}
		}
		s.mu.Unlock()
	}

	c.metaMu.RLock()
	since := c.since
	lifetime := c.committed + c.found.Load() - c.counted
	c.metaMu.RUnlock()
	if since.IsZero() {
		since = now.UTC()
	}

	snap := snapshotUniqueClients{Lifetime: int(lifetime), Hour: hour, Day: day, Since: since}
	if c.gen.Load() == gen {
		c.published.Store(&clientIdentitySnapshotCache{gen: gen, sec: nowSec, snap: snap})
	}
	return snap
}

// prune forgets clients without a contract for a day.
func (c *clientIdentityTracker) prune(now time.Time) {
	cutoff := now.Add(-clientIdentityRetention).Unix()
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		for id, ts := range s.seen {
			if ts < cutoff {
				delete(s.seen, id)
			}
		}
		s.mu.Unlock()
	}
}

// forgetBefore drops clients last seen before cutoff and reports how many. The
// caller holds resetMu.
func (c *clientIdentityTracker) forgetBefore(cutoff int64) (dropped uint64) {
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		for id, ts := range s.seen {
			if ts < cutoff {
				delete(s.seen, id)
				dropped++
			}
		}
		s.mu.Unlock()
	}
	return dropped
}

// uncounted is how many found clients are not yet saved or handed over.
func (c *clientIdentityTracker) uncounted() uint64 {
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	return c.found.Load() - c.counted
}

// pendingClientCount reports how many clients still wait to be saved.
func (c *clientIdentityTracker) pendingClientCount() int {
	if c == nil {
		return 0
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	n := c.uncounted()
	if c.pendingFile != nil {
		n += c.pendingFile.Found
	}
	return int(n)
}

// adopt takes the saved state, after this process added taken found clients to
// it. A reset made by another process drops everything not yet saved: it cannot
// be told apart from what was found before the reset.
func (c *clientIdentityTracker) adopt(meta lifetimeClientsMeta, taken uint64) {
	c.resetMu.Lock()
	defer c.resetMu.Unlock()
	c.metaMu.Lock()
	defer c.metaMu.Unlock()
	if meta.ResetEpoch != c.resetEpoch {
		if meta.ResetEpoch > c.resetEpoch {
			c.forgetBefore(meta.Since.Unix())
		}
		c.counted = c.found.Load()
	} else {
		c.counted += taken
	}
	c.resetEpoch = meta.ResetEpoch
	c.committed = meta.count()
	if !meta.Since.IsZero() {
		c.since = meta.Since.UTC()
	}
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

// MaybeFlush saves on its throttle. Once a minute it also forgets old clients
// and removes anything an older build wrote since.
func (c *clientIdentityTracker) MaybeFlush(now time.Time) bool {
	if c == nil {
		return false
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	sweep := c.lastPrune.IsZero() || now.Sub(c.lastPrune) >= clientIdentityPruneEvery
	if sweep {
		c.prune(now)
		c.lastPrune = now
	}
	if c.effectiveDir() == "" {
		return false
	}
	needsRecovery := !c.initialized || !c.replayDone
	if !sweep && c.uncounted() == 0 && c.pendingFile == nil && !needsRecovery && !c.cleanupPending {
		return false
	}
	if !sweep && !needsRecovery && !c.lastFlush.IsZero() && now.Sub(c.lastFlush) < c.flushEvery {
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
	if c.uncounted() == 0 && c.pendingFile == nil && c.initialized && c.replayDone && !c.cleanupPending {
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
	for {
		if c.pendingFile == nil {
			n := c.uncounted()
			if n == 0 {
				return nil
			}
			id, err := newHandoffID()
			if err != nil {
				return err
			}
			c.metaMu.Lock()
			c.pendingFile = &lifetimeClientsJournal{Version: lifetimeClientsJournalVersion, ID: id, ClientEpoch: c.resetEpoch, Found: n}
			c.counted += n
			c.committed += n
			c.metaMu.Unlock()
		}
		if _, err := publishLifetimeClientsJournal(dir, *c.pendingFile); err != nil {
			return err
		}
		c.pendingFile = nil
	}
}

func (c *clientIdentityTracker) flushForHandoffFallback() error {
	if c == nil {
		return nil
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	dir := c.effectiveDir()
	if dir == "" || (c.uncounted() == 0 && c.pendingFile == nil) {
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

func publishLifetimeClientsJournal(dir string, j lifetimeClientsJournal) (string, error) {
	if j.Version != lifetimeClientsJournalVersion || !validHandoffID(j.ID) {
		return "", errors.New("invalid client handoff delta")
	}
	return publishHandoffFile(dir, lifetimeClientsJournalPrefix, j.ID, j)
}

// updateClientsMeta runs change on the saved state and writes it back when it
// differs. In the same transaction it removes the per client records that
// earlier builds kept, after counting them if no count was saved yet.
func (c *clientIdentityTracker) updateClientsMeta(store *providerStore, now time.Time, change func(meta *lifetimeClientsMeta)) (lifetimeClientsMeta, error) {
	c.metaMu.RLock()
	since, epoch := c.since, c.resetEpoch
	c.metaMu.RUnlock()
	if since.IsZero() {
		since = now.UTC()
	}
	var out lifetimeClientsMeta
	err := store.update(func(tx *bbolt.Tx) error {
		sb, err := tx.CreateBucketIfNotExists([]byte(providerStoreBucketState))
		if err != nil {
			return err
		}
		meta := lifetimeClientsMeta{Version: 1, Since: since, ResetEpoch: epoch}
		raw := sb.Get([]byte(providerStoreKeyLifetimeClientsMeta))
		corrupt := false
		if raw != nil {
			var saved lifetimeClientsMeta
			if uerr := json.Unmarshal(raw, &saved); uerr != nil {
				c.warnCorruptMetaOnce(uerr)
				corrupt = true
				meta = lifetimeClientsMeta{Version: 1, Since: now.UTC()}
			} else {
				meta = saved
			}
		}
		if meta.Version == 0 {
			meta.Version = 1
		}
		if meta.Since.IsZero() {
			meta.Since = since
		}
		if old := tx.Bucket([]byte(providerStoreBucketLifetimeClients)); old != nil {
			if meta.Count == nil && !corrupt {
				n := uint64(0)
				if err := old.ForEach(func(k, v []byte) error {
					if len(k) == 32 && len(v) == 8 {
						n++
					}
					return nil
				}); err != nil {
					return err
				}
				meta.Count = &n
			}
			if err := tx.DeleteBucket([]byte(providerStoreBucketLifetimeClients)); err != nil {
				return err
			}
			tlog("[lifetime] removed the per client records an earlier build kept; only the count is saved\n")
		}
		if meta.Count == nil {
			n := uint64(0)
			meta.Count = &n
		}
		change(&meta)
		next, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		out = meta
		if bytes.Equal(next, raw) {
			return nil
		}
		return sb.Put([]byte(providerStoreKeyLifetimeClientsMeta), next)
	})
	return out, err
}

func (c *clientIdentityTracker) applyClientJournalLocked(store *providerStore, j lifetimeClientsJournal, now time.Time, pinned map[string]struct{}, canPrune bool) error {
	if j.Version != lifetimeClientsJournalVersion || !validHandoffID(j.ID) {
		return errors.New("invalid client handoff delta")
	}
	meta, err := c.updateClientsMeta(store, now, func(meta *lifetimeClientsMeta) {
		if _, already := meta.Applied[j.ID]; already {
			return
		}
		// An older reset generation's clients never return.
		if j.ClientEpoch == meta.ResetEpoch {
			n := meta.count() + j.Found
			meta.Count = &n
		}
		if meta.Applied == nil {
			meta.Applied = make(lifetimeAppliedMap)
		}
		meta.Applied[j.ID] = now.Unix()
		if canPrune {
			meta.Applied = pruneLifetimeApplied(meta.Applied, now, pinned)
		}
	})
	if err != nil {
		return err
	}
	c.adopt(meta, 0)
	return nil
}

// replayClientJournalsLocked applies the handoff files of a draining parent and
// removes every other client handoff file, including the ones of earlier builds
// that listed clients. The directory is read literally.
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
	var applyFailures, cleanupFailures []error
	canPrune := true
	if err := lifetimeJournalSyncDir(dir); err != nil {
		cleanupFailures = append(cleanupFailures, err)
		canPrune = false
	}
	remove := func(path string) bool {
		if err := lifetimeJournalRemove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupFailures = append(cleanupFailures, err)
			return false
		}
		if err := lifetimeJournalSyncDir(dir); err != nil {
			cleanupFailures = append(cleanupFailures, err)
			canPrune = false
			return false
		}
		return true
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		path := filepath.Join(dir, name)
		if strings.HasPrefix(name, ".tmp-"+lifetimeClientsJournalPrefix) {
			if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) >= clientHandoffTempAge {
				remove(path)
			}
			continue
		}
		if !strings.HasPrefix(name, lifetimeClientsJournalPrefix) {
			continue
		}
		if _, ok := parseHandoffJournalFilename(name, lifetimeClientsJournalPrefix); !ok {
			remove(path) // a quarantined copy from an earlier build
			continue
		}
		data, readErr := lifetimeJournalReadFile(path)
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			applyFailures = append(applyFailures, readErr)
			continue
		}
		var j lifetimeClientsJournal
		if err := json.Unmarshal(data, &j); err != nil || j.Version != lifetimeClientsJournalVersion || !validHandoffID(j.ID) || name != lifetimeClientsJournalPrefix+j.ID+".json" {
			// An earlier build's list of clients, or an unreadable file. Neither
			// is kept aside, because it may name clients.
			c.warnHandoff("removed a client handoff file that this build does not apply: %s", name)
			remove(path)
			continue
		}
		if err := c.applyClientJournalLocked(store, j, now, pinned, canPrune); err != nil {
			applyFailures = append(applyFailures, fmt.Errorf("%s: %w", name, err))
			continue
		}
		if remove(path) {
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
		meta, err := c.updateClientsMeta(store, now, func(*lifetimeClientsMeta) {})
		if err != nil {
			return err
		}
		c.adoptLoaded(meta)
		c.initialized = true
	}
	applyErr, cleanupErr := c.replayClientJournalsLocked(store, dir, now)
	if cleanupErr != nil {
		c.cleanupPending = true
		c.warnHandoff("a client handoff file could not be removed (will retry): %v", cleanupErr)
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
		if err := c.applyClientJournalLocked(store, *c.pendingFile, now, pinned, canPrune); err != nil {
			return err
		}
		c.pendingFile = nil
	}

	c.metaMu.RLock()
	epoch := c.resetEpoch
	taken := c.found.Load() - c.counted
	c.metaMu.RUnlock()
	meta, err := c.updateClientsMeta(store, now, func(meta *lifetimeClientsMeta) {
		if meta.ResetEpoch == epoch {
			n := meta.count() + taken
			meta.Count = &n
		}
	})
	if err != nil {
		return err
	}
	c.adopt(meta, taken)
	c.lastFlush = now
	return nil
}

// adoptLoaded takes the saved state at startup. Nothing this process found is
// saved yet, and only what predates a saved reset is dropped.
func (c *clientIdentityTracker) adoptLoaded(meta lifetimeClientsMeta) {
	c.resetMu.Lock()
	defer c.resetMu.Unlock()
	var dropped uint64
	if meta.ResetEpoch > c.resetEpoch {
		dropped = c.forgetBefore(meta.Since.Unix())
	}
	c.metaMu.Lock()
	defer c.metaMu.Unlock()
	c.counted += min(dropped, c.found.Load()-c.counted)
	c.resetEpoch = meta.ResetEpoch
	c.committed = meta.count()
	if !meta.Since.IsZero() {
		c.since = meta.Since.UTC()
	}
	c.gen.Add(1)
	c.published.Store(nil)
}

// clearAllShards forgets every client. The caller holds resetMu.
func (c *clientIdentityTracker) clearAllShards() {
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		clear(s.seen)
		s.mu.Unlock()
	}
}

// restart begins a new count. The clients and the count change together.
func (c *clientIdentityTracker) restart(since time.Time, epoch uint64) {
	c.resetMu.Lock()
	defer c.resetMu.Unlock()
	c.clearAllShards()
	c.metaMu.Lock()
	c.since, c.resetEpoch = since.UTC(), epoch
	c.committed, c.counted = 0, c.found.Load()
	c.metaMu.Unlock()
	c.gen.Add(1)
	c.published.Store(nil)
}

// Reset clears the client count and advances the reset epoch in bbolt so a
// draining parent cannot bring the old count back.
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
		c.metaMu.RLock()
		since, epoch := now.UTC(), c.resetEpoch
		if epoch > 0 && !c.since.IsZero() && since.Before(c.since) {
			since = c.since
		}
		c.metaMu.RUnlock()
		c.restart(since, epoch+1)
		c.pendingFile = nil
		return nil
	}

	store, err := c.openStoreHandle()
	if err != nil {
		return err
	}
	pinned, canPrune := presentHandoffIDs(dir, lifetimeClientsJournalPrefix)
	meta, err := c.updateClientsMeta(store, now, func(meta *lifetimeClientsMeta) {
		since := now.UTC()
		if meta.ResetEpoch > 0 && !meta.Since.IsZero() && since.Before(meta.Since) {
			since = meta.Since
		}
		meta.Since = since
		meta.ResetEpoch++
		zero := uint64(0)
		meta.Count = &zero
		if canPrune {
			meta.Applied = pruneLifetimeApplied(meta.Applied, now, pinned)
		}
	})
	if err != nil {
		return err
	}
	c.restart(meta.Since, meta.ResetEpoch)
	c.pendingFile = nil
	c.initialized = true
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
