package admission

// DrainInputs describes a completed turn and the work waiting at its tail.
type DrainInputs struct {
	RanNotification      bool
	HaveDeferredCont     bool
	Queued               bool
	NotificationsPending bool
	// An unanswered ask holds notifications and goals. Waiting for a reply to
	// communicate holds goals, but a notification may carry the answer.
	Awaiting       bool
	AwaitingAnswer bool
	// A hook that stopped the input must not let a continuation send the
	// stopped prompt to the model without the hook.
	HookStoppedInput bool
	// Parked steering waits for an external wake. An autonomous turn would
	// consume it under a different turn ID from the one on its receipt.
	SteeringParked bool
	// Only the serve loop can claim an accepted start.
	StartWaiting bool
}

// ConsultsNotifications reports whether this turn reaches notification work:
// a claimed queued entry or an unanswered ask owns the tail, and a
// notification turn never consults notifications again.
func (in DrainInputs) ConsultsNotifications() bool {
	return !in.Queued && !in.Awaiting && !in.RanNotification
}

// DrainAction is the next step after a completed turn.
type DrainAction int

const (
	RunQueued DrainAction = iota
	// ArmGoalGate leaves the choice of continuation or idle to the goal fold.
	ArmGoalGate
	RunNotification
	RunDeferredContInline
	GoIdle
)

// DrainDecision is the pure post-turn choice. The caller owns the Session
// effects and their ordering.
type DrainDecision struct {
	Action       DrainAction
	SkipGoalGate bool
	// HoldGoalOnQuietYield permits a skipped-gate quiet yield to arm the
	// dependents goal hold before settling idle.
	HoldGoalOnQuietYield bool
	// DriveDelegateAttention permits consulting and driving owed delegate
	// attention at this tail.
	DriveDelegateAttention bool
	// RunContinuationInline permits running a deferred continuation inline when
	// the goal fold or an earlier turn left one pending.
	RunContinuationInline bool
}

// SelectDrainNextAction chooses what runs next and which tail work the turn
// permits. The caller handles claimed input first. Otherwise it folds the goal
// gate unless SkipGoalGate is true, even when a notification will run ahead of
// the resulting continuation.
func SelectDrainNextAction(in DrainInputs) DrainDecision {
	// A notification cannot advance the goal, and an already deferred
	// continuation has had its fold.
	skipGoalGate := in.RanNotification || in.HaveDeferredCont || in.Awaiting || in.AwaitingAnswer || in.SteeringParked
	var action DrainAction
	switch {
	case in.Queued:
		// A claimed message or steering carrier can itself be the user's reply.
		action = RunQueued
	case in.Awaiting || in.StartWaiting || in.HookStoppedInput || in.SteeringParked:
		action = GoIdle
		skipGoalGate = true
	case !in.RanNotification && in.NotificationsPending:
		action = RunNotification
	case !skipGoalGate:
		action = ArmGoalGate
	case in.HaveDeferredCont && !in.AwaitingAnswer:
		action = RunDeferredContInline
	default:
		action = GoIdle
	}
	return DrainDecision{
		Action:       action,
		SkipGoalGate: skipGoalGate,
		HoldGoalOnQuietYield: action != RunQueued && skipGoalGate &&
			!in.Awaiting && !in.AwaitingAnswer && !in.HookStoppedInput && !in.SteeringParked,
		DriveDelegateAttention: action != RunQueued && !in.RanNotification && action != RunNotification &&
			!in.Awaiting && !in.SteeringParked,
		RunContinuationInline: action == ArmGoalGate || action == RunDeferredContInline,
	}
}
