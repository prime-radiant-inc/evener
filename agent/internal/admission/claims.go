package admission

import (
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// ClaimStart names the active turn and charges only a fresh claim against the budget.
func ClaimStart(snapshot *mutationstore.Snapshot, id string, pending appwire.PendingMutation, record mutationstore.Record) {
	if pending.ExecutionState == "accepted" {
		record.ExecutionState = "claimed"
		pending.ExecutionState = "claimed"
		delete(snapshot.BudgetReservations, id)
		snapshot.AcceptedTurns++
		// No transcript item exists for this claim yet, so it must
		// report pending, not reflected. When ExecutionState was
		// already "incorporated" (a crash-recovery reclaim of a start
		// whose transcript append already landed), this branch is
		// skipped and the reflected state markClaimedUserTranscriptIncorporated
		// set earlier is left untouched.
		record.ProjectionState = mutationstore.AcceptedProjection(record.Method)
		pending.ProjectionState = mutationstore.AcceptedProjection(record.Method)
	}
	// The claim is the AUTHORITY on the slot, so it names this turn
	// UNCONDITIONALLY. The accept-side rule names a turn only when the
	// slot is free, because an accepted-but-unrun follow-up must not
	// steal the running turn's name; that rule alone is not enough.
	// After a running turn releases the slot, a later follow-up can be
	// accepted into the now-free slot before the serve loop claims the
	// OLDEST pending start, so the slot would name that follow-up. A
	// claim happens at a turn boundary and the sort above
	// deterministically selects the oldest pending start, so the turn
	// being named here is the one about to run -- never a concurrently
	// running turn -- and leaving the slot pointed at the follow-up
	// would aim a Stop at the wrong turn while the claimed turn ran
	// unfenced. A Stop fences the claimed turn.
	snapshot.ActiveTurnID = pending.TurnID
	snapshot.Journal[id] = record
	snapshot.PendingExecutions[id] = pending
}

// ClaimQueueHead performs the shared queue-head transition: it marks the
// head's journal record and pending execution claimed, removes the head, and
// advances the queue revision and accepted-turn count. Callers own eligibility
// checks, transcript refusals, active-slot policy and steering attachment.
func ClaimQueueHead(snapshot *mutationstore.Snapshot, activateTurn bool) (mutationstore.QueueEntry, mutationstore.Record, bool) {
	if len(snapshot.InputQueue) == 0 {
		return mutationstore.QueueEntry{}, mutationstore.Record{}, false
	}
	entry := snapshot.InputQueue[0]
	record := snapshot.Journal[entry.ClientMutationID]
	if activateTurn && record.StableTurnID == "" {
		ReserveTurnID(snapshot, &record)
	}
	record.ExecutionState = "claimed"
	record.ProjectionState = mutationstore.AcceptedProjection(record.Method)
	snapshot.Journal[entry.ClientMutationID] = record
	snapshot.PendingExecutions[entry.ClientMutationID] = appwire.PendingMutation{
		Actor:            WireActor(record.Actor),
		ClientMutationID: entry.ClientMutationID,
		Method:           record.Method,
		Input:            mutationstore.CloneInput(entry.Input),
		ExecutionState:   "claimed",
		TurnID:           record.StableTurnID,
		QueueEntryIDs:    []string{entry.ID},
		ProjectionState:  record.ProjectionState,
	}
	snapshot.InputQueue = snapshot.InputQueue[1:]
	snapshot.QueueRevision++
	delete(snapshot.BudgetReservations, entry.ClientMutationID)
	snapshot.AcceptedTurns++
	if activateTurn {
		snapshot.ActiveTurnID = record.StableTurnID
	}
	return entry, record, true
}

// ReturnClaimedStart restores a start's reservation. The caller owns projection
// and the active turn slot, which depend on how the claim was recovered.
func ReturnClaimedStart(snapshot *mutationstore.Snapshot, id string, pending appwire.PendingMutation, record *mutationstore.Record) {
	record.ExecutionState = "accepted"
	pending.ExecutionState = "accepted"
	snapshot.Journal[id] = *record
	snapshot.PendingExecutions[id] = pending
	if snapshot.AcceptedTurns > 0 {
		snapshot.AcceptedTurns--
	}
	snapshot.BudgetReservations[id] = mutationstore.BudgetReservation{TurnID: pending.TurnID, Slots: 1}
}

// ReturnClaimedInput undoes one unrecorded claim: a queue entry returns to the
// head with a fresh revision, and a start returns to accepted with its budget
// reservation restored.
func ReturnClaimedInput(snapshot *mutationstore.Snapshot, id string, pending appwire.PendingMutation, record *mutationstore.Record) error {
	switch pending.Method {
	case mutationstore.MethodQueue:
		if err := ReturnClaimedQueued(snapshot, id, pending, record); err != nil {
			return err
		}
		record.ExecutionState = "accepted"
		snapshot.QueueRevision++
	case mutationstore.MethodStart:
		projection := mutationstore.AcceptedProjection(record.Method)
		record.ProjectionState = projection
		pending.ProjectionState = projection
		ReturnClaimedStart(snapshot, id, pending, record)
		return nil
	}
	snapshot.Journal[id] = *record
	return nil
}

// ReconcileTranscript settles claims after the owning process exits. Only a
// matching mutation and stable turn prove delivery. Restore commits the result;
// stopped-session readers project the same waiting input without saving it.
func ReconcileTranscript(snapshot *mutationstore.Snapshot, incorporated, steeringOutcome map[string]string) error {
	for id, pending := range snapshot.PendingExecutions {
		record := snapshot.Journal[id]
		if pending.ExecutionState == "failureRecording" {
			continue
		}
		if pending.Method != mutationstore.MethodQueue && pending.Method != mutationstore.MethodStart {
			// Steering has its own delivery rules below.
			continue
		}
		if stableTurnID, ok := incorporated[id]; ok && stableTurnID == pending.TurnID {
			record.ExecutionState = "incorporated"
			record.ProjectionState = appwire.MutationProjectionReflected
			pending.ExecutionState = "incorporated"
			pending.ProjectionState = appwire.MutationProjectionReflected
			snapshot.PendingExecutions[id] = pending
			snapshot.Journal[id] = record
			continue
		}
		if pending.ExecutionState != "claimed" {
			continue
		}
		if pending.Method == mutationstore.MethodQueue {
			if err := ReturnClaimedQueued(snapshot, id, pending, &record); err != nil {
				return err
			}
			record.ExecutionState = "accepted"
			snapshot.Journal[id] = record
		} else {
			ReturnClaimedStart(snapshot, id, pending, &record)
		}
	}
	// A legacy claimed steer is still accepted until the transcript proves
	// delivery. Recover it in place so an unrecorded steer waits exactly once.
	for _, id := range snapshot.SteeringOrder {
		if pending, ok := snapshot.PendingExecutions[id]; ok && pending.ExecutionState == "claimed" {
			pending.ExecutionState = "accepted"
			snapshot.PendingExecutions[id] = pending
			record := snapshot.Journal[id]
			record.ExecutionState = "accepted"
			snapshot.Journal[id] = record
		}
	}
	// Restore can release an empty hold, but only a Stop can arm one.
	ReconcileSteering(snapshot, func(id string) string {
		if stableTurnID, ok := incorporated[id]; !ok || stableTurnID != snapshot.PendingExecutions[id].TurnID {
			return ""
		}
		// A steer the transcript holds under its reserved turn is
		// recorded whatever the entry's kind; a match never reads as
		// unrecorded.
		if state := steeringOutcome[id]; state != "" {
			return state
		}
		return "incorporated"
	}, false)
	snapshot.QueueRevision++
	return nil
}
