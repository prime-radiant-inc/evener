package schedule

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Run statuses persisted in state.json.
const (
	StatusClaimed     = "claimed"
	StatusPending     = "pending"
	StatusRunning     = "running"
	StatusSucceeded   = "succeeded"
	StatusFailed      = "failed"
	StatusSkipped     = "skipped"
	StatusMissed      = "missed"
	StatusInterrupted = "interrupted"
	StatusCancelled   = "cancelled"
)

// Structured reasons recorded on skipped, missed, failed, and interrupted runs.
const (
	ReasonOverlapSkip   = "overlap_skip"
	ReasonActiveRun     = "active_run"
	ReasonTargetBusy    = "target_busy"
	ReasonTargetMissing = "target_missing"
	ReasonGraceExpired  = "grace_expired"
)

// Pause sources recorded in JobState.PausedBy.
const (
	PausedByFailStreak = "fail_streak"
	PausedByUser       = "user"
)

var (
	// ErrTargetBusy reports a definitive busy refusal: the target session has a
	// running turn, pending question, awaiting answer, or live escalation.
	ErrTargetBusy = errors.New("schedule target is busy")

	// ErrTargetMissing reports that the target session does not exist or has
	// been deleted.
	ErrTargetMissing = errors.New("schedule target is missing")

	// ErrMutationRejected reports a definitive refusal of a keyed mutation
	// (such as a stale expected instance or settled rejection) so the caller
	// must advance attempt before retrying.
	ErrMutationRejected = errors.New("schedule mutation rejected")

	// ErrLaunchRejected reports a definitive non-conflict session launch or
	// parameter refusal (such as bad cwd, unknown model/effort, or missing
	// credentials) that will not succeed on retry.
	ErrLaunchRejected = errors.New("schedule launch rejected")

	// ErrMutationUnknown reports that the server recorded an uncertain creation
	// or mutation outcome (MutationOutcomeUnknown) that cannot be resolved by
	// replaying the same request and must be reconciled via LookupCreated.
	ErrMutationUnknown = errors.New("schedule mutation outcome unknown")

	// ErrInterruptConflict reports that an interrupt was refused because an
	// interrupt is already pending or the session is no longer processing.
	ErrInterruptConflict = errors.New("schedule interrupt conflict")

	// ErrActiveRun reports that a manual run was refused because the job already
	// has a live active_run.
	ErrActiveRun = errors.New("schedule job already has an active run")

	// ErrLivenessUnconfirmed reports that a remote peer permanently lacks
	// serving-facts attestation (e.g. an older peer) and returned a cold,
	// non-terminal projection. The loop defers while within max_run, then
	// settles once max_run elapses or Delete cancels the run.
	ErrLivenessUnconfirmed = errors.New("schedule remote peer liveness unconfirmed")
)

// Target describes the observed state of an existing session target.
// Busy is true whenever the session has a running turn, a pending question,
// an awaiting answer, or a live escalation.
type Target struct {
	InstanceID string
	Busy       bool
	Exists     bool
	Cwd        string
	Model      string
	// ActiveTurnID is the target session's currently running turn id, empty when none.
	ActiveTurnID string
	// ResumeRequired is true when the target session carries an explicit-resume
	// recovery fence (e.g. Force-Stop or disconnected ACP harness).
	ResumeRequired bool
}

// LaunchInput carries parameters for creating a new session whose initial turn
// starts inside the create call.
type LaunchInput struct {
	JobID            string
	Model            string
	Effort           string
	CWD              string
	Input            string
	Sandbox          string
	NonInteractive   bool
	ClientMutationID string
}

// LaunchResult identifies the session and initial turn created by CreateSession.
type LaunchResult struct {
	Ref        string
	SessionID  string
	InstanceID string
	TurnID     string
}

// TurnInput carries parameters for starting a turn in an existing session.
type TurnInput struct {
	Ref                string
	ExpectedInstanceID string
	ClientMutationID   string
	Input              string
	Repair             bool
}

// TurnResult identifies the turn accepted by StartTurn.
type TurnResult struct {
	SessionID  string
	InstanceID string
	TurnID     string
}

// RunStatus reports the observed state of a polled turn.
// Status holds a turn status (appwire.TurnStatus*) or schedule run status.
// DaemonDead is true when the owning session daemon is not alive and the status
// came from saved turn history.
type RunStatus struct {
	Status     string
	Error      string
	DaemonDead bool
}

// Created identifies a session previously created for a ClientMutationID.
type Created struct {
	Ref        string
	SessionID  string
	InstanceID string
	TurnID     string
}

// Adapter is the hub-facing boundary consumed by Loop.
type Adapter interface {
	Now() time.Time
	ReadTarget(ctx context.Context, ref string) (Target, error)
	CreateSession(ctx context.Context, in LaunchInput) (LaunchResult, error)
	StartTurn(ctx context.Context, in TurnInput) (TurnResult, error)
	PollTurn(ctx context.Context, ref, sessionID, turnID string) (RunStatus, error)
	Interrupt(ctx context.Context, ref, instanceID, mutationID string) error
	LookupCreated(ctx context.Context, mutationID string) (Created, bool, error)
	LookupTurn(ctx context.Context, ref, mutationID string) (TurnResult, bool, error)
}

// ClientMutationID derives the deterministic idempotency key for a job slot
// dispatch attempt: hex(sha256("jobID|slotRFC3339UTC|attempt")).
func ClientMutationID(jobID string, slot time.Time, attempt int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d", jobID, slot.UTC().Format(time.RFC3339), attempt)))
	return hex.EncodeToString(sum[:])
}
