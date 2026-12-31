package miner

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// A damaged provider_state.json is set aside and the run starts on defaults,
// instead of refusing every start until a person removes the file.
func TestStartupControlStateSetsACorruptFileAside(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	path, err := controlStatePath()
	if err != nil {
		t.Fatal(err)
	}
	damaged := []byte(`{"version":2,"values":{`)
	if err := os.WriteFile(path, damaged, 0600); err != nil {
		t.Fatal(err)
	}
	logs := captureImportant(t)

	state, err := loadStartupControlState()
	if !errors.Is(err, errControlStateCorrupt) || state == nil || len(state.values) != 0 {
		t.Fatalf("state=%+v err=%v, want empty state and errControlStateCorrupt", state, err)
	}
	if kept, err := os.ReadFile(path + ".corrupt"); err != nil || string(kept) != string(damaged) {
		t.Fatalf("damaged file not kept: %q %v", kept, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("damaged file still in place: %v", err)
	}
	if !strings.Contains(strings.Join(*logs, ""), path+".corrupt") {
		t.Fatalf("no warning naming the kept file: %q", *logs)
	}
}

// Only a file that cannot be parsed is set aside. A file that cannot be read
// still refuses the start.
func TestStartupControlStateKeepsReadErrors(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	path, err := controlStatePath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadStartupControlState(); err == nil {
		t.Fatal("expected the read error")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("an unreadable path was moved: %v", err)
	}
}
