package admission

import (
	"slices"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// SteeringCarrierRailOpen reports whether the steering rail is open to a claim
// at all, before asking whether any steer is ready to use it.
//
// A Stop parks pending user steering until the user asks for something to run,
// the same way QueueHeld parks the input queue. Claiming the steering carrier
// while it is parked would hand the steer to a turn the Stop just ended, so it
// is refused -- mirroring popQueueHead's QueueHeld gate (issue #174). The steer
// stays in PendingExecutions/SteeringOrder; nothing moves, so its causal
// provenance is never at risk (issue #146, Option C).
func SteeringCarrierRailOpen(snapshot *mutationstore.Snapshot) bool {
	return snapshot.InterruptFence == nil && !snapshot.SteeringHeld && ActiveSlotFree(snapshot)
}

// IsClaimableStartPending reports whether pending is a start the claim path may
// claim: accepted or already incorporated from a transcript.
func IsClaimableStartPending(pending appwire.PendingMutation) bool {
	return pending.Method == mutationstore.MethodStart &&
		(pending.ExecutionState == "accepted" || pending.ExecutionState == "incorporated")
}

// SteeringWaitsAheadOf reports whether steering a person sent goes before the
// start or queued message that reserved turnID: no turn took it, it was
// accepted first, and a carrier can run it now. Everything else on the steering
// rail -- a note, another session's message, the daemon's own reminders --
// rides in whichever turn runs next. So does a steer a failed attempt parked:
// the messages behind it do not wait for the wake it needs. An id that carries
// no place in the order of acceptance, from a daemon that reserved none, waits
// for no steer.
func SteeringWaitsAheadOf(snapshot *mutationstore.Snapshot, inFlight map[string]string, parked bool, turnID string) bool {
	place, ordered := StartSequence(turnID)
	if !ordered || parked || !SteeringCarrierRailOpen(snapshot) {
		return false
	}
	return slices.ContainsFunc(snapshot.SteeringOrder, func(id string) bool {
		pending := snapshot.PendingExecutions[id]
		steer, ordered := StartSequence(pending.TurnID)
		_, inFlight := inFlight[id]
		return ordered && steer < place && !inFlight && pending.ExecutionState == "accepted" && IsSentSteering(pending.Method)
	})
}

// SteeringWaitsAheadOfStart is SteeringWaitsAheadOf for a waiting start. One
// the transcript already holds is a turn to finish and goes first.
func SteeringWaitsAheadOfStart(snapshot *mutationstore.Snapshot, inFlight map[string]string, parked bool, start appwire.PendingMutation) bool {
	return start.ExecutionState != "incorporated" && SteeringWaitsAheadOf(snapshot, inFlight, parked, start.TurnID)
}

// ClaimableSteeringCarrier names the first eligible pending steer and the
// reserved turn it already owns, or "" when no steer is ready to carry one: the
// rail is closed, or a waiting start goes first and carries the steering in its
// own turn. The claim above walks the order once through this; nothing else
// decides carrier eligibility, so a caller cannot ask a different question of
// the same order.
//
// inFlight holds the steers a turn popped and is appending, and those whose
// append landed and whose incorporation write the store refused: accepted in
// the store and absent from the queue. A carrier claimed for one would drain
// nothing of its own, so it is not eligible.
//
// A carrier enters as user input, which a pending ask_user question accepts.
// While askPending, another session's message is therefore not eligible: it
// waits for the turn that carries the user's answer.
func ClaimableSteeringCarrier(snapshot *mutationstore.Snapshot, inFlight map[string]string, parked, noStartRunner, askPending bool) (clientMutationID, turnID string) {
	if !SteeringCarrierRailOpen(snapshot) {
		return "", ""
	}
	for _, pending := range snapshot.PendingExecutions {
		if !noStartRunner && IsClaimableStartPending(pending) && !StartParked(snapshot, pending) && !SteeringWaitsAheadOfStart(snapshot, inFlight, parked, pending) {
			return "", ""
		}
	}
	for _, id := range snapshot.SteeringOrder {
		pending, exists := snapshot.PendingExecutions[id]
		if !exists || pending.ExecutionState != "accepted" || pending.TurnID == "" {
			continue
		}
		if _, ok := inFlight[id]; ok {
			continue
		}
		if askPending && pending.Method == mutationstore.MethodSessionMessage {
			continue
		}
		return id, pending.TurnID
	}
	if len(snapshot.DaemonSteering) > 0 {
		entry := snapshot.DaemonSteering[0]
		if entry.TurnID != "" {
			return entry.ID, entry.TurnID
		}
	}
	return "", ""
}
