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
	var b bytes.Buffer
	fmt.Fprintf(&b, "==== goroutine dump (%s) %s ====\n", reason, time.Now().UTC().Format(time.RFC3339))
	if err := pprof.Lookup("goroutine").WriteTo(&b, 1); err != nil {
		return err
	}
	fmt.Fprintf(&b, "==== end goroutine dump ====\n")
	data := b.Bytes()
	if len(data) > goroutineDumpMaxBytes {
		// Truncate in the middle of the profile, keeping the header and the
		// end marker so a reader can tell the dump was cut.
		const marker = "\n==== end goroutine dump (truncated) ====\n"
		keep := goroutineDumpMaxBytes - len(marker)
		if keep < 0 {
			keep = 0
		}
		data = append(data[:keep], marker...)
	}
	_, err := w.Write(data)
	return err
}

// goroutineDumps writes a goroutine dump to w for each value received on
// signals, until the returned stop runs. stop returns once no dump is being
// written.
func goroutineDumps(signals <-chan os.Signal, reason string, w io.Writer) (stop func()) {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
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
		<-stopped
	}
}
