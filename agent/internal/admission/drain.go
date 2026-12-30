package admission

import "strings"

// DrainInputs describes a completed turn and the work waiting at its tail.
type DrainInputs struct {
	RanNotification      bool
	HaveDeferredCont     bool
	QueuedText           string
	QueuedImages         int
	QueuedFiles          int
	QueuedSkills         int
	QueuedCommands       int
	QueuedCarrier        bool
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

// SelectDrainNextAction chooses what runs next. The caller handles claimed
// input first. Otherwise it folds the goal gate unless skipGoalGate is true,
// even when a notification will run ahead of the resulting continuation.
func SelectDrainNextAction(in DrainInputs) (action DrainAction, skipGoalGate bool) {
	// A notification cannot advance the goal, and an already deferred
	// continuation has had its fold.
	skipGoalGate = in.RanNotification || in.HaveDeferredCont || in.Awaiting || in.AwaitingAnswer || in.SteeringParked
	queued := strings.TrimSpace(in.QueuedText) != "" || in.QueuedImages > 0 || in.QueuedFiles > 0 ||
		in.QueuedSkills > 0 || in.QueuedCommands > 0 || in.QueuedCarrier
	switch {
	case queued:
		// A claimed message or steering carrier can itself be the user's reply.
		return RunQueued, skipGoalGate
	case in.Awaiting || in.StartWaiting || in.HookStoppedInput || in.SteeringParked:
		return GoIdle, true
	case !in.RanNotification && in.NotificationsPending:
		return RunNotification, skipGoalGate
	case !skipGoalGate:
		return ArmGoalGate, skipGoalGate
	case in.HaveDeferredCont && !in.AwaitingAnswer:
		return RunDeferredContInline, skipGoalGate
	default:
		return GoIdle, skipGoalGate
	}
}
