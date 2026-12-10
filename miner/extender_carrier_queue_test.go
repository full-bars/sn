package miner

import (
	"runtime"
	"sync"
	"testing"
	"time"
)

// appliedExtenderCarriers reads the carrier set the toggle last handed to the
// role, which is what a live restart actually used.
func appliedExtenderCarriers() extenderCarrierConfig {
	globalExtenderToggle.mu.Lock()
	defer globalExtenderToggle.mu.Unlock()
	return globalExtenderToggle.appliedCarriers
}

// The queue lock covers the drain and the caller's persist, not the carrier
// restart: a restart binds tcp and udp and can take seconds, and a second
// operator command must not wait for it. The second command must persist while
// the first is still restarting.
func TestExtenderCarrierControlRestartsOutsideTransaction(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	oldState := globalControlState
	state := newControlState()
	globalControlState = state
	t.Cleanup(func() { globalControlState = oldState })

	dev := &mockExtenderDevice{extenderEnabled: true}
	detach := globalExtenderToggle.attach(dev, newExtenderActivationGate())
	t.Cleanup(detach)

	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	starts := 0
	globalExtenderToggle.restartRole = func() error {
		starts++
		if starts == 1 {
			close(entered)
			<-release
		}
		return nil
	}
	t.Cleanup(func() {
		unblock()
		globalExtenderToggle.restartRole = nil
	})

	first := make(chan controlResponse, 1)
	go func() {
		first <- handleControlRequest(state, controlRequest{Cmd: "set", Key: "extender_udp443", Value: "off"})
	}()
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("the carrier restart did not start")
	}
	second := make(chan controlResponse, 1)
	go func() {
		second <- handleControlRequest(state, controlRequest{Cmd: "set", Key: "extender_udp4053", Value: "off"})
	}()
	deadline := time.After(15 * time.Second)
	for {
		if value, ok := state.get("extender_udp4053"); ok && value == "off" {
			break
		}
		select {
		case <-deadline:
			unblock()
			t.Fatal("the second change could not persist while the carrier restart was blocked")
		default:
			runtime.Gosched()
		}
	}
	unblock()
	for _, ch := range []<-chan controlResponse{first, second} {
		select {
		case res := <-ch:
			if !res.OK || res.NeedsRestart {
				t.Fatalf("set: %+v", res)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the control change did not finish")
		}
	}
	if applied := appliedExtenderCarriers(); applied.udp443 || applied.udp4053 {
		t.Fatalf("the role was restarted without the latest settings: %+v", applied)
	}
	if res := handleControlRequest(state, controlRequest{Cmd: "clear", Key: "extender_udp443"}); !res.OK || res.NeedsRestart {
		t.Fatalf("clear: %+v", res)
	}
	if applied := appliedExtenderCarriers(); !applied.udp443 {
		t.Fatalf("clear did not restore the default: %+v", applied)
	}
}

// A clear that lands while another carrier restart is running must persist too,
// and the restart that follows it must use the cleared state rather than the
// settings captured before it.
func TestExtenderCarrierConcurrentClearDuringRestart(t *testing.T) {
	t.Setenv("URNETWORK_STATE_DIR", t.TempDir())
	oldState := globalControlState
	state := newControlState()
	if err := state.set("extender_udp443", "off"); err != nil {
		t.Fatal(err)
	}
	globalControlState = state
	t.Cleanup(func() { globalControlState = oldState })

	dev := &mockExtenderDevice{extenderEnabled: true}
	detach := globalExtenderToggle.attach(dev, newExtenderActivationGate())
	t.Cleanup(detach)

	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	starts := 0
	globalExtenderToggle.restartRole = func() error {
		starts++
		if starts == 1 {
			close(entered)
			<-release
		}
		return nil
	}
	t.Cleanup(func() {
		unblock()
		globalExtenderToggle.restartRole = nil
	})

	first, second := make(chan controlResponse, 1), make(chan controlResponse, 1)
	go func() {
		first <- handleControlRequest(state, controlRequest{Cmd: "set", Key: "extender_udp4053", Value: "off"})
	}()
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("the carrier restart did not start")
	}
	go func() {
		second <- handleControlRequest(state, controlRequest{Cmd: "clear", Key: "extender_udp443"})
	}()
	deadline := time.After(15 * time.Second)
	for {
		if _, ok := state.get("extender_udp443"); !ok {
			break
		}
		select {
		case <-deadline:
			unblock()
			t.Fatal("the clear could not persist while the carrier restart was blocked")
		default:
			runtime.Gosched()
		}
	}
	unblock()
	for _, ch := range []<-chan controlResponse{first, second} {
		select {
		case res := <-ch:
			if !res.OK {
				t.Fatalf("control: %+v", res)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the control change did not finish")
		}
	}
	if _, ok := state.get("extender_udp443"); ok {
		t.Fatal("the clear did not stick")
	}
	if value, ok := state.get("extender_udp4053"); !ok || value != "off" {
		t.Fatalf("the set did not stick: %q %v", value, ok)
	}
	if applied := appliedExtenderCarriers(); !applied.udp443 || applied.udp4053 {
		t.Fatalf("the role used settings older than the clear: %+v", applied)
	}
}
