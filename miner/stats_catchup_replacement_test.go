package miner

import (
	"path/filepath"
	"testing"

	"github.com/urfoundation/sn/miner/bandwidth"
)

func TestStatsCatchUpRegistryReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "counters.json")
	store := swapMetricsCounterStore(t, path)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	const index = 7
	old := bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(old)
	departing := old.Register(index)

	parent := newMetricsCounterStore(path)
	want := minerMetricsProxyCounters{TotalRx: 10, TotalTx: 19, ContractUsedIngress: 3, ContractUsedEgress: 5}
	parent.snapshot = func() minerMetricsCounterSnapshot {
		return minerMetricsCounterSnapshot{Proxies: map[int]minerMetricsProxyCounters{index: want}}
	}
	if err := parent.flush(); err != nil {
		t.Fatal(err)
	}
	var replacement *bandwidth.ProxyBandwidth
	snapshot := catchUpLiveSnapshot
	t.Cleanup(func() { catchUpLiveSnapshot = snapshot })
	catchUpLiveSnapshot = func() map[int]*bandwidth.ProxyBandwidth {
		live := snapshot()
		if replacement == nil {
			next := bandwidth.NewRegistry()
			controlRuntime.setBandwidthRegistry(next)
			replacement = next.Register(index)
		}
		return live
	}
	if err := store.catchUp(); err != nil {
		t.Fatal(err)
	}
	got := minerMetricsProxyCounters{TotalRx: replacement.TotalRx.Load(), TotalTx: replacement.TotalTx.Load(), ContractUsedIngress: replacement.ContractUsedIngress.Load(), ContractUsedEgress: replacement.ContractUsedEgress.Load()}
	if got != want || departing.TotalRx.Load() != 0 {
		t.Fatalf("replacement = %+v, want %+v, detached rx = %d", got, want, departing.TotalRx.Load())
	}
}

func TestStatsRetirementAfterCatchUpKeepsLocalDelta(t *testing.T) {
	parent := newTestMetricsCounterStore(t)
	const index = 7
	parent.setProxy(index, minerMetricsProxyCounters{TotalRx: 20, ContractUsedIngress: 9})
	if err := parent.store.flush(); err != nil {
		t.Fatal(err)
	}
	store := swapMetricsCounterStore(t, parent.path)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	registry := bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(registry)
	bw := registry.Register(index)
	bw.TotalRx.Add(5)
	bw.ContractUsedIngress.Add(2)
	if err := store.catchUp(); err != nil {
		t.Fatal(err)
	}
	controlRuntime.setBandwidthRegistry(nil)
	pending := store.pending[index]
	if pending.TotalRx != 5 || pending.ContractUsedIngress != 2 {
		t.Fatalf("pending = %+v, want 5 local bytes and 2 local contracts", pending)
	}
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	if stored := parent.readFile(t).Proxies[index]; stored.TotalRx != 25 || stored.ContractUsedIngress != 11 {
		t.Fatalf("stored = %+v, want 25 bytes and 11 contracts", stored)
	}
}
