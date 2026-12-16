package miner

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"runtime/pprof"
	"time"
)

// goroutineDumpMaxBytes bounds one SIGUSR1 dump. The debug=1 profile groups
// identical stacks with counts, so it stays compact even with thousands of
// goroutines, but a pathological process could still produce a very large
// dump. The bound keeps a diagnostic from flooding the log.
const goroutineDumpMaxBytes = 1 << 20 // 1 MiB

// writeGoroutineDump writes every goroutine, grouped by identical stack with
// a count (the debug=1 goroutine profile), between two marker lines. The
// output is bounded to goroutineDumpMaxBytes; when the profile exceeds the
// bound it is truncated and marked. It is one Write, so log lines from other
// goroutines can't interleave with it.
func writeGoroutineDump(w io.Writer, reason string) error {
	return writeGoroutineDumpSized(w, reason, goroutineDumpMaxBytes)
}

// writeGoroutineDumpSized is writeGoroutineDump with an explicit limit, so
// tests can force truncation without a pathological profile. The profile
// streams through a limiter into a buffer of at most limit bytes, so the
// stored dump stays at the limit however large the profile is; the buffer
// is then written in one Write, so other log lines can't interleave with it.
func writeGoroutineDumpSized(w io.Writer, reason string, limit int) error {
	const truncatedMarker = "\n==== end goroutine dump (truncated) ====\n"
	var buf bytes.Buffer
	limited := &goroutineDumpLimiter{w: &buf, remaining: limit - len(truncatedMarker)}
	fmt.Fprintf(limited, "==== goroutine dump (%s) %s ====\n", reason, time.Now().UTC().Format(time.RFC3339))
	if err := pprof.Lookup("goroutine").WriteTo(limited, 1); err != nil {
		return err
	}
	if limited.truncated {
		buf.WriteString(truncatedMarker)
	} else {
		buf.WriteString("==== end goroutine dump ====\n")
	}
	_, err := w.Write(buf.Bytes())
	return err
}

// goroutineDumpLimiter forwards writes to w until remaining bytes are
// stored, then consumes and drops the rest of the profile. It must not
// return an error for the dropped part: the profile's tabwriter recovers
// per write and would keep buffering the whole profile internally, which
// is the unbounded memory this limiter exists to prevent.
type goroutineDumpLimiter struct {
	w         io.Writer
	remaining int
	truncated bool
}

func (self *goroutineDumpLimiter) Write(p []byte) (int, error) {
	if len(p) <= self.remaining {
		n, err := self.w.Write(p)
		self.remaining -= n
		return n, err
	}
	if 0 < self.remaining {
		n, err := self.w.Write(p[:self.remaining])
		self.remaining -= n
		if err != nil {
			return n, err
		}
	}
	self.truncated = true
	return len(p), nil
}

// goroutineDumps writes a goroutine dump to w for each value received on
// signals, until the returned stop runs. stop returns at once, even while
// a dump is being written: a dump blocked on a full pipe must never hold
// up shutdown, and the process exit ends any write still in flight.
func goroutineDumps(signals <-chan os.Signal, reason string, w io.Writer) (stop func()) {
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-signals:
				_ = writeGoroutineDump(w, reason)
			}
		}
	}()
	return func() {
		close(done)
	}
}
