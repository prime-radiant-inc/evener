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
}

// HeadlessRecovery is the result of reconciling a reopened snapshot against
// the transcript.
type HeadlessRecovery struct {
	Outcomes []HeadlessRecoveredOutcome
}

// RecoverTranscribed reconciles pending client-mutation input after a crash:
// recorded steering is finalized, unrecorded queue claims return to the queue
// head, recorded-but-uncompleted turns settle uncertain, and a start that
// never reached the transcript settles interrupted. Holds and parked input are
// left as they were.
func (s *HeadlessClientMutationStore) RecoverTranscribed(index HeadlessTranscriptIndex) (HeadlessRecovery, error) {
	var recovery HeadlessRecovery
	err := s.store.mutate(func(snapshot *clientMutationSnapshot) error {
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
		// A Stop fence left by the previous owner finalizes from the transcript.
		if snapshot.InterruptFence != nil {
			fence := *snapshot.InterruptFence
			type fencedTarget struct {
				id      string
				pending appwire.PendingMutation
			}
			var fencedTargets []fencedTarget
			for id, pending := range snapshot.PendingExecutions {
				if pending.TurnID == fence.ExpectedTurnID && !slices.Contains(snapshot.SteeringOrder, id) {
					fencedTargets = append(fencedTargets, fencedTarget{id: id, pending: pending})
				}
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
			for _, target := range fencedTargets {
				record := snapshot.Journal[target.id]
				if record.ExecutionState != "interrupted" {
					continue
				}
				mark, hasMark := index.Turns[target.id]
				recordedUser := hasMark && mark.User && (mark.StableTurnID == "" || mark.StableTurnID == target.pending.TurnID)
				if recordedUser || (hasMark && mark.Steering) {
					recovery.Outcomes = append(recovery.Outcomes, HeadlessRecoveredOutcome{
						TurnID:           fence.ExpectedTurnID,
						ClientMutationID: target.id,
						Status:           "interrupted",
						Reason:           "owner stopped before completion",
					})
					continue
				}
				if target.pending.Method == clientMutationMethodStart {
					text := queuedInputFromClientMutation(clientMutationQueueEntry{Input: target.pending.Input}).Text
					recovery.Outcomes = append(recovery.Outcomes, HeadlessRecoveredOutcome{
						TurnID:           fence.ExpectedTurnID,
						ClientMutationID: target.id,
						Status:           "interrupted",
						Reason:           "owner stopped before dispatch",
						WriteUserText:    text,
					})
				}
			}
			if !slices.ContainsFunc(recovery.Outcomes, func(outcome HeadlessRecoveredOutcome) bool {
				return outcome.TurnID == fence.ExpectedTurnID
			}) {
				var carrierIDs []string
				for id, mark := range index.Turns {
					if mark.Steering && mark.TurnID == fence.ExpectedTurnID {
						carrierIDs = append(carrierIDs, id)
					}
				}
				slices.Sort(carrierIDs)
				if len(carrierIDs) > 0 {
					recovery.Outcomes = append(recovery.Outcomes, HeadlessRecoveredOutcome{
						TurnID:           fence.ExpectedTurnID,
						ClientMutationID: carrierIDs[0],
						Status:           "interrupted",
						Reason:           "owner stopped before completion",
					})
				}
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
			if !recordedUser && pending.ExecutionState != "incorporated" {
				record := snapshot.Journal[id]
				if pending.Method == clientMutationMethodQueue {
					// A claimed queue entry that never reached the transcript did
					// not run: put it back at the head.
					if err := returnClaimedQueuedMutation(snapshot, id, pending, &record); err != nil {
						return err
					}
					record.ExecutionState = "accepted"
					snapshot.Journal[id] = record
					snapshot.QueueRevision++
				} else {
					text := queuedInputFromClientMutation(clientMutationQueueEntry{Input: pending.Input}).Text
					record.OperationState = clientMutationOperationTerminal
					record.ExecutionState = "interrupted"
					record.ProjectionState = appwire.MutationProjectionReflected
					record.Payload = nil
					snapshot.Journal[id] = record
					delete(snapshot.PendingExecutions, id)
					delete(snapshot.BudgetReservations, id)
					recovery.Outcomes = append(recovery.Outcomes, HeadlessRecoveredOutcome{
						TurnID:           pending.TurnID,
						ClientMutationID: id,
						Status:           "interrupted",
						Reason:           "owner stopped before dispatch",
						WriteUserText:    text,
					})
				}
				if snapshot.ActiveTurnID == pending.TurnID {
					snapshot.ActiveTurnID = ""
				}
				continue
			}
			dispatchedTurns[pending.TurnID] = true
			record := snapshot.Journal[id]
			record.OperationState = clientMutationOperationTerminal
			record.ProjectionState = appwire.MutationProjectionReflected
			record.Payload = nil
			executionState := "uncertain"
			if completion, ok := index.Completions[pending.TurnID]; ok {
				switch completion.Status {
				case schema.TurnCompleted:
					executionState = "terminal"
				case schema.TurnFailed:
					executionState = "failed"
				case schema.TurnInterrupted:
					if completion.Uncertain {
						executionState = "uncertain"
					} else {
						executionState = "interrupted"
					}
				}
				record.ExecutionState = executionState
				snapshot.Journal[id] = record
				delete(snapshot.PendingExecutions, id)
				delete(snapshot.BudgetReservations, id)
				if snapshot.ActiveTurnID == pending.TurnID {
					snapshot.ActiveTurnID = ""
				}
				continue
			}
			record.ExecutionState = "uncertain"
			snapshot.Journal[id] = record
			delete(snapshot.PendingExecutions, id)
			delete(snapshot.BudgetReservations, id)
			if snapshot.ActiveTurnID == pending.TurnID {
				snapshot.ActiveTurnID = ""
			}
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
			recovery.Outcomes = append(recovery.Outcomes, HeadlessRecoveredOutcome{
				TurnID:           mark.TurnID,
				ClientMutationID: id,
				Status:           "uncertain",
				Reason:           "owner stopped after dispatch became possible",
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
