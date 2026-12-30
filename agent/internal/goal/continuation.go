package goal

import "time"

// Identity ties the turn's progress to the objective admitted at its start.
// A turn without an admitted goal imposes no identity check.
type Identity struct {
	objective  string
	createdAt  time.Time
	generation uint64
	valid      bool
}

func (e EvalState) Identity() Identity {
	return Identity{objective: e.Objective, createdAt: e.CreatedAt, generation: e.Generation, valid: true}
}

func (id Identity) Matches(eval EvalState) bool {
	return !id.valid || (id.generation == eval.Generation &&
		id.objective == eval.Objective && id.createdAt.Equal(eval.CreatedAt))
}

// Boundary labels how the worker's last turn ended. A wake that admits no
// turn leaves the last decision in place.
type Boundary int

const (
	_ Boundary = iota
	// MoreWork is a scheduling cut while the worker was still doing tools.
	MoreWork
	// WouldStop is an exit the worker chose.
	WouldStop
)

// Handoff carries a boundary to the next admission in the same drain. A
// fresh external drive starts with the zero value and takes the full prompt.
type Handoff struct {
	Boundary  Boundary
	Inline    bool
	delivered uint64
	goalDrive bool
}

// MarkDrive recognizes a goal-origin wake, or a supplied full render when a
// due assessment may let the goal change before admission.
func (h *Handoff) MarkDrive(goalOrigin, due bool, input string, eval EvalState) {
	h.goalDrive = goalOrigin || (due && input == Render(eval.Objective))
}

// Take consumes one admission's markers but retains the delivered generation.
func (h *Handoff) Take() Handoff {
	prior := *h
	*h = Handoff{delivered: h.delivered}
	return prior
}

// Resolve revalidates a drive against the final snapshot. Only an inline
// resumption at a scheduling cut can reuse the prompt already in history.
func (h Handoff) Resolve(eval EvalState, active bool, input string) (prompt string, silent, proceed bool) {
	if (h.Inline || h.goalDrive) && !active {
		return "", false, false
	}
	silent = h.Inline && h.Boundary == MoreWork && h.delivered == eval.Generation
	if (h.Inline || h.goalDrive) && !silent {
		input = Render(eval.Objective)
	}
	return input, silent, true
}

// RecordDelivery leaves the previous generation in place for a supplied
// nudge or an uncommitted transcript write.
func (h *Handoff) RecordDelivery(admission Handoff, eval EvalState, input string, committed bool) {
	if (admission.Inline || input == Render(eval.Objective)) && committed {
		h.delivered = eval.Generation
	}
}

// WakeHold says when a guaranteed wake can take over driving the goal.
type WakeHold int

const (
	NoHold WakeHold = iota
	HoldBeforeFold
	HoldAfterFold
)

// HoldOnWake keeps waiting out of the stall count. A continuation that made
// progress and explicitly yielded must still fold and persist that progress.
func HoldOnWake(continuation, progressed, quietYield bool) WakeHold {
	if continuation && !progressed || !continuation && quietYield {
		return HoldBeforeFold
	}
	if quietYield {
		return HoldAfterFold
	}
	return NoHold
}
