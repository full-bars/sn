package miner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// shortenHotSwapFinalFlush shortens the bounded final-flush retry so a test
// reaches the budget in milliseconds instead of a production interval.
func shortenHotSwapFinalFlush(t *testing.T, budget time.Duration) {
	t.Helper()
	origRetry, origBudget, origWait := hotSwapFinalFlushRetry, hotSwapDeadCandidateFlushBudget, hotSwapSupervisorWait
	hotSwapSupervisorWait = 200 * time.Millisecond
	hotSwapFinalFlushRetry = 5 * time.Millisecond
	hotSwapDeadCandidateFlushBudget = budget
	t.Cleanup(func() {
		hotSwapFinalFlushRetry, hotSwapDeadCandidateFlushBudget, hotSwapSupervisorWait = origRetry, origBudget, origWait
	})
}

// failHandoffPersistence makes both final flush paths fail until allow is set,
// and returns the number of journal write attempts seen.
func failHandoffPersistence(t *testing.T, allow *atomic.Bool) *atomic.Int32 {
	t.Helper()
	attempts := &atomic.Int32{}
	origOpen, origClientOpen, origRename := lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename
	t.Cleanup(func() {
		lifetimeStore.openStore, uniqueClients.openStore, providerStoreDurableRename = origOpen, origClientOpen, origRename
	})
	lifetimeStore.openStore = func() (*providerStore, error) {
		if !allow.Load() {
			return nil, errors.New("store unavailable")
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
	return attempts
}

// drainDeadCandidate starts a drain whose candidate has already exited and
// returns the exit-code channel and the drain's completion latch. Its cleanup
// releases persistence and joins the drain, so a regression fails the test
// instead of leaving a retrying goroutine behind for the next one.
func drainDeadCandidate(t *testing.T, allow *atomic.Bool) (<-chan int, <-chan struct{}) {
	t.Helper()
	exits := make(chan error, 1)
	exits <- errors.New("candidate exited")
	origMonitor := monitorCandidateExitFunc
	monitorCandidateExitFunc = func(string, func() error) <-chan error { return exits }
	t.Cleanup(func() { monitorCandidateExitFunc = origMonitor })

	origExit := exitFunc
	t.Cleanup(func() { exitFunc = origExit })
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the dead candidate is already visible; skip the drain window
	done := handoffDrainParent(ctx, func() {}, &HotswapParentSession{childCmd: &exec.Cmd{}}, os.Getpid(), true)
	t.Cleanup(func() {
		allow.Store(true)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			// Restoring the hooks under a running drain would let it call
			// the real exit, so wait. The test timeout bounds this.
			t.Errorf("the drain goroutine did not finish in time")
			<-done
		}
	})
	return exited, done
}

// The drain has already yielded the coordinator session, so a dead candidate
// plus a persistence layer that never recovers used to leave the parent
// retrying forever: nothing served and no supervisor restart ever came. The
// retry is bounded, and the give-up line says how much was not saved.
func TestHandoffDrainParentGivesUpOnDeadCandidateWhenPersistenceNeverRecovers(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetRetentionEventWriterForTest(t)
	ResetHotSwapStateForTest()
	t.Cleanup(ResetHotSwapStateForTest)
	shortenLifetimeHandoffFlush(t)
	shortenHotSwapFinalFlush(t, 200*time.Millisecond)
	lifetimeStore.initialize()
	uniqueClients.initialize()
	lifetimeStore.AddTraffic(500, 1200)
	uniqueClients.Observe("dead-candidate-client", time.Now())

	var errorFlushes atomic.Int32
	origErrorFlush := flushErrorsOnAbandon
	flushErrorsOnAbandon = func() { errorFlushes.Add(1) }
	t.Cleanup(func() { flushErrorsOnAbandon = origErrorFlush })

	var allow atomic.Bool
	failHandoffPersistence(t, &allow)
	console := captureStdout(t, func() {
		exited, _ := drainDeadCandidate(t, &allow)
		select {
		case code := <-exited:
			if code != 1 {
				t.Errorf("exit code = %d, want 1 so the service manager restarts", code)
			}
		case <-time.After(5 * time.Second):
			t.Error("the parent retried a failing final flush forever with nothing serving")
		}
	})
	// A full disk can lose the events.log line, so the console says it too.
	if !strings.Contains(console, "500 billable bytes") {
		t.Fatalf("the console did not report the unsaved counts, got: %s", console)
	}
	if errorFlushes.Load() != 1 {
		t.Fatalf("error counts flushed %d times before giving up, want 1", errorFlushes.Load())
	}

	logPath, err := critLogPath()
	if err != nil {
		t.Fatalf("resolve the critical log: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read the critical log: %v", err)
	}
	line := string(raw)
	for _, want := range []string{"giving up with", "500 billable bytes", "1200 moved bytes", "1 client records not saved"} {
		if !strings.Contains(line, want) {
			t.Fatalf("give-up line is missing %q, got: %s", want, line)
		}
	}
}

// A candidate that dies during the retries turns the unbounded retry into a
// bounded one at that moment: it used to keep retrying forever too.
func TestHandoffDrainParentBoundsRetriesWhenTheCandidateDiesDuringThem(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetRetentionEventWriterForTest(t)
	ResetHotSwapStateForTest()
	t.Cleanup(ResetHotSwapStateForTest)
	shortenLifetimeHandoffFlush(t)
	shortenHotSwapFinalFlush(t, 200*time.Millisecond)
	lifetimeStore.initialize()
	uniqueClients.initialize()
	lifetimeStore.AddTraffic(500, 1200)

	// The candidate is alive when the drain starts and exits later, on this
	// test's cue.
	exits := make(chan error, 1)
	origMonitor := monitorCandidateExitFunc
	monitorCandidateExitFunc = func(string, func() error) <-chan error { return exits }
	t.Cleanup(func() { monitorCandidateExitFunc = origMonitor })

	origExit := exitFunc
	t.Cleanup(func() { exitFunc = origExit })
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }

	var allow atomic.Bool
	attempts := failHandoffPersistence(t, &allow)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := handoffDrainParent(ctx, func() {}, &HotswapParentSession{childCmd: &exec.Cmd{}}, os.Getpid(), true)
	t.Cleanup(func() {
		allow.Store(true)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			// Restoring the hooks under a running drain would let it call
			// the real exit, so wait. The test timeout bounds this.
			t.Errorf("the drain goroutine did not finish in time")
			<-done
		}
	})

	deadline := time.After(5 * time.Second)
	for attempts.Load() == 0 {
		select {
		case <-deadline:
			allow.Store(true)
			t.Fatal("the final flush did not start retrying")
		case <-time.After(2 * time.Millisecond):
		}
	}
	exits <- errors.New("candidate exited")

	select {
	case code := <-exited:
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 so the service manager restarts", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the parent retried a failing final flush forever after the candidate died")
	}
}

// Recovery inside the budget must keep everything the parent had. The exit
// stays the one a dead candidate always produced.
func TestHandoffDrainParentSavesWhenPersistenceRecoversInsideTheDeadCandidateBudget(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetRetentionEventWriterForTest(t)
	ResetHotSwapStateForTest()
	t.Cleanup(ResetHotSwapStateForTest)
	shortenLifetimeHandoffFlush(t)
	shortenHotSwapFinalFlush(t, 5*time.Second)
	lifetimeStore.initialize()
	uniqueClients.initialize()
	lifetimeStore.AddTraffic(500, 1200)
	uniqueClients.Observe("recovered-client", time.Now())

	var allow atomic.Bool
	attempts := failHandoffPersistence(t, &allow)
	exited, done := drainDeadCandidate(t, &allow)

	deadline := time.After(5 * time.Second)
	for attempts.Load() == 0 {
		select {
		case <-deadline:
			allow.Store(true)
			t.Fatal("the final flush never failed once")
		case <-time.After(2 * time.Millisecond):
		}
	}
	// The store comes back well inside the budget.
	allow.Store(true)

	select {
	case code := <-exited:
		if code != 1 {
			t.Fatalf("exit code = %d, want the dead-candidate exit 1", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain never exited after persistence recovered")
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
	if logPath, err := critLogPath(); err == nil {
		if raw, rerr := os.ReadFile(logPath); rerr == nil && strings.Contains(string(raw), "giving up with") {
			t.Fatalf("the drain gave up although persistence recovered inside the budget: %s", raw)
		}
	}
}

// A healthy successor keeps serving through the retries, so the retry stays
// unbounded: the budget must not end a drain that still has a serving process.
func TestHandoffDrainParentKeepsRetryingWhileTheSuccessorServes(t *testing.T) {
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetRetentionEventWriterForTest(t)
	ResetHotSwapStateForTest()
	t.Cleanup(ResetHotSwapStateForTest)
	shortenLifetimeHandoffFlush(t)
	// Far shorter than the failure window below: only the dead-candidate
	// guard keeps this drain alive past it.
	shortenHotSwapFinalFlush(t, 40*time.Millisecond)
	lifetimeStore.initialize()
	uniqueClients.initialize()
	lifetimeStore.AddTraffic(500, 1200)
	uniqueClients.Observe("successor-client", time.Now())

	var allow atomic.Bool
	attempts := failHandoffPersistence(t, &allow)

	origExit := exitFunc
	t.Cleanup(func() { exitFunc = origExit })
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }

	// No child command: nothing has died, so the successor keeps serving.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := handoffDrainParent(ctx, func() {}, &HotswapParentSession{}, os.Getpid(), true)
	t.Cleanup(func() {
		allow.Store(true)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			// Restoring the hooks under a running drain would let it call
			// the real exit, so wait. The test timeout bounds this.
			t.Errorf("the drain goroutine did not finish in time")
			<-done
		}
	})

	deadline := time.After(5 * time.Second)
	for attempts.Load() == 0 {
		select {
		case <-deadline:
			allow.Store(true)
			t.Fatal("the final flush never failed once")
		case <-time.After(2 * time.Millisecond):
		}
	}
	select {
	case code := <-exited:
		allow.Store(true)
		t.Fatalf("the parent exited %d while a candidate was still serving", code)
	case <-time.After(300 * time.Millisecond):
	}

	allow.Store(true)
	select {
	case code := <-exited:
		if code != 0 {
			t.Fatalf("exit code = %d, want the clean exit of a healthy handoff", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain never exited after persistence recovered")
	}
	<-done

	reloaded := loadLifetimeMetrics(lifetimeMetricsPath())
	reloaded.initialize()
	if bill, moved := reloaded.TrafficTotals(); bill != 500 || moved != 1200 {
		t.Fatalf("persisted traffic = %d/%d, want 500/1200", bill, moved)
	}
}

// drainWithExitedCandidate starts a drain whose candidate has already ended
// with result, with the serving check answered by serving, and persistence
// failing until allow is set.
func drainWithExitedCandidate(t *testing.T, result error, serving *atomic.Bool, setup ...func()) (<-chan int, *atomic.Bool) {
	t.Helper()
	testExtenderState(t)
	resetLifetimeFoldState(t)
	resetRetentionEventWriterForTest(t)
	ResetHotSwapStateForTest()
	t.Cleanup(ResetHotSwapStateForTest)
	shortenLifetimeHandoffFlush(t)
	shortenHotSwapFinalFlush(t, 100*time.Millisecond)
	lifetimeStore.initialize()
	uniqueClients.initialize()
	lifetimeStore.AddTraffic(500, 1200)

	exits := make(chan error, 1)
	exits <- result
	origMonitor := monitorCandidateExitFunc
	monitorCandidateExitFunc = func(string, func() error) <-chan error { return exits }
	t.Cleanup(func() { monitorCandidateExitFunc = origMonitor })

	origServing := successorServingFunc
	successorServingFunc = serving.Load
	t.Cleanup(func() { successorServingFunc = origServing })

	origExit := exitFunc
	t.Cleanup(func() { exitFunc = origExit })
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }

	allow := &atomic.Bool{}
	failHandoffPersistence(t, allow)
	for _, prepare := range setup {
		prepare()
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := handoffDrainParent(ctx, func() {}, &HotswapParentSession{childCmd: &exec.Cmd{}}, os.Getpid(), true)
	t.Cleanup(func() {
		allow.Store(true)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			// Restoring the hooks under a running drain would let it call
			// the real exit, so wait. The test timeout bounds this.
			t.Errorf("the drain goroutine did not finish in time")
			<-done
		}
	})
	return exited, allow
}

func requireStillRetrying(t *testing.T, exited <-chan int) {
	t.Helper()
	select {
	case code := <-exited:
		t.Fatalf("the parent gave up with code %d while another process was serving", code)
	case <-time.After(500 * time.Millisecond):
	}
}

func requireExit(t *testing.T, exited <-chan int, why string) {
	t.Helper()
	select {
	case code := <-exited:
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal(why)
	}
}

// A candidate stopped on purpose exits cleanly and leaves nothing serving.
func TestHandoffDrainParentGivesUpAfterACleanExitWhenNothingServes(t *testing.T) {
	var serving atomic.Bool
	exited, _ := drainWithExitedCandidate(t, nil, &serving)
	requireExit(t, exited, "the parent retried forever with nothing serving")
}

// A candidate that handed over and then failed or exited leaves a later
// process serving. The parent keeps its totals and keeps retrying.
func TestHandoffDrainParentKeepsRetryingWhileAnotherProcessServes(t *testing.T) {
	for name, result := range map[string]error{"clean": nil, "failed": errors.New("candidate exited")} {
		t.Run(name, func(t *testing.T) {
			var serving atomic.Bool
			serving.Store(true)
			exited, allow := drainWithExitedCandidate(t, result, &serving)
			requireStillRetrying(t, exited)
			allow.Store(true)
			requireExit(t, exited, "the parent did not finish once persistence recovered")
			if billed, moved, _ := handoffLifetimeBacklog(); billed != 0 || moved != 0 {
				t.Fatalf("backlog left behind: billed=%d moved=%d", billed, moved)
			}
		})
	}
}

// The budget starts when the serving process goes away.
func TestHandoffDrainParentStartsTheBudgetWhenTheServingProcessStops(t *testing.T) {
	var serving atomic.Bool
	serving.Store(true)
	exited, _ := drainWithExitedCandidate(t, nil, &serving)
	requireStillRetrying(t, exited)
	serving.Store(false)
	requireExit(t, exited, "the parent retried forever after the serving process stopped")
}

// The real check: no listener means nothing serves, and a listener that
// answers as a provider means something does.
// An answer from our own listener says nothing about anyone else.
func TestSuccessorServingIgnoresOurOwnListener(t *testing.T) {
	prev := getActiveHotSwapControlSocket()
	t.Cleanup(func() { setActiveHotSwapControlSocket(prev) })
	setActiveHotSwapControlSocket(&hotSwapControlSocketOwner{closer: func() {}})
	if successorServing() {
		t.Fatal("our own listening socket was read as a serving successor")
	}
}

func TestSuccessorServingNeedsAnAnsweringControlSocket(t *testing.T) {
	testExtenderState(t)
	if successorServing() {
		t.Fatal("reported a serving process with no control socket")
	}
	path, err := controlSocketPath()
	if err != nil {
		t.Fatalf("control socket path: %v", err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			bufio.NewReader(conn).ReadString('\n')
			conn.Write([]byte(`{"ok":true}` + "\n"))
			conn.Close()
		}
	}()
	if !successorServing() {
		t.Fatal("an answering control socket was not seen as a serving process")
	}
}

// Giving up means the state disk is failing, so none of the last writes may
// hold the exit: a hung disk would keep the parent alive with nothing serving.
func TestHandoffDrainParentExitsWhenTheLastWritesHang(t *testing.T) {
	release := make(chan struct{})
	finished := make(chan struct{})
	origStop, origBound := stopMetricsOnAbandon, hotSwapAbandonWriteBudget
	t.Cleanup(func() { stopMetricsOnAbandon, hotSwapAbandonWriteBudget = origStop, origBound })
	stopMetricsOnAbandon = func() {
		defer close(finished)
		<-release
	}
	hotSwapAbandonWriteBudget = 100 * time.Millisecond

	var serving atomic.Bool
	exited, _ := drainWithExitedCandidate(t, nil, &serving)
	// Registered last so it runs first: free the hung write before the hooks
	// and state it uses are restored.
	t.Cleanup(func() {
		close(release)
		// Bounded: a drain that never reached the hook must not stop the
		// remaining cleanups.
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
		}
	})
	requireExit(t, exited, "a hung last write kept the parent alive")
}

// hangLifetimeStore makes the final save block the way a hung state disk does.
// Call the result after the drain starts, so its cleanup runs first and frees
// the save before the drain is joined and any hook is restored.
func hangLifetimeStore(t *testing.T) (freeAtCleanup func()) {
	t.Helper()
	release := make(chan struct{})
	orig := lifetimeStore.openStore
	t.Cleanup(func() { lifetimeStore.openStore = orig })
	lifetimeStore.openStore = func() (*providerStore, error) {
		<-release
		return orig()
	}
	return func() {
		t.Cleanup(func() { close(release) })
	}
}

// A save stuck in a write must not keep a parent alive with nothing serving.
func TestHandoffDrainParentExitsWhenTheFinalSaveHangs(t *testing.T) {
	var serving atomic.Bool
	var free func()
	exited, _ := drainWithExitedCandidate(t, nil, &serving, func() { free = hangLifetimeStore(t) })
	free()
	requireExit(t, exited, "a save stuck in a write kept the parent alive with nothing serving")
}

// While another process serves there is no hurry: the parent waits for the save.
func TestHandoffDrainParentWaitsForAHungSaveWhileAnotherProcessServes(t *testing.T) {
	var serving atomic.Bool
	serving.Store(true)
	var free func()
	exited, _ := drainWithExitedCandidate(t, nil, &serving, func() { free = hangLifetimeStore(t) })
	free()
	requireStillRetrying(t, exited)
	serving.Store(false)
	requireExit(t, exited, "the budget did not start when the serving process stopped")
}

// stallUntilCleanup returns a channel that closes when the test ends.
func stallUntilCleanup(t *testing.T) <-chan struct{} {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	return release
}

// The probe dials a socket on the state filesystem, so it can stall with it.
func TestHandoffDrainParentExitsWhenTheProbeStalls(t *testing.T) {
	release := stallUntilCleanup(t)
	var serving atomic.Bool
	exited, _ := drainWithExitedCandidate(t, nil, &serving, func() {
		successorServingFunc = func() bool { <-release; return false }
	})
	requireExit(t, exited, "a stalled probe kept the parent alive")
}

// A stuck console must not hold the exit either.
func TestHandoffDrainParentExitsWhenTheConsoleStalls(t *testing.T) {
	release := stallUntilCleanup(t)
	orig := hotSwapSupervisorLogFunc
	t.Cleanup(func() { hotSwapSupervisorLogFunc = orig })
	hotSwapSupervisorLogFunc = func(string, ...any) { <-release }
	var serving atomic.Bool
	exited, _ := drainWithExitedCandidate(t, nil, &serving)
	requireExit(t, exited, "a stuck console kept the parent alive")
}

// A provider that starts answering while the drain prepares to give up keeps
// the parent's save alive.
func TestHandoffDrainParentLooksAgainBeforeGivingUp(t *testing.T) {
	var serving atomic.Bool
	var built atomic.Int32
	orig := abandonedDrainReportFunc
	t.Cleanup(func() { abandonedDrainReportFunc = orig })
	abandonedDrainReportFunc = func() (string, <-chan struct{}) {
		line, done := orig()
		if built.Add(1) == 1 {
			serving.Store(true)
		}
		return line, done
	}
	exited, allow := drainWithExitedCandidate(t, nil, &serving)
	requireStillRetrying(t, exited)
	allow.Store(true)
	requireExit(t, exited, "the parent did not finish once its save succeeded")
	if billed, moved, clients := handoffLifetimeBacklog(); billed != 0 || moved != 0 || clients != 0 {
		t.Fatalf("the save was dropped: %d billable, %d moved, %d clients left", billed, moved, clients)
	}
}

// A panic in a save is reported with the stack of the save, and ends the drain.
func TestHandoffDrainParentReportsTheStackOfAPanickingSave(t *testing.T) {
	var serving atomic.Bool
	var exited <-chan int
	logged := captureImportantLog(t, func() {
		exited, _ = drainWithExitedCandidate(t, nil, &serving, func() {
			orig := lifetimeStore.openStore
			t.Cleanup(func() { lifetimeStore.openStore = orig })
			var once sync.Once
			lifetimeStore.openStore = func() (*providerStore, error) {
				once.Do(func() { panic("store exploded") })
				return orig()
			}
		})
		requireExit(t, exited, "a panicking save kept the parent alive")
	})
	if !strings.Contains(logged, "store exploded") || !strings.Contains(logged, "saveBeforeParentExit") {
		t.Fatalf("the report lost the panic or the stack of the save, got: %s", logged)
	}
}

// A save that finishes while the drain takes its last look was not lost, so it
// must not be reported as lost.
func TestHandoffDrainParentDoesNotReportASaveThatFinishedDuringTheLastLook(t *testing.T) {
	var built atomic.Bool
	var allow *atomic.Bool
	var ready atomic.Bool
	origReport := abandonedDrainReportFunc
	t.Cleanup(func() { abandonedDrainReportFunc = origReport })
	abandonedDrainReportFunc = func() (string, <-chan struct{}) {
		built.Store(true)
		return origReport()
	}
	var mu sync.Mutex
	var lines []string
	origLog := hotSwapSupervisorLogFunc
	t.Cleanup(func() { hotSwapSupervisorLogFunc = origLog })
	hotSwapSupervisorLogFunc = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	var serving atomic.Bool
	exited, allowed := drainWithExitedCandidate(t, nil, &serving, func() {
		successorServingFunc = func() bool {
			if built.Load() && ready.Load() {
				allow.Store(true)
				// Long enough for the retrying save, short of the probe wait.
				time.Sleep(100 * time.Millisecond)
			}
			return false
		}
	})
	allow = allowed
	ready.Store(true)
	requireExit(t, exited, "the parent did not finish after its save succeeded")
	mu.Lock()
	defer mu.Unlock()
	if all := strings.Join(lines, ""); strings.Contains(all, "FATAL") {
		t.Fatalf("a finished save was reported as lost: %s", all)
	}
}
