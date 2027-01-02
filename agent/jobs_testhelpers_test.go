package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/provenance"
)

type createShellOpts struct {
	Command     string
	Intent      string
	Description string
}

func (jm *jobManager) createShell(opts createShellOpts) (*jobstore.JobRecord, error) {
	release, err := jm.beginRetirementMutation("job")
	if err != nil {
		return nil, err
	}
	defer release()
	startedAt := jm.now()
	jobID, outputPath, output, err := job.CreateOutput(jm.store, jm.dir, jm.sessionID, job.MaxOutputRetentionBytes, jm.newJobID, jm.createOutput)
	if err != nil {
		return nil, err
	}
	parentJobID, parentDelegateID, _ := jm.currentJobParent()
	jobProvenance := jm.currentCausalProvenance()
	rec := &jobstore.JobRecord{
		JobID:            jobID,
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		Command:          opts.Command,
		Intent:           opts.Intent,
		Description:      opts.Description,
		OwnerSessionID:   jm.sessionID,
		VisibleToSession: jm.sessionID,
		ParentJobID:      parentJobID,
		ParentDelegateID: parentDelegateID,
		StartedAt:        startedAt,
		Phase:            jobview.PhaseProcessRunning,
		LastActivity:     &startedAt,
		OutputPath:       outputPath,
		Provenance:       provenance.Clone(jobProvenance),
	}
	run := job.NewRun(rec, output, func() {})
	run.DurableStarted = true

	jm.mu.Lock()
	if jm.closing {
		jm.mu.Unlock()
		_ = output.Close()
		_ = jobstore.RemoveOutputArtifacts(outputPath)
		return nil, errJobManagerClosing
	}
	started := job.StartedEvent(rec)
	if err := jm.appendEvent(started); err != nil {
		jm.mu.Unlock()
		_ = output.Close()
		_ = jobstore.RemoveOutputArtifacts(outputPath)
		return nil, err
	}
	if err := jm.forwardLocked(started); err != nil {
		_ = output.Close()
		if terminalErr := job.AppendStartForwardFailure(rec, output, jm.now, jm.appendEvent); terminalErr != nil {
			run.ForwardDisabled = true
			jm.runs.Put(run)
			jm.mu.Unlock()
			go jm.shellFinalization(jobID, jobstore.StatusFailed, "forward_failed", nil).UntilDurable(jm.clock)
			return nil, errors.Join(err, terminalErr)
		}
		jm.mu.Unlock()
		return nil, errors.Join(errDelayedShellStartForwardFailed, err)
	}
	jm.runs.Put(run)
	jm.mu.Unlock()
	jm.emitJobStarted(started, run)
	return rec, nil
}

func runningJobByID(t *testing.T, jm *jobManager, jobID string) *job.Run {
	t.Helper()
	run, _, err := jm.recordForRead(jobID)
	if err != nil || run == nil {
		t.Fatalf("job %q is not running", jobID)
	}
	return run
}

func loadStoredJobs(jm *jobManager) (map[string]*jobstore.JobRecord, error) {
	return jm.store.Load()
}

// shellDoneChannel returns the running job's done channel, which
// armFinalizedJob closes only after the owner notification is enqueued, and
// false when the job is no longer in the run registry.
func shellDoneChannel(jm *jobManager, jobID string) (<-chan struct{}, bool) {
	return jm.jobDone(jobID)
}

func s1cov_writeJobLog(t *testing.T, stateDir, sessID string, events ...jobstore.Event) string {
	t.Helper()
	dir := jobsDir(stateDir, sessID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "jobs.jsonl")
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("open jobstore: %v", err)
	}
	for _, event := range events {
		if err := store.Append(event); err != nil {
			t.Fatalf("append %s: %v", event.Kind, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close jobstore: %v", err)
	}
	return path
}

func s1cov_corruptJobLog(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("open for corrupt: %v", err)
	}
	if _, err := f.WriteString("{not valid json\n"); err != nil {
		t.Fatalf("write garbage: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// activityJobListFromEvents folds a journal of events through the cached fold
// a page reads, so a projection test hands projection the list shape
// production builds instead of a hand-made one.
func activityJobListFromEvents(t *testing.T, events ...jobstore.Event) *jobstore.List {
	t.Helper()
	jobsPath := s1cov_writeJobLog(t, t.TempDir(), "list-fixture", events...)
	list, _, _, err := historicalJobFoldCache.Load(context.Background(), jobsPath, scanJobJournal)
	if err != nil {
		t.Fatalf("fold fixture journal: %v", err)
	}
	return list
}

// activityJobListLen returns how many records a list projects across every
// session, shell and unsupported alike.
func activityJobListLen(list *jobstore.List) int {
	counts := list.Counts("")
	return counts.Shell + counts.Unsupported
}

// finishRunningTestJob completes a test shell through the real job-manager
// finalization path and waits for its durable completion boundary.
func finishRunningTestJob(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	code := 0
	if err := jm.finalize(jobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize job %q: %v", jobID, err)
	}
}

func findListedJob(records []*jobstore.JobRecord, jobID string) *jobstore.JobRecord {
	for _, record := range records {
		if record != nil && record.JobID == jobID {
			return record
		}
	}
	return nil
}

// scriptedShellExecutor is a StreamingExecutor that never forks a process. It
// writes its chunks to the job's output synchronously, before returning the
// handle, then hands back a StreamHandle whose Wait returns exitCode and
// waitErr and whose Signal closes signaled when set. On startErr it returns
// (nil, startErr); otherwise it always returns a handle with non-nil Wait and
// Signal.
type scriptedShellExecutor struct {
	chunks   [][]byte
	exitCode int
	waitErr  error
	startErr error
	signaled chan struct{}
}

func (e *scriptedShellExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	if e.startErr != nil {
		return nil, e.startErr
	}
	// Writes flow through shellOutputWriter -> appendJobOutput -> OutputStore in
	// runShell's own goroutine, so the whole log is durable before Wait returns
	// and the foreground capture path reads a settled store.
	for _, c := range e.chunks {
		_, _ = out.Write(c)
	}
	return &execenv.StreamHandle{
		Wait: func() (int, error) { return e.exitCode, e.waitErr },
		Signal: func() {
			if e.signaled != nil {
				select {
				case <-e.signaled:
				default:
					close(e.signaled)
				}
			}
		},
	}, nil
}
