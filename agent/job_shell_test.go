package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func newShellTestRig(t *testing.T) (*jobmgr.Manager, execenv.StreamingExecutor) {
	t.Helper()
	jm := newTestJM(t)
	env := &execenv.LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	return jm, env
}

func newFakeClockShellTestRig(t *testing.T) (*jobmgr.Manager, execenv.StreamingExecutor, *agenttest.FakeClock) {
	t.Helper()
	jm, env := newShellTestRig(t)
	clk := agenttest.NewFakeClock()
	jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
	return jm, env, clk
}

// waitForShellDone blocks until jobID has finished. Finalization removes the
// job from jm.runs before it resolves the stable-delegate receipt, enqueues
// the owner notification and closes done, so absence from the run registry is
// not a finish signal: a job that has already left it settles on its shell
// receipt and on the end of its notice emission instead. The emission spans
// the output's close, which can still write into the job's directory.
func waitForShellDone(t *testing.T, jm *jobmgr.Manager, jobID string) {
	t.Helper()
	done, live := shellDoneChannel(jm, jobID)
	if !live {
		waitForShellReceiptResolved(t, jm, jobID)
		testwait.Until(t, "job "+jobID+" to finish emitting its notices", func() bool {
			return !jm.HasNoticeEmissionInFlight()
		})
		return
	}

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("job %s did not finish", jobID)
	}
}

// waitForAllJobsSettled blocks until every running or finishing job on jm has
// closed its done channel and finished emitting notices, so a session can close
// without racing its testCloseGrace deadline against already-released test jobs.
func waitForAllJobsSettled(t *testing.T, jm *jobmgr.Manager) {
	t.Helper()
	if jm == nil {
		return
	}
	snap := jm.TestSnapshot()
	dones := make([]<-chan struct{}, 0, snap.RunCount)
	for _, run := range snap.Runs {
		if run != nil && run.Done() != nil {
			dones = append(dones, run.Done())
		}
	}
	for _, done := range snap.FinishingChans {
		if done != nil && !supervision.ChannelClosed(done) {
			dones = append(dones, done)
		}
	}

	for _, done := range dones {
		testwait.Receive(t, "released background job to finish", done)
	}
	testwait.Until(t, "all background jobs and notice emissions to settle", func() bool {
		snap := jm.TestSnapshot()
		busy := snap.RunCount > 0
		if !busy {
			for _, done := range snap.FinishingChans {
				if !supervision.ChannelClosed(done) {
					busy = true
					break
				}
			}
		}
		return !busy && !jm.HasNoticeEmissionInFlight()
	})
}

// waitForShellReceiptResolved blocks until the stable-delegate controller holds
// no shell receipt for jobID. The receipt is the one piece of a finishing
// shell's state that outlives its running-map entry: finalization drops it
// after the removal and before it closes done.
func waitForShellReceiptResolved(t *testing.T, jm *jobmgr.Manager, jobID string) {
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
// delegate parent reserves shell work, so root-owned shells never hold one.
func shellReceiptHeld(jm *jobmgr.Manager, jobID string) bool {
	shellReceiptPollHook.mu.Lock()
	fire := shellReceiptPollHook.fire
	shellReceiptPollHook.mu.Unlock()
	if fire != nil {
		fire(jobID)
	}
	controller, _ := jm.TestWatchTree().(*delegateTreeController)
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

func loadShellRecord(t *testing.T, jm *jobmgr.Manager, jobID string) *jobstore.JobRecord {
	t.Helper()
	recs, err := jm.Store().Load()
	if err != nil {
		t.Fatalf("load jobs: %v", err)
	}
	rec := recs[jobID]
	if rec == nil {
		t.Fatalf("job %s not found", jobID)
	}
	return rec
}

func assertNoShellJobArtifacts(t *testing.T, jm *jobmgr.Manager) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(jm.Dir(), "jobs"))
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
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "printf done", BlockTimeoutMS: 5000})
	// Within-bound results carry a settle closure; discard to exercise the
	// ephemeral path and clean up any pre-commit artifacts.
	if res.Settle != nil {
		_ = res.Settle(false)
	}
	if res.JobID != "" {
		t.Errorf("ephemeral job must have no job_id, got %q", res.JobID)
	}
	if res.Status != string(jobstore.StatusCompleted) || res.RunningInBackground {
		t.Errorf("res = %+v, want completed/foreground", res)
	}
	if len(jm.Listing().List(jobview.Filter{})) != 0 {
		t.Errorf("ephemeral job must not appear in job_list")
	}
	assertNoShellJobArtifacts(t, jm)
}

func TestRunShellForegroundEphemeralReturnsFullOutput(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	res := runShell(context.Background(), jm, se, shelltool.Request{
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
	if len(jm.Listing().List(jobview.Filter{})) != 0 {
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
			res := runShell(context.Background(), jm, se, shelltool.Request{Command: tt.command, BlockTimeoutMS: 5000})
			if res.Settle != nil {
				if jobID := res.Settle(false); jobID != "" {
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
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "kill -KILL $$", BlockTimeoutMS: 5000})
	if res.Settle != nil {
		if jobID := res.Settle(false); jobID != "" {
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
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "kill -KILL $$", Background: true})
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

func waitForJobManagerClosing(t *testing.T, jm *jobmgr.Manager) {
	t.Helper()
	// jm.TestSnapshot().Closing has no dedicated completion signal -- it is a mutex-guarded
	// bool flipped mid-close -- so this polls the flag directly.
	testwait.Until(t, "job manager to set closing", func() bool {
		return jm.TestSnapshot().Closing
	})
}

func TestRunShellPromotesOnTimeout(t *testing.T) {
	t.Parallel()
	jm, se, clk := newFakeClockShellTestRig(t)
	resCh := make(chan shelltool.Result, 1)
	go func() {
		resCh <- runShell(context.Background(), jm, se, shelltool.Request{Command: "sleep 30", BlockTimeoutMS: 100})
	}()
	clk.BlockUntil(1)
	clk.Advance(time.Second)

	var res shelltool.Result
	select {
	case res = <-resCh:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after foreground timeout")
	}
	if res.JobID == "" {
		t.Fatal("promoted job must have a job_id")
	}
	if res.Reason != "foreground_timeout" || !res.RunningInBackground || !res.TimedOut {
		t.Errorf("res = %+v, want foreground_timeout/background/timed_out", res)
	}
	if len(jm.Listing().List(jobview.Filter{})) != 1 {
		t.Errorf("promoted job must appear in job_list")
	}
	_, _ = jm.Stop(res.JobID)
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
	jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
	se := newSignalCompletesStreamingExecutor()
	resCh := make(chan shelltool.Result, 1)
	go func() {
		resCh <- runShell(context.Background(), jm, se, shelltool.Request{
			Command:        "fake long-running command",
			BlockTimeoutMS: 5000,
			MaxRuntimeMS:   500,
		})
	}()
	clk.BlockUntil(2)
	clk.Advance(500 * time.Millisecond)

	var res shelltool.Result
	select {
	case res = <-resCh:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after max runtime")
	}
	if res.JobID == "" {
		t.Fatal("max runtime timeout must return a durable job_id")
	}
	if res.Status != string(jobstore.StatusStopped) || res.Reason != "run_timeout" || res.TimedOut || res.RunningInBackground {
		t.Errorf("res = %+v, want stopped/run_timeout/not_timed_out/foreground", res)
	}

	jobs := jm.Listing().List(jobview.Filter{})
	if len(jobs) != 1 {
		t.Fatalf("max runtime job must appear in job_list, got %+v", jobs)
	}
	if jobs[0].JobID != res.JobID || jobs[0].Status != jobstore.StatusStopped || jobs[0].Reason != "run_timeout" {
		t.Fatalf("job_list = %+v, want durable stopped/run_timeout job", jobs)
	}
	output, _, _, err := jm.ReadOutput(res.JobID, 1024)
	if err != nil {
		t.Fatalf("readOutput: %v", err)
	}
	if output != "running" {
		t.Fatalf("output = %q, want preserved runtime log", output)
	}
}

func TestRunShellBackgroundReturnsImmediately(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	start := time.Now()
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "sleep 30", Background: true, BlockTimeoutMS: 120000})
	if time.Since(start) > 3*time.Second {
		t.Error("background must return promptly")
	}
	if res.JobID == "" || !res.RunningInBackground {
		t.Errorf("res = %+v", res)
	}
	_, _ = jm.Stop(res.JobID)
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
// onto the job record, is visible to jm.liveShellHandles() while the job is
// running, and survives a durable store reload.
func TestRunShellBackgroundRecordsLaunchWorkingDirForLiveWorkGuard(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	wd := se.(*execenv.LocalExecutionEnvironment).WorkingDirectory()
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "sleep 30", Background: true, WorkingDir: wd})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want background job", res)
	}

	handles := jm.LiveShellHandles()
	var found *jobmgr.LiveWorkHandle
	for i := range handles {
		if handles[i].Dir == wd {
			found = &handles[i]
		}
	}
	if found == nil || !strings.Contains(found.Handle, res.JobID) {
		t.Fatalf("liveShellHandles() = %+v, want an entry for job %s at %s", handles, res.JobID, wd)
	}

	_, _ = jm.Stop(res.JobID)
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
	jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
	se := newDelayedExitStreamingExecutor()
	res := runShell(context.Background(), jm, se, shelltool.Request{
		Command:      "sleep 30",
		Background:   true,
		MaxRuntimeMS: 50,
	})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want background job", res)
	}
	clk.BlockUntil(1)

	if _, err := jm.Stop(res.JobID); err != nil {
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
	res := runShell(ctx, jm, se, shelltool.Request{Command: "delayed success", Background: true})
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
	output, _, _, err := jm.ReadOutput(res.JobID, 1024)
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

	resultCh := make(chan shelltool.Result, 1)
	go func() {
		resultCh <- runShell(ctx, jm, se, shelltool.Request{Command: "sleep 30", BlockTimeoutMS: 5000})
	}()

	select {
	case <-se.started:
	case <-time.After(30 * time.Second):
		t.Fatal("streaming executor did not start")
	}
	cancel()

	var res shelltool.Result
	select {
	case res = <-resultCh:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after cancellation")
	}
	if res.Status != string(jobstore.StatusStopped) || res.Reason != "cancelled" || res.RunningInBackground {
		t.Fatalf("res = %+v, want stopped/cancelled foreground", res)
	}
	if se.signals.Load() == 0 {
		t.Fatal("foreground cancellation did not signal the shell")
	}
	if jobs := jm.Listing().List(jobview.Filter{}); len(jobs) != 0 {
		t.Fatalf("cancelled foreground job must not be durable, got %+v", jobs)
	}
	assertNoShellJobArtifacts(t, jm)
}

// TestRunShellReachesTheArgvFastPath pins the runtime choice at the boundary that
// matters: the shell tool does not call ExecCommand. registerShellTools selects
// the StreamingExecutor and runShell calls StreamCommand, so a runtime choice made
// only in ExecCommand left every ordinary shell tool call paying the
// `bash -o pipefail -c` wrapper (#6447).
//
// The route is observed through $SHLVL, which only a shell sets. The program
// under test is printenv, not a script: a `#!/bin/sh` fixture would set SHLVL
// itself wherever /bin/sh is bash, which reports a shell on the argv route too.
// The child environment is built from a core-only policy that carries no SHLVL
// in, so a value means bash ran the command and an empty one means printenv ran
// as argv. A PID assertion cannot show this: bash execs a lone simple command, so
// the parent is the same either way.
func TestRunShellReachesTheArgvFastPath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process tree only")
	}
	root := t.TempDir()
	if _, err := exec.LookPath("printenv"); err != nil {
		t.Skip("printenv not available")
	}

	jm := newTestJM(t)
	env := execenv.NewLocalExecutionEnvironment(root)
	// A controlled child environment: the platform's tools on PATH. It rides
	// LoginPATH because that is the session's developer-PATH override, so the
	// test depends on nothing this process happens to have exported.
	env.EnvPolicy = execenv.EnvPolicyCoreOnly
	env.LoginPATH = strings.Join([]string{"/usr/local/bin", "/usr/bin", "/bin"}, string(os.PathListSeparator))
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.Cleanup)

	// A lone program runs as argv, and no shell ran, so the child environment
	// carries no SHLVL for printenv to print.
	res := runShell(context.Background(), jm, env, shelltool.Request{Command: "printenv", BlockTimeoutMS: 5000})
	if res.Settle != nil {
		_ = res.Settle(false)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("shell tool result = %+v, want completed", res)
	}
	if got := res.Output; strings.Contains(got, "SHLVL=") {
		t.Fatalf("`printenv` through the shell tool printed a SHLVL (%q) — a shell ran the command", got)
	}

	// A command with a pipe still needs the shell, so bash sets SHLVL itself.
	res = runShell(context.Background(), jm, env, shelltool.Request{Command: "printenv | grep ^SHLVL=", BlockTimeoutMS: 5000})
	if res.Settle != nil {
		_ = res.Settle(false)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("shell tool result = %+v, want completed", res)
	}
	if got := res.Output; !strings.Contains(got, "SHLVL=") {
		t.Fatalf("`printenv | grep ^SHLVL=` through the shell tool printed %q, want a SHLVL — a pipe must keep the shell", got)
	}
}

func backgroundFromJournal(t *testing.T, jm *jobmgr.Manager, id string) bool {
	t.Helper()
	events, err := jobstore.ReadEvents(filepath.Join(jm.Dir(), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	record := jobstore.Fold(events)[id]
	if record == nil {
		t.Fatalf("missing durable job %s", id)
	}
	return record.Background
}

func TestRunShellImmediateBackgroundRetainsEligibility(t *testing.T) {
	t.Parallel()
	jm, env := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.Close() })
	result := runShell(t.Context(), jm, env, shelltool.Request{
		Command: "printf 'background evidence\\n'", Background: true,
	})
	if result.JobID == "" || !result.RunningInBackground {
		t.Fatalf("background handoff: %+v", result)
	}
	if !backgroundFromJournal(t, jm, result.JobID) {
		t.Fatal("handoff acknowledged without durable background evidence")
	}
	waitForShellDone(t, jm, result.JobID)
	if !backgroundFromJournal(t, jm, result.JobID) {
		t.Fatal("completion lost background evidence")
	}
}

func TestRunShellForegroundRetentionIsNotBackground(t *testing.T) {
	t.Parallel()
	jm, env := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.Close() })
	result := runShell(t.Context(), jm, env, shelltool.Request{Command: "printf retained-output", BlockTimeoutMS: 5000})
	if result.RunningInBackground || result.Status != string(jobstore.StatusCompleted) || result.Settle == nil {
		t.Fatalf("foreground result: %+v", result)
	}
	id := result.Settle(true)
	if id == "" || backgroundFromJournal(t, jm, id) {
		t.Fatalf("retained foreground output is missing or claimed background evidence: %q", id)
	}
	output, _, _, err := jm.ReadOutput(id, 1024)
	if err != nil || output != "retained-output" {
		t.Fatalf("retained output = %q, error = %v", output, err)
	}
}

// awaitShellReady observes a real command's readiness file, written after its
// output. Waiting on process completion then drains that output before assertions.
func awaitShellReady(t *testing.T, env execenv.StreamingExecutor) {
	t.Helper()
	root := env.(*execenv.LocalExecutionEnvironment).WorkingDirectory()
	testwait.Until(t, "real shell readiness file", func() bool {
		_, err := os.Stat(filepath.Join(root, "ready"))
		return err == nil
	})
}

func receiveShellResult(t *testing.T, results <-chan shelltool.Result) shelltool.Result {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(30 * time.Second):
		t.Fatal("shell did not return after staged transition")
		return shelltool.Result{}
	}
}

func TestRunShellForegroundRuntimeLimitIsNotBackground(t *testing.T) {
	t.Parallel()
	jm, env, clk := newFakeClockShellTestRig(t)
	t.Cleanup(func() { _ = jm.Close() })
	results := make(chan shelltool.Result, 1)
	go func() {
		results <- runShell(t.Context(), jm, env, shelltool.Request{
			Command: "printf runtime-output; touch ready; sleep 30", BlockTimeoutMS: 5000, MaxRuntimeMS: 500,
		})
	}()
	clk.BlockUntil(2)
	awaitShellReady(t, env)
	clk.Advance(500 * time.Millisecond)
	result := receiveShellResult(t, results)
	if result.Status != string(jobstore.StatusStopped) || result.Reason != "run_timeout" || result.RunningInBackground || result.JobID == "" {
		t.Fatalf("foreground runtime result: %+v", result)
	}
	if backgroundFromJournal(t, jm, result.JobID) {
		t.Fatal("foreground runtime limit claimed background evidence")
	}
	record := loadShellRecord(t, jm, result.JobID)
	if record.Status != jobstore.StatusStopped || record.Reason != "run_timeout" || result.Output != "runtime-output" {
		t.Fatalf("foreground runtime outcome/output changed: %+v, output %q", record, result.Output)
	}
}

func TestRunShellForegroundCancellationIsNotBackground(t *testing.T) {
	t.Parallel()
	jm, env, clk := newFakeClockShellTestRig(t)
	t.Cleanup(func() { _ = jm.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	results := make(chan shelltool.Result, 1)
	go func() {
		results <- runShell(ctx, jm, env, shelltool.Request{Command: "printf cancelled-output; touch ready; sleep 30", BlockTimeoutMS: 5000})
	}()
	clk.BlockUntil(1)
	awaitShellReady(t, env)
	cancel()
	result := receiveShellResult(t, results)
	if result.Status != string(jobstore.StatusStopped) || result.Reason != "cancelled" || result.RunningInBackground || result.JobID != "" || result.Output != "cancelled-output" {
		t.Fatalf("cancelled foreground result: %+v", result)
	}
	if records, err := jm.Store().Load(); err != nil || len(records) != 0 {
		t.Fatalf("cancelled foreground has durable records: %+v, error %v", records, err)
	}
	assertNoShellJobArtifacts(t, jm)
}

func TestRunShellBackgroundOutcomesRetainEligibility(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, command, reason string
		status                jobstore.Status
		exit                  int
	}{
		{"exit zero", "printf exit-output", "exit_zero", jobstore.StatusCompleted, 0},
		{"exit seven", "printf exit-output; exit 7", "exit_nonzero", jobstore.StatusCommandExitedNonzero, 7},
		{"runtime limit", "printf exit-output; touch ready; sleep 30", "run_timeout", jobstore.StatusStopped, -1},
		{"parent stop", "printf exit-output; touch ready; sleep 30", "stopped_by_parent", jobstore.StatusCancelled, -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			jm, env, clk := newFakeClockShellTestRig(t)
			t.Cleanup(func() { _ = jm.Close() })
			args := shelltool.Request{Command: test.command, Background: true}
			if test.reason == "run_timeout" {
				args.MaxRuntimeMS = 500
			}
			result := runShell(t.Context(), jm, env, args)
			if result.JobID == "" || !result.RunningInBackground {
				t.Fatalf("background result: %+v", result)
			}
			if test.reason == "run_timeout" || test.reason == "stopped_by_parent" {
				awaitShellReady(t, env)
				if test.reason == "run_timeout" {
					clk.BlockUntil(1)
					clk.Advance(500 * time.Millisecond)
				} else if _, err := jm.Stop(result.JobID); err != nil {
					t.Fatal(err)
				}
			}
			waitForShellDone(t, jm, result.JobID)
			record := loadShellRecord(t, jm, result.JobID)
			if record.Status != test.status || record.Reason != test.reason || record.ExitCode == nil || *record.ExitCode != test.exit {
				t.Fatalf("terminal record = %+v, want %s/%s/%d", record, test.status, test.reason, test.exit)
			}
			if !backgroundFromJournal(t, jm, result.JobID) {
				t.Fatal("terminal outcome lost durable background evidence")
			}
		})
	}
}

func TestRunShellBackgroundStartFailureDoesNotAcknowledge(t *testing.T) {
	t.Parallel()
	jm, env := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.Close() })
	attempts := failAppendN(jm, jobstore.EventJobStarted, 1)
	result := runShell(t.Context(), jm, env, shelltool.Request{Command: "sleep 30", Background: true})
	if result.Status != string(jobstore.StatusFailed) || result.Reason != "start_failed" || result.JobID != "" || result.RunningInBackground || attempts.Load() != 1 {
		t.Fatalf("start failure result: %+v, attempts %d", result, attempts.Load())
	}
	if records, err := jm.Store().Load(); err != nil || len(records) != 0 {
		t.Fatalf("failed start retained a record: %+v, error %v", records, err)
	}
	assertNoShellJobArtifacts(t, jm)
}

func TestRunShellBackgroundForwardFailureDoesNotAcknowledge(t *testing.T) {
	t.Parallel()
	jm, env := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.Close() })
	jm.TestSetParentJobID("parent")
	jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
		return func(jobstore.Event) error { return errors.New("transport unavailable") }
	}})
	result := runShell(t.Context(), jm, env, shelltool.Request{Command: "sleep 30", Background: true})
	if result.Status != string(jobstore.StatusFailed) || result.Reason != "start_failed" || result.JobID != "" || result.RunningInBackground {
		t.Fatalf("forward failure acknowledged background handoff: %+v", result)
	}
	records, err := jm.Store().Load()
	if err != nil || len(records) != 1 {
		t.Fatalf("failed forward records: %+v, error %v", records, err)
	}
	for id, record := range records {
		if record.Status != jobstore.StatusFailed || record.Reason != "forward_failed" || record.TerminalGen == "" || shellReceiptHeld(jm, id) {
			t.Fatalf("forward failure cleanup/outcome changed: %+v", record)
		}
		if !backgroundFromJournal(t, jm, id) {
			t.Fatal("local failed forward lost durable start evidence")
		}
	}
	if jm.HasLiveRuns() {
		t.Fatal("failed forward left live jobs")
	}
}

func TestRunShellBackgroundForwardedAndReopenedEvidence(t *testing.T) {
	t.Parallel()
	jm, env := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.Close() })
	parentPath := filepath.Join(t.TempDir(), "jobs.jsonl")
	parent, err := jobstore.OpenNoSync(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = parent.Close() })
	jm.BindDelegateParent(nil, "parent-delegate", nil, parent.Append, nil)
	result := runShell(t.Context(), jm, env, shelltool.Request{Command: "printf forwarded-output", Background: true})
	if result.JobID == "" || !result.RunningInBackground {
		t.Fatalf("forwarded launch: %+v", result)
	}
	waitForShellDone(t, jm, result.JobID)
	owner := loadShellRecord(t, jm, result.JobID)
	forwardedEvents, err := jobstore.ReadEvents(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	forwarded := jobstore.Fold(forwardedEvents)[result.JobID]
	if forwarded == nil || !forwarded.Background || !backgroundFromJournal(t, jm, result.JobID) {
		t.Fatalf("forwarded journal lost background evidence: %+v", forwarded)
	}
	if forwarded.OwnerSessionID != jm.SessionID() || forwarded.ParentDelegateID != "parent-delegate" ||
		forwarded.ParentJobID != owner.ParentJobID || forwarded.VisibleToSession != owner.VisibleToSession ||
		forwarded.OriginTurnID != owner.OriginTurnID || forwarded.OriginToolCallID != owner.OriginToolCallID ||
		forwarded.OriginItemID != owner.OriginItemID || forwarded.Status != owner.Status || forwarded.TerminalGen != owner.TerminalGen {
		t.Fatalf("forwarded identity or terminal generation differs: owner %+v, parent %+v", owner, forwarded)
	}
	if err := jm.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := jobstore.OpenNoSync(filepath.Join(jm.Dir(), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	records, err := reopened.Load()
	if err != nil || records[result.JobID] == nil || !records[result.JobID].Background {
		t.Fatalf("reopened store lost evidence: %+v, error %v", records, err)
	}
	fresh, err := jobmgr.NewNoSync(filepath.Dir(filepath.Dir(jm.Dir())), jm.SessionID(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	record := loadShellRecord(t, fresh, result.JobID)
	if !record.Background || record.Status != jobstore.StatusCompleted || record.Reason != "exit_zero" || record.TerminalGen != owner.TerminalGen {
		t.Fatalf("fresh manager lost eligibility or terminal evidence: %+v", record)
	}
	output, _, _, err := fresh.ReadOutput(result.JobID, 1024)
	if err != nil || output != "forwarded-output" {
		t.Fatalf("fresh manager output = %q, error %v", output, err)
	}
}

func TestRunShellBackgroundTerminalRetryPreservesEligibility(t *testing.T) {
	t.Parallel()
	jm, env, clk := newFakeClockShellTestRig(t)
	t.Cleanup(func() { _ = jm.Close() })
	attempts := failAppendN(jm, jobstore.EventJobFinished, 1)
	result := runShell(t.Context(), jm, env, shelltool.Request{Command: "printf retry-output", Background: true})
	if result.JobID == "" || !result.RunningInBackground {
		t.Fatalf("background retry launch: %+v", result)
	}
	clk.BlockUntil(1)
	clk.Advance(time.Second)
	waitForShellDone(t, jm, result.JobID)
	events, err := jobstore.ReadEvents(filepath.Join(jm.Dir(), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var terminalCount int
	for _, event := range events {
		if event.JobID == result.JobID && event.Kind == jobstore.EventJobFinished {
			terminalCount++
		}
	}
	record := jobstore.Fold(events)[result.JobID]
	if attempts.Load() != 2 || terminalCount != 1 || record == nil || record.TerminalGen == "" || record.Status != jobstore.StatusCompleted || record.Reason != "exit_zero" {
		t.Fatalf("terminal retry authority changed: attempts %d, terminals %d, record %+v", attempts.Load(), terminalCount, record)
	}
	if !record.Background {
		t.Fatal("terminal retry lost background evidence")
	}
}

func TestShellDetachedLeavesNoDurableBackgroundJob(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	if reporter, ok := s.env.(interface{ DetachSupported() bool }); !ok || !reporter.DetachSupported() {
		t.Skip("detached execution is unsupported in this environment")
	}
	result := s.reg.ExecuteCall(t.Context(), s.env, llm.ToolCallData{
		ID: "detached-boundary", Name: "shell",
		Arguments: json.RawMessage(`{"command":"exec true","mode":"detached"}`),
	})
	if result.IsError {
		t.Fatalf("detached shell: %s", result.Output)
	}
	var detached shelltool.DetachedState
	if err := json.Unmarshal(toolResultJSON(result), &detached); err != nil {
		t.Fatal(err)
	}
	if detached.PID <= 0 || detached.Mode != "detached" {
		t.Fatalf("detached result: %+v", detached)
	}
	s.mu.Lock()
	done := s.detachedProcesses[0].done
	s.mu.Unlock()
	<-done
	if events, err := s.jobManager.Store().LoadEvents(); err != nil || len(events) != 0 {
		t.Fatalf("detached command introduced managed journal events: %+v, error %v", events, err)
	}
}

// liveShellBackground reads handoff evidence from the running-map record.
// Journal assertions independently check its durable counterpart.
func liveShellBackground(t *testing.T, jm *jobmgr.Manager, jobID string) bool {
	t.Helper()
	row, live := jm.ObserveRunningJob(jobID, "")
	if !live {
		t.Fatalf("job %s is not in the running map", jobID)
	}
	return row.Background
}

// TestRunShellPromotionMarksRecordBackground pins that a foreground command
// promoted at the block timeout is recorded as running in the background. The
// promotion returns RunningInBackground:true to the model; a record that still
// says foreground lies about execution mode to everything that reads it.
func TestRunShellPromotionMarksRecordBackground(t *testing.T) {
	t.Parallel()
	jm, se, clk := newFakeClockShellTestRig(t)
	resCh := make(chan shelltool.Result, 1)
	go func() {
		resCh <- runShell(context.Background(), jm, se, shelltool.Request{Command: "sleep 30", BlockTimeoutMS: 100})
	}()
	clk.BlockUntil(1)
	clk.Advance(time.Second)

	var res shelltool.Result
	select {
	case res = <-resCh:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after foreground timeout")
	}
	if res.Reason != "foreground_timeout" {
		t.Fatalf("res = %+v, want a promoted job", res)
	}
	t.Cleanup(func() {
		_, _ = jm.Stop(res.JobID)
		waitForShellDone(t, jm, res.JobID)
	})
	if !liveShellBackground(t, jm, res.JobID) {
		t.Fatal("promoted job's live record has Background=false; the record contradicts RunningInBackground:true")
	}
	if !backgroundFromJournal(t, jm, res.JobID) {
		t.Fatal("promotion acknowledged without durable background evidence")
	}
	_, _ = jm.Stop(res.JobID)
	waitForShellDone(t, jm, res.JobID)
	if !backgroundFromJournal(t, jm, res.JobID) {
		t.Fatal("promotion lost background evidence after stop")
	}
}

// TestRunShellBackgroundModeStillMarksRecord pins the pre-existing half: an
// explicit mode:"background" launch stamps the record at creation.
func TestRunShellBackgroundModeStillMarksRecord(t *testing.T) {
	t.Parallel()
	jm, se, _ := newFakeClockShellTestRig(t)
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "sleep 30", Background: true})
	if res.JobID == "" {
		t.Fatalf("res = %+v, want a running background job", res)
	}
	t.Cleanup(func() {
		_, _ = jm.Stop(res.JobID)
		waitForShellDone(t, jm, res.JobID)
	})
	if !liveShellBackground(t, jm, res.JobID) {
		t.Fatal("explicit background job's live record has Background=false")
	}
	if !backgroundFromJournal(t, jm, res.JobID) {
		t.Fatal("background launch acknowledged without durable background evidence")
	}
	_, _ = jm.Stop(res.JobID)
	waitForShellDone(t, jm, res.JobID)
	if !backgroundFromJournal(t, jm, res.JobID) {
		t.Fatal("background launch lost evidence after stop")
	}
}

// A process exit and the runtime limit can land together. Whichever order the
// select sees them in, the run is a runtime-limit stop that is recorded as a
// durable stopped job.
func TestRunShellRuntimeLimitDecidesAnExitThatRacesIt(t *testing.T) {
	t.Parallel()
	t.Run("process exit", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		t.Cleanup(func() { _ = jm.Close() })
		jm.SetTestHooks(jobmgr.TestHooks{ShellBeforeWaitTimeoutDecision: func(timedOut *atomic.Bool) { timedOut.Store(true) }})
		res := runShell(context.Background(), jm, &scriptedShellExecutor{exitCode: 143}, shelltool.Request{Command: "wait-race"})
		assertStoppedByRuntimeLimit(t, jm, res)
	})
	t.Run("block timeout", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		t.Cleanup(func() { _ = jm.Close() })
		clk := agenttest.NewFakeClock()
		jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
		exec := newSignalCompletesStreamingExecutor()
		jm.SetTestHooks(jobmgr.TestHooks{ShellBeforeBlockTimeoutDecision: func(timedOut *atomic.Bool) {
			timedOut.Store(true)
			exec.once.Do(func() { close(exec.done) })
		}})
		result := make(chan shelltool.Result, 1)
		go func() {
			result <- runShell(context.Background(), jm, exec, shelltool.Request{Command: "block-race", BlockTimeoutMS: 1})
		}()
		clk.BlockUntil(1)
		clk.Advance(time.Second)
		assertStoppedByRuntimeLimit(t, jm, receiveShellResult(t, result))
	})
}

func assertStoppedByRuntimeLimit(t *testing.T, jm *jobmgr.Manager, res shelltool.Result) {
	t.Helper()
	if res.JobID == "" || res.Status != string(jobstore.StatusStopped) || res.Reason != "run_timeout" {
		t.Fatalf("result = %+v, want a durable stopped/run_timeout job", res)
	}
	if rec := loadShellRecord(t, jm, res.JobID); rec.Status != jobstore.StatusStopped || rec.Reason != "run_timeout" {
		t.Fatalf("record = %+v, want stopped/run_timeout", rec)
	}
}

// A kept foreground shell whose terminal record cannot be written is retried
// until it is durable, and the retry stops when the store has been closed.
func TestFinalizeKeptSyncUntilDurableRetriesAndStopsOnClosedStore(t *testing.T) {
	t.Parallel()
	t.Run("converges after a transient fault", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		clk := agenttest.NewFakeClock()
		jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
		jm.SetCloseGrace(0)
		t.Cleanup(func() { _ = jm.Close() })
		run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "retry-success"})
		if err != nil {
			t.Fatal(err)
		}
		if err := jm.CommitDelayedShell(run); err != nil {
			t.Fatal(err)
		}
		failAppendN(jm, jobstore.EventJobFinished, 1)

		done := make(chan struct{})
		go func() {
			defer close(done)
			jm.KeptSyncFinalization(run, jobstore.StatusFailed, "retry", nil).UntilDurable(jm.Clock())
		}()
		// The first failed write must leave the retry waiting on the backoff;
		// finishing first means it gave up.
		waiting := make(chan struct{})
		go func() {
			clk.BlockUntil(1)
			close(waiting)
		}()
		select {
		case <-waiting:
		case <-done:
			t.Fatal("finalizeKeptSyncUntilDurable returned instead of retrying after a failed write")
		}
		clk.Advance(job.FinalizeBackoff(0))
		waitForTestSignal(t, done, "the retried finish to be recorded")
		if rec := loadShellRecord(t, jm, run.Rec.JobID); rec.Status != jobstore.StatusFailed || rec.Reason != "retry" {
			t.Fatalf("record = %+v, want failed/retry", rec)
		}
	})
	t.Run("gives up on a closed store", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "closed-retry"})
		if err != nil {
			t.Fatal(err)
		}
		if err := jm.CloseStoreOnly(); err != nil {
			t.Fatal(err)
		}
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			jm.KeptSyncFinalization(run, jobstore.StatusFailed, "closed", nil).UntilDurable(jm.Clock())
		}()
		waitForTestSignal(t, returned, "the retry to stop on a closed store")
		jm.DiscardDelayedShell(run)
	})
}

type waitErrorStreamingExecutor struct{}

func (waitErrorStreamingExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	_, _ = out.Write([]byte("partial"))
	return &execenv.StreamHandle{
		Wait:   func() (int, error) { return 0, errors.New("wait failed") },
		Signal: func() {},
	}, nil
}

func TestRunShellForegroundWaitErrorFailsJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res := runShell(context.Background(), jm, waitErrorStreamingExecutor{}, shelltool.Request{Command: "x", BlockTimeoutMS: 5000})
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
	res := runShell(context.Background(), jm, waitErrorStreamingExecutor{}, shelltool.Request{Command: "x", Background: true})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want background job", res)
	}
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusFailed || rec.Reason != "wait_failed" {
		t.Fatalf("record = %+v, want failed/wait_failed", rec)
	}
}

// immediateSleepClock is a fake clock whose sleeps return at once, so retry
// backoff needs no advancing while timers still wait for the test.
type immediateSleepClock struct{ *agenttest.FakeClock }

func (immediateSleepClock) Sleep(time.Duration) {}

func TestRunShellForegroundMaxRuntimeFinalizerFailureConvergesDetached(t *testing.T) {
	t.Parallel()
	jm, se, clk := newFakeClockShellTestRig(t)
	// Nothing advances the clock after a failure, so closing must not wait on it.
	jm.SetCloseGrace(0)
	t.Cleanup(func() { _ = jm.Close() })
	jm.SetTestHooks(jobmgr.TestHooks{Clock: immediateSleepClock{clk}})
	appendErr := errors.New("temporary append failure")
	var finishAttempts atomic.Int32
	var pendingAttempts atomic.Int32
	failuresBeforeSuccess := int32(job.FinalizeAttempts + 2)
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(origAppend func(jobstore.Event) error) func(jobstore.Event) error {
		return func(e jobstore.Event) error {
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
	}})

	results := make(chan shelltool.Result, 1)
	go func() {
		results <- runShell(context.Background(), jm, se, shelltool.Request{
			Command:        "printf timeout-retry; touch ready; sleep 30",
			BlockTimeoutMS: 5000,
			MaxRuntimeMS:   100,
		})
	}()
	awaitShellReady(t, se)
	testwait.Until(t, "the runtime limit and the foreground wait to be armed", func() bool {
		return clk.BlockedCount() >= 2
	})
	clk.Advance(100 * time.Millisecond)
	res := receiveShellResult(t, results)
	if res.JobID == "" {
		t.Fatal("max runtime finalize failure must still return the durable job_id")
	}
	if res.Status != string(jobstore.StatusFailed) || res.Reason != "finalize_failed" || res.TimedOut || !res.RunningInBackground {
		t.Fatalf("res = %+v, want failed/finalize_failed/not_timed_out/background", res)
	}
	if finishAttempts.Load() < job.FinalizeAttempts {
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
	output, _, _, err := jm.ReadOutput(res.JobID, 1024)
	if err != nil {
		t.Fatalf("readOutput: %v", err)
	}
	if output != "timeout-retry" {
		t.Fatalf("output = %q, want preserved runtime log", output)
	}
}

func TestRunShellDetachedFinalizerRetriesUntilDurable(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	appendErr := errors.New("temporary append failure")
	var finishAttempts atomic.Int32
	var pendingAttempts atomic.Int32
	failuresBeforeSuccess := int32(job.FinalizeAttempts + 2)
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(origAppend func(jobstore.Event) error) func(jobstore.Event) error {
		return func(e jobstore.Event) error {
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
	}})

	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "printf retry", Background: true})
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

// A background shell whose start cannot be forwarded to its parent is recorded
// as failed with the forward_failed reason and does not stay in the running set.
func TestJobCommitDelayedShellForwardFaultRecordsFailedStart(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.TestSetParentJobID("parent")
	want := errors.New("forward fault")
	jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
		return func(jobstore.Event) error { return want }
	}})
	run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "true", Background: true})
	if err != nil {
		t.Fatal(err)
	}

	err = jm.CommitDelayedShell(run)
	if !errors.Is(err, jobmgr.ErrDelayedShellStartForwardFailed) || !errors.Is(err, want) || errors.Is(err, jobmgr.ErrDelayedShellStartForwardTerminalFailed) {
		t.Fatalf("commitDelayedShell = %v, want the delayed start forward failure wrapping the fault", err)
	}
	recs, err := loadStoredJobs(jm)
	if err != nil {
		t.Fatal(err)
	}
	got := recs[run.Rec.JobID]
	if got == nil || got.Status != jobstore.StatusFailed || got.Reason != "forward_failed" {
		t.Fatalf("journaled job = %+v, want failed/forward_failed", got)
	}
	if jm.HasLiveRuns() {
		t.Fatal("job stayed in the running set after its failed start was recorded")
	}
}

// When the failed start cannot be recorded either, the job stays running with
// forwarding disabled so a durable retry can still finish it, and that retry
// ends it as failed without ever forwarding to the parent.
func TestJobCommitDelayedShellDoubleStartFaultLeavesJobForDurableRetry(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.TestSetParentJobID("parent")
	forwardFault := errors.New("forward fault")
	appendFault := errors.New("terminal append fault")
	forwards := 0
	jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
		return func(jobstore.Event) error { forwards++; return forwardFault }
	}})
	failingTerminal := true
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(realAppend func(jobstore.Event) error) func(jobstore.Event) error {
		return func(e jobstore.Event) error {
			if failingTerminal && e.Kind == jobstore.EventJobFinished {
				return appendFault
			}
			return realAppend(e)
		}
	}})
	run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "true", Background: true})
	if err != nil {
		t.Fatal(err)
	}

	err = jm.CommitDelayedShell(run)
	if !errors.Is(err, jobmgr.ErrDelayedShellStartForwardTerminalFailed) || !errors.Is(err, forwardFault) || !errors.Is(err, appendFault) {
		t.Fatalf("commitDelayedShell = %v, want the terminal failure wrapping both faults", err)
	}
	if _, live := jm.JobDone(run.Rec.JobID); !live {
		t.Fatal("job left the running set although its failure was never recorded")
	}
	recs, err := loadStoredJobs(jm)
	if err != nil {
		t.Fatal(err)
	}
	got := recs[run.Rec.JobID]
	if got == nil || got.Status != jobstore.StatusRunning {
		t.Fatalf("journaled job = %+v, want the start recorded and still running", got)
	}

	failingTerminal = false
	if err := jm.Finalize(run.Rec.JobID, jobstore.StatusFailed, "forward_failed", nil); err != nil {
		t.Fatalf("durable retry: %v", err)
	}
	recs, err = loadStoredJobs(jm)
	if err != nil {
		t.Fatal(err)
	}
	got = recs[run.Rec.JobID]
	if got.Status != jobstore.StatusFailed || got.Reason != "forward_failed" {
		t.Fatalf("job after retry = %+v, want failed/forward_failed", got)
	}
	if jm.HasLiveRuns() {
		t.Fatal("job stayed running after the durable retry")
	}
	if forwards != 1 {
		t.Fatalf("forward attempts = %d, want only the failed start forward", forwards)
	}
}

// A background shell whose start record cannot be saved is not started: the
// caller sees the save failure, nothing is forwarded, and the job is not left
// running or journaled.
func TestJobCommitDelayedShellStartSaveFaultReportsFailureAndStartsNothing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.TestSetParentJobID("parent")
	fault := errors.New("start save fault")
	forwards := 0
	jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
		return func(jobstore.Event) error { forwards++; return nil }
	}})
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(func(jobstore.Event) error) func(jobstore.Event) error {
		return func(e jobstore.Event) error {
			if e.Kind == jobstore.EventJobStarted {
				return fault
			}
			return nil
		}
	}})
	run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "true", Background: true})
	if err != nil {
		t.Fatal(err)
	}

	if err := jm.CommitDelayedShell(run); !errors.Is(err, fault) {
		t.Fatalf("commitDelayedShell = %v, want the start save fault", err)
	}
	if forwards != 0 {
		t.Fatalf("forwarded %d events for a start that was never saved", forwards)
	}
	recs, err := loadStoredJobs(jm)
	if err != nil {
		t.Fatal(err)
	}
	if recs[run.Rec.JobID] != nil {
		t.Fatalf("journaled %+v for a start that was never saved", recs[run.Rec.JobID])
	}
}

func TestRunShellStartFailureIncludesDiagnostic(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	refusal := errors.New("sentinel-4cb5")
	res := runShell(context.Background(), jm, startErrorStreamingExecutor{refusal}, shelltool.Request{Command: "printf done", BlockTimeoutMS: 5000})
	if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" {
		t.Fatalf("result = %+v, want failed/start_failed", res)
	}
	if !strings.Contains(res.Output, refusal.Error()) {
		t.Fatalf("start failure output = %q, want diagnostic", res.Output)
	}

	formatted := shelltool.Render(res, shelltool.DefaultMaxChars, 0, shelltool.Notice{})
	if !formatted.IsError || !strings.Contains(formatted.Output, res.Output) {
		t.Fatalf("formatted start failure = %q, want diagnostic", formatted.Output)
	}
}

type startErrorStreamingExecutor struct{ err error }

func (e startErrorStreamingExecutor) StreamCommand(context.Context, string, string, map[string]string, io.Writer) (*execenv.StreamHandle, error) {
	return nil, e.err
}

// runShell that is refused before it launches anything reports start_failed with
// no job id, and leaves neither a journaled job nor an output file behind.
func TestRunShellRefusedBeforeLaunchLeavesNoJob(t *testing.T) {
	t.Parallel()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name    string
		ctx     context.Context
		prepare func(*jobmgr.Manager)
	}{
		{name: "canceled context", ctx: canceled},
		{name: "output store cannot be created", ctx: context.Background(), prepare: func(jm *jobmgr.Manager) {
			jm.SetTestHooks(jobmgr.TestHooks{CreateOutput: func(string, int64) (*jobstore.OutputStore, error) { return nil, errors.New("open output") }})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			if tc.prepare != nil {
				tc.prepare(jm)
			}
			res := runShell(tc.ctx, jm, &scriptedShellExecutor{}, shelltool.Request{Command: "x"})
			if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" || res.RunningInBackground {
				t.Fatalf("result = %+v, want failed/start_failed with no job", res)
			}
			assertNoShellJobArtifacts(t, jm)
			recs, err := loadStoredJobs(jm)
			if err != nil || len(recs) != 0 {
				t.Fatalf("journaled jobs = %+v, error = %v, want none", recs, err)
			}
		})
	}
}

// startedStreamingExecutor counts the commands it starts and stops.
type startedStreamingExecutor struct{ started, stopped atomic.Int32 }

func (e *startedStreamingExecutor) StreamCommand(context.Context, string, string, map[string]string, io.Writer) (*execenv.StreamHandle, error) {
	e.started.Add(1)
	done := make(chan struct{})
	var once sync.Once
	return &execenv.StreamHandle{
		Wait: func() (int, error) { <-done; return 0, nil },
		Signal: func() {
			once.Do(func() {
				e.stopped.Add(1)
				close(done)
			})
		},
	}, nil
}

// A background command whose job the journal cannot record fails with the
// journal's reason in its text, and is not kept. One the journal would refuse
// from the outset never runs.
func TestRunShellBackgroundCarriesTheJournalsRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		refuse func(*jobmgr.Manager, error)
		ran    int32
	}{
		{"before the command", func(jm *jobmgr.Manager, refusal error) {
			jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvents: func(func([]jobstore.Event) error) func([]jobstore.Event) error {
				return func([]jobstore.Event) error { return refusal }
			}})
		}, 0},
		{"after the command started", func(jm *jobmgr.Manager, refusal error) {
			jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(func(jobstore.Event) error) func(jobstore.Event) error {
				return func(jobstore.Event) error { return refusal }
			}})
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			refusal := errors.New("sentinel-7f3a")
			tc.refuse(jm, refusal)
			executor := &startedStreamingExecutor{}

			res := runShell(context.Background(), jm, executor, shelltool.Request{Command: "true", Background: true})
			if res.Status != string(jobstore.StatusFailed) || res.JobID != "" || res.RunningInBackground {
				t.Fatalf("result = %+v, want a failure that names no job", res)
			}
			if started, stopped := executor.started.Load(), executor.stopped.Load(); started != tc.ran || stopped != tc.ran {
				t.Fatalf("commands started and stopped = %d and %d, want %d of each", started, stopped, tc.ran)
			}
			formatted := shelltool.Render(res, shelltool.DefaultMaxChars, 0, shelltool.Notice{})
			state, ok := formatted.State.(shelltool.State)
			if !formatted.IsError || !strings.Contains(formatted.Output, refusal.Error()) || !ok || state.Output == nil || !strings.Contains(*state.Output, refusal.Error()) {
				t.Fatalf("tool result = %+v, want an error that carries the journal's refusal to the model and the person", formatted)
			}
			if records, err := jm.Store().Load(); err != nil || len(records) != 0 {
				t.Fatalf("recorded jobs = %+v, %v, want none", records, err)
			}
		})
	}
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

func TestRunShellBackgroundCloseDuringStartDoesNotCommitJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	// Virtual time never advances, so closeRuntimeState's grace timer never
	// expires on its own: close waits on the released start's real
	// completion instead of racing a wall-clock window.
	jm.SetTestHooks(jobmgr.TestHooks{Clock: agenttest.NewFakeClock()})
	se := newBlockingStartStreamingExecutor()

	resultCh := make(chan shelltool.Result, 1)
	go func() {
		resultCh <- runShell(context.Background(), jm, se, shelltool.Request{Command: "sleep 30", Background: true})
	}()

	select {
	case <-se.started:
	case <-time.After(30 * time.Second):
		t.Fatal("streaming executor did not start")
	}

	closeCh := make(chan error, 1)
	go func() {
		closeCh <- jm.Close()
	}()
	waitForJobManagerClosing(t, jm)
	close(se.release)

	var res shelltool.Result
	select {
	case res = <-resultCh:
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
	case <-time.After(30 * time.Second):
		t.Fatal("job manager close did not finish")
	}

	store, err := jobstore.OpenNoSync(filepath.Join(jm.Dir(), "jobs.jsonl"))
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

// Committing a delayed shell twice journals its start once, and a run that was
// discarded is not committed afterwards.
func TestCommitDelayedShellJournalsTheStartOnce(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "idempotent-commit"})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := jm.CommitDelayedShell(run); err != nil {
			t.Fatal(err)
		}
	}
	jm.DiscardDelayedShell(run)
	if err := jm.CommitDelayedShell(run); err != nil {
		t.Fatalf("commit of a discarded run: %v", err)
	}
	stored := loadJobStoreEvents(t, jm)
	starts := 0
	for _, ev := range stored {
		if ev.Kind == jobstore.EventJobStarted {
			starts++
		}
	}
	if starts != 1 {
		t.Fatalf("journaled %d starts, want one", starts)
	}
}

func TestCommitDelayedShellAfterCloseAbandonmentFails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "sleep 30", Background: true})
	if err != nil {
		t.Fatalf("newDelayedShell: %v", err)
	}
	jm.TestSetClosing(true)
	jm.TestRemoveRun(run.Rec.JobID)
	defer func() {
		_ = run.Output.Close()
		_ = jobstore.RemoveOutputArtifacts(run.Rec.OutputPath)
		run.CloseDone()
	}()

	if err := jm.CommitDelayedShell(run); !errors.Is(err, jobmgr.ErrClosing) {
		t.Fatalf("commitDelayedShell error = %v, want %v", err, jobmgr.ErrClosing)
	}
}

func TestDiscardDelayedShellAfterAbandonDoesNotPanic(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("newDelayedShell: %v", err)
	}
	done := run.Done()

	jm.AbandonRunningJobs()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("abandonRunningJobs did not close delayed shell done channel")
	}
	jm.DiscardDelayedShell(run)
}

// A foreground shell that has to become a durable job (it hit its runtime limit
// or its block timeout) reports start_failed when its start cannot be recorded,
// and the journal ends in the state each fault leaves behind: nothing when the
// start append failed, a failed job when only forwarding failed, and a job that
// a durable retry still moves to failed when the failure record itself failed.
func TestRunShellForegroundStartRecordFaultsReportStartFailed(t *testing.T) {
	t.Parallel()
	paths := []struct {
		name  string
		args  shelltool.Request
		timer int
	}{
		{name: "runtime limit", args: shelltool.Request{Command: "x", MaxRuntimeMS: 1, BlockTimeoutMS: 5000}, timer: 2},
		{name: "block timeout", args: shelltool.Request{Command: "x", BlockTimeoutMS: 1}, timer: 1},
	}
	for _, path := range paths {
		for _, mode := range []string{"start append", "forward", "failure record"} {
			t.Run(path.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				jm := newTestJM(t)
				clk := agenttest.NewFakeClock()
				jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})
				jm.SetCloseGrace(0)
				t.Cleanup(func() { _ = jm.Close() })
				switch mode {
				case "start append":
					failAppendN(jm, jobstore.EventJobStarted, 1)
				default:
					jm.TestSetParentJobID("parent")
					jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
						return func(jobstore.Event) error { return errors.New("forward fault") }
					}})
					if mode == "failure record" {
						failAppendN(jm, jobstore.EventJobFinished, 1)
					}
				}

				result := make(chan shelltool.Result, 1)
				go func() {
					result <- runShell(context.Background(), jm, newSignalCompletesStreamingExecutor(), path.args)
				}()
				clk.BlockUntil(path.timer)
				clk.Advance(time.Second)
				res := receiveShellResult(t, result)
				if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" {
					t.Fatalf("result = %+v, want failed/start_failed with no job", res)
				}
				switch mode {
				case "start append":
					assertNoShellJobArtifacts(t, jm)
					recs, err := loadStoredJobs(jm)
					if err != nil || len(recs) != 0 {
						t.Fatalf("journaled jobs = %+v, error = %v, want none", recs, err)
					}
				default:
					assertSoleJobEndsForwardFailed(t, jm)
				}
			})
		}
	}
}

// A background shell whose failure to start cannot be recorded or forwarded
// reports start_failed and is moved to failed by a durable retry.
func TestRunShellBackgroundTerminalForwardFaultReportsStartFailed(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.Close() })
	jm.TestSetParentJobID("parent")
	jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
		return func(jobstore.Event) error { return errors.New("forward fault") }
	}})
	failAppendN(jm, jobstore.EventJobFinished, 1)

	res := runShell(context.Background(), jm, &scriptedShellExecutor{}, shelltool.Request{Command: "x", Background: true})
	if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" || res.RunningInBackground {
		t.Fatalf("result = %+v, want failed/start_failed with no job", res)
	}
	assertSoleJobEndsForwardFailed(t, jm)
}

// assertSoleJobEndsForwardFailed waits for the one journaled job to finish and
// checks that it was recorded as failed to forward and is no longer running.
func assertSoleJobEndsForwardFailed(t *testing.T, jm *jobmgr.Manager) {
	t.Helper()
	recs, err := loadStoredJobs(jm)
	if err != nil || len(recs) != 1 {
		t.Fatalf("journaled jobs = %+v, error = %v, want one", recs, err)
	}
	for jobID := range recs {
		waitForShellDone(t, jm, jobID)
		if rec := loadShellRecord(t, jm, jobID); rec.Status != jobstore.StatusFailed || rec.Reason != "forward_failed" {
			t.Fatalf("record = %+v, want failed/forward_failed", rec)
		}
	}
	if jm.HasLiveRuns() {
		t.Fatal("running jobs remain, want none")
	}
}

// neverStartingExecutor is a command whose sandbox is still being set up when its
// context ends.
type neverStartingExecutor struct{}

func (neverStartingExecutor) StreamCommand(ctx context.Context, _, _ string, _ map[string]string, _ io.Writer) (*execenv.StreamHandle, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A shell command's runtime limit covers its start: one still starting when its
// time runs out is stopped and reported as any other that ran out of time.
func TestRunShellTimeoutCoversTheStart(t *testing.T) {
	t.Parallel()
	for name, background := range map[string]bool{"foreground": false, "background": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			res := runShell(t.Context(), jm, neverStartingExecutor{}, shelltool.Request{Command: "x", MaxRuntimeMS: 20, Background: background})
			if res.Status != string(jobstore.StatusStopped) || res.Reason != "run_timeout" || res.RunningInBackground {
				t.Fatalf("result = %+v, want a stopped job that ran out of time", res)
			}
			if rec := loadShellRecord(t, jm, res.JobID); rec.Status != jobstore.StatusStopped || rec.Reason != "run_timeout" {
				t.Errorf("the job is recorded as %s, %s", rec.Status, rec.Reason)
			}
		})
	}
}
