package miner

import (
	"fmt"
	"testing"
	"time"
)

// gridCellCounts counts the decoded grid states, leaving out the direct slot
// the way the legend does.
func gridCellCounts(cells []proxyCellRaw) map[uint8]int {
	counts := map[uint8]int{}
	for _, c := range cells {
		if c.Index != 0 {
			counts[c.State]++
		}
	}
	return counts
}

// A URL sourced pool leaves many rows in proxy.state from earlier runs. The
// grid must draw the same proxies that status counts, never every saved row.
func TestProxyGridCountsOnlyTheProxiesStatusCounts(t *testing.T) {
	withTempHome(t)
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	resetTrimSelection()
	t.Cleanup(resetTrimSelection)

	now := time.Now()
	state := &ProxyState{Version: 2, Proxies: map[string]ProxyEntry{
		"a.example:1080": {ID: 1, Health: "up"},
		"b.example:1080": {ID: 2, Health: "up"},
		"c.example:1080": {ID: 3},
		"d.example:1080": {ID: 4, Health: "offline", DownSince: now.Add(-8 * 24 * time.Hour).Format(time.RFC3339)},
	}}
	savedHealth := []string{"up", "offline", "dead", ""}
	for i := range 40 {
		state.Proxies[fmt.Sprintf("old%d.example:1080", i)] = ProxyEntry{ID: 100 + i, Health: savedHealth[i%len(savedHealth)]}
	}
	writeTestProxyState(t, state)
	controlRuntime.setRunningProxies([]string{"a.example:1080", "b.example:1080", "c.example:1080", "d.example:1080"})
	t.Cleanup(func() { controlRuntime.setRunningProxies(nil) })
	noteLiveProxyHealthUp("a.example:1080")
	noteLiveProxyHealth("b.example:1080", "offline", now.Add(-time.Minute))
	noteLiveProxyHealth("d.example:1080", "offline", now.Add(-8*24*time.Hour))

	status, note := snapshotProxyCounts()
	if note != "" {
		t.Fatal(note)
	}
	if status.Up != 1 || status.Degraded != 1 || status.Connecting != 1 || status.Dead != 1 || status.total() != 4 {
		t.Fatalf("status counts = %+v, want one each of up, dropped, connecting, dead", status)
	}

	grid := gridCellCounts(sampleProxyCellsRaw(now))
	want := map[uint8]int{ProxyCellUp: 1, ProxyCellDegraded: 1, ProxyCellConnecting: 1, ProxyCellDead: 1}
	if fmt.Sprint(grid) != fmt.Sprint(want) {
		t.Fatalf("grid counts by state = %v, want %v", grid, want)
	}
}

// Under a trim cap, only configured proxies are parked. A saved row for a proxy
// that is no longer in any source is not part of the pool.
func TestProxyTrimParksOnlyConfiguredProxies(t *testing.T) {
	withTempHome(t)
	resetProxyLiveHealthRegistryForTest()
	t.Cleanup(resetProxyLiveHealthRegistryForTest)
	resetTrimSelection()
	t.Cleanup(resetTrimSelection)

	writeTestProxyState(t, &ProxyState{Version: 2, Proxies: map[string]ProxyEntry{
		"a.example:1080":    {ID: 1, Health: "up"},
		"b.example:1080":    {ID: 2, Health: "up"},
		"gone.example:1080": {ID: 3, Health: "up"},
	}})
	setConfiguredProxyKeys([]string{"a.example:1080", "b.example:1080"})
	if err := writeTrimTarget(1); err != nil {
		t.Fatal(err)
	}
	noteTrimSelection(2)
	controlRuntime.setRunningProxies([]string{"a.example:1080"})
	t.Cleanup(func() { controlRuntime.setRunningProxies(nil) })
	noteLiveProxyHealthUp("a.example:1080")

	status, _ := snapshotProxyCounts()
	if status.Up != 1 || status.Parked != 1 {
		t.Fatalf("status counts = %+v, want 1 up and 1 parked", status)
	}
	grid := gridCellCounts(sampleProxyCellsRaw(time.Now()))
	if grid[ProxyCellUp] != 1 || grid[ProxyCellParked] != 1 || len(grid) != 2 {
		t.Fatalf("grid counts by state = %v, want 1 up and 1 parked", grid)
	}
}
