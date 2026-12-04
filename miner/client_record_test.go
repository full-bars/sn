package miner

import (
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

func testClientsJournal(epoch, found uint64) (lifetimeClientsJournal, error) {
	id, err := newHandoffID()
	return lifetimeClientsJournal{Version: lifetimeClientsJournalVersion, ID: id, ClientEpoch: epoch, Found: found}, err
}

func testClientsTracker(dir string, now time.Time) *clientIdentityTracker {
	tracker := newClientIdentityTracker(dir)
	tracker.now = func() time.Time { return now }
	return tracker
}

// putOldClientRecords writes the per client records of an earlier build.
func putOldClientRecords(t *testing.T, ids ...string) {
	t.Helper()
	err := providerStoreInstance().update(func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(providerStoreBucketLifetimeClients))
		if err != nil {
			return err
		}
		for _, id := range ids {
			digest := sha256.Sum256([]byte(id))
			stamp := binary.BigEndian.AppendUint64(nil, 1)
			if err := bucket.Put(digest[:], stamp); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func oldClientRecordsPresent(t *testing.T) (present bool) {
	t.Helper()
	err := providerStoreInstance().view(func(tx *bbolt.Tx) error {
		present = tx.Bucket([]byte(providerStoreBucketLifetimeClients)) != nil
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return present
}

// The records of an earlier build become the starting count and are removed. A
// copy written again later is removed without being counted twice.
func TestClientRecordsOfEarlierBuildsBecomeACount(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	putOldClientRecords(t, "one", "two", "three")

	tracker := testClientsTracker(dir, now)
	tracker.initialize()
	if got := tracker.Snapshot(now).Lifetime; got != 3 {
		t.Fatalf("count = %d, want 3", got)
	}
	if oldClientRecordsPresent(t) {
		t.Fatal("the per client records are still saved")
	}

	putOldClientRecords(t, "one", "four")
	tracker.MaybeFlush(now.Add(2 * time.Minute))
	if oldClientRecordsPresent(t) {
		t.Fatal("records written again were not removed")
	}
	if got := testClientsTracker(dir, now); true {
		got.initialize()
		if n := got.Snapshot(now).Lifetime; n != 3 {
			t.Fatalf("count = %d, want 3", n)
		}
	}
}

// Handoff files that list clients are removed unread, as are quarantined copies
// and temporary files a crash left. A temporary file that may still be renamed
// stays.
func TestClientHandoffFilesOfEarlierBuildsAreRemoved(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Now()
	id := "0123456789abcdef0123456789abcdef"
	write := func(name, body string, age time.Duration) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	tracker := testClientsTracker(dir, now)
	tracker.initialize()
	listed := write(lifetimeClientsJournalPrefix+id+".json", `{"version":1,"id":"`+id+`","clients":{"aa":1}}`, 0)
	quarantined := write(lifetimeClientsJournalPrefix+id+".json.corrupt", "x", 0)
	stale := write(".tmp-"+lifetimeClientsJournalPrefix+"1", "x", 2*time.Hour)
	young := write(".tmp-"+lifetimeClientsJournalPrefix+"2", "x", time.Minute)
	tracker.MaybeFlush(now.Add(2 * time.Minute))
	for _, path := range []string{listed, quarantined, stale} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s was kept: %v", filepath.Base(path), err)
		}
	}
	if _, err := os.Stat(young); err != nil {
		t.Fatalf("a temporary file that may be in use was removed: %v", err)
	}
	if got := tracker.Snapshot(now).Lifetime; got != 0 {
		t.Fatalf("count = %d, want 0", got)
	}
}

// A reset made by another process drops what this one had not saved yet.
func TestClientPeerResetDropsUnsavedClients(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	a, b := testClientsTracker(dir, now), testClientsTracker(dir, now)
	a.initialize()
	b.initialize()
	a.Observe("before", now)
	if err := b.Reset(now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	a.Flush()
	if got := a.Snapshot(now).Lifetime; got != 0 {
		t.Fatalf("count after the other reset = %d, want 0", got)
	}
	a.Observe("after", now.Add(2*time.Second))
	a.Flush()
	if got := a.Snapshot(now.Add(2 * time.Second)).Lifetime; got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}
}

// A restart after a reset keeps what was found before the store was loaded.
func TestClientsFoundBeforeLoadSurviveAnEarlierReset(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	if err := testClientsTracker(dir, now).Reset(now); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Hour)
	tracker := testClientsTracker(dir, later)
	tracker.Observe("early", later)
	tracker.Flush()
	reloaded := testClientsTracker(dir, later)
	reloaded.initialize()
	if got := reloaded.Snapshot(later).Lifetime; got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}
}

func TestClientReturningAfterADayCountsAgain(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	tracker := testClientsTracker("", now)
	tracker.Observe("client", now)
	tracker.Observe("client", now.Add(23*time.Hour))
	tracker.Observe("client", now.Add(48*time.Hour))
	if got := tracker.Snapshot(now.Add(48 * time.Hour)).Lifetime; got != 2 {
		t.Fatalf("count = %d, want 2", got)
	}
}

func (c *clientIdentityTracker) currentEpoch() uint64 {
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	return c.resetEpoch
}
