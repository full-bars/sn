//go:build !windows

package miner

import "syscall"

// readProcessCPUSeconds returns the user plus system CPU time the process has
// used. It reports false when the platform will not say.
func readProcessCPUSeconds() (float64, bool) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, false
	}
	return float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 + float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6, true
}
