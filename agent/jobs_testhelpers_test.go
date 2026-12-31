package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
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
		Phase:            job.PhaseProcessRunning,
		LastActivity:     &startedAt,
		OutputPath:       outputPath,
		Provenance:       provenance.Clone(jobProvenance),
	}
	run := &runningJob{
		rec:            rec,
		output:         output,
		signal:         func() {},
		done:           make(chan struct{}),
		durableStarted: true,
	}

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
			run.forwardDisabled = true
			jm.running[jobID] = run
			jm.mu.Unlock()
			go jm.shellFinalization(jobID, jobstore.StatusFailed, "forward_failed", nil).UntilDurable(jm.clock)
			return nil, errors.Join(err, terminalErr)
		}
		jm.mu.Unlock()
		return nil, errors.Join(errDelayedShellStartForwardFailed, err)
	}
	jm.running[jobID] = run
	jm.mu.Unlock()
	jm.emitJobStarted(started, run)
	return rec, nil
}

func runningJobByID(t *testing.T, jm *jobManager, jobID string) *runningJob {
	t.Helper()
	run, _, err := jm.recordForRead(jobID)
	if err != nil || run == nil {
		t.Fatalf("job %q is not running", jobID)
	}
	return run
}

// journaledRecord reads a job's durable record. Unlike recordForRead it never
// substitutes the live in-memory record, so it is the oracle for what a
// test proved about the journal.
func journaledRecord(jm *jobManager, jobID string) (*jobstore.JobRecord, error) {
	return jm.store.LoadJob(jobID)
}

func loadStoredJobs(jm *jobManager) (map[string]*jobstore.JobRecord, error) {
	return jm.store.Load()
}

// shellDoneChannel returns the running job's done channel, which
// armFinalizedJob closes only after the owner notification is enqueued, and
// false when the job is no longer in the running map.
func shellDoneChannel(jm *jobManager, jobID string) (<-chan struct{}, bool) {
	return jm.jobDone(jobID)
}
