package miner

import (
	"bytes"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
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

// dumpTestSpin blocks at the bottom of a call chain of the given depth, so
// each depth leaves a distinct stack in the profile. The deepest call
// signals ready, so the test knows every chain is in place.
func dumpTestSpin(depth int, ready chan<- struct{}, release <-chan struct{}) {
	if 0 < depth {
		dumpTestSpin(depth-1, ready, release)
		return
	}
	ready <- struct{}{}
	<-release
}

// A dump streams through its size limit: with a small limit the output is
// truncated and marked at the limit, in one write, and the limiter stores
// at most its budget however much profile streams through it.
func TestGoroutineDumpStreamsWithinLimit(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	ready := make(chan struct{}, 32)
	// Distinct stacks of increasing depth, so the profile is large enough
	// that building it whole would dwarf the small limit below.
	for depth := range 32 {
		go dumpTestSpin(depth, ready, release)
	}
	for range 32 {
		<-ready
	}
	var full bytes.Buffer
	if err := writeGoroutineDumpSized(&full, "test", math.MaxInt32); err != nil {
		t.Fatal(err)
	}
	if full.Len() <= 8192 {
		t.Skipf("profile too small to test streaming: %d bytes", full.Len())
	}
	const limit = 1024
	var cut countingDumpWriter
	if err := writeGoroutineDumpSized(&cut, "test", limit); err != nil {
		t.Fatal(err)
	}
	if cut.calls != 1 {
		t.Fatalf("dump written in %d writes, want one so lines cannot interleave", cut.calls)
	}
	if cut.buf.Len() > limit {
		t.Fatalf("truncated dump is %d bytes, limit %d", cut.buf.Len(), limit)
	}
	if !strings.HasPrefix(cut.buf.String(), "==== goroutine dump (test) ") || !strings.HasSuffix(cut.buf.String(), "\n==== end goroutine dump (truncated) ====\n") {
		t.Fatalf("truncated dump:\n%.400s", cut.buf.String())
	}
}

// countingDumpWriter records its writes and keeps what was written.
type countingDumpWriter struct {
	calls int
	buf   bytes.Buffer
}

func (self *countingDumpWriter) Write(p []byte) (int, error) {
	self.calls++
	return self.buf.Write(p)
}

// The limiter stores at most its budget: a chunk that crosses it is cut,
// later chunks are consumed and dropped, and every write reports full
// consumption with no error (an error would make the profile's tabwriter
// buffer the whole profile internally instead of streaming).
func TestGoroutineDumpLimiterBoundsStorage(t *testing.T) {
	var buf bytes.Buffer
	limited := &goroutineDumpLimiter{w: &buf, remaining: 10}
	for _, chunk := range []string{"12345", "67890ABCDE", "more data here"} {
		n, err := limited.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("write %q: n=%d err=%v", chunk, n, err)
		}
	}
	if buf.String() != "1234567890" {
		t.Fatalf("stored %q, want the first 10 bytes", buf.String())
	}
	if !limited.truncated {
		t.Fatal("limiter did not mark truncation")
	}
}

// blockingDumpWriter blocks in Write until release closes; entered closes
// when the first Write starts.
type blockingDumpWriter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (self *blockingDumpWriter) Write(b []byte) (int, error) {
	self.once.Do(func() { close(self.entered) })
	<-self.release
	return len(b), nil
}

// Shutdown never waits on a blocked stderr write: stop returns while a dump
// is stuck writing to a full pipe.
func TestGoroutineDumpsStopDoesNotWaitForBlockedWrite(t *testing.T) {
	writer := &blockingDumpWriter{entered: make(chan struct{}), release: make(chan struct{})}
	signals := make(chan os.Signal)
	stop := goroutineDumps(signals, "test", writer)
	released := false
	release := func() {
		if !released {
			released = true
			close(writer.release)
		}
	}
	defer release()
	go func() { signals <- os.Interrupt }()
	select {
	case <-writer.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the dump never started writing")
	}
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		release()
		<-stopped
		t.Fatal("stop waited on a blocked dump write")
	}
}
