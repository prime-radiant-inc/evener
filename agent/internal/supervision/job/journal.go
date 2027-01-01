package job

import (
	"sync"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

type terminalRecordPersistError struct {
	status jobstore.Status
	err    error
}

func (e *terminalRecordPersistError) Error() string {
	return "persist terminal job record: " + e.err.Error()
}

func (e *terminalRecordPersistError) Unwrap() error {
	return e.err
}

// StartedEvent is the durable EventJobStarted for a freshly created shell
// job record.
func StartedEvent(rec *jobstore.JobRecord) jobstore.Event {
	startedAt := rec.StartedAt
	return jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               startedAt,
		JobID:            rec.JobID,
		Type:             rec.Type,
		Command:          rec.Command,
		Background:       rec.Background,
		Intent:           rec.Intent,
		Description:      rec.Description,
		OwnerSessionID:   rec.OwnerSessionID,
		VisibleToSession: rec.VisibleToSession,
		ParentJobID:      rec.ParentJobID,
		ParentDelegateID: rec.ParentDelegateID,
		StartedAt:        &startedAt,
		OutputPath:       rec.OutputPath,
		WorkingDir:       rec.WorkingDir,
		ProcessGroupID:   rec.ProcessGroupID,
		ProcessStartTime: rec.ProcessStartTime,
		Provenance:       provenance.Clone(rec.Provenance),
	}
}

// The log and its metadata must be durable before the terminal event names
// their byte count. Later readers compare it against the metadata total.
func finishedEvent(rec *jobstore.JobRecord, output *jobstore.OutputStore, status jobstore.Status, reason string, exitCode *int, now func() time.Time) (jobstore.Event, error) {
	var outputBytes int64
	if output != nil {
		if err := output.Flush(); err != nil {
			return jobstore.Event{}, &terminalRecordPersistError{status: status, err: err}
		}
		if _, total, _, err := output.Tail(0); err == nil {
			outputBytes = total
		}
	}
	endedAt := now()
	return jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          endedAt,
		JobID:       rec.JobID,
		Status:      status,
		Reason:      reason,
		ExitCode:    exitCode,
		EndedAt:     &endedAt,
		OutputBytes: outputBytes,
		TerminalGen: jobstore.NewTerminalGeneration(),
		Provenance:  provenance.Clone(rec.Provenance),
	}, nil
}

func WriteFinish(rec *jobstore.JobRecord, output *jobstore.OutputStore, status jobstore.Status, reason string, exitCode *int, now func() time.Time, appendEvent func(jobstore.Event) error) (jobstore.Event, error) {
	finished, err := finishedEvent(rec, output, status, reason, exitCode, now)
	if err != nil {
		return jobstore.Event{}, err
	}
	if err := appendEvent(finished); err != nil {
		return jobstore.Event{}, &terminalRecordPersistError{status: finished.Status, err: err}
	}
	return finished, nil
}

// PrepareFinish determines a run's outcome before its first durable finish.
type PrepareFinish func(*Run) (jobstore.Status, string, *int, error)

// FinishOrReplay uses the terminal captured under the manager lock. Once the
// finish is durable, retries resume delivery with its original generation.
func (r *Registry) FinishOrReplay(mu sync.Locker, run *Run, terminal *TerminalJob, prepare PrepareFinish, now func() time.Time, appendEvent func(jobstore.Event) error) (*TerminalJob, error) {
	if terminal != nil {
		return terminal, nil
	}
	status, reason, exitCode, err := prepare(run)
	if err != nil {
		return nil, err
	}
	finished, err := WriteFinish(run.Rec, run.Output, status, reason, exitCode, now, appendEvent)
	if err != nil {
		return nil, err
	}
	terminal = &TerminalJob{
		Status:      finished.Status,
		Reason:      finished.Reason,
		OutputBytes: finished.OutputBytes,
		Generation:  finished.TerminalGen,
		Finished:    finished,
	}

	mu.Lock()
	if r.Get(run.Rec.JobID) == run {
		run.Terminal = terminal
		run.Rec.Status = finished.Status
		run.Rec.Reason = finished.Reason
		run.Rec.ExhaustionBudget = finished.ExhaustionBudget
		run.Rec.ExhaustionLimit = finished.ExhaustionLimit
		run.Rec.ExitCode = finished.ExitCode
		run.Rec.EndedAt = &terminal.Finished.TS
		run.Rec.OutputBytes = finished.OutputBytes
		run.Rec.TerminalGen = finished.TerminalGen
	}
	mu.Unlock()
	return terminal, nil
}

func AppendStartForwardFailure(rec *jobstore.JobRecord, output *jobstore.OutputStore, now func() time.Time, appendEvent func(jobstore.Event) error) error {
	finished, err := finishedEvent(rec, output, jobstore.StatusFailed, "forward_failed", nil, now)
	if err != nil {
		return err
	}
	return appendEvent(finished)
}
