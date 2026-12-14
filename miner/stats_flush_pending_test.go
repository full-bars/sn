package miner

import (
	"github.com/urfoundation/sn/miner/bandwidth"
	"os"
	"path/filepath"
	"testing"
)

func TestStatsFindingRegistryRetiredDuringFlush(t *testing.T) {
	withTempHome(t)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	path := filepath.Join(t.TempDir(), "counters.json")
	store := swapMetricsCounterStore(t, path)
	reg := bandwidth.NewRegistry()
	bw := reg.Register(7)
	bw.TotalRx.Store(10)
	controlRuntime.setBandwidthRegistry(reg)
	write := store.write
	store.write = func(path string, data []byte, mode os.FileMode) error {
		bw.TotalRx.Add(5)
		controlRuntime.setBandwidthRegistry(bandwidth.NewRegistry())
		store.write = write
		return write(path, data, mode)
	}
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	file, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[7].TotalRx; got != 15 {
		t.Fatalf("retired total = %d, want 15", got)
	}
}

func TestStatsFindingReplacementSeedDuringFlush(t *testing.T) {
	withTempHome(t)
	resetControlRuntimeForTest()
	t.Cleanup(resetControlRuntimeForTest)
	path := filepath.Join(t.TempDir(), "counters.json")
	store := swapMetricsCounterStore(t, path)
	reg := bandwidth.NewRegistry()
	bw := reg.Register(7)
	bw.TotalRx.Store(10)
	controlRuntime.setBandwidthRegistry(reg)
	write := store.write
	store.write = func(path string, data []byte, mode os.FileMode) error {
		bw.TotalRx.Add(5)
		replacement := bandwidth.NewRegistry()
		controlRuntime.setBandwidthRegistry(replacement)
		replacement.Register(7).TotalRx.Add(5)
		store.write = write
		return write(path, data, mode)
	}
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	file, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[7].TotalRx; got != 20 {
		t.Fatalf("total = %d, want 20", got)
	}
}
