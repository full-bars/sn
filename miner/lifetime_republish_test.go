package miner

import (
	"github.com/urfoundation/sn/miner/bandwidth"
	"testing"
	"time"
)

func TestLifetimeRepublishedCounterCountsOnce(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetProxyEarnBandwidthForTest()
	t.Cleanup(resetProxyEarnBandwidthForTest)
	bw := &bandwidth.ProxyBandwidth{}
	publishProxyEarnBandwidth("slot", bw)
	bw.BillableRx.Add(10)
	bw.TotalRx.Add(20)
	unpublishProxyEarnBandwidth("slot", bw)
	bw.BillableRx.Add(3)
	bw.TotalRx.Add(7)
	publishProxyEarnBandwidth("slot", bw)
	bw.BillableRx.Add(5)
	bw.TotalRx.Add(9)
	foldLifetimeCountersNow(time.Now())
	if bill, moved := lifetimeStore.TrafficTotals(); bill != 18 || moved != 36 {
		t.Fatalf("republished totals = %d/%d, want 18/36", bill, moved)
	}
}
