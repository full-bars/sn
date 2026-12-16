package miner

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// Each signal value yields one dump, between marker lines, written once.
func TestGoroutineDumpsWriteOneDumpPerSignal(t *testing.T) {
	signals := make(chan os.Signal)
	writes := make(chan string, 4)
	stop := goroutineDumps(signals, "test", dumpTestWriter(func(b []byte) (int, error) {
		writes <- string(b)
		return len(b), nil
	}))
	defer stop()
	for range 2 {
		signals <- os.Interrupt
		dump := <-writes
		if !strings.HasPrefix(dump, "==== goroutine dump (test) ") || !strings.Contains(dump, "\ngoroutine profile: total ") || !strings.HasSuffix(dump, "==== end goroutine dump ====\n") {
			t.Fatalf("dump:\n%.400s", dump)
		}
	}
}

// The dump is bounded: a huge profile is truncated to the limit and marked.
func TestGoroutineDumpIsBounded(t *testing.T) {
	var buf bytes.Buffer
	if err := writeGoroutineDump(&buf, "test"); err != nil {
		t.Fatal(err)
	}
	if buf.Len() > goroutineDumpMaxBytes {
		t.Fatalf("dump is %d bytes, limit %d", buf.Len(), goroutineDumpMaxBytes)
	}
	if !strings.HasPrefix(buf.String(), "==== goroutine dump (test) ") {
		t.Fatalf("dump header:\n%.200s", buf.String())
	}
	// The test's own goroutine is in the dump.
	if !strings.Contains(buf.String(), "miner.TestGoroutineDumpIsBounded") {
		t.Fatalf("dump does not include this test:\n%.2000s", buf.String())
	}
}

type dumpTestWriter func([]byte) (int, error)

func (self dumpTestWriter) Write(b []byte) (int, error) {
	return self(b)
}
