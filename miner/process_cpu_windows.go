//go:build windows

package miner

// readProcessCPUSeconds is unavailable on Windows, so the snapshot omits the field.
func readProcessCPUSeconds() (float64, bool) { return 0, false }
