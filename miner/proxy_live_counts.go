package miner

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// liveCountsTimeout bounds one question to the running provider, so a stuck
// provider cannot hang `proxy summary` or `proxy activity`.
const liveCountsTimeout = 5 * time.Second

// liveProxyCounts asks the running provider for its pool, the same snapshot
// `status` shows. The state files are not read for counts: they only say what
// was true when the provider last wrote them.
func liveProxyCounts() (snapshotProxies, error) {
	path, err := controlSocketPath()
	if err != nil {
		return snapshotProxies{}, err
	}
	// a socket that does not exist is the same answer on every platform
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return snapshotProxies{}, errNoProviderControlSocket
	}
	resp, err := dialControlSocketTimeout(controlRequest{Cmd: "snapshot"}, liveCountsTimeout)
	if err != nil {
		return snapshotProxies{}, err
	}
	if !resp.OK || resp.Snapshot == nil {
		return snapshotProxies{}, fmt.Errorf("no snapshot in the reply %s", resp.Error)
	}
	if !resp.Snapshot.ProxiesKnown {
		return snapshotProxies{}, fmt.Errorf("%w: the provider could not read its proxy state", errProxyCountsUnavailable)
	}
	if !resp.Snapshot.Proxies.DirectExcluded {
		return snapshotProxies{}, fmt.Errorf("%w: the provider's counts do not say the direct connection is excluded", errProxyCountsUnavailable)
	}
	return resp.Snapshot.Proxies, nil
}

// errProxyCountsUnavailable marks a reply that cannot be rendered as counts:
// the proxy state was unreadable or its direct-slot provenance is unknown.
var errProxyCountsUnavailable = errors.New("proxy counts unavailable")

// liveCountsUnavailable says why there are no counts.
func liveCountsUnavailable(err error) string {
	if errors.Is(err, errNoProviderControlSocket) {
		return "the provider is not running"
	}
	if errors.Is(err, errProxyCountsUnavailable) {
		return strings.TrimPrefix(err.Error(), errProxyCountsUnavailable.Error()+": ")
	}
	return "the provider did not answer: " + strings.TrimSpace(err.Error())
}

// proxySummaryCounts renders the count lines of `proxy summary`. The total is
// the sum of the lines under it. Parked covers both the trim cap and the audit.
func proxySummaryCounts(px snapshotProxies, err error) string {
	if err != nil {
		return fmt.Sprintf("  Live counts:        n/a (%s)\n", liveCountsUnavailable(err))
	}
	var b strings.Builder
	line := func(label string, n int) {
		fmt.Fprintf(&b, "  %-19s %d\n", label, n)
	}
	line("Total proxies:", px.Up+px.Connecting+px.Degraded+px.Dead+px.Held+px.Parked)
	line("Up:", px.Up)
	line("Connecting:", px.Connecting)
	line("Dropped:", px.Degraded)
	line("Dead:", px.Dead)
	line("Held by platform:", px.Held)
	line("Parked:", px.Parked)
	return b.String()
}

// proxyActivityCounts renders the count line of `proxy activity`.
func proxyActivityCounts(px snapshotProxies, err error) string {
	if err != nil {
		return "Proxy counts: n/a (" + liveCountsUnavailable(err) + ")"
	}
	return fmt.Sprintf("Up: %d | Connecting: %d | Dropped: %d | Dead: %d | Held by platform: %d | Parked: %d",
		px.Up, px.Connecting, px.Degraded, px.Dead, px.Held, px.Parked)
}
