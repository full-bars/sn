package miner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLifetimeParentDrainWaitsForDurability(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetRetentionEventWriterForTest(t)
	ResetHotSwapStateForTest()
	t.Cleanup(ResetHotSwapStateForTest)
	shortenLifetimeHandoffFlush(t)
	lifetimeStore.initialize()
	uniqueClients.initialize()
	lifetimeStore.AddTraffic(500, 1200)
	uniqueClients.Observe("drain-client", time.Now())
	origOpen, origClientOpen, origRename, origExit := lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename, exitFunc
	var allow atomic.Bool
	var attempts atomic.Int32
	lifetimeStore.openStore = func() (*providerStore, error) {
		if !allow.Load() {
			return nil, errors.New("store unavailable")
		}
		if os.Getenv("SN_DRAIN_TEST_FORCE_PANIC") == "1" {
			panic("forced drain failure")
		}
		return origOpen()
	}
	uniqueClients.openStore = func() (*providerStore, error) {
		if !allow.Load() {
			return nil, errors.New("store unavailable")
		}
		return origClientOpen()
	}
	providerStoreDurableRename = func(from, to string) error {
		if !allow.Load() {
			attempts.Add(1)
			return errors.New("journal unavailable")
		}
		return origRename(from, to)
	}
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := handoffDrainParent(ctx, func() {}, &HotswapParentSession{}, os.Getpid(), true)
	t.Cleanup(func() {
		allow.Store(true)
		<-done
		lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename, exitFunc = origOpen, origClientOpen, origRename, origExit
	})
	deadline := time.After(3 * time.Second)
	for attempts.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("journal failure not reached")
		case <-time.After(5 * time.Millisecond):
		}
	}
	var premature bool
	select {
	case <-exited:
		premature = true
	case <-time.After(200 * time.Millisecond):
	}
	if bill, moved := lifetimeStore.TrafficTotals(); bill != 500 || moved != 1200 {
		t.Errorf("pending traffic = %d/%d", bill, moved)
	}
	allow.Store(true)
	if !premature {
		select {
		case code := <-exited:
			if code != 0 {
				t.Fatalf("unexpected drain exit code %d", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("drain did not finish after recovery")
		}
	}
	if premature {
		t.Fatal("parent exited while store and journal were unavailable")
	}
	<-done
	reloaded := loadLifetimeMetrics(lifetimeMetricsPath())
	reloaded.initialize()
	if bill, moved := reloaded.TrafficTotals(); bill != 500 || moved != 1200 {
		t.Fatalf("persisted traffic = %d/%d, want 500/1200", bill, moved)
	}
	clients := newClientIdentityTracker(filepath.Dir(lifetimeMetricsPath()))
	clients.initialize()
	if got := clients.Snapshot(time.Now()).Lifetime; got != 1 {
		t.Fatalf("persisted clients = %d, want 1", got)
	}
}

func TestLifetimeParentDrainCleanupOnTimeoutPaths(t *testing.T) {
	for _, tc := range []struct {
		name               string
		timeoutOnFirstWait bool
	}{
		{name: "first_wait_timeout", timeoutOnFirstWait: true},
		{name: "second_wait_timeout", timeoutOnFirstWait: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testExtenderState(t)
			resetLifetimeFoldState(t)
			resetRetentionEventWriterForTest(t)
			ResetHotSwapStateForTest()
			t.Cleanup(ResetHotSwapStateForTest)
			shortenLifetimeHandoffFlush(t)
			lifetimeStore.initialize()
			uniqueClients.initialize()
			lifetimeStore.AddTraffic(500, 1200)
			uniqueClients.Observe("drain-timeout-client", time.Now())

			origOpen, origClientOpen, origRename, origExit := lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename, exitFunc
			t.Cleanup(func() {
				lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename, exitFunc = origOpen, origClientOpen, origRename, origExit
			})

			var sentinelExitCalled atomic.Bool
			sentinelExit := func(code int) { sentinelExitCalled.Store(true) }
			exitFunc = sentinelExit

			var allow atomic.Bool
			var attempts atomic.Int32
			holdRecovery := make(chan struct{})
			recoveryEntered := make(chan struct{}, 1)

			lifetimeStore.openStore = func() (*providerStore, error) {
				if !allow.Load() {
					return nil, errors.New("store unavailable")
				}
				if !tc.timeoutOnFirstWait {
					select {
					case recoveryEntered <- struct{}{}:
					default:
					}
					<-holdRecovery
				}
				return origOpen()
			}
			uniqueClients.openStore = func() (*providerStore, error) {
				if !allow.Load() {
					return nil, errors.New("store unavailable")
				}
				return origClientOpen()
			}
			providerStoreDurableRename = func(from, to string) error {
				if !allow.Load() {
					attempts.Add(1)
					return errors.New("journal unavailable")
				}
				return origRename(from, to)
			}
			exited := make(chan int, 1)
			exitFunc = func(code int) { exited <- code }

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			done := handoffDrainParent(ctx, func() {}, &HotswapParentSession{}, os.Getpid(), true)

			var cleanupDone atomic.Bool
			cleanup := func() {
				allow.Store(true)
				if !tc.timeoutOnFirstWait {
					// Release recovery only after cleanup begins waiting on done.
					go func() {
						time.Sleep(20 * time.Millisecond)
						close(holdRecovery)
					}()
				}
				<-done
				lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename, exitFunc = origOpen, origClientOpen, origRename, sentinelExit
				cleanupDone.Store(true)
			}

			if tc.timeoutOnFirstWait {
				// Simulate first wait timing out before allow is enabled.
				cleanup()
			} else {
				// Wait for the first journal failure, enable recovery, and simulate
				// the second wait timing out while recovery is still in flight.
				failTimeout := func(message string) {
					cleanup()
					if os.Getenv("SN_DRAIN_TEST_FORCE_TIMEOUT") == "1" {
						time.Sleep(100 * time.Millisecond)
					}
					t.Fatal(message)
				}
				deadline := time.After(3 * time.Second)
				for attempts.Load() == 0 {
					select {
					case <-deadline:
						failTimeout("journal failure not reached")
					case <-time.After(5 * time.Millisecond):
					}
				}
				allow.Store(true)
				select {
				case <-recoveryEntered:
				case <-time.After(3 * time.Second):
					failTimeout("recovery did not start")
				}
				// Second wait times out while holdRecovery blocks the drain worker.
				if os.Getenv("SN_DRAIN_TEST_FORCE_TIMEOUT") == "1" {
					failTimeout("forced timeout")
				}
				cleanup()
			}

			if !cleanupDone.Load() {
				t.Fatal("cleanup did not complete")
			}
			select {
			case <-done:
			default:
				t.Fatal("drain goroutine still running after cleanup")
			}
			select {
			case <-exited:
			default:
				t.Fatal("drain worker did not invoke test exit hook before cleanup restored globals")
			}
			exitFunc(0)
			if !sentinelExitCalled.Load() {
				t.Fatal("exitFunc was not restored after drain joined")
			}
		})
	}
}

// A forced timeout exercises the same failure path without leaving a panic
// from a second channel close in the package test process.
func TestLifetimeParentDrainTimeoutCleanupDoesNotPanic(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestLifetimeParentDrainCleanupOnTimeoutPaths/second_wait_timeout$", "-test.timeout=15s")
	cmd.Env = append(os.Environ(), "SN_DRAIN_TEST_FORCE_TIMEOUT=1")
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "forced timeout") || strings.Contains(string(output), "panic:") {
		t.Fatalf("timeout subprocess: err=%v output=%s", err, output)
	}
}

func TestLifetimeParentDrainRejectsWorkerFailure(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestLifetimeParentDrainWaitsForDurability$", "-test.timeout=15s")
	cmd.Env = append(os.Environ(), "SN_DRAIN_TEST_FORCE_PANIC=1")
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "unexpected drain exit code 1") {
		t.Fatalf("worker failure accepted: err=%v output=%s", err, output)
	}
}
