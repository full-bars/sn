package miner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// lifetime_metrics.go stores the miner's all-time counter totals in
// provider_state.db (bbolt). Totals are loaded at startup, incremented by
// delta observations from the periodic collector and handoff folds, and
// committed transactionally to bbolt.
//
// A legacy lifetime_metrics.json file (if present and bbolt has no record yet)
// is imported once into provider_state.db as a read-only migration source and
// is never written back to. During a hotswap drain after provider_state.db has
// been released to the successor (errProviderStoreReleased), the draining
// parent publishes ephemeral idempotent handoff delta files which the bbolt
// owner replays transactionally and deletes.
type lifetimeMetrics struct {
	mu sync.Mutex

	// Persistent totals (the authoritative numbers).
	PQEOpens    uint64 `json:"pqe_opens"`
	ClasOpens   uint64 `json:"clas_opens"`
	ContractsUp uint64 `json:"contracts_acquired"`
	// ContractsDeny is the v33 file's denied slot, kept so a persisted store
	// round-trips unchanged. The miner has no denial source at all (see
	// metrics_seams.go), so nothing increments it and nothing publishes it: a
	// constant zero would read as "nothing was refused".
	ContractsDeny uint64 `json:"contracts_denied"`
	ProxiesRecov  uint64 `json:"proxies_recovered"`
	ProxiesLost   uint64 `json:"proxies_lost"`
	BillableBytes uint64 `json:"billable_bytes"`
	MovedBytes    uint64 `json:"moved_bytes"`
	// TLSOnlyPeers counts peers, not sessions, that were served and never had
	// a verified end to end session.
	TLSOnlyPeers uint64 `json:"tls_only_peers,omitempty"`

	// Since is when these totals began accumulating, so a log line can say what
	// "all-time" actually covers. It is written once, when the store is created,
	// and never rewritten afterwards.
	//
	// SinceApprox marks a store that predates this field: its totals really do
	// start somewhere earlier, but nothing recorded where, so the start is
	// pinned to the first load that understood the field.
	Since        time.Time `json:"since,omitempty"`
	SinceApprox  bool      `json:"since_approx,omitempty"`
	TrafficEpoch uint64    `json:"traffic_epoch,omitempty"`

	// MovedSince dates the moved total alone. Billable was saved long before
	// moved bytes were, so the moved total needs its own start or it reads as
	// covering the same history as billable. It is approximate when the store
	// already carried moved bytes with no recorded start. A traffic reset
	// restarts it.
	MovedSince       time.Time `json:"moved_since,omitempty"`
	MovedSinceApprox bool      `json:"moved_since_approx,omitempty"`

	path            string
	useProcessDir   bool
	dirty           bool
	lastFlush       time.Time
	flushEvery      time.Duration
	initialized     bool
	loaded          bool
	recoveryPending bool
	cleanupPending  bool
	legacyBase      lifetimeTotals
	pending         lifetimeTotals
	journal         *lifetimeJournal

	// Injectable hooks for deterministic and concurrent hotswap testing.
	openStore            func() (*providerStore, error)
	now                  func() time.Time
	foldMu               *sync.Mutex
	resetTrafficBaseline func()

	// Warn-once guards so corrupt or unavailable records never spam logs.
	warnedCorruptRecord bool
	warnedCorruptLegacy bool
	warnedStoreErr      bool
}

// lifetimeMetricsPath returns <state>/lifetime_metrics.json, or "" when no
// state directory is available (the store then lives in memory only).
func lifetimeMetricsPath() string {
	path, err := providerStatePath("lifetime_metrics.json")
	if err != nil {
		return ""
	}
	return path
}

func newProcessLifetimeMetrics() *lifetimeMetrics {
	lm := &lifetimeMetrics{
		useProcessDir: true,
		flushEvery:    5 * time.Minute,
		lastFlush:     time.Now(),
		Since:         time.Now(),
		MovedSince:    time.Now(),
		openStore:     openProviderStoreForProcess,
		now:           time.Now,
		foldMu:        &lifetimeFoldMu,
		resetTrafficBaseline: func() {
			reanchorLifetimeTrafficBaselinesLocked(time.Now())
		},
	}
	return lm
}

// loadLifetimeMetrics creates a lifetime store bound to path (used for one-time
// legacy JSON migration and resolving the state directory for handoff files).
// An empty path creates an in-memory-only store. A missing or corrupt legacy
// file degrades to zero rather than failing startup; corruption is warned once.
func loadLifetimeMetrics(path string) *lifetimeMetrics {
	now := time.Now()
	lm := &lifetimeMetrics{
		path:       path,
		flushEvery: 5 * time.Minute,
		lastFlush:  now,
		Since:      now,
		MovedSince: now,
		openStore:  openProviderStoreForProcess,
		now:        time.Now,
	}
	if path == "" {
		return lm
	}
	lm.loadLegacyFileLocked(path)
	return lm
}

func (lm *lifetimeMetrics) effectivePathLocked() string {
	if lm.useProcessDir {
		return lifetimeMetricsPath()
	}
	return lm.path
}

func (lm *lifetimeMetrics) clockNowLocked() time.Time {
	if lm.now != nil {
		return lm.now()
	}
	return time.Now()
}

func (lm *lifetimeMetrics) openStoreLocked() (*providerStore, error) {
	if lm.openStore != nil {
		return lm.openStore()
	}
	return openProviderStoreForProcess()
}

func (lm *lifetimeMetrics) warnCorruptRecordLocked(err error) {
	if lm.warnedCorruptRecord {
		return
	}
	lm.warnedCorruptRecord = true
	tlog("⚠️ [lifetime] corrupt lifetime metrics record in %s; degrading to zero: %v\n", providerStoreFileName, err)
}

func (lm *lifetimeMetrics) warnCorruptLegacyLocked(path string, err error) {
	if lm.warnedCorruptLegacy {
		return
	}
	lm.warnedCorruptLegacy = true
	tlog("⚠️ [lifetime] corrupt legacy lifetime file %s; degrading to zero: %v\n", path, err)
}

func (lm *lifetimeMetrics) warnStoreErrLocked(err error) {
	if lm.warnedStoreErr {
		return
	}
	lm.warnedStoreErr = true
	tlog("⚠️ [lifetime] lifetime store unavailable; continuing in memory: %v\n", err)
}

func (lm *lifetimeMetrics) warnHandoffLocked(format string, args ...any) {
	tlog("⚠️ [lifetime] "+format+"\n", args...)
}

type legacyLifetimeData struct {
	found       bool
	totals      lifetimeTotals
	since       time.Time
	hasSince    bool
	sinceApprox bool
	savedAt     time.Time
	hasSavedAt  bool
}

// readLegacyFileLocked decodes a legacy lifetime_metrics.json into a standalone
// migration value without mutating in-memory counters or pending deltas.
// Missing or corrupt files return found=false; corruption logs once at warn level.
func (lm *lifetimeMetrics) readLegacyFileLocked(path string) (legacyLifetimeData, error) {
	if path == "" {
		return legacyLifetimeData{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return legacyLifetimeData{}, err
		}
		return legacyLifetimeData{}, nil
	}
	var persisted struct {
		PQEOpens      uint64 `json:"pqe_opens"`
		ClasOpens     uint64 `json:"clas_opens"`
		ContractsUp   uint64 `json:"contracts_acquired"`
		ContractsDeny uint64 `json:"contracts_denied"`
		ProxiesRecov  uint64 `json:"proxies_recovered"`
		ProxiesLost   uint64 `json:"proxies_lost"`
		BillableBytes uint64 `json:"billable_bytes"`
		MovedBytes    uint64 `json:"moved_bytes"`
		SavedAt       string `json:"saved_at"`
		Since         string `json:"since"`
		SinceApprox   bool   `json:"since_approx"`
	}
	if err := json.Unmarshal(data, &persisted); err != nil {
		lm.warnCorruptLegacyLocked(path, err)
		return legacyLifetimeData{}, nil
	}
	out := legacyLifetimeData{
		found: true,
		totals: lifetimeTotals{
			PQEOpens:      persisted.PQEOpens,
			ClasOpens:     persisted.ClasOpens,
			ContractsUp:   persisted.ContractsUp,
			ContractsDeny: persisted.ContractsDeny,
			ProxiesRecov:  persisted.ProxiesRecov,
			ProxiesLost:   persisted.ProxiesLost,
			BillableBytes: persisted.BillableBytes,
			MovedBytes:    persisted.MovedBytes,
		},
		sinceApprox: persisted.SinceApprox,
	}
	if since, perr := time.Parse(time.RFC3339, persisted.Since); perr == nil && !since.IsZero() {
		out.since = since
		out.hasSince = true
	}
	if savedAt, perr := time.Parse(time.RFC3339, persisted.SavedAt); perr == nil {
		out.savedAt = savedAt
		out.hasSavedAt = true
	}
	return out, nil
}

// loadLegacyFileLocked imports a legacy lifetime_metrics.json into memory as a
// candidate migration base before bbolt is checked. Missing or corrupt files
// degrade to zero; corruption logs once at warn level.
func (lm *lifetimeMetrics) loadLegacyFileLocked(path string) {
	legacy, _ := lm.readLegacyFileLocked(path)
	if !legacy.found {
		return
	}
	lm.legacyBase = legacy.totals
	lm.PQEOpens = legacy.totals.PQEOpens
	lm.ClasOpens = legacy.totals.ClasOpens
	lm.ContractsUp = legacy.totals.ContractsUp
	lm.ContractsDeny = legacy.totals.ContractsDeny
	lm.ProxiesRecov = legacy.totals.ProxiesRecov
	lm.ProxiesLost = legacy.totals.ProxiesLost
	lm.BillableBytes = legacy.totals.BillableBytes
	lm.MovedBytes = legacy.totals.MovedBytes
	// The legacy file never dated moved bytes, so a total it carries includes
	// history from before any date this build can name.
	lm.MovedSinceApprox = legacy.totals.MovedBytes > 0
	// A store written before the field existed keeps its real totals but has no
	// recorded start: pin the start to now and say so, rather than claiming a
	// date the numbers do not cover.
	if legacy.hasSince {
		lm.Since = legacy.since
		lm.SinceApprox = legacy.sinceApprox
	} else {
		lm.SinceApprox = true
		// Persist the pinned start even if no counter ever moves: otherwise an
		// idle node never flushes, and every restart re-pins a slightly later
		// date while the totals stay put.
		lm.dirty = true
	}
	// Anchor the flush throttle to the last real save (not boot time), so a
	// quick restart does not delay the first persistence of new deltas by a
	// full throttle window after an already-stale file.
	if legacy.hasSavedAt {
		lm.lastFlush = legacy.savedAt
	}
}

// Started reports when the lifetime totals began and whether that start is
// approximate. A false approximation means the date is exact; true means the
// totals include history from before this build recorded one.
func (lm *lifetimeMetrics) Started() (since time.Time, approx bool) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.Since, lm.SinceApprox
}

// MovedStarted reports when the moved total began and whether that start is
// approximate.
func (lm *lifetimeMetrics) MovedStarted() (since time.Time, approx bool) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.MovedSince, lm.MovedSinceApprox
}

// sinceLabel renders a start time for an operator-facing log line.
func sinceLabel(t time.Time, approx bool) string {
	if t.IsZero() {
		return "since unknown"
	}
	label := "since " + clockLabel(t)
	if approx {
		label += ", start approximate, totals include earlier history"
	}
	return label
}

// clockLabel renders an instant the way the operator-facing lines show it:
// local time with the zone, so "when did this start" needs no arithmetic.
func clockLabel(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.Local().Format("2006-01-02 15:04 MST")
}

// Add applies positive deltas to named totals and marks the store dirty. A
// fully-zero call is a cheap no-op that does NOT mark the store dirty, so idle
// nodes never rewrite the state store.
func (lm *lifetimeMetrics) Add(pqeOpens, clasOpens, contractsUp, contractsDeny, proxiesRecov, proxiesLost uint64, billableBytesDelta uint64) {
	lm.AddAll(pqeOpens, clasOpens, contractsUp, contractsDeny, proxiesRecov, proxiesLost, billableBytesDelta, 0)
}

// AddTLSOnly applies a positive delta to the lifetime count of peers served
// without end to end encryption.
func (lm *lifetimeMetrics) AddTLSOnly(peersDelta uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if peersDelta == 0 {
		return
	}
	lm.TLSOnlyPeers += peersDelta
	lm.pending.TLSOnlyPeers += peersDelta
	lm.dirty = true
}

// TLSOnlyTotal returns the lifetime count of peers served without end to end
// encryption.
func (lm *lifetimeMetrics) TLSOnlyTotal() uint64 {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.TLSOnlyPeers
}

// SessionTotals returns the all-time persisted encryption totals in one
// snapshot: sessions opened with post-quantum and classical end to end
// sessions, and peers served and gone with no end to end session.
func (lm *lifetimeMetrics) SessionTotals() (pqe, clas, tlsOnly uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.PQEOpens, lm.ClasOpens, lm.TLSOnlyPeers
}

// AddMoved applies a positive delta to the lifetime moved (total) bytes.
func (lm *lifetimeMetrics) AddMoved(movedBytesDelta uint64) {
	lm.AddAll(0, 0, 0, 0, 0, 0, 0, movedBytesDelta)
}

// AddTraffic applies positive deltas to lifetime billable and moved bytes.
func (lm *lifetimeMetrics) AddTraffic(billableBytesDelta, movedBytesDelta uint64) {
	lm.AddAll(0, 0, 0, 0, 0, 0, billableBytesDelta, movedBytesDelta)
}

// AddAll applies positive deltas to operational and traffic lifetime totals.
func (lm *lifetimeMetrics) AddAll(pqeOpens, clasOpens, contractsUp, contractsDeny, proxiesRecov, proxiesLost, billableBytesDelta, movedBytesDelta uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if pqeOpens|clasOpens|contractsUp|contractsDeny|proxiesRecov|proxiesLost|billableBytesDelta|movedBytesDelta == 0 {
		return
	}
	lm.PQEOpens += pqeOpens
	lm.ClasOpens += clasOpens
	lm.ContractsUp += contractsUp
	lm.ContractsDeny += contractsDeny
	lm.ProxiesRecov += proxiesRecov
	lm.ProxiesLost += proxiesLost
	lm.BillableBytes = saturatingAddUint64(lm.BillableBytes, billableBytesDelta)
	lm.MovedBytes = saturatingAddUint64(lm.MovedBytes, movedBytesDelta)
	lm.pending.add(lifetimeTotals{
		PQEOpens:      pqeOpens,
		ClasOpens:     clasOpens,
		ContractsUp:   contractsUp,
		ContractsDeny: contractsDeny,
		ProxiesRecov:  proxiesRecov,
		ProxiesLost:   proxiesLost,
		BillableBytes: billableBytesDelta,
		MovedBytes:    movedBytesDelta,
	})
	lm.dirty = true
}

// MaybeFlush writes the store to disk if it is dirty and the flush throttle has
// elapsed, or retries incomplete startup recovery or pending journal cleanup.
// Returns whether a write or recovery pass succeeded.
func (lm *lifetimeMetrics) MaybeFlush(now time.Time) bool {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if lm.effectivePathLocked() == "" || (!lm.dirty && !lm.recoveryPending && !lm.cleanupPending) {
		return false
	}
	if !lm.recoveryPending && !lm.lastFlush.IsZero() && now.Sub(lm.lastFlush) < lm.flushEvery {
		return false
	}
	if err := lm.writeLocked(); err != nil {
		return false // keep dirty/recoveryPending; retry next tick
	}
	lm.dirty = false
	lm.lastFlush = now
	return true
}

// initialize runs after the candidate handshake, never at package init.
func (lm *lifetimeMetrics) initialize() {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if lm.effectivePathLocked() != "" && (!lm.initialized || !lm.loaded || lm.recoveryPending) {
		if err := lm.writeLocked(); err != nil {
			lm.recoveryPending = true
			lm.warnStoreErrLocked(err)
		}
	}
}

func (lm *lifetimeMetrics) refresh() {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if lm.effectivePathLocked() != "" {
		if err := lm.writeLocked(); err != nil && !errors.Is(err, errProviderStoreReleased) {
			lm.recoveryPending = true
			lm.warnStoreErrLocked(err)
		}
	}
}

// prepareHandoff persists the current totals to bbolt before the database lock
// is released to the hotswap candidate.
func (lm *lifetimeMetrics) prepareHandoff() error {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if lm.effectivePathLocked() == "" {
		return nil
	}
	if !lm.dirty && !lm.initialized && lm.pending == (lifetimeTotals{}) && lm.journal == nil {
		// Still initialize so we know the authoritative TrafficEpoch before release.
		if err := lm.writeLocked(); err != nil {
			return err
		}
		return nil
	}
	if err := lm.writeLocked(); err != nil {
		return err
	}
	lm.dirty = false
	return nil
}

// FlushErr forces a write (shutdown and hotswap drain paths) and returns any
// persistence error to lifecycle callers.
func (lm *lifetimeMetrics) FlushErr() error {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if (!lm.dirty && !lm.recoveryPending && !lm.cleanupPending && lm.pending == (lifetimeTotals{}) && lm.journal == nil) || lm.effectivePathLocked() == "" {
		return nil
	}
	if err := lm.writeLocked(); err != nil {
		return err
	}
	lm.dirty = false
	return nil
}

// Flush forces a write (shutdown and hotswap drain paths).
func (lm *lifetimeMetrics) Flush() {
	if err := lm.FlushErr(); err != nil {
		lm.mu.Lock()
		lm.warnStoreErrLocked(err)
		lm.mu.Unlock()
	}
}

func (lm *lifetimeMetrics) publishPendingJournalLocked(dir string) error {
	for lm.journal != nil || lm.pending != (lifetimeTotals{}) {
		if lm.journal == nil {
			j, e := newLifetimeJournal(lm.pending, lm.TrafficEpoch)
			if e != nil {
				return e
			}
			lm.journal = &j
			lm.pending = lifetimeTotals{}
		}
		if _, e := publishLifetimeJournal(dir, *lm.journal); e != nil {
			return e
		}
		lm.journal = nil
	}
	return nil
}

// flushForHandoffFallback makes one final write attempt and, if bbolt remains
// unavailable on an initialized store, falls back to publishing an idempotent
// handoff delta file so an in-place successor can still replay the deltas.
func (lm *lifetimeMetrics) flushForHandoffFallback() error {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	path := lm.effectivePathLocked()
	if path == "" || (!lm.dirty && lm.pending == (lifetimeTotals{}) && lm.journal == nil) {
		return nil
	}
	err := lm.writeLocked()
	if err == nil {
		lm.dirty = false
		return nil
	}
	if !lm.initialized {
		return err
	}
	if jerr := lm.publishPendingJournalLocked(filepath.Dir(path)); jerr != nil {
		return errors.Join(err, jerr)
	}
	lm.dirty = false
	return nil
}

// pendingHandoffTraffic reports the traffic a failed final handoff flush
// leaves behind: the totals still waiting for bbolt plus the totals captured
// in an unpublished handoff journal. Counts only, so it is safe in a log line.
func (lm *lifetimeMetrics) pendingHandoffTraffic() (pendingBillable, pendingMoved uint64) {
	if lm == nil {
		return 0, 0
	}
	lm.mu.Lock()
	defer lm.mu.Unlock()
	pendingBillable = lm.pending.BillableBytes
	pendingMoved = lm.pending.MovedBytes
	if lm.journal != nil {
		pendingBillable += lm.journal.Delta.BillableBytes
		pendingMoved += lm.journal.Delta.MovedBytes
	}
	return pendingBillable, pendingMoved
}

// handoffLifetimeBacklog reports what a drain that gives up could not save:
// traffic bytes still pending across both persistence paths and the number of
// client records still waiting. Counts only, never an identity.
func handoffLifetimeBacklog() (billableBytes, movedBytes uint64, clientRecords int) {
	if lifetimeStore != nil {
		billableBytes, movedBytes = lifetimeStore.pendingHandoffTraffic()
	}
	if uniqueClients != nil {
		clientRecords = uniqueClients.pendingClientCount()
	}
	return billableBytes, movedBytes, clientRecords
}

// ResetTraffic zeroes lifetime billed and moved totals and advances the traffic
// reset epoch in bbolt. Untaken handoff traffic is attributed to the new
// epoch. Operational counters (sessions, contracts, proxy transitions) stay.
func (lm *lifetimeMetrics) ResetTraffic() error {
	if lm.foldMu != nil {
		lm.foldMu.Lock()
		defer lm.foldMu.Unlock()
	}
	lm.mu.Lock()
	defer lm.mu.Unlock()
	now := lm.clockNowLocked()
	path := lm.effectivePathLocked()
	if path == "" {
		lm.BillableBytes = 0
		lm.MovedBytes = 0
		lm.pending.BillableBytes = 0
		lm.pending.MovedBytes = 0
		lm.TrafficEpoch++
		lm.MovedSince, lm.MovedSinceApprox = now.UTC(), false
		if lm.resetTrafficBaseline != nil {
			lm.resetTrafficBaseline()
		}
		return nil
	}
	store, err := lm.openStoreLocked()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if !lm.initialized {
		if err := lm.initBboltLocked(store, path, now); err != nil {
			return err
		}
	}
	// Replay any pending handoff deltas before advancing the epoch so
	// operational counters from a draining parent are not lost, and then reset
	// traffic cleanly under the new epoch. Unlink failures on already-applied
	// journals are retried separately rather than blocking epoch advancement.
	applyErr, cleanupErr := replayLifetimeJournals(store, dir, now, lm.warnHandoffLocked, lm.warnCorruptRecordLocked)
	if cleanupErr != nil {
		lm.cleanupPending = true
		lm.warnHandoffLocked("applied lifetime handoff delta could not be removed (will retry): %v", cleanupErr)
	} else {
		lm.cleanupPending = false
	}
	if applyErr != nil {
		return applyErr
	}
	// Apply any retained unpublished handoff journal through its ID-based replay
	// path before zeroing traffic so its operational counters survive reset
	// without double-counting if publication actually succeeded.
	if lm.journal != nil {
		if err := applyLifetimeJournalWithDir(store, dir, *lm.journal, now, lm.warnCorruptRecordLocked); err != nil {
			return err
		}
		lm.journal = nil
	}
	var record lifetimeRecord
	err = updateLifetimeRecord(store, &record, lm.warnCorruptRecordLocked, func(found bool) error {
		if !found && record.Since.IsZero() {
			record.Since = now.UTC()
		}
		record.addOperationalOnly(lm.pending)
		record.BillableBytes = 0
		record.MovedBytes = 0
		record.TrafficEpoch++
		record.MovedSince, record.MovedSinceApprox = now.UTC(), false
		return nil
	})
	if err != nil {
		return err
	}
	lm.pending = lifetimeTotals{}
	lm.initialized = true
	lm.loaded = true
	lm.recoveryPending = false
	lm.dirty = false
	lm.lastFlush = now
	lm.syncFromRecordLocked(record)
	if lm.resetTrafficBaseline != nil {
		lm.resetTrafficBaseline()
	}
	return nil
}

func (lm *lifetimeMetrics) syncFromRecordLocked(record lifetimeRecord) {
	lm.PQEOpens = record.PQEOpens
	lm.ClasOpens = record.ClasOpens
	lm.ContractsUp = record.ContractsUp
	lm.ContractsDeny = record.ContractsDeny
	lm.ProxiesRecov = record.ProxiesRecov
	lm.ProxiesLost = record.ProxiesLost
	lm.TLSOnlyPeers = record.TLSOnlyPeers
	lm.BillableBytes = record.BillableBytes
	lm.MovedBytes = record.MovedBytes
	if !record.Since.IsZero() {
		lm.Since = record.Since
		lm.SinceApprox = record.SinceApprox
	}
	if !record.MovedSince.IsZero() {
		lm.MovedSince = record.MovedSince
		lm.MovedSinceApprox = record.MovedSinceApprox
	}
	lm.TrafficEpoch = record.TrafficEpoch
}

func (lm *lifetimeMetrics) initBboltLocked(store *providerStore, path string, now time.Time) error {
	// Resolve the one-time legacy migration base into a separate value so
	// in-memory pending deltas never leak into the initial bbolt base and
	// failed init attempts stay idempotent.
	migrationBase := lm.legacyBase
	migrationSince := lm.Since
	migrationApprox := lm.SinceApprox
	var base lifetimeRecord
	err := updateLifetimeRecord(store, &base, lm.warnCorruptRecordLocked, func(found bool) error {
		if found {
			return nil
		}
		if lm.useProcessDir {
			legacy, err := lm.readLegacyFileLocked(path)
			if err != nil {
				return fmt.Errorf("read legacy lifetime metrics: %w", err)
			}
			if legacy.found {
				migrationBase = legacy.totals
				if legacy.hasSince {
					migrationSince = legacy.since
					migrationApprox = legacy.sinceApprox
				} else {
					migrationSince = now.UTC()
					migrationApprox = true
				}
			} else {
				migrationBase = lifetimeTotals{}
			}
		}
		if migrationSince.IsZero() {
			migrationSince = now.UTC()
		}
		base.lifetimeTotals = migrationBase
		base.Since = migrationSince
		base.SinceApprox = migrationApprox
		base.TrafficEpoch = lm.TrafficEpoch
		base.MovedSince = now.UTC()
		base.MovedSinceApprox = migrationBase.MovedBytes > 0
		return nil
	})
	if err != nil {
		return err
	}
	lm.initialized = true
	lm.TrafficEpoch = base.TrafficEpoch
	return nil
}

// writeLocked initializes from bbolt (importing legacy JSON at most once when
// absent), replays any handoff deltas, and commits only this process's pending
// deltas inside a single bbolt transaction. When provider_state.db has been
// released to a hotswap successor (errProviderStoreReleased), pending deltas
// are published as an ephemeral idempotent handoff delta file.
func (lm *lifetimeMetrics) writeLocked() error {
	path := lm.effectivePathLocked()
	if path == "" {
		return nil
	}
	now := lm.clockNowLocked()
	dir := filepath.Dir(path)
	store, err := lm.openStoreLocked()
	if errors.Is(err, errProviderStoreReleased) {
		return lm.publishPendingJournalLocked(dir)
	}
	if err != nil {
		return err
	}
	// Initialize before replay: otherwise a handoff delta could create an empty
	// record and skip importing the legacy JSON base.
	if !lm.initialized {
		if err := lm.initBboltLocked(store, path, now); err != nil {
			return err
		}
	}
	applyErr, cleanupErr := replayLifetimeJournals(store, dir, now, lm.warnHandoffLocked, lm.warnCorruptRecordLocked)
	if cleanupErr != nil {
		lm.cleanupPending = true
		lm.warnHandoffLocked("applied lifetime handoff delta could not be removed (will retry): %v", cleanupErr)
	} else {
		lm.cleanupPending = false
	}
	if lm.journal != nil {
		if err := applyLifetimeJournalWithDir(store, dir, *lm.journal, now, lm.warnCorruptRecordLocked); err != nil {
			applyErr = errors.Join(applyErr, err)
		} else {
			lm.journal = nil
		}
	}
	if applyErr != nil {
		// Keep the committed base visible even when an unrelated journal cannot
		// be replayed yet. Refresh from bbolt and layer any unapplied retained
		// journal (by ID) plus local pending deltas without double-counting.
		var record lifetimeRecord
		if found, err := store.load(providerStoreBucketState, lifetimeRecordKey, &record); err == nil && found {
			if lm.journal != nil {
				if _, already := record.Applied[lm.journal.ID]; !already {
					record.lifetimeTotals.add(lm.journal.Delta)
				} else {
					lm.journal = nil
				}
			}
			record.lifetimeTotals.add(lm.pending)
			lm.syncFromRecordLocked(record)
			lm.loaded = true
		}
		lm.recoveryPending = true
		return applyErr
	}
	var record lifetimeRecord
	err = updateLifetimeRecord(store, &record, lm.warnCorruptRecordLocked, func(found bool) error {
		if !found {
			if lm.Since.IsZero() {
				record.Since = now.UTC()
			} else {
				record.Since = lm.Since
			}
			record.SinceApprox = lm.SinceApprox
			record.MovedSince, record.MovedSinceApprox = lm.MovedSince, lm.MovedSinceApprox
		} else if record.TrafficEpoch == lm.TrafficEpoch {
			// Within one traffic epoch the totals only rise. A record that
			// comes back lower from a restore, a hand edit or a lagging writer
			// is floored to what this process has already committed, so a
			// write cannot roll the totals back. A different epoch is a reset
			// that already happened, and it stays authoritative.
			committedBillable := subtractCounterDelta(lm.BillableBytes, lm.pending.BillableBytes)
			committedMoved := subtractCounterDelta(lm.MovedBytes, lm.pending.MovedBytes)
			if record.BillableBytes < committedBillable {
				record.BillableBytes = committedBillable
			}
			if record.MovedBytes < committedMoved {
				record.MovedBytes = committedMoved
			}
		}
		// A record with no moved start predates the field, or an older build
		// rewrote it away. Its moved bytes cannot be dated, so pin now and
		// say so. A record with none starts its counter here, exactly.
		if record.MovedSince.IsZero() {
			record.MovedSince = now.UTC()
			record.MovedSinceApprox = record.MovedBytes > 0
		}
		record.lifetimeTotals.add(lm.pending)
		return nil
	})
	if err != nil {
		return err
	}
	lm.pending = lifetimeTotals{}
	lm.initialized = true
	lm.loaded = true
	lm.recoveryPending = false
	lm.syncFromRecordLocked(record)
	return nil
}

// Snapshot returns a copy of the current totals for the scrape and the line.
func (lm *lifetimeMetrics) Snapshot() (pqe, clas, up, deny, recov, lost, bytes uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.PQEOpens, lm.ClasOpens, lm.ContractsUp, lm.ContractsDeny,
		lm.ProxiesRecov, lm.ProxiesLost, lm.BillableBytes
}

// TrafficTotals returns lifetime billable and moved (total) bytes.
func (lm *lifetimeMetrics) TrafficTotals() (billable, moved uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.BillableBytes, lm.MovedBytes
}

// lifetimeStore is the process's all-time counter store. hotswap.go flushes it
// at the handoff points that bypass normal shutdown; the collector flushes it
// on shutdown and on its throttle; the scrape and node snapshot read it.
var lifetimeStore = newProcessLifetimeMetrics()

func init() { metricsSeamLifetime = lifetimeSeamSnapshot }

// lifetimeSeamSnapshot exposes the persisted totals and the start to the
// scrape (urnet_lifetime_* and the two start gauges).
func lifetimeSeamSnapshot() *seamLifetime {
	if lifetimeStore == nil {
		return nil
	}
	pqe, clas, up, _, recov, lost, bill := lifetimeStore.Snapshot()
	since, approx := lifetimeStore.Started()
	return &seamLifetime{
		SessionsPQE:       pqe,
		SessionsClas:      clas,
		PeersTLSOnly:      lifetimeStore.TLSOnlyTotal(),
		ContractsAcquired: up,
		ProxiesRecovered:  recov,
		ProxiesLost:       lost,
		BillableBytes:     bill,
		Since:             since,
		SinceApprox:       approx,
	}
}

// noteHealthReportForLifetime feeds the store with the proxies lost and
// recovered since the last report. The health snapshot writer is the exclusive
// consumer of the report, so each event is counted exactly once here. A proxy
// that never connected was not lost.
func noteHealthReportForLifetime(report proxyHealthReport) {
	lifetimeFedRecovery.Lock()
	recovered := max(report.LifetimeRecovered-lifetimeFedRecovery.recovered, 0)
	lost := max(report.LifetimeLost-lifetimeFedRecovery.lost, 0)
	lifetimeFedRecovery.recovered, lifetimeFedRecovery.lost = report.LifetimeRecovered, report.LifetimeLost
	lifetimeFedRecovery.Unlock()
	lifetimeStore.Add(0, 0, 0, 0, uint64(recovered), uint64(lost), 0)
}

// lifetimeFedRecovery is the report totals the store already has.
var lifetimeFedRecovery struct {
	sync.Mutex
	recovered, lost int
}

// lifetimeDepartedTTL is how long a departed identity's traffic baseline is
// remembered, so a proxy bouncing within the window resumes against its own
// history instead of re-counting everything it ever carried.
const lifetimeDepartedTTL = 24 * time.Hour

// lifetimeTrafficBaseline tracks per-direction cumulative readings so summing
// Rx and Tx cannot wrap uint64 before subtracting the previous baseline.
type lifetimeTrafficBaseline struct {
	billableRx uint64
	billableTx uint64
	movedRx    uint64
	movedTx    uint64
}

func readLifetimeTrafficBaseline(p *bandwidth.ProxyBandwidth) lifetimeTrafficBaseline {
	return lifetimeTrafficBaseline{
		billableRx: p.BillableRx.Load(),
		billableTx: p.BillableTx.Load(),
		movedRx:    p.TotalRx.Load(),
		movedTx:    p.TotalTx.Load(),
	}
}

func subtractCounterDelta(cur, base uint64) uint64 {
	if cur < base {
		return 0
	}
	return cur - base
}

func saturatingAddUint64(a, b uint64) uint64 {
	sum, carry := bits.Add64(a, b, 0)
	if carry != 0 {
		return ^uint64(0)
	}
	return sum
}

func (b lifetimeTrafficBaseline) deltaFrom(base lifetimeTrafficBaseline) (billable, moved uint64) {
	billable = saturatingAddUint64(
		subtractCounterDelta(b.billableRx, base.billableRx),
		subtractCounterDelta(b.billableTx, base.billableTx),
	)
	moved = saturatingAddUint64(
		subtractCounterDelta(b.movedRx, base.movedRx),
		subtractCounterDelta(b.movedTx, base.movedTx),
	)
	return billable, moved
}

func (b *lifetimeTrafficBaseline) addSaturating(d lifetimeTrafficBaseline) {
	b.billableRx = saturatingAddUint64(b.billableRx, d.billableRx)
	b.billableTx = saturatingAddUint64(b.billableTx, d.billableTx)
	b.movedRx = saturatingAddUint64(b.movedRx, d.movedRx)
	b.movedTx = saturatingAddUint64(b.movedTx, d.movedTx)
}

func (b lifetimeTrafficBaseline) isZero() bool {
	return b.billableRx == 0 && b.billableTx == 0 && b.movedRx == 0 && b.movedTx == 0
}

type lifetimeDepartedBaseline struct {
	baseline lifetimeTrafficBaseline
	left     time.Time
}

// lifetimeBillableFlip tracks the previous cumulative billable and moved byte
// readings per identity and turns the live counters into deltas. Per identity,
// not one running total: a proxy that joins mid-run arrives with its own
// history, and a single total would count all of it as fresh traffic.
type lifetimeBillableFlip struct {
	prev     map[string]lifetimeTrafficBaseline
	departed map[string]lifetimeDepartedBaseline
	retired  map[*bandwidth.ProxyBandwidth]lifetimeTrafficBaseline
}

func newLifetimeBillableFlip() *lifetimeBillableFlip {
	return &lifetimeBillableFlip{
		prev:     map[string]lifetimeTrafficBaseline{},
		departed: map[string]lifetimeDepartedBaseline{},
		retired:  map[*bandwidth.ProxyBandwidth]lifetimeTrafficBaseline{},
	}
}

// fold returns the billable bytes every live identity added since the previous
// fold. Kept for callers and tests that only assert billable bytes.
func (f *lifetimeBillableFlip) fold(bw map[string]*bandwidth.ProxyBandwidth, now time.Time) uint64 {
	billable, _ := f.foldTraffic(bw, now)
	return billable
}

// foldTraffic returns the billable and moved bytes every live identity added
// since the previous fold. A first sighting is a baseline and adds nothing; a
// reset counter adds nothing; a departed identity's baseline is kept for
// lifetimeDepartedTTL.
func (f *lifetimeBillableFlip) foldTraffic(bw map[string]*bandwidth.ProxyBandwidth, now time.Time) (billableSum, movedSum uint64) {
	for p, base := range f.retired {
		cur := readLifetimeTrafficBaseline(p)
		bd, md := cur.deltaFrom(base)
		billableSum = saturatingAddUint64(billableSum, bd)
		movedSum = saturatingAddUint64(movedSum, md)
		f.retired[p] = cur
	}
	for key, p := range bw {
		if p == nil {
			continue
		}
		cur := readLifetimeTrafficBaseline(p)
		base, seen := f.prev[key]
		if !seen {
			if dep, was := f.departed[key]; was && now.Sub(dep.left) < lifetimeDepartedTTL {
				base, seen = dep.baseline, true
			}
		}
		delete(f.departed, key)
		if seen {
			bd, md := cur.deltaFrom(base)
			billableSum = saturatingAddUint64(billableSum, bd)
			movedSum = saturatingAddUint64(movedSum, md)
		}
		f.prev[key] = cur
	}
	// Move baselines of departed identities into the tombstone map.
	for key := range f.prev {
		if _, live := bw[key]; !live {
			f.departed[key] = lifetimeDepartedBaseline{baseline: f.prev[key], left: now}
			delete(f.prev, key)
		}
	}
	// Expire stale tombstones so the map stays bounded under churn.
	for key, dep := range f.departed {
		if now.Sub(dep.left) >= lifetimeDepartedTTL {
			delete(f.departed, key)
		}
	}
	return billableSum, movedSum
}

// foldSingle folds one identity's current counters against its baseline without
// expiring other identities. Used when a slot tears down before unpublishing so
// final bytes are captured once under lifetimeFoldMu.
func (f *lifetimeBillableFlip) foldSingle(key string, p *bandwidth.ProxyBandwidth, now time.Time) (billableDelta, movedDelta uint64) {
	if key == "" || p == nil {
		return 0, 0
	}
	cur := readLifetimeTrafficBaseline(p)
	base, seen := f.prev[key]
	if !seen {
		if dep, was := f.departed[key]; was && now.Sub(dep.left) < lifetimeDepartedTTL {
			base, seen = dep.baseline, true
		}
	}
	delete(f.departed, key)
	if seen {
		billableDelta, movedDelta = cur.deltaFrom(base)
	}
	f.prev[key] = cur
	return billableDelta, movedDelta
}

// advance raises an identity's existing baseline by bytes imported into its
// live counters, without emitting them, so the next fold counts only traffic
// that arrived after the import. It follows the baseline wherever it lives: the
// live map, or the tombstone a bouncing identity resumes from. With neither,
// the next sighting is a baseline and adds nothing, so nothing is advanced.
func (f *lifetimeBillableFlip) advance(key string, delta lifetimeTrafficBaseline) bool {
	if base, ok := f.prev[key]; ok {
		base.addSaturating(delta)
		f.prev[key] = base
		return true
	}
	if dep, ok := f.departed[key]; ok {
		dep.baseline.addSaturating(delta)
		f.departed[key] = dep
		return true
	}
	return false
}

// reanchor resets baselines to current live counters without emitting a delta,
// used right after ResetTraffic so pre-reset bytes are not folded on the next tick.
func (f *lifetimeBillableFlip) reanchor(bw map[string]*bandwidth.ProxyBandwidth, now time.Time) {
	_, _ = f.foldTraffic(bw, now)
	clear(f.departed)
}

// lifetimeDelta is the reset-guarded counter delta: a counter that went
// backwards counts nothing for the tick and becomes the new baseline.
func lifetimeDelta(cur uint64, prev *uint64) uint64 {
	var d uint64
	if cur >= *prev {
		d = cur - *prev
	}
	*prev = cur
	return d
}

// lifetimeFoldCursor is where the last fold left the scrape-seam counters
// (the deltas' high-water mark). Those are process-lifetime values, so a
// supervised restart of the collector that began again from zero would fold
// their whole running total into the persisted all-time store a second time.
// Resuming from the cursor keeps the fold monotonic across restarts; in a fresh
// process the cursor is unset, which is exactly the old zero start.
var lifetimeFoldCursor = &lifetimeFoldCursorState{}

type lifetimeFoldCursorState struct {
	mu            sync.Mutex
	set           bool
	pqe, clas, up uint64
	tlsOnly       uint64
}

func (c *lifetimeFoldCursorState) load() (pqe, clas, up, tlsOnly uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pqe, c.clas, c.up, c.tlsOnly, c.set
}

func (c *lifetimeFoldCursorState) store(pqe, clas, up, tlsOnly uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pqe, c.clas, c.up, c.tlsOnly, c.set = pqe, clas, up, tlsOnly, true
}

// lifetimeBillableBaselines is the collector's per-identity traffic baseline,
// hoisted out of runLifetimeCollector so it survives a supervised restart.
// lifetimeFoldMu serializes folds between the periodic collector and hotswap
// handoff/drain flush points so no delta can be double-folded or raced.
var (
	lifetimeFoldMu            sync.Mutex
	lifetimeBillableBaselines = newLifetimeBillableFlip()
)

// lifetimeBandwidthSnapshot gathers every live slot's bandwidth counter: all
// published proxy slots plus the direct slot (index 0) from controlRuntime,
// deduplicated by counter pointer so no slot is ever double-counted.
func lifetimeBandwidthSnapshot() map[string]*bandwidth.ProxyBandwidth {
	earn := proxyEarnBandwidthSnapshot()
	seen := make(map[*bandwidth.ProxyBandwidth]struct{}, len(earn)+1)
	out := make(map[string]*bandwidth.ProxyBandwidth, len(earn)+1)
	for key, bw := range earn {
		if bw == nil {
			continue
		}
		out[key] = bw
		seen[bw] = struct{}{}
	}
	if reg := controlRuntime.bandwidthSnapshot(); reg != nil {
		if direct, ok := reg[0]; ok && direct != nil {
			if _, dup := seen[direct]; !dup {
				out["direct:0"] = direct
			}
		}
	}
	return out
}

func reanchorLifetimeTrafficBaselinesLocked(now time.Time) {
	lifetimeBillableBaselines.reanchor(lifetimeBandwidthSnapshot(), now)
}

// advanceLifetimeTrafficBaselinesLocked raises the baselines of the slots whose
// counters metrics counter catch-up just raised, by exactly what it imported.
// The parent's drain bytes then reach the next fold as no new traffic, while
// traffic that arrived after the last fold still does.
// Caller must hold lifetimeFoldMu.
func advanceLifetimeTrafficBaselinesLocked(imported map[*bandwidth.ProxyBandwidth]lifetimeTrafficBaseline) {
	if len(imported) == 0 {
		return
	}
	for key, bw := range lifetimeBandwidthSnapshot() {
		delta, ok := imported[bw]
		if !ok {
			continue
		}
		lifetimeBillableBaselines.advance(key, delta)
	}
}

func reanchorLifetimeTrafficBaselines(now time.Time) {
	lifetimeFoldMu.Lock()
	defer lifetimeFoldMu.Unlock()
	reanchorLifetimeTrafficBaselinesLocked(now)
}

// foldLifetimeSlotTraffic folds a single slot's final traffic delta under
// lifetimeFoldMu before the slot unpublishes its bandwidth pointer, preventing
// both lost post-release bytes and double-counting with periodic folds.
func foldLifetimeSlotTraffic(key string, bw *bandwidth.ProxyBandwidth, now time.Time) {
	if key == "" || bw == nil || lifetimeStore == nil {
		return
	}
	lifetimeFoldMu.Lock()
	defer lifetimeFoldMu.Unlock()
	billable, moved := lifetimeBillableBaselines.foldSingle(key, bw, now)
	if billable != 0 || moved != 0 {
		lifetimeStore.AddTraffic(billable, moved)
	}
}

// foldLifetimeCountersNow folds any live counter growth since the last tick
// into lifetimeStore. Safe to call concurrently with runLifetimeCollector
// (for example right before hotswap handoff or at the end of parent drain).
func foldLifetimeCountersNow(now time.Time) {
	lifetimeFoldMu.Lock()
	defer lifetimeFoldMu.Unlock()
	var prevPQE, prevClas, prevUp, prevTLSOnly uint64
	if pqe, clas, up, tlsOnly, ok := lifetimeFoldCursor.load(); ok {
		prevPQE, prevClas, prevUp, prevTLSOnly = pqe, clas, up, tlsOnly
	}
	var pqeDelta, clasDelta, tlsOnlyDelta uint64
	if metricsSeamSessions != nil {
		if pq := metricsSeamSessions(); pq != nil {
			pqeDelta = lifetimeDelta(nonNegativeUint64(pq.PQELifetime), &prevPQE)
			clasDelta = lifetimeDelta(nonNegativeUint64(pq.ClasLifetime), &prevClas)
			tlsOnlyDelta = lifetimeDelta(nonNegativeUint64(pq.TLSOnlyLifetime), &prevTLSOnly)
		}
	}
	var upDelta uint64
	if metricsSeamContracts != nil {
		if contracts := metricsSeamContracts(); contracts != nil {
			upDelta = lifetimeDelta(nonNegativeUint64(contracts.Acquired), &prevUp)
		}
	}
	billable, moved := lifetimeBillableBaselines.foldTraffic(lifetimeBandwidthSnapshot(), now)
	lifetimeFoldCursor.store(prevPQE, prevClas, prevUp, prevTLSOnly)
	lifetimeStore.AddAll(pqeDelta, clasDelta, upDelta, 0, 0, 0, billable, moved)
	lifetimeStore.AddTLSOnly(tlsOnlyDelta)
}

// lifetimeCollector is one collector run's state: the previous all-time totals
// behind the dated log line. The high-water marks live in lifetimeFoldCursor
// and lifetimeBillableBaselines under lifetimeFoldMu so periodic ticks and
// hotswap flushes share one monotonic fold.
type lifetimeCollector struct {
	prevA1, prevA2, prevA3, prevA5, prevA6, prevA7 uint64
	prevTLSOnly                                    uint64
	lastLog                                        time.Time
}

func newLifetimeCollector() *lifetimeCollector {
	return &lifetimeCollector{}
}

const lifetimeCollectorInterval = 10 * time.Second

// tick folds one interval of live counters into the all-time store and emits
// the dated line when the totals moved.
func (c *lifetimeCollector) tick(now time.Time) {
	foldLifetimeCountersNow(now)
	lifetimeStore.MaybeFlush(now)
	if uniqueClients != nil {
		uniqueClients.MaybeFlush(now)
	}
	// Error counts share the tick and its throttle. A failure event is rare, so
	// waiting up to one flush interval costs nothing; the shutdown, hotswap and
	// fatal exit paths flush unconditionally. The store loads on first use and
	// both the accessor and MaybeFlush tolerate a nil store, so a collector that
	// starts before the store exists cannot panic the loop.
	persistentErrorStore().MaybeFlush(now)

	a1, a2, a3, _, a5, a6, a7 := lifetimeStore.Snapshot()
	tlsOnly := lifetimeStore.TLSOnlyTotal()
	// The store's denied total is not compared or printed: the miner has no
	// denial source, so it never moves and a constant denied=0 on the line
	// would read as "nothing was refused" instead of "not measured".
	if a1 != c.prevA1 || a2 != c.prevA2 || a3 != c.prevA3 ||
		a5 != c.prevA5 || a6 != c.prevA6 || a7 != c.prevA7 || tlsOnly != c.prevTLSOnly {
		if a1|a2|a3|a5|a6|a7|tlsOnly != 0 && (c.lastLog.IsZero() || now.Sub(c.lastLog) >= earnCheckInterval) {
			since, approx := lifetimeStore.Started()
			tlog("♾️⚖️ [lifetime] all-time (%s): post-quantum=%d classical=%d tls-only=%d contracts_acquired=%d proxies_recovered=%d lost=%d billable_total=%s\n",
				sinceLabel(since, approx),
				a1, a2, tlsOnly, a3, a5, a6, formatBytes(a7))
			c.lastLog = now
		}
		c.prevA1, c.prevA2, c.prevA3, c.prevA5, c.prevA6, c.prevA7 = a1, a2, a3, a5, a6, a7
		c.prevTLSOnly = tlsOnly
	}
}

// initializeLifetimeStores loads persisted lifetime traffic and unique-client
// state from bbolt (and migrates any legacy JSON / pending handoff deltas).
// Must only run once this process owns provider_state.db (after candidate
// TAKEOVER on hotswap).
func initializeLifetimeStores() {
	if lifetimeStore != nil {
		lifetimeStore.initialize()
	}
	if uniqueClients != nil {
		uniqueClients.initialize()
	}
}

// refreshLifetimeStores replays any handoff deltas published by a draining
// hotswap parent and refreshes in-memory snapshots from bbolt.
func refreshLifetimeStores() {
	if lifetimeStore != nil {
		lifetimeStore.refresh()
	}
	if uniqueClients != nil {
		uniqueClients.refresh()
	}
}

// prepareLifetimeHandoff folds live counters and commits both lifetime traffic
// and unique clients to bbolt right before provider_state.db is released to a
// hotswap candidate.
func prepareLifetimeHandoff() error {
	foldLifetimeCountersNow(time.Now())
	var errs []error
	if lifetimeStore != nil {
		if err := lifetimeStore.prepareHandoff(); err != nil {
			errs = append(errs, err)
		}
	}
	if uniqueClients != nil {
		if err := uniqueClients.prepareHandoff(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Bounded retry knobs for flushLifetimeForHandoff; package vars so tests can shorten them.
var (
	lifetimeHandoffFlushRetry   = 200 * time.Millisecond
	lifetimeHandoffFlushTimeout = 5 * time.Second
)

// flushLifetimeForHandoff folds final live counters and flushes both stores at
// the end of a hotswap parent drain or right before an in-place Docker execve,
// retrying transient failures up to lifetimeHandoffFlushTimeout and attempting
// a durable handoff-journal fallback before returning any remaining error.
func flushLifetimeForHandoff() error {
	foldLifetimeCountersNow(time.Now())
	deadline := time.Now().Add(lifetimeHandoffFlushTimeout)
	var trafficErr, clientsErr error
	for {
		trafficErr = nil
		if lifetimeStore != nil {
			trafficErr = lifetimeStore.FlushErr()
		}
		clientsErr = nil
		if uniqueClients != nil {
			clientsErr = uniqueClients.FlushErr()
		}
		if trafficErr == nil && clientsErr == nil {
			return nil
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		wait := lifetimeHandoffFlushRetry
		if rem < wait {
			wait = rem
		}
		time.Sleep(wait)
	}
	if trafficErr != nil && lifetimeStore != nil {
		trafficErr = lifetimeStore.flushForHandoffFallback()
	}
	if clientsErr != nil && uniqueClients != nil {
		clientsErr = uniqueClients.flushForHandoffFallback()
	}
	return errors.Join(trafficErr, clientsErr)
}

// runLifetimeCollector folds live counters into the bbolt-backed lifetime store,
// flushes traffic and unique clients on their throttles, and emits the dated
// all-time line when something moved.
func runLifetimeCollector(ctx context.Context) {
	initializeLifetimeStores()
	c := newLifetimeCollector()

	ticker := time.NewTicker(lifetimeCollectorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			foldLifetimeCountersNow(time.Now())
			lifetimeStore.Flush()
			if uniqueClients != nil {
				uniqueClients.Flush()
			}
			return
		case now := <-ticker.C:
			c.tick(now)
		}
	}
}

// nonNegativeUint64 clamps a signed counter (the seam's int64 shape) before it
// enters the unsigned lifetime totals.
func nonNegativeUint64(v int64) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}
