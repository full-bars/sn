package miner

import "os"

// preserveCorruptTally keeps the most recent damaged file for inspection.
func preserveCorruptTally(path string, cause error, logf func(string, ...any)) {
	logf("🌉⚠️ [extender] corrupt tally %s: %v\n", path, cause)
	if err := os.Rename(path, path+".corrupt"); err != nil {
		logf("🌉⚠️ [extender] could not preserve corrupt tally %s: %v\n", path, err)
	}
}
