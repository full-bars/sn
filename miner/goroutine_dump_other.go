//go:build !unix

package miner

import "io"

// There is no SIGUSR1 here (Windows); the pprof endpoint serves the same
// dump at /debug/pprof/goroutine?debug=1 when profiling is enabled.
func startGoroutineDumpSignal(io.Writer) (stop func()) {
	return func() {}
}
