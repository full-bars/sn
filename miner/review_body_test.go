package miner

import (
	"encoding/json"
	"testing"
	"time"
)

func TestVitalsReplyFitsTheCap(t *testing.T) {
	coarse := make([]vitalsCoarseEntry, vitalsCoarseCapacity)
	for i := range coarse {
		e := &coarse[i]
		e.Unix, e.RSSMin, e.RSSAvg, e.RSSMax = 1800000000, 1<<33, 1<<33, 1<<33
		e.AllocBytes, e.HeapObjects, e.HeapGoal, e.GCCycles = 1<<40, 1<<33, 1<<33, 1<<20
		e.Proxies.MovedRx, e.Proxies.MovedTx = 1<<40, 1<<40
	}
	h := fitVitalsHistory(&vitalsHistory{Version: vitalsVersion, Coarse: coarse})
	if len(h.Coarse) == 0 || len(h.Coarse)+h.CoarseDropped != vitalsCoarseCapacity {
		t.Fatalf("kept %d, dropped %d", len(h.Coarse), h.CoarseDropped)
	}
	// the reply as sent: the envelope and the newline count against the cap
	data, err := json.Marshal(controlResponse{Vitals: h, OK: true})
	if err != nil || len(data)+1 > maxControlResponseBytes {
		t.Fatalf("reply is %d bytes, cap %d, err %v", len(data)+1, maxControlResponseBytes, err)
	}
}

func TestReleasedHoldLetsCancelRecord(t *testing.T) {
	resetProxyLaunchReasons()
	defer resetProxyLaunchReasons()
	state := &ProxyState{Proxies: map[string]ProxyEntry{"1.2.3.4:1080": {}}}
	now := time.Now()
	recordProxyLaunchHold(state, "1.2.3.4:1080", "held by trim cap 1", now)
	releaseProxyLaunchHold("1.2.3.4:1080", now)
	recordProxyLaunchCancelled("1.2.3.4:1080", now)
	applyProxyLaunchReasons(state)
	if got := state.Proxies["1.2.3.4:1080"].LastLaunchError; got == "held by trim cap 1" {
		t.Fatalf("stale hold reason: %q", got)
	}
}
