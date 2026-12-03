package miner

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
	if err = replayLifetimeJournals(store, dir, now, nil, nil); err != nil {
		t.Fatal(err)
	}
	// Model a crash after the bbolt transaction but before durable removal.
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = replayLifetimeJournals(store, dir, now.Add(time.Minute), nil, nil); err != nil {
		t.Fatal(err)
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
func TestLifetimeHandoffResetEpochDropsStaleDrainDeltas(t *testing.T) {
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

	// Draining parent (still on epoch 0) flushes pre-reset traffic & clients.
	parentTraffic.AddAll(3, 0, 0, 0, 0, 0, 9999, 88888)
	parentTraffic.Flush()
	parentClients.Observe("stale-drain-client", now.Add(11*time.Second))
	parentClients.Flush()

	// Successor replays drain deltas: operational PQE adds, stale traffic/clients dropped.
	successorTraffic.refresh()
	successorClients.refresh()

	pqe, _, _, _, _, _, bill := successorTraffic.Snapshot()
	_, moved := successorTraffic.TrafficTotals()
	if pqe != 7 || bill != 77 || moved != 155 {
		t.Fatalf("post-reset traffic = pqe:%d bill:%d moved:%d, want 7/77/155", pqe, bill, moved)
	}
	csnap := successorClients.Snapshot(now.Add(15 * time.Second))
	if csnap.Lifetime != 1 || csnap.Day != 1 || csnap.Hour != 1 {
		t.Fatalf("post-reset clients = %+v, want 1/1/1", csnap)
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
	badTraffic := filepath.Join(dir, lifetimeJournalPrefix+"bad.json")
	badClients := filepath.Join(dir, lifetimeClientsJournalPrefix+"bad.json")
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
