package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/internal/testwait"
)

func loadStoredJobs(t *testing.T, jm *jobManager) map[string]*jobstore.JobRecord {
	t.Helper()
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return recs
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
		prepare func(*jobManager)
	}{
		{name: "canceled context", ctx: canceled},
		{name: "output store cannot be created", ctx: context.Background(), prepare: func(jm *jobManager) {
			jm.createOutput = func(string, int64) (*jobstore.OutputStore, error) { return nil, errors.New("open output") }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			if tc.prepare != nil {
				tc.prepare(jm)
			}
			res := runShell(tc.ctx, jm, &scriptedShellExecutor{}, shellArgs{Command: "x"})
			if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" || res.RunningInBackground {
				t.Fatalf("result = %+v, want failed/start_failed with no job", res)
			}
			assertNoShellJobArtifacts(t, jm)
			if recs := loadStoredJobs(t, jm); len(recs) != 0 {
				t.Fatalf("journaled jobs = %+v, want none", recs)
			}
		})
	}
}

func TestClampShellBlockTimeoutMS(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want int }{
		{0, defaultShellBlockTimeoutMS},
		{-1, minShellBlockTimeoutMS},
		{minShellBlockTimeoutMS - 1, minShellBlockTimeoutMS},
		{minShellBlockTimeoutMS, minShellBlockTimeoutMS},
		{minShellBlockTimeoutMS + 1, minShellBlockTimeoutMS + 1},
		{maxShellBlockTimeoutMS, maxShellBlockTimeoutMS},
		{maxShellBlockTimeoutMS + 1, maxShellBlockTimeoutMS},
	}
	for _, tc := range cases {
		if got := clampShellBlockTimeoutMS(tc.in); got != tc.want {
			t.Errorf("clampShellBlockTimeoutMS(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// The start-only context reports no deadline and no values, and once detached
// it ignores a cancellation of its own.
func TestStartOnlyContextHasNoDeadlineOrValuesAndIgnoresCancelAfterDetach(t *testing.T) {
	t.Parallel()
	ctx, detach := newStartOnlyContext(context.Background())
	if deadline, ok := ctx.Deadline(); ok {
		t.Fatalf("Deadline = %v, want none", deadline)
	}
	if got := ctx.Value(struct{}{}); got != nil {
		t.Fatalf("Value = %v, want nil", got)
	}
	detach()
	ctx.cancel(context.Canceled)
	if err := ctx.Err(); err != nil {
		t.Fatalf("Err = %v after cancel following detach, want nil", err)
	}
}

// fullOutput reads everything a job wrote, reports an empty store as empty,
// and reports a store whose backing file is gone as an error.
func TestFullOutputReadsEmptyAndUnreadableStores(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	empty, err := jm.newDelayedShell(shellArgs{Command: "empty-output"})
	if err != nil {
		t.Fatal(err)
	}
	if got, total, truncated, err := fullOutput(empty.output); err != nil || got != "" || total != 0 || truncated {
		t.Fatalf("empty fullOutput = %q/%d/%v/%v, want empty", got, total, truncated, err)
	}
	jm.discardDelayedShell(empty)

	gone, err := jm.newDelayedShell(shellArgs{Command: "removed-output"})
	if err != nil {
		t.Fatal(err)
	}
	if err := gone.output.Close(); err != nil {
		t.Fatal(err)
	}
	if err := jobstore.RemoveOutputArtifacts(gone.rec.OutputPath); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := fullOutput(gone.output); err == nil {
		t.Fatal("fullOutput on a removed store succeeded")
	}
	jm.discardDelayedShell(gone)
}

// Committing a delayed shell twice journals its start once, and a run that was
// discarded is not committed afterwards.
func TestCommitDelayedShellJournalsTheStartOnce(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	run, err := jm.newDelayedShell(shellArgs{Command: "idempotent-commit"})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := jm.commitDelayedShell(run); err != nil {
			t.Fatal(err)
		}
	}
	jm.discardDelayedShell(run)
	if err := jm.commitDelayedShell(run); err != nil {
		t.Fatalf("commit of a discarded run: %v", err)
	}
	if n := countEventKind(storeEventKinds(t, jm), jobstore.EventJobStarted); n != 1 {
		t.Fatalf("journaled %d starts, want one", n)
	}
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
		args  shellArgs
		timer int
	}{
		{name: "runtime limit", args: shellArgs{Command: "x", MaxRuntimeMS: 1, BlockTimeoutMS: 5000}, timer: 2},
		{name: "block timeout", args: shellArgs{Command: "x", BlockTimeoutMS: 1}, timer: 1},
	}
	for _, path := range paths {
		for _, mode := range []string{"start append", "forward", "failure record"} {
			t.Run(path.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				jm := newTestJM(t)
				clk := agenttest.NewFakeClock()
				jm.clock = clk
				jm.closeGrace = 0
				t.Cleanup(func() { _ = jm.close() })
				switch mode {
				case "start append":
					failAppendN(jm, jobstore.EventJobStarted, 1)
				default:
					jm.parentJobID = "parent"
					jm.forward = func(jobstore.Event) error { return errors.New("forward fault") }
					if mode == "failure record" {
						failAppendN(jm, jobstore.EventJobFinished, 1)
					}
				}

				result := make(chan shellResult, 1)
				go func() {
					result <- runShell(context.Background(), jm, newSignalCompletesStreamingExecutor(), path.args)
				}()
				clk.BlockUntil(path.timer)
				clk.Advance(time.Second)
				var res shellResult
				// TRIPWIRE: the launch must finish once its timer fires; this only
				// trips if a fault leaves it waiting on a job nobody discards.
				select {
				case res = <-result:
				case <-time.After(30 * time.Second):
					t.Fatal("runShell did not return after its start could not be recorded")
				}

				if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" {
					t.Fatalf("result = %+v, want failed/start_failed with no job", res)
				}
				switch mode {
				case "start append":
					assertNoShellJobArtifacts(t, jm)
					if recs := loadStoredJobs(t, jm); len(recs) != 0 {
						t.Fatalf("journaled jobs = %+v, want none", recs)
					}
				default:
					testwait.Until(t, "the job to be recorded as failed", func() bool {
						for _, rec := range loadStoredJobs(t, jm) {
							return rec.Status == jobstore.StatusFailed && rec.Reason == "forward_failed" && runningJobCount(jm) == 0
						}
						return false
					})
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
	t.Cleanup(func() { _ = jm.close() })
	jm.parentJobID = "parent"
	jm.forward = func(jobstore.Event) error { return errors.New("forward fault") }
	failAppendN(jm, jobstore.EventJobFinished, 1)

	res := runShell(context.Background(), jm, &scriptedShellExecutor{}, shellArgs{Command: "x", Background: true})
	if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" || res.RunningInBackground {
		t.Fatalf("result = %+v, want failed/start_failed with no job", res)
	}
	testwait.Until(t, "the job to be recorded as failed", func() bool {
		for _, rec := range loadStoredJobs(t, jm) {
			return rec.Status == jobstore.StatusFailed && rec.Reason == "forward_failed" && runningJobCount(jm) == 0
		}
		return false
	})
}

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
		res := runShell(context.Background(), jm, &scriptedShellExecutor{exitCode: 143}, shellArgs{Command: "wait-race"})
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
		result := make(chan shellResult, 1)
		go func() {
			result <- runShell(context.Background(), jm, exec, shellArgs{Command: "block-race", BlockTimeoutMS: 1})
		}()
		clk.BlockUntil(1)
		clk.Advance(time.Second)
		assertStoppedByRuntimeLimit(t, jm, <-result)
	})
}

func assertStoppedByRuntimeLimit(t *testing.T, jm *jobManager, res shellResult) {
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
		run, err := jm.newDelayedShell(shellArgs{Command: "retry-success"})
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
			jm.finalizeKeptSyncUntilDurable(run, jobstore.StatusFailed, "retry", nil)
		}()
		// TRIPWIRE: the first failed write must leave the retry waiting on the
		// backoff; finishing early or never waiting means it gave up.
		waiting := make(chan struct{})
		go func() {
			clk.BlockUntil(1)
			close(waiting)
		}()
		select {
		case <-waiting:
		case <-done:
			t.Fatal("finalizeKeptSyncUntilDurable returned instead of retrying after a failed write")
		case <-time.After(30 * time.Second):
			t.Fatal("finalizeKeptSyncUntilDurable never waited to retry a failed write")
		}
		clk.Advance(shellFinalizeBackoff(0))
		<-done
		if rec := loadShellRecord(t, jm, run.rec.JobID); rec.Status != jobstore.StatusFailed || rec.Reason != "retry" {
			t.Fatalf("record = %+v, want failed/retry", rec)
		}
	})
	t.Run("gives up on a closed store", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		run, err := jm.newDelayedShell(shellArgs{Command: "closed-retry"})
		if err != nil {
			t.Fatal(err)
		}
		if err := jm.store.Close(); err != nil {
			t.Fatal(err)
		}
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			jm.finalizeKeptSyncUntilDurable(run, jobstore.StatusFailed, "closed", nil)
		}()
		// TRIPWIRE: the retry loop must stop on its own once the store is closed;
		// this only fires if it keeps retrying forever.
		select {
		case <-returned:
		case <-time.After(30 * time.Second):
			t.Fatal("finalizeKeptSyncUntilDurable kept retrying against a closed store")
		}
		jm.discardDelayedShell(run)
	})
}

// A command started from an already-canceled context is canceled from the
// start, and canceling without a cause reads as plain cancellation.
func TestStartOnlyContextFromACanceledParentIsCanceled(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	ctx, _ := newStartOnlyContext(parent)
	if err := ctx.Err(); err == nil {
		t.Fatal("a context started from a canceled parent must report canceled")
	}

	fresh, detach := newStartOnlyContext(context.Background())
	defer detach()
	fresh.cancel(nil)
	if err := fresh.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Err after cancel(nil) = %v, want context.Canceled", err)
	}
}
