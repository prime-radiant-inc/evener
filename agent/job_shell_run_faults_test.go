package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
)

func loadStoredJobs(t *testing.T, jm *jobManager) map[string]*jobstore.JobRecord {
	t.Helper()
	records, _, err := jm.listWithError(jobview.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	recs := make(map[string]*jobstore.JobRecord, len(records))
	for _, rec := range records {
		recs[rec.JobID] = rec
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
			res := runShell(tc.ctx, jm, &scriptedShellExecutor{}, shelltool.Request{Command: "x"})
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

// Committing a delayed shell twice journals its start once, and a run that was
// discarded is not committed afterwards.
func TestCommitDelayedShellJournalsTheStartOnce(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	run, err := jm.newDelayedShell(shelltool.Request{Command: "idempotent-commit"})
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
					if recs := loadStoredJobs(t, jm); len(recs) != 0 {
						t.Fatalf("journaled jobs = %+v, want none", recs)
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
	t.Cleanup(func() { _ = jm.close() })
	jm.parentJobID = "parent"
	jm.forward = func(jobstore.Event) error { return errors.New("forward fault") }
	failAppendN(jm, jobstore.EventJobFinished, 1)

	res := runShell(context.Background(), jm, &scriptedShellExecutor{}, shelltool.Request{Command: "x", Background: true})
	if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" || res.JobID != "" || res.RunningInBackground {
		t.Fatalf("result = %+v, want failed/start_failed with no job", res)
	}
	assertSoleJobEndsForwardFailed(t, jm)
}

// assertSoleJobEndsForwardFailed waits for the one journaled job to finish and
// checks that it was recorded as failed to forward and is no longer running.
func assertSoleJobEndsForwardFailed(t *testing.T, jm *jobManager) {
	t.Helper()
	recs := loadStoredJobs(t, jm)
	if len(recs) != 1 {
		t.Fatalf("journaled jobs = %+v, want one", recs)
	}
	for jobID := range recs {
		waitForShellDone(t, jm, jobID)
		if rec := loadShellRecord(t, jm, jobID); rec.Status != jobstore.StatusFailed || rec.Reason != "forward_failed" {
			t.Fatalf("record = %+v, want failed/forward_failed", rec)
		}
	}
	if jm.hasLiveRuns() {
		t.Fatal("running jobs remain, want none")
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
		if rec := loadShellRecord(t, jm, run.rec.JobID); rec.Status != jobstore.StatusFailed || rec.Reason != "retry" {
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
