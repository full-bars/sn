package miner

import (
	"encoding/json"
	"errors"
	"github.com/urfoundation/sn/miner/bandwidth"
	"os"
	"path/filepath"
	"testing"
)

func TestStatsFindingRetiredRegistryDeltaAfterForeignWrite(t *testing.T) {
	withTempHome(t)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	path := filepath.Join(t.TempDir(), "counters.json")
	store := swapMetricsCounterStore(t, path)
	reg := bandwidth.NewRegistry()
	bw := reg.Register(7)
	bw.TotalRx.Store(100)
	controlRuntime.setBandwidthRegistry(reg)
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	bw.TotalRx.Add(5)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file minerMetricsCountersFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	value := file.Proxies[7]
	value.TotalRx = 110
	file.Proxies[7] = value
	data, err = json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	controlRuntime.setBandwidthRegistry(bandwidth.NewRegistry())
	write := store.write
	failure := errors.New("injected failure")
	store.write = func(string, []byte, os.FileMode) error { return failure }
	if err := store.flush(); !errors.Is(err, failure) {
		t.Fatalf("failed flush: %v", err)
	}
	store.write = write
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	file, err = store.load()
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[7].TotalRx; got != 115 {
		t.Fatalf("retired total = %d, want 115", got)
	}
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	file, err = store.load()
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[7].TotalRx; got != 115 {
		t.Fatalf("repeated save = %d, want 115", got)
	}
}

func TestStatsFindingReplacementBeforeFlushRetainsPending(t *testing.T) {
	withTempHome(t)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	store := swapMetricsCounterStore(t, filepath.Join(t.TempDir(), "counters.json"))
	reg := bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(reg)
	reg.Register(7).TotalRx.Add(10)
	replacement := bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(replacement)
	bw := replacement.Register(7)
	if got := bw.TotalRx.Load(); got != 10 {
		t.Fatalf("replacement seed = %d, want 10", got)
	}
	bw.TotalRx.Add(5)
	for i := 0; i < 2; i++ {
		if err := store.flush(); err != nil {
			t.Fatal(err)
		}
		file, err := store.load()
		if err != nil {
			t.Fatal(err)
		}
		if got := file.Proxies[7].TotalRx; got != 15 {
			t.Fatalf("flush %d = %d, want 15", i, got)
		}
	}
}

func TestStatsFindingReplacementPendingCatchUpForeignBytes(t *testing.T) {
	withTempHome(t)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	path := filepath.Join(t.TempDir(), "counters.json")
	store := swapMetricsCounterStore(t, path)
	reg := bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(reg)
	bw := reg.Register(7)
	bw.TotalRx.Add(100)
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	bw.TotalRx.Add(5)
	replacement := bandwidth.NewRegistry()
	controlRuntime.setBandwidthRegistry(replacement)
	bw = replacement.Register(7)
	file, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	v := file.Proxies[7]
	v.TotalRx = 103
	file.Proxies[7] = v
	data, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.catchUp(); err != nil {
		t.Fatal(err)
	}
	if got := bw.TotalRx.Load(); got != 108 {
		t.Fatalf("catch-up = %d, want 108", got)
	}
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	file, err = store.load()
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[7].TotalRx; got != 108 {
		t.Fatalf("saved = %d, want 108", got)
	}
	if err := store.catchUp(); err != nil {
		t.Fatal(err)
	}
	if got := bw.TotalRx.Load(); got != 108 {
		t.Fatalf("repeat catch-up = %d, want 108", got)
	}
}
