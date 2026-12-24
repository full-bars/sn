//go:build !linux

package miner

// SnapshotResources is the process's own resource use, as vitals and the diag
// summary record it. A zero field is unknown.
type SnapshotResources struct {
	RSSBytes uint64
	OpenFDs  uint64
	FDLimit  uint64
	Threads  uint64
}

func readProcResources(r *SnapshotResources) {
	if rss, ok := readProcRSS(); ok {
		r.RSSBytes = rss
	}
}

func collectResources() SnapshotResources {
	var r SnapshotResources
	readProcResources(&r)
	return r
}
