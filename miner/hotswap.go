package miner

// hotswap.go ports the v33 provider's zero-downtime handoff
// (provider/hotswap.go, provider/hotswap_unix.go, provider/hotswap_windows.go,
// provider/hotswap_socketpair_*.go) onto the miner's one-program layout.
//
// The parent side spawns the binary at the install path as a candidate, talks
// the READY/TAKEOVER/ACK protocol over a private socketpair (Unix) or named
// pipe (Windows), hands MainPID over under systemd, and drains in-flight
// streams before exiting. In a container (PID 1 or /.dockerenv) there is no
// supervisor to re-parent the successor, so it execve's itself in place
// instead, leaving URNETWORK_HOTSWAP_EXEC behind so the successor's audited
// start still labels the handoff.
//
// Adaptations from the provider tree:
//   - The control-socket quiesce hook, recordHotSwapAndFlush,
//     HotSwapDrainTimeout and auditReconcileGrace are already declared in
//     package miner (proxy_manager_audit_ring.go), so the port shares them.
//     RequireVersion and flushRetentionEvents are likewise shared (run.go,
//     proxy_manager_health_log.go).
//   - The coordinator closer registry (RegisterCoordinatorCloser and friends)
//     lives here: the v33 tree keeps it beside the control socket, and the
//     miner's socket port predates the handoff.
//   - The state dir is the miner's providerStateDir (URNETWORK_STATE_DIR
//     honoured) rather than ~/.urnetwork, matching every other miner file.
//   - restoreStdioBeforeExec is the no-op the provider uses when its ramlog
//     pipe redirect is inactive; the miner does not redirect stdio.
//     (Superseded by the ported ramlog: the linux build restores the
//     pre-redirect descriptors via shmlog_linux.go, non-linux keeps this
//     no-op through shmlog_fallback.go.)

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docopt/docopt-go"
	gojwt "github.com/golang-jwt/jwt/v5"
)

// HotswapMsgType defines the message actions exchanged over the IPC channel.
type HotswapMsgType string

const (
	// HotswapMsgReady is sent by the candidate child once all pre-flight checks pass.
	HotswapMsgReady HotswapMsgType = "READY"

	// HotswapMsgTakeover is sent by the parent instructing the child to take over live traffic.
	HotswapMsgTakeover HotswapMsgType = "TAKEOVER"

	// HotswapMsgAck is sent by the child confirming active traffic takeover.
	HotswapMsgAck HotswapMsgType = "ACK"

	// HotswapMsgCanaryDone is sent by parent to canary child when running in Docker PID 1 mode
	// to signal that pre-flight succeeded and child should exit cleanly before parent execve.
	HotswapMsgCanaryDone HotswapMsgType = "CANARY_DONE"

	// HotswapMsgError is sent when either side encounters a fatal protocol or pre-flight error.
	HotswapMsgError HotswapMsgType = "ERROR"
)

// HotswapMessage represents the JSON payload framed across the hot-swap IPC channel.
type HotswapMessage struct {
	Type      HotswapMsgType `json:"type"`
	Version   string         `json:"version,omitempty"`
	PID       int            `json:"pid,omitempty"`
	Error     string         `json:"error,omitempty"`
	Timestamp time.Time      `json:"timestamp"`
}

const (
	// EnvHotSwap is set to "1" in candidate child processes to indicate hot-swap mode.
	EnvHotSwap = "URNETWORK_HOTSWAP"

	// EnvHotSwapExec survives the in-place execve env strip so a Docker
	// successor still labels its start audit entry as a handoff.
	EnvHotSwapExec = "URNETWORK_HOTSWAP_EXEC"

	// HotSwapPreflightTimeout is the max duration the parent waits for the candidate's READY signal.
	HotSwapPreflightTimeout = 20 * time.Second

	// HotSwapAckTimeout is the max duration the parent waits for the candidate's ACK after TAKEOVER.
	HotSwapAckTimeout = 60 * time.Second

	// HotSwapDrainTimeout is declared in proxy_manager_audit_ring.go, beside
	// the audit-ring reconcile that waits past the same drain.
)

var (
	// ErrNoNotifySocket indicates that systemd's NOTIFY_SOCKET is not present.
	ErrNoNotifySocket = errors.New("NOTIFY_SOCKET not set")
)

var (
	// isHotSwapDraining tracks whether this process is currently draining in-flight streams.
	isHotSwapDraining atomic.Bool

	// hotSwapLock guards against concurrent hot-swap operations in the same process.
	hotSwapLock sync.Mutex

	// Test hook points
	getpidFunc                 = os.Getpid
	execInPlaceFunc            = execInPlace
	spawnCandidateFunc         = spawnHotSwapCandidate
	restoreStdioBeforeExecFunc = restoreStdioBeforeExec
	exitFunc                   = os.Exit
	executableFunc             = os.Executable
	statFunc                   = os.Stat
	syscallAccess              = checkExecAccess
	// runHotSwapParentHandoffFunc is the handoff body runHotSwapHandoff
	// invokes, the same way spawnCandidateFunc and execInPlaceFunc seam the
	// steps it drives. A test replaces it with a panic to check the guard.
	runHotSwapParentHandoffFunc  = runHotSwapParentHandoff
	activeHotSwapControlSocketMu sync.RWMutex
	activeHotSwapControlSocket   *hotSwapControlSocketOwner
)

// processInstanceID identifies this process image. It is generated once
// per image at startup, so a HotSwap successor — spawned candidate or
// Docker in-place execve — always carries a different instance than the
// parent it replaced, even when execve preserves the PID. Update
// verification compares it across the trigger to confirm a takeover
// without peer credentials or PID/start-time landmarks.
var processInstanceID = newProcessInstanceID()

func newProcessInstanceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is vanishingly rare; pid+time keeps the
		// instance unique per image anyway.
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// hotSwapTakeoverAtUnixNano is when this process completed a HotSwap
// takeover and bound its own control socket as the successor. Zero
// means this process booted normally and never took over.
var hotSwapTakeoverAtUnixNano atomic.Int64

// markHotSwapTakeover stamps takeover completion. A spawned candidate
// calls it right after binding its control socket post-ACK; a Docker
// execve successor calls it at its startup bind.
func markHotSwapTakeover() {
	hotSwapTakeoverAtUnixNano.Store(time.Now().UnixNano())
}

// hotSwapTakeover returns the stamped takeover completion time, if any.
func hotSwapTakeover() (bool, time.Time) {
	ns := hotSwapTakeoverAtUnixNano.Load()
	if ns == 0 {
		return false, time.Time{}
	}
	return true, time.Unix(0, ns).UTC()
}

func setActiveHotSwapControlSocket(owner *hotSwapControlSocketOwner) {
	activeHotSwapControlSocketMu.Lock()
	activeHotSwapControlSocket = owner
	activeHotSwapControlSocketMu.Unlock()
}

func getActiveHotSwapControlSocket() *hotSwapControlSocketOwner {
	activeHotSwapControlSocketMu.RLock()
	defer activeHotSwapControlSocketMu.RUnlock()
	return activeHotSwapControlSocket
}

// errCandidateWaitPanicked marks a candidate wait that panicked rather than
// reporting the process's exit. A caller that only wants "did it exit" reads it
// like any other error; the canary path uses it to kill a child whose exit it
// could not confirm.
var errCandidateWaitPanicked = errors.New("candidate wait panicked")

// installPath is the executable path captured at process start, before any
// updater could move the running binary aside.
//
// os.Executable() reads /proc/self/exe, which follows the inode rather than the
// path. The update flow installs the new build at the provider's binary path
// and moves the running one to a backup, so from that moment os.Executable()
// returns the BACKUP path. Spawning that re-executes the old build: the handoff
// reports success, the operator sees a clean zero-downtime swap, and the
// provider keeps running the version it was already on.
//
// Capturing the path during init pins it while it still names the install
// location, so a handoff always launches whatever now lives there.
//
// On Linux, /proc/self/exe appends " (deleted)" when the running binary has
// been unlinked, yielding a path that does not exist on disk. We strip that
// suffix here so the captured install path always names the real file location.
var installPath = func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(exe, procDeletedSuffix)
}()

// procDeletedSuffix is what readlink("/proc/self/exe") appends once the
// running binary has been unlinked. os.Executable returns it verbatim, with a
// nil error, and the resulting path does not exist.
const procDeletedSuffix = " (deleted)"

// checkExecutable reports whether path can actually be handed to exec. A
// plain existence check is not enough: an updater that has written the new
// build but not yet chmod'd it, or an install path replaced by a directory,
// both pass os.Stat and then fail at spawn. There is an unavoidable TOCTOU
// window between this and the spawn, so this is a way to fail early with a
// useful reason, not a guarantee.
//
// On non-Windows platforms, when a regular file exists but lacks execute
// permission, checkExecutable attempts the same self-healing chmod 0755 that
// spawnHotSwapCandidate performs on a spawn failure. This avoids a hard abort
// that would bypass the repair path and permanently block handoff.
func checkExecutable(path string) error {
	info, err := statFunc(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if runtime.GOOS != "windows" {
		// syscall.Access checks whether the calling process actually has
		// permission to execute the file, according to its real UID/GID.
		// The mode-bit mask (&0o111) only checks whether ANY execute bit
		// is set, not whether the caller can use it.
		if err := syscallAccess(path); err != nil {
			// Self-healing: if the file is a regular file but lacks
			// execute permission, repair it rather than aborting the
			// handoff. spawnHotSwapCandidate already does this on a
			// spawn failure, but healing here means the handoff can
			// proceed immediately.
			if errors.Is(err, os.ErrPermission) {
				hotswapLog("⚠️ [hotswap-heal] Install path %s missing execute permission; auto-healing chmod 0755...\n", path)
				if chmodErr := os.Chmod(path, 0o755); chmodErr != nil {
					return fmt.Errorf("%s is not executable and auto-heal chmod failed: %w", path, chmodErr)
				}
				return nil
			}
			return fmt.Errorf("%s is not executable: %w", path, err)
		}
	}
	return nil
}

// --- coordinator closers -----------------------------------------------------

// The coordinator closer registry is the single switch that hands the live
// coordinator session (every proxy's platform transport, the metrics listener,
// the control socket) from the retiring parent to its successor. A closer
// registered here is expected to be idempotent: yieldCoordinatorSession runs
// them all at once and the process normally exits shortly after.
var (
	coordinatorClosersMu  sync.Mutex
	coordinatorCloserSeq  uint64
	coordinatorClosersMap map[uint64]func()
)

// RegisterCoordinatorCloser registers closer and returns a function that
// unregisters it (safe to call more than once).
func RegisterCoordinatorCloser(closer func()) func() {
	if closer == nil {
		return func() {}
	}
	coordinatorClosersMu.Lock()
	defer coordinatorClosersMu.Unlock()
	coordinatorCloserSeq++
	id := coordinatorCloserSeq
	if coordinatorClosersMap == nil {
		coordinatorClosersMap = make(map[uint64]func())
	}
	coordinatorClosersMap[id] = closer

	var once sync.Once
	return func() {
		once.Do(func() {
			coordinatorClosersMu.Lock()
			delete(coordinatorClosersMap, id)
			coordinatorClosersMu.Unlock()
		})
	}
}

// ClearCoordinatorClosers clears all registered coordinator closers (primarily for testing).
func ClearCoordinatorClosers() {
	coordinatorClosersMu.Lock()
	defer coordinatorClosersMu.Unlock()
	coordinatorClosersMap = make(map[uint64]func())
}

// yieldCoordinatorSession executes all registered callbacks to disconnect from the coordinator.
func yieldCoordinatorSession() {
	coordinatorClosersMu.Lock()
	closers := make([]func(), 0, len(coordinatorClosersMap))
	for _, closer := range coordinatorClosersMap {
		if closer != nil {
			closers = append(closers, closer)
		}
	}
	coordinatorClosersMu.Unlock()

	for _, closer := range closers {
		closer()
	}
}

// --- lifetime metrics seam ---------------------------------------------------

// lifetimeStore (lifetime_metrics.go) is the process's all-time counter store.
// The two call sites below flush it at the points a handoff bypasses the normal
// shutdown (the end of the parent's drain, and just before an in-place execve).

// restoreStdioBeforeExec is the per-OS implementation from the ported ramlog
// (shmlog_linux.go restores the pre-redirect descriptors for an in-place
// execve; shmlog_fallback.go is the no-op where there is no ramlog pipe).

// readyResult holds the result of reading a hotswap IPC message in a goroutine.
type readyResult struct {
	msg HotswapMessage
	err error
}

// handoffBatonSendTakeover sends TAKEOVER to the candidate and waits for its
// ACK, confirming the candidate has assumed live traffic. Returns nil on
// success, or kills the session and returns an error on failure/timeout.
func handoffBatonSendTakeover(session *HotswapParentSession, parentPID, childPID int) error {
	// A refusal decided but not yet kept is committed or journaled before the
	// candidate can act: once the store is released this process cannot
	// commit it, and the candidate reads only what is on disk. Sealing also
	// has any refusal decided from here on journaled at once, so none waits
	// in this process's memory while the candidate decides.
	if err := sealExtenderRefusals(); err != nil {
		hotswapLog("❌ [hotswap] Not handing off: %v. Aborting handoff; live provider retained.\n", err)
		return errors.Join(err, abortBatonHandoff(session))
	}
	// Give provider_state.db up before the candidate can act on TAKEOVER. The
	// candidate touches no provider state until this message (run.go runs the
	// handshake before the provider run starts), so its first store open lands
	// right after the ACK; without this release that open meets this process's
	// bbolt lock, waits out providerStoreOpenTimeout and records the store
	// unavailable for the next 30s. On success the release stands: the parent
	// finishes its drain without the file rather than reopening what the
	// candidate owns, and a save that still arrives reports the lost write.
	// Every abort below takes the file back, because the parent keeps serving.
	if err := prepareLifetimeHandoff(); err != nil {
		hotswapLog("⚠️ [hotswap] Failed to flush lifetime state before releasing %s: %v\n", providerStoreFileName, err)
	}
	flushSettingsBeforeRelease()
	releaseProviderStore()
	hotswapLog("⚡ [hotswap] Released %s for the candidate\n", providerStoreFileName)
	// The candidate opens the provider key right after TAKEOVER and takes its
	// owner lock without waiting, so the lock goes with the store.
	if err := releaseKeyCustodyForCandidate(); err != nil {
		hotswapLog("❌ [hotswap] Could not release the provider key lock: %v. Aborting handoff; live provider retained.\n", err)
		return errors.Join(err, abortBatonHandoff(session))
	}

	// Send TAKEOVER to candidate FIRST before yielding
	if err := writeHotswapMessage(session.Writer, HotswapMessage{
		Type:    HotswapMsgTakeover,
		PID:     parentPID,
		Version: RequireVersion(),
	}); err != nil {
		hotswapLog("❌ [hotswap] Failed to send TAKEOVER: %v. Aborting handoff; live provider retained.\n", err)
		return errors.Join(err, abortBatonHandoff(session))
	}

	// Wait for mandatory ACK from candidate before yielding our own
	// coordinator session. The candidate has not taken over traffic yet,
	// so if the ACK fails or times out we can still abort with the
	// parent's transports untouched.
	ackCh := make(chan readyResult, 1)
	goSafe("hotswap-baton-ack", func() {
		msg, err := readHotswapMessage(session.Reader)
		ackCh <- readyResult{msg, err}
	})

	select {
	case res := <-ackCh:
		if res.err != nil || res.msg.Type != HotswapMsgAck {
			hotswapLog("❌ [hotswap] Candidate failed active takeover (%v). Aborting handoff; live provider retained.\n", res.err)
			return errors.Join(fmt.Errorf("candidate takeover unconfirmed: %v", res.err), abortBatonHandoff(session))
		}
		hotswapLog("♻️⚡ [hotswap] Candidate PID %d confirmed active takeover (ACK received)!\n", childPID)
		// The successor now owns live traffic and the parent only drains. The
		// carrier listeners are bound without SO_REUSEPORT, so until this
		// parent frees tcp 443 the successor's role cannot bind it, and an
		// exit that follows the whole drain would leave the port dark for that
		// long. Before the ACK the parent may still abort and keep serving, so
		// this is the earliest point it can let go.
		releaseExtenderCarriersForSuccessor()
	case <-time.After(HotSwapAckTimeout):
		hotswapLog("❌ [hotswap] Candidate takeover ACK timed out (>%s). Aborting handoff; live provider retained.\n", HotSwapAckTimeout)
		return errors.Join(fmt.Errorf("candidate takeover ACK timed out (>%s)", HotSwapAckTimeout), abortBatonHandoff(session))
	}

	return nil
}

// abortBatonHandoff ends a handoff the parent is abandoning and takes back the
// store it released for a successor that never confirmed. The parent keeps
// serving, so leaving the store released would fail every state write for the
// rest of its life.
func abortBatonHandoff(session *HotswapParentSession) error {
	unsealExtenderRefusals()
	// Kill the candidate first: if it already opened the file, its exit
	// releases the bbolt lock the reopen waits on.
	session.Kill()
	storeErr := errors.Join(restoreProviderStoreAfterAbortedHandoff(), restoreKeyCustodyAfterAbortedHandoff())
	if owner := getActiveHotSwapControlSocket(); owner != nil {
		// Restore the store before reopening the listener: once it answers again,
		// every control request must observe the parent's restored state.
		if err := owner.start(); err != nil {
			hotswapLog("❌ [hotswap] Failed to restore control socket after aborted handoff: %v\n", err)
			return errors.Join(storeErr, fmt.Errorf("restore control socket after aborted handoff: %w", err))
		}
	}
	return storeErr
}

// hotSwapDrainDone is closed when the parent's drain finishes, immediately
// before the drain's exit. A run whose slots unwound from the handoff's yield
// blocks on it, so the process outlives the drain window instead of exiting the
// moment the last slot returns.
var (
	hotSwapDrainMu   sync.Mutex
	hotSwapDrainDone chan struct{}
)

// waitForHotSwapDrain blocks while a handoff drain is in progress. The drain
// owns the exit (exitFunc), so this normally never returns.
func waitForHotSwapDrain() {
	hotSwapDrainMu.Lock()
	done := hotSwapDrainDone
	hotSwapDrainMu.Unlock()
	if done != nil {
		<-done
	}
}

// hotSwapDrainStarted reports whether a handoff has passed its commit point in
// this process, so the end of the run belongs to the handoff.
func hotSwapDrainStarted() bool {
	hotSwapDrainMu.Lock()
	defer hotSwapDrainMu.Unlock()
	return hotSwapDrainDone != nil
}

func beginHotSwapDrain() chan struct{} {
	hotSwapDrainMu.Lock()
	defer hotSwapDrainMu.Unlock()
	hotSwapDrainDone = make(chan struct{})
	return hotSwapDrainDone
}

func finishHotSwapDrain(done chan struct{}) {
	if done == nil {
		return
	}
	hotSwapDrainMu.Lock()
	defer hotSwapDrainMu.Unlock()
	select {
	case <-done:
		// already closed
	default:
		close(done)
	}
}

// monitorCandidateExit reports the candidate's exit on a buffered channel. The
// wait runs on its own goroutine because a drain or a canary step wants to
// time-box it, and the report must survive a panic inside Wait: a panic that
// sent nothing would leave the drain monitor's select waiting out
// HotSwapDrainTimeout with candidateDied still false, and the parent would exit
// 0 on a dead candidate. Every outcome is reported, a panic as
// errCandidateWaitPanicked.
func monitorCandidateExit(name string, wait func() error) <-chan error {
	ch := make(chan error, 1)
	// Recovered inside the goroutine, not around it: the body's whole job is to
	// turn a panic into a result, and a barrier outside would swallow the panic
	// and leave the channel silent — the exact failure this replaces.
	go func() {
		var err error
		defer func() {
			if cause := recover(); cause != nil {
				reportRecoveredPanic(name, cause)
				err = fmt.Errorf("%w: %v", errCandidateWaitPanicked, cause)
			}
			ch <- err
		}()
		err = wait()
	}()
	return ch
}

// monitorCandidateExitFunc is monitorCandidateExit, replaceable by a test that
// has to decide exactly when the candidate's exit becomes visible.
var monitorCandidateExitFunc = monitorCandidateExit

// Bounded retry knobs for the parent's final lifetime flush once nothing
// serves. Package vars so tests can shorten them.
var (
	// hotSwapFinalFlushRetry is the pause between final handoff flush attempts.
	hotSwapFinalFlushRetry = time.Second
	// hotSwapDeadCandidateFlushBudget bounds those retries once the candidate
	// has ended and no process answers the control socket. Past it the parent
	// logs what it could not save and exits non-zero, so the service manager
	// restarts. While anything serves the retries stay unbounded.
	hotSwapDeadCandidateFlushBudget = 30 * time.Second
)

// successorServing reports whether another provider process answers the
// control socket. The draining parent has released its own listener, so an
// answer comes from a process that took over. A var so tests can answer it.
func successorServing() bool {
	if owner := getActiveHotSwapControlSocket(); owner != nil && owner.listening() {
		// Our own listener is no evidence of anyone else.
		return false
	}
	resp, err := dialControlSocketTimeout(controlRequest{Cmd: "version"}, time.Second)
	return err == nil && resp.OK
}

var successorServingFunc = successorServing

// hotSwapSupervisorWait bounds one probe or one console line of the goroutine
// that owns the drain's exit. The probe dials a socket on the state filesystem
// and the console can stop draining, so either can stall.
var hotSwapSupervisorWait = 2 * time.Second

// servingProbe asks successorServingFunc beside the drain goroutine, with at
// most one probe out at a time. No answer in time counts as nothing serving.
type servingProbe struct{ pending chan bool }

func (p *servingProbe) serving() bool {
	if p.pending == nil {
		probe := successorServingFunc
		answer := make(chan bool, 1)
		goSafe("hotswap-serving-probe", func() {
			serving := false
			defer func() { answer <- serving }()
			serving = probe()
		})
		p.pending = answer
	}
	select {
	case serving := <-p.pending:
		p.pending = nil
		return serving
	case <-time.After(hotSwapSupervisorWait):
		return false
	}
}

// supervisorLog prints one line without letting a stuck console hold the
// drain goroutine.
func supervisorLog(format string, args ...any) {
	write := hotSwapSupervisorLogFunc
	done := make(chan struct{})
	goSafe("hotswap-supervisor-log", func() {
		defer close(done)
		write(format, args...)
	})
	select {
	case <-done:
	case <-time.After(hotSwapSupervisorWait):
	}
}

// hotSwapSupervisorLogFunc prints for the goroutine that owns the drain's exit,
// and abandonedDrainReportFunc builds its last line. Vars so tests can stall
// the one and act during the other.
var (
	hotSwapSupervisorLogFunc = hotswapLog
	abandonedDrainReportFunc = abandonedDrainReport
)

// flushErrorsOnAbandon saves the error counts, with a bound, before a drain
// that gives up exits. A var so tests can count the call.
var flushErrorsOnAbandon = flushPersistentErrorsAtExit

// stopMetricsOnAbandon writes the last metrics counters for a drain that gives
// up. A var so tests can stand in a hung disk.
var stopMetricsOnAbandon = stopMetricsCounterPersistence

// hotSwapAbandonWriteBudget bounds each block of last writes of an exit or a
// handoff. A var so tests can shorten it.
var hotSwapAbandonWriteBudget = 10 * time.Second

// abandonWritesRunning counts the last writes still running, abandoned ones
// included.
var abandonWritesRunning sync.WaitGroup

// writeBeforeAbandoning runs the last writes before the process exits or is
// replaced, and returns when they finish or the budget is spent. A state disk
// that stopped answering must not hold the exit or the handoff.
func writeBeforeAbandoning(writes func()) {
	done := make(chan struct{})
	abandonWritesRunning.Add(1)
	goSafe("hotswap-abandon-writes", func() {
		defer abandonWritesRunning.Done()
		defer close(done)
		writes()
	})
	select {
	case <-done:
	case <-time.After(hotSwapAbandonWriteBudget):
		supervisorLog("⚠️ [hotswap] The last writes did not finish within %s; going on without them.\n", hotSwapAbandonWriteBudget)
	}
}

// saveBeforeParentExit writes what only the draining parent holds, retrying the
// final lifetime flush until it succeeds or abandon closes.
func saveBeforeParentExit(abandon <-chan struct{}) {
	// A refusal that arrived after the store was released is journaled
	// before the parent goes, or the parent stays.
	waitExtenderRefusalsDurable("hotswap drain")
	flushRetentionEvents()
	// Parent exits via os.Exit, which skips the graceful shutdown persist:
	// push any entries recorded during the drain window to disk. The
	// successor merges audit.json after takeover, so this is what carries the
	// parent's final entries forward.
	forceAuditPersist()
	for {
		err := flushLifetimeForHandoff()
		if err == nil {
			break
		}
		select {
		case <-abandon:
			return
		default:
		}
		hotswapLog("⚠️ [hotswap] Final lifetime flush failed; keeping parent alive and retrying: %v\n", err)
		select {
		case <-abandon:
			return
		case <-time.After(hotSwapFinalFlushRetry):
		}
	}
	select {
	case <-abandon:
		return
	default:
	}
	// This exit skips finishControlRun, so the error counts are written here
	// too; the successor's counters would otherwise restart from the last
	// periodic flush.
	FlushPersistentErrors()
	// os.Exit skips finishControlRun, so the periodic counter writer must be
	// stopped and the parent's final totals written here. Without it every
	// byte counted after the last tick is lost, and the successor's post-drain
	// catch-up reads a store that stopped early.
	stopMetricsCounterPersistence()
}

// hotSwapBacklogReadBudget bounds the count of what an abandoned drain could
// not save: a stuck save can hold the locks the count needs.
const hotSwapBacklogReadBudget = 2 * time.Second

// abandonedDrainReport is the one line a drain that gives up leaves behind.
// Counts only, never an identity. readDone closes when the count has ended,
// which can be after the report is returned.
func abandonedDrainReport() (line string, readDone <-chan struct{}) {
	budget := hotSwapDeadCandidateFlushBudget
	counted := make(chan string, 1)
	done := make(chan struct{})
	goSafe("hotswap-backlog-read", func() {
		defer close(done)
		billed, moved, clientRecords := handoffLifetimeBacklog()
		counted <- fmt.Sprintf("FATAL: no serving candidate and the final lifetime handoff flush failed for %s; giving up with %d billable bytes, %d moved bytes and %d client records not saved; exiting non-zero for supervisor restart", budget, billed, moved, clientRecords)
	})
	select {
	case line = <-counted:
	case <-time.After(hotSwapBacklogReadBudget):
		line = fmt.Sprintf("FATAL: no serving candidate and the final lifetime handoff flush did not finish within %s; giving up, and the unsaved counts cannot be read while the save holds them; exiting non-zero for supervisor restart", budget)
	}
	return line, done
}

// handoffDrainParent runs the common graceful-drain-then-exit logic shared by
// both the Windows baton handoff and the Unix systemd handoff. It monitors the
// candidate's liveness during the drain window, flushes retention events, and
// exits cleanly (or non-zero if the candidate dies prematurely).
func handoffDrainParent(ctx context.Context, cancel context.CancelFunc, session *HotswapParentSession, parentPID int, mainPIDNotified bool) <-chan struct{} {
	isHotSwapDraining.Store(true)
	drainDone := beginHotSwapDrain()
	workerDone := make(chan struct{})
	// From here this parent's closing transports produce only stale IPv6
	// evidence, and the successor owns v6-ledger.json: write once and stop.
	stopV6LedgerWritesForDrain()
	hotswapLog("♻️⚡ [hotswap] Parent PID %d entering graceful stream drain (max %s)...\n", parentPID, HotSwapDrainTimeout)

	go func() {
		defer close(workerDone)
		// exitDrain takes the parent's exit, and only then releases a run
		// blocked in waitForHotSwapDrain. That run returns through Run and
		// main, so releasing it first let the process exit 0 while this worker
		// was still deciding to exit 1 for a dead candidate. exitFunc is
		// os.Exit in production and does not return there; a test seam that
		// returns gets the latch released after the decision.
		exitDrain := func(code int) {
			exitFunc(code)
			finishHotSwapDrain(drainDone)
		}
		// This goroutine owns the parent's exit. By the time it runs the
		// coordinator session is already yielded, so a panic anywhere below
		// that escaped would either take the process down mid-drain or (if it
		// were merely recovered) leave a parent alive with nothing to serve
		// and nothing to end it. Contain it, release the drain latch so a run
		// that unwound at the yield can finish, and exit non-zero so the
		// supervisor restarts — the same outcome as a dead candidate.
		defer func() {
			if cause := recover(); cause != nil {
				reportRecoveredPanic("hotswap-drain-monitor", cause)
				isHotSwapDraining.Store(false)
				cancel()
				exitDrain(1)
			}
		}()

		// Monitor candidate child liveness during drain.
		//
		// Only when a real child process backs the session: Wait returns
		// immediately otherwise, which makes this case ready at once and
		// leaves the select below picking at random between it and
		// ctx.Done() — reporting a healthy handoff as a dead candidate and
		// exiting non-zero. A nil channel blocks forever, so the select then
		// resolves on the drain timeout or ctx.Done() alone, which is the
		// intended behaviour when there is no candidate process to outlive.
		var childWaitCh <-chan error
		if session.hasChildProcess() {
			childWaitCh = monitorCandidateExitFunc("hotswap-candidate-wait", session.Wait)
		}

		candidateDied := false
		select {
		case <-time.After(HotSwapDrainTimeout):
			// Normal drain duration elapsed
		case <-childWaitCh:
			hotswapLog("⚠️ [hotswap] Candidate process exited unexpectedly during parent drain!\n")
			candidateDied = true
		case <-ctx.Done():
		}

		// The final saves all touch the state disk, so a worker does them and
		// this goroutine keeps the decision to give up: a save stuck in a write
		// must not hold the exit.
		abandon := make(chan struct{})
		saved := make(chan bool, 1)
		go func() {
			// A panic is reported here, with the stack of the save, and then
			// ends the drain on the goroutine that owns the exit.
			panicked := false
			defer func() { saved <- panicked }()
			defer func() {
				if cause := recover(); cause != nil {
					panicked = true
					reportRecoveredPanic("hotswap-drain-save", cause)
				}
			}()
			saveBeforeParentExit(abandon)
		}()
		// Once the candidate has ended, the parent may be the only process
		// left, and it has already yielded its coordinator session. Waiting for
		// a failing persistence layer forever then keeps a parent alive that no
		// supervisor restarts. The exit status does not say what is left: a
		// candidate may have handed over to a later process before it ended.
		// So ask whether anything serves, and bound the wait only while nothing
		// does.
		ticker := time.NewTicker(hotSwapFinalFlushRetry)
		defer ticker.Stop()
		giveUpAt := time.Time{}
		exitSeen := childWaitCh
		if candidateDied {
			exitSeen = nil
		}
		probe := &servingProbe{}
		var counts []<-chan struct{}
		// exitNow ends a drain that did not finish its saves.
		exitNow := func(workerEnded bool) {
			isHotSwapDraining.Store(false)
			cancel()
			exitDrain(1)
			// Only a test's exitFunc returns. The drain then ends with its
			// workers, never ahead of them.
			if !workerEnded {
				<-saved
			}
			for _, counted := range counts {
				<-counted
			}
		}
		// resume reports whether another process serves, which lifts the limit.
		resume := func() bool {
			if !probe.serving() {
				return false
			}
			if !giveUpAt.IsZero() {
				supervisorLog("⚠️ [hotswap] Another process answers the control socket again; retrying without a limit.\n")
			}
			giveUpAt = time.Time{}
			return true
		}
		for saving := true; saving; {
			select {
			case panicked := <-saved:
				if panicked {
					// The worker has reported it. Nothing more can be saved.
					exitNow(true)
					return
				}
				saving = false
				continue
			case <-exitSeen:
				supervisorLog("⚠️ [hotswap] Candidate process exited during the final lifetime flush.\n")
				candidateDied, exitSeen = true, nil
			case <-ticker.C:
			}
			if !candidateDied || resume() {
				continue
			}
			if giveUpAt.IsZero() {
				supervisorLog("⚠️ [hotswap] Nothing answers the control socket; retrying the final lifetime flush for %s.\n", hotSwapDeadCandidateFlushBudget)
				giveUpAt = time.Now().Add(hotSwapDeadCandidateFlushBudget)
				continue
			}
			if time.Now().Before(giveUpAt) {
				continue
			}
			// The count takes a moment and the worker keeps retrying meanwhile,
			// so look again before giving up for good. The save is checked last:
			// it can finish while the probe waits.
			line, counted := abandonedDrainReportFunc()
			counts = append(counts, counted)
			if resume() || len(saved) > 0 {
				continue
			}
			close(abandon)
			// What could not be saved is only in this process and is lost with
			// it, so say how much. A full disk can also swallow the events.log
			// line.
			supervisorLog("❌ [hotswap] %s\n", line)
			writeBeforeAbandoning(func() {
				critLog("%s", line)
				flushErrorsOnAbandon()
				stopMetricsOnAbandon()
			})
			exitNow(false)
			return
		}
		isHotSwapDraining.Store(false)
		cancel()
		// The drain select above read the candidate's result once. The final
		// flush retries, so the candidate can exit after that read and before
		// this decision: the flush then succeeds and the parent would take the
		// clean-exit path with nothing serving. Read the result again.
		if !candidateDied && childWaitCh != nil {
			select {
			case <-childWaitCh:
				hotswapLog("⚠️ [hotswap] Candidate process exited during the final flush retries!\n")
				candidateDied = true
			default:
			}
		}
		if candidateDied || !mainPIDNotified {
			// The candidate already holds MainPID/traffic ownership; it died before
			// taking over, so no process is left serving. Exit non-zero so systemd
			// Restart=on-failure (or the Docker supervision loop) restarts the unit
			// instead of leaving the node silently offline after a clean exit(0).
			// The same applies when systemd was never told the successor owns the
			// unit: a clean exit(0) makes it stop the unit and the successor with it.
			reason := "hotswap candidate died during parent drain"
			if !candidateDied {
				reason = "systemd MAINPID was not handed to the successor"
			}
			writeBeforeAbandoning(func() {
				critLog("FATAL: %s; exiting non-zero for supervisor restart", reason)
				flushClientLimitLog()
				captureIncidentBundle(incidentTriggerRestart, reason, nil)
			})
			flushVitalsOnExit(5 * time.Second)
			flushExtenderCarrierSummary()
			exitDrain(1)
			return
		}
		hotswapLog("♻️⚡ [hotswap] Graceful drain complete -> parent PID %d exiting cleanly.\n", parentPID)
		flushClientLimitLogOnExit(5 * time.Second)
		flushVitalsOnExit(5 * time.Second)
		flushExtenderCarrierSummary()
		exitDrain(0)
	}()
	return workerDone
}

// hotSwapExecutablePath returns the binary a handoff should launch: the path
// captured at startup, which is where an updater installs the new build.
//
// When that path is unusable the handoff aborts rather than falling back to
// the running image. A handoff exists to change version; re-executing the
// build we are trying to replace, while reporting a clean zero-downtime swap,
// is the exact failure this function was written to remove. Aborting leaves
// the live provider untouched so the updater's verify loop detects the
// mismatch and rolls back from backup rather than silently re-executing the
// same build.
//
// Known limitation: os.Executable resolves /proc/self/exe to the real inode,
// so a deployment that launches the provider through a rotating symlink pins
// the release directory it resolved to, not the symlink. Replacing the file at
// the install path (what the updater does) is handled; rotating a symlink
// above it is not.
func hotSwapExecutablePath() (string, error) {
	rawCurrent, currentErr := executableFunc()
	isDeleted := false
	var current string
	if currentErr == nil {
		isDeleted = strings.HasSuffix(rawCurrent, procDeletedSuffix)
		current = strings.TrimSuffix(rawCurrent, procDeletedSuffix)
	}

	if installPath == "" {
		if currentErr != nil {
			return "", fmt.Errorf("no executable path captured at startup and the running image is unresolvable: %w", currentErr)
		}
		if err := checkExecutable(current); err != nil {
			return "", fmt.Errorf("no executable path captured at startup and the running image %s is unusable: %w", current, err)
		}
		return current, nil
	}

	if err := checkExecutable(installPath); err != nil {
		return "", fmt.Errorf("install path %s is unusable, so this handoff could not change version: %w", installPath, err)
	}

	if currentErr == nil && (isDeleted || current != installPath) {
		if isDeleted {
			hotswapLog("⚡ [hotswap] Running image was unlinked on disk; launching the install path %s instead.\n", installPath)
		} else {
			// The running binary was moved aside, which is exactly what an update
			// does. Launching the install path is the whole point of the handoff.
			hotswapLog("⚡ [hotswap] Running image moved to %s; launching the install path %s instead.\n", current, installPath)
		}
	}
	return installPath, nil
}

// sanitizeCandidateArgs strips identity-mutating arguments from the parent's
// argv so the HotSwap candidate never re-authenticates or re-executes
// auth-provide with a stale auth code (F-3). Returns the cleaned argument list.
// Shared by the spawned-candidate path (hotswap_unix.go) and the Docker
// in-place execve branch below, so it lives in the platform-neutral file.
func sanitizeCandidateArgs(args []string) []string {
	var cleanArgs []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "auth-provide" {
			cleanArgs = append(cleanArgs, "provide")
			// If followed by positional auth code, skip it
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
			continue
		}
		if arg == "-f" {
			continue
		}
		if arg == "--user_auth" {
			// Skip the flag and its positional value (separated form: --user_auth <val>)
			i++
			continue
		}
		if arg == "--password" {
			// Skip the flag and its positional value (separated form: --password <val>)
			i++
			continue
		}
		if strings.HasPrefix(arg, "--user_auth=") || strings.HasPrefix(arg, "--password=") {
			continue
		}
		cleanArgs = append(cleanArgs, arg)
	}
	return cleanArgs
}

// writeHotswapMessage serializes and writes a newline-delimited JSON message to w.
func writeHotswapMessage(w io.Writer, msg HotswapMessage) error {
	msg.Timestamp = time.Now()
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal hotswap message: %w", err)
	}
	_, err = fmt.Fprintf(w, "%s\n", data)
	return err
}

// readHotswapMessage reads and deserializes a single newline-delimited JSON message from r.
func readHotswapMessage(r *bufio.Reader) (HotswapMessage, error) {
	line, err := r.ReadBytes('\n')
	if err != nil {
		return HotswapMessage{}, err
	}
	var msg HotswapMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		return HotswapMessage{}, fmt.Errorf("unmarshal hotswap message %q: %w", string(line), err)
	}
	return msg, nil
}

// runHotSwapChildPreflight validates the tokens and configs a candidate needs
// before it announces READY: the account sign-in token exists, is readable and
// is not expired, and the API host answers a dial.
func runHotSwapChildPreflight(opts docopt.Opts, apiUrl string) error {
	// 1. Verify account JWT exists and is readable with a valid expiry. The
	// miner reads its own state dir (URNETWORK_STATE_DIR honoured), which is
	// where its network token renewer rotates the file.
	jwtPath, err := providerStatePath("jwt")
	if err != nil {
		return fmt.Errorf("resolve the network token path: %w", err)
	}
	jwtBytes, err := os.ReadFile(jwtPath)
	if err != nil {
		if os.IsPermission(err) {
			hotswapLog("⚠️ [hotswap-heal] Repairing permissions on %s (0600)\n", jwtPath)
			_ = os.Chmod(jwtPath, 0600)
			jwtBytes, err = os.ReadFile(jwtPath)
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", jwtPath, err)
		}
	}
	exp := parseJWTExpiryTime(string(jwtBytes))
	if exp == nil {
		return fmt.Errorf("account JWT at %s lacks a valid exp claim", jwtPath)
	}
	if time.Until(*exp) <= 0 {
		return fmt.Errorf("account JWT is expired (%s ago)", time.Since(*exp).Round(time.Second))
	}

	// 2. Verify API URL reachability (host:port dial) with dual-stack retry
	u, err := url.Parse(apiUrl)
	if err != nil {
		return fmt.Errorf("parse api_url %q: %w", apiUrl, err)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		if u.Scheme == "http" {
			host += ":80"
		} else {
			host += ":443"
		}
	}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	var lastDialErr error
	for attempt := 1; attempt <= 3; attempt++ {
		conn, err := dialer.Dial("tcp", host)
		if err == nil {
			_ = conn.Close()
			lastDialErr = nil
			break
		}
		lastDialErr = err

		// Dual-stack healing: If IPv6 route is blackholed, try explicit IPv4
		conn4, err4 := dialer.Dial("tcp4", host)
		if err4 == nil {
			_ = conn4.Close()
			hotswapLog("⚡ [hotswap-heal] IPv4 fallback dial to %s succeeded on attempt %d\n", host, attempt)
			lastDialErr = nil
			break
		}
		lastDialErr = err4

		if attempt < 3 {
			time.Sleep(time.Duration(attempt*250) * time.Millisecond)
		}
	}
	if lastDialErr != nil {
		return fmt.Errorf("pre-flight dial to API %s failed: %w", host, lastDialErr)
	}

	return nil
}

// runHotSwapChildHandshake executes the child protocol: pre-flight checks -> announce READY -> wait TAKEOVER.
func runHotSwapChildHandshake(ipcConn io.ReadWriter, opts docopt.Opts, apiUrl string) error {
	hotswapLog("⚡ [hotswap] Candidate process (PID %d, version %s) running pre-flight checks...\n", os.Getpid(), RequireVersion())

	// The schema verdict comes first and is fatal: a store this build cannot
	// read must stop the handoff before READY, while the parent still serves.
	err := hotSwapCandidateStoreVerdict()
	if err == nil {
		err = runHotSwapChildPreflight(opts, apiUrl)
	}
	if err != nil {
		_ = writeHotswapMessage(ipcConn, HotswapMessage{
			Type:    HotswapMsgError,
			PID:     os.Getpid(),
			Version: RequireVersion(),
			Error:   err.Error(),
		})
		return err
	}

	// Announce READY to parent
	if err := writeHotswapMessage(ipcConn, HotswapMessage{
		Type:    HotswapMsgReady,
		PID:     os.Getpid(),
		Version: RequireVersion(),
	}); err != nil {
		return fmt.Errorf("send READY: %w", err)
	}

	hotswapLog("⚡ [hotswap] Candidate PID %d passed pre-flight -> announced READY to parent\n", os.Getpid())

	// Wait for response from parent: TAKEOVER (standard) or CANARY_DONE (Docker PID 1)
	reader := bufio.NewReader(ipcConn)
	msg, err := readHotswapMessage(reader)
	if err != nil {
		return fmt.Errorf("wait for parent handoff signal: %w", err)
	}
	switch msg.Type {
	case HotswapMsgTakeover:
		hotswapLog("⚡ [hotswap] TAKEOVER received from parent (PID %d) -> candidate assuming live traffic\n", msg.PID)
		return nil
	case HotswapMsgCanaryDone:
		hotswapLog("⚡ [hotswap] Canary verification confirmed by parent (PID %d) -> exiting cleanly for PID 1 takeover\n", msg.PID)
		exitFunc(0)
		return nil
	default:
		return fmt.Errorf("unexpected message from parent (wanted TAKEOVER or CANARY_DONE, got %s: %s)", msg.Type, msg.Error)
	}
}

// runHotSwapChildAck informs the parent that the child has assumed live traffic.
func runHotSwapChildAck(ipcConn io.Writer) error {
	return writeHotswapMessage(ipcConn, HotswapMessage{
		Type:    HotswapMsgAck,
		PID:     os.Getpid(),
		Version: RequireVersion(),
	})
}

// runHotSwapParentHandoff coordinates spawning the candidate, validating its readiness,
// yielding the coordinator session, and entering graceful stream drain (or in-place execve for PID 1).
func runHotSwapParentHandoff(ctx context.Context, cancel context.CancelFunc, opts docopt.Opts) error {
	if runtime.GOOS == "windows" {
		// Deliberately temporary: re-enable only after the supervisor adopts the
		// successor provider rather than waiting on the original miner command.
		return errors.New("hot-swap not supported: supervisor adoption is not implemented on Windows in this release, so the running provider stays as it is")
	}
	if !hotSwapLock.TryLock() {
		hotswapLog("⚠️ [hotswap] Hot-swap already in progress; ignoring duplicate trigger\n")
		return nil
	}
	defer hotSwapLock.Unlock()

	if isHotSwapDraining.Load() {
		hotswapLog("⚠️ [hotswap] Process is already draining; ignoring trigger\n")
		return nil
	}

	exe, err := hotSwapExecutablePath()
	if err != nil {
		hotswapLog("❌ [hotswap] Failed to resolve executable path: %v. Aborting handoff.\n", err)
		return fmt.Errorf("resolve executable: %w", err)
	}

	parentPID := getpidFunc()
	hotswapLog("⚡ [hotswap] Initiating zero-downtime handoff (live parent PID %d, binary %s)...\n", parentPID, exe)

	// The candidate cannot open the store while this process holds its lock,
	// so it is told the stamp this process read and judges it itself.
	_ = os.Setenv(EnvHotSwapStoreStamp, hotSwapParentStoreStamp())
	session, err := spawnCandidateFunc(exe, os.Args[1:])
	_ = os.Unsetenv(EnvHotSwapStoreStamp)
	if err != nil {
		hotswapLog("❌ [hotswap] Failed to spawn candidate: %v. Live provider retained untouched.\n", err)
		return err
	}
	defer session.Close()

	// Wait for READY from candidate with timeout
	readyCh := make(chan readyResult, 1)
	goSafe("hotswap-ready-reader", func() {
		msg, err := readHotswapMessage(session.Reader)
		readyCh <- readyResult{msg, err}
	})

	var childPID int
	select {
	case res := <-readyCh:
		if res.err != nil {
			hotswapLog("❌ [hotswap] Candidate failed pre-flight or disconnected: %v. Aborting handoff; live provider retained.\n", res.err)
			session.Kill()
			return res.err
		}
		if res.msg.Type != HotswapMsgReady {
			hotswapLog("❌ [hotswap] Candidate pre-flight failed (%s: %s). Aborting handoff; live provider retained.\n", res.msg.Type, res.msg.Error)
			session.Kill()
			return fmt.Errorf("candidate pre-flight failed: %s", res.msg.Error)
		}
		childPID = res.msg.PID
		hotswapLog("⚡ [hotswap] Candidate PID %d reported READY (version=%s)\n", childPID, res.msg.Version)
	case <-time.After(HotSwapPreflightTimeout):
		hotswapLog("❌ [hotswap] Candidate timed out during pre-flight (>%s). Aborting handoff; live provider retained.\n", HotSwapPreflightTimeout)
		session.Kill()
		return errors.New("candidate pre-flight timeout")
	case <-ctx.Done():
		session.Kill()
		return ctx.Err()
	}

	// Branch: Windows — Baton handoff (no execve, no systemd)
	// On Windows, the candidate takes over traffic via named-pipe IPC, then the
	// parent yields its coordinator session and drains in-flight streams before
	// exiting. There is no Docker PID-1 execve path and no systemd to notify.
	if runtime.GOOS == "windows" {
		hotswapLog("⚡ [hotswap] Windows detected: candidate pre-flight verified -> baton handoff\n")

		// Commit the handoff (record + flush) BEFORE sending takeover, so
		// the candidate's post-ACK merge reads a disk that already holds
		// the event. A rare phantom entry on takeover failure is the
		// accepted tradeoff for an airtight flush-before-merge ordering.
		recordHotSwapAndFlush()

		if err := handoffBatonSendTakeover(session, parentPID, childPID); err != nil {
			return err
		}
		yieldCoordinatorSession()
		// Flush now, not only at the end of the drain: the candidate's own
		// catch-up runs at takeover, before this drain finishes, and the store
		// is the only place it can read these totals from.
		flushMetricsCounters()
		handoffDrainParent(ctx, cancel, session, parentPID, true)
		return nil
	}

	// Branch: Docker Container (PID 1 or container environment) -> In-Place execve
	isDocker := false
	if _, err := os.Stat("/.dockerenv"); err == nil {
		isDocker = true
	}
	if getpidFunc() == 1 || isDocker {
		hotswapLog("⚡ [hotswap] Docker container detected: candidate pre-flight verified -> preparing in-place execve\n")

		// execve ends this image and its memory with it, so a decided refusal
		// must be in the store or a file first, the same gate as the baton
		// handoff. Nothing has been given up yet, so the canary is simply
		// stopped and the live provider retained.
		if err := sealExtenderRefusals(); err != nil {
			hotswapLog("❌ [hotswap] Not handing off: %v. Aborting handoff; live provider retained.\n", err)
			session.Kill()
			return err
		}

		// 1. Tell canary child it's done so it exits cleanly (with bounded timeout)
		if err := writeHotswapMessage(session.Writer, HotswapMessage{
			Type:    HotswapMsgCanaryDone,
			PID:     parentPID,
			Version: RequireVersion(),
		}); err != nil {
			hotswapLog("⚠️ [hotswap] Failed to send CANARY_DONE: %v\n", err)
		}

		waitCh := monitorCandidateExit("hotswap-canary-wait", session.Wait)
		select {
		case werr := <-waitCh:
			if errors.Is(werr, errCandidateWaitPanicked) {
				// The wait could not confirm the canary exited. Kill it rather
				// than execve while it may still be running.
				hotswapLog("⚠️ [hotswap] Canary wait failed (%v); terminating canary\n", werr)
				session.Kill()
			}
		case <-time.After(5 * time.Second):
			hotswapLog("⚠️ [hotswap] Canary did not exit within 5s; terminating canary\n")
			session.Kill()
		}
		session.Close()

		// A refusal decided while the canary stopped was journaled as it
		// arrived, or holds the barrier until it is (keepSealedRefusal).
		// Nothing has been torn down yet, so one that is still only in memory
		// stops the exec here and the live provider keeps serving.
		if err := awaitExtenderRefusalsDurable(time.Now().Add(refusalGateDeadline())); err != nil {
			hotswapLog("❌ [hotswap] Not executing: %v. Aborting handoff; live provider retained.\n", err)
			unsealExtenderRefusals()
			return err
		}

		// 2. Commit the handoff: record+flush before execve — execve
		// replaces the process image, so the in-memory audit ring vanishes
		// with it, and the new image's start label reads
		// URNETWORK_HOTSWAP_EXEC to mark the successor as such.
		recordHotSwapAndFlush()
		// The yield cancels every slot, so the run can unwind and return
		// while this goroutine is still flushing and about to exec. Hold the
		// drain latch from before the yield until the exec (which never
		// returns) or an abort, so the run cannot exit 0 and stop the
		// container before the successor image exists.
		drainDone := beginHotSwapDrain()
		defer finishHotSwapDrain(drainDone)
		exitAfterTeardown := func(code int) {
			exitFunc(code)
			finishHotSwapDrain(drainDone)
		}
		yieldCoordinatorSession()
		writeBeforeAbandoning(flushRetentionEvents)
		// The yield only cancels each slot. Its teardown closes the slot's
		// transports and then folds the slot's final lifetime counters, and
		// that fold can land after the flush below and die with the image.
		// Wait for the launches, bounded, so their last bytes reach the store
		// the successor loads.
		awaitSlotFoldsForHandoff(hotSwapSlotTeardownWait)
		// A flush that never returns leaves no result: the exec goes ahead,
		// since the slots are yielded and nothing is serving.
		lifetimeResult := make(chan error, 1)
		writeBeforeAbandoning(func() {
			lifetimeResult <- flushLifetimeForHandoff()
		})
		select {
		case err := <-lifetimeResult:
			if err != nil {
				hotswapLog("❌ [hotswap] Final lifetime flush failed before in-place exec: %v\n", err)
				unsealExtenderRefusals()
				exitAfterTeardown(1)
				return fmt.Errorf("in-place hotswap aborted after teardown: flush lifetime state: %w", err)
			}
		default:
		}
		// execve leaves no shutdown path, and replaces this image, so the
		// periodic writer dies with it. Write the error counts and the final
		// totals the successor will load.
		writeBeforeAbandoning(func() {
			FlushPersistentErrors()
			stopMetricsCounterPersistence()
		})
		flushClientLimitLogOnExit(5 * time.Second)
		// execve replaces this image, so pending vitals must reach disk now
		flushVitalsOnExit(5 * time.Second)
		flushExtenderCarrierSummary()

		hotswapLog("⚡ [hotswap] Executing in-place syscall.Exec (container stays up)...\n")

		// 3. In-place execve: replaces process memory image without altering PID or closing stdout/stderr
		var cleanEnv []string
		for _, e := range os.Environ() {
			if !strings.HasPrefix(e, EnvHotSwap+"=") && !strings.HasPrefix(e, EnvHotSwapExec+"=") {
				cleanEnv = append(cleanEnv, e)
			}
		}
		// The execve'd successor is not a candidate (no IPC descriptor), but it
		// IS a handoff successor: keep a marker so its audited start is
		// labelled hotswap, not boot. Re-appended so a second in-place hotswap
		// of the same successor does not accumulate duplicates.
		cleanEnv = append(cleanEnv, EnvHotSwapExec+"=1")

		// The canary was spawned with sanitizeCandidateArgs, and the in-place
		// image must be too. A container first started as
		// `auth-provide <code>` would otherwise re-execute with an auth code
		// the first run already consumed, and exit.
		argv0 := exe
		var rest []string
		if len(os.Args) > 0 {
			argv0 = os.Args[0]
			rest = os.Args[1:]
		}
		args := append([]string{argv0}, sanitizeCandidateArgs(rest)...)

		// Hand stdout/stderr back from the ramlog pipe: its reader is a
		// goroutine in this process and does not survive exec, so the new
		// image would die of SIGPIPE on its first write.
		restoreStdioBeforeExecFunc()

		// Hold the barrier through exec. If teardown produced a refusal that
		// cannot be kept, do not replace the image and discard it.
		releaseRefusals, refusalsErr := quiesceExtenderRefusalsForExec(time.Now().Add(refusalGateDeadline()))
		if refusalsErr != nil {
			releaseRefusals()
			unsealExtenderRefusals()
			hotswapLog("❌ [hotswap] In-place exec aborted after teardown: %v\n", refusalsErr)
			exitAfterTeardown(1)
			return fmt.Errorf("in-place hotswap aborted after teardown: %w", refusalsErr)
		}
		// If a stop signal or a control-socket shutdown cancelled the
		// operator's run during teardown and flushing, do not exec a
		// successor image that never saw the stop. The handoff's own yield
		// cancels the inner context during normal teardown, so check the
		// signal context and the requested-shutdown flag instead.
		if hotSwapStopRequested(ctx) {
			releaseRefusals()
			unsealExtenderRefusals()
			hotswapLog("🛑 [hotswap] Stop requested during in-place handoff; exiting cleanly instead of exec.\n")
			exitAfterTeardown(0)
			return nil
		}
		// The successor inherits the carrier listeners, so the port it needs
		// is held by an image that will not exist. Release it here, after the
		// teardown is final and before exec.
		releaseExtenderCarriersForSuccessor()
		err := execInPlaceFunc(exe, args, cleanEnv)
		releaseRefusals()
		if err != nil {
			hotswapLog("CRITICAL [hotswap] syscall.Exec failed: %v\n", err)
			critLogBounded(exitLogWait, "FATAL: syscall.Exec failed during hotswap: %v", err)
			captureIncidentBundle(incidentTriggerRestart, "syscall.Exec failed during hotswap: "+err.Error(), nil)
			exitAfterTeardown(1)
			return fmt.Errorf("syscall.Exec: %w", err)
		}
		return nil
	}

	// Standard Unix Branch (Host / systemd): Baton handoff to child
	// Pre-check systemd notify capability: if running under systemd, NOTIFY_SOCKET is required to update MainPID (F-2)
	if os.Getenv("INVOCATION_ID") != "" && os.Getenv("NOTIFY_SOCKET") == "" {
		msg := "zero-downtime hotswap unavailable: the provider's systemd unit is Type=simple (NOTIFY_SOCKET not set), so MainPID cannot be handed to a new process; `urnet-tools update` migrates the unit to Type=notify, after which updates can hot swap"
		hotswapLog("❌ [hotswap] %s\n", msg)
		session.Kill()
		return fmt.Errorf("%s: %w", msg, ErrNoNotifySocket)
	}

	// Every abort check has passed: commit the handoff — record it and
	// flush BEFORE the takeover message so the successor's post-ACK merge
	// reads a disk that already contains this event.
	recordHotSwapAndFlush()

	if err := handoffBatonSendTakeover(session, parentPID, childPID); err != nil {
		return err
	}

	retireSystemdProxyStatus()

	// Yield the live coordinator session: the candidate has confirmed
	// active takeover, so there is no window where neither process holds it.
	yieldCoordinatorSession()
	// Same reason as the Windows baton: the candidate catches up before this
	// drain ends, so its totals have to be on disk at the yield.
	flushMetricsCounters()

	// Update systemd service manager with new MainPID (if running under systemd)
	mainPIDNotified := true
	if os.Getenv("INVOCATION_ID") != "" || os.Getenv("NOTIFY_SOCKET") != "" {
		if err := notifySystemdMainPID(childPID); err != nil {
			mainPIDNotified = false
			if errors.Is(err, ErrNoNotifySocket) {
				hotswapLog("⚠️ [hotswap] Running under systemd without Type=notify (NOTIFY_SOCKET unset). MainPID update skipped.\n")
			} else {
				hotswapLog("⚠️ [hotswap] systemd notify: %v\n", err)
			}
		} else {
			hotswapLog("⚡ [hotswap] systemd updated: MAINPID=%d\n", childPID)
		}
	}

	handoffDrainParent(ctx, cancel, session, parentPID, mainPIDNotified)
	return nil
}

// hotSwapStopKey carries the stop check for a handoff. The run's inner
// context is also cancelled by the handoff's own slot yield, so the handoff
// cannot use it to tell an operator stop from its own teardown.
type hotSwapStopKey struct{}

type hotSwapStopReason struct {
	signalCtx         context.Context
	shutdownRequested *atomic.Bool
}

func withHotSwapStop(ctx context.Context, signalCtx context.Context, shutdownRequested *atomic.Bool) context.Context {
	if signalCtx == nil && shutdownRequested == nil {
		return ctx
	}
	return context.WithValue(ctx, hotSwapStopKey{}, hotSwapStopReason{signalCtx: signalCtx, shutdownRequested: shutdownRequested})
}

func hotSwapStopRequested(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if stop, ok := ctx.Value(hotSwapStopKey{}).(hotSwapStopReason); ok {
		return (stop.signalCtx != nil && stop.signalCtx.Err() != nil) ||
			(stop.shutdownRequested != nil && stop.shutdownRequested.Load())
	}
	return ctx.Err() != nil
}

// hotSwapHandoff is the single entry point for the parent-side handoff, used by
// both triggers: SIGUSR2 (hotswap_unix.go) and the control socket's `hotswap`
// command.
//
// A panic in the handoff ends the process, non-zero. The handoff has a commit
// point — yieldCoordinatorSession, after which the coordinator session is
// yielded, the control socket quiesced and metrics persistence stopped — and a
// panic past it would otherwise leave a parent that looks alive but serves
// nothing, and never exits, while the candidate may already own traffic. That
// is what the bare SIGUSR2 goroutine did before there was a barrier (the panic
// unwound the process), and it is what the supervisor restarts from. Recovering
// here instead of crashing keeps the reason: the panic and its stack, and a line
// in events.log for the exit. Before the commit point the same reasoning is
// weaker but the process is mid-handoff with a spawned candidate and a partially
// yielded run; a restart from a known-good state is the only safe recovery, and
// a panic (as opposed to the handoff's own abort paths, which return errors) is
// a bug, not an expected abort.
func hotSwapHandoff(ctx context.Context, cancel context.CancelFunc, opts docopt.Opts) error {
	defer func() {
		if cause := recover(); cause != nil {
			reportRecoveredPanic("hotswap-handoff", cause)
			critLog("FATAL: hotswap handoff panicked; exiting non-zero for supervisor restart: %v", cause)
			exitFunc(1)
		}
	}()
	return runHotSwapParentHandoffFunc(ctx, cancel, opts)
}

// candidateAckOnce makes the successor ACK the parent exactly once: the ack is
// sent by whichever slot first proves the takeover real, and the continuation
// it triggers (control socket rebind, audit merge, signal listener) must run
// once for the process.
var candidateAckOnce sync.Once

// waitForControlSocketRelease blocks until the control socket path stops
// answering, i.e. the retiring parent has quiesced it at the commit point. The
// successor cannot bind its own socket before that. A path that never answered
// (parent already gone, or a socket this process never bound) returns
// immediately; the timeout is a backstop so a wedged parent cannot hold the
// successor's takeover forever.
func waitForControlSocketRelease(timeout time.Duration) {
	path, err := controlSocketPath()
	if err != nil {
		return
	}
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.Dial("unix", path)
		if err != nil {
			return
		}
		conn.Close()
		if time.Now().After(deadline) {
			tlog("[control] timed out waiting for parent to release control socket after takeover; proceeding anyway\n")
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// hotSwapControlSocketOwner owns the process's control socket across a
// handoff. The parent binds it at startup and quiesces it at the commit point;
// a spawned candidate binds it only once the parent's is gone, from its
// takeover continuation. finish stops whatever this process still owns, in
// whichever role it ended up in.
type hotSwapControlSocketOwner struct {
	mu       sync.Mutex
	ctx      context.Context
	state    *controlState
	closer   func()
	unreg    func()
	finished bool
}

// controlSocketBoundHook is nil in production. Tests set it to act in the gap
// between the control socket accepting and the listen-time queue merge, which
// is where a socket mutation used to overtake the queued backlog.
var controlSocketBoundHook func(path string)

// start binds the control socket if this process does not own one yet and
// installs the handoff's quiesce hook and coordinator closer for it.
func (o *hotSwapControlSocketOwner) start() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closer != nil {
		return nil
	}
	if o.finished || o.ctx.Err() != nil {
		return errors.New("control socket owner is finished")
	}
	// Hold socket mutations back from before the listener binds until the
	// listen-time merge and its live effects are done. A set or clear served
	// in that gap is acknowledged and persisted, and the merge would then
	// apply an older queued op on top of it.
	releaseMutations := o.state.holdMutations()
	defer releaseMutations()
	afterBind := func() {
		applyMergedControlOverrideEffects(mergePendingControlOverrides(o.state))
		// The socket is ours now: this process owns the settings again, so a
		// takeover candidate stops following the files and applies the
		// connection policy as the owner (recovery from the state, region
		// from the files).
		applyConnectionPolicy(o.state, false)
	}
	cleanup, bound, err := startControlSocketHookedBound(o.ctx, o.state, o.state.holdMutations, afterBind)
	if err != nil {
		return err
	}
	o.closer = cleanup
	if controlSocketBoundHook != nil {
		if path, perr := controlSocketPath(); perr == nil {
			controlSocketBoundHook(path)
		}
	}
	// A command can arrive after the startup merge consumed the queue but
	// before this listener bound: urnet-tools then finds no socket, queues the
	// op and reports success, and a running provider reads the queue only at
	// start. Read it again now that the socket answers, under the same lock and
	// with the same validation as the startup merge, and apply each op's live
	// part exactly as the socket's own set/clear would: the startup replay
	// (applyStartupMemoryTuning, replayH3ModeAtStartup and the rest) already ran
	// and does not repeat, so an op merged now has no other consumer.
	// Without the bind (another process still holds the path, e.g. a parent
	// whose takeover socket is delayed), the binder's retry runs this once the
	// socket does answer; until then the queue and the shared policy stand.
	if bound {
		afterBind()
	}
	// The hotswap commit point quiesces (closes) this socket so no command
	// accepted after the audit flush can be lost in the parent's memory. The
	// wrapper nils the closure on the way out, so a later graceful exit cannot
	// clean up again and delete a successor's freshly bound socket.
	setQuiesceHook(func() {
		// The retiring process may no longer see a withdrawal: recovery ends
		// and the region follows the files, so the successor's choice counts.
		o.state.setHandoff(true)
		o.quiesce()
	})
	o.unreg = RegisterCoordinatorCloser(func() { o.quiesce() })
	return nil
}

// listening reports whether this process currently holds the control socket.
func (o *hotSwapControlSocketOwner) listening() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.closer != nil
}

// quiesce closes this process's control socket once, if it still owns one.
func (o *hotSwapControlSocketOwner) quiesce() {
	o.mu.Lock()
	defer o.mu.Unlock()
	closer := o.closer
	o.closer = nil
	unreg := o.unreg
	o.unreg = nil
	if closer != nil {
		closer()
	}
	if unreg != nil {
		unreg()
	}
}

// finish releases whatever this process still owns at run exit. A handoff may
// have moved the socket to the successor already, in which case there is
// nothing left to close.
func (o *hotSwapControlSocketOwner) finish() {
	o.mu.Lock()
	o.finished = true
	unreg := o.unreg
	o.unreg = nil
	o.mu.Unlock()
	if unreg != nil {
		unreg()
	}
	o.quiesce()
	setQuiesceHook(nil)
	forceControlAuditPersist()
}

// hotSwapTakeoverCandidate runs the successor's side of a completed handoff as
// soon as its first slot proves the takeover real. It mirrors the v33
// provider's candidate continuation (provider/provide.go): ACK the parent so it
// may yield and drain, wait for the parent's control socket to be released,
// pull the parent's final audit entries into this process's ring, rebind
// /metrics, bind this process's own control socket, and take over the SIGNAL
// and control-socket handoff triggers.
//
// The parent keeps the socket and the audit file until its commit point, which
// precedes its drain, so nothing here may run before the ACK.
func (self providerRunSettings) hotSwapTakeoverCandidate(ctx context.Context, cancel context.CancelFunc, controlSocket *hotSwapControlSocketOwner) {
	if self.hotSwapIPC != nil {
		_ = runHotSwapChildAck(self.hotSwapIPC) // fire-and-forget IPC ack
		_ = self.hotSwapIPC.Close()
	}

	waitForControlSocketRelease(HotSwapAckTimeout + 15*time.Second)

	// Reload persisted control state now, not the snapshot loaded at candidate
	// spawn time: the parent still owned provider_state.json and could accept
	// a set for the whole pre-flight and drain window. Adopt the reloaded
	// values, metadata, receipts, superseded records and unknown-key
	// passthrough in place so concurrent readers of globalControlState keep
	// the same pointer. The queue is left to controlSocket.start below, which
	// merges it and runs each op's live effect exactly as on a normal start.
	// Each live key whose value moved while this process was only a candidate
	// gets its normal live effect here: the startup replays ran before the
	// slots started and must not run again on a running provider.
	before := globalControlState.snapshotValues()
	carrierChanged := false
	if reloaded, err := loadControlState(); err != nil {
		tlog("[control] candidate failed to reload provider_state.json on takeover, keeping pre-flight snapshot: %s\n", err)
	} else {
		snap := reloaded.snapshotValues()
		globalControlState.replaceAllWithMetaAndClaims(
			snap.values, snap.meta, snap.claims, snap.superseded, snap.supersededKeys,
			snap.passthroughValues, snap.passthroughMeta,
		)
		carrierChanged = applyLiveControlChangesOnTakeover(before.values, snap.values)
	}

	// The parent flushed its final audit entries before the takeover message;
	// this ring was loaded at spawn time and predates that write, so pull them
	// in now. Without this the handoff event and the last control-socket
	// commands would exist only on disk and be dropped by the next persist.
	mergeAuditRingFromDisk()
	// The parent persists again at the end of its drain, from a ring without
	// our entries. Re-merge and persist once that is over so a crash soon after
	// takeover cannot lose our start entry.
	goSafe("hotswap-audit-reconcile", func() {
		reconcileAuditRingAfterHandoff(ctx, HotSwapDrainTimeout+auditReconcileGrace)
	})
	// The IPv6 verdicts take the same two steps: merge the parent's file and
	// become its writer now, and merge once more after the parent's drain.
	goSafe("hotswap-v6-ledger", func() {
		takeOverV6LedgerAfterHandoff(ctx, HotSwapDrainTimeout+auditReconcileGrace)
	})

	// Rebind /metrics: the candidate skipped the startup bind because the
	// parent still held the address, and the parent releases its listener at
	// the handoff commit point. Mirrors the v33 continuation's order -- after
	// the audit merge, before the control socket -- so the socket and audit
	// handoff steps keep their sequence.
	startMetricsAfterTakeover(globalControlState)
	initializeLifetimeStores()
	// The parent writes the counter store once more at the end of its drain,
	// which is after this takeover, so the same window the audit re-merge uses
	// is when those final totals become readable.
	goSafe("hotswap-metrics-catchup", func() {
		catchUpMetricsCountersAfterDrain(ctx)
	})

	// This process is now the provider: bind the socket the parent quiesced,
	// and answer SIGUSR2 (and the control socket's hotswap command) ourselves.
	if err := controlSocket.start(); err != nil {
		tlog("[control] candidate failed to start control socket on takeover: %s\n", err)
		// Do not carry the parent's socket closer into the hotswap commit
		// point: this process never bound that socket.
		setQuiesceHook(nil)
	} else {
		// Takeover is complete and this process owns the socket: stamp
		// it so the version reply proves the handoff to update
		// verification.
		markHotSwapTakeover()
	}
	if carrierChanged {
		// A carrier restart drains roles and binds sockets, so it waits until
		// the control socket is bound and answering instead of holding the
		// takeover there.
		if err := globalExtenderToggle.restartCarriersIfChanged(); err != nil {
			tlog("⚠️ [control] carrier live apply failed: %s\n", err)
		}
	}
	startHotSwapSignalListener(ctx, cancel, self.opts)
	setHotSwapTrigger(func() error {
		return hotSwapHandoff(ctx, cancel, self.opts)
	})
	// The parent moved MAINPID to this process; it is now the unit's main
	// process and has finished starting. READY is idempotent for a unit that
	// is already active.
	announceStartupComplete()
}

// applyLiveControlChangesOnTakeover runs the live effect of every live-applied
// control key whose value moved between the candidate's spawn snapshot and the
// reloaded state. It returns whether an extender carrier key changed, so the
// caller can restart the carriers once the control socket is bound. metrics
// and metrics_listen are skipped because startMetricsAfterTakeover reads the
// reloaded state immediately after.
func applyLiveControlChangesOnTakeover(before, after map[string]string) (carrierChanged bool) {
	keys := make([]string, 0, len(controlLiveEffectKeys))
	for key := range controlLiveEffectKeys {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key == "metrics" || key == "metrics_listen" {
			continue
		}
		oldValue, hadOld := before[key]
		newValue, hasNew := after[key]
		if hadOld == hasNew && (!hadOld || oldValue == newValue) {
			continue
		}
		var err error
		if !hasNew {
			if carrierChangeOnClear(key, oldValue, hadOld) {
				carrierChanged = true
			}
			err = applyControlLiveDefault(key)
		} else {
			if carrierChangeOnSet(key, newValue, oldValue, hadOld) {
				carrierChanged = true
			}
			err = applyControlLiveSideEffect(key, newValue)
		}
		if err != nil {
			tlog("⚠️ [control] takeover live apply failed for %s, takes effect on restart: %s\n", key, err)
		}
	}
	return carrierChanged
}

// ResetHotSwapStateForTest resets draining state and closers for test isolation.
func ResetHotSwapStateForTest() {
	isHotSwapDraining.Store(false)
	ClearCoordinatorClosers()
	candidateAckOnce = sync.Once{}
	hotSwapDrainMu.Lock()
	hotSwapDrainDone = nil
	hotSwapDrainMu.Unlock()
}

// hotswapStateDir returns the miner's state dir (URNETWORK_STATE_DIR
// honoured), or "" when it cannot be resolved.
func hotswapStateDir() string {
	dir, err := providerStateDir()
	if err != nil || dir == "" {
		return ""
	}
	return dir
}

// readHotswapDeclinesFromDisk reads the hotswap decline/success counters
// that the urnet-tools CLI writes to <stateDir>/.hotswap_declines.json.
// Returns nil when the file is absent or unreadable.
func readHotswapDeclinesFromDisk() map[string]int64 {
	stateDir := hotswapStateDir()
	if stateDir == "" {
		return nil
	}
	path := filepath.Join(stateDir, ".hotswap_declines.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var dc struct {
		Counts map[string]int64 `json:"counts"`
	}
	if err := json.Unmarshal(data, &dc); err != nil || dc.Counts == nil {
		return nil
	}
	return dc.Counts
}

// parseJWTExpiryTime extracts the exp claim from a JWT without signature
// verification. This is intentional: the JWTs parsed here are read from local
// disk and are used only for hotswap timing diagnostics, not for authorization.
// DO NOT reuse this function on network-supplied JWTs where signature
// verification is required (M9 security note).
func parseJWTExpiryTime(byJwt string) *time.Time {
	parser := gojwt.NewParser()
	tok, _, err := parser.ParseUnverified(byJwt, gojwt.MapClaims{})
	if err != nil {
		return nil
	}
	claims, ok := tok.Claims.(gojwt.MapClaims)
	if !ok {
		return nil
	}
	exp, ok := claims["exp"].(float64)
	if !ok {
		return nil
	}
	t := time.Unix(int64(exp), 0)
	return &t
}

func hotswapLog(format string, args ...any) {
	fmt.Printf("%s "+format, append([]any{time.Now().Format("0102 15:04:05")}, args...)...)
}
