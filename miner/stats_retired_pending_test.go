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
