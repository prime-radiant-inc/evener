package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/internal/testwait"
)

func newShellTestRig(t *testing.T) (*jobManager, *execenv.LocalExecutionEnvironment) {
	t.Helper()
	jm := newTestJM(t)
	env := &execenv.LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	return jm, env
}

func newFakeClockShellTestRig(t *testing.T) (*jobManager, execenv.StreamingExecutor, *agenttest.FakeClock) {
	t.Helper()
	jm, env := newShellTestRig(t)
	clk := agenttest.NewFakeClock()
	jm.clock = clk
	return jm, env, clk
}

// shellDoneChannel returns the running job's done channel, which
// armFinalizedJob closes only after the owner notification is enqueued, and
// false when the job is no longer in the running map.
func shellDoneChannel(jm *jobManager, jobID string) (<-chan struct{}, bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.running[jobID]
	if run == nil {
		return nil, false
	}
	return run.done, true
}

// waitForShellDone blocks until jobID has finished. Finalization removes the
// job from jm.running before it resolves the stable-delegate receipt, enqueues
// the owner notification and closes done, so absence from the running map is
// not a finish signal: a job that has already left it settles on its shell
// receipt instead.
func waitForShellDone(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	done, live := shellDoneChannel(jm, jobID)
	if !live {
		waitForShellReceiptResolved(t, jm, jobID)
		return
	}

	select {
	case <-done:
	// TRIPWIRE: a finishing job returns immediately, so this only bounds a
	// genuine hang. Sized so a delegate's real work isn't reported as a false
	// hang when CPU-starved under -race on a slow/few-core box.
	case <-time.After(30 * time.Second):
		t.Fatalf("job %s did not finish", jobID)
	}
}

// waitForShellReceiptResolved blocks until the stable-delegate controller holds
// no shell receipt for jobID. The receipt is the one piece of a finishing
// shell's state that outlives its running-map entry: finalization drops it
// after the removal and before it closes done.
func waitForShellReceiptResolved(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	testwait.Until(t, "job "+jobID+" to release its delegate shell receipt", func() bool {
		return !shellReceiptHeld(jm, jobID)
	})
}

// shellReceiptPollHook observes a receipt wait's look at a job, so a test can
// stage the finish that wait is watching for on the wait itself rather than on
// a timing window. Reads and writes are guarded because parallel tests wait on
// shells while it is installed.
var shellReceiptPollHook struct {
	mu   sync.Mutex
	fire func(jobID string)
}

func setShellReceiptPollHook(t *testing.T, fire func(jobID string)) {
	t.Helper()
	shellReceiptPollHook.mu.Lock()
	shellReceiptPollHook.fire = fire
	shellReceiptPollHook.mu.Unlock()
	t.Cleanup(func() {
		shellReceiptPollHook.mu.Lock()
		shellReceiptPollHook.fire = nil
		shellReceiptPollHook.mu.Unlock()
	})
}

// shellReceiptHeld reports whether the stable-delegate controller still holds a
// committed process receipt for jobID. Only a job manager bound to a stable
// delegate parent has a lease, and beginDelegateShellReceipt takes a
// receipt only for a non-empty lease, so root-owned shells never hold one and
// this is always false for them.
func shellReceiptHeld(jm *jobManager, jobID string) bool {
	shellReceiptPollHook.mu.Lock()
	fire := shellReceiptPollHook.fire
	shellReceiptPollHook.mu.Unlock()
	if fire != nil {
		fire(jobID)
	}
	jm.mu.Lock()
	controller := jm.delegateController
	jm.mu.Unlock()
	if controller == nil {
		return false
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	for _, work := range controller.work {
		if work.jobID == jobID {
			return true
		}
	}
	return false
}

func loadShellRecord(t *testing.T, jm *jobManager, jobID string) *jobstore.JobRecord {
	t.Helper()
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load jobs: %v", err)
	}
	rec := recs[jobID]
	if rec == nil {
		t.Fatalf("job %s not found", jobID)
	}
	return rec
}

func assertNoShellJobArtifacts(t *testing.T, jm *jobManager) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(jm.dir, "jobs"))
	if err != nil {
		t.Fatalf("read shell job artifacts: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("foreground shell left job artifacts: %+v", entries)
	}
}

func TestRunShellForegroundEphemeral(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	res := runShell(context.Background(), jm, se, shellArgs{Command: "printf done", BlockTimeoutMS: 5000})
	// Within-bound results carry a settle closure; discard to exercise the
	// ephemeral path and clean up any pre-commit artifacts.
	if res.settle != nil {
		_ = res.settle(false)
	}
	if res.JobID != "" {
		t.Errorf("ephemeral job must have no job_id, got %q", res.JobID)
	}
	if res.Status != string(jobstore.StatusCompleted) || res.RunningInBackground {
		t.Errorf("res = %+v, want completed/foreground", res)
	}
	if len(jm.list(listFilter{})) != 0 {
		t.Errorf("ephemeral job must not appear in job_list")
	}
	assertNoShellJobArtifacts(t, jm)
}

func TestRunShellForegroundEphemeralReturnsFullOutput(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	res := runShell(context.Background(), jm, se, shellArgs{
		Command:        "head -c 70000 </dev/zero | tr '\\0' 'x'",
		BlockTimeoutMS: 5000,
	})
	if res.Status != string(jobstore.StatusCompleted) || res.RunningInBackground {
		t.Fatalf("res = %+v, want completed/foreground", res)
	}
	if got := len(res.Output); got != 70000 {
		t.Fatalf("output len = %d, want full 70000-byte foreground output", got)
	}
	if res.Truncated {
		t.Fatalf("truncated = true, want false for full foreground output")
	}
	if len(jm.list(listFilter{})) != 0 {
		t.Errorf("ephemeral job must not appear in job_list")
	}
}

func TestRunShellPipelineExitStatus(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pipeline status contract is for the POSIX shell path")
	}

	tests := []struct {
		name       string
		command    string
		wantStatus string
		wantExit   int
	}{
		{name: "failure in first stage is reported", command: "false | tail -1", wantStatus: string(jobstore.StatusCommandExitedNonzero), wantExit: 1},
		{name: "successful pipeline remains successful", command: "printf 'ok\\n' | tail -1", wantStatus: string(jobstore.StatusCompleted), wantExit: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jm, se := newShellTestRig(t)
			res := runShell(context.Background(), jm, se, shellArgs{Command: tt.command, BlockTimeoutMS: 5000})
			if res.settle != nil {
				if jobID := res.settle(false); jobID != "" {
					t.Fatalf("discarded foreground shell returned job_id %q", jobID)
				}
			}
			if res.Status != tt.wantStatus {
				t.Fatalf("status = %q, want %q (result: %+v)", res.Status, tt.wantStatus, res)
			}
			if res.ExitCode == nil {
				t.Fatalf("exit code is nil (result: %+v)", res)
			}
			if *res.ExitCode != tt.wantExit {
				t.Fatalf("exit code = %d, want %d (result: %+v)", *res.ExitCode, tt.wantExit, res)
			}
		})
	}
}

func TestRunShellSignalKilledReportsSignalOutcome(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("signal outcome contract is for the POSIX shell path")
	}
	jm, se := newShellTestRig(t)
	res := runShell(context.Background(), jm, se, shellArgs{Command: "kill -KILL $$", BlockTimeoutMS: 5000})
	if res.settle != nil {
		if jobID := res.settle(false); jobID != "" {
			t.Fatalf("discarded foreground shell returned job_id %q", jobID)
		}
	}
	if res.Status != string(jobstore.StatusCommandKilled) || res.Reason != "killed_by_signal: SIGKILL" {
		t.Fatalf("res = %+v, want command_killed/killed_by_signal: SIGKILL", res)
	}
	if res.ExitCode == nil || *res.ExitCode != -1 {
		t.Fatalf("exit code = %v, want -1 for a signal-killed process", res.ExitCode)
	}
}

func TestRunShellBackgroundSignalKilledPersistsSignalOutcome(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("signal outcome contract is for the POSIX shell path")
	}
	jm, se := newShellTestRig(t)
	res := runShell(context.Background(), jm, se, shellArgs{Command: "kill -KILL $$", Background: true})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want a background job", res)
	}
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCommandKilled || rec.Reason != "killed_by_signal: SIGKILL" {
		t.Fatalf("record = %+v, want command_killed/killed_by_signal: SIGKILL", rec)
	}
	if rec.ExitCode == nil || *rec.ExitCode != -1 {
		t.Fatalf("record exit code = %v, want -1 for a signal-killed process", rec.ExitCode)
	}
}

// The terminal decision splits the command's outcome from the job system's:
// a reaped process that exited nonzero is a COMMAND failure (the job ran it
// fine — the three-way split of tool-call-failed / job-failed / job-ran-a-
// command-that-failed), a signalled process is a COMMAND kill, and only
// supervision failures remain job failures.
func TestShellTerminalDecisionSplitsCommandOutcomeFromJobFailure(t *testing.T) {
	t.Parallel()
	waitErr := errors.New("wait failed")
	tests := []struct {
		name       string
		exitCode   int
		signalName string
		timedOut   bool
		waitErr    error
		wantStatus jobstore.Status
		wantReason string
	}{
		{
			name:       "clean exit",
			exitCode:   0,
			wantStatus: jobstore.StatusCompleted,
			wantReason: "exit_zero",
		},
		{
			name:       "command exited nonzero",
			exitCode:   7,
			wantStatus: jobstore.StatusCommandExitedNonzero,
			wantReason: "exit_nonzero",
		},
		{
			name:       "command killed by named signal",
			exitCode:   -9,
			signalName: "SIGKILL",
			wantStatus: jobstore.StatusCommandKilled,
			wantReason: "killed_by_signal: SIGKILL",
		},
		{
			name:       "command killed by unnamed signal",
			exitCode:   -9,
			wantStatus: jobstore.StatusCommandKilled,
			wantReason: "killed_by_signal",
		},
		{
			name:       "runtime timeout",
			timedOut:   true,
			wantStatus: jobstore.StatusStopped,
			wantReason: "run_timeout",
		},
		{
			name:       "supervision wait failed",
			waitErr:    waitErr,
			wantStatus: jobstore.StatusFailed,
			wantReason: "wait_failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			status, reason := shellTerminalDecisionWithSignal("", "", tt.exitCode, tt.signalName, tt.timedOut, tt.waitErr)
			if status != tt.wantStatus || reason != tt.wantReason {
				t.Fatalf("decision = (%q, %q), want (%q, %q)", status, reason, tt.wantStatus, tt.wantReason)
			}
			if !status.IsTerminal() {
				t.Fatalf("status %q must be terminal", status)
			}
		})
	}
	// An explicit stop still dominates every signal below it and passes
	// through verbatim.
	status, reason := shellTerminalDecisionWithSignal(jobstore.StatusStopped, "stopped_by_parent", 7, "SIGKILL", true, waitErr)
	if status != jobstore.StatusStopped || reason != "stopped_by_parent" {
		t.Fatalf("stop must win: got (%q, %q)", status, reason)
	}
}

type waitErrorStreamingExecutor struct{}

type startErrorStreamingExecutor struct{}

func (startErrorStreamingExecutor) StreamCommand(context.Context, string, string, map[string]string, io.Writer) (*execenv.StreamHandle, error) {
	return nil, errors.New("bash unavailable")
}

func TestRunShellStartFailureIncludesDiagnostic(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res := runShell(context.Background(), jm, startErrorStreamingExecutor{}, shellArgs{Command: "printf done", BlockTimeoutMS: 5000})
	if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" {
		t.Fatalf("result = %+v, want failed/start_failed", res)
	}
	if res.Output != "shell start failed: bash unavailable" {
		t.Fatalf("start failure output = %q, want diagnostic", res.Output)
	}

	formatted, err := marshalShellToolResult(res, shellToolResultDefaultMaxChars, 0, false, "")
	if err != nil {
		t.Fatalf("marshalShellToolResult: %v", err)
	}
	if !strings.Contains(formatted.Output, "shell start failed: bash unavailable") {
		t.Fatalf("formatted start failure = %q, want diagnostic", formatted.Output)
	}
}

func (waitErrorStreamingExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	_, _ = out.Write([]byte("partial"))
	return &execenv.StreamHandle{
		Wait:   func() (int, error) { return 0, errors.New("wait failed") },
		Signal: func() {},
	}, nil
}

type blockingStartStreamingExecutor struct {
	started  chan struct{}
	release  chan struct{}
	waitDone chan struct{}
	once     sync.Once
	signals  atomic.Int32
}

func newBlockingStartStreamingExecutor() *blockingStartStreamingExecutor {
	return &blockingStartStreamingExecutor{
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		waitDone: make(chan struct{}),
	}
}

func (e *blockingStartStreamingExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	_, _ = out.Write([]byte("partial"))
	close(e.started)
	<-e.release
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.waitDone
			return -1, nil
		},
		Signal: func() {
			e.signals.Add(1)
			e.once.Do(func() { close(e.waitDone) })
		},
	}, nil
}

type delayedExitStreamingExecutor struct {
	release chan struct{}
	signals atomic.Int32
}

func newDelayedExitStreamingExecutor() *delayedExitStreamingExecutor {
	return &delayedExitStreamingExecutor{release: make(chan struct{})}
}

func (e *delayedExitStreamingExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	_, _ = out.Write([]byte("running"))
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.release
			return 143, nil
		},
		Signal: func() {
			e.signals.Add(1)
		},
	}, nil
}

type delayedSuccessStreamingExecutor struct {
	release chan struct{}
}

func newDelayedSuccessStreamingExecutor() *delayedSuccessStreamingExecutor {
	return &delayedSuccessStreamingExecutor{release: make(chan struct{})}
}

func (e *delayedSuccessStreamingExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.release
			_, _ = out.Write([]byte("survived"))
			return 0, nil
		},
		Signal: func() {},
	}, nil
}

type signalCompletesStreamingExecutor struct {
	started chan struct{}
	done    chan struct{}
	once    sync.Once
	signals atomic.Int32
}

func newSignalCompletesStreamingExecutor() *signalCompletesStreamingExecutor {
	return &signalCompletesStreamingExecutor{started: make(chan struct{}), done: make(chan struct{})}
}

func (e *signalCompletesStreamingExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	_, _ = out.Write([]byte("running"))
	close(e.started)
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.done
			return 143, nil
		},
		Signal: func() {
			e.signals.Add(1)
			e.once.Do(func() { close(e.done) })
		},
	}, nil
}

func TestRunShellForegroundWaitErrorFailsJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res := runShell(context.Background(), jm, waitErrorStreamingExecutor{}, shellArgs{Command: "x", BlockTimeoutMS: 5000})
	if res.Status != string(jobstore.StatusFailed) || res.Reason != "wait_failed" || res.RunningInBackground {
		t.Fatalf("res = %+v, want failed/wait_failed foreground", res)
	}
	if res.Output != "partial" {
		t.Fatalf("output = %q, want partial", res.Output)
	}
}

func TestRunShellBackgroundWaitErrorFinalizesFailed(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res := runShell(context.Background(), jm, waitErrorStreamingExecutor{}, shellArgs{Command: "x", Background: true})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want background job", res)
	}
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusFailed || rec.Reason != "wait_failed" {
		t.Fatalf("record = %+v, want failed/wait_failed", rec)
	}
}

func TestRunShellBackgroundCloseDuringStartDoesNotCommitJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	// Virtual time never advances, so closeRuntimeState's grace timer never
	// expires on its own: close waits on the released start's real
	// completion instead of racing a wall-clock window.
	jm.clock = agenttest.NewFakeClock()
	se := newBlockingStartStreamingExecutor()

	resultCh := make(chan shellResult, 1)
	go func() {
		resultCh <- runShell(context.Background(), jm, se, shellArgs{Command: "sleep 30", Background: true})
	}()

	select {
	case <-se.started:
	// TRIPWIRE: the fake streaming executor signals started in-process with no
	// real I/O; this only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("streaming executor did not start")
	}

	closeCh := make(chan error, 1)
	go func() {
		closeCh <- jm.close()
	}()
	waitForJobManagerClosing(t, jm)
	close(se.release)

	var res shellResult
	select {
	case res = <-resultCh:
	// TRIPWIRE: runShell returns as soon as the released fake executor exits;
	// this only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after job manager close")
	}
	if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" || res.RunningInBackground {
		t.Fatalf("res = %+v, want failed/start_failed with no durable job", res)
	}
	if se.signals.Load() == 0 {
		t.Fatal("late-installed shell signal was not invoked after close requested stop")
	}

	select {
	case err := <-closeCh:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	// TRIPWIRE: close only waits on in-process fakes with no real I/O; this
	// only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("job manager close did not finish")
	}

	store, err := jobstore.OpenNoSync(filepath.Join(jm.dir, "jobs.jsonl"))
	if err != nil {
		t.Fatalf("reopen job store: %v", err)
	}
	defer store.Close()
	recs, err := store.Load()
	if err != nil {
		t.Fatalf("load reopened store: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("background job committed during close: %+v", recs)
	}
}

func TestCommitDelayedShellAfterCloseAbandonmentFails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	run, err := jm.newDelayedShell(shellArgs{Command: "sleep 30", Background: true})
	if err != nil {
		t.Fatalf("newDelayedShell: %v", err)
	}
	jm.mu.Lock()
	jm.closing = true
	delete(jm.running, run.rec.JobID)
	jm.mu.Unlock()
	defer func() {
		_ = run.output.Close()
		_ = jobstore.RemoveOutputArtifacts(run.rec.OutputPath)
		run.closeDone()
	}()

	if err := jm.commitDelayedShell(run); !errors.Is(err, errJobManagerClosing) {
		t.Fatalf("commitDelayedShell error = %v, want %v", err, errJobManagerClosing)
	}
}

func TestDiscardDelayedShellAfterAbandonDoesNotPanic(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	run, err := jm.newDelayedShell(shellArgs{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("newDelayedShell: %v", err)
	}
	done := run.done

	jm.abandonRunningJobs()

	select {
	case <-done:
	// TRIPWIRE: abandonRunningJobs closes done synchronously before returning;
	// this only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("abandonRunningJobs did not close delayed shell done channel")
	}
	jm.discardDelayedShell(run)
}

func waitForJobManagerClosing(t *testing.T, jm *jobManager) {
	t.Helper()
	// jm.closing has no dedicated completion signal -- it is a mutex-guarded
	// bool flipped mid-close -- so this polls the flag directly.
	testwait.Until(t, "job manager to set closing", func() bool {
		jm.mu.Lock()
		defer jm.mu.Unlock()
		return jm.closing
	})
}

func TestRunShellPromotesOnTimeout(t *testing.T) {
	t.Parallel()
	jm, se, clk := newFakeClockShellTestRig(t)
	resCh := make(chan shellResult, 1)
	go func() {
		resCh <- runShell(context.Background(), jm, se, shellArgs{Command: "sleep 30", BlockTimeoutMS: 100})
	}()
	clk.BlockUntil(1)
	clk.Advance(time.Second)

	var res shellResult
	select {
	case res = <-resCh:
	// TRIPWIRE: the fake clock has already advanced past the timeout, so
	// runShell returns promptly; this only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after foreground timeout")
	}
	if res.JobID == "" {
		t.Fatal("promoted job must have a job_id")
	}
	if res.Reason != "foreground_timeout" || !res.RunningInBackground || !res.TimedOut {
		t.Errorf("res = %+v, want foreground_timeout/background/timed_out", res)
	}
	if len(jm.list(listFilter{})) != 1 {
		t.Errorf("promoted job must appear in job_list")
	}
	_, _ = jm.stop(res.JobID)
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("stopped promoted job = %+v, want cancelled/stopped_by_parent", rec)
	}
}

func TestRunShellForegroundMaxRuntimeCreatesDurableStoppedJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	clk := agenttest.NewFakeClock()
	jm.clock = clk
	se := newSignalCompletesStreamingExecutor()
	resCh := make(chan shellResult, 1)
	go func() {
		resCh <- runShell(context.Background(), jm, se, shellArgs{
			Command:        "fake long-running command",
			BlockTimeoutMS: 5000,
			MaxRuntimeMS:   500,
		})
	}()
	clk.BlockUntil(2)
	clk.Advance(500 * time.Millisecond)

	var res shellResult
	select {
	case res = <-resCh:
	// TRIPWIRE: the fake clock has already advanced past max runtime, so
	// runShell returns promptly; this only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after max runtime")
	}
	if res.JobID == "" {
		t.Fatal("max runtime timeout must return a durable job_id")
	}
	if res.Status != string(jobstore.StatusStopped) || res.Reason != "run_timeout" || res.TimedOut || res.RunningInBackground {
		t.Errorf("res = %+v, want stopped/run_timeout/not_timed_out/foreground", res)
	}

	jobs := jm.list(listFilter{})
	if len(jobs) != 1 {
		t.Fatalf("max runtime job must appear in job_list, got %+v", jobs)
	}
	if jobs[0].JobID != res.JobID || jobs[0].Status != jobstore.StatusStopped || jobs[0].Reason != "run_timeout" {
		t.Fatalf("job_list = %+v, want durable stopped/run_timeout job", jobs)
	}
	output, _, _, err := jm.readOutput(res.JobID, 1024)
	if err != nil {
		t.Fatalf("readOutput: %v", err)
	}
	if output != "running" {
		t.Fatalf("output = %q, want preserved runtime log", output)
	}
}

func TestRunShellForegroundMaxRuntimeFinalizerFailureConvergesDetached(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	appendErr := errors.New("temporary append failure")
	var finishAttempts atomic.Int32
	var pendingAttempts atomic.Int32
	failuresBeforeSuccess := int32(shellFinalizeAttempts + 2)
	origAppend := jm.appendEvent
	jm.appendEvent = func(e jobstore.Event) error {
		switch e.Kind {
		case jobstore.EventJobFinished:
			if finishAttempts.Add(1) <= failuresBeforeSuccess {
				return appendErr
			}
		case jobstore.EventJobNotificationPending:
			if pendingAttempts.Add(1) <= failuresBeforeSuccess {
				return appendErr
			}
		}
		return origAppend(e)
	}

	res := runShell(context.Background(), jm, se, shellArgs{
		Command:        "printf timeout-retry; sleep 30",
		BlockTimeoutMS: 5000,
		MaxRuntimeMS:   100,
	})
	if res.JobID == "" {
		t.Fatal("max runtime finalize failure must still return the durable job_id")
	}
	if res.Status != string(jobstore.StatusFailed) || res.Reason != "finalize_failed" || res.TimedOut || !res.RunningInBackground {
		t.Fatalf("res = %+v, want failed/finalize_failed/not_timed_out/background", res)
	}
	if finishAttempts.Load() < shellFinalizeAttempts {
		t.Fatalf("finish attempts = %d, want bounded attempts exhausted", finishAttempts.Load())
	}

	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusStopped || rec.Reason != "run_timeout" {
		t.Fatalf("record after detached convergence = %+v, want stopped/run_timeout", rec)
	}
	if pendingAttempts.Load() <= failuresBeforeSuccess {
		t.Fatalf("pending attempts = %d, want detached notification retries past %d", pendingAttempts.Load(), failuresBeforeSuccess)
	}
	output, _, _, err := jm.readOutput(res.JobID, 1024)
	if err != nil {
		t.Fatalf("readOutput: %v", err)
	}
	if output != "timeout-retry" {
		t.Fatalf("output = %q, want preserved runtime log", output)
	}
}

func TestRunShellBackgroundReturnsImmediately(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	start := time.Now()
	res := runShell(context.Background(), jm, se, shellArgs{Command: "sleep 30", Background: true, BlockTimeoutMS: 120000})
	if time.Since(start) > 3*time.Second {
		t.Error("background must return promptly")
	}
	if res.JobID == "" || !res.RunningInBackground {
		t.Errorf("res = %+v", res)
	}
	_, _ = jm.stop(res.JobID)
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("stopped background job = %+v, want cancelled/stopped_by_parent", rec)
	}
}

// TestRunShellBackgroundRecordsLaunchWorkingDirForLiveWorkGuard is Task 20's
// "background shell job records env.WorkingDirectory() at launch" (spec §5
// remove step 4's "New plumbing", §7 liveWorkUnder): shellArgs.WorkingDir
// (set by the shell tool handler from the executing env, not the model) rides
// onto the job record, is visible to jm.liveWorkHandles() while the job is
// running, and survives a durable store reload.
func TestRunShellBackgroundRecordsLaunchWorkingDirForLiveWorkGuard(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	wd := se.WorkingDirectory()
	res := runShell(context.Background(), jm, se, shellArgs{Command: "sleep 30", Background: true, WorkingDir: wd})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want background job", res)
	}

	handles := jm.liveWorkHandles()
	var found *liveWorkHandle
	for i := range handles {
		if handles[i].dir == wd {
			found = &handles[i]
		}
	}
	if found == nil || !strings.Contains(found.handle, res.JobID) {
		t.Fatalf("liveWorkHandles() = %+v, want an entry for job %s at %s", handles, res.JobID, wd)
	}

	_, _ = jm.stop(res.JobID)
	waitForShellDone(t, jm, res.JobID)

	rec := loadShellRecord(t, jm, res.JobID)
	if rec.WorkingDir != wd {
		t.Fatalf("durable record working dir = %q, want %q", rec.WorkingDir, wd)
	}
}

func TestRunShellBackgroundStopWinsOverLaterRuntimeTimeout(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	clk := agenttest.NewFakeClock()
	jm.clock = clk
	se := newDelayedExitStreamingExecutor()
	res := runShell(context.Background(), jm, se, shellArgs{
		Command:      "sleep 30",
		Background:   true,
		MaxRuntimeMS: 50,
	})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want background job", res)
	}
	clk.BlockUntil(1)

	if _, err := jm.stop(res.JobID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	clk.Advance(50 * time.Millisecond)
	waitForSignalCount(t, se, 2)
	close(se.release)

	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("record = %+v, want cancelled/stopped_by_parent despite later runtime timeout", rec)
	}
	if se.signals.Load() < 2 {
		t.Fatalf("signals = %d, want stop signal and later runtime-timeout signal", se.signals.Load())
	}
}

func waitForSignalCount(t *testing.T, se *delayedExitStreamingExecutor, want int32) {
	t.Helper()
	// se.signals has no dedicated completion signal, so this polls the atomic
	// counter directly.
	testwait.Until(t, "signal count to reach threshold", func() bool {
		return se.signals.Load() >= want
	})
}

func TestRunShellBackgroundSurvivesToolContextCancellation(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	se := newDelayedSuccessStreamingExecutor()
	ctx, cancel := context.WithCancel(context.Background())
	res := runShell(ctx, jm, se, shellArgs{Command: "delayed success", Background: true})
	cancel()
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want background job", res)
	}

	close(se.release)
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCompleted || rec.Reason != "exit_zero" {
		t.Fatalf("record = %+v, want completed/exit_zero", rec)
	}
	output, _, _, err := jm.readOutput(res.JobID, 1024)
	if err != nil {
		t.Fatalf("readOutput: %v", err)
	}
	if output != "survived" {
		t.Fatalf("output = %q, want survived", output)
	}
}

func TestRunShellForegroundCancelsBeforePromotion(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	se := newSignalCompletesStreamingExecutor()
	ctx, cancel := context.WithCancel(context.Background())

	resultCh := make(chan shellResult, 1)
	go func() {
		resultCh <- runShell(ctx, jm, se, shellArgs{Command: "sleep 30", BlockTimeoutMS: 5000})
	}()

	select {
	case <-se.started:
	// TRIPWIRE: the fake streaming executor signals started in-process with no
	// real I/O; this only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("streaming executor did not start")
	}
	cancel()

	var res shellResult
	select {
	case res = <-resultCh:
	// TRIPWIRE: runShell returns as soon as the cancellation-aware fake
	// executor observes ctx.Done(); this only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after cancellation")
	}
	if res.Status != string(jobstore.StatusStopped) || res.Reason != "cancelled" || res.RunningInBackground {
		t.Fatalf("res = %+v, want stopped/cancelled foreground", res)
	}
	if se.signals.Load() == 0 {
		t.Fatal("foreground cancellation did not signal the shell")
	}
	if jobs := jm.list(listFilter{}); len(jobs) != 0 {
		t.Fatalf("cancelled foreground job must not be durable, got %+v", jobs)
	}
	assertNoShellJobArtifacts(t, jm)
}

func TestStartOnlyContextSeesPreCanceledParent(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	startCtx, detach := newStartOnlyContext(parent)
	detach()

	select {
	case <-startCtx.Done():
	// TRIPWIRE: the parent is already canceled before newStartOnlyContext runs,
	// so Done() closes immediately; this only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("start-only context did not observe pre-canceled parent")
	}
	if startCtx.Err() == nil {
		t.Fatal("start-only context Err() = nil, want cancellation")
	}
}

func TestStartOnlyContextIgnoresCancellationAfterDetach(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(context.Background())
	startCtx, detach := newStartOnlyContext(parent)
	detach()
	cancel()

	select {
	case <-startCtx.Done():
		t.Fatal("start-only context cancelled after detach")
	// TRIPWIRE: negative wait -- asserts detach severed propagation, so Done()
	// must NOT fire in this window. There is no completion signal to await
	// instead; kept short by design since lengthening it only slows the suite
	// without proving more (the assertion above already catches a late fire
	// were the window longer).
	case <-time.After(100 * time.Millisecond):
	}
	if startCtx.Err() != nil {
		t.Fatalf("start-only context Err() = %v, want nil", startCtx.Err())
	}
}

func TestRunShellDetachedFinalizerRetriesUntilDurable(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	appendErr := errors.New("temporary append failure")
	var finishAttempts atomic.Int32
	var pendingAttempts atomic.Int32
	failuresBeforeSuccess := int32(shellFinalizeAttempts + 2)
	origAppend := jm.appendEvent
	jm.appendEvent = func(e jobstore.Event) error {
		switch e.Kind {
		case jobstore.EventJobFinished:
			if finishAttempts.Add(1) <= failuresBeforeSuccess {
				return appendErr
			}
		case jobstore.EventJobNotificationPending:
			if pendingAttempts.Add(1) <= failuresBeforeSuccess {
				return appendErr
			}
		}
		return origAppend(e)
	}

	res := runShell(context.Background(), jm, se, shellArgs{Command: "printf retry", Background: true})
	if res.JobID == "" {
		t.Fatal("background shell must return a job_id")
	}
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCompleted || rec.Reason != "exit_zero" {
		t.Fatalf("record after retry = %+v, want completed/exit_zero", rec)
	}
	if finishAttempts.Load() <= failuresBeforeSuccess || pendingAttempts.Load() <= failuresBeforeSuccess {
		t.Fatalf("attempts finish=%d pending=%d, want retries past %d", finishAttempts.Load(), pendingAttempts.Load(), failuresBeforeSuccess)
	}
}

// The test-only createShell helper and the production commit path both persist
// jobStartedEvent, so folding it must reproduce every start field of the record.
func TestJobStartedEventFoldsBackToRecord(t *testing.T) {
	t.Parallel()
	startedAt := time.Unix(1_700_000_000, 0).UTC()
	prov := &provenance.Causal{ChainTruncated: true}
	tests := []struct {
		name string
		rec  jobstore.JobRecord
	}{
		{"minimal", jobstore.JobRecord{JobID: "job_1", Type: jobstore.JobShell, Command: "true", StartedAt: startedAt}},
		{"full", jobstore.JobRecord{
			JobID: "job_2", Type: jobstore.JobShell, Command: "make", Background: true,
			Intent: "build", Description: "build it", OwnerSessionID: "own", VisibleToSession: "vis",
			ParentJobID: "job_1", ParentDelegateID: "del_1", StartedAt: startedAt,
			OutputPath: "/tmp/out", WorkingDir: "/work", Provenance: prov,
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := tc.rec
			got := jobstore.Fold([]jobstore.Event{jobStartedEvent(&rec)})[rec.JobID]
			if got == nil {
				t.Fatal("event did not fold to a record")
			}
			want := rec
			want.Status, want.NotifyState = got.Status, got.NotifyState
			if !reflect.DeepEqual(*got, want) {
				t.Fatalf("folded record = %+v, want %+v", *got, want)
			}
		})
	}
}

// scriptedHeadSampleExecutor streams a fixed output and exits with a fixed
// code, advertising the given head-sample line count as the local executor
// would after recognized its pipeline.
type scriptedHeadSampleExecutor struct {
	output     string
	exitCode   int
	lines      int
	producer   string
	signalName string
	waitErr    error
}

func (e scriptedHeadSampleExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	_, _ = out.Write([]byte(e.output))
	return &execenv.StreamHandle{
		Wait:               func() (int, error) { return e.exitCode, e.waitErr },
		Signal:             func() {},
		SignalName:         func() string { return e.signalName },
		HeadSampleLines:    e.lines,
		HeadSampleProducer: e.producer,
	}, nil
}

func TestRunShellHeadSampleExit141(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("head sample grammar is POSIX only")
	}

	jm, env := newShellTestRig(t)
	env.EnvPolicy = execenv.EnvPolicyCoreOnly
	defer jm.close()
	realCases := []struct {
		name       string
		command    string
		wantStatus jobstore.Status
		wantReason string
	}{
		{"yes sample", "yes item | head -n 2", jobstore.StatusCompleted, headSampleReason},
		{"seq sample", "seq 1 1000000 | head -3", jobstore.StatusCompleted, headSampleReason},
		{"explicit exit", "exit 141", jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
		{"hidden earlier failure", "(exit 7) | yes item | head -2", jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
		{"absent grep file", "grep needle missing-head-sample.txt 2>&1 | head -2", jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
	}
	for _, tc := range realCases {
		t.Run(tc.name, func(t *testing.T) {
			res := runShell(context.Background(), jm, env, shellArgs{Command: tc.command, BlockTimeoutMS: 5000})
			if res.settle != nil {
				res.settle(false)
			}
			if res.Status != string(tc.wantStatus) || res.Reason != tc.wantReason {
				t.Fatalf("res status/reason = %s/%s, want %s/%s (exit=%v)", res.Status, res.Reason, tc.wantStatus, tc.wantReason, res.ExitCode)
			}
			if tc.wantStatus == jobstore.StatusCompleted && (res.ExitCode == nil || *res.ExitCode != 141) {
				t.Fatalf("exit code = %v, want raw 141", res.ExitCode)
			}
		})
	}

	header := "a\nb\n"
	edgeCases := []struct {
		name       string
		exec       scriptedHeadSampleExecutor
		wantStatus jobstore.Status
		wantReason string
	}{
		{"complete sample", scriptedHeadSampleExecutor{output: "one\ntwo\n", exitCode: 141, lines: 2}, jobstore.StatusCompleted, headSampleReason},
		{"empty output", scriptedHeadSampleExecutor{output: "", exitCode: 141, lines: 2}, jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
		{"short sample", scriptedHeadSampleExecutor{output: "one\n", exitCode: 141, lines: 2}, jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
		{"extra line", scriptedHeadSampleExecutor{output: header + "c\n", exitCode: 141, lines: 2}, jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
		{"partial final line", scriptedHeadSampleExecutor{output: "one\ntwo", exitCode: 141, lines: 2}, jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
		{"not found diagnostic", scriptedHeadSampleExecutor{output: "grep: missing: No such file or directory\n", exitCode: 141, lines: 1, producer: "grep"}, jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
		{"ripgrep not found diagnostic", scriptedHeadSampleExecutor{output: "rg: missing: No such file or directory (os error 2)\n", exitCode: 141, lines: 1, producer: "rg"}, jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
		{"sched not found diagnostic", scriptedHeadSampleExecutor{output: "sched: missing schedule: not found\n", exitCode: 141, lines: 1, producer: "sched"}, jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
		{"grep accepts rg diagnostic wording", scriptedHeadSampleExecutor{output: "rg: missing: No such file or directory\n", exitCode: 141, lines: 1, producer: "grep"}, jobstore.StatusCompleted, headSampleReason},
		{"not found phrase", scriptedHeadSampleExecutor{output: "needle not found\n", exitCode: 141, lines: 1}, jobstore.StatusCompleted, headSampleReason},
		{"no such file phrase", scriptedHeadSampleExecutor{output: "config: no such file or directory in log\n", exitCode: 141, lines: 1}, jobstore.StatusCompleted, headSampleReason},
		{"embedded diagnostic wording", scriptedHeadSampleExecutor{output: "log: grep: missing: No such file or directory\n", exitCode: 141, lines: 1}, jobstore.StatusCompleted, headSampleReason},
		{"wait failure", scriptedHeadSampleExecutor{output: "one\ntwo\n", exitCode: 141, lines: 2, waitErr: errors.New("wait failed")}, jobstore.StatusFailed, "wait_failed"},
		{"negative signal", scriptedHeadSampleExecutor{output: "one\ntwo\n", exitCode: -141, lines: 2}, jobstore.StatusCommandKilled, "killed_by_signal"},
		{"exit one", scriptedHeadSampleExecutor{output: "one\ntwo\n", exitCode: 1, lines: 2}, jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
		{"no evidence", scriptedHeadSampleExecutor{output: "one\ntwo\n", exitCode: 141, lines: 0}, jobstore.StatusCommandExitedNonzero, "exit_nonzero"},
	}
	for _, tc := range edgeCases {
		t.Run(tc.name, func(t *testing.T) {
			res := runShell(context.Background(), jm, tc.exec, shellArgs{Command: "yes item | head -2", BlockTimeoutMS: 5000})
			if res.Status != string(tc.wantStatus) || res.Reason != tc.wantReason {
				t.Fatalf("res status/reason = %s/%s, want %s/%s", res.Status, res.Reason, tc.wantStatus, tc.wantReason)
			}
		})
	}
}

func TestShellTerminalHeadSampleStopAndTimeoutPrecedence(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	newRun := func(t *testing.T, body string) *runningJob {
		t.Helper()
		out, err := jm.createOutput(filepath.Join(t.TempDir(), "out"), maxJobOutputRetentionBytes)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := out.Append([]byte(body)); err != nil {
			t.Fatal(err)
		}
		return &runningJob{rec: &jobstore.JobRecord{JobID: "job_hs"}, output: out, done: make(chan struct{})}
	}
	wait := shellWaitResult{exitCode: 141, headSampleLines: 2}
	run := newRun(t, "one\ntwo\n")
	if status, reason, code := jm.shellTerminalWithSignal(run, wait, false); status != jobstore.StatusCompleted || reason != headSampleReason || code == nil || *code != 141 {
		t.Fatalf("qualified decision = %s/%s/%v, want completed/%s/141", status, reason, code, headSampleReason)
	}
	run.stopStatus, run.stopReason = jobstore.StatusStopped, "stopped_by_parent"
	if status, reason, _ := jm.shellTerminalWithSignal(run, wait, false); status != jobstore.StatusStopped || reason != "stopped_by_parent" {
		t.Fatalf("stop precedence = %s/%s", status, reason)
	}
	run.stopStatus, run.stopReason = "", ""
	if status, reason, _ := jm.shellTerminalWithSignal(run, wait, true); status != jobstore.StatusStopped || reason != "run_timeout" {
		t.Fatalf("timeout precedence = %s/%s", status, reason)
	}

	bigLine := strings.Repeat("a", 99) + "\n"
	const bigLines = 3000
	bigOut, err := jm.createOutput(filepath.Join(t.TempDir(), "big"), maxJobOutputRetentionBytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bigOut.Append([]byte(strings.Repeat(bigLine, bigLines))); err != nil {
		t.Fatal(err)
	}
	bigRun := &runningJob{rec: &jobstore.JobRecord{JobID: "job_big"}, output: bigOut, done: make(chan struct{})}
	if status, reason, code := jm.shellTerminalWithSignal(bigRun, shellWaitResult{exitCode: 141, headSampleLines: bigLines}, false); status != jobstore.StatusCompleted || reason != headSampleReason || code == nil || *code != 141 {
		t.Fatalf("sample over structured limit = %s/%s/%v, want completed/%s/141", status, reason, code, headSampleReason)
	}

	prunedOut, err := jm.createOutput(filepath.Join(t.TempDir(), "pruned"), 64)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prunedOut.Append([]byte(strings.Repeat("one\ntwo\n", 20))); err != nil {
		t.Fatal(err)
	}
	prunedRun := &runningJob{rec: &jobstore.JobRecord{JobID: "job_pruned"}, output: prunedOut, done: make(chan struct{})}
	if status, reason, _ := jm.shellTerminalWithSignal(prunedRun, shellWaitResult{exitCode: 141, headSampleLines: 40}, false); status != jobstore.StatusCommandExitedNonzero || reason != "exit_nonzero" {
		t.Fatalf("pruned sample = %s/%s, want command_exited_nonzero/exit_nonzero", status, reason)
	}
}
