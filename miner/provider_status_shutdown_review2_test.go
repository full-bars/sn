//go:build linux || darwin

package miner

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A run that fails on its own must not look like a requested shutdown, with
// or without the status port enabled. A status server that closed normally
// used to record a shutdown, turning every failed run into a clean exit 0.
func TestRunFailureNotRecordedAsShutdownWithStatusPort(t *testing.T) {
	for _, withPort := range []bool{false, true} {
		name := "port0"
		if withPort {
			name = "statusport"
		}
		t.Run(name, func(t *testing.T) {
			restoreStore := withGlobalStore(t, filepath.Join(t.TempDir(), ".client_jwts.json"))
			defer restoreStore()
			t.Setenv("HOME", t.TempDir())
			fixture := newProviderRegistrationFixture(t)
			settings := fixture.settings(true)
			settings.shutdownRequested = &atomic.Bool{}
			if withPort {
				l, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				settings.port = l.Addr().(*net.TCPAddr).Port
				l.Close()
			}
			stop := errors.New("synthetic slot failure")
			parent, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			hooks := providerRegistrationHooks{afterAuthenticated: func(string, connect.Id, []byte) error { return stop }}
			err := settings.run(context.WithValue(parent, providerRegistrationHooksKey{}, hooks), &providerRefusedWriter{})
			_, special := providerRunExitCode(err)
			code, failed := providerRunFailureExitCode(err, parent, settings.shutdownRequested.Load())
			t.Logf("err=%v special=%t shutdownRequested=%t failure=(%d,%t)", err, special, settings.shutdownRequested.Load(), code, failed)
			if settings.shutdownRequested.Load() {
				t.Fatal("nobody asked for a shutdown, but the run recorded one")
			}
		})
	}
}
