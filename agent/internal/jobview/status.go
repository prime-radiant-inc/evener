package jobview

import (
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

const (
	jobKindShell = "shell"
	// PhaseProcessRunning is the running shell job's supervision phase while
	// its process runs.
	PhaseProcessRunning = "process_running"
)

// JobStatus is the wire projection of a shell job's current state.
type JobStatus struct {
	ID               string  `json:"id"`
	JobID            string  `json:"job_id"`
	Type             string  `json:"type"`
	Kind             string  `json:"kind"`
	Status           string  `json:"status"`
	Description      string  `json:"description"`
	Phase            string  `json:"phase,omitempty"`
	Reason           *string `json:"reason,omitempty"`
	ExhaustionBudget string  `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit  int     `json:"exhaustion_limit,omitempty"`
	Resumable        *bool   `json:"resumable,omitempty"`
	RunningForMS     *int64  `json:"running_for_ms,omitempty"`
	DurationMS       *int64  `json:"duration_ms,omitempty"`
	QuietForMS       *int64  `json:"quiet_for_ms,omitempty"`
	StartedAt        string  `json:"started_at"`
	EndedAt          *string `json:"ended_at,omitempty"`
	LastEventAt      *string `json:"last_event_at,omitempty"`
	TranscriptRef    string  `json:"transcript_ref"`
	ExitCode         *int    `json:"exit_code,omitempty"`
}

//go:fix inline
func publicJobKind(t jobstore.JobType) string {
	_ = t
	return jobKindShell
}

func defaultJobPhase(rec *jobstore.JobRecord) string {
	if rec == nil || rec.Status.IsTerminal() {
		return ""
	}
	if rec.Phase != "" {
		return rec.Phase
	}
	switch rec.Type {
	case jobstore.JobShell:
		return PhaseProcessRunning
	default:
		return ""
	}
}

// ProjectJobStatus projects a shell job record into its status wire value.
func ProjectJobStatus(now time.Time, rec *jobstore.JobRecord) JobStatus {
	last := rec.StartedAt
	if rec.LastActivity != nil {
		last = *rec.LastActivity
	} else if rec.EndedAt != nil {
		last = *rec.EndedAt
	}

	out := JobStatus{
		ID:               rec.JobID,
		JobID:            rec.JobID,
		Type:             string(rec.Type),
		Kind:             publicJobKind(rec.Type),
		Status:           string(rec.Status),
		Description:      jobstore.DisplayLabel(rec),
		Phase:            defaultJobPhase(rec),
		Reason:           OptionalString(rec.Reason),
		ExhaustionBudget: rec.ExhaustionBudget,
		ExhaustionLimit:  rec.ExhaustionLimit,
		StartedAt:        rec.StartedAt.Format(time.RFC3339Nano),
		EndedAt:          OptionalTime(rec.EndedAt),
		LastEventAt:      OptionalTime(&last),
		TranscriptRef:    jobstore.JobTranscriptRef(rec),
		ExitCode:         rec.ExitCode,
	}
	if rec.Status.IsTerminal() {
		end := now
		if rec.EndedAt != nil {
			end = *rec.EndedAt
		}
		out.DurationMS = new(end.Sub(rec.StartedAt).Milliseconds())
		out.Phase = ""
	} else {
		out.RunningForMS = new(now.Sub(rec.StartedAt).Milliseconds())
		out.QuietForMS = new(now.Sub(last).Milliseconds())
	}
	return out
}

// LastActivityProjection renders a record's last_activity timestamp. A running
// job carries a live LastActivity stamp. A terminal record reloaded from the
// store has no stamp (LastActivity is in-memory only, never folded), so it
// falls back to the most recent activity it can attest: EndedAt, then
// StartedAt.
func LastActivityProjection(rec *jobstore.JobRecord) *string {
	if rec.LastActivity != nil {
		return OptionalTime(rec.LastActivity)
	}
	if rec.EndedAt != nil {
		return OptionalTime(rec.EndedAt)
	}
	started := rec.StartedAt
	return OptionalTime(&started)
}

// OptionalString returns value's pointer, or nil when value is empty.
func OptionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// OptionalTime formats value as an RFC3339Nano pointer, or returns nil when
// value is nil.
func OptionalTime(value *time.Time) *string {
	if value == nil {
		return nil
	}
	formatted := value.Format(time.RFC3339Nano)
	return &formatted
}
