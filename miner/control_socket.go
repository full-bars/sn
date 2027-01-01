package miner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/urfoundation/sn/miner/cpuwindow"
	"github.com/urnetwork/connect"
)

// control_socket.go ports the 3.23-fix v33 provider's control socket
// (provider/control_socket.go) onto the miner. This is the daemon surface the
// unmodified Go urnet-tools and urnet-docker clients drive:
//
//   - path <state>/provider.sock, where the state directory is the miner's
//     providerStateDir (so URNETWORK_STATE_DIR works exactly as it does for
//     the relay);
//   - newline-delimited JSON, one request per line, one response per line, in
//     order;
//   - the v33 command set: set, clear, get, status, history, version,
//     snapshot, traffic, internals, goroutines, trim_preview, ledger,
//     shutdown, audit (plus hotswap, whose trigger the daemon wires, and
//     proxy_scan, the one-shot capability scan);
//   - socket mode 0600, platform ACL restriction and peer credential
//     verification on every connection;
//   - a 4 KiB cap on a "set" value and a 64 KiB cap on one request line.
//
// Responses are written as one JSON line each and are refused with a
// structured error if they would exceed the client's 1 MiB read cap.

// maxControlRequestLine is the largest accepted request line.
const maxControlRequestLine = 64 * 1024

// maxControlSetValue is the largest accepted "set" value.
const maxControlSetValue = 4 * 1024

// maxControlResponseBytes is the client-enforced cap on one response line
// (internal/urnettools/control_client.go). The server refuses to write a
// larger reply: a client would reject it as a possible hostile socket.
const maxControlResponseBytes = 1 << 20

// controlSocketPath returns <state>/provider.sock - the Unix domain socket
// urnet-tools talks to instead of writing override files directly. The
// provider is the only writer of its own settings (see controlState); this
// socket is how another process asks it to change one.
func controlSocketPath() (string, error) {
	return providerStatePath("provider.sock")
}

// controlRequest is one line of the socket protocol.
type controlRequest struct {
	Cmd     string `json:"cmd"` // "set", "clear", "get", "status", "history", "version", "snapshot", "traffic", "internals", "goroutines", "trim_preview", "ledger", "diag", "shutdown", "audit", "hotswap", or "proxy_scan"
	Key     string `json:"key"`
	Value   string `json:"value,omitempty"`
	Limit   int    `json:"limit,omitempty"`   // for "history" and "ledger"
	Cursor  string `json:"cursor,omitempty"`  // for "history"
	V       int    `json:"v,omitempty"`       // protocol version; 0 = legacy
	Action  string `json:"action,omitempty"`  // for "audit" command: "status", "on", "off", "release"
	Address string `json:"address,omitempty"` // for "audit" release action
	Profile bool   `json:"profile,omitempty"` // for "diag": true asks for the deep capture (forced GC plus CPU profile). Absent is the light default, so an older tool still gets a working light bundle.
}

// settingInfo is the per-key detail returned by the "status" command.
type settingInfo struct {
	Value  string     `json:"value"`
	Source string     `json:"source"`
	SetAt  *time.Time `json:"set_at,omitempty"`
}

var cpuWindowRead = cpuwindow.NewCollector(0).Get

type vitalsHistory struct {
	Version int                 `json:"version"`
	Fine    []vitalsSample      `json:"fine"`
	Coarse  []vitalsCoarseEntry `json:"coarse"`
	// CoarseDropped counts the oldest entries left out to fit one reply.
	CoarseDropped int `json:"coarse_dropped,omitempty"`
}

// fitVitalsHistory drops the oldest minutes until the reply is within the cap
// the client enforces, so a full day of history never turns into an error.
func fitVitalsHistory(h *vitalsHistory) *vitalsHistory {
	for len(h.Coarse) > 0 {
		data, err := json.Marshal(controlResponse{OK: true, Vitals: h})
		if err != nil || len(data) <= maxControlResponseBytes {
			break
		}
		drop := len(h.Coarse)/10 + 1
		h.Coarse = h.Coarse[drop:]
		h.CoarseDropped += drop
	}
	return h
}

// controlResponse is one line of the socket protocol's reply.
type controlResponse struct {
	Vitals       *vitalsHistory `json:"vitals,omitempty"`
	OK           bool           `json:"ok"`
	Value        string         `json:"value,omitempty"`
	Found        bool           `json:"found,omitempty"`
	Error        string         `json:"error,omitempty"`
	NeedsRestart bool           `json:"needs_restart,omitempty"`
	// Effect is what a set or clear did: "live" (applied to the running
	// process), "restart" (consumed at the next start) or "none" (persisted
	// for 3.23-fix compatibility, but nothing in this build reads it and no
	// restart will change that). Empty from a build that does not classify;
	// clients fall back to needs_restart alone.
	Effect     string                 `json:"effect,omitempty"`
	Entries    []CommandAudit         `json:"entries,omitempty"`
	NextCursor string                 `json:"next_cursor,omitempty"`
	Settings   map[string]settingInfo `json:"settings,omitempty"`
	// HostCapability reports what this host can reach, which is why an
	// activation pass is charged one post or two.
	HostCapability *hostCapability `json:"host_capability,omitempty"`
	// IdentityRecovery counts identity self-heal events since start.
	IdentityRecovery map[string]uint64 `json:"identity_recovery,omitempty"`
	// CPUWindow is the host CPU split of the last profile window (see cpuwindow).
	CPUWindow *cpuwindow.Reply `json:"cpu_window,omitempty"`
	// StartupValues maps restart-required keys to the values the running
	// process actually started with; the dashboard compares them against the
	// current values to decide whether a restart banner is warranted.
	StartupValues map[string]string `json:"startup_values,omitempty"`
	Version       int               `json:"v,omitempty"` // protocol version echoed back
	// BuildVersion is the provider's own release version, answered by the
	// "version" command.
	BuildVersion string `json:"build_version,omitempty"`
	// InstanceID identifies this process image (fresh per start, also
	// across an in-place execve), answered by "version" so update
	// verification can tell a HotSwap successor from the parent it
	// replaced — no peer credentials or PID comparison needed.
	InstanceID string `json:"instance_id,omitempty"`
	// PID is this process's pid, answered by "version" alongside
	// InstanceID.
	PID int `json:"pid,omitempty"`
	// TookOverHotSwap is true when this process took over from a HotSwap
	// handoff and bound its own control socket as the successor.
	TookOverHotSwap bool `json:"took_over_hotswap,omitempty"`
	// TakeoverAt is when that takeover completed (the socket bind).
	TakeoverAt time.Time `json:"takeover_at,omitzero"`
	// MetricsAddrs are the addresses /metrics listens on. Empty when metrics
	// is off.
	MetricsAddrs []string `json:"metrics_addrs,omitempty"`
	// Snapshot is the live node picture, answered by "snapshot".
	Snapshot *nodeSnapshot `json:"snapshot,omitempty"`
	// Traffic is the light live-counter reply, answered by "traffic".
	Traffic *liveTraffic `json:"traffic,omitempty"`
	// Internals and Goroutines are the runtime views, answered by "internals"
	// and "goroutines".
	Internals  *nodeInternals   `json:"internals,omitempty"`
	Goroutines *goroutineGroups `json:"goroutines,omitempty"`
	// ProxyAudit is the proxy audit engine's last completed tick. Nil when
	// the provider has no audit engine.
	ProxyAudit *proxyAuditStatus               `json:"proxy_audit,omitempty"`
	Audit      *proxyAuditStatus               `json:"audit,omitempty"`
	Extender   *providerExtenderControlReading `json:"extender,omitempty"`
	// ProxyCells is the compact per-proxy grid payload answered by "proxy_cells".
	// ProxyCellsV2 carries a 64-bit index per proxy when any ID exceeds 65535.
	ProxyCells   []byte `json:"proxy_cells,omitempty"`
	ProxyCellsV2 []byte `json:"proxy_cells_v2,omitempty"`
	// ProxyCellDetail is the full per-proxy record for the grid's popup,
	// answered by "proxy_cell_detail".
	ProxyCellDetail []ProxyCellDetail `json:"proxy_cell_detail,omitempty"`
}

var errControlSocketLive = errors.New("control socket has a live listener")

// controlSocketRetryInterval is how often an unbound provider retries the bind,
// and controlSocketHealthInterval is how often a bound one checks that its own
// socket still answers. Vars so tests can shorten them.
var (
	controlSocketRetryInterval  = time.Second
	controlSocketHealthInterval = 30 * time.Second
	controlSocketDialTimeout    = time.Second
)

// controlSocketBinder owns the control socket of one provider process. It binds
// the socket, serves it, and keeps it bound: a restart can start the new
// provider while the old one is still tearing down and holding the socket, and
// a takeover can leave a socket file with nothing behind it. Both used to leave
// the provider without a control socket until the next restart.
type controlSocketBinder struct {
	state *controlState
	path  string

	// hold and afterBind are optional. A bind that happens after startup
	// (the old holder let go, or the socket vanished) must do what the startup
	// bind does: keep socket mutations back until the override queue has been
	// merged, because commands sent while no socket answered were queued and
	// would otherwise wait for the next restart. hold is called before every
	// bind attempt and returns the release. afterBind runs once a bind
	// succeeded, before the release.
	hold      func() (release func())
	afterBind func()

	mu       sync.Mutex
	ln       net.Listener
	closed   bool
	attempts int // failed binds since the last success, for log pacing
}

// bindControlSocket removes a stale socket file and listens on path with
// owner-only access. It returns an error wrapping errControlSocketLive while
// another process holds the socket.
func bindControlSocket(path string) (net.Listener, error) {
	if err := secureControlSocketDirectory(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("control socket directory: %w", err)
	}
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("control socket listen: %w", err)
	}
	// Unix sockets inherit umask at creation time rather than an explicit
	// mode argument to Listen, so lock it down explicitly: owner-only, no
	// group/other access. Anyone who can reach this socket can change
	// provider settings.
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("control socket chmod: %w", err)
	}
	// On Windows, os.Chmod 0600 does not set NTFS permissions — any local
	// user could connect. Apply platform-specific ACL restrictions after
	// creation so only the current user can reach the socket.
	if err := restrictSocketACL(path); err != nil {
		ln.Close()
		return nil, fmt.Errorf("control socket ACL: %w", err)
	}
	return ln, nil
}

func serveControlListener(ln net.Listener, state *controlState) {
	// The accept loop is the control socket's long-running server loop, so it
	// runs under the supervisor: a panic in it must not leave the socket file
	// bound with nothing accepting for the rest of the process. Its one
	// orderly end is the listener closing (shutdown, or a hotswap quiesce),
	// which is not a failure — the run cancels acceptCtx so the supervisor
	// exits instead of restarting a server whose listener is gone.
	acceptCtx, acceptCancel := context.WithCancel(context.Background())
	acceptRef := newLoopRef("control_socket_accept")
	go func() {
		defer acceptCancel()
		superviseLoop(acceptCtx, acceptRef, func() {
			var acceptBackoff time.Duration
			for {
				conn, err := ln.Accept()
				if err != nil {
					if acceptLoopShouldStop(err) {
						acceptCancel()
						return
					}
					// Anything else is transient (descriptor exhaustion during a
					// connection spike is the realistic one). Returning here would
					// leave the socket file on disk with nothing listening.
					if acceptBackoff == 0 {
						acceptBackoff = 5 * time.Millisecond
					} else if acceptBackoff < time.Second {
						acceptBackoff *= 2
					}
					tlog("⚠️ [control] accept failed, retrying in %s: %v\n", acceptBackoff, err)
					time.Sleep(acceptBackoff)
					continue
				}
				acceptBackoff = 0
				// One connection handler per connection: a panic in a command
				// handler must end that connection, not the miner. The handler's
				// own defer closes the connection as the panic unwinds.
				goSafe("control-socket-conn", func() { handleControlConn(conn, state) })
			}
		}, nil)
	}()

}

// controlSocketAnswers reports whether something accepts connections at path.
func controlSocketAnswers(path string) bool {
	conn, err := net.DialTimeout("unix", path, controlSocketDialTimeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// step does one round of upkeep. Unbound, it tries to bind. Bound, it checks
// that the socket still answers and rebinds if it does not. It is a no-op once
// the binder is closed. The supervising goroutine calls it on a timer, and tests
// call it directly.
func (b *controlSocketBinder) step() {
	b.mu.Lock()
	closed, ln := b.closed, b.ln
	b.mu.Unlock()
	if closed {
		return
	}
	// Dial outside the lock: cleanup runs at the hotswap commit point and must
	// not wait on a slow dial.
	if ln != nil {
		if controlSocketAnswers(b.path) {
			return
		}
		tlog("⚠️ [control] socket %s does not answer, binding it again\n", b.path)
	}

	// Socket mutations wait from before the bind until the queue merge is done,
	// the same order as the startup bind. Taken outside b.mu so cleanup never
	// waits on it.
	if b.hold != nil {
		defer b.hold()()
	}
	if b.rebind(ln) && b.afterBind != nil {
		b.afterBind()
	}
}

// rebind replaces old (nil when unbound) with a fresh listener. It reports
// whether a new socket is now serving.
func (b *controlSocketBinder) rebind(old net.Listener) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.ln != old {
		return false
	}
	if old != nil {
		// The old listener's path is already gone or dead. Closing it must not
		// unlink whatever sits at the path now: another process may have bound
		// a socket there since the check.
		if ul, ok := old.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(false)
		}
		old.Close()
		b.ln = nil
	}
	fresh, err := bindControlSocket(b.path)
	if err != nil {
		b.attempts++
		if errors.Is(err, errControlSocketLive) {
			if b.attempts == 1 || b.attempts%60 == 0 {
				tlog("⚠️ [control] %v; urnet-tools cannot reach this provider yet, trying again every %s\n", err, controlSocketRetryInterval)
			}
		} else if b.attempts == 1 || b.attempts%60 == 0 {
			tlog("⚠️ [control] failed to bind the control socket, trying again every %s: %v\n", controlSocketRetryInterval, err)
		}
		return false
	}
	b.ln = fresh
	go serveControlListener(fresh, b.state)
	if b.attempts > 0 {
		tlog("[control] control socket bound after %d failed attempts\n", b.attempts)
	}
	b.attempts = 0
	return true
}

// close stops the binder and closes the listener. It reports whether this
// binder had a bound socket, so the caller removes only a file it owns.
func (b *controlSocketBinder) close() (hadSocket bool) {
	b.mu.Lock()
	b.closed = true
	ln := b.ln
	b.ln = nil
	b.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	return ln != nil
}

// newControlSocketBinder makes the first bind attempt. It returns a binder with
// the socket up, or one that still has to retry when another process holds the
// socket (the old provider of a restart, still shutting down). A failure that
// retrying cannot fix, such as no home directory, is returned.
func newControlSocketBinder(state *controlState) (*controlSocketBinder, error) {
	if globalAuditRing == nil {
		initControlAuditRing()
	}
	path, err := controlSocketPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	b := &controlSocketBinder{state: state, path: path}
	ln, err := bindControlSocket(path)
	switch {
	case err == nil:
		b.ln = ln
		go serveControlListener(ln, state)
	case errors.Is(err, errControlSocketLive):
		b.attempts = 1
		tlog("⚠️ [control] %v; urnet-tools cannot reach this provider yet, trying again every %s\n", err, controlSocketRetryInterval)
	default:
		return nil, err
	}
	return b, nil
}

// supervise runs step on a timer until ctx is canceled, then closes the socket.
func (b *controlSocketBinder) supervise(ctx context.Context) {
	for {
		wait := controlSocketHealthInterval
		b.mu.Lock()
		if b.ln == nil {
			wait = controlSocketRetryInterval
		}
		b.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			b.close()
			return
		case <-timer.C:
			b.step()
		}
	}
}

// startControlSocket opens the control socket and serves it until ctx is
// canceled. Returns once the first bind attempt is done, with the socket up or
// with a background retry running. Serving and upkeep happen on background
// goroutines. The returned cleanup func closes the listener and removes the
// socket file, and stops the retries. Call it (or just let ctx cancellation do
// the equivalent) on shutdown.
func startControlSocket(ctx context.Context, state *controlState) (func(), error) {
	return startControlSocketHooked(ctx, state, nil, nil)
}

// startControlSocketHooked is startControlSocket with the hooks a later bind
// needs (see controlSocketBinder). The hooks do not run for the first bind: the
// caller orders that one itself.
func startControlSocketHooked(ctx context.Context, state *controlState, hold func() func(), afterBind func()) (func(), error) {
	cleanup, _, err := startControlSocketHookedBound(ctx, state, hold, afterBind)
	return cleanup, err
}

// startControlSocketHookedBound also reports whether this first bind got the
// socket (false while another process still holds the path).
func startControlSocketHookedBound(ctx context.Context, state *controlState, hold func() func(), afterBind func()) (func(), bool, error) {
	// Background work this socket starts follows the provider's lifetime,
	// so a clean shutdown cancels it instead of leaving it to process exit.
	state.setLifetimeContext(ctx)
	b, err := newControlSocketBinder(state)
	if err != nil {
		return nil, false, err
	}
	bound := b.ln != nil
	b.hold, b.afterBind = hold, afterBind
	goSafe("control-socket-upkeep", func() { b.supervise(ctx) })

	// cleanup is idempotent: the hotswap commit point quiesces this socket
	// and a later graceful-exit path may call it again. A second call must
	// not os.Remove(path) — by then the successor may have bound its own
	// socket at the same path. A binder that never got the socket must not
	// remove the file either: it belongs to the process that holds it.
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			if b.close() {
				os.Remove(b.path)
			}
		})
	}
	return cleanup, bound, nil
}

// removeStaleSocket removes path if nothing is actually listening on it - a
// leftover from a previous process that did not shut down cleanly. If a live
// process IS listening it leaves the file alone and returns an error instead
// of stealing the socket out from under a running instance.
func removeStaleSocket(path string) error {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	conn, err := net.Dial("unix", path)
	if err == nil {
		conn.Close()
		return fmt.Errorf("control socket %s already has a live listener (%w); is another provider instance running?", path, errControlSocketLive)
	}
	// ECONNREFUSED (or similar): the file exists but nothing is listening.
	return os.Remove(path)
}

// acceptLoopShouldStop reports whether an Accept error means the listener is
// gone for good. Only a closed listener ends the loop.
func acceptLoopShouldStop(err error) bool {
	return errors.Is(err, net.ErrClosed)
}

func handleControlConn(conn net.Conn, state *controlState) {
	defer conn.Close()

	// Read deadline: 5 seconds per line - prevents slowloris-style
	// connections that hold the socket open without sending data. Writes get
	// their own deadline: without it a client that sends a request and stops
	// reading blocks the response write forever.
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))

	// Peer credential check (Linux/FreeBSD): verify the connecting process
	// UID matches the provider UID, or is root. Defense in depth alongside the
	// 0600 permissions.
	if uc, ok := conn.(*net.UnixConn); ok {
		if err := verifyPeerCredentials(uc); err != nil {
			// Send a structured error so the CLI prints a real message
			// instead of "connection reset by peer".
			conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			writeControlResponse(conn, controlResponse{OK: false, Error: err.Error()})
			tlog("🔒 [control] rejected connection: %s\n", err)
			return
		}
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 4*1024), maxControlRequestLine)
	for scanner.Scan() {
		// Reset deadlines for each line on a keep-alive connection.
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))

		var req controlRequest
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			writeControlResponse(conn, controlResponse{OK: false, Error: "invalid request: " + err.Error()})
			continue
		}
		// Max value size: 4 KiB for set values.
		if req.Cmd == "set" && len(req.Value) > maxControlSetValue {
			writeControlResponse(conn, controlResponse{OK: false, Error: "value too large (max 4 KiB)"})
			continue
		}

		// Version negotiation: v=1 is current; v=0 is legacy (accepted).
		if req.V > 1 {
			writeControlResponse(conn, controlResponse{OK: false, Error: "unsupported_version", Version: 1})
			continue
		}

		resp := handleControlRequest(state, req)
		noteControlAction(req, resp)
		// A slow handler (diag runs for about 40 seconds) has used up the
		// deadlines set above. Without a fresh write deadline its reply would
		// fail on a connection that is perfectly healthy.
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if req.V >= 1 {
			resp.Version = 1
		}
		writeControlResponse(conn, resp)
	}
}

// writeControlResponse writes exactly one JSON line. A reply over the
// client's 1 MiB read cap is replaced with a structured error: the client
// treats an oversized line as a possible hostile socket and refuses it.
func writeControlResponse(conn net.Conn, resp controlResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		data, _ = json.Marshal(controlResponse{OK: false, Error: "response marshal failed: " + err.Error()})
	}
	if len(data) > maxControlResponseBytes {
		data, _ = json.Marshal(controlResponse{OK: false, Error: fmt.Sprintf("response too large (%d bytes, max %d)", len(data), maxControlResponseBytes)})
	}
	data = append(data, '\n')
	conn.Write(data)
}

// formerValue renders the previous value of a control key for the log line,
// distinguishing "was empty" from "was never set".
func formerValue(old string, had bool) string {
	if !had {
		return "unset"
	}
	if old == "" {
		return `""`
	}
	return old
}

// controlLiveEffectKeys tracks which control keys the miner can apply at
// runtime without a restart. It is the subset of the v33 live set the miner
// has a live consumer for: the Go runtime knobs, the dialer/upgrade toggles
// the pinned connect exports, and the proxy-manager overrides the running
// fetcher/reaper re-read on every cycle.
//
// smart_dialer is live again, and this time the claim is kept: the probes it
// enables live in one scheduler goroutine over egress paths
// (smart_dialer_scheduler.go) that the set starts and the clear stops, so a
// running miner begins probing at once instead of waiting for identities to
// re-authenticate (they never do: a slot authenticates once). A key that is in
// this table must have a case in applyControlLiveSideEffect; controlKeyEffect
// derives its answer from this membership, so a key cannot be live here and
// restart-required there.
var controlLiveEffectKeys = map[string]bool{
	"extender":                    true,
	"identity_self_heal":          true,
	"extender_tcp443":             true,
	"extender_udp443":             true,
	"extender_udp4053":            true,
	"extender_udp53":              true,
	"gomemlimit":                  true,
	"gogc":                        true,
	"h1_plus":                     true,
	"h3":                          true,
	"tls_hello":                   true,
	"platform_auth":               true,
	"dns_backup":                  true,
	"connection_region":           true,
	"connection_recovery":         true,
	"metrics":                     true,
	"metrics_listen":              true,
	"proxy_self_heal":             true,
	"proxy_url_max":               true,
	"metrics_proxy_series":        true,
	"metrics_cache_seconds":       true,
	"mem_shed":                    true,
	"proxy_url_refresh":           true,
	"proxy_dead_cleanup_scope":    true,
	"proxy_dead_cleanup_interval": true,
	"hot_restart":                 true,
	"proxy_audit":                 true,
	"pprof":                       true,
	"fast_auth":                   true,
	"oom_cap":                     true,
	"baseline":                    true,
	"smart_dialer":                true,
	"p2p_source_binding":          true,
	"p2p_forged_source_drop":      true,
	"log_level":                   true,
}

// controlRestartEffectKeys are accepted and persisted, have no live consumer,
// but ARE consumed at startup: seedEnvFromControlState re-exports profile and
// ramlogs as URNETWORK_PROFILE and URNETWORK_RAMLOGS before initGlog reads
// them. A restart applies them; a set on a running miner cannot. They are the
// only keys that truthfully report needs_restart.
//
// smart_dialer was in this table while its probe loops were per identity and
// created inside the slot goroutine: no live case could start them, so the
// honest answer was "next start". The scheduler made the live case possible, so
// it moved back to controlLiveEffectKeys and out of here.
var controlRestartEffectKeys = map[string]bool{
	"profile": true,
	"ramlogs": true,
}

// controlNoEffectKeys are accepted and persisted so unmodified 3.23-fix
// tooling keeps working, but nothing in the miner reads them and no restart
// changes that. node_name is not a miner label: its client description is
// "provider <os> <version>" (minerProviderDescription), and it publishes no
// node name. ip_version has no control-driven consumer either: the transport
// family comes from the SDK/connect pin, not from this key. h3_datagram and
// h3_datagram_send are the same case: the pinned connect offers and sends
// QUIC DATAGRAM by default and exposes no runtime toggle, so there is nothing
// a set could switch on or off (see applyControlLiveSideEffect). They must
// never be reported as live-applied nor as restart-pending.
var controlNoEffectKeys = map[string]bool{
	"node_name":        true,
	"ip_version":       true,
	"h3_datagram":      true,
	"h3_datagram_send": true,
}

// controlNoEffectDetail returns the key-specific half of the no-effect answer,
// for keys whose reason is worth naming beyond "no consumer". Every key in
// controlNoEffectKeys is answered by the same branch in
// applyControlLiveSideEffect; this only chooses the wording, so a key can never
// be intercepted by a second case (which would make that branch unreachable
// for it) just to say something more specific.
func controlNoEffectDetail(key string) string {
	switch key {
	case "h3_datagram", "h3_datagram_send":
		// The h3 port is limit-only: the pinned upstream connect offers and
		// sends QUIC DATAGRAM by default and carries no runtime toggle, so
		// neither a set nor a restart can change the datagram lanes.
		return "QUIC datagrams stay on at the upstream always-on default in this build"
	}
	return ""
}

// Effect values reported by the control socket for a set or clear.
const (
	controlEffectLive    = "live"
	controlEffectRestart = "restart"
	controlEffectNone    = "none"
)

// controlKeyEffect classifies what a write to key can do in this build. An
// unclassified (unknown) key keeps the historical restart answer, so adding a
// key to controlKeys without classifying it cannot silently claim a live
// effect.
func controlKeyEffect(key string) string {
	switch {
	case controlLiveEffectKeys[key]:
		return controlEffectLive
	case controlRestartEffectKeys[key]:
		return controlEffectRestart
	case controlNoEffectKeys[key]:
		return controlEffectNone
	}
	return controlEffectRestart
}

// controlNeedsRestart returns true if setting this key requires a provider
// restart to take effect. A key with no consumer at all is false, not true:
// telling an operator to restart for node_name or ip_version would promise an
// effect the restart does not deliver.
func controlNeedsRestart(key string) bool {
	return controlKeyEffect(key) == controlEffectRestart
}

// controlLiveDefaults maps live-applied keys to the runtime values clearing
// them reapplies. Values absent here fall through to the next layer (legacy
// override file, then startup default), which is exactly what v33 does.
//
// smart_dialer is the one entry here that is not live-applied: it is the
// startup default (replaySmartDialerAtStartup), and clearing the key has to
// restore the same off that a state with no opinion resolves to, so it is
// declared here rather than in a second table with the same value.
var controlLiveDefaults = map[string]string{
	"extender":           "on",
	"identity_self_heal": "on",
	"extender_tcp443":    "on",
	"extender_udp443":    "on",
	"extender_udp4053":   "on",
	"extender_udp53":     "on",
	// Zero is a zero-byte limit to the Go runtime, not "unlimited": the apply
	// path maps any non-positive value to math.MaxInt64.
	"gomemlimit": "0",
	"gogc":       "100",
	"pprof":      "on",
	// Without an entry here, clearing metrics called applyControlLiveDefault,
	// which returned nil without touching the listener: the endpoint kept
	// serving while the CLI reported success and no restart needed. That is
	// the control an operator reaches for when scraping goes wrong.
	"metrics": "off",
	// Clearing an explicit address goes back to auto, rebinding a running
	// listener on loopback plus Tailscale.
	"metrics_listen": "auto",
	// Clearing the baseline key re-enables the recorder. Its default is ON,
	// because a free upgrade baseline is the point: an explicit off must not
	// outlive the clear that restores the default.
	"baseline": "on",
	// Clearing smart_dialer restores the measured-cost preference to its off
	// default and stops the probe scheduler (applyControlLiveSideEffect), so a
	// clear is as live as the set that turned it on. It is also the value
	// replaySmartDialerAtStartup uses for a state with no opinion, which is why
	// the default is declared here once and not in the key registries.
	"smart_dialer": "off",
	// Clearing the binding key restores the library's own default rather than
	// a value written here, so the miner cannot drift from the pinned connect.
	// In this pin that default is drop: a bound peer-to-peer lane carries only
	// its adjacent peer's frames.
	"p2p_source_binding": connect.P2PSourceBindingDefault(),
	// Clearing the forged drop key re-enables the drop. A frame on a direct
	// peer-to-peer lane that names the platform or this client is forged in
	// every binding mode, so off is the kill switch, never the resting state.
	"p2p_forged_source_drop": "on",
	// Clearing h1_plus restores the default: H1+ upgrades allowed.
	"h1_plus": "on",
	// Clearing the DNS backup key turns the backup servers back on, the
	// pinned connect default.
	"dns_backup": "on",
	// Clearing the connection region or recovery turns it off.
	"connection_region":   "off",
	"connection_recovery": "off",
	// Clearing audit reapplies the runtime default (off = observe mode),
	// releasing the live override so the persisted value rules.
	"proxy_audit": "off",
	// Clearing the OOM cap key restores the feature's safe default: shadow,
	// decide and log but enforce nothing. Any other choice would make a clear
	// silently start (or keep) shedding proxies.
	"oom_cap": "shadow",
}

func isExtenderCarrierKey(key string) bool {
	switch key {
	case "extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53":
		return true
	default:
		return false
	}
}

// extenderCarrierEnvName maps a carrier control key to its environment
// variable, empty for non-carrier keys.
func extenderCarrierEnvName(key string) string {
	switch key {
	case "extender_tcp443":
		return "URNETWORK_EXTENDER_TCP443"
	case "extender_udp443":
		return "URNETWORK_EXTENDER_UDP443"
	case "extender_udp4053":
		return "URNETWORK_EXTENDER_UDP4053"
	case "extender_udp53":
		return "URNETWORK_EXTENDER_UDP53"
	}
	return ""
}

func extenderDnsPrivilegedPortRequested(environ func(string) string) bool {
	if environ == nil {
		environ = os.Getenv
	}
	switch strings.ToLower(strings.TrimSpace(environ("URNETWORK_EXTENDER_DNS53"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// extenderCarrierEnvEnabled reports the startup default of a carrier key from
// the environment: on unless its variable is off/0/false/no.
func extenderCarrierEnvEnabled(key string, environ func(string) string) bool {
	if environ == nil {
		environ = os.Getenv
	}
	if envName := extenderCarrierEnvName(key); envName != "" {
		switch strings.ToLower(strings.TrimSpace(environ(envName))) {
		case "off", "0", "false", "no":
			return false
		case "on", "1", "true", "yes":
			return true
		}
	}
	if key == "extender_udp53" {
		return extenderDnsPrivilegedPortRequested(environ)
	}
	return true
}

// extenderCarrierDisabled reports whether a carrier is turned off by its
// control setting or its carrier environment variable (control wins).
func extenderCarrierDisabled(key string, environ func(string) string) (disabled bool, explicit bool) {
	if value, ok := globalControlState.get(key); ok {
		return strings.EqualFold(strings.TrimSpace(value), "off"), true
	}
	if environ == nil {
		environ = os.Getenv
	}
	if envName := extenderCarrierEnvName(key); envName != "" {
		switch strings.ToLower(strings.TrimSpace(environ(envName))) {
		case "off", "0", "false", "no":
			return true, true
		case "on", "1", "true", "yes":
			return false, true
		}
	}
	return false, false
}

// carrierChangeOnSet reports whether storing value for key flips whether the
// extender carriers should be running. An unset key follows its environment
// default (on when unset). The control socket's set and the queued-override
// merge both decide the restart from this one function.
func carrierChangeOnSet(key, value, oldValue string, hadOld bool) bool {
	if !isExtenderCarrierKey(key) {
		return false
	}
	oldOn := extenderCarrierEnvEnabled(key, os.Getenv)
	if hadOld {
		oldOn = !strings.EqualFold(oldValue, "off")
	}
	return oldOn != !strings.EqualFold(value, "off")
}

// carrierChangeOnClear reports whether clearing key flips whether the extender
// carriers should be running. Clearing a key returns it to its environment
// default (on when unset).
func carrierChangeOnClear(key, oldValue string, hadOld bool) bool {
	if !isExtenderCarrierKey(key) || !hadOld {
		return false
	}
	defaultOn := extenderCarrierEnvEnabled(key, os.Getenv)
	return !strings.EqualFold(oldValue, "off") != defaultOn
}

// applyControlLiveDefault reapplies the runtime default for a live-applied
// key when it is cleared. Manager-owned proxy keys drop the in-process
// override so the P1 resolvers fall through to the legacy override file and
// then the startup default, exactly as v33 does.
func applyControlLiveDefault(key string) error {
	switch key {
	case "extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53":
		return nil
	case "proxy_url_max", "proxy_url_refresh", "proxy_dead_cleanup_scope", "proxy_dead_cleanup_interval", "proxy_self_heal", "metrics_proxy_series", "metrics_cache_seconds", "mem_shed":
		globalProxyControlState.clear(key)
		if key == "mem_shed" {
			triggerProxyReload()
		}
		return nil
	case "tls_hello":
		return applyControlLiveSideEffect(key, onOffLabel(connect.ResolveTlsClientHelloFingerprint("") == connect.TlsClientHelloFingerprintChrome))
	case "platform_auth":
		// Clearing hands the decision back to URNETWORK_PLATFORM_AUTH, or the
		// default.
		return applyControlLiveSideEffect(key, resolvePlatformAuth(nil))
	case "log_level":
		// Clearing hands the decision back to URNETWORK_LOG_LEVEL.
		return applyControlLiveSideEffect(key, resolveLogLevel(globalControlState))
	case "h3":
		// Clearing the key hands the decision back to URNETWORK_H3 and the
		// direct-only default (h3DefaultModeName), which is what a restart
		// would use, so the live state matches the persisted one.
		return applyControlLiveSideEffect(key, h3DefaultModeName())
	case "gomemlimit":
		// The startup default is whatever limit the memory plan or profile tier
		// installed, not "unlimited": handing the runtime MaxInt64 here lifts the
		// guard the operator never touched until a restart puts it back.
		if limit, ok := liveTuningBaseline.memLimit(); ok {
			debug.SetMemoryLimit(limit)
			tlog("⚙️ [control] gomemlimit cleared: restored the startup limit\n")
			return nil
		}
	case "gogc":
		if percent, ok := liveTuningBaseline.gcPercent(); ok {
			debug.SetGCPercent(percent)
			tlog("⚙️ [control] gogc cleared: restored the startup value %d\n", percent)
			return nil
		}
	case "oom_cap":
		// oomCapMode falls back to the mode this process read at startup
		// whenever the live state has no value, so clearing only the live key
		// left the old mode in force and made the clear a no-op. Drop the
		// fallback here so a clear really returns to the environment and the
		// safe default.
		oomCapPersistedMode.Store("")
		return applyControlLiveSideEffect(key, oomCapModeName(oomCapMode()))
	}
	def, ok := controlLiveDefaults[key]
	if !ok {
		return nil
	}
	return applyControlLiveSideEffect(key, def)
}

// validateControlValue validates a value server-side before persisting, with
// the same grammar the unmodified client enforces so a raw socket client
// cannot persist a value the next start cannot read.
func validateControlValue(key, value string) error {
	valLower := strings.ToLower(value)
	switch key {
	case "pprof":
		if !validPprofValue(value) {
			return fmt.Errorf("pprof: must be on, off or a loopback host:port such as 127.0.0.1:6060 (got %q)", value)
		}
	case "extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53":
		if valLower != "on" && valLower != "off" {
			return fmt.Errorf("%s: must be on or off (got %q)", key, value)
		}
	case "proxy_url_refresh", "proxy_dead_cleanup_interval":
		d, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q (use e.g. 30s, 5m, 1h)", key, value)
		}
		min := 10 * time.Second
		if key == "proxy_dead_cleanup_interval" {
			min = time.Minute
		}
		if d < min {
			return fmt.Errorf("%s: %s is below the minimum %s", key, value, min)
		}
	case "proxy_url_max":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return fmt.Errorf("%s: must be a non-negative integer (got %q)", key, value)
		}
	case "metrics_proxy_series":
		if value != "all" {
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				return fmt.Errorf("%s: must be all or a non-negative integer (got %q)", key, value)
			}
		}
	case "metrics_cache_seconds":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 || n > 3600 {
			return fmt.Errorf("%s: must be 0 to 3600 seconds (got %q)", key, value)
		}
	case "mem_shed":
		if _, ok := parseMemShedMode(value); !ok {
			return fmt.Errorf("%s: must be off, shadow, or on (got %q)", key, value)
		}
	case "proxy_dead_cleanup_scope":
		switch value {
		case "none", "url", "all":
		default:
			return fmt.Errorf("%s: must be none, url, or all (got %q)", key, value)
		}
	case "ip_version":
		switch valLower {
		case "dual", "dualstack", "dual-stack", "ipv4", "v4", "4", "ipv6", "v6", "6", "legacy":
		default:
			return fmt.Errorf("ip-version: must be dual, ipv4, ipv6 or legacy (got %q)", value)
		}
	case "extender", "fast_auth", "proxy_self_heal", "proxy_audit", "smart_dialer", "baseline", "h3_datagram", "h3_datagram_send", "h1_plus", "p2p_forged_source_drop", "dns_backup", "identity_self_heal", "connection_recovery":
		switch valLower {
		case "on", "off":
		default:
			return fmt.Errorf("%s: must be on or off (got %q)", key, value)
		}
	case "connection_region":
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("connection_region: value must not be empty (use off to clear)")
		}
		if _, err := connect.ParseIngressCountryCode(value); err != nil {
			return fmt.Errorf("connection_region: %w", err)
		}
	case "p2p_source_binding":
		switch valLower {
		case "off", "count", "drop":
		default:
			return fmt.Errorf("%s: must be off, count or drop (got %q)", key, value)
		}
	case "tls_hello":
		if _, ok := canonicalTlsHelloValue(value); !ok {
			return tlsHelloValueError
		}
	case "platform_auth":
		if _, ok := canonicalPlatformAuthValue(value); !ok {
			return fmt.Errorf("platform_auth: must be default, on or off (got %q)", value)
		}
	case "log_level":
		if _, ok := parseLogLevel(value); !ok {
			return fmt.Errorf("log_level: must be quiet or normal (got %q)", value)
		}
	case "h3":
		if !validH3ControlValue(value) {
			return fmt.Errorf("h3: must be off, direct, on, a positive proxy count, or all (got %q)", value)
		}
	case "oom_cap":
		switch valLower {
		case "on", "off", "shadow":
		default:
			return fmt.Errorf("oom_cap: must be on, off, or shadow (got %q)", value)
		}
	case "hot_restart":
		switch valLower {
		case "on", "off", "1", "0", "true", "false", "yes", "no":
		default:
			return fmt.Errorf("hot_restart: must be on or off (got %q)", value)
		}
	case "ramlogs":
		switch valLower {
		case "on", "off", "1", "0", "true", "false":
		default:
			return fmt.Errorf("ramlogs: must be on or off (got %q)", value)
		}
	case "profile":
		switch valLower {
		case "auto", "eco", "lowmem", "turbo-v4", "turbo-v8", "v4", "v8":
		default:
			return fmt.Errorf("profile: must be auto, eco, lowmem, turbo-v4, turbo-v8, v4, or v8 (got %q)", value)
		}
	case "gomemlimit":
		if _, err := connect.ParseByteCount(value); err != nil {
			return fmt.Errorf("gomemlimit: invalid byte count %q: %w", value, err)
		}
	case "gogc":
		// The same parse the live apply and the startup replay use, so a
		// value that passes validation cannot mean something else when it is
		// applied: a non-negative percentage, "off" to clear, or "disabled"
		// to turn collection off.
		if _, err := parseGoGCTarget(value); err != nil {
			return fmt.Errorf("gogc: %w", err)
		}
	case "metrics":
		switch valLower {
		case "on", "off":
		default:
			return fmt.Errorf("metrics: must be on or off (got %q)", value)
		}
	case "metrics_listen":
		return validateMetricsListen(value)
	case "node_name":
		if value == "" {
			return fmt.Errorf("node_name: must not be empty")
		}
		for _, c := range value {
			if c < 32 || c > 126 {
				return fmt.Errorf("node_name: must be printable ASCII (got 0x%02x)", c)
			}
		}
	}
	return nil
}

// validH3ControlValue accepts off, direct, on, all and a positive decimal
// proxy count, the same grammar the client enforces.
func validH3ControlValue(value string) bool {
	v := strings.ToLower(strings.TrimSpace(value))
	switch v {
	case "off", "direct", "on", "all":
		return true
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 && strconv.Itoa(n) == v {
		return true
	}
	return false
}

// validateMetricsListen accepts auto, off, or an IP literal with a port; it
// lives in metrics_listen.go (the v33 implementation).

// peerAllowed is the peer admission rule shared by the platform peercred
// files: the provider's own UID, or root.
func peerAllowed(peerUID, providerUID uint32) bool {
	return peerUID == providerUID || peerUID == 0
}

// hotSwapTrigger is set during provider startup to a closure that performs
// the in-process restart. The control socket's "hotswap" command calls it.
// Nil when not set (a command path that did not wire the full startup).
var (
	hotSwapTriggerMu sync.RWMutex
	hotSwapTrigger   func() error
)

// setHotSwapTrigger stores the hot-restart trigger function.
func setHotSwapTrigger(fn func() error) {
	hotSwapTriggerMu.Lock()
	defer hotSwapTriggerMu.Unlock()
	hotSwapTrigger = fn
}

// getHotSwapTrigger returns the current hot-restart trigger (nil if unset).
func getHotSwapTrigger() func() error {
	hotSwapTriggerMu.RLock()
	defer hotSwapTriggerMu.RUnlock()
	return hotSwapTrigger
}

// resolveHotRestartEnabled reports whether the restart machinery is enabled:
// the persisted hot_restart key when set, else URNETWORK_HOT_RESTART (on
// unless it is "0"). This is the v33 default-on semantics. The audit/restart
// callers go through the overridable hotRestartEnabled var
// (proxy_manager_audit_run.go).
func resolveHotRestartEnabled() bool {
	if v, ok := globalControlState.get("hot_restart"); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "off", "0", "false", "no":
			return false
		case "on", "1", "true", "yes":
			return true
		default:
			// Unknown stored value: do not silently flip behavior off a bad
			// write; keep the historical default-on baseline.
			return true
		}
	}
	return os.Getenv("URNETWORK_HOT_RESTART") != "0"
}

func handleControlRequest(state *controlState, req controlRequest) (response controlResponse) {
	IncrControlCmd(req.Cmd)

	// these commands change what a snapshot reports, so the cached one must not
	// answer the next request: an operator who sets a key and asks for status
	// would otherwise see the previous state for up to a second
	switch req.Cmd {
	case "set", "clear", "audit", "reset_lifetime_traffic", "reset_unique_clients":
		defer minerSnapshot.reset()
	}

	switch req.Cmd {
	case "version":
		// Report who is answering alongside the version: this process
		// image's instance and pid, and whether it took over from a
		// HotSwap handoff (and when). Update verification uses these to
		// confirm a triggered handoff landed — including a same-version
		// swap and a same-PID in-place execve — without peer credentials.
		tookOver, takeoverAt := hotSwapTakeover()
		return controlResponse{
			OK:              true,
			BuildVersion:    minerControlVersion(),
			InstanceID:      processInstanceID,
			PID:             os.Getpid(),
			TookOverHotSwap: tookOver,
			TakeoverAt:      takeoverAt,
		}

	case "snapshot":
		snap, err := minerControlSnapshot()
		if err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		return controlResponse{OK: true, Snapshot: snap}

	case "reset_lifetime_traffic":
		if req.Value != "RESET" {
			return controlResponse{OK: false, Error: "confirmation required"}
		}
		if lifetimeStore == nil {
			return controlResponse{OK: false, Error: "lifetime store is not initialized"}
		}
		if err := lifetimeStore.ResetTraffic(); err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		return controlResponse{OK: true}

	case "reset_unique_clients":
		if req.Value != "RESET" {
			return controlResponse{OK: false, Error: "confirmation required"}
		}
		if err := resetUniqueClients(); err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		return controlResponse{OK: true}

	case "traffic":
		traffic, err := minerControlTraffic()
		if err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		return controlResponse{OK: true, Traffic: traffic}

	case "vitals":
		if r := activeVitals.Load(); r != nil {
			fine, coarse := r.history()
			return controlResponse{OK: true, Vitals: fitVitalsHistory(&vitalsHistory{Version: vitalsVersion, Fine: fine, Coarse: coarse})}
		}
		return controlResponse{OK: false, Error: "vitals unavailable"}

	case "internals":
		internals, err := minerControlInternals()
		if err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		return controlResponse{OK: true, Internals: internals}

	case "goroutines":
		goroutines, err := minerControlGoroutines()
		if err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		return controlResponse{OK: true, Goroutines: goroutines}

	case "get":
		if req.Key == "" {
			return controlResponse{OK: false, Error: "key is required"}
		}
		if !controlKeys[req.Key] {
			return controlResponse{OK: false, Error: fmt.Sprintf("unknown control key %q", req.Key)}
		}
		if req.Key == connectionRegionKey {
			// a retiring process no longer owns the settings
			state.beginMutation()
			defer state.endMutation()
			if state.handoff {
				return controlResponse{OK: false, Error: "takeover in progress"}
			}
		}
		value, found := state.get(req.Key)
		return controlResponse{OK: true, Value: value, Found: found}

	case "set":
		if req.Key == "" {
			return controlResponse{OK: false, Error: "key is required"}
		}
		// Before the drain, as get and clear do: the drain can rewrite the
		// queue for this key, and an unknown key is refused later by the state.
		if !controlKeys[req.Key] {
			return controlResponse{OK: false, Error: fmt.Sprintf("unknown control key %q", req.Key)}
		}
		if err := validateControlValue(req.Key, req.Value); err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		if req.Key == "tls_hello" {
			req.Value, _ = canonicalTlsHelloValue(req.Value)
		}
		if req.Key == "platform_auth" {
			req.Value, _ = canonicalPlatformAuthValue(req.Value)
		}
		// Canonicalize profile aliases: v4/v8 pass validation but must be
		// stored as turbo-v4/turbo-v8 so startup code understands them.
		if req.Key == "profile" {
			switch strings.ToLower(req.Value) {
			case "v4":
				req.Value = "turbo-v4"
			case "v8":
				req.Value = "turbo-v8"
			}
		}
		// Apply, try to persist, roll back the in-memory change if persisting
		// fails - keeping memory and disk from disagreeing about what is
		// "set". txMu makes the whole get-old/set/persist/rollback unit atomic.
		// beginMutation keeps this out of a listen-time merge, which would
		// otherwise overwrite this acknowledged write with an older queued op.
		state.beginMutation()
		defer state.endMutation()
		if state.handoff {
			return controlResponse{OK: false, Error: "takeover in progress, retry on the new provider"}
		}
		// Drain the queued backlog under the queue lock before this write, and
		// keep the lock through the persist: a queued value is then always
		// older than the value this command acknowledges. The drain's live
		// effects run in plan order, outside txMu, and before this command's
		// own, so a drained value can never take effect over the newer one.
		drain, err := state.beginQueueDrain(map[string]bool{req.Key: true})
		if err != nil {
			tlog("❌ [control] set %s=%s refused: %s\n", req.Key, req.Value, err)
			drain.refuse()
			return controlResponse{OK: false, Error: err.Error()}
		}
		defer drain.finish()
		drainedRestart := applyMergedControlOverrideEffectsDeferringRestart(drain.Effects)
		state.txMu.Lock()
		supersededBefore := state.supersededSnapshot()
		drain.supersede(state, req.Key)
		restartCarrier := false
		persistFailed := false
		defer func() {
			state.txMu.Unlock()
			// The drained restart waited for the queue lock to go: the lock is
			// held only for the queue check and the commit.
			drain.finish()
			if drainedRestart && !restartCarrier {
				// Own restart, when there is one, also covers the drained
				// ops: it reads the final state.
				if err := restartExtenderRoleCarriers(); err != nil {
					tlog("⚠️ [control] carrier live apply failed: %s\n", err)
				}
			}
			if restartCarrier {
				var err error
				if persistFailed {
					err = globalExtenderToggle.restartCarriersIfChanged()
				} else {
					err = globalExtenderToggle.RestartCarriers()
				}
				if err != nil {
					tlog("⚠️ [control] carrier live apply failed: %s\n", err)
					if !persistFailed {
						response = controlResponse{OK: false, Error: "persisted, but failed to apply carrier settings live: " + err.Error()}
					} else {
						response.Error += "; failed to restore carrier settings live: " + err.Error()
					}
				}
			}
		}()
		oldValue, _, hadOld := state.getWithMeta(req.Key)
		candidate, err := state.snapshotV2WithSet(req.Key, req.Value, SourceSocket)
		if err != nil {
			tlog("❌ [control] set %s=%s rejected: %s\n", req.Key, req.Value, err)
			return controlResponse{OK: false, Error: err.Error()}
		}
		if isExtenderCarrierKey(req.Key) {
			restartCarrier = carrierChangeOnSet(req.Key, req.Value, oldValue, hadOld)
		}
		if err := persistControlStateEnvelopeFn(candidate); err != nil {
			persistFailed = true
			// The supersession records must not outlive a value nobody wrote:
			// a later persist would drop the queued op with no replacement.
			// The fresh queue rewrite is undone for the same reason: the
			// queued value it removed is still the operator's newest.
			state.restoreSuperseded(supersededBefore)
			restoreErr := drain.restoreFreshQueue()
			tlog("❌ [control] set %s=%s failed to persist, rolled back: %s\n", req.Key, req.Value, err)
			return controlResponse{OK: false, Error: "set applied in memory but failed to persist: " + err.Error() + restoreFailureNote(restoreErr)}
		}
		if err := state.set(req.Key, req.Value); err != nil {
			tlog("❌ [control] set %s=%s rejected: %s\n", req.Key, req.Value, err)
			return controlResponse{OK: false, Error: err.Error()}
		}
		// The write is durable, so the queue lock has done its job. Release it
		// before the live apply and the carrier restart: a role restart binds
		// tcp and udp and can take seconds, and a second mutation would
		// otherwise wait on the queue lock for that whole time. The ordering
		// the lock protects, that this value is newer than every queued one,
		// is already on disk. The live apply below stays inside txMu, so the
		// drained effects and this one still apply in plan order.
		drain.finish()
		if err := applyControlLiveSideEffect(req.Key, req.Value); err != nil {
			tlog("⚠️ [control] set %s=%s (was %s) persisted but live apply failed, takes effect on restart: %s\n",
				req.Key, req.Value, formerValue(oldValue, hadOld), err)
			return controlResponse{OK: false, Error: "persisted, but failed to apply live: " + err.Error()}
		}
		tlog("⚙️ [control] set %s=%s (was %s)\n", req.Key, req.Value, formerValue(oldValue, hadOld))
		recordControlAudit(CommandAudit{
			Timestamp: time.Now(),
			Cmd:       req.Cmd,
			Key:       req.Key,
			Value:     req.Value,
			OK:        true,
		})
		return controlResponse{OK: true, NeedsRestart: controlNeedsRestart(req.Key), Effect: controlKeyEffect(req.Key)}

	case "clear":
		if req.Key == "" {
			return controlResponse{OK: false, Error: "key is required"}
		}
		if !controlKeys[req.Key] {
			return controlResponse{OK: false, Error: fmt.Sprintf("unknown control key %q", req.Key)}
		}
		state.beginMutation()
		defer state.endMutation()
		if state.handoff {
			return controlResponse{OK: false, Error: "takeover in progress, retry on the new provider"}
		}
		// Same drain as "set": the queued backlog lands under this lock before
		// the clear, so a queued value cannot be replayed over it on the next
		// start.
		drain, err := state.beginQueueDrain(map[string]bool{req.Key: true})
		if err != nil {
			tlog("❌ [control] clear %s refused: %s\n", req.Key, err)
			drain.refuse()
			return controlResponse{OK: false, Error: err.Error()}
		}
		defer drain.finish()
		drainedRestart := applyMergedControlOverrideEffectsDeferringRestart(drain.Effects)
		state.txMu.Lock()
		supersededBefore := state.supersededSnapshot()
		drain.supersede(state, req.Key)
		restartCarrier := false
		persistFailed := false
		defer func() {
			state.txMu.Unlock()
			// The drained restart waited for the queue lock to go: the lock is
			// held only for the queue check and the commit.
			drain.finish()
			if drainedRestart && !restartCarrier {
				// Own restart, when there is one, also covers the drained
				// ops: it reads the final state.
				if err := restartExtenderRoleCarriers(); err != nil {
					tlog("⚠️ [control] carrier live apply failed: %s\n", err)
				}
			}
			if restartCarrier {
				var err error
				if persistFailed {
					err = globalExtenderToggle.restartCarriersIfChanged()
				} else {
					err = globalExtenderToggle.RestartCarriers()
				}
				if err != nil {
					tlog("⚠️ [control] carrier live apply failed: %s\n", err)
					if !persistFailed {
						response = controlResponse{OK: false, Error: "persisted, but failed to apply carrier settings live: " + err.Error()}
					} else {
						response.Error += "; failed to restore carrier settings live: " + err.Error()
					}
				}
			}
		}()
		oldValue, oldMeta, hadOld := state.getWithMeta(req.Key)
		if err := state.clear(req.Key); err != nil {
			tlog("❌ [control] clear %s rejected: %s\n", req.Key, err)
			return controlResponse{OK: false, Error: err.Error()}
		}
		if isExtenderCarrierKey(req.Key) {
			restartCarrier = carrierChangeOnClear(req.Key, oldValue, hadOld)
		}
		if err := state.persist(); err != nil {
			persistFailed = true
			state.restoreSuperseded(supersededBefore)
			restoreErr := drain.restoreFreshQueue()
			if hadOld {
				state.mu.Lock()
				state.values[req.Key] = oldValue
				state.meta[req.Key] = oldMeta
				state.mu.Unlock()
			}
			tlog("❌ [control] clear %s failed to persist, rolled back: %s\n", req.Key, err)
			return controlResponse{OK: false, Error: "clear applied in memory but failed to persist: " + err.Error() + restoreFailureNote(restoreErr)}
		}
		// Same as "set": the write is durable, so release the queue lock
		// before the live default apply or the carrier restart can hold it for
		// seconds. The live apply stays inside txMu.
		drain.finish()
		liveCleared := controlLiveEffectKeys[req.Key]
		if liveCleared {
			if err := applyControlLiveDefault(req.Key); err != nil {
				tlog("⚠️ [control] clear %s persisted but live default apply failed: %s\n", req.Key, err)
				return controlResponse{OK: false, NeedsRestart: true, Error: "cleared, but failed to reapply live default: " + err.Error()}
			}
		}
		tlog("⚙️ [control] cleared %s (was %s)\n", req.Key, formerValue(oldValue, hadOld))
		recordControlAudit(CommandAudit{
			Timestamp: time.Now(),
			Cmd:       req.Cmd,
			Key:       req.Key,
			Value:     oldValue,
			OK:        true,
		})
		return controlResponse{OK: true, NeedsRestart: controlNeedsRestart(req.Key), Effect: controlKeyEffect(req.Key)}

	case "status":
		raw := state.statusSnapshot()
		settings := make(map[string]settingInfo, len(raw))
		for k, v := range raw {
			si := settingInfo{Value: v.Value, Source: string(v.Meta.Source)}
			if !v.Meta.SetAt.IsZero() {
				setAt := v.Meta.SetAt
				si.SetAt = &setAt
			}
			settings[k] = si
		}
		snap, _ := minerControlAuditStatus()
		// Status only: an unreadable measurement is reported as the zero
		// value here and nowhere written back.
		hostCap, _ := readHostCapability()
		return controlResponse{OK: true, IdentityRecovery: identityRecoveryStatus(), Settings: settings, StartupValues: startupValues(), MetricsAddrs: metricsServedAddrs(), ProxyAudit: snap, Audit: snap, HostCapability: &hostCap, Extender: providerExtenderControlForState(state)}

	case "cpu_window":
		reply := cpuWindowRead()
		return controlResponse{OK: true, CPUWindow: &reply}

	case "extender":
		return controlResponse{OK: true, Extender: providerExtenderControlForState(state)}

	case "audit":
		switch req.Action {
		case "status", "":
			snap, err := minerControlAuditStatus()
			if err != nil {
				return controlResponse{OK: false, Error: err.Error()}
			}
			return controlResponse{OK: true, ProxyAudit: snap, Audit: snap}
		case "on", "off":
			val := "off"
			if req.Action == "on" {
				val = "on"
			}
			// Same persist-then-commit transaction as "set": apply, persist,
			// roll back memory on failure so disk and memory never disagree
			// about whether audit is on, and the same hold against a
			// listen-time merge.
			state.beginMutation()
			defer state.endMutation()
			if state.handoff {
				return controlResponse{OK: false, Error: "takeover in progress, retry on the new provider"}
			}
			// Same drain as "set": the audit switch is a mutation, and a queued
			// value it does not drain would be replayed over it on the next
			// start.
			drain, err := state.beginQueueDrain(map[string]bool{"proxy_audit": true})
			if err != nil {
				tlog("❌ [control] audit %s refused: %s\n", req.Action, err)
				drain.refuse()
				return controlResponse{OK: false, Error: err.Error()}
			}
			defer drain.finish()
			drainedRestart := applyMergedControlOverrideEffectsDeferringRestart(drain.Effects)
			// Runs after txMu and the queue lock are released (defers are LIFO).
			defer func() {
				drain.finish()
				if drainedRestart {
					if err := restartExtenderRoleCarriers(); err != nil {
						tlog("⚠️ [control] carrier live apply failed: %s\n", err)
					}
				}
			}()
			state.txMu.Lock()
			defer state.txMu.Unlock()
			supersededBefore := state.supersededSnapshot()
			drain.supersede(state, "proxy_audit")
			oldValue, oldMeta, hadOld := state.getWithMeta("proxy_audit")
			if err := state.set("proxy_audit", val); err != nil {
				tlog("❌ [control] audit %s rejected: %s\n", req.Action, err)
				return controlResponse{OK: false, Error: err.Error()}
			}
			if err := state.persist(); err != nil {
				state.restoreSuperseded(supersededBefore)
				restoreErr := drain.restoreFreshQueue()
				state.mu.Lock()
				if hadOld {
					state.values["proxy_audit"] = oldValue
					state.meta["proxy_audit"] = oldMeta
				} else {
					delete(state.values, "proxy_audit")
					delete(state.meta, "proxy_audit")
				}
				state.mu.Unlock()
				tlog("❌ [control] audit %s failed to persist, rolled back: %s\n", req.Action, err)
				return controlResponse{OK: false, Error: "audit applied in memory but failed to persist: " + err.Error() + restoreFailureNote(restoreErr)}
			}
			// The switch is durable, so the queue lock can go before the live
			// apply starts or stops the auditor. The live apply stays inside
			// txMu.
			drain.finish()
			// The audit engine resolves the switch from the in-process
			// manager map and the live override on every tick, so the value
			// must reach both here: writing provider_state.json alone would
			// only take effect on the next start.
			if err := applyControlLiveSideEffect("proxy_audit", val); err != nil {
				tlog("⚠️ [control] audit %s persisted but live apply failed: %s\n", req.Action, err)
				return controlResponse{OK: false, Error: "persisted, but failed to apply live: " + err.Error()}
			}
			// The v33 confirmation line, naming the value the setting had
			// before this change.
			tlog("✓ [proxy][audit] proxy audit %s via control socket (was %s)\n", req.Action, formerValue(oldValue, hadOld))
			recordControlAudit(CommandAudit{
				Timestamp: time.Now(),
				Cmd:       "audit",
				Key:       "proxy_audit",
				Value:     val,
				OK:        true,
			})
			return controlResponse{OK: true, Value: val}
		case "release":
			a := currentProxyAuditor.Load()
			if a == nil {
				return controlResponse{OK: false, Error: "proxy auditor not active"}
			}
			// Serialize with the ticker: release mutates the same park and
			// backoff state a running tick is reading and rewriting.
			a.mu.Lock()
			if req.Address == "" {
				a.mu.Unlock()
				return controlResponse{OK: false, Error: "proxy audit release requires an address or --all"}
			}
			if req.Address == "--all" {
				released := a.st.releaseAll()
				for _, addr := range released {
					a.releaseBackoff(addr)
				}
				// Drop the holds and re-apply the desired set, or the proxies
				// this just released would stay out of the pool.
				a.unpark(released)
				a.publish(a.env.now(), a.env.act(), proxyAuditResult{})
				a.mu.Unlock()
				tlog("[proxy][audit] released all %d parked proxies via control socket\n", len(released))
				return controlResponse{OK: true, Value: fmt.Sprintf("released %d proxies", len(released))}
			}
			known := a.st.parkedAddrs()
			if globalProxyFailureHistory != nil {
				known = append(known, globalProxyFailureHistory.Keys()...)
			}
			keys := resolveAuditReleaseKeys(req.Address, known)
			wasParked := false
			for _, key := range keys {
				if a.st.isParked(key) {
					wasParked = true
					a.st.release(key)
				}
				a.releaseBackoff(key)
				if globalProxyFailureHistory != nil {
					globalProxyFailureHistory.Reset(key)
				}
			}
			// Same as --all: the holds go with the parks, and the desired set is
			// re-applied so a released proxy can actually run again.
			a.unpark(keys)
			a.publish(a.env.now(), a.env.act(), proxyAuditResult{})
			a.mu.Unlock()
			// Name what was released by address (never the raw identity key,
			// whose \x1f separator must not reach a log line); several
			// accounts at one gateway are reported as a count.
			label := proxyKeyDisplay(keys[0])
			if len(keys) > 1 {
				label = fmt.Sprintf("%s (%d accounts)", redactedProxyAddress(req.Address), len(keys))
			}
			if wasParked {
				tlog("[proxy][audit] released parked proxy %s via control socket\n", label)
				return controlResponse{OK: true, Value: fmt.Sprintf("released proxy %s", label)}
			}
			tlog("[proxy][audit] cleared backoff for proxy %s via control socket (was not parked)\n", label)
			return controlResponse{OK: true, Value: fmt.Sprintf("cleared backoff for proxy %s", label)}
		default:
			return controlResponse{OK: false, Error: fmt.Sprintf("unknown audit action %q (status|on|off|release)", req.Action)}
		}

	case "history":
		if globalAuditRing == nil {
			return controlResponse{OK: false, Error: "audit ring not initialized"}
		}
		limit := req.Limit
		if limit <= 0 {
			limit = 50
		}
		if limit > 100 {
			limit = 100
		}
		entries, nextCursor := globalAuditRing.Entries(limit, req.Cursor)
		return controlResponse{OK: true, Entries: entries, NextCursor: nextCursor}

	case "mark":
		// An operator annotation on the baseline timeline. It goes through the
		// socket so the provider stays the only writer: a second writer would
		// be a second process appending to the same file during a hot swap,
		// which is the case the append's inter-process lock exists for.
		label := strings.TrimSpace(req.Value)
		if label == "" {
			// An unlabelled mark is a line a reader cannot act on and compare
			// cannot use as a boundary, so it is refused rather than written.
			return controlResponse{OK: false, Error: "mark: a label is required"}
		}
		ts, err := baselineMark(label)
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("mark: %v", err)}
		}
		// Report the timestamp actually recorded, so the operator can
		// correlate it with their own notes rather than guessing when the
		// mark landed.
		return controlResponse{OK: true, Value: ts.UTC().Format(time.RFC3339)}

	case "ledger":
		value, err := minerLedgerTail(minerLedgerLimit(req.Limit))
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("ledger: %v", err)}
		}
		return controlResponse{OK: true, Value: value}

	case "trim_preview":
		n, err := strconv.Atoi(strings.TrimSpace(req.Value))
		if err != nil || n <= 0 {
			return controlResponse{OK: false, Error: fmt.Sprintf("trim_preview: invalid count %q (want a positive number)", req.Value)}
		}
		text, err := minerControlTrimPreview(n)
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("trim_preview: %v", err)}
		}
		return controlResponse{OK: true, Value: text}

	case "diag":
		// Writes a profile bundle to <state dir>/diag/ from inside this process.
		// No listener is opened; this socket is the only way in. The reply is
		// held until the capture ends (about 40 seconds), bounded by
		// diagTotalDeadline.
		dir, err := providerStateDir()
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("diag: cannot find the state directory: %v", err)}
		}
		res, err := diagRunner(dir, req.Profile)
		if err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		b, err := json.Marshal(res)
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("diag: %v", err)}
		}
		return controlResponse{OK: true, Value: string(b)}

	case "proxy_scan":
		started, reason := startProxyScanFromControl(state)
		entry := CommandAudit{
			Timestamp: time.Now(),
			Cmd:       "proxy_scan",
			Source:    "control-socket",
			OK:        started,
		}
		if started {
			entry.Value = reason
		} else {
			entry.Error = reason
		}
		recordControlAudit(entry)
		if !started {
			return controlResponse{OK: false, Error: reason}
		}
		return controlResponse{OK: true, Value: reason}

	case "extender_secrets_reload":
		if err := reloadExtenderSecretsFromDisk(); err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		return controlResponse{OK: true}

	case "extender_private_reload":
		if err := reloadPrivateExtendersFromDisk(); err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		return controlResponse{OK: true}

	case "shutdown":
		// Record the operator's remote stop in the audit ring.
		recordControlAudit(CommandAudit{
			Timestamp: time.Now(),
			Cmd:       "shutdown",
			Source:    "control-socket",
			OK:        true,
		})
		// Trigger the same graceful shutdown path as SIGTERM: cancel the run
		// context so all goroutines drain and the deferred cleanup runs.
		if state.shutdownFn == nil {
			return controlResponse{OK: false, Error: "shutdown not available (no shutdown function configured)"}
		}
		tlog("🛑 [control] shutdown requested via control socket\n")
		// The cancel runs asynchronously so the client gets its ACK first.
		goSafe("control-socket-shutdown", func() {
			time.Sleep(50 * time.Millisecond)
			state.shutdownFn()
			// Once the lifetime context is canceled, drain a scan started
			// over this socket so its state writes land before exit.
			if lifetime := state.lifetimeContext(); lifetime != nil && lifetime.Err() != nil {
				globalProxyScanRunner.stopAndWait()
			}
		})
		return controlResponse{OK: true, Value: "shutting down"}

	case "hotswap":
		if !resolveHotRestartEnabled() {
			return controlResponse{OK: false, Error: "hot restart is disabled (set hot_restart on or URNETWORK_HOT_RESTART=1 to enable)"}
		}
		hotSwap := getHotSwapTrigger()
		if hotSwap == nil {
			return controlResponse{OK: false, Error: "hotswap trigger not available"}
		}
		// The handoff is the same guarded entry point the SIGUSR2 listener
		// runs (hotSwapHandoff): it owns its own panic handling and exits the
		// process non-zero if it panics, so wrapping it in the barrier would
		// only swallow the panic the guard exists to escalate.
		go func() {
			if err := hotSwap(); err != nil {
				tlog("[hotswap] background handoff failed: %v\n", err)
			}
		}()
		return controlResponse{OK: true, Value: "hotswap triggered"}

	case "proxy_cells":
		return getProxyCellStore().gridReply(time.Now())

	case "proxy_cell_detail":
		detail := getProxyCellStore().Detail(time.Now())
		return controlResponse{OK: true, ProxyCellDetail: detail}

	default:
		return controlResponse{OK: false, Error: fmt.Sprintf("unknown command %q", req.Cmd)}
	}
}

// diagRunner is the capture the "diag" command runs; a variable so a test can
// stand in a slow one without waiting out a real 30 second CPU window. The
// bool is the deep capture ask (Profile on the control request).
var diagRunner = handleDiagRequestMode

// applyControlLiveSideEffect runs the immediate, no-restart-needed part of a
// socket set. Keys with no miner consumer are logged explicitly and left for
// the restart path. A var rather than a func so the listen-time queue apply can
// be proven to run exactly what a socket set runs, with the value it stored.
var applyControlLiveSideEffect = func(key, value string) error {
	switch key {
	case "p2p_source_binding":
		// Read by connect on the next frame, so the mode is live with no
		// relaunch: count delivers a mismatched frame and counts it, drop
		// discards it before decode, off does neither.
		previous := connect.P2PSourceBinding()
		if err := connect.SetP2PSourceBinding(value); err != nil {
			return err
		}
		tlog("⚙️ [control] applied p2p_source_binding=%s (was %s)\n", connect.P2PSourceBinding(), previous)
	case "p2p_forged_source_drop":
		// The other half of the source policy, and independent of the binding
		// mode: off only stops the platform/self drops.
		previous := connect.P2PForgedSourceDropEnabled()
		connect.SetP2PForgedSourceDrop(strings.EqualFold(value, "on"))
		tlog("⚙️ [control] applied p2p_forged_source_drop=%s (was %s)\n", onOffLabel(connect.P2PForgedSourceDropEnabled()), onOffLabel(previous))
	case "gomemlimit":
		limit, err := connect.ParseByteCount(value)
		if err != nil {
			return fmt.Errorf("gomemlimit: %w", err)
		}
		// Zero is not "unlimited" to the Go runtime, it is a zero-byte soft
		// limit: every allocation then reads as over budget and the runtime
		// GCs continuously. math.MaxInt64 is the value that means unlimited.
		if limit <= 0 {
			limit = math.MaxInt64
		}
		liveTuningBaseline.rememberMemLimit(debug.SetMemoryLimit(limit))
		// The v33 controlApplyLog applied-lines (provider/control_socket.go),
		// so the journal records what the runtime now holds.
		if limit == math.MaxInt64 {
			tlog("⚙️ [control] applied gomemlimit=unlimited (no soft memory limit)\n")
		} else {
			tlog("⚙️ [control] applied gomemlimit=%s\n", value)
		}
	case "gogc":
		// parseGoGCTarget is the same parse validation and the startup replay
		// use, so the value means one thing in all three places. Only
		// "disabled" turns collection off; "off" is the clear value for every
		// tuning key, so a set carrying it restores the runtime default.
		target, err := parseGoGCTarget(value)
		if err != nil {
			return fmt.Errorf("gogc: %w", err)
		}
		percent := target.Percent
		if target.Clear {
			percent = liveTuningBaseline.gcPercentOr(percent)
		}
		liveTuningBaseline.rememberGCPercent(debug.SetGCPercent(percent))
		switch {
		case target.Percent < 0:
			tlog("⚙️ [control] applied gogc=disabled (garbage collection off; heap grows unbounded)\n")
		case target.Clear:
			tlog("⚙️ [control] applied gogc=%d (off restores the startup value)\n", percent)
		}
	case "extender":
		globalExtenderToggle.reconcile(strings.EqualFold(value, "on"))
	case "log_level":
		return applyLogLevel(value)
	case "extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53":
		return nil
	case "identity_self_heal":
		// Parked slots read the key on their next check.
		return nil
	case "baseline":
		// Sampling is a goroutine that checks the flag each tick, so turning it
		// off takes effect on the next tick and needs no restart and no signal.
		// The file is deliberately left alone: it is the only copy of this
		// box's pre-upgrade behaviour.
		enabled := strings.EqualFold(value, "on")
		was := "off"
		if baselineIsEnabled() {
			was = "on"
		}
		baselineEnabled.Store(enabled)
		tlog("⚙️ [control] applied baseline=%s (was %s); the existing %s kept\n", value, was, baselineFileName)
	case "tls_hello":
		canonical, ok := canonicalTlsHelloValue(value)
		if !ok {
			return tlsHelloValueError
		}
		previous := connect.SetTlsClientHelloChrome(canonical == "on")
		tlog("⚙️ [control] applied tls_hello=%s (was %s), new TLS connections change and open connections keep their hello\n", canonical, onOffLabel(previous))
	case "platform_auth":
		// read at each dial, so open connections keep going until they dial
		// again; on also makes those that did not pass the check dial again
		canonical, ok := canonicalPlatformAuthValue(value)
		if !ok {
			canonical = resolvePlatformAuth(nil)
		}
		if check := globalPlatformAuth.Load(); check != nil {
			check.setValue(canonical)
			consequence := "new connections; open ones keep going until they reconnect"
			if canonical == platformAuthOn {
				consequence = "connections that did not pass the check are closed and dialed again, and refused while they fail it; claim daemons read the setting at start, so restart claim daemons"
			}
			tlog("⚙️ [control] applied platform_auth=%s (%s)\n", canonical, consequence)
		}
	case "dns_backup":
		// The switch is process state in the pinned connect and is read on
		// every lookup, so a set or clear applies at once with no restart.
		enabled := dnsBackupEnabledValue(value)
		previous := connect.SetDohBackupEnabled(enabled)
		tlog("⚙️ [control] applied dns_backup=%s (was %s)\n", onOffLabel(enabled), onOffLabel(previous))
	case "connection_region":
		applyConnectionRegion(value)
	case "connection_recovery":
		applyConnectionRecovery(value)
	case "h3":
		// The mode (see h3Mode) is read when an identity builds its transport.
		// A change relaunches the identities whose policy moved: the direct
		// identity when its own policy changed, and the proxies whose
		// eligibility changed (a few at a time, see relaunchH3ProxiesNow).
		setting, err := parseH3Mode(value)
		if err != nil {
			return err
		}
		previous, relaunch := applyH3Mode(setting)
		tlog("[control] applied h3=%s (was %s)\n", setting, previous)
		if relaunch {
			goSafe("control-socket-h3-relaunch", restartDirectIdentity)
		}
		if previous != setting {
			relaunchH3ProxiesNow(setting)
		}
	case "h1_plus":
		enabled := strings.EqualFold(value, "on")
		connect.SetH1PlusDisabled(!enabled)
		tlog("⚙️ [control] applied h1_plus=%s (upstream default on; takes effect on the next connect)\n", onOffLabel(enabled))
	case "smart_dialer":
		// Both halves are live, and both are needed for the set to mean
		// anything: the preference decides whether selection consults the
		// measurements, and the scheduler (smart_dialer_scheduler.go) is what
		// produces them. Flipping the preference without the scheduler left a
		// running miner ranking transports it would never measure, which is
		// exactly why this key used to be restart-required; the scheduler is
		// started and joined here instead, so no restart is involved.
		enabled := strings.EqualFold(value, "on")
		previous := connect.SetSmartDialer(enabled)
		if enabled {
			started := startSmartDialerScheduler()
			state := "already running"
			if started {
				state = "started"
			}
			tlog("⚙️ [control] applied smart_dialer=on (was %s): probing %d egress paths over %d identities (scheduler %s)\n",
				onOffLabel(previous), globalSmartDialerScheduler.paths(), globalSmartDialerScheduler.identities(), state)
		} else {
			stopSmartDialerScheduler()
			tlog("⚙️ [control] applied smart_dialer=off (was %s): probes cancelled and the scheduler joined; %d egress paths parked\n",
				onOffLabel(previous), globalSmartDialerScheduler.paths())
		}
	case "metrics":
		return applyMetricsLive(value)
	case "metrics_listen":
		return applyMetricsListenLive()
	case "proxy_url_max", "proxy_url_refresh", "proxy_dead_cleanup_scope", "proxy_dead_cleanup_interval", "proxy_self_heal", "metrics_proxy_series", "metrics_cache_seconds", "mem_shed":
		// The running URL fetcher/reaper/cleanup loops re-read these on every
		// cycle through the P1 resolvers, which check this in-process map
		// first and the legacy override file second.
		globalProxyControlState.set(key, value)
		tlog("[control] applied %s=%s to the running proxy manager\n", key, value)
		if key == "mem_shed" {
			triggerProxyReload()
		}
	case "pprof":
		return applyPprofMode(value)
	case "proxy_audit":
		return applyProxyAuditControlLive(value)
	case "oom_cap":
		// Read on every desired()/trim path by effectiveTrimCapSource, so this
		// is live; log an acknowledgement so the operator sees the command was
		// received. The value just persisted may not be what actually governs:
		// the mode combines the URNETWORK_OOM_CAP env var with the persisted
		// control value ("off" from either source wins, then "on" from either
		// source beats "shadow"; see oomCapMode), so a control-socket "shadow"
		// on a box with the env var set to "on" can silently keep enforcing.
		// Log the EFFECTIVE mode, and call out the mismatch when the requested
		// value did not actually take.
		requested := strings.ToLower(value)
		// Use the value this op landed under, not the live state: a queue is
		// merged whole before its effects run, so the state already holds the
		// last op and an earlier off would read the later on as its own mode.
		effectiveMode := oomCapModeWithValue(value)
		effective := oomCapModeName(effectiveMode)
		if effective == requested {
			importantLogf("✓ [oomcap] mode set to %s via control socket (the automatic cap applies on the next desired-set read)\n", requested)
		} else {
			importantLogf("✓ [oomcap] mode set to %s via control socket, but URNETWORK_OOM_CAP env overrides it: effective mode is %s (the automatic cap applies on the next desired-set read)\n", requested, effective)
		}
		// Say what the new mode MEANS for this pool, not just that the value
		// landed. A mode switch that silently starts shedding a third of the
		// pool reads as a mystery a day later; this names the cap in force and
		// how many running proxies it would drop right now, so the operator can
		// see the consequence before it happens.
		if effective == oomCapModeName(oomCapOff) {
			// "off" has to forget the standing cap, not just stop enforcing it,
			// or the next "on" resumes a cap set days ago (see oomCapResetOnOff).
			for _, line := range oomCapResetOnOff(time.Now()) {
				importantLogf("%s\n", line)
			}
		} else if effectiveMode == oomCapOn {
			if cap, source, err := effectiveTrimCapSourceFor(effectiveMode); err == nil && source == trimCapOOM {
				running := oomCapRunning()
				shed := max(0, running-cap)
				importantLogf("[oomcap] mode on: automatic cap %d (%s) would shed about %d of %d running proxies on the next desired-set read if this mode is still in force\n",
					cap, source, shed, running)
			} else if autoCap, autoSource := automaticTrimCapSourceFor(effectiveMode); autoCap > 0 {
				// An operator cap tighter than the automatic one masks it in
				// the effective source, but the automatic cap still stands;
				// claiming none is standing here would be false.
				importantLogf("[oomcap] mode on: automatic cap %d (%s) is standing, but the operator trim cap is the effective limit\n", autoCap, autoSource)
			} else {
				importantLogf("[oomcap] mode on: no automatic cap is standing, so the pool is not trimmed by it until an OOM kill sets one\n")
			}
		}
		// The kill switch must act NOW: with no poke, a quiescent node could
		// keep enforcing a stale cap until some other event triggered a reload
		// (hours later). The cap itself is re-read on every desired()/trim
		// path, so this only has to wake anything already reading it.
		triggerProxyReload()
		return nil
	case "hot_restart":
		tlog("[control] hot_restart=%s (restart machinery %s)\n", value, onOffLabel(resolveHotRestartEnabled()))
	case "fast_auth":
		// The shared sign-in rate limiter (proxy_manager_auth_limiter.go)
		// re-reads the control state on every Wait, so there is nothing to
		// apply here — say what the operator just bought, and note the
		// legacy marker file it now overrides.
		effect := "waits on"
		if strings.EqualFold(value, "on") {
			effect = "bypasses"
		}
		tlog("[control] fast_auth=%s: sign-in attempts %s the shared rate limiter (the legacy fast_auth marker file no longer decides)\n",
			value, effect)
	default:
		switch {
		case controlNoEffectKeys[key]:
			// Accepted and persisted for 3.23-fix tooling compatibility, but
			// nothing in this build reads it. Say that plainly: neither the
			// set nor a restart can change anything, so do not offer one.
			// This arm is the ONLY place a no-effect key is answered, so it
			// must stay reachable for every key in controlNoEffectKeys. A
			// second case for h3_datagram* above would intercept those keys
			// and leave this branch unreachable for them, so they keep their
			// specific wording through controlNoEffectDetail instead.
			if detail := controlNoEffectDetail(key); detail != "" {
				importantLogf("[control] %s=%s accepted; %s, and no restart changes that\n", key, value, detail)
				return nil
			}
			importantLogf("[control] %s=%s persisted for 3.23-fix compatibility, but this build has no consumer for it, so nothing changed and a restart will not change that\n", key, value)
			return nil
		case controlRestartEffectKeys[key]:
			// Consumed at startup only (seedEnvFromControlState), so the
			// honest answer is "next start", not "live" and not "inert".
			importantLogf("[control] %s=%s persisted; this setting is read at startup, so it takes effect on the next restart\n", key, value)
			return nil
		}
	}
	return nil
}

// applyProxyAuditControlLive pushes a proxy_audit on/off to the running audit
// engine. v33's applyLiveSideEffect("proxy_audit") sets the in-memory override
// and pokes the ticker; the miner's engine resolves the switch through
// resolveProxyAuditEnabled (proxy_manager_audit_run.go), which reads the
// in-process manager map BEFORE the override file and the startup default, so
// the value must land in both places. Writing provider_state.json alone is
// what made `set proxy_audit`/`audit on|off` inert until a restart.
func applyProxyAuditControlLive(value string) error {
	enabled := strings.EqualFold(value, "on")
	globalProxyControlState.set("proxy_audit", value)
	setProxyAuditOverride(enabled)
	// One immediate tick so the switch is honoured now rather than at the next
	// five-minute pass; the gate drops redundant spawns.
	if a := currentProxyAuditor.Load(); a != nil {
		spawnRunOnce(a)
	}
	tlog("[proxy][audit] proxy audit %s via control socket\n", onOffLabel(enabled))
	return nil
}

// onOffLabel renders a boolean as the on/off labels the client uses.
func onOffLabel(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

// --- the miner's own client side ---

// errNoProviderControlSocket distinguishes "provider is not running" from an
// actual protocol or application error.
var errNoProviderControlSocket = errors.New("no provider listening on control socket")

// dialControlSocket sends one request to the provider's control socket and
// reads one response. It is the miner's port of v33's dialControlSocket, used
// by `proxy trim --preview` so the preview is computed by the running
// provider, the only process that knows its running set.
func dialControlSocket(req controlRequest) (controlResponse, error) {
	timeout := 5 * time.Second
	if req.Cmd == "diag" {
		timeout = 95 * time.Second
	}
	return dialControlSocketTimeout(req, timeout)
}

// dialControlSocketTimeout sends one request with a configurable deadline.
func dialControlSocketTimeout(req controlRequest, timeout time.Duration) (controlResponse, error) {
	path, err := controlSocketPath()
	if err != nil {
		return controlResponse{}, err
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
			return controlResponse{}, errNoProviderControlSocket
		}
		return controlResponse{}, err
	}
	defer conn.Close()

	if timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return controlResponse{}, err
	}
	// Cap the response read: provider.sock lives in a user-owned directory and
	// can be attacker-replaced, so an unbounded read lets a hostile socket
	// stream gigabytes into memory within the deadline. The provider's real
	// replies are short; a response that fills the budget without a newline is
	// a protocol error.
	reader := bufio.NewReader(io.LimitReader(conn, maxControlResponseBytes+1))
	line, err := reader.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return controlResponse{}, err
	}
	if len(line) > maxControlResponseBytes {
		return controlResponse{}, fmt.Errorf("control socket response from %s exceeds %d bytes - refusing (possible hostile socket)", path, maxControlResponseBytes)
	}
	var resp controlResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return controlResponse{}, err
	}
	return resp, nil
}

// previewViaControlSocketDial asks the running provider what a trim would
// shed. It is the wired body of the P1 seam in proxy_manager_commands.go.
func previewViaControlSocketDial(count int) (string, error) {
	resp, err := dialControlSocket(controlRequest{Cmd: "trim_preview", Value: itoa(count)})
	if err != nil {
		if errors.Is(err, errNoProviderControlSocket) {
			return "", fmt.Errorf("no provider is listening on the control socket")
		}
		return "", err
	}
	if !resp.OK {
		return "", fmt.Errorf("%s", resp.Error)
	}
	return resp.Value, nil
}

// controlSocketReachable reports whether the provider's control socket is
// accepting right now - the strongest liveness signal for the control plane.
func controlSocketReachable() bool {
	path, err := controlSocketPath()
	if err != nil {
		return false
	}
	conn, err := net.DialTimeout("unix", path, 500*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// controlStatusQuery fetches the provider's status reply for the miner's own
// commands (profile display, restart checks).
func controlStatusQuery() (controlResponse, error) {
	return dialControlSocket(controlRequest{Cmd: "status"})
}

// restoreFailureNote is the part of a failed mutation's reply that says the
// queued override the mutation had superseded could not be put back. It is empty
// when the restore worked or was not needed.
func restoreFailureNote(err error) string {
	if err == nil {
		return ""
	}
	return ". The queued override could not be restored: " + err.Error()
}
