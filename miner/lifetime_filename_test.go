package miner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLifetimeReplayRejectsInvalidFilenamesBeforeRead(t *testing.T) {
	for _, clients := range []bool{false, true} {
		t.Run(map[bool]string{false: "traffic", true: "clients"}[clients], func(t *testing.T) {
			dir := t.TempDir()
			store, err := openProviderStore(filepath.Join(dir, providerStoreFileName))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			prefix := lifetimeJournalPrefix
			if clients {
				prefix = lifetimeClientsJournalPrefix
			}
			invalid := filepath.Join(dir, prefix+"invalid.json")
			valid := filepath.Join(dir, prefix+strings.Repeat("a", 32)+".json")
			for _, path := range []string{invalid, valid} {
				if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			orig := lifetimeJournalReadFile
			t.Cleanup(func() { lifetimeJournalReadFile = orig })
			fail := errors.New("read failure")
			invalidReads := 0
			lifetimeJournalReadFile = func(path string) ([]byte, error) {
				if path == invalid {
					// An invalid name must be refused before any read, so this
					// count stays zero even though the read is made to fail.
					invalidReads++
					return nil, fail
				}
				if path == valid {
					return nil, fail
				}
				return orig(path)
			}
			replay := func() error {
				if clients {
					e, _ := newClientIdentityTracker(dir).replayClientJournalsLocked(store, dir, time.Now())
					return e
				}
				e, _ := replayLifetimeJournals(store, dir, time.Now(), nil, nil)
				return e
			}
			if err := replay(); !errors.Is(err, fail) {
				t.Fatalf("valid unreadable journal: %v", err)
			}
			if invalidReads != 0 {
				t.Fatalf("replay read the invalid filename %d times, want 0", invalidReads)
			}
			if err := os.Remove(valid); err != nil {
				t.Fatal(err)
			}
			if err := replay(); err != nil {
				t.Fatalf("invalid filename should be skipped: %v", err)
			}
			if invalidReads != 0 {
				t.Fatalf("replay read the invalid filename %d times, want 0", invalidReads)
			}
		})
	}
}
