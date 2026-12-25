//go:build linux || darwin

package miner

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// Drives the real run() and the real hotswap trigger. No stop signal or
// shutdown command is sent, so the in-place handoff must exec the successor
// even though the yield cancels the run's inner context.
func TestRealRunInPlaceHandoffExecsWithoutStop(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fixture := newProviderRegistrationFixture(t)
	// The registration fixture only models API registration. The live
	// transport's handshake routes are not what this test is exercising.
	baseHandler := fixture.server.Config.Handler
	fixture.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet && r.URL.Path == "/") || (r.Method == http.MethodPost && r.URL.Path == "/connect/control") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		baseHandler.ServeHTTP(w, r)
	})
	var execed atomic.Bool
	var exitCode atomic.Int32
	exitCode.Store(-1)
	containerHandoffForTest(t, func() {}, func() error { execed.Store(true); return nil })
	origExit := exitFunc
	exitFunc = func(code int) { exitCode.CompareAndSwap(-1, int32(code)) }
	t.Cleanup(func() {
		exitFunc = origExit
		ResetHotSwapStateForTest()
	})
	authed := make(chan struct{}, 8)
	runDone := make(chan error, 1)
	parent, stop := context.WithTimeout(t.Context(), 60*time.Second)
	defer stop()
	hooks := providerRegistrationHooks{afterAuthenticated: func(string, connect.Id, []byte) error {
		authed <- struct{}{}
		return nil
	}}
	go func() {
		runDone <- fixture.settings(true).run(context.WithValue(parent, providerRegistrationHooksKey{}, hooks), &providerRefusedWriter{})
	}()
	select {
	case <-authed:
	case err := <-runDone:
		t.Fatalf("run ended early: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("no slot authenticated")
	}
	trigger := getHotSwapTrigger()
	if trigger == nil {
		t.Fatal("no trigger")
	}
	err := trigger()
	t.Logf("handoff err=%v execed=%t exit=%d outerCtxErr=%v", err, execed.Load(), exitCode.Load(), parent.Err())
	stop()
	select {
	case <-runDone:
	case <-time.After(20 * time.Second):
	}
	if !execed.Load() {
		t.Fatal("no stop was requested, but the in-place handoff did not exec")
	}
}

func TestHotSwapStopRequestedReadsSignalAndShutdown(t *testing.T) {
	signalCtx, cancelSignal := context.WithCancel(t.Context())
	defer cancelSignal()
	var requested atomic.Bool
	ctx := withHotSwapStop(t.Context(), signalCtx, &requested)
	if hotSwapStopRequested(ctx) {
		t.Fatal("live signal context and unset shutdown flag reported a stop")
	}
	requested.Store(true)
	if !hotSwapStopRequested(ctx) {
		t.Fatal("requested control-socket shutdown was not a stop")
	}
	requested.Store(false)
	cancelSignal()
	if !hotSwapStopRequested(ctx) {
		t.Fatal("cancelled signal context was not a stop")
	}
}
