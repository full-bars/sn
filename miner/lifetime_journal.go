package miner

// lifetime_journal.go holds the bbolt record schema for lifetime traffic and
// operational counters, plus the ephemeral idempotent handoff delta files used
// ONLY when a draining hotswap parent has already released provider_state.db
// to its successor (errProviderStoreReleased).
//
// Authoritative persistence lives exclusively in provider_state.db (bbolt).
// Outside hotswap drain, no delta files are written; on startup and after
// drain, any pending handoff delta files (or draft delta files left on disk
// from an older build) are replayed transactionally into bbolt and deleted.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/urfoundation/sn/internal/durablesync"
)

const (
	lifetimeRecordKey            = providerStoreKeyLifetimeMetrics
	lifetimeJournalPrefix        = "lifetime-delta-"
	lifetimeClientsJournalPrefix = "lifetime-clients-delta-"

	// lifetimeAppliedTTL bounds how long a replayed handoff delta ID is kept
	// for deduplication. It outlives any hotswap drain (60s) and crash-before-
	// delete window while keeping the bbolt record strictly bounded.
	// lifetimeAppliedRetryWindow keeps recently applied IDs immune to cap
	// eviction while a draining parent may still retry an ambiguous publish.
	lifetimeAppliedTTL         = 24 * time.Hour
	lifetimeAppliedRetryWindow = 5 * time.Minute
	lifetimeAppliedMax         = 256
)

// lifetimeJournalRemove and lifetimeJournalReadFile are package variables so
// tests can inject deterministic file I/O failures without relying on OS permissions.
var (
	lifetimeJournalSyncDir  = durablesync.SyncDir
	lifetimeJournalRemove   = os.Remove
	lifetimeJournalReadFile = os.ReadFile
)

type lifetimeTotals struct {
	PQEOpens      uint64 `json:"pqe_opens"`
	ClasOpens     uint64 `json:"clas_opens"`
	ContractsUp   uint64 `json:"contracts_acquired"`
	ContractsDeny uint64 `json:"contracts_denied"`
	ProxiesRecov  uint64 `json:"proxies_recovered"`
	ProxiesLost   uint64 `json:"proxies_lost"`
	BillableBytes uint64 `json:"billable_bytes"`
	MovedBytes    uint64 `json:"moved_bytes"`
	// TLSOnlyPeers counts peers served without end to end encryption
	TLSOnlyPeers uint64 `json:"tls_only_peers,omitempty"`
}

func (t *lifetimeTotals) add(d lifetimeTotals) {
	t.PQEOpens += d.PQEOpens
	t.ClasOpens += d.ClasOpens
	t.ContractsUp += d.ContractsUp
	t.ContractsDeny += d.ContractsDeny
	t.ProxiesRecov += d.ProxiesRecov
	t.ProxiesLost += d.ProxiesLost
	t.TLSOnlyPeers += d.TLSOnlyPeers
	// The traffic fold saturates these two, so a replayed delta must too or a
	// total near the ceiling wraps to a small value on one path only.
	t.BillableBytes = saturatingAddUint64(t.BillableBytes, d.BillableBytes)
	t.MovedBytes = saturatingAddUint64(t.MovedBytes, d.MovedBytes)
}

func (t *lifetimeTotals) addOperationalOnly(d lifetimeTotals) {
	t.PQEOpens += d.PQEOpens
	t.ClasOpens += d.ClasOpens
	t.ContractsUp += d.ContractsUp
	t.ContractsDeny += d.ContractsDeny
	t.ProxiesRecov += d.ProxiesRecov
	t.ProxiesLost += d.ProxiesLost
	t.TLSOnlyPeers += d.TLSOnlyPeers
}

// lifetimeAppliedMap tracks replayed handoff delta IDs -> applied unix time.
// It also decodes the legacy map[string]bool shape from early draft builds.
type lifetimeAppliedMap map[string]int64

func (m *lifetimeAppliedMap) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*m = nil
		return nil
	}
	var tsMap map[string]int64
	if err := json.Unmarshal(data, &tsMap); err == nil {
		*m = tsMap
		return nil
	}
	var boolMap map[string]bool
	if err := json.Unmarshal(data, &boolMap); err == nil {
		out := make(lifetimeAppliedMap, len(boolMap))
		for k, v := range boolMap {
			if v {
				out[k] = 1
			}
		}
		*m = out
		return nil
	}
	return errors.New("invalid applied id map")
}

func parseHandoffJournalFilename(name, prefix string) (string, bool) {
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
		return "", false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")
	if !validHandoffID(id) {
		return "", false
	}
	return id, true
}

// presentHandoffIDs lists handoff delta IDs still present on disk in dir.
// ok is false when dir is unset or cannot be read; callers must skip pruning
// in that case rather than risking eviction of a still-replayable marker.
func presentHandoffIDs(dir, prefix string) (pinned map[string]struct{}, ok bool) {
	if dir == "" {
		return nil, false
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true
	}
	if err != nil {
		return nil, false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if id, valid := parseHandoffJournalFilename(entry.Name(), prefix); valid {
			if pinned == nil {
				pinned = make(map[string]struct{})
			}
			pinned[id] = struct{}{}
		}
	}
	// The listing may omit an unlinked journal only after the unlink is durable.
	if err := lifetimeJournalSyncDir(dir); err != nil {
		return pinned, false
	}
	return pinned, true
}

func pruneLifetimeApplied(applied lifetimeAppliedMap, now time.Time, pinned map[string]struct{}) lifetimeAppliedMap {
	if len(applied) == 0 {
		return nil
	}
	nowUnix := now.Unix()
	cutoff := now.Add(-lifetimeAppliedTTL).Unix()
	retryCutoff := now.Add(-lifetimeAppliedRetryWindow).Unix()
	for id, ts := range applied {
		if ts <= 1 {
			// Legacy boolean marker: stamp once so it expires after TTL.
			applied[id] = nowUnix
			continue
		}
		if _, keep := pinned[id]; keep {
			continue
		}
		if ts < cutoff {
			delete(applied, id)
		}
	}
	if len(applied) <= lifetimeAppliedMax {
		if len(applied) == 0 {
			return nil
		}
		return applied
	}
	type item struct {
		id string
		ts int64
	}
	evictable := make([]item, 0, len(applied))
	for id, ts := range applied {
		if _, keep := pinned[id]; keep {
			continue
		}
		if ts >= retryCutoff {
			continue
		}
		evictable = append(evictable, item{id: id, ts: ts})
	}
	if len(evictable) > 0 {
		sort.Slice(evictable, func(i, j int) bool {
			if evictable[i].ts != evictable[j].ts {
				return evictable[i].ts < evictable[j].ts
			}
			return evictable[i].id < evictable[j].id
		})
		drop := len(applied) - lifetimeAppliedMax
		if drop > len(evictable) {
			drop = len(evictable)
		}
		for i := 0; i < drop; i++ {
			delete(applied, evictable[i].id)
		}
	}
	if len(applied) == 0 {
		return nil
	}
	return applied
}

type lifetimeRecord struct {
	lifetimeTotals
	Since        time.Time `json:"since"`
	SinceApprox  bool      `json:"since_approx,omitempty"`
	TrafficEpoch uint64    `json:"traffic_epoch,omitempty"`
	// MovedSince and MovedSinceApprox date the moved total alone.
	MovedSince       time.Time          `json:"moved_since,omitempty"`
	MovedSinceApprox bool               `json:"moved_since_approx,omitempty"`
	Applied          lifetimeAppliedMap `json:"applied,omitempty"`
}

type lifetimeJournal struct {
	Version      int            `json:"version"`
	ID           string         `json:"id"`
	TrafficEpoch uint64         `json:"traffic_epoch,omitempty"`
	Delta        lifetimeTotals `json:"delta"`
}

func validHandoffID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func newHandoffID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

// updateLifetimeRecord updates state/lifetime_metrics in bbolt. If the stored
// value is corrupt JSON (providerStoreDecodeError), it warns once through
// warnCorrupt and resets the record to zero inside the same write path so a
// corrupt record never blocks startup or future commits.
func updateLifetimeRecord(store *providerStore, out *lifetimeRecord, warnCorrupt func(error), mutate func(found bool) error) error {
	*out = lifetimeRecord{}
	err := store.updateJSON(providerStoreBucketState, lifetimeRecordKey, out, mutate)
	var decodeErr *providerStoreDecodeError
	if !errors.As(err, &decodeErr) {
		return err
	}
	if warnCorrupt != nil {
		warnCorrupt(err)
	}
	if delErr := store.delete(providerStoreBucketState, lifetimeRecordKey); delErr != nil {
		return delErr
	}
	*out = lifetimeRecord{}
	return store.updateJSON(providerStoreBucketState, lifetimeRecordKey, out, mutate)
}

// applyLifetimeJournal commits the delta and its deduplication marker in one
// transaction. A crash before deleting the handoff file replays as a no-op.
// Unseen traffic is attributed to the current epoch, including any untaken
// interval that began before a reset.
func applyLifetimeJournal(store *providerStore, j lifetimeJournal, now time.Time, warnCorrupt func(error)) error {
	return applyLifetimeJournalWithPinned(store, j, now, nil, false, warnCorrupt)
}

func applyLifetimeJournalWithDir(store *providerStore, dir string, j lifetimeJournal, now time.Time, warnCorrupt func(error)) error {
	pinned, canPrune := presentHandoffIDs(dir, lifetimeJournalPrefix)
	return applyLifetimeJournalWithPinned(store, j, now, pinned, canPrune, warnCorrupt)
}

func applyLifetimeJournalWithPinned(store *providerStore, j lifetimeJournal, now time.Time, pinned map[string]struct{}, canPrune bool, warnCorrupt func(error)) error {
	if j.Version != 1 || !validHandoffID(j.ID) {
		return errors.New("invalid lifetime handoff delta")
	}
	if now.IsZero() {
		now = time.Now()
	}
	var record lifetimeRecord
	return updateLifetimeRecord(store, &record, warnCorrupt, func(found bool) error {
		if !found && record.Since.IsZero() {
			record.Since = now.UTC()
			record.MovedSince = now.UTC()
		}
		if record.Applied == nil {
			record.Applied = make(lifetimeAppliedMap)
		}
		if _, already := record.Applied[j.ID]; already {
			return nil
		}
		record.lifetimeTotals.add(j.Delta)
		record.Applied[j.ID] = now.Unix()
		if canPrune {
			record.Applied = pruneLifetimeApplied(record.Applied, now, pinned)
		}
		return nil
	})
}

func newLifetimeJournal(delta lifetimeTotals, trafficEpoch uint64) (lifetimeJournal, error) {
	id, err := newHandoffID()
	if err != nil {
		return lifetimeJournal{}, err
	}
	return lifetimeJournal{
		Version:      1,
		ID:           id,
		TrafficEpoch: trafficEpoch,
		Delta:        delta,
	}, nil
}

// publishHandoffFile atomically publishes payload to filepath.Join(dir, name)
// using a synced temp file and durable rename. Callers retain the same
// immutable ID across retries in case rename succeeded before a dir-sync error.
func publishHandoffFile(dir, prefix, id string, payload any) (string, error) {
	if !validHandoffID(id) {
		return "", errors.New("invalid handoff delta id")
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".tmp-"+prefix)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	name := filepath.Join(dir, prefix+id+".json")
	if err == nil {
		err = providerStoreDurableRename(f.Name(), name)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return name, nil
}

// publishLifetimeJournal publishes an immutable traffic handoff delta file.
func publishLifetimeJournal(dir string, j lifetimeJournal) (string, error) {
	if j.Version != 1 || !validHandoffID(j.ID) {
		return "", errors.New("invalid lifetime handoff delta")
	}
	return publishHandoffFile(dir, lifetimeJournalPrefix, j.ID, j)
}

// quarantineCorruptLifetimeFile moves an unreadable or invalid handoff delta
// file aside so it is preserved for inspection without blocking future bbolt
// commits or hotswaps.
func quarantineCorruptLifetimeFile(path string, warn func(string, ...any), reason error) {
	dst := path + ".corrupt"
	if renameErr := os.Rename(path, dst); renameErr != nil {
		if warn != nil {
			warn("corrupt lifetime handoff file %s (%v); could not quarantine: %v", filepath.Base(path), reason, renameErr)
		}
		return
	}
	if warn != nil {
		warn("corrupt lifetime handoff file %s (%v); moved to %s", filepath.Base(path), reason, filepath.Base(dst))
	}
}

// replayLifetimeJournals replays any pending traffic handoff delta files (and
// migrates any draft lifetime-delta-*.json files) into bbolt. Corrupt files
// are quarantined with a single warning rather than blocking valid commits.
// Read/apply errors are returned separately from post-commit unlink errors so
// an already-applied journal that cannot be removed does not block new commits
// or resets while its replay marker remains pinned on disk.
func replayLifetimeJournals(store *providerStore, dir string, now time.Time, warn func(string, ...any), warnCorrupt func(error)) (applyErr, cleanupErr error) {
	if dir == "" {
		return nil, nil
	}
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
		if id, ok := parseHandoffJournalFilename(entry.Name(), lifetimeJournalPrefix); ok {
			pinned[id] = struct{}{}
		}
	}
	var applyFailures []error
	var cleanupFailures []error
	// Sync after the listing so every absence in that snapshot is durable.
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
		if _, ok := parseHandoffJournalFilename(name, lifetimeJournalPrefix); !ok {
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
		var j lifetimeJournal
		parseErr := json.Unmarshal(data, &j)
		if parseErr == nil && (j.Version != 1 || !validHandoffID(j.ID) || name != lifetimeJournalPrefix+j.ID+".json") {
			parseErr = errors.New("invalid handoff delta envelope or filename mismatch")
		}
		if parseErr != nil {
			quarantineCorruptLifetimeFile(path, warn, parseErr)
			continue
		}
		if err := applyLifetimeJournalWithPinned(store, j, now, pinned, canPrune, warnCorrupt); err != nil {
			applyFailures = append(applyFailures, fmt.Errorf("%s: %w", name, err))
			continue
		}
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
