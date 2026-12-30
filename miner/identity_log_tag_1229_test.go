package miner

import (
	"strings"
	"testing"
	"time"
)

// Every identity log line uses the [identity] tag; the old [hot-restart] and
// [jwt-store] tags are gone.
func TestIdentityLogsUseIdentityTag(t *testing.T) {
	old := pruneTestNow.Add(-100 * 24 * time.Hour)
	s, _ := pruneTestStore(t, map[string]clientJWTEntry{
		"x": {ClientID: "c1", MintedAt: old},
	})
	if _, ok := s.Get("x"); !ok {
		t.Fatal("setup")
	}
	s.SetConfigured([]string{})
	lines := captureImportant(t)
	if err := s.Put("z", clientJWTEntry{ClientID: "c3", MintedAt: pruneTestNow}); err != nil {
		t.Fatal(err)
	}
	if len(*lines) != 1 {
		t.Fatalf("expected one important line, got %v", *lines)
	}
	if !strings.Contains((*lines)[0], "[identity] pruned") {
		t.Fatalf("pruned line missing [identity] tag: %q", (*lines)[0])
	}
	for _, line := range *lines {
		if strings.Contains(line, "[hot-restart]") || strings.Contains(line, "[jwt-store]") {
			t.Fatalf("old identity tag survived: %q", line)
		}
	}
}
