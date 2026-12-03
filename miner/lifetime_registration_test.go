package miner

import (
	"testing"
	"time"

	"github.com/urfoundation/sn/miner/bandwidth"
)

func TestLifetimeRegistrationCountsFirstInterval(t *testing.T) {
	for _, teardown := range []bool{false, true} {
		name := "first_tick"
		if teardown {
			name = "teardown_before_tick"
		}
		t.Run(name, func(t *testing.T) {
			testExtenderState(t)
			resetLifetimeFoldState(t)
			resetProxyEarnBandwidthForTest()
			t.Cleanup(resetProxyEarnBandwidthForTest)
			bw := &bandwidth.ProxyBandwidth{}
			bw.BillableRx.Store(100)
			bw.TotalRx.Store(300)
			publishProxyEarnBandwidth("test-slot", bw)
			bw.BillableRx.Add(25)
			bw.TotalRx.Add(75)
			if teardown {
				unpublishProxyEarnBandwidth("test-slot")
			} else {
				foldLifetimeCountersNow(time.Now())
			}
			if bill, moved := lifetimeStore.TrafficTotals(); bill != 25 || moved != 75 {
				t.Fatalf("first interval = %d/%d, want 25/75", bill, moved)
			}
		})
	}
}

func TestLifetimeRegistrationRestartedIdentity(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetProxyEarnBandwidthForTest()
	t.Cleanup(resetProxyEarnBandwidthForTest)
	old := &bandwidth.ProxyBandwidth{}
	publishProxyEarnBandwidth("test-slot", old)
	old.BillableRx.Add(100)
	old.TotalRx.Add(300)
	unpublishProxyEarnBandwidth("test-slot")
	foldLifetimeCountersNow(time.Now())
	fresh := &bandwidth.ProxyBandwidth{}
	publishProxyEarnBandwidth("test-slot", fresh)
	fresh.BillableRx.Add(25)
	fresh.TotalRx.Add(75)
	foldLifetimeCountersNow(time.Now())
	if bill, moved := lifetimeStore.TrafficTotals(); bill != 125 || moved != 375 {
		t.Fatalf("restarted identity = %d/%d, want 125/375", bill, moved)
	}
}
