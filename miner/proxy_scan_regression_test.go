package miner

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestScanShutdownDuringDiscovery(t *testing.T) {
	_, runner := setupProxyScanControlTest(t, nil, nil, func(context.Context) (proxyUDPResult, v6Verdict) { return proxyUDPResult{}, v6Unknown })
	entered := make(chan struct{})
	release := make(chan struct{})
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		close(entered)
		<-release
		return nil, nil
	}
	result := make(chan bool, 1)
	go func() { started, _ := startProxyScan(context.Background()); result <- started }()
	<-entered
	stopped := make(chan struct{})
	go func() { runner.stopAndWait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel discovery")
	}
	close(release)
	if <-result {
		t.Fatal("cancelled discovery started a scan")
	}
}

func TestScanProbePanicReleasesReservations(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.10:1080"}
	t.Run("udp", func(t *testing.T) {
		store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult { panic("udp") })
		func() { defer func() { recover() }(); store.Check(context.Background(), settings, time.Now()) }()
		store.mu.Lock()
		entry := store.entries[settings.Key()]
		store.mu.Unlock()
		if len(store.slots) != 0 || (entry != nil && entry.done != nil) {
			t.Fatal("UDP panic retained slot or running reservation")
		}
	})
	t.Run("ipv6", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "v6_ledger.json")
		ledger := loadV6Ledger(path, nil)
		controller := newV6PinController(ledger, newV6LedgerPersister(path, ledger, false))
		controller.runProbe = func(context.Context, v6ProbeSettings) v6ProbeRound {
			panic("ipv6")
		}
		controller.log = func(string, ...any) {}
		stop := controller.register(context.Background(), settings, "panic slot", &fakePinDevice{},
			"wss://connect-v6.test.invalid", "wss://connect-v4.test.invalid")
		t.Cleanup(stop)

		func() {
			defer func() { recover() }()
			controller.forceProbe(context.Background(), settings)
		}()
		controller.mu.Lock()
		running := controller.running
		probing := false
		for slot := range controller.slots {
			if slot.key == settings.Key() {
				probing = slot.probing
			}
		}
		controller.mu.Unlock()
		if running != 0 || probing {
			t.Fatalf("IPv6 panic retained reservation: running=%d probing=%v", running, probing)
		}
	})
}

func TestScanCoordinatorPanicStopsWorkers(t *testing.T) {
	started := make(chan struct{})
	exited := make(chan struct{})
	calls := 0
	candidate := proxyScanCandidate{settings: &connect.ProxySettings{Network: "tcp", Address: "198.51.100.1:1080"}}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected coordinator panic")
			}
		}()
		runProxyScanWith(context.Background(), []proxyScanCandidate{candidate, candidate}, time.Now(), proxyScanConfig{
			Workers: 16,
			Pressure: func() float64 {
				calls++
				if calls > 1 {
					<-started
					panic("pressure")
				}
				return 0
			},
			Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
				close(started)
				<-ctx.Done()
				close(exited)
				return proxyUDPResult{}
			},
		})
	}()
	select {
	case <-exited:
	default:
		t.Fatal("worker remained active after coordinator panic")
	}
}

func TestScanDiscoveryPanicAndCooldown(t *testing.T) {
	state, _ := setupProxyScanControlTest(t, nil, nil, nil)
	clock := withScanControlClock(t, time.Now())
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { panic("discovery") }
	if started, reason := startProxyScanFromControl(state); started || !strings.Contains(reason, "panicked") {
		t.Fatalf("discovery: %v %q", started, reason)
	}
	*clock = clock.Add(time.Minute - 100*time.Millisecond)
	if started, reason := startProxyScanFromControl(state); started || reason != "proxy scan cooldown, retry in 1s" {
		t.Fatalf("cooldown: %v %q", started, reason)
	}
}
