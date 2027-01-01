package agent

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/internal/testwait"
)

// A process exit and the runtime limit can land together. Whichever order the
// select sees them in, the run is a runtime-limit stop that is recorded as a
// durable stopped job.
func TestRunShellRuntimeLimitDecidesAnExitThatRacesIt(t *testing.T) {
	t.Parallel()
	t.Run("process exit", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		t.Cleanup(func() { _ = jm.close() })
		jm.shellBeforeWaitTimeoutDecision = func(timedOut *atomic.Bool) { timedOut.Store(true) }
		res := runShell(context.Background(), jm, &scriptedShellExecutor{exitCode: 143}, shelltool.Request{Command: "wait-race"})
		assertStoppedByRuntimeLimit(t, jm, res)
	})
	t.Run("block timeout", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		t.Cleanup(func() { _ = jm.close() })
		clk := agenttest.NewFakeClock()
		jm.clock = clk
		exec := newSignalCompletesStreamingExecutor()
		jm.shellBeforeBlockTimeoutDecision = func(timedOut *atomic.Bool) {
			timedOut.Store(true)
			exec.once.Do(func() { close(exec.done) })
		}
		result := make(chan shelltool.Result, 1)
		go func() {
			result <- runShell(context.Background(), jm, exec, shelltool.Request{Command: "block-race", BlockTimeoutMS: 1})
		}()
		clk.BlockUntil(1)
		clk.Advance(time.Second)
		assertStoppedByRuntimeLimit(t, jm, receiveShellResult(t, result))
	})
}

func assertStoppedByRuntimeLimit(t *testing.T, jm *jobManager, res shelltool.Result) {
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
		jm.clock = clk
		jm.closeGrace = 0
		t.Cleanup(func() { _ = jm.close() })
		run, err := jm.newDelayedShell(shelltool.Request{Command: "retry-success"})
		if err != nil {
			t.Fatal(err)
		}
		if err := jm.commitDelayedShell(run); err != nil {
			t.Fatal(err)
		}
		failAppendN(jm, jobstore.EventJobFinished, 1)

		done := make(chan struct{})
		go func() {
			defer close(done)
			jm.keptSyncFinalization(run, jobstore.StatusFailed, "retry", nil).UntilDurable(jm.clock)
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
		run, err := jm.newDelayedShell(shelltool.Request{Command: "closed-retry"})
		if err != nil {
			t.Fatal(err)
		}
		if err := jm.closeStoreOnly(); err != nil {
			t.Fatal(err)
		}
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			jm.keptSyncFinalization(run, jobstore.StatusFailed, "closed", nil).UntilDurable(jm.clock)
		}()
		waitForTestSignal(t, returned, "the retry to stop on a closed store")
		jm.discardDelayedShell(run)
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
	jm.closeGrace = 0
	t.Cleanup(func() { _ = jm.close() })
	jm.clock = immediateSleepClock{clk}
	appendErr := errors.New("temporary append failure")
	var finishAttempts atomic.Int32
	var pendingAttempts atomic.Int32
	failuresBeforeSuccess := int32(job.FinalizeAttempts + 2)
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
	output, _, _, err := jm.readOutput(res.JobID, 1024)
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
