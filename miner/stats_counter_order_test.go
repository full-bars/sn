package miner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfoundation/sn/miner/bandwidth"
)

func TestStatsCounterOrderings(t *testing.T) {
	// SN indices are tied to identity, so there is no in-place rekey.
	for _, lifecycle := range []string{"TXT", "TTX", "XTT"} {
		for sample := 0; sample <= len(lifecycle); sample++ {
			for finish := sample; finish <= len(lifecycle); finish++ {
				for _, outcome := range []string{"success", "failure"} {
					steps := lifecycle[:sample] + "C[" + lifecycle[sample:finish] + "]C" + lifecycle[finish:]
					t.Run(steps+"/"+outcome, func(t *testing.T) {
						store := swapMetricsCounterStore(t, filepath.Join(t.TempDir(), "counters.json"))
						resetControlRuntimeForTest()
						t.Cleanup(resetControlRuntimeForTest)
						const index = 7
						register := func() *bandwidth.ProxyBandwidth {
							registry := bandwidth.NewRegistry()
							controlRuntime.setBandwidthRegistry(registry)
							return registry.Register(index)
						}
						bw := register()
						var total minerMetricsProxyCounters
						add := minerMetricsProxyCounters{TotalRx: 10, TotalTx: 7, BillableRx: 4, BillableTx: 2, ContractUsedIngress: 3, ContractUsedEgress: 5}
						run := func(ops string) {
							for _, op := range ops {
								switch op {
								case 'T':
									bw.TotalRx.Add(add.TotalRx)
									bw.TotalTx.Add(add.TotalTx)
									bw.BillableRx.Add(add.BillableRx)
									bw.BillableTx.Add(add.BillableTx)
									bw.ContractUsedIngress.Add(add.ContractUsedIngress)
									bw.ContractUsedEgress.Add(add.ContractUsedEgress)
									total = addMetricsProxyCounters(total, add)
								case 'X':
									bw = register()
								case 'C':
									if err := store.catchUp(); err != nil {
										t.Fatal(err)
									}
								}
							}
						}
						check := func() {
							t.Helper()
							file, err := store.load()
							if err != nil && !errors.Is(err, os.ErrNotExist) {
								t.Fatal(err)
							}
							live := metricsCounterLiveSnapshot().Proxies[index]
							live.LastSeen = 0
							if live != total {
								t.Fatalf("record = %+v, want %+v", live, total)
							}
							got := addMetricsProxyCounters(file.Proxies[index], store.pending[index])
							got = addMetricsProxyCounters(got, proxyCountersDelta(live, store.applied[index]))
							if got != total {
								t.Fatalf("durable + pending + live = %+v, want %+v", got, total)
							}
						}
						before, afterSample, _ := strings.Cut(steps, "[")
						during, after, _ := strings.Cut(afterSample, "]")
						run(before)
						check()
						write := store.write
						injected := errors.New("injected write failure")
						store.write = func(path string, data []byte, mode os.FileMode) error {
							run(during)
							check()
							if outcome == "failure" {
								return injected
							}
							return write(path, data, mode)
						}
						err := store.flush()
						store.write = write
						if outcome == "failure" {
							if !errors.Is(err, injected) {
								t.Fatalf("flush = %v", err)
							}
						} else if err != nil {
							t.Fatal(err)
						}
						run(after)
						check()
						if err := store.flush(); err != nil {
							t.Fatal(err)
						}
						run("C")
						check()
					})
				}
			}
		}
	}
}
