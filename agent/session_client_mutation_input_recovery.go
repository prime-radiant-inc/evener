package agent

import (
	"cmp"
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// HeadlessTranscriptTurn is the transcript's mark for one client mutation:
// the execution turn it belongs to, its stable turn id, and which row kinds
// the transcript holds for it.
type HeadlessTranscriptTurn struct {
	TurnID       string
	StableTurnID string
	User         bool
	Steering     bool
	Failure      bool
}

// HeadlessCompletion is a recorded completion row's outcome.
type HeadlessCompletion struct {
	Status    schema.TurnCompletionStatus
	Uncertain bool
}

// HeadlessTranscriptIndex is the transcript view a headless owner passes to
// RecoverTranscribed after a restart.
type HeadlessTranscriptIndex struct {
	Turns       map[string]HeadlessTranscriptTurn
	Completions map[string]HeadlessCompletion
}

// HeadlessRecoveredOutcome tells the worker to record a completion row (and,
// when WriteUserText is non-empty, the missing user row first) for a turn the
// previous owner left open.
type HeadlessRecoveredOutcome struct {
	TurnID           string `json:"turn_id"`
	ClientMutationID string `json:"client_mutation_id,omitempty"`
	// Status is the engine execution state the turn settles to:
	// "uncertain" or "interrupted".
	Status        string `json:"status"`
	Reason        string `json:"reason,omitempty"`
	WriteUserText string `json:"write_user_text,omitempty"`
	// Actor is who wrote the message. The input's own journal record keeps it.
	Actor schema.SessionActor `json:"-"`
}

// HeadlessRecovery is the result of reconciling a reopened snapshot against
// the transcript.
type HeadlessRecovery struct {
	Outcomes []HeadlessRecoveredOutcome
}

// RecoverTranscribed reconciles pending client-mutation input after a crash:
// recorded steering is finalized, claims that never reached the transcript wait
// again, starts that a Stop ended before that settle interrupted, and
// recorded-but-uncompleted turns settle uncertain. Holds, parked input and starts
// that no owner claimed are left as they were.
func (s *HeadlessClientMutationStore) RecoverTranscribed(index HeadlessTranscriptIndex) (HeadlessRecovery, error) {
	var recovery HeadlessRecovery
	err := s.store.mutate(func(snapshot *clientMutationSnapshot) error {
		// The next revision names the recovered queue, however much of it the
		// recovery moved, as after a native restore. It is the revision a reader
		// of the stopped session was shown this queue under, and no other queue
		// may carry it.
		recovered := snapshot.QueueRevision + 1
		recovery.Outcomes = append(recovery.Outcomes, snapshot.RecoveryOutcomes...)
		recordedSteering := func(id string) string {
			turn, ok := index.Turns[id]
			if !ok {
				return ""
			}
			if turn.Failure {
				return "failed"
			}
			if turn.Steering {
				return "incorporated"
			}
			return ""
		}
		// Settle steering whose transcript append landed, and drop order
		// remnants with no pending execution.
		for _, id := range slices.Clone(snapshot.SteeringOrder) {
			if _, ok := snapshot.PendingExecutions[id]; !ok {
				removeClientMutationSteeringOrder(snapshot, id)
				continue
			}
			if state := recordedSteering(id); state != "" {
				finalizeSteeringInSnapshot(snapshot, id, state)
			}
		}
		// Daemon steering has no journal record: a transcript row proves it
		// reached the harness, so it is not delivered a second time.
		snapshot.DaemonSteering = slices.DeleteFunc(snapshot.DaemonSteering, func(entry headlessDaemonSteering) bool {
			return recordedSteering(entry.ID) != ""
		})
		// A Stop fence left by the previous owner resolves each pending target
		// from the transcript first: a recorded completion wins over the Stop,
		// and only a turn with no completion is retired as interrupted before
		// the fence itself finalizes.
		fenceTurnID := ""
		if snapshot.InterruptFence != nil {
			fence := *snapshot.InterruptFence
			fenceTurnID = fence.ExpectedTurnID
			for id, pending := range snapshot.PendingExecutions {
				if pending.TurnID != fenceTurnID || slices.Contains(snapshot.SteeringOrder, id) {
					continue
				}
				mark, hasMark := index.Turns[id]
				recordedUser := hasMark && mark.User && (mark.StableTurnID == "" || mark.StableTurnID == pending.TurnID)
				if completion, ok := index.Completions[pending.TurnID]; ok {
					settlePendingTurnFromCompletion(snapshot, id, pending, completion)
					continue
				}
				if pending.Method == clientMutationMethodQueue && pending.ExecutionState == "claimed" && !recordedUser {
					// finalizeClientMutationInterrupt returns this claimed queue
					// entry to the queue rather than retiring it.
					continue
				}
				record := snapshot.Journal[id]
				record.OperationState = clientMutationOperationTerminal
				record.ExecutionState = "interrupted"
				record.ProjectionState = appwire.MutationProjectionReflected
				record.Payload = nil
				snapshot.Journal[id] = record
				delete(snapshot.PendingExecutions, id)
				delete(snapshot.BudgetReservations, id)
				if snapshot.ActiveTurnID == pending.TurnID {
					snapshot.ActiveTurnID = ""
				}
				outcome := HeadlessRecoveredOutcome{
					TurnID:           pending.TurnID,
					ClientMutationID: id,
					Status:           "interrupted",
					Reason:           "owner stopped before completion",
				}
				if !recordedUser && pending.Method == clientMutationMethodStart {
					outcome.Reason = "owner stopped before dispatch"
					outcome.WriteUserText = queuedInputFromClientMutation(clientMutationQueueEntry{Input: pending.Input}).Text
				}
				recovery.Outcomes = append(recovery.Outcomes, outcome)
			}
			claimedRecorded := map[string]bool{}
			for id, turn := range index.Turns {
				if turn.User {
					claimedRecorded[id] = true
				}
			}
			if _, err := finalizeClientMutationInterrupt(snapshot, s.store.sessionID, recordedSteering, claimedRecorded); err != nil {
				return err
			}
		}

		ids := make([]string, 0, len(snapshot.PendingExecutions))
		for id := range snapshot.PendingExecutions {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		dispatchedTurns := map[string]bool{}
		for _, id := range ids {
			pending, ok := snapshot.PendingExecutions[id]
			if !ok {
				continue
			}
			if pending.Method != clientMutationMethodStart && pending.Method != clientMutationMethodQueue {
				continue
			}
			mark, hasMark := index.Turns[id]
			recordedUser := hasMark && mark.User &&
				(mark.StableTurnID == "" || mark.StableTurnID == pending.TurnID)
			ended := pending.ExecutionState == appwire.PendingMutationEnded
			if !recordedUser && !ended && pending.ExecutionState != "incorporated" {
				if pending.Method == clientMutationMethodStart && pending.ExecutionState == "accepted" {
					// Every owner claims a start before it records or sends it, so
					// nothing of this one has happened.
					continue
				}
				// An owner records a claim in the transcript, and then marks it
				// incorporated, before it sends anything. This one has neither
				// mark, so nothing was sent and it waits again.
				record := snapshot.Journal[id]
				if err := returnClaimedInput(snapshot, id, pending, &record); err != nil {
					return err
				}
				if snapshot.ActiveTurnID == pending.TurnID {
					snapshot.ActiveTurnID = ""
				}
				continue
			}
			dispatchedTurns[pending.TurnID] = true
			if completion, ok := index.Completions[pending.TurnID]; ok {
				settlePendingTurnFromCompletion(snapshot, id, pending, completion)
				continue
			}
			if ended {
				// A Stop ended it before an owner sent anything, whatever the
				// owner had claimed or recorded of it.
				recovery.Outcomes = append(recovery.Outcomes, settleUndispatchedStart(snapshot, id, pending))
				continue
			}
			record := snapshot.Journal[id]
			settlePendingTurnRecord(snapshot, id, pending, record, "uncertain")
			outcome := HeadlessRecoveredOutcome{
				TurnID:           pending.TurnID,
				ClientMutationID: id,
				Status:           "uncertain",
				Reason:           "owner stopped after dispatch became possible",
			}
			if !recordedUser {
				outcome.WriteUserText = queuedInputFromClientMutation(clientMutationQueueEntry{Input: pending.Input}).Text
			}
			recovery.Outcomes = append(recovery.Outcomes, outcome)
		}

		// A recorded steering row for a turn with no completion and no pending
		// user turn (a carrier) may have dispatched too.
		steerIDs := make([]string, 0, len(index.Turns))
		for id := range index.Turns {
			steerIDs = append(steerIDs, id)
		}
		slices.Sort(steerIDs)
		seenTurns := map[string]bool{}
		for _, outcome := range recovery.Outcomes {
			seenTurns[outcome.TurnID] = true
		}
		for _, id := range steerIDs {
			mark := index.Turns[id]
			if !mark.Steering || mark.TurnID == "" || dispatchedTurns[mark.TurnID] || seenTurns[mark.TurnID] {
				continue
			}
			if _, done := index.Completions[mark.TurnID]; done {
				continue
			}
			seenTurns[mark.TurnID] = true
			status, reason := "uncertain", "owner stopped after dispatch became possible"
			if fenceTurnID != "" && mark.TurnID == fenceTurnID {
				status, reason = "interrupted", "owner stopped before completion"
			}
			recovery.Outcomes = append(recovery.Outcomes, HeadlessRecoveredOutcome{
				TurnID:           mark.TurnID,
				ClientMutationID: id,
				Status:           status,
				Reason:           reason,
			})
		}
		seenOutcomes := make(map[string]bool, len(recovery.Outcomes))
		uniqueOutcomes := recovery.Outcomes[:0]
		for _, outcome := range recovery.Outcomes {
			key := outcome.TurnID + "\x00" + outcome.ClientMutationID
			if seenOutcomes[key] {
				continue
			}
			seenOutcomes[key] = true
			outcome.Actor = snapshot.Journal[outcome.ClientMutationID].Actor
			uniqueOutcomes = append(uniqueOutcomes, outcome)
		}
		recovery.Outcomes = uniqueOutcomes
		snapshot.RecoveryOutcomes = slices.Clone(recovery.Outcomes)

		// A dangling active slot names no pending start or queue turn.
		if snapshot.ActiveTurnID != "" {
			ownerExists := false
			for _, pending := range snapshot.PendingExecutions {
				if pending.TurnID == snapshot.ActiveTurnID &&
					(pending.Method == clientMutationMethodStart || pending.Method == clientMutationMethodQueue) {
					ownerExists = true
					break
				}
			}
			if !ownerExists {
				snapshot.ActiveTurnID = ""
			}
		}
		snapshot.QueueRevision = recovered
		return nil
	})
	if err != nil {
		return HeadlessRecovery{}, err
	}
	slices.SortFunc(recovery.Outcomes, func(a, b HeadlessRecoveredOutcome) int {
		if c := cmp.Compare(a.TurnID, b.TurnID); c != 0 {
			return c
		}
		return cmp.Compare(a.ClientMutationID, b.ClientMutationID)
	})
	return recovery, nil
}

// SettleStoppedStarts settles the starts a Stop ended before the transcript
// held their messages, and returns what the owner records for each: the user
// row and an interrupted completion. Each outcome is durable until the owner
// acknowledges it (AcknowledgeRecoveryOutcome).
func (s *HeadlessClientMutationStore) SettleStoppedStarts() ([]HeadlessRecoveredOutcome, error) {
	owed := false
	s.store.read(func(snapshot *clientMutationSnapshot) { owed = len(owedClientInputs(snapshot)) != 0 })
	if !owed {
		return nil, nil
	}
	var outcomes []HeadlessRecoveredOutcome
	err := s.store.mutate(func(snapshot *clientMutationSnapshot) error {
		for _, id := range owedClientInputs(snapshot) {
			outcome := settleUndispatchedStart(snapshot, id, snapshot.PendingExecutions[id])
			outcome.Actor = snapshot.Journal[id].Actor
			outcomes = append(outcomes, outcome)
		}
		snapshot.RecoveryOutcomes = append(snapshot.RecoveryOutcomes, outcomes...)
		return nil
	})
	return outcomes, err
}

// settleUndispatchedStart retires a start that never reached the transcript and
// returns the record it is still owed there.
func settleUndispatchedStart(snapshot *clientMutationSnapshot, id string, pending appwire.PendingMutation) HeadlessRecoveredOutcome {
	settlePendingTurnRecord(snapshot, id, pending, snapshot.Journal[id], "interrupted")
	return HeadlessRecoveredOutcome{
		TurnID:           pending.TurnID,
		ClientMutationID: id,
		Status:           "interrupted",
		Reason:           "owner stopped before dispatch",
		WriteUserText:    queuedInputFromClientMutation(clientMutationQueueEntry{Input: pending.Input}).Text,
	}
}

func settlePendingTurnFromCompletion(snapshot *clientMutationSnapshot, id string, pending appwire.PendingMutation, completion HeadlessCompletion) {
	executionState := "uncertain"
	switch completion.Status {
	case schema.TurnCompleted:
		executionState = "terminal"
	case schema.TurnFailed:
		executionState = "failed"
	case schema.TurnInterrupted:
		if !completion.Uncertain {
			executionState = "interrupted"
		}
	}
	settlePendingTurnRecord(snapshot, id, pending, snapshot.Journal[id], executionState)
}

func settlePendingTurnRecord(snapshot *clientMutationSnapshot, id string, pending appwire.PendingMutation, record clientMutationRecord, executionState string) {
	record.OperationState = clientMutationOperationTerminal
	record.ExecutionState = executionState
	record.ProjectionState = appwire.MutationProjectionReflected
	record.Payload = nil
	snapshot.Journal[id] = record
	delete(snapshot.PendingExecutions, id)
	delete(snapshot.BudgetReservations, id)
	if snapshot.ActiveTurnID == pending.TurnID {
		snapshot.ActiveTurnID = ""
	}
}

// AcknowledgeRecoveryOutcome drops one durable recovery outcome after the
// owner wrote its transcript rows. A crash or write fault before the ack
// replays the outcome on the next recovery instead of losing the rows.
func (s *HeadlessClientMutationStore) AcknowledgeRecoveryOutcome(outcome HeadlessRecoveredOutcome) error {
	return s.store.mutate(func(snapshot *clientMutationSnapshot) error {
		snapshot.RecoveryOutcomes = slices.DeleteFunc(snapshot.RecoveryOutcomes, func(existing HeadlessRecoveredOutcome) bool {
			return existing.TurnID == outcome.TurnID && existing.ClientMutationID == outcome.ClientMutationID
		})
		return nil
	})
}
