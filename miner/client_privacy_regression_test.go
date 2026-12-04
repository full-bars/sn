package miner

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"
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
	digest := sha256.Sum256([]byte(id))
	if bytes.Contains(data, digest[:]) {
		t.Fatal("provider state contains a client digest")
	}
}
