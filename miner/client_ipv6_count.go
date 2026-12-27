package miner

import (
	"context"
	"time"

	"github.com/urnetwork/connect"
)

// clientIPv6LogInterval is how often a change in the counts is logged.
const clientIPv6LogInterval = 10 * time.Minute

// proxyIPv6Lifetime sums the billable IPv6 bytes of the registered proxies and
// of the direct connection (registry index 0), with what earlier runs of the
// provider counted for them.
func proxyIPv6Lifetime() (proxies, direct uint64) {
	for index, bw := range controlRuntime.bandwidthSnapshot() {
		if bw == nil {
			continue
		}
		lanes := bw.TrafficLanes()
		billable := lanes.BillableRxV6 + lanes.BillableTxV6
		if index == 0 {
			direct += billable
		} else {
			proxies += billable
		}
	}
	return proxies, direct
}

func clientIPv6Snapshot() *snapshotClientIPv6 {
	capable, other := connect.ClientIpv6Dials()
	proxies, direct := proxyIPv6Lifetime()
	return &snapshotClientIPv6{
		OK: capable.OK + other.OK,
		// A dial through a proxy that does not reach IPv6 is not a failure of
		// IPv6; /metrics still counts it.
		Failed:      capable.Failed,
		Rescued:     capable.Rescued + other.Rescued,
		Bytes:       proxies,
		DirectBytes: direct,
	}
}

// startClientIPv6Count tells connect which proxies reach IPv6 and logs the
// counts when they change.
func startClientIPv6Count(ctx context.Context, verdicts *v6Ledger) {
	connect.SetClientIpv6CapableFunc(func(key string) bool { return verdicts.Verdict(key) == v6Yes })
	go connect.HandleError(func() {
		ticker := time.NewTicker(clientIPv6LogInterval)
		defer ticker.Stop()
		var last snapshotClientIPv6
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			now := *clientIPv6Snapshot()
			// Log dial changes only; bytes move all the time.
			now.Bytes, now.DirectBytes = 0, 0
			if now != last {
				last = now
				tlog("[ipv6][client] dials through proxies: ok=%d failed=%d rescued=%d\n", now.OK, now.Failed, now.Rescued)
			}
		}
	})
}
