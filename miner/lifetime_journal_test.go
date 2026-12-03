package miner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urfoundation/sn/miner/bandwidth"
	"go.etcd.io/bbolt"
)

func TestLifetimeJournalReplayIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	store, err := openProviderStore(filepath.Join(dir, providerStoreFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	j, err := newLifetimeJournal(lifetimeTotals{PQEOpens: 3, BillableBytes: 17, MovedBytes: 42}, 0)
	if err != nil {
		t.Fatal(err)
	}
	path, err := publishLifetimeJournal(dir, j)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if applyErr, cleanupErr := replayLifetimeJournals(store, dir, now, nil, nil); applyErr != nil || cleanupErr != nil {
		t.Fatalf("first replay: applyErr=%v cleanupErr=%v", applyErr, cleanupErr)
	}
	// Model a crash after the bbolt transaction but before durable removal.
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if applyErr, cleanupErr := replayLifetimeJournals(store, dir, now.Add(time.Minute), nil, nil); applyErr != nil || cleanupErr != nil {
		t.Fatalf("second replay: applyErr=%v cleanupErr=%v", applyErr, cleanupErr)
	}
	var record lifetimeRecord
	found, err := store.load(providerStoreBucketState, lifetimeRecordKey, &record)
	if err != nil || !found || record.PQEOpens != 3 || record.BillableBytes != 17 || record.MovedBytes != 42 {
		t.Fatalf("record=%+v found=%t err=%v", record, found, err)
	}
}

// Legacy lifetime_metrics.json and draft lifetime-delta-*.json files migrate
// once into provider_state.db (bbolt), after which bbolt is the sole persistent
// store and removing the legacy file loses nothing.
func TestLifetimeLegacyJSONAndDraftJournalMigrateToBbolt(t *testing.T) {
	testExtenderState(t)
	legacyPath := lifetimeMetricsPath()
	dir := filepath.Dir(legacyPath)

	legacy := `{"pqe_opens":4,"clas_opens":2,"contracts_acquired":5,"proxies_recovered":1,"proxies_lost":3,"billable_bytes":1000,"moved_bytes":2500,"since":"2026-11-01T00:00:00Z","saved_at":"2026-12-01T00:00:00Z"}`
	if err := os.WriteFile(legacyPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	// Draft journal file (version 1, no traffic_epoch field).
	draftID := "0123456789abcdef0123456789abcdef"
	draftPath := filepath.Join(dir, lifetimeJournalPrefix+draftID+".json")
	draftBody := `{"version":1,"id":"` + draftID + `","delta":{"pqe_opens":2,"billable_bytes":500,"moved_bytes":1200}}`
	if err := os.WriteFile(draftPath, []byte(draftBody), 0o600); err != nil {
		t.Fatal(err)
	}

	lm := loadLifetimeMetrics(legacyPath)
	lm.initialize()
	pqe, clas, up, _, rec, lost, bill := lm.Snapshot()
	_, moved := lm.TrafficTotals()
	if pqe != 6 || clas != 2 || up != 5 || rec != 1 || lost != 3 || bill != 1500 || moved != 3700 {
		t.Fatalf("migrated = pqe=%d clas=%d up=%d rec=%d lost=%d bill=%d moved=%d", pqe, clas, up, rec, lost, bill, moved)
	}
	if _, err := os.Stat(draftPath); !os.IsNotExist(err) {
		t.Fatalf("draft journal must be removed after migration, stat err=%v", err)
	}

	// Remove the legacy JSON file and reload: bbolt alone must preserve totals.
	if err := os.Remove(legacyPath); err != nil {
		t.Fatal(err)
	}
	reloaded := loadLifetimeMetrics(legacyPath)
	reloaded.initialize()
	reloaded.AddTraffic(250, 800)
	reloaded.Flush()

	final := loadLifetimeMetrics(legacyPath)
	final.initialize()
	gotBill, gotMoved := final.TrafficTotals()
	if gotBill != 1750 || gotMoved != 4500 {
		t.Fatalf("after restart without legacy json: bill=%d moved=%d, want 1750/4500", gotBill, gotMoved)
	}
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("bbolt path must not recreate legacy json, stat err=%v", err)
	}
}

// Prove the concurrent hotswap case: the successor opens provider_state.db and
// writes traffic + distinct clients WHILE the draining parent simultaneously
// accumulates and flushes its own drain traffic + clients. Neither side may
// lose or double-count traffic or unique clients.
func TestLifetimeHandoffConcurrentParentDrainAndSuccessorWrites(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, providerStoreFileName)
	legacyPath := filepath.Join(dir, "lifetime_metrics.json")
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)

	parentDB, err := openProviderStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var parentReleased sync.Mutex
	released := false
	parentOpener := func() (*providerStore, error) {
		parentReleased.Lock()
		defer parentReleased.Unlock()
		if released {
			return nil, errProviderStoreReleased
		}
		return parentDB, nil
	}

	parentTraffic := loadLifetimeMetrics(legacyPath)
	parentTraffic.openStore = parentOpener
	parentTraffic.now = func() time.Time { return now }

	parentClients := newClientIdentityTracker(dir)
	parentClients.openStore = parentOpener
	parentClients.now = func() time.Time { return now }

	// Pre-handoff traffic and clients on parent.
	parentTraffic.AddAll(2, 0, 1, 0, 0, 0, 1000, 3000)
	parentClients.Observe("client-shared-a", now)
	parentClients.Observe("client-shared-b", now)
	if err := parentTraffic.prepareHandoff(); err != nil {
		t.Fatal(err)
	}
	if err := parentClients.prepareHandoff(); err != nil {
		t.Fatal(err)
	}

	// Release parent's bbolt lock and open the real database in the successor.
	parentReleased.Lock()
	released = true
	parentReleased.Unlock()
	if err := parentDB.release(); err != nil {
		t.Fatal(err)
	}

	successorDB, err := openProviderStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer successorDB.Close()
	successorOpener := func() (*providerStore, error) { return successorDB, nil }

	successorTraffic := loadLifetimeMetrics(legacyPath)
	successorTraffic.openStore = successorOpener
	successorTraffic.now = func() time.Time { return now.Add(5 * time.Second) }
	successorTraffic.initialize()

	successorClients := newClientIdentityTracker(dir)
	successorClients.openStore = successorOpener
	successorClients.now = func() time.Time { return now.Add(5 * time.Second) }
	successorClients.initialize()

	// Run parent drain writes and successor live bbolt writes CONCURRENTLY.
	const rounds = 20
	var wg sync.WaitGroup
	wg.Add(2)

	// Draining parent goroutine: adds drain traffic + overlapping & drain-only clients.
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			tAt := now.Add(time.Duration(i+1) * time.Second)
			parentTraffic.AddAll(1, 0, 0, 0, 0, 0, 100, 250)
			parentClients.Observe("client-shared-a", tAt)
			parentClients.Observe(fmt.Sprintf("client-parent-drain-%02d", i), tAt)
			if i%4 == 0 || i == rounds-1 {
				parentTraffic.Flush()
				parentClients.Flush()
			}
		}
	}()

	// Active successor goroutine: writes live traffic + overlapping & successor-only clients directly to bbolt.
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			tAt := now.Add(time.Duration(i+1) * time.Second)
			successorTraffic.AddAll(0, 1, 0, 0, 0, 0, 200, 500)
			successorClients.Observe("client-shared-b", tAt)
			successorClients.Observe(fmt.Sprintf("client-successor-%02d", i), tAt)
			if i%3 == 0 || i == rounds-1 {
				successorTraffic.Flush()
				successorClients.Flush()
			}
		}
	}()

	wg.Wait()

	// Post-drain refresh on successor replays any final handoff delta files.
	successorTraffic.refresh()
	successorClients.refresh()

	// Verify exact totals on the live successor.
	wantPQE := uint64(2 + rounds)
	wantClas := uint64(rounds)
	wantBill := uint64(1000 + rounds*100 + rounds*200)
	wantMoved := uint64(3000 + rounds*250 + rounds*500)
	wantClients := 2 + rounds + rounds // shared-a, shared-b, rounds parent-only, rounds successor-only

	pqe, clas, up, _, _, _, bill := successorTraffic.Snapshot()
	_, moved := successorTraffic.TrafficTotals()
	if pqe != wantPQE || clas != wantClas || up != 1 || bill != wantBill || moved != wantMoved {
		t.Fatalf("successor traffic = pqe:%d clas:%d up:%d bill:%d moved:%d, want pqe:%d clas:%d up:1 bill:%d moved:%d",
			pqe, clas, up, bill, moved, wantPQE, wantClas, wantBill, wantMoved)
	}
	csnap := successorClients.Snapshot(now.Add(time.Minute))
	if csnap.Lifetime != wantClients || csnap.Day != wantClients || csnap.Hour != wantClients {
		t.Fatalf("successor clients = %+v, want %d/%d/%d", csnap, wantClients, wantClients, wantClients)
	}

	// No ephemeral handoff delta files should remain on disk.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), lifetimeJournalPrefix) || strings.HasPrefix(e.Name(), lifetimeClientsJournalPrefix) {
			t.Fatalf("leftover handoff file after refresh: %s", e.Name())
		}
	}

	// Third process restart reloads exact persisted totals from bbolt alone.
	if err := successorDB.Close(); err != nil {
		t.Fatal(err)
	}
	restartedDB, err := openProviderStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer restartedDB.Close()
	restartOpener := func() (*providerStore, error) { return restartedDB, nil }

	restartedTraffic := loadLifetimeMetrics(legacyPath)
	restartedTraffic.openStore = restartOpener
	restartedTraffic.initialize()
	gotBill, gotMoved := restartedTraffic.TrafficTotals()
	if gotBill != wantBill || gotMoved != wantMoved {
		t.Fatalf("restarted traffic = bill:%d moved:%d, want %d/%d", gotBill, gotMoved, wantBill, wantMoved)
	}

	restartedClients := newClientIdentityTracker(dir)
	restartedClients.openStore = restartOpener
	restartedClients.now = func() time.Time { return now.Add(2 * time.Minute) }
	restartedClients.initialize()
	rsnap := restartedClients.Snapshot(now.Add(2 * time.Minute))
	if rsnap.Lifetime != wantClients || rsnap.Day != wantClients || rsnap.Hour != wantClients {
		t.Fatalf("restarted clients = %+v, want %d/%d/%d", rsnap, wantClients, wantClients, wantClients)
	}
}

func TestLifetimeHandoffRetryAfterAmbiguousRename(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)

	parent := loadLifetimeMetrics(lifetimeMetricsPath())
	parent.now = func() time.Time { return now }
	parentClients := newClientIdentityTracker(dir)
	parentClients.now = func() time.Time { return now }

	parent.AddAll(10, 0, 0, 0, 0, 0, 100, 300)
	parentClients.Observe("client-pre", now)
	if err := parent.prepareHandoff(); err != nil {
		t.Fatal(err)
	}
	if err := parentClients.prepareHandoff(); err != nil {
		t.Fatal(err)
	}
	releaseProviderStore()

	parent.AddAll(3, 0, 0, 0, 0, 0, 30, 90)
	parentClients.Observe("client-drain-1", now.Add(time.Second))

	original := providerStoreDurableRename
	t.Cleanup(func() { providerStoreDurableRename = original })
	providerStoreDurableRename = func(from, to string) error {
		if err := original(from, to); err != nil {
			return err
		}
		return errors.New("directory sync outcome unknown")
	}
	parent.Flush()
	parentClients.Flush()

	providerStoreDurableRename = original
	parent.AddAll(2, 0, 0, 0, 0, 0, 20, 60)
	parentClients.Observe("client-drain-2", now.Add(2*time.Second))
	parent.Flush()
	parentClients.Flush()

	if err := restoreProviderStoreAfterAbortedHandoff(); err != nil {
		t.Fatal(err)
	}
	child := loadLifetimeMetrics(lifetimeMetricsPath())
	child.now = func() time.Time { return now.Add(3 * time.Second) }
	child.initialize()
	gotPQE, _, _, _, _, _, gotBill := child.Snapshot()
	_, gotMoved := child.TrafficTotals()
	if gotPQE != 15 || gotBill != 150 || gotMoved != 450 {
		t.Fatalf("traffic = pqe:%d bill:%d moved:%d, want 15/150/450", gotPQE, gotBill, gotMoved)
	}

	childClients := newClientIdentityTracker(dir)
	childClients.now = func() time.Time { return now.Add(3 * time.Second) }
	childClients.initialize()
	csnap := childClients.Snapshot(now.Add(3 * time.Second))
	if csnap.Lifetime != 3 {
		t.Fatalf("clients lifetime = %d, want 3", csnap.Lifetime)
	}
}

// A draining parent from before an operator reset must not resurrect pre-reset
// traffic or pre-reset unique clients when the successor replays its drain deltas.
func TestLifetimeHandoffResetEpochReplaysDrainDeltas(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, providerStoreFileName)
	legacyPath := filepath.Join(dir, "lifetime_metrics.json")
	now := time.Date(2026, 12, 2, 17, 0, 0, 0, time.UTC)

	parentDB, err := openProviderStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	parentOpener := func() (*providerStore, error) {
		if released {
			return nil, errProviderStoreReleased
		}
		return parentDB, nil
	}

	parentTraffic := loadLifetimeMetrics(legacyPath)
	parentTraffic.openStore = parentOpener
	parentTraffic.now = func() time.Time { return now }
	parentClients := newClientIdentityTracker(dir)
	parentClients.openStore = parentOpener
	parentClients.now = func() time.Time { return now }

	parentTraffic.AddAll(4, 0, 0, 0, 0, 0, 5000, 12000)
	parentClients.Observe("pre-reset-client", now)
	if err := parentTraffic.prepareHandoff(); err != nil {
		t.Fatal(err)
	}
	if err := parentClients.prepareHandoff(); err != nil {
		t.Fatal(err)
	}

	released = true
	if err := parentDB.release(); err != nil {
		t.Fatal(err)
	}

	successorDB, err := openProviderStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer successorDB.Close()
	successorOpener := func() (*providerStore, error) { return successorDB, nil }

	// The parent continues serving before the successor performs the reset.
	parentTraffic.AddTraffic(20, 30)
	parentClients.Observe("before-reset-drain-client", now.Add(9*time.Second))

	successorTraffic := loadLifetimeMetrics(legacyPath)
	successorTraffic.openStore = successorOpener
	successorTraffic.now = func() time.Time { return now.Add(10 * time.Second) }
	successorTraffic.initialize()

	successorClients := newClientIdentityTracker(dir)
	successorClients.openStore = successorOpener
	successorClients.now = func() time.Time { return now.Add(10 * time.Second) }
	successorClients.initialize()

	// Operator resets both traffic and unique clients on the successor.
	if err := successorTraffic.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	if err := successorClients.Reset(now.Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	// Successor records post-reset traffic & client.
	successorTraffic.AddTraffic(77, 155)
	successorTraffic.Flush()
	successorClients.Observe("post-reset-client", now.Add(12*time.Second))
	successorClients.Flush()

	// Draining parent journals observations from both sides of the reset.
	parentTraffic.AddAll(3, 0, 0, 0, 0, 0, 9999, 88888)
	parentTraffic.Flush()
	parentClients.Observe("after-reset-drain-client", now.Add(11*time.Second))
	parentClients.Flush()

	// Preserve the journal files to model a crash after commit before removal.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	journals := map[string][]byte{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), lifetimeJournalPrefix) || strings.HasPrefix(entry.Name(), lifetimeClientsJournalPrefix) {
			path := filepath.Join(dir, entry.Name())
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			journals[path] = data
		}
	}
	if len(journals) != 2 {
		t.Fatalf("got %d journals, want 2", len(journals))
	}
	// Replay twice: traffic is retained, while clients use the reset boundary.
	successorTraffic.refresh()
	successorClients.refresh()
	for path, data := range journals {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	successorTraffic.refresh()
	successorClients.refresh()

	pqe, _, _, _, _, _, bill := successorTraffic.Snapshot()
	_, moved := successorTraffic.TrafficTotals()
	if pqe != 7 || bill != 10096 || moved != 89073 {
		t.Fatalf("post-reset traffic = pqe:%d bill:%d moved:%d, want 7/10096/89073", pqe, bill, moved)
	}
	csnap := successorClients.Snapshot(now.Add(15 * time.Second))
	if csnap.Lifetime != 2 || csnap.Day != 2 || csnap.Hour != 2 {
		t.Fatalf("post-reset clients = %+v, want 2/2/2", csnap)
	}
}

// Corrupt bbolt records, corrupt legacy JSON, and corrupt handoff files must
// degrade to zero rather than failing startup, warn once at warn level, and
// allow subsequent writes to persist cleanly.
func TestLifetimeCorruptRecordsDegradeToZeroAndWarnOnce(t *testing.T) {
	testExtenderState(t)
	var logBuf bytes.Buffer
	prevLog := proxyManagerLogWriter
	proxyManagerLogWriter = &logBuf
	t.Cleanup(func() { proxyManagerLogWriter = prevLog })

	dir := filepath.Dir(lifetimeMetricsPath())
	store, err := openProviderStoreForProcess()
	if err != nil {
		t.Fatal(err)
	}

	// 1. Seed corrupt JSON directly in bbolt for lifetime_metrics and lifetime_clients_meta.
	if err := store.update(func(tx *bbolt.Tx) error {
		sb, err := tx.CreateBucketIfNotExists([]byte(providerStoreBucketState))
		if err != nil {
			return err
		}
		if err := sb.Put([]byte(lifetimeRecordKey), []byte("{corrupt-metrics")); err != nil {
			return err
		}
		if err := sb.Put([]byte(providerStoreKeyLifetimeClientsMeta), []byte("{corrupt-clients")); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Seed corrupt handoff delta files (must be quarantined, never block commits).
	badTraffic := filepath.Join(dir, lifetimeJournalPrefix+"0123456789abcdef0123456789abcdef.json")
	badClients := filepath.Join(dir, lifetimeClientsJournalPrefix+"fedcba9876543210fedcba9876543210.json")
	if err := os.WriteFile(badTraffic, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badClients, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	lm := loadLifetimeMetrics(lifetimeMetricsPath())
	lm.now = func() time.Time { return now }
	lm.initialize()
	lm.AddTraffic(123, 456)
	lm.Flush()
	// Second flush should not repeat warnings.
	lm.AddTraffic(10, 20)
	lm.Flush()

	bill, moved := lm.TrafficTotals()
	if bill != 133 || moved != 476 {
		t.Fatalf("after corrupt recovery: bill=%d moved=%d, want 133/476", bill, moved)
	}

	ct := newClientIdentityTracker(dir)
	ct.now = func() time.Time { return now }
	ct.initialize()
	ct.Observe("fresh-client-1", now)
	ct.Flush()
	ct.Observe("fresh-client-2", now.Add(time.Second))
	ct.Flush()
	if got := ct.Snapshot(now.Add(2 * time.Second)).Lifetime; got != 2 {
		t.Fatalf("after corrupt client recovery: lifetime=%d, want 2", got)
	}

	// Corrupt handoff files were quarantined (preserved with .corrupt suffix).
	if _, err := os.Stat(badTraffic + ".corrupt"); err != nil {
		t.Fatalf("bad traffic handoff not quarantined: %v", err)
	}
	if _, err := os.Stat(badClients + ".corrupt"); err != nil {
		t.Fatalf("bad client handoff not quarantined: %v", err)
	}

	// Verify warn-once log lines.
	logs := logBuf.String()
	if count := strings.Count(logs, "corrupt lifetime metrics record"); count != 1 {
		t.Fatalf("expected exactly 1 corrupt lifetime metrics warning, got %d:\n%s", count, logs)
	}
	if count := strings.Count(logs, "corrupt unique-client metadata"); count != 1 {
		t.Fatalf("expected exactly 1 corrupt unique-client metadata warning, got %d:\n%s", count, logs)
	}

	// 3. Corrupt legacy JSON file also degrades to zero and warns once.
	t.Run("corrupt_legacy_json", func(t *testing.T) {
		testExtenderState(t)
		logBuf.Reset()
		legacyPath := lifetimeMetricsPath()
		if err := os.WriteFile(legacyPath, []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		lm2 := loadLifetimeMetrics(legacyPath)
		lm2.initialize()
		lm2.AddTraffic(50, 100)
		lm2.Flush()
		b, m := lm2.TrafficTotals()
		if b != 50 || m != 100 {
			t.Fatalf("corrupt legacy recovery: bill=%d moved=%d, want 50/100", b, m)
		}
		if count := strings.Count(logBuf.String(), "corrupt legacy lifetime file"); count != 1 {
			t.Fatalf("expected exactly 1 corrupt legacy warning, got %d:\n%s", count, logBuf.String())
		}
	})

	// 4. Corrupt key/value entry inside lifetime_clients bucket is skipped with one warning while keeping valid entries.
	t.Run("corrupt_client_bucket_entry", func(t *testing.T) {
		testExtenderState(t)
		logBuf.Reset()
		s, err := openProviderStoreForProcess()
		if err != nil {
			t.Fatal(err)
		}
		d := filepath.Dir(lifetimeMetricsPath())
		ct1 := newClientIdentityTracker(d)
		ct1.now = func() time.Time { return now }
		ct1.Observe("good-client", now)
		ct1.Flush()

		if err := s.update(func(tx *bbolt.Tx) error {
			cb := tx.Bucket([]byte(providerStoreBucketLifetimeClients))
			return cb.Put([]byte("short-key"), []byte("bad"))
		}); err != nil {
			t.Fatal(err)
		}

		ct2 := newClientIdentityTracker(d)
		ct2.now = func() time.Time { return now }
		ct2.initialize()
		ct2.refresh()
		if got := ct2.Snapshot(now).Lifetime; got != 1 {
			t.Fatalf("valid client must survive corrupt entry: lifetime=%d, want 1", got)
		}
		if count := strings.Count(logBuf.String(), "corrupt unique-client entry"); count != 1 {
			t.Fatalf("expected exactly 1 corrupt entry warning, got %d:\n%s", count, logBuf.String())
		}
	})
}

func TestLifetimeReplayMarkerSurvivesTTLAndCapWhileJournalRemainsOnDisk(t *testing.T) {
	dir := t.TempDir()
	store, err := openProviderStore(filepath.Join(dir, providerStoreFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	j := lifetimeJournal{
		Version: 1,
		ID:      "ffffffffffffffffffffffffffffffff",
		Delta:   lifetimeTotals{PQEOpens: 3, BillableBytes: 100, MovedBytes: 250},
	}
	jPath, err := publishLifetimeJournal(dir, j)
	if err != nil {
		t.Fatal(err)
	}
	// Apply J at t0 while removal fails so J remains on disk.
	origRemove := lifetimeJournalRemove
	t.Cleanup(func() { lifetimeJournalRemove = origRemove })
	blockJ := true
	lifetimeJournalRemove = func(p string) error {
		if blockJ && p == jPath {
			return errors.New("simulated unlink failure")
		}
		return origRemove(p)
	}

	if applyErr, cleanupErr := replayLifetimeJournals(store, dir, t0, nil, nil); applyErr != nil || cleanupErr == nil {
		t.Fatalf("first replay: applyErr=%v cleanupErr=%v, want nil and unlink error", applyErr, cleanupErr)
	}

	// Past the 24h TTL, publish K sorting BEFORE J while J is still on disk.
	t1 := t0.Add(25 * time.Hour)
	k := lifetimeJournal{
		Version: 1,
		ID:      "00000000000000000000000000000001",
		Delta:   lifetimeTotals{PQEOpens: 1, BillableBytes: 10, MovedBytes: 20},
	}
	if _, err := publishLifetimeJournal(dir, k); err != nil {
		t.Fatal(err)
	}
	if applyErr, cleanupErr := replayLifetimeJournals(store, dir, t1, nil, nil); applyErr != nil || cleanupErr == nil {
		t.Fatalf("TTL replay: applyErr=%v cleanupErr=%v, want nil and unlink error", applyErr, cleanupErr)
	}
	var rec lifetimeRecord
	found, err := store.load(providerStoreBucketState, lifetimeRecordKey, &rec)
	if err != nil || !found {
		t.Fatalf("load record: found=%t err=%v", found, err)
	}
	if rec.PQEOpens != 4 || rec.BillableBytes != 110 || rec.MovedBytes != 270 {
		t.Fatalf("after TTL replay: pqe=%d bill=%d moved=%d, want 4/110/270 (J was double-applied)", rec.PQEOpens, rec.BillableBytes, rec.MovedBytes)
	}

	// Also exceed the 256-entry applied cap with newer journals while J stays on disk.
	t2 := t1.Add(time.Hour)
	for i := 0; i < lifetimeAppliedMax+20; i++ {
		id := fmt.Sprintf("1000000000000000000000000000%04x", i)
		extra := lifetimeJournal{
			Version: 1,
			ID:      id,
			Delta:   lifetimeTotals{BillableBytes: 1},
		}
		if _, err := publishLifetimeJournal(dir, extra); err != nil {
			t.Fatal(err)
		}
	}
	if applyErr, cleanupErr := replayLifetimeJournals(store, dir, t2, nil, nil); applyErr != nil || cleanupErr == nil {
		t.Fatalf("cap replay: applyErr=%v cleanupErr=%v, want nil and unlink error", applyErr, cleanupErr)
	}
	found, err = store.load(providerStoreBucketState, lifetimeRecordKey, &rec)
	if err != nil || !found {
		t.Fatalf("load record after cap: found=%t err=%v", found, err)
	}
	wantBill := uint64(110 + lifetimeAppliedMax + 20)
	if rec.PQEOpens != 4 || rec.BillableBytes != wantBill || rec.MovedBytes != 270 {
		t.Fatalf("after cap replay: pqe=%d bill=%d moved=%d, want 4/%d/270", rec.PQEOpens, rec.BillableBytes, rec.MovedBytes, wantBill)
	}

	// Once J becomes removable, retry removes it without double-applying.
	blockJ = false
	if applyErr, cleanupErr := replayLifetimeJournals(store, dir, t2.Add(time.Minute), nil, nil); applyErr != nil || cleanupErr != nil {
		t.Fatalf("cleanup replay: applyErr=%v cleanupErr=%v", applyErr, cleanupErr)
	}
	if _, err := os.Stat(jPath); !os.IsNotExist(err) {
		t.Fatalf("expected J to be removed after cleanup retry, stat err=%v", err)
	}
}

func TestLifetimeTrafficCommitAndResetProceedWhenAppliedJournalUnlinkFails(t *testing.T) {
	testExtenderState(t)
	legacyPath := lifetimeMetricsPath()
	dir := filepath.Dir(legacyPath)
	now := time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC)

	j, err := newLifetimeJournal(lifetimeTotals{PQEOpens: 2, BillableBytes: 50, MovedBytes: 120}, 0)
	if err != nil {
		t.Fatal(err)
	}
	jPath, err := publishLifetimeJournal(dir, j)
	if err != nil {
		t.Fatal(err)
	}

	origRemove := lifetimeJournalRemove
	t.Cleanup(func() { lifetimeJournalRemove = origRemove })
	blockRemove := true
	lifetimeJournalRemove = func(p string) error {
		if blockRemove && p == jPath {
			return errors.New("simulated unlink failure")
		}
		return origRemove(p)
	}

	lm := loadLifetimeMetrics(legacyPath)
	lm.now = func() time.Time { return now }
	lm.AddTraffic(30, 80)
	lm.Flush()

	// Both the journal and local pending deltas must be durable in bbolt.
	reloaded := loadLifetimeMetrics(legacyPath)
	reloaded.now = func() time.Time { return now }
	reloaded.initialize()
	pqe, _, _, _, _, _, bill := reloaded.Snapshot()
	_, moved := reloaded.TrafficTotals()
	if pqe != 2 || bill != 80 || moved != 200 {
		t.Fatalf("committed despite unlink error = pqe:%d bill:%d moved:%d, want 2/80/200", pqe, bill, moved)
	}

	// ResetTraffic must also succeed and advance epoch while J still cannot be unlinked.
	if err := lm.ResetTraffic(); err != nil {
		t.Fatalf("ResetTraffic blocked by applied journal unlink failure: %v", err)
	}
	pqe, _, _, _, _, _, bill = lm.Snapshot()
	_, moved = lm.TrafficTotals()
	if pqe != 2 || bill != 0 || moved != 0 {
		t.Fatalf("after ResetTraffic = pqe:%d bill:%d moved:%d, want 2/0/0", pqe, bill, moved)
	}

	// Once unlink works again, idle MaybeFlush retries cleanup without double-counting.
	blockRemove = false
	if !lm.MaybeFlush(now.Add(10 * time.Minute)) {
		t.Fatal("expected MaybeFlush to retry pending journal cleanup")
	}
	if _, err := os.Stat(jPath); !os.IsNotExist(err) {
		t.Fatalf("expected J to be removed on cleanup retry, stat err=%v", err)
	}
	pqe, _, _, _, _, _, bill = lm.Snapshot()
	_, moved = lm.TrafficTotals()
	if pqe != 2 || bill != 0 || moved != 0 {
		t.Fatalf("after cleanup retry = pqe:%d bill:%d moved:%d, want 2/0/0", pqe, bill, moved)
	}
}

func TestLifetimeClientsCommitProceedsWhenAppliedJournalUnlinkFails(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)

	seed := newClientIdentityTracker("")
	seed.Observe("journal-client", now)
	deltas := seed.collectDirty()
	j, err := newLifetimeClientsJournal(deltas, 0)
	if err != nil {
		t.Fatal(err)
	}
	jPath, err := publishLifetimeClientsJournal(dir, j)
	if err != nil {
		t.Fatal(err)
	}

	origRemove := lifetimeJournalRemove
	t.Cleanup(func() { lifetimeJournalRemove = origRemove })
	blockRemove := true
	lifetimeJournalRemove = func(p string) error {
		if blockRemove && p == jPath {
			return errors.New("simulated unlink failure")
		}
		return origRemove(p)
	}

	tr := newClientIdentityTracker(dir)
	tr.now = func() time.Time { return now }
	tr.Observe("local-client", now)
	tr.Flush()

	// Reload from bbolt and confirm local dirty digests were persisted despite unlink error.
	reloaded := newClientIdentityTracker(dir)
	reloaded.now = func() time.Time { return now }
	reloaded.initialize()
	if got := reloaded.Snapshot(now).Lifetime; got != 2 {
		t.Fatalf("reloaded lifetime = %d, want 2 (journal + local client persisted)", got)
	}

	// Once unlink works again, idle MaybeFlush retries cleanup and removes the file.
	blockRemove = false
	if !tr.MaybeFlush(now.Add(time.Minute)) {
		t.Fatal("expected MaybeFlush to retry pending client journal cleanup")
	}
	if _, err := os.Stat(jPath); !os.IsNotExist(err) {
		t.Fatalf("expected client journal to be removed on cleanup retry, stat err=%v", err)
	}
}

func TestLifetimeClientsRetryRecoveryOnIdleSuccessor(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)

	first := newClientIdentityTracker(dir)
	first.now = func() time.Time { return now }
	first.Observe("pre-client", now)
	first.Flush()

	drain := newClientIdentityTracker("")
	drain.Observe("drain-client", now.Add(time.Second))
	j, err := newLifetimeClientsJournal(drain.collectDirty(), 0)
	if err != nil {
		t.Fatal(err)
	}
	jPath, err := publishLifetimeClientsJournal(dir, j)
	if err != nil {
		t.Fatal(err)
	}
	origRead := lifetimeJournalReadFile
	t.Cleanup(func() { lifetimeJournalReadFile = origRead })
	failRead := true
	lifetimeJournalReadFile = func(p string) ([]byte, error) {
		if failRead && p == jPath {
			return nil, errors.New("simulated transient read failure")
		}
		return origRead(p)
	}

	successor := newClientIdentityTracker(dir)
	successor.now = func() time.Time { return now.Add(2 * time.Second) }
	successor.initialize()
	if got := successor.Snapshot(now.Add(2 * time.Second)).Lifetime; got != 1 {
		t.Fatalf("initial snapshot before journal becomes readable = %d, want 1", got)
	}

	// File becomes readable while successor remains completely idle.
	failRead = false
	if !successor.MaybeFlush(now.Add(20 * time.Second)) {
		t.Fatal("idle successor must retry unfinished client journal replay")
	}
	if got := successor.Snapshot(now.Add(20 * time.Second)).Lifetime; got != 2 {
		t.Fatalf("after idle replay retry: lifetime=%d, want 2", got)
	}
	if successor.MaybeFlush(now.Add(2 * time.Minute)) {
		t.Fatal("idle successor must stop flushing once replay succeeded")
	}
}

func TestLifetimeMetricsRetryStartupRecoveryWhenIdle(t *testing.T) {
	testExtenderState(t)
	legacyPath := lifetimeMetricsPath()
	dir := filepath.Dir(legacyPath)
	now := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)

	first := loadLifetimeMetrics(legacyPath)
	first.now = func() time.Time { return now }
	first.AddAll(5, 0, 0, 0, 0, 0, 500, 1200)
	first.Flush()

	j, err := newLifetimeJournal(lifetimeTotals{PQEOpens: 2, BillableBytes: 100, MovedBytes: 300}, 0)
	if err != nil {
		t.Fatal(err)
	}
	jPath, err := publishLifetimeJournal(dir, j)
	if err != nil {
		t.Fatal(err)
	}
	origRead := lifetimeJournalReadFile
	t.Cleanup(func() { lifetimeJournalReadFile = origRead })
	failRead := true
	lifetimeJournalReadFile = func(p string) ([]byte, error) {
		if failRead && p == jPath {
			return nil, errors.New("simulated transient read failure")
		}
		return origRead(p)
	}

	successor := loadLifetimeMetrics(legacyPath)
	successor.now = func() time.Time { return now.Add(2 * time.Second) }
	successor.initialize()

	pqeBefore, _, _, _, _, _, billBefore := successor.Snapshot()
	_, movedBefore := successor.TrafficTotals()
	if pqeBefore != 5 || billBefore != 500 || movedBefore != 1200 {
		t.Fatalf("committed totals while replay is blocked: pqe=%d bill=%d moved=%d, want 5/500/1200", pqeBefore, billBefore, movedBefore)
	}

	// File becomes readable while successor stays idle (no counter deltas added).
	failRead = false
	if !successor.MaybeFlush(now.Add(10 * time.Second)) {
		t.Fatal("idle successor must retry incomplete startup recovery on next collector tick")
	}
	pqe, _, _, _, _, _, bill := successor.Snapshot()
	_, moved := successor.TrafficTotals()
	if pqe != 7 || bill != 600 || moved != 1500 {
		t.Fatalf("after startup recovery retry: pqe=%d bill=%d moved=%d, want 7/600/1500", pqe, bill, moved)
	}
	if successor.MaybeFlush(now.Add(10 * time.Minute)) {
		t.Fatal("idle successor must stop flushing once startup recovery completed")
	}
}

func TestLifetimeMetricsRecoveryWithRetainedJournal(t *testing.T) {
	for _, tc := range []struct {
		name           string
		renameSucceeds bool
	}{
		{name: "unpublished_retained_journal", renameSucceeds: false},
		{name: "ambiguous_prior_application", renameSucceeds: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testExtenderState(t)
			legacyPath := lifetimeMetricsPath()
			dir := filepath.Dir(legacyPath)
			now := time.Date(2026, 12, 2, 16, 30, 0, 0, time.UTC)

			first := loadLifetimeMetrics(legacyPath)
			first.now = func() time.Time { return now }
			first.AddAll(5, 0, 0, 0, 0, 0, 500, 1200)
			first.Flush()

			blocked, err := newLifetimeJournal(lifetimeTotals{PQEOpens: 2, BillableBytes: 100, MovedBytes: 300}, 0)
			if err != nil {
				t.Fatal(err)
			}
			blockedPath, err := publishLifetimeJournal(dir, blocked)
			if err != nil {
				t.Fatal(err)
			}

			successor := loadLifetimeMetrics(legacyPath)
			successor.now = func() time.Time { return now.Add(2 * time.Second) }

			// Force a retained in-memory journal before startup load completes.
			releaseProviderStore()
			origRename := providerStoreDurableRename
			t.Cleanup(func() { providerStoreDurableRename = origRename })
			providerStoreDurableRename = func(from, to string) error {
				if tc.renameSucceeds {
					if err := os.Rename(from, to); err != nil {
						return err
					}
					return errors.New("simulated post-rename dir sync failure")
				}
				return errors.New("simulated pre-rename failure")
			}
			successor.AddAll(3, 0, 0, 0, 0, 0, 200, 400)
			successor.Flush()
			providerStoreDurableRename = origRename
			if err := restoreProviderStoreAfterAbortedHandoff(); err != nil {
				t.Fatal(err)
			}

			// Add local pending deltas after the retained journal was captured.
			successor.AddAll(1, 0, 0, 0, 0, 0, 50, 150)

			origRead := lifetimeJournalReadFile
			t.Cleanup(func() { lifetimeJournalReadFile = origRead })
			failRead := true
			lifetimeJournalReadFile = func(p string) ([]byte, error) {
				if failRead && p == blockedPath {
					return nil, errors.New("simulated transient read failure")
				}
				return origRead(p)
			}

			successor.initialize()

			pqeBefore, _, _, _, _, _, billBefore := successor.Snapshot()
			_, movedBefore := successor.TrafficTotals()
			if pqeBefore != 9 || billBefore != 750 || movedBefore != 1750 {
				t.Fatalf("while unrelated journal is blocked: pqe=%d bill=%d moved=%d, want 9/750/1750", pqeBefore, billBefore, movedBefore)
			}

			failRead = false
			if !successor.MaybeFlush(now.Add(10 * time.Second)) {
				t.Fatal("expected recovery retry to succeed once blocked journal becomes readable")
			}
			pqe, _, _, _, _, _, bill := successor.Snapshot()
			_, moved := successor.TrafficTotals()
			if pqe != 11 || bill != 850 || moved != 2050 {
				t.Fatalf("after recovery: pqe=%d bill=%d moved=%d, want 11/850/2050", pqe, bill, moved)
			}
		})
	}
}

func TestLifetimeResetTrafficPreservesUnpublishedJournalOperationalCounters(t *testing.T) {
	t.Run("unpublished_before_rename", func(t *testing.T) {
		testExtenderState(t)
		now := time.Date(2026, 12, 2, 17, 0, 0, 0, time.UTC)

		lm := loadLifetimeMetrics(lifetimeMetricsPath())
		lm.now = func() time.Time { return now }
		lm.AddAll(5, 0, 0, 0, 0, 0, 500, 1000)
		if err := lm.prepareHandoff(); err != nil {
			t.Fatal(err)
		}
		releaseProviderStore()

		origRename := providerStoreDurableRename
		t.Cleanup(func() { providerStoreDurableRename = origRename })
		providerStoreDurableRename = func(from, to string) error {
			return errors.New("simulated failure before rename")
		}
		lm.AddAll(3, 0, 0, 0, 0, 0, 400, 900)
		lm.Flush() // retains lm.journal in memory; no file published

		providerStoreDurableRename = origRename
		if err := restoreProviderStoreAfterAbortedHandoff(); err != nil {
			t.Fatal(err)
		}
		if err := lm.ResetTraffic(); err != nil {
			t.Fatalf("ResetTraffic: %v", err)
		}
		pqe, _, _, _, _, _, bill := lm.Snapshot()
		_, moved := lm.TrafficTotals()
		if pqe != 8 || bill != 0 || moved != 0 {
			t.Fatalf("after ResetTraffic = pqe:%d bill:%d moved:%d, want 8/0/0", pqe, bill, moved)
		}
	})

	t.Run("ambiguous_rename_no_double_count", func(t *testing.T) {
		testExtenderState(t)
		now := time.Date(2026, 12, 2, 17, 30, 0, 0, time.UTC)

		lm := loadLifetimeMetrics(lifetimeMetricsPath())
		lm.now = func() time.Time { return now }
		lm.AddAll(5, 0, 0, 0, 0, 0, 500, 1000)
		if err := lm.prepareHandoff(); err != nil {
			t.Fatal(err)
		}
		releaseProviderStore()

		origRename := providerStoreDurableRename
		t.Cleanup(func() { providerStoreDurableRename = origRename })
		providerStoreDurableRename = func(from, to string) error {
			if err := origRename(from, to); err != nil {
				return err
			}
			return errors.New("directory sync outcome unknown")
		}
		lm.AddAll(3, 0, 0, 0, 0, 0, 400, 900)
		lm.Flush() // file published AND lm.journal retained

		providerStoreDurableRename = origRename
		if err := restoreProviderStoreAfterAbortedHandoff(); err != nil {
			t.Fatal(err)
		}
		if err := lm.ResetTraffic(); err != nil {
			t.Fatalf("ResetTraffic: %v", err)
		}
		pqe, _, _, _, _, _, bill := lm.Snapshot()
		_, moved := lm.TrafficTotals()
		if pqe != 8 || bill != 0 || moved != 0 {
			t.Fatalf("after ambiguous ResetTraffic = pqe:%d bill:%d moved:%d, want 8/0/0", pqe, bill, moved)
		}
	})
}

func TestLifetimeResetTrafficAndFoldLockOrderNoDeadlock(t *testing.T) {
	if os.Getenv("SN_LIFETIME_LOCK_TEST_CHILD") != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLifetimeResetTrafficAndFoldLockOrderNoDeadlock$", "-test.timeout=15s")
		cmd.Env = append(os.Environ(), "SN_LIFETIME_LOCK_TEST_CHILD=1")
		output, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Fatalf("deadlock scenario timed out: %s", output)
		}
		if err != nil {
			t.Fatalf("deadlock scenario failed: %v: %s", err, output)
		}
		return
	}
	if os.Getenv("SN_LIFETIME_FORCE_DEADLOCK") == "1" {
		lifetimeFoldMu.Lock()
	}
	testExtenderState(t)
	prevStore := lifetimeStore
	lifetimeStore = newProcessLifetimeMetrics()
	t.Cleanup(func() { lifetimeStore = prevStore })
	resetLifetimeFoldState(t)
	resetProxyEarnBandwidthForTest()
	t.Cleanup(resetProxyEarnBandwidthForTest)

	bw := &bandwidth.ProxyBandwidth{}
	publishProxyEarnBandwidth("203.0.113.55:1080", bw)
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	foldLifetimeCountersNow(now)

	// Force deterministic overlap: while ResetTraffic is inside openStore,
	// trigger foldLifetimeCountersNow so reversed lock order deadlocks immediately.
	origOpen := lifetimeStore.openStore
	t.Cleanup(func() { lifetimeStore.openStore = origOpen })
	inReset := make(chan struct{})
	counted := make(chan struct{})
	var signalOnce sync.Once
	lifetimeStore.openStore = func() (*providerStore, error) {
		signalOnce.Do(func() {
			close(inReset)
			<-counted
		})
		return origOpen()
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		<-inReset
		bw.BillableRx.Add(100)
		bw.TotalRx.Add(250)
		close(counted)
		foldLifetimeCountersNow(now.Add(time.Second))
	}()

	go func() {
		defer wg.Done()
		if err := lifetimeStore.ResetTraffic(); err != nil {
			t.Errorf("ResetTraffic: %v", err)
		}
	}()

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock between ResetTraffic and foldLifetimeCountersNow")
	}
	if bill, moved := lifetimeStore.TrafficTotals(); bill != 0 || moved != 0 {
		t.Fatalf("pre-reset bytes leaked past reset/reanchor: bill=%d moved=%d, want 0/0", bill, moved)
	}
}

func shortenLifetimeHandoffFlush(t *testing.T) {
	t.Helper()
	origRetry, origTimeout := lifetimeHandoffFlushRetry, lifetimeHandoffFlushTimeout
	lifetimeHandoffFlushRetry = 5 * time.Millisecond
	lifetimeHandoffFlushTimeout = 60 * time.Millisecond
	t.Cleanup(func() {
		lifetimeHandoffFlushRetry, lifetimeHandoffFlushTimeout = origRetry, origTimeout
	})
}

func TestLifetimeHandoffContainerExecAbortsWhenFinalFlushFails(t *testing.T) {
	testExtenderState(t)
	shortenLifetimeHandoffFlush(t)
	if providerStoreInstance() == nil {
		t.Fatal("store did not open")
	}
	lifetimeStore.initialize()
	lifetimeStore.AddTraffic(500, 1200)

	// Make both bbolt and journal publication fail so outgoing state cannot be persisted.
	origOpen := lifetimeStore.openStore
	t.Cleanup(func() { lifetimeStore.openStore = origOpen })
	lifetimeStore.openStore = func() (*providerStore, error) {
		return nil, errors.New("simulated bbolt failure")
	}
	failJournalRename(t)

	var execed atomic.Bool
	containerHandoffForTest(t, func() {}, func() error {
		execed.Store(true)
		return nil
	})
	var yielded bool
	t.Cleanup(RegisterCoordinatorCloser(func() { yielded = true }))
	oldExit := exitFunc
	t.Cleanup(func() { exitFunc = oldExit })
	exitCode := 0
	exitFunc = func(code int) {
		if !yielded {
			t.Error("exit before coordinator teardown")
		}
		exitCode = code
	}

	err := runHotSwapParentHandoff(context.Background(), func() {}, docopt.Opts{})
	if err == nil || execed.Load() {
		t.Fatalf("in-place exec proceeded despite failed final lifetime flush: execed=%t err=%v", execed.Load(), err)
	}
	if !yielded || exitCode == 0 {
		t.Fatalf("failed flush after teardown: yielded=%t exit=%d", yielded, exitCode)
	}
}

func TestLifetimeHandoffFinalFlushRetriesAndFallsBackToJournal(t *testing.T) {
	t.Run("drain_retries_transient_rename_failure", func(t *testing.T) {
		testExtenderState(t)
		shortenLifetimeHandoffFlush(t)
		now := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)

		lifetimeStore.initialize()
		uniqueClients.initialize()
		releaseProviderStore()

		lifetimeStore.AddTraffic(300, 700)
		uniqueClients.Observe("drain-retry-client", now)

		origRename := providerStoreDurableRename
		t.Cleanup(func() { providerStoreDurableRename = origRename })
		var attempts atomic.Int32
		providerStoreDurableRename = func(from, to string) error {
			if attempts.Add(1) <= 2 {
				return errors.New("transient rename error")
			}
			return origRename(from, to)
		}

		if err := flushLifetimeForHandoff(); err != nil {
			t.Fatalf("flushLifetimeForHandoff should succeed on retry: %v", err)
		}
		if err := restoreProviderStoreAfterAbortedHandoff(); err != nil {
			t.Fatal(err)
		}
		reloaded := loadLifetimeMetrics(lifetimeMetricsPath())
		reloaded.initialize()
		if bill, moved := reloaded.TrafficTotals(); bill != 300 || moved != 700 {
			t.Fatalf("replayed drain traffic = %d/%d, want 300/700", bill, moved)
		}
		reloadedClients := newClientIdentityTracker(filepath.Dir(lifetimeMetricsPath()))
		reloadedClients.initialize()
		if got := reloadedClients.Snapshot(now).Lifetime; got != 1 {
			t.Fatalf("replayed drain clients = %d, want 1", got)
		}
	})

	t.Run("exec_falls_back_to_journal_when_bbolt_fails", func(t *testing.T) {
		testExtenderState(t)
		shortenLifetimeHandoffFlush(t)
		now := time.Date(2026, 12, 2, 20, 30, 0, 0, time.UTC)

		lifetimeStore.initialize()
		uniqueClients.initialize()
		lifetimeStore.AddTraffic(450, 950)
		uniqueClients.Observe("fallback-client", now)

		origTrafficOpen := lifetimeStore.openStore
		origClientsOpen := uniqueClients.openStore
		t.Cleanup(func() {
			lifetimeStore.openStore = origTrafficOpen
			uniqueClients.openStore = origClientsOpen
		})
		lifetimeStore.openStore = func() (*providerStore, error) {
			return nil, errors.New("bbolt unavailable")
		}
		uniqueClients.openStore = func() (*providerStore, error) {
			return nil, errors.New("bbolt unavailable")
		}

		if err := flushLifetimeForHandoff(); err != nil {
			t.Fatalf("flushLifetimeForHandoff fallback should publish journals: %v", err)
		}

		reloaded := loadLifetimeMetrics(lifetimeMetricsPath())
		reloaded.initialize()
		if bill, moved := reloaded.TrafficTotals(); bill != 450 || moved != 950 {
			t.Fatalf("replayed fallback traffic = %d/%d, want 450/950", bill, moved)
		}
		reloadedClients := newClientIdentityTracker(filepath.Dir(lifetimeMetricsPath()))
		reloadedClients.initialize()
		if got := reloadedClients.Snapshot(now).Lifetime; got != 1 {
			t.Fatalf("replayed fallback clients = %d, want 1", got)
		}
	})
}

func TestLifetimePostDrainCatchUpDoesNotDoubleCountParentDrainBytes(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetProxyEarnBandwidthForTest()
	t.Cleanup(resetProxyEarnBandwidthForTest)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)

	now := time.Date(2026, 12, 2, 21, 0, 0, 0, time.UTC)
	dir := filepath.Dir(lifetimeMetricsPath())

	// Seed pre-takeover lifetime totals in bbolt (600+400 billable, 1500+1000 moved).
	seed := loadLifetimeMetrics(lifetimeMetricsPath())
	seed.now = func() time.Time { return now }
	seed.AddTraffic(1000, 2500)
	seed.Flush()

	// Parent writes pre-takeover counters to the metrics counter store.
	parentCounters := newTestMetricsCounterStore(t)
	parentCounters.setProxy(0, minerMetricsProxyCounters{BillableRx: 600, TotalRx: 1500})
	parentCounters.setProxy(1, minerMetricsProxyCounters{BillableTx: 400, TotalTx: 1000})
	if err := parentCounters.store.flush(); err != nil {
		t.Fatalf("seed parent counters: %v", err)
	}

	// Successor registers direct slot (0) and proxy slot (1) and takes over.
	succCounters := swapMetricsCounterStore(t, parentCounters.path)
	registry := bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(registry)
	directBw := registry.Register(0)
	proxyBw := registry.Register(1)
	publishProxyEarnBandwidth("203.0.113.10:1080", proxyBw)

	if err := succCounters.catchUp(); err != nil {
		t.Fatalf("takeover catchUp: %v", err)
	}
	lifetimeStore.initialize()
	// First collector tick establishes baselines on the successor.
	foldLifetimeCountersNow(now)

	// Successor serves live traffic after the last fold and BEFORE post-drain catch-up.
	directBw.BillableRx.Add(50)
	directBw.TotalRx.Add(120)
	proxyBw.BillableTx.Add(30)
	proxyBw.TotalTx.Add(80)

	// Draining parent moves +100/+200 on direct slot and +70/+140 on proxy slot,
	// publishes its handoff delta journal, and writes final metrics counters.
	drainJournal, err := newLifetimeJournal(lifetimeTotals{BillableBytes: 170, MovedBytes: 340}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishLifetimeJournal(dir, drainJournal); err != nil {
		t.Fatal(err)
	}
	parentCounters.setProxy(0, minerMetricsProxyCounters{BillableRx: 700, TotalRx: 1700})
	parentCounters.setProxy(1, minerMetricsProxyCounters{BillableTx: 470, TotalTx: 1140})
	if err := parentCounters.store.flush(); err != nil {
		t.Fatalf("flush parent post-drain counters: %v", err)
	}

	// Post-drain catch-up replays the parent handoff delta and imports counter growth.
	refreshLifetimeStores()
	if err := succCounters.catchUp(); err != nil {
		t.Fatalf("post-drain catchUp: %v", err)
	}

	// Next lifetime fold must count live successor traffic (+80/+200) without
	// counting the imported parent drain delta (+170/+340) a second time.
	foldLifetimeCountersNow(now.Add(10 * time.Second))

	bill, moved := lifetimeStore.TrafficTotals()
	// 1000 pre-takeover + 170 parent drain + 80 live successor = 1250
	// 2500 pre-takeover + 340 parent drain + 200 live successor = 3040
	if bill != 1250 || moved != 3040 {
		t.Fatalf("post-drain lifetime totals = %d/%d, want 1250/3040", bill, moved)
	}
}

func TestLifetimeDirectPendingTrafficAcrossReset(t *testing.T) {
	dir := t.TempDir()
	db, err := openProviderStore(filepath.Join(dir, providerStoreFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 2, 17, 0, 0, 0, time.UTC)
	newTracker := func() *lifetimeMetrics {
		lm := loadLifetimeMetrics(filepath.Join(dir, "lifetime_metrics.json"))
		lm.openStore = func() (*providerStore, error) { return db, nil }
		lm.now = func() time.Time { return now }
		lm.initialize()
		return lm
	}
	parent, successor := newTracker(), newTracker()
	parent.AddTraffic(20, 30)
	if err := successor.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	parent.AddTraffic(40, 50)
	if err := parent.FlushErr(); err != nil {
		t.Fatal(err)
	}
	if err := parent.FlushErr(); err != nil {
		t.Fatal(err)
	}
	successor.refresh()
	if bill, moved := successor.TrafficTotals(); bill != 60 || moved != 80 {
		t.Fatalf("pending traffic = %d/%d, want 60/80", bill, moved)
	}
}

func TestLifetimeLegacyReadFailureRetriesMigration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lifetime_metrics.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := openProviderStore(filepath.Join(dir, providerStoreFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lm := newProcessLifetimeMetrics()
	if err := lm.initBboltLocked(store, path, time.Now()); err == nil {
		t.Fatal("unreadable legacy file initialized the database")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"billable_bytes":123}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := lm.initBboltLocked(store, path, time.Now()); err != nil {
		t.Fatal(err)
	}
	var record lifetimeRecord
	found, err := store.load(providerStoreBucketState, lifetimeRecordKey, &record)
	if err != nil || !found || record.BillableBytes != 123 {
		t.Fatalf("migrated record = %+v, found=%v, err=%v", record, found, err)
	}
}

// After a reset, a backward clock correction makes the live path accept
// observations stamped before the persisted boundary. A drain publishes them in
// a handoff journal stamped with the current reset generation, and replay used
// to drop every one at the same boundary: the accepted count vanished across
// the handoff. An older generation's entries must still stay out.
func TestLifetimeClientJournalReplayKeepsTheCurrentResetGeneration(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	reset := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	corrected := reset.Add(-2 * time.Hour)

	parent := newClientIdentityTracker(dir)
	parent.now = func() time.Time { return reset }
	parent.initialize()
	if err := parent.Reset(reset); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if epoch := parent.currentEpoch(); epoch != 1 {
		t.Fatalf("reset epoch = %d, want 1", epoch)
	}

	// The clock is corrected two hours back after the reset. The live path
	// admits the observation, and the released store's publication path
	// stamps the journal with the generation that admitted it.
	parent.now = func() time.Time { return corrected }
	parent.Observe("post-correction-client", corrected)
	if got := parent.Snapshot(corrected).Lifetime; got != 1 {
		t.Fatalf("the live path dropped the observation: lifetime=%d, want 1", got)
	}
	if err := parent.publishPendingClientJournalLocked(dir); err != nil {
		t.Fatalf("publish journal: %v", err)
	}

	// The successor loads the store and replays the journal at the corrected
	// clock: the journal's generation is the store's, so the observation is
	// not pre-reset residue.
	successor := newClientIdentityTracker(dir)
	successor.now = func() time.Time { return corrected }
	successor.initialize()
	if got := successor.Snapshot(corrected); got.Lifetime != 1 || got.Day != 1 {
		t.Fatalf("successor after replay = lifetime %d day %d, want 1/1", got.Lifetime, got.Day)
	}

	// The journal's generation, not the clock read at replay, decides. A
	// second observation after the correction is published the same way, and
	// the successor replays it after the clock has been corrected back above
	// the boundary. It was counted live in this generation, so it stays
	// counted.
	parent.Observe("post-correction-client-2", corrected)
	if err := parent.publishPendingClientJournalLocked(dir); err != nil {
		t.Fatalf("publish second journal: %v", err)
	}
	repaired := reset.Add(30 * time.Minute)
	successor.now = func() time.Time { return repaired }
	successor.refresh()
	if got := successor.Snapshot(repaired); got.Lifetime != 2 || got.Day != 2 {
		t.Fatalf("successor after a clock-aware replay = lifetime %d day %d, want 2/2", got.Lifetime, got.Day)
	}

	// A journal from an older reset generation must not restore an entry the
	// boundary holds out, whatever the clock reads.
	if err := successor.Reset(corrected); err != nil {
		t.Fatalf("second reset: %v", err)
	}
	if epoch := successor.currentEpoch(); epoch != 2 {
		t.Fatalf("second reset epoch = %d, want 2", epoch)
	}
	older := newClientIdentityTracker("")
	older.Observe("pre-reset-generation-client", corrected)
	journal, err := newLifetimeClientsJournal(older.collectDirty(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishLifetimeClientsJournal(dir, journal); err != nil {
		t.Fatal(err)
	}
	successor.refresh()
	if got := successor.Snapshot(repaired).Lifetime; got != 0 {
		t.Fatalf("an older generation's journal restored %d clients, want 0", got)
	}
}

func TestLifetimeClientJournalReplayCorrectsFutureTimestamp(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	tr := newClientIdentityTracker(dir)
	tr.now = func() time.Time { return now }
	tr.Observe("client", now.Add(2*time.Hour))
	tr.Flush()
	parent := newClientIdentityTracker("")
	parent.Observe("client", now)
	j, err := newLifetimeClientsJournal(parent.collectDirty(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishLifetimeClientsJournal(dir, j); err != nil {
		t.Fatal(err)
	}
	if applyErr, cleanupErr := tr.replayClientJournalsLocked(providerStoreInstance(), dir, now); applyErr != nil || cleanupErr != nil {
		t.Fatalf("replay: %v %v", applyErr, cleanupErr)
	}
	if got := tr.Snapshot(now).Day; got != 1 {
		t.Fatalf("live replay count=%d, want 1", got)
	}
	restarted := newClientIdentityTracker(dir)
	restarted.now = func() time.Time { return now }
	restarted.initialize()
	if got := restarted.Snapshot(now).Day; got != 1 {
		t.Fatalf("reloaded replay count=%d, want 1", got)
	}
}

func TestLifetimeJournalRemovalSyncFailureKeepsMarker(t *testing.T) {
	dir := t.TempDir()
	store, err := openProviderStore(filepath.Join(dir, providerStoreFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now()
	j, err := newLifetimeJournal(lifetimeTotals{BillableBytes: 10}, 0)
	if err != nil {
		t.Fatal(err)
	}
	path, err := publishLifetimeJournal(dir, j)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	orig := lifetimeJournalSyncDir
	t.Cleanup(func() { lifetimeJournalSyncDir = orig })
	calls := 0
	lifetimeJournalSyncDir = func(string) error {
		calls++
		if calls > 1 {
			return errors.New("sync failed")
		}
		return nil
	}
	applyErr, cleanupErr := replayLifetimeJournals(store, dir, now, nil, nil)
	if applyErr != nil || cleanupErr == nil {
		t.Fatalf("apply=%v cleanup=%v", applyErr, cleanupErr)
	}
	// With sync still failing, a later unrelated journal must not prune the
	// first marker even when it is older than the retention window.
	k, err := newLifetimeJournal(lifetimeTotals{BillableBytes: 7}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishLifetimeJournal(dir, k); err != nil {
		t.Fatal(err)
	}
	applyErr, _ = replayLifetimeJournals(store, dir, now.Add(48*time.Hour), nil, nil)
	if applyErr != nil {
		t.Fatal(applyErr)
	}
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	lifetimeJournalSyncDir = orig
	applyErr, cleanupErr = replayLifetimeJournals(store, dir, now.Add(48*time.Hour), nil, nil)
	if applyErr != nil || cleanupErr != nil {
		t.Fatalf("replay apply=%v cleanup=%v", applyErr, cleanupErr)
	}
	var rec lifetimeRecord
	found, err := store.load(providerStoreBucketState, lifetimeRecordKey, &rec)
	if err != nil || !found || rec.BillableBytes != 17 {
		t.Fatalf("record=%+v found=%v err=%v", rec, found, err)
	}
}

func TestLifetimeClientsJournalRemovalReportsSyncFailure(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Now()
	source := newClientIdentityTracker("")
	source.Observe("client", now)
	j, err := newLifetimeClientsJournal(source.collectDirty(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishLifetimeClientsJournal(dir, j); err != nil {
		t.Fatal(err)
	}
	orig := lifetimeJournalSyncDir
	t.Cleanup(func() { lifetimeJournalSyncDir = orig })
	calls := 0
	lifetimeJournalSyncDir = func(string) error {
		calls++
		if calls > 1 {
			return errors.New("sync failed")
		}
		return nil
	}
	tr := newClientIdentityTracker(dir)
	applyErr, cleanupErr := tr.replayClientJournalsLocked(providerStoreInstance(), dir, now)
	if applyErr != nil || cleanupErr == nil {
		t.Fatalf("apply=%v cleanup=%v", applyErr, cleanupErr)
	}
	if got := tr.Snapshot(now).Lifetime; got != 1 {
		t.Fatalf("replayed clients=%d, want 1", got)
	}
}

func TestLifetimeFoldLockAvailableAfterDeadlock(t *testing.T) {
	lifetimeFoldMu.Lock()
	lifetimeFoldMu.Unlock()
}

func TestLifetimeDeadlockDoesNotBlockFollowingTests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^(TestLifetimeResetTrafficAndFoldLockOrderNoDeadlock|TestLifetimeFoldLockAvailableAfterDeadlock)$", "-test.timeout=30s")
	cmd.Env = append(os.Environ(), "SN_LIFETIME_FORCE_DEADLOCK=1")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil || err == nil || !strings.Contains(string(out), "deadlock scenario timed out") {
		t.Fatalf("deadlock did not fail in isolation: err=%v context=%v output=%s", err, ctx.Err(), out)
	}
}
