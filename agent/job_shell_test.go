package agent

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	"primeradiant.com/evener/internal/testwait"
)

func newShellTestRig(t *testing.T) (*jobManager, execenv.StreamingExecutor) {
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

// waitForShellDone blocks until jobID has finished. Finalization removes the
// job from jm.runs before it resolves the stable-delegate receipt, enqueues
// the owner notification and closes done, so absence from the run registry is
// not a finish signal: a job that has already left it settles on its shell
// receipt and on the end of its notice emission instead. The emission spans
// the output's close, which can still write into the job's directory.
func waitForShellDone(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	done, live := shellDoneChannel(jm, jobID)
	if !live {
		waitForShellReceiptResolved(t, jm, jobID)
		testwait.Until(t, "job "+jobID+" to finish emitting its notices", func() bool {
			return !jm.hasNoticeEmissionInFlight()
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
func waitForAllJobsSettled(t *testing.T, jm *jobManager) {
	t.Helper()
	if jm == nil {
		return
	}
	jm.mu.Lock()
	dones := make([]<-chan struct{}, 0, jm.runs.Len())
	for _, run := range jm.runs.All() {
		if run != nil && run.Done() != nil {
			dones = append(dones, run.Done())
		}
	}
	for done := range jm.runs.Finishing() {
		if done != nil && !supervision.ChannelClosed(done) {
			dones = append(dones, done)
		}
	}
	jm.mu.Unlock()

	for _, done := range dones {
		testwait.Receive(t, "released background job to finish", done)
	}
	testwait.Until(t, "all background jobs and notice emissions to settle", func() bool {
		jm.mu.Lock()
		busy := jm.runs.Len() > 0
		if !busy {
			for done := range jm.runs.Finishing() {
				if !supervision.ChannelClosed(done) {
					busy = true
					break
				}
			}
		}
		jm.mu.Unlock()
		return !busy && !jm.hasNoticeEmissionInFlight()
	})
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
// delegate parent reserves shell work, so root-owned shells never hold one.
func shellReceiptHeld(jm *jobManager, jobID string) bool {
	shellReceiptPollHook.mu.Lock()
	fire := shellReceiptPollHook.fire
	shellReceiptPollHook.mu.Unlock()
	if fire != nil {
		fire(jobID)
	}
	jm.mu.Lock()
	controller, _ := jm.watchTree.(*delegateTreeController)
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
	if len(jm.listing().List(jobview.Filter{})) != 0 {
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
	if len(jm.listing().List(jobview.Filter{})) != 0 {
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
	if len(jm.listing().List(jobview.Filter{})) != 1 {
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

	jobs := jm.listing().List(jobview.Filter{})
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

	handles := jm.liveShellHandles()
	var found *liveWorkHandle
	for i := range handles {
		if handles[i].dir == wd {
			found = &handles[i]
		}
	}
	if found == nil || !strings.Contains(found.handle, res.JobID) {
		t.Fatalf("liveShellHandles() = %+v, want an entry for job %s at %s", handles, res.JobID, wd)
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
	res := runShell(context.Background(), jm, se, shelltool.Request{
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
	if jobs := jm.listing().List(jobview.Filter{}); len(jobs) != 0 {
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
