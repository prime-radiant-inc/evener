// Package acpdelegate owns the durable lifecycle of ACP delegate children: it
// admits delegated starts against the parent's allowlist, journals each child's
// creation, admission, run start and settlement into the parent's
// delegates.jsonl, and keeps the per-generation report index readers resolve.
//
// The package holds no ACP dependency. Child processes and archives reach it
// through ChildDriver, which the worker implements in cmd/evener.
package acpdelegate

import "context"

// OutcomeStatus is a run's terminal outcome as the runtime driver reports it.
type OutcomeStatus string

const (
	OutcomeCompleted OutcomeStatus = "completed"
	OutcomeFailed    OutcomeStatus = "failed"
)

// Ending is how one child run ended. The controller derives the journal's
// outcome, disposition and packet kind from Status and Reason; the driver only
// classifies the ending.
type Ending struct {
	Status OutcomeStatus
	// Reason is the terminal reason code a failed run records
	// (acp_max_tokens, acp_max_turn_requests, refusal, unavailable, auth, or a
	// harness diagnostic class for a failed start).
	Reason string
	// Error explains a failed run and is empty otherwise. For a failed start it
	// is the diagnostic's Summary tier rendered as text: the failure class, its
	// next step and the resolved launch facts, with no harness output. The
	// parent model reads it through delegate_read; the text's next step is
	// addressed to the host operator.
	Error string
	// Text is the child's captured trailing assistant text.
	Text string
	// Truncated records that Text was capped on a rune boundary.
	Truncated bool
}

// LaunchState is one harness's launch eligibility for a new child. A driver
// reports the first failing state in the pinned order: not installed, then
// launch blocked, then admission refused.
type LaunchState string

const (
	LaunchReady        LaunchState = "ready"
	LaunchNotInstalled LaunchState = "not_installed"
	LaunchBlocked      LaunchState = "launch_blocked"
	LaunchRefused      LaunchState = "admission_refused"
)

// LaunchCheck is one harness's launch eligibility and, when it is not
// installed, what to do about it. NextStep is, for LaunchNotInstalled, what the
// host operator installs when a program is missing; empty otherwise.
type LaunchCheck struct {
	State    LaunchState
	NextStep string
}

// Child identifies one admitted ACP delegate child to the runtime driver.
// ChildID is the delegate identity the journal, the MCP surface and the stop
// verbs use; ChildSessionID is the hosted session the child's archive is keyed
// by, so a delegate never has to be a session id.
type Child struct {
	ChildID              string
	ChildSessionID       string
	Harness              string
	Name                 string
	Brief                string
	ParentSessionID      string
	JobTreeRootSessionID string
	WorkingDir           string
	Generation           uint64
}

// ChildDriver is the runtime the controller drives. Every method is called from
// the controller's own goroutines and must not call back into the Controller.
type ChildDriver interface {
	// Spawn starts a child's run and waits for it to end. A non-nil error means
	// the run never reached a usable vendor session; Ending still carries its
	// terminal classification (Status failed and the reason to record).
	Spawn(ctx context.Context, child Child) (Ending, error)
	// Send delivers one follow-up brief to a resident or resumed child and
	// waits for that run to end, with Spawn's error contract.
	Send(ctx context.Context, child Child) (Ending, error)
	// Cancel ends the child's current run within the driver's grace period.
	Cancel(ctx context.Context, childID string) error
	// Close tears down the child's runtime handles and retires its vendor
	// group, so a closed child can never resume.
	Close(ctx context.Context, childID string) error
	// ReconcileChild settles a child's archive after a worker restart.
	// openRun reports that the journal still holds an open generation; it
	// returns whether the child can still take a follow-up run. The child
	// carries the bare session id its archive is keyed by, never the delegate
	// identity the journal names it with.
	ReconcileChild(ctx context.Context, child Child, openRun bool) (canResume bool, err error)
	// CheckAdmission resolves one harness id against the live registry and the
	// effective launch configuration.
	CheckAdmission(ctx context.Context, harness string) (LaunchCheck, error)
}
