package agent

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
)

// A background shell whose start cannot be forwarded to its parent is recorded
// as failed with the forward_failed reason and does not stay in the running set.
func TestJobCommitDelayedShellForwardFaultRecordsFailedStart(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.parentJobID = "parent"
	want := errors.New("forward fault")
	jm.forward = func(jobstore.Event) error { return want }
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true", Background: true})
	if err != nil {
		t.Fatal(err)
	}

	err = jm.commitDelayedShell(run)
	if !errors.Is(err, errDelayedShellStartForwardFailed) || !errors.Is(err, want) || errors.Is(err, errDelayedShellStartForwardTerminalFailed) {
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
	if jm.hasLiveRuns() {
		t.Fatal("job stayed in the running set after its failed start was recorded")
	}
}

// When the failed start cannot be recorded either, the job stays running with
// forwarding disabled so a durable retry can still finish it, and that retry
// ends it as failed without ever forwarding to the parent.
func TestJobCommitDelayedShellDoubleStartFaultLeavesJobForDurableRetry(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.parentJobID = "parent"
	forwardFault := errors.New("forward fault")
	appendFault := errors.New("terminal append fault")
	forwards := 0
	jm.forward = func(jobstore.Event) error { forwards++; return forwardFault }
	realAppend := jm.appendEvent
	failingTerminal := true
	jm.appendEvent = func(e jobstore.Event) error {
		if failingTerminal && e.Kind == jobstore.EventJobFinished {
			return appendFault
		}
		return realAppend(e)
	}
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true", Background: true})
	if err != nil {
		t.Fatal(err)
	}

	err = jm.commitDelayedShell(run)
	if !errors.Is(err, errDelayedShellStartForwardTerminalFailed) || !errors.Is(err, forwardFault) || !errors.Is(err, appendFault) {
		t.Fatalf("commitDelayedShell = %v, want the terminal failure wrapping both faults", err)
	}
	if _, live := jm.jobDone(run.Rec.JobID); !live {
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
	if err := jm.finalize(run.Rec.JobID, jobstore.StatusFailed, "forward_failed", nil); err != nil {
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
	if jm.hasLiveRuns() {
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
	jm.parentJobID = "parent"
	fault := errors.New("start save fault")
	forwards := 0
	jm.forward = func(jobstore.Event) error { forwards++; return nil }
	jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == jobstore.EventJobStarted {
			return fault
		}
		return nil
	}
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true", Background: true})
	if err != nil {
		t.Fatal(err)
	}

	if err := jm.commitDelayedShell(run); !errors.Is(err, fault) {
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
		refuse func(*jobManager, error)
		ran    int32
	}{
		{"before the command", func(jm *jobManager, refusal error) {
			jm.appendEvents = func([]jobstore.Event) error { return refusal }
		}, 0},
		{"after the command started", func(jm *jobManager, refusal error) {
			jm.appendEvent = func(jobstore.Event) error { return refusal }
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
			if records, err := jm.store.Load(); err != nil || len(records) != 0 {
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
	jm.clock = agenttest.NewFakeClock()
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
		closeCh <- jm.close()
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

func TestCommitDelayedShellAfterCloseAbandonmentFails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	run, err := jm.newDelayedShell(shelltool.Request{Command: "sleep 30", Background: true})
	if err != nil {
		t.Fatalf("newDelayedShell: %v", err)
	}
	jm.mu.Lock()
	jm.closing = true
	jm.runs.Remove(run.Rec.JobID)
	jm.mu.Unlock()
	defer func() {
		_ = run.Output.Close()
		_ = jobstore.RemoveOutputArtifacts(run.Rec.OutputPath)
		run.CloseDone()
	}()

	if err := jm.commitDelayedShell(run); !errors.Is(err, errJobManagerClosing) {
		t.Fatalf("commitDelayedShell error = %v, want %v", err, errJobManagerClosing)
	}
}

func TestDiscardDelayedShellAfterAbandonDoesNotPanic(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	run, err := jm.newDelayedShell(shelltool.Request{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("newDelayedShell: %v", err)
	}
	done := run.Done()

	jm.abandonRunningJobs()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("abandonRunningJobs did not close delayed shell done channel")
	}
	jm.discardDelayedShell(run)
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
	if jm.hasLiveRuns() {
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
