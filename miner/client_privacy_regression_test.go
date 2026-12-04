package miner

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

func TestClientPrivacyDoesNotPersistClientDigest(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	id := "abcdef12-3456-7890-abcd-ef1234567890"
	tracker := newClientIdentityTracker(dir)
	tracker.now = func() time.Time { return now }
	tracker.Observe(id, now)
	if err := tracker.FlushErr(); err != nil {
		t.Fatal(err)
	}
	closeProviderStore()
	data, err := os.ReadFile(filepath.Join(dir, providerStoreFileName))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != providerStoreFileName {
			t.Fatalf("unexpected state file %s", entry.Name())
		}
	}
	db, err := bbolt.Open(filepath.Join(dir, providerStoreFileName), 0600, &bbolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.View(func(tx *bbolt.Tx) error {
		state := tx.Bucket([]byte(providerStoreBucketState))
		if state == nil {
			t.Fatal("missing state bucket")
		}
		var saved map[string]any
		if err := json.Unmarshal(state.Get([]byte(providerStoreKeyLifetimeClientsMeta)), &saved); err != nil {
			return err
		}
		for key := range saved {
			if !slices.Contains([]string{"version", "since", "reset_epoch", "count", "applied"}, key) {
				t.Fatalf("unexpected client metadata field %s", key)
			}
		}
		if count, ok := saved["count"].(float64); !ok || count != 1 {
			t.Fatalf("saved client count = %v, want 1", saved["count"])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(id))
	if bytes.Contains(data, digest[:]) {
		t.Fatal("provider state contains a client digest")
	}
}
