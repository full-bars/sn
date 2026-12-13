//go:build race

package miner

// raceEnabled reports whether the test binary was built with -race. Under -race
// the detector's shadow memory inflates allocation counts, so a check that
// counts allocations with testing.AllocsPerRun cannot hold a tight bound and
// skips instead.
const raceEnabled = true
