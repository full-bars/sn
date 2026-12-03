package miner

// state_store.go is the provider's one persistent store for machine state.
//
// Why a store and not a file per feature: the state directory had grown one
// small json file per feature (backoff streaks, budgets, counters, markers),
// each with its own atomic-rename dance, none of them visible to anything else.
// One bbolt file gives the provider a single place to look, transactional
// writes that survive a power cut mid-update, and incremental page writes
// instead of rewriting a whole file for one counter.
//
// What stays out of it, deliberately:
//   - provider_state.json, the operator's settings. It is meant to be read and
//     edited by hand and written through the control socket; a database would
//     take that away. It stays the .json half.
//   - credentials (.client_jwts.json, .provider.key) and the proxy table. They
//     have their own rotation, backup and (later) at-rest encryption rules.
//   - append-only ledgers and logs. Sequential writes do not belong in a btree.
//
// The file is opened once per process. The provider process is the only writer
// (urnet-tools goes through the control socket), so a process-wide mutex plus
// bbolt's own single-writer transaction is all the serialization needed.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urfoundation/sn/internal/durablesync"
	"go.etcd.io/bbolt"
)

// errProviderStoreReleased reports that this process gave provider_state.db to
// a hotswap candidate. The candidate owns the file now: the parent neither
// reopens it, because that open would take the bbolt lock the candidate's next
// write waits on, nor reports a write as landed when it did not. Only an
// aborted handoff, which leaves the parent serving, takes the file back
// (restoreProviderStoreAfterAbortedHandoff).
var errProviderStoreReleased = errors.New("provider state store released to the hotswap candidate")

// errProviderStoreClosed reports a write on a handle that was closed without a
// handoff (a moved state directory, a test reset). The write did not land, and
// a caller that treats nil as success would drop a budget record.
var errProviderStoreClosed = errors.New("provider state store is closed")

const (
	providerStoreFileName = "provider_state.db"
	// The bucket for small keyed records. Each record is one JSON value.
	providerStoreBucketState = "state"
	// The bucket for lifetime unique client digests (32-byte SHA-256 key ->
	// 8-byte big-endian unix last-seen timestamp).
	providerStoreBucketLifetimeClients = "lifetime_clients"
	// The record keys the provider keeps today.
	providerStoreKeyExtenderActivation  = "extender_activation"
	providerStoreKeyLifetimeMetrics     = "lifetime_metrics"
	providerStoreKeyLifetimeClientsMeta = "lifetime_clients_meta"
	// How long to wait for another process's lock before giving up. The
	// provider is the only writer, so a wait means a stale process is holding
	// the file and the error should say so rather than hang.
	providerStoreOpenTimeout = 2 * time.Second
)

type providerStore struct {
	mu sync.Mutex
	db *bbolt.DB
	// path is kept for error messages and for a caller that needs to report
	// where the state went.
	path string
	// released records that this process gave the file up for a hotswap
	// candidate. A save still queued on this handle reports the loss instead
	// of returning nil as if it had written.
	released bool
}

func openProviderStore(path string) (*providerStore, error) {
	return openProviderStoreWithTimeout(path, providerStoreOpenTimeout)
}

func openProviderStoreWithTimeout(path string, timeout time.Duration) (*providerStore, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// callProviderStore returns no value when fn panics, so the handle is kept
	// in opened as soon as bbolt returns it. Otherwise a panic after the open
	// would leave the file lock held by a handle nobody can close.
	var opened *bbolt.DB
	// bbolt can also panic inside Open, after it has locked the file and
	// before it returns a handle (a damaged page met while it loads the
	// freelist). The file is kept as soon as bbolt opens it, so that case can
	// still release the lock.
	var openedFile *os.File
	db, err := callProviderStore(func() (*bbolt.DB, error) {
		d, err := openProviderBolt(path, &bbolt.Options{
			Timeout: timeout,
			OpenFile: func(name string, flag int, mode os.FileMode) (*os.File, error) {
				file, err := os.OpenFile(name, flag, mode)
				openedFile = file
				return file, err
			},
		})
		if err != nil {
			return nil, err
		}
		opened = d
		if providerStoreOpenedHook != nil {
			providerStoreOpenedHook(d)
		}
		return d, nil
	})
	if err != nil {
		if opened != nil {
			_ = opened.Close()
		} else if openedFile != nil {
			// A failed open closes its own file; closing it again is a no-op.
			// A panic does not, and bbolt's mapping keeps the open file
			// description, and so the lock, alive past a close.
			releaseProviderStoreFile(openedFile)
		}
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// Deliberately no tx.Check() here. bbolt's Check runs the page walk in its
	// own goroutine, so a page-level panic inside it never passes through the
	// caller's recover and takes the process down; on a damaged-but-openable
	// file that turns a quarantine into a crash. The store relies on open-time
	// validation, on read errors, and on the same-goroutine panic containment
	// in callProviderStore instead.
	// Retry even on an existing file: a previous open may have created the
	// name but failed its directory sync. Never publish that handle on error.
	// Windows cannot guarantee directory-entry durability (see durablesync).
	if syncErr := providerStoreSyncDir(dir); syncErr != nil {
		return nil, errors.Join(fmt.Errorf("sync store directory %s: %w", dir, syncErr), db.Close())
	}
	store := &providerStore{db: db, path: path}
	return store, nil
}

var errProviderStoreCorrupt = errors.New("provider state store is corrupt")

// bbolt v1.4.3's internal/common.Page.FastCheck asserts these exact messages
// when a loaded page's ID or page-type flags disagree with the expected file
// structure. Restrict classification to string panics during bbolt.Open; other
// panics, including runtime errors and failures after Open, remain ordinary errors.
var providerStorePagePanic = regexp.MustCompile(`^assertion failed: (page [0-9]+: has unexpected type/flags: [0-9a-f]+|Page expected to be: [0-9]+, but self identifies as [0-9]+)$`)

func openProviderBolt(path string, options *bbolt.Options) (db *bbolt.DB, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if message, ok := recovered.(string); ok && providerStorePagePanic.MatchString(message) {
				err = fmt.Errorf("%w: provider state store panic: %s", errProviderStoreCorrupt, message)
				return
			}
			panic(recovered)
		}
	}()
	return bbolt.Open(path, 0o600, options)
}

// providerStoreOpenedHook runs inside the open closure once bbolt.Open has
// returned a handle. Tests use it to force a panic after the file lock is held.
var providerStoreOpenedHook func(*bbolt.DB)

func callProviderStore[T any](fn func() (T, error)) (value T, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("provider state store panic: %v", recovered)
		}
	}()
	return fn()
}

func runProviderStoreView(db *bbolt.DB, fn func(*bbolt.Tx) error) error {
	_, err := callProviderStore(func() (struct{}, error) { return struct{}{}, db.View(fn) })
	return err
}

func runProviderStoreUpdate(db *bbolt.DB, fn func(*bbolt.Tx) error) error {
	_, err := callProviderStore(func() (struct{}, error) { return struct{}{}, db.Update(fn) })
	return err
}

// providerStoreWrites counts the write transactions begun on any handle, so a
// test can bound what a burst of callers costs the disk.
var providerStoreWrites atomic.Int64
var providerStoreCommits atomic.Int64
var errProviderStoreUnchanged = errors.New("provider state record unchanged")

func (s *providerStore) write(fn func(*bbolt.Tx) error) error {
	if s.db == nil {
		if s.released {
			return errProviderStoreReleased
		}
		return errProviderStoreClosed
	}
	providerStoreWrites.Add(1)
	err := runProviderStoreUpdate(s.db, fn)
	if err == nil {
		providerStoreCommits.Add(1)
	}
	// A record that would not decode is counted where it was read; no write
	// was attempted, so it is not also a failed write.
	var undecodable *providerStoreDecodeError
	if err != nil && !errors.Is(err, errProviderStoreReleased) && !errors.Is(err, errProviderStoreUnchanged) && !errors.As(err, &undecodable) {
		IncrPersistentError(providerStoreWriteFailedCategory)
	}
	return err
}

// providerStoreDecodeError is a stored value this build cannot decode.
type providerStoreDecodeError struct {
	bucket, key string
	err         error
}

func (e *providerStoreDecodeError) Error() string {
	return fmt.Sprintf("decode record %s/%s: %v", e.bucket, e.key, e.err)
}

func (e *providerStoreDecodeError) Unwrap() error { return e.err }

// providerStoreSyncDir flushes one directory entry, which is what makes a
// freshly created database file durable before its first write. A variable so
// a test can observe the sync and its failure without a crash.
var providerStoreSyncDir = durablesync.SyncDir

func (s *providerStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// release closes the file for a hotswap candidate and marks the handle, so a
// save that arrives behind it says the write was lost. The handle is terminal:
// nothing reopens it, and a parent whose handoff aborts opens a fresh one
// (restoreProviderStoreAfterAbortedHandoff).
func (s *providerStore) release() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = true
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// load decodes one record.
//
// The two results separate "never written" from "could not be read", because
// the callers act on them differently: an absent record starts empty and is
// saved, while a record that could not be read must not be replaced. A single
// false for both made a damaged or unavailable store look like an empty one,
// and the caller then wrote its empty record over state the store still held.
//
//	(true, nil)  the record exists and decoded
//	(false, nil) the bucket or key was never written
//	(false, err) the store is unavailable, the read failed, or the value
//	             did not decode
func (s *providerStore) load(bucket, key string, out any) (bool, error) {
	if s == nil {
		return false, errProviderStoreClosed
	}
	if out == nil {
		return false, errors.New("provider store: load into a nil destination")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		if s.released {
			return false, errProviderStoreReleased
		}
		return false, errProviderStoreClosed
	}
	var raw []byte
	var present bool
	err := runProviderStoreView(s.db, func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucket))
		if b == nil {
			return nil
		}
		if val := b.Get([]byte(key)); val != nil {
			present = true
			raw = append([]byte(nil), val...)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if !present {
		return false, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		// Same reason as the mutation path: an unreadable value must be visible
		// as a counted failure, not just as a retry loop in a local log.
		IncrPersistentError(providerStoreDecodeFailedCategory)
		return false, &providerStoreDecodeError{bucket: bucket, key: key, err: err}
	}
	return true, nil
}

// save writes one record in a transaction. A crash either leaves the previous
// value or this one, never a mixture. A handle that can no longer write reports
// why: a dropped budget record must not look persisted to its caller.
func (s *providerStore) save(bucket, key string, value any) error {
	if s == nil {
		return errProviderStoreClosed
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		if s.released {
			return errProviderStoreReleased
		}
		return errProviderStoreClosed
	}
	return s.write(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(bucket))
		if err != nil {
			return err
		}
		return b.Put([]byte(key), raw)
	})
}

// updateJSON reads one record into out, calls mutate with whether it existed,
// then writes out back, all inside a single transaction. The value a decision
// was made from and the value it rewrites therefore cannot be separated by
// another writer, a handle swap or a release. mutate changes out in place; an
// error aborts the transaction and leaves the stored record untouched.
func (s *providerStore) updateJSON(bucket, key string, out any, mutate func(found bool) error) error {
	if s == nil {
		return errProviderStoreClosed
	}
	if out == nil || mutate == nil {
		return errors.New("provider store: update with a nil destination or mutate")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		if s.released {
			return errProviderStoreReleased
		}
		return errProviderStoreClosed
	}
	err := s.write(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(bucket))
		if err != nil {
			return err
		}
		var found bool
		val := b.Get([]byte(key))
		if val != nil {
			if err := json.Unmarshal(val, out); err != nil {
				// A value this build cannot decode holds the role forever, so the
				// retry loop would otherwise be the only trace. Count it so the
				// fleet sees a record no build here can read.
				IncrPersistentError(providerStoreDecodeFailedCategory)
				return &providerStoreDecodeError{bucket: bucket, key: key, err: err}
			}
			found = true
		}
		if err := mutate(found); err != nil {
			return err
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if found && bytes.Equal(raw, val) {
			return errProviderStoreUnchanged
		}
		return b.Put([]byte(key), raw)
	})
	if errors.Is(err, errProviderStoreUnchanged) {
		return nil
	}
	return err
}

func (s *providerStore) delete(bucket, key string) error {
	if s == nil {
		return errProviderStoreClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		if s.released {
			return errProviderStoreReleased
		}
		return errProviderStoreClosed
	}
	return s.write(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucket))
		if b == nil {
			return nil
		}
		return b.Delete([]byte(key))
	})
}

// view runs fn inside a read-only bbolt transaction with the same handle lock,
// release/close checks, and panic containment as load.
func (s *providerStore) view(fn func(*bbolt.Tx) error) error {
	if s == nil {
		return errProviderStoreClosed
	}
	if fn == nil {
		return errors.New("provider store: view with a nil callback")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		if s.released {
			return errProviderStoreReleased
		}
		return errProviderStoreClosed
	}
	return runProviderStoreView(s.db, fn)
}

// update runs fn inside a read-write bbolt transaction with the same handle
// lock, release/close checks, write metrics, and panic containment as save.
func (s *providerStore) update(fn func(*bbolt.Tx) error) error {
	if s == nil {
		return errProviderStoreClosed
	}
	if fn == nil {
		return errors.New("provider store: update with a nil callback")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		if s.released {
			return errProviderStoreReleased
		}
		return errProviderStoreClosed
	}
	err := s.write(fn)
	if errors.Is(err, errProviderStoreUnchanged) {
		return nil
	}
	return err
}

// appendBounded adds one record under a sequence key and drops the record keep
// places behind it, so the bucket holds at most keep values however long the
// process runs. Order is the bucket's own sequence, never the wall clock: two
// records in the same second must not collide on a key. The append and the
// drop share one transaction, so a reader never meets a key without its value
// and a crash cannot leave the bucket a record too long.
func (s *providerStore) appendBounded(bucket string, value any, keep int) error {
	return s.appendBoundedMany(bucket, []any{value}, keep)
}

// appendBoundedMany adds records in one transaction, with the same bound and
// key discipline as appendBounded. A start that adopts a whole pool writes them
// this way: one commit instead of one per slot, so the startup does not wait on
// a disk sync per identity before any worker runs.
func (s *providerStore) appendBoundedMany(bucket string, values []any, keep int) error {
	if s == nil {
		return errProviderStoreClosed
	}
	if len(values) == 0 {
		return nil
	}
	raw := make([][]byte, 0, len(values))
	for _, value := range values {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		raw = append(raw, encoded)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		// The caller records outcomes and markers through this path, so a
		// dropped append has to say so: nil here would report a write that
		// never landed, the same way save and delete would.
		if s.released {
			return errProviderStoreReleased
		}
		return errProviderStoreClosed
	}
	return s.write(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(bucket))
		if err != nil {
			return err
		}
		for _, value := range raw {
			seq, err := b.NextSequence()
			if err != nil {
				return err
			}
			key := make([]byte, 8)
			binary.BigEndian.PutUint64(key, seq)
			if err := b.Put(key, value); err != nil {
				return err
			}
			if keep <= 0 || seq <= uint64(keep) {
				continue
			}
			// This append created the oldest record worth keeping, so the one
			// before it is the only record that has to go.
			oldest := make([]byte, 8)
			binary.BigEndian.PutUint64(oldest, seq-uint64(keep))
			if err := b.Delete(oldest); err != nil {
				return err
			}
		}
		return nil
	})
}

// tail returns up to n records in insertion order, oldest first. A negative n
// is every record; a bucket that was never written is no records, not an
// error.
func (s *providerStore) tail(bucket string, n int) ([][]byte, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil, nil
	}
	var values [][]byte
	err := runProviderStoreView(s.db, func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucket))
		if b == nil {
			return nil
		}
		cursor := b.Cursor()
		for key, value := cursor.First(); key != nil; key, value = cursor.Next() {
			values = append(values, append([]byte(nil), value...))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if n >= 0 && len(values) > n {
		values = values[len(values)-n:]
	}
	return values, nil
}

var (
	globalProviderStoreMu   sync.Mutex
	globalProviderStore     *providerStore
	globalProviderStorePath string
	// globalProviderStoreReleased is set once provider_state.db is handed to a
	// hotswap candidate and stays set: the candidate owns the file now, so the
	// parent must not open it again. A lazy reopen in the drain would take the
	// bbolt lock the candidate's first write waits on. Only an aborted handoff
	// clears it, because the parent keeps serving and has to write its state.
	globalProviderStoreReleased bool
	// A failed open is not retried on every call. bbolt's open waits on the
	// file lock, so a second process or a damaged file would otherwise stall
	// every caller that asks for the store and repeat the same log line for as
	// long as the process lives. The failure is counted, and the open is tried
	// again on a timer or immediately when the state directory moves.
	globalProviderStoreFailedPath string
	globalProviderStoreFailedErr  error
	globalProviderStoreRetryAt    time.Time
)

// providerStoreRetryInterval bounds how often a failed open is retried.
const providerStoreRetryInterval = 30 * time.Second

// providerStoreUnavailableCategory is the persistent error category the scrape
// exposes for a store that would not open, so a host running without its store
// is visible instead of only logged.
const providerStoreUnavailableCategory = "state_store_unavailable"
const providerStoreCorruptCategory = "state_store_corrupt"
const providerStoreWriteFailedCategory = "state_store_write_failed"
const providerStoreDecodeFailedCategory = "state_store_decode_failed"

// providerStoreInstance returns the process-wide store, opening it on first
// use. A nil store is not fatal: callers fall back to their previous storage
// and the provider keeps running.
func providerStoreInstance() *providerStore {
	store, _ := openProviderStoreForProcess()
	return store
}

// openProviderStoreForProcess is providerStoreInstance with the reason it
// refused, so a caller can tell a file this process released to a hotswap
// candidate (errProviderStoreReleased) from one that would not open.
//
// The path is re-checked on every call because the state directory can move
// between a HotSwap parent and its candidate, and because tests point it
// somewhere new. A moved directory closes the old handle first.
func openProviderStoreForProcess() (*providerStore, error) {
	return openProviderStoreForProcessWith(true)
}

// openProviderStoreForProcessWith is openProviderStoreForProcess with the
// quarantine decision made by the caller. The restore path passes false: a
// file it finds damaged was last written by a candidate, and moving it aside
// would start an empty store, which resets the extender activation budget. The
// damaged file stays where it is for the next normal open to quarantine.
func openProviderStoreForProcessWith(allowQuarantine bool) (*providerStore, error) {
	return openProviderStoreForProcessRetry(allowQuarantine, false, providerStoreOpenTimeout)
}

// A launch retry may bypass a cached open failure, but still uses the same
// process-wide mutex, handle and hotswap release guard as ordinary opens.
func openProviderStoreForProcessRetry(allowQuarantine, retryFailed bool, timeout time.Duration) (*providerStore, error) {
	// The startup extender head start skips its hold when a store open was
	// already slow (extender_head_start.go): a start that had to wait this
	// long must not be given another delay.
	start := time.Now()
	globalProviderStoreMu.Lock()
	defer globalProviderStoreMu.Unlock()
	if globalProviderStoreReleased {
		return nil, errProviderStoreReleased
	}
	path, err := providerStatePath(providerStoreFileName)
	if err != nil {
		return nil, err
	}
	if globalProviderStore != nil && globalProviderStorePath == path {
		return globalProviderStore, nil
	}
	now := time.Now()
	if !retryFailed && globalProviderStore == nil && globalProviderStoreFailedPath == path && now.Before(globalProviderStoreRetryAt) {
		// Inside the retry interval: report the open that produced the
		// throttle rather than waiting on the lock again.
		return nil, globalProviderStoreFailedErr
	}
	if globalProviderStore != nil {
		_ = globalProviderStore.Close()
		globalProviderStore = nil
	}
	store, err := openProviderStoreWithTimeout(path, timeout)
	if isProviderStoreCorrupt(err) {
		IncrPersistentError(providerStoreCorruptCategory)
	}
	replacedFrom := ""
	if err != nil {
		// A database bbolt can never load is moved aside once, and the run
		// starts from an empty store, rather than warning about the same file
		// every thirty seconds for the life of the process.
		if !allowQuarantine {
			tlog("[state] %s would not open (%v); left in place, the next normal open quarantines it\n", path, err)
		} else if isProviderStoreCorrupt(err) {
			if markerErr := markProviderStoreRecovery(path, now.Add(extenderActivationWindow)); markerErr != nil {
				err = markerErr
			} else if moved, quarantined := quarantineCorruptStore(path, err); quarantined {
				tlog("[state] %s would not open (%v); moved it to %s\n", path, err, moved)
				replacedFrom = moved
				store, err = openProviderStoreWithTimeout(path, timeout)
			}
		}
	}
	if err == nil {
		// The guard runs before anything else touches the file, the recovery
		// hold included: a store a newer build stamped is refused untouched.
		err = checkProviderStoreSchema(store)
		if err == nil {
			err = applyProviderStoreRecovery(store, path, time.Now())
		}
		if err != nil {
			if errors.Is(err, errProviderStoreNewer) {
				IncrPersistentError(providerStoreSchemaNewerCategory)
			}
			_ = store.Close()
			store = nil
		}
	}
	if err != nil {
		if errors.Is(err, errProviderStoreNewer) {
			// The file was read and its stamp judged; it is not unavailable.
			tlog("[state] store refused: %s\n", err)
		} else {
			tlog("[state] store unavailable: %s\n", err)
			IncrPersistentError(providerStoreUnavailableCategory)
		}
		globalProviderStoreFailedPath = path
		globalProviderStoreFailedErr = err
		globalProviderStoreRetryAt = now.Add(providerStoreRetryInterval)
		return nil, err
	}
	if replacedFrom != "" {
		// The run is on an empty store the old one's contents are missing
		// from: not a failure, but not the state the operator left either.
		noteProviderStoreDegradedFor(fmt.Sprintf("corrupt state store moved to %s, running on a fresh store", replacedFrom))
	}
	globalProviderStoreFailedPath = ""
	globalProviderStoreFailedErr = nil
	globalProviderStore, globalProviderStorePath = store, path
	providerStoreLastOpenDuration.Store(int64(time.Since(start)))
	return store, nil
}

// The recovery marker says a quarantine happened and until when its hold runs.
//
// The marker is published by durablesync.Rename, which fails where the
// platform cannot make a rename crash-durable (Windows, for a rename inside one
// volume). That failure stops the quarantine: the damaged database stays where
// it is and the store stays unavailable, so the extender role is held rather
// than started on a store whose hold could be lost. On such a platform a
// corrupt database needs the operator to move it aside.
//
// The fresh database's own name and the marker's removal are durable on Unix
// only. So the marker is not removed once the hold is written; it stays until
// the hold has run out, and every open while it stands re-asserts the hold. A
// crash that loses the fresh database then reopens an empty one with the hold
// still applied. After the hold has run out nothing is lost by forgetting: it
// is as long as the window the budget counts posts in, and as long as the
// longest refusal wait.

// providerStoreDurableRename publishes the marker. A variable so a test can
// make it fail.
var providerStoreDurableRename = durablesync.Rename

// applyProviderStoreRecovery re-asserts the hold a standing marker names, and
// removes the marker once that hold has run out.
func applyProviderStoreRecovery(store *providerStore, path string, now time.Time) error {
	marker := path + ".recovery"
	data, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	until, parseErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if parseErr != nil || until <= 0 {
		// A marker without a time, as an older build wrote it, gets one now
		// so it cannot hold forever.
		until = now.Add(extenderActivationWindow).Unix()
		if err := markProviderStoreRecovery(path, time.Unix(until, 0)); err != nil {
			return err
		}
	}
	if until <= now.Unix() {
		_ = os.Remove(marker)
		return nil
	}
	return holdBudgetAfterQuarantine(store, until)
}

// providerStoreRecoveryUntil is the hold a standing marker names, as a unix
// time, and 0 when none stands. A marker without a time holds a window from
// now; the open path gives it one (applyProviderStoreRecovery). Every budget
// decision reads it, so a hold written while a process already has the store
// open, as a lost refusal writes it, applies to that process too.
func providerStoreRecoveryUntil(path string, now time.Time) (int64, error) {
	data, err := os.ReadFile(path + ".recovery")
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	until, parseErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if parseErr != nil || until <= 0 {
		return now.Add(extenderActivationWindow).Unix(), nil
	}
	return until, nil
}

// extendProviderStoreRecovery makes the marker hold at least until the given
// time, and never shortens a hold that already stands.
func extendProviderStoreRecovery(path string, until time.Time) error {
	standing, err := providerStoreRecoveryUntil(path, time.Now())
	if err != nil {
		return err
	}
	if until.Unix() <= standing {
		return nil
	}
	return markProviderStoreRecovery(path, until)
}

// holdBudgetAfterQuarantine holds every account until the given time. The file
// the store replaced may have held posts or a refusal that can no longer be
// read, and an empty store would let the next start spend as though none had
// happened. It only ever lengthens the hold and keeps what the record holds,
// because it runs again on every open while the marker stands.
func holdBudgetAfterQuarantine(store *providerStore, untilUnix int64) error {
	var record extenderActivationRecord
	return store.updateJSON(providerStoreBucketState, providerStoreKeyExtenderActivation, &record, func(bool) error {
		if record.QuarantineUntilUnix < untilUnix {
			record.QuarantineUntilUnix = untilUnix
		}
		return nil
	})
}

// markProviderStoreRecovery publishes the marker durably, before the damaged
// database is renamed, so no crash can leave a fresh database without it.
func markProviderStoreRecovery(path string, until time.Time) error {
	temp := path + ".recovery.tmp"
	file, err := os.OpenFile(temp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(strconv.FormatInt(until.Unix(), 10))
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = providerStoreDurableRename(temp, path+".recovery")
	}
	if err != nil {
		_ = os.Remove(temp)
	}
	return err
}

// quarantineCorruptStore moves a database bbolt refuses to open out of the way,
// once, so the next open starts from an empty file instead of retrying forever
// against bytes that can never load. Only the corrupt-file errors qualify: a
// lock timeout means another process holds a healthy file, and a permission
// error is not the file's fault, so neither is moved.
func quarantineCorruptStore(path string, err error) (string, bool) {
	if !isProviderStoreCorrupt(err) &&
		!errors.Is(err, bbolt.ErrChecksum) &&
		!errors.Is(err, bbolt.ErrVersionMismatch) {
		return "", false
	}
	dst := fmt.Sprintf("%s.corrupt.%d", path, time.Now().Unix())
	if renameErr := os.Rename(path, dst); renameErr != nil {
		tlog("[state] store %s is corrupt (%v) but could not be moved aside: %v\n", path, err, renameErr)
		return "", false
	}
	return dst, true
}

func isProviderStoreCorrupt(err error) bool {
	return errors.Is(err, errProviderStoreCorrupt) || errors.Is(err, bbolt.ErrInvalid) ||
		errors.Is(err, bbolt.ErrChecksum) || errors.Is(err, bbolt.ErrVersionMismatch)
}

// releaseProviderStore gives provider_state.db to the hotswap candidate for the
// rest of this process's life. The close is marked on the handle, so a save a
// slot still had queued during the drain reports the lost write, and the
// process-wide flag refuses every later open: the candidate's open and its
// writes must not meet a lock this parent took back. A handoff that aborts
// while the parent keeps serving takes the file back
// (restoreProviderStoreAfterAbortedHandoff); a handoff that succeeds leaves it
// released.
func releaseProviderStore() {
	globalProviderStoreMu.Lock()
	defer globalProviderStoreMu.Unlock()
	globalProviderStoreReleased = true
	if globalProviderStore != nil {
		_ = globalProviderStore.release()
		globalProviderStore = nil
	}
	globalProviderStorePath = ""
	globalProviderStoreFailedPath = ""
	globalProviderStoreFailedErr = nil
	globalProviderStoreRetryAt = time.Time{}
}

// restoreProviderStoreAfterAbortedHandoff takes provider_state.db back when a
// handoff aborts while this process keeps running. The release is right on the
// success path because the candidate owns the file there, but an abort leaves
// the parent serving, and a parent whose released flag stayed set would fail
// every state write for the rest of its life, warning once as if the file had
// gone to a successor: activation records, host capability and every marker
// would be dropped with no way back.
//
// The release already dropped the handle and the failed-open throttle, so this
// clears the refusal and asks for the open again. A reopen that fails is
// reported, not fatal: the candidate may hold the bbolt lock, and then the
// parent keeps serving with the failure counted and every state write reporting
// the loss, which is louder than a write that looks landed.
func restoreProviderStoreAfterAbortedHandoff() error {
	globalProviderStoreMu.Lock()
	globalProviderStoreReleased = false
	globalProviderStoreMu.Unlock()

	if _, err := reopenProviderStoreAfterAbort(); err != nil {
		if errors.Is(err, bbolt.ErrTimeout) {
			hotswapLog("⚠️ [hotswap] Handoff aborted, but the candidate still holds %s: the parent keeps serving and its state writes fail until the candidate exits\n", providerStoreFileName)
		} else {
			hotswapLog("⚠️ [hotswap] Handoff aborted and %s did not reopen (%v): the parent keeps serving without its state store\n", providerStoreFileName, err)
		}
		return err
	}
	hotswapLog("⚡ [hotswap] Handoff aborted: reopened %s for the parent\n", providerStoreFileName)
	return nil
}

var reopenProviderStoreAfterAbort = func() (*providerStore, error) {
	// allowQuarantine is false: a handoff that aborts leaves the candidate
	// possibly holding the file, and quarantining it there would destroy a
	// store that is still in use.
	return openProviderStoreForProcessWith(false)
}

// closeProviderStore releases the file. Safe to call when it was never opened.
// This is the reset path (a moved state directory, a test); a handoff uses
// releaseProviderStore, which hands the file to the candidate and is terminal
// unless the handoff aborts.
func closeProviderStore() {
	globalProviderStoreMu.Lock()
	defer globalProviderStoreMu.Unlock()
	if globalProviderStore != nil {
		_ = globalProviderStore.Close()
		globalProviderStore = nil
	}
	globalProviderStoreReleased = false
	// A deliberate close clears the failure throttle: the next call should try
	// the open rather than inherit an interval from a failure that no longer
	// applies.
	globalProviderStoreFailedPath = ""
	globalProviderStoreFailedErr = nil
	globalProviderStoreRetryAt = time.Time{}
}
