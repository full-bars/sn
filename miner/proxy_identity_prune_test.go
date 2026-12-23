package miner

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/miner/bandwidth"
)

func proxyLaunchRecordCounts() (sources int, launches int) {
	records := listProxyLaunchRecords()
	return len(records.sources), len(records.launches)
}

func resetProxyLaunchRecordsForTest(t *testing.T) string {
	t.Helper()
	home := withTempHome(t)
	captureHeartbeatLog(t)
	reset := func() {
		resetScoutSourcesForTest()
		resetProxyEarnBandwidthForTest()
		h3LaunchMutex.Lock()
		h3LaunchEligible = map[string]bool{}
		h3LaunchMutex.Unlock()
	}
	reset()
	t.Cleanup(reset)
	writeProxyPoolForTest(t)
	return home
}

// writeProxyPoolForTest makes the URL cache hold exactly these addresses.
func writeProxyPoolForTest(t *testing.T, addresses ...string) {
	t.Helper()
	cache := map[string]ProxyURLEntry{}
	for _, address := range addresses {
		cache[address] = ProxyURLEntry{}
	}
	if err := writeProxyState(&ProxyState{Proxies: map[string]ProxyEntry{}}); err != nil {
		t.Fatal(err)
	}
	if err := writeProxyURLState(&ProxyURLState{Cache: cache}); err != nil {
		t.Fatal(err)
	}
}

func launchRecordForTest(address string, source string) *connect.ProxySettings {
	settings := &connect.ProxySettings{Network: "tcp", Address: address}
	tagProxySourceIfUnset(&ProxyState{Proxies: map[string]ProxyEntry{}}, settings.Key(), source)
	noteH3Launch(settings, h3Setting{Mode: h3ModeDirect})
	return settings
}

// A pool fed from URL lists replaces its proxies all the time. What the process
// remembers per proxy must follow the pool, not every proxy it ever launched.
func TestPruneProxyLaunchRecordsFollowsThePool(t *testing.T) {
	resetProxyLaunchRecordsForTest(t)

	// the direct slot has no record to prune
	noteH3Launch(nil, h3Setting{Mode: h3ModeDirect})
	if sources, launches := proxyLaunchRecordCounts(); sources != 0 || launches != 0 {
		t.Fatalf("direct slot records = %d sources, %d launches", sources, launches)
	}

	const generations, poolSize = 5, 10
	for g := range generations {
		var addresses []string
		for i := range poolSize {
			addresses = append(addresses, fmt.Sprintf("10.0.%d.%d:1080", g, i))
		}
		writeProxyPoolForTest(t, addresses...)
		for _, address := range addresses {
			launchRecordForTest(address, "url")
		}
		pruneProxyHistoryStores()
	}

	if sources, launches := proxyLaunchRecordCounts(); sources != poolSize || launches != poolSize {
		t.Fatalf("records = %d sources, %d launches, want %d for the current pool", sources, launches, poolSize)
	}
}

// A proxy that left the pool keeps its records while its slot still runs.
func TestPruneProxyLaunchRecordsKeepsARunningSlot(t *testing.T) {
	resetProxyLaunchRecordsForTest(t)
	bw := &bandwidth.ProxyBandwidth{}
	key := "10.1.0.1:1080"
	publishProxyEarnBandwidth(key, bw)
	launchRecordForTest(key, "file")

	pruneProxyHistoryStores()
	if got := scoutSourceOf(key); got != "file" {
		t.Fatalf("a running proxy lost its source: %q", got)
	}
	if _, launches := proxyLaunchRecordCounts(); launches != 1 {
		t.Fatalf("h3 launch records of a running proxy = %d, want 1", launches)
	}

	unpublishProxyEarnBandwidth(key, bw)
	pruneProxyHistoryStores()
	if sources, launches := proxyLaunchRecordCounts(); sources != 0 || launches != 0 {
		t.Fatalf("a gone proxy kept records: %d sources, %d launches", sources, launches)
	}
}

// A reload can add and tag a proxy while the prune reads the pool. The set the
// prune holds then predates it.
func TestPruneProxyLaunchRecordsKeepsAProxyAddedMeanwhile(t *testing.T) {
	resetProxyLaunchRecordsForTest(t)
	previous := desiredAddressesForPruning
	t.Cleanup(func() { desiredAddressesForPruning = previous })
	const key = "10.2.0.1:1080"
	desiredAddressesForPruning = func() (map[string]bool, error) {
		keep, err := previous()
		launchRecordForTest(key, "url")
		return keep, err
	}

	pruneProxyHistoryStores()

	if sources, launches := proxyLaunchRecordCounts(); sources != 1 || launches != 1 {
		t.Fatalf("records = %d sources, %d launches, want 1 and 1", sources, launches)
	}
}

// With an unreadable pool the fallback set holds only running identities, so a
// configured proxy that is not running would lose its records.
func TestPruneProxyLaunchRecordsWaitsForAReadablePool(t *testing.T) {
	home := resetProxyLaunchRecordsForTest(t)
	missing := filepath.Join(home, "does-not-exist.txt")
	if err := writeProxyState(&ProxyState{Source: missing, Proxies: map[string]ProxyEntry{}}); err != nil {
		t.Fatal(err)
	}
	launchRecordForTest("10.3.0.1:1080", "file")

	pruneProxyHistoryStores()

	if sources, launches := proxyLaunchRecordCounts(); sources != 1 || launches != 1 {
		t.Fatalf("records = %d sources, %d launches, want 1 and 1", sources, launches)
	}
}

// proxy.state keeps the row of a proxy that left, so a reload that brings it
// back finds it already tagged there. The in-memory tag must return too.
func TestReloadRestoresThePrunedSourceOfAReturningProxy(t *testing.T) {
	resetProxyLaunchRecordsForTest(t)
	const key = "10.4.0.1:1080"
	writeProxyPoolForTest(t, key)
	manager := newProxyManager(defaultProxyManagerConfig())
	reload := func() {
		t.Helper()
		if _, _, _, err := manager.desiredForReload(); err != nil {
			t.Fatal(err)
		}
	}
	reload()
	if got := scoutSourceOf(key); got != "url" {
		t.Fatalf("source after the first reload = %q, want url", got)
	}

	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{}}); err != nil {
		t.Fatal(err)
	}
	pruneProxyHistoryStores()
	if got := scoutSourceOf(key); got != "" {
		t.Fatalf("a gone proxy kept its source: %q", got)
	}

	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{key: {}}}); err != nil {
		t.Fatal(err)
	}
	reload()
	if got := scoutSourceOf(key); got != "url" {
		t.Fatalf("source of the returning proxy = %q, want url", got)
	}
}
