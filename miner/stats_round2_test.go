package miner

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/urfoundation/sn/miner/bandwidth"
)

func TestStatsRetireReseedDuringSave(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failure"}[fail], func(t *testing.T) {
			store := swapMetricsCounterStore(t, filepath.Join(t.TempDir(), "counters.json"))
			resetControlRuntimeForTest()
			t.Cleanup(resetControlRuntimeForTest)
			old := bandwidth.NewRegistry()
			controlRuntime.setBandwidthRegistry(old)
			bw := old.Register(7)
			bw.TotalRx.Store(10)
			bw.ContractUsedIngress.Store(3)
			write := store.write
			injected := errors.New("failed")
			var replacement *bandwidth.ProxyBandwidth
			store.write = func(path string, data []byte, mode os.FileMode) error {
				next := bandwidth.NewRegistry()
				controlRuntime.setBandwidthRegistry(next)
				replacement = next.Register(7)
				if fail {
					return injected
				}
				return write(path, data, mode)
			}
			err := store.flush()
			if fail {
				if !errors.Is(err, injected) {
					t.Fatalf("flush: %v", err)
				}
				if store.known[7].TotalRx != 0 || store.known[7].ContractUsedIngress != 0 {
					t.Fatalf("failed save marked counts durable: %+v", store.known[7])
				}
				store.write = write
				if err := store.flush(); err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if err := store.catchUp(); err != nil {
				t.Fatal(err)
			}
			if got := replacement.TotalRx.Load(); got != 10 {
				t.Fatalf("rx = %d, want 10", got)
			}
			if got := replacement.ContractUsedIngress.Load(); got != 3 {
				t.Fatalf("contracts = %d, want 3", got)
			}
		})
	}
}
