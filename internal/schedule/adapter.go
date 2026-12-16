package schedule

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"
)

const (
	StatusRunning     = "running"
	StatusSucceeded   = "succeeded"
	StatusFailed      = "failed"
	StatusSkipped     = "skipped"
	StatusMissed      = "missed"
	StatusInterrupted = "interrupted"
	StatusCancelled   = "cancelled"
)

const (
	ReasonOverlapSkip       = "overlap_skip"
	ReasonActiveRun         = "active_run"
	ReasonTargetBusy        = "target_busy"
	ReasonTargetMissing     = "target_missing"
	ReasonTargetUnavailable = "target_unavailable"
	ReasonQueuedBehindAsk   = "queued_behind_ask"
	ReasonInterruptPending  = "interrupt_pending"
	ReasonResumeRequired    = "resume_required"
	ReasonGraceExpired      = "grace_expired"
	ReasonDisabled          = "disabled"
	ReasonSuperseded        = "superseded"
)

// Notice kinds are the always-on outcome notifications a scheduled fire emits
// through the Schedules outcome surface. Every due slot that is evaluated
// produces at least one of these; none are roster attention transitions.
const (
	NoticeKindDelivered             = "delivered"
	NoticeKindQueuedBehindAsk       = "queued_behind_ask"
	NoticeKindInterruptedActiveTurn = "interrupted_active_turn"
	NoticeKindBlocked               = "blocked"
)

const PausedByFailStreak = "fail_streak"

var (
	// ErrTargetBusy reports a definitive busy refusal: the target session has a
	// running turn, pending question, awaiting answer, or live escalation.
	ErrTargetBusy        = errors.New("schedule target is busy")
	ErrTargetMissing     = errors.New("schedule target is missing")
	ErrLaunchRejected    = errors.New("schedule launch rejected")
	ErrInterruptConflict = errors.New("schedule interrupt conflict")
	ErrActiveRun         = errors.New("schedule job already has an active run")
)

type Target struct {
	InstanceID     string
	Busy           bool
	Exists         bool
	Cwd            string
	Model          string
	ActiveTurnID   string
	PendingTurnIDs []string
	ResumeRequired bool
	// AwaitingHuman is true while the target holds an unanswered ask_user
	// question or rests on send_and_await_answer. Scheduled delivery queues
	// behind it without clearing or answering the pending ask.
	AwaitingHuman bool
	// ActiveTurn is true when the target is running a turn that an interrupt
	// can end before the scheduled prompt starts.
	ActiveTurn bool
	// AwaitingApproval is true while the target holds a pending sandbox
	// escalation or ACP permission decision. Scheduled delivery waits inside
	// grace for the human decision instead of interrupting the turn.
	AwaitingApproval bool
	// QueuedInput is true while the target has queued user messages waiting to
	// drain. Scheduled delivery waits for them instead of interrupting or
	// holding the queue behind an interrupt fence.
	QueuedInput bool
	// WaitingInput is true while the target has unincorporated pending steering
	// mutations waiting to drain. Scheduled delivery waits for them instead of
	// interrupting and parking them behind a fence.
	WaitingInput bool
}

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

// Adapter is the hub-facing boundary consumed by Loop.
type Adapter interface {
	Now() time.Time
	ReadTarget(ctx context.Context, ref string) (Target, error)
	CreateSession(ctx context.Context, in LaunchInput) (LaunchResult, error)
	StartTurn(ctx context.Context, in TurnInput) (TurnResult, error)
	PollTurn(ctx context.Context, ref, sessionID, turnID string) (RunStatus, error)
	Interrupt(ctx context.Context, ref, instanceID, mutationID string) error
}

// ClientMutationID derives the deterministic idempotency key for a scheduled
// fire: sha256("jobID|slotRFC3339UTC|prompt"). The daemon replays a duplicate
// mutation instead of creating a second turn.
func ClientMutationID(jobID string, slot time.Time, prompt string) string {
	sum := sha256.Sum256([]byte(jobID + "|" + slot.UTC().Format(time.RFC3339) + "|" + prompt))
	return "sched:" + hex.EncodeToString(sum[:12])
}

// InterruptMutationID derives the deterministic idempotency key for
// interrupting the active turn of a scheduled fire's target.
func InterruptMutationID(jobID string, slot time.Time, turnID string) string {
	sum := sha256.Sum256([]byte("interrupt|" + jobID + "|" + slot.UTC().Format(time.RFC3339) + "|" + turnID))
	return "sched-int:" + hex.EncodeToString(sum[:12])
}

// manualMutationID derives the idempotency key for a manual run.
func manualMutationID(runID string) string { return "sched-manual:" + runID }
