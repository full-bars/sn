// The provide command owns its long-lived status worker and diagnostic sink.
// Optional log failures never decide authentication, custody or cancellation.
package miner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
)

// Configuration is copied before workers start and is immutable for one run.
type providerRunSettings struct {
	wallet        string
	walletProof   *snWalletProof
	apiUrl        string
	connectUrl    string
	port          int
	proxySettings []*connect.ProxySettings
	// proxySourceOf is each proxy identity's provenance ("file", "internal",
	// "url"), as the proxy manager recorded it when it built the launch set.
	// The warmth launch ordering (proxy_manager_warmth.go) reads it to keep
	// unproven URL-sourced identities behind the curated list; a nil map
	// treats every proxy as trusted provenance.
	proxySourceOf map[string]string
	// the explicit --max-memory, or 0 when absent; the profile tiers use it
	// to decide whether an operator value already wins
	maxMemory        connect.ByteCount
	memoryPlan       providerMemoryPlan
	testEgressDialer *connect.DialContextSettings
	// the udp check of each proxy slot (proxy_slot_udp.go); nil uses
	// defaultProxySlotUdpSettings
	proxyUdp *proxySlotUdpSettings
	// --allow-client-registration or ALLOW_CLIENT_REGISTRATION. Without it, a
	// new slot still registers once the directory holds the provider key
	// (run.go). With or without it, a new slot with a saved 3.23-fix
	// identity registers only after the platform says the saved client does
	// not exist.
	allowClientRegistration bool
	// the operator's own --allow-client-registration. Device-level identity
	// decisions (a first key, the automatic legacy import, a capture launch)
	// still read only this, so permitting a slot to create a client can never
	// silently replace a key or skip the import.
	explicitClientRegistration bool
	adoptLegacyProviderKey     bool
	// the waits between registration attempts after an availability failure;
	// nil uses defaultProviderRegistrationRetrySettings
	registrationRetry *providerRegistrationRetrySettings
	// fork-only: automatic import of 3.23-fix saved identities is on by
	// default; --no-legacy-import disables it entirely
	noLegacyImport bool
	// clientGone asks whether a saved 3.23-fix client still exists; nil uses
	// newLegacyClientGoneCheck (tests)
	clientGone *legacyClientGoneCheck
	// fork-only: the total proving budget of the automatic import; 0 takes
	// the package default (5m). --legacy-import-budget and
	// URNETWORK_LEGACY_IMPORT_BUDGET override it.
	legacyImportBudget time.Duration
	// an operator child of provide --all-operators --auto-register: a network
	// sign-in the renewal call rejects is set aside and the child exits
	quarantineRejectedSignIn bool
	// identityRecovery replaces a slot's rejected identity without a restart.
	// Nil leaves a rejected slot stopped (the profile runs and most tests).
	identityRecovery       *identityRecovery
	closeReportDomainHash  [32]byte
	workCapturePath        string
	workCaptureSha256      string
	requireWorkCapture     bool
	contractCapturePath    string
	contractCaptureSha256  string
	requireContractCapture bool
	// A spawned HotSwap candidate marks itself here: URNETWORK_HOTSWAP=1 with
	// the IPC channel the parent handed over (fd 3 on Unix, the pipe named in
	// the environment on Windows). The candidate ACKs the parent once its
	// first slot is live, and only then binds the control socket and starts
	// its own trigger/listener — the parent holds both until it yields.
	hotSwapIPC       io.ReadWriteCloser
	hotSwapCandidate bool
	// opts is the parsed CLI options, threaded to the handoff trigger for the
	// v33 signature (the handoff re-execs the same argv, not these options).
	opts docopt.Opts
	// the exit DNS check's timing; nil makes no check, as in an operator
	// child, whose supervisor checks; a run of proxy slots makes none either
	// (exit_dns.go)
	exitDnsCheck *minerExitDnsCheckSettings
	// where a finding is written for a person, as a framed block; nil writes
	// none (miner_findings.go)
	findingLog io.Writer
	// set when an in-process shutdown command (control socket or status
	// endpoint) cancels the inner run context while the outer signal context
	// is still live, so provide exits 0 instead of 1.
	shutdownRequested *atomic.Bool
	// --no-fleet-auto-sign: this host never asks for or signs a fleet binding
	noFleetAutoSign bool
}

// This owner starts exactly one Serve goroutine after listener admission. Its
// Close interrupts network I/O and joins Serve before the exporter can close.
type providerStatusServer struct {
	server  *http.Server
	handler *providerStatusHandler
	done    chan error
	// closed is closed by close, to end a wait between listen attempts.
	closed chan struct{}
}

// Every admitted Status call is owned until it returns. Admission and the
// transition to closing share one lock, so Wait never races a later Add.
type providerStatusHandler struct {
	stateLock  sync.Mutex
	closing    bool
	workers    sync.WaitGroup
	status     *Status
	afterAdmit func(context.Context)
}

// Hooks expose actual request admission, not a substitute HTTP/status result.
type providerStatusHooks struct {
	afterAdmit func(context.Context)
	progress   *providerProgressOwner
	// relisten opens the status port again after the listener failed. Nil
	// leaves a failed listener ending the run.
	relisten func() (net.Listener, error)
	// bindErr is the failure of the first bind. There is no listener then, and
	// relisten opens the port later.
	bindErr error
	// retryWait waits between two attempts, until closed is closed.
	retryWait func(closed <-chan struct{})
}

const providerStatusRetryInterval = 30 * time.Second

func waitProviderStatusRetry(closed <-chan struct{}) {
	select {
	case <-closed:
	case <-time.After(providerStatusRetryInterval):
	}
}

// A late request after closure does not invoke Status or begin response I/O.
func (self *providerStatusHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	admitted := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closing {
			return false
		}
		self.workers.Add(1)
		return true
	}()
	if !admitted {
		return
	}
	defer self.workers.Done()
	if self.afterAdmit != nil {
		self.afterAdmit(r.Context())
	}
	self.status.ServeHTTP(w, r)
}

// Close admission before the network shutdown can release in-flight handlers.
func (self *providerStatusHandler) stopAdmission() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.closing = true
}

// A disabled status port creates no worker. A port that is busy is tried again
// while the providers run: a hot restart candidate finds its parent on it.
func newProviderStatusServer(port int, output *providerDiagnostics, cancel context.CancelFunc, progress *providerProgressOwner) *providerStatusServer {
	if port <= 0 {
		return nil
	}
	listen := func() (net.Listener, error) { return net.Listen("tcp", fmt.Sprintf(":%d", port)) }
	return openProviderStatusServer(listen, output, cancel, providerStatusHooks{progress: progress})
}

func openProviderStatusServer(listen func() (net.Listener, error), output *providerDiagnostics, cancel context.CancelFunc, hooks providerStatusHooks) *providerStatusServer {
	listener, err := listen()
	hooks.relisten, hooks.bindErr = listen, err
	return startProviderStatusServer(listener, output, cancel, hooks)
}

// The supplied listener transfers to this concrete HTTP owner. Tests can own
// an ephemeral loopback socket without racing a close/rebind port selection.
func startProviderStatusServer(listener net.Listener, output *providerDiagnostics, cancel context.CancelFunc, hooks ...providerStatusHooks) *providerStatusServer {
	handler := &providerStatusHandler{status: &Status{diagnostics: output}}
	var relisten func() (net.Listener, error)
	var bindErr error
	retryWait := waitProviderStatusRetry
	if len(hooks) > 0 {
		handler.afterAdmit = hooks[0].afterAdmit
		handler.status.progress = hooks[0].progress
		relisten = hooks[0].relisten
		bindErr = hooks[0].bindErr
		if hooks[0].retryWait != nil {
			retryWait = hooks[0].retryWait
		}
	}
	self := &providerStatusServer{
		server:  &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, ErrorLog: log.New(providerStatusLogWriter{diagnostics: output}, "", 0)},
		handler: handler,
		done:    make(chan error, 1),
		closed:  make(chan struct{}),
	}
	go func() {
		err := serveProviderStatus(self, listener, bindErr, output, relisten, retryWait)
		cancel()
		self.done <- err
	}()
	if bindErr == nil {
		output.observe(providerStatusStarted, 0, false, nil, 0, nil)
	}
	return self
}

// serveProviderStatus serves until close. With relisten, a failed bind or
// listener is reported and opened again: the status port is not worth the provider run.
func serveProviderStatus(
	self *providerStatusServer,
	listener net.Listener,
	bindErr error,
	output *providerDiagnostics,
	relisten func() (net.Listener, error),
	retryWait func(<-chan struct{}),
) error {
	err := bindErr
	if err == nil {
		err = self.server.Serve(listener)
	}
	for {
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		output.observe(providerStatusFailed, 0, false, err, 0, nil)
		if relisten == nil {
			return err
		}
		retryWait(self.closed)
		select {
		case <-self.closed:
			return nil
		default:
		}
		if listener, err = relisten(); err == nil {
			output.observe(providerStatusStarted, 0, false, nil, 0, nil)
			// Serve closes the listener and returns ErrServerClosed if the
			// server was closed in the meantime.
			err = self.server.Serve(listener)
		}
	}
}

// Only the enclosing run calls this once, after its provider workers join.
func (self *providerStatusServer) close() error {
	if self == nil {
		return nil
	}
	self.handler.stopAdmission()
	close(self.closed)
	err := errors.Join(self.server.Close(), <-self.done)
	self.handler.workers.Wait()
	return err
}

// Standard HTTP diagnostics are acknowledged as a closed notice. Their raw
// request/error text is never retained or copied into the output queues.
type providerStatusLogWriter struct{ diagnostics *providerDiagnostics }

// The standard library owns incoming bytes; this callback borrows them only.
func (self providerStatusLogWriter) Write(raw []byte) (int, error) {
	self.diagnostics.observe(providerStatusNotice, 0, false, nil, 0, nil)
	return len(raw), nil
}
