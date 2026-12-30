package miner

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/metrics"
	"time"
)

// The vitals sources. The provider reads these from connect's proxy registry;
// the miner keeps its own health registry and byte counters, and samples on a
// loop of its own.

// proxyVitals counts the proxies this process knows. The traffic totals and
// error counts cover the proxies registered now.
type proxyVitals struct {
	Up, Connecting, Parked, Down                       int64
	MovedRx, MovedTx, BillableRx, BillableTx           uint64
	AuthFailures, Timeouts, Rejections, TransportDrops uint64
}

func readProxyVitals() proxyVitals {
	var v proxyVitals
	proxyLiveHealthRegistry.Lock()
	expireConnectingLocked(time.Now())
	for _, entry := range proxyLiveHealthRegistry.byKey {
		switch entry.Health {
		case "up":
			v.Up++
		case "", "connecting":
			v.Connecting++
		case "parked":
			v.Parked++
		default:
			v.Down++
		}
		v.AuthFailures += uint64(max(0, entry.AuthFailures))
		v.TransportDrops += uint64(max(0, entry.TransportDrops))
	}
	proxyLiveHealthRegistry.Unlock()
	for _, bw := range controlRuntime.bandwidthSnapshot() {
		v.MovedRx += bw.TotalRx.Load()
		v.MovedTx += bw.TotalTx.Load()
		v.BillableRx += bw.BillableRx.Load()
		v.BillableTx += bw.BillableTx.Load()
	}
	return v
}

// vitalsSampleInterval is the fine sample cadence.
const vitalsSampleInterval = 10 * time.Second

// incidentSample is what one tick of the vitals loop hands the recorder.
type incidentSample struct {
	at         time.Time
	goroutines int
	heapFrac   float64
}

// vitalsHeapFrac is the live heap and stacks over the Go memory limit, zero
// when no limit is set.
func vitalsHeapFrac() float64 {
	limit := debug.SetMemoryLimit(-1)
	if limit <= 0 || limit == math.MaxInt64 {
		return 0
	}
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/memory/classes/heap/stacks:bytes"}}
	metrics.Read(samples)
	var used uint64
	for _, s := range samples {
		if s.Value.Kind() == metrics.KindUint64 {
			used += s.Value.Uint64()
		}
	}
	return float64(used) / float64(limit)
}

// runVitals records vitals until ctx ends, in <state dir>/vitals/.
func runVitals(ctx context.Context) {
	base, err := oomCapDir()
	if err != nil {
		critLog("[vitals] state directory: %v\n", err)
		return
	}
	recorder := newVitalsRecorder(filepath.Join(base, "vitals"))
	if err := recorder.load(); err != nil && !os.IsNotExist(err) {
		critLog("[vitals] load failed: %v\n", err)
	}
	activeVitals.Store(recorder)
	defer activeVitals.CompareAndSwap(recorder, nil)
	persistDone := make(chan struct{})
	go func() {
		defer close(persistDone)
		// its own goroutine, so a slow disk never delays sampling
		ticker := time.NewTicker(vitalsPersistInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if err := recorder.persist(); err != nil {
				critLog("[vitals] persist failed: %v\n", err)
			}
		}
	}()
	ticker := time.NewTicker(vitalsSampleInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		recorder.observe(incidentSample{at: time.Now(), goroutines: vitalsGoroutines(), heapFrac: vitalsHeapFrac()})
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	<-persistDone
	_ = recorder.close()
}
