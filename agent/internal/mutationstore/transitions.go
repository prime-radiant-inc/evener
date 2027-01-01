package mutationstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// AcceptedProjection reports the projection state a mutation carries the
// moment it is accepted. Accepted input is durable, but nothing in
// authoritative state describes it until transcript incorporation, so the
// input-bearing methods report pending: a client told `reflected` here would
// drop its optimistic copy while no authoritative item had replaced it.
// Interrupt and cancel are terminal at acceptance -- their whole effect is
// already carried by state the client can read.
//
// This is the only place the method-to-state mapping lives. Call sites pass the
// result rather than repeating the switch.
func AcceptedProjection(method string) appwire.MutationProjectionState {
	switch method {
	case MethodNotesHumanSet, MethodSessionMessage, MethodStart,
		MethodSteer,
		MethodQueue,
		MethodDrain,
		MethodPromote:
		return appwire.MutationProjectionPending
	case MethodInterrupt:
		return appwire.MutationProjectionReflected
	case MethodCancel:
		return appwire.MutationProjectionRemoved
	default:
		// An unrecognized method has not proven its effect is visible.
		return appwire.MutationProjectionPending
	}
}

// Receipt projects the journal's answer for one stored record.
func Receipt(
	threadID string,
	record Record,
	disposition appwire.MutationDisposition,
	projectionState appwire.MutationProjectionState,
) appwire.MutationReceipt {
	turnID := record.StableTurnID
	if record.Method == MethodQueue && record.ExecutionState == "accepted" {
		// A message still in the queue has no turn: it can be steered or
		// cancelled before one takes it.
		turnID = ""
	}
	return appwire.MutationReceipt{
		ClientMutationID: record.ClientMutationID,
		Disposition:      disposition,
		ThreadID:         threadID,
		InstanceID:       threadID,
		TurnID:           turnID,
		QueueEntryIDs:    append([]string(nil), record.StableQueueEntryIDs...),
		ProjectionState:  projectionState,
	}
}

// ApplyRecord settles a record with its journaled result.
func ApplyRecord(
	record *Record,
	result json.RawMessage,
	projectionState appwire.MutationProjectionState,
) {
	record.OperationState = OperationApplied
	record.ExecutionState = "accepted"
	record.ProjectionState = projectionState
	record.Result = append(json.RawMessage(nil), result...)
}

// Reject records the daemon's own durable verdict for a refused mutation.
func Reject(record *Record, err error) {
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		wireErr = appwire.Conflict(err.Error())
	}
	wireErr = wireErr.NotAccepted(record.ClientMutationID)
	// The record keeps the standard data, the part of a wrapped one it embeds.
	data, _ := appwire.ErrorDataOf(wireErr.Data)
	// The one place a journaled rejection is created: stamp the cause
	// explicitly, OVERWRITING any cause the refused error carried (the
	// NotAccepted mark preserves them, and the producer set of refusal arms
	// grows). This rejection is the daemon's own durable verdict - the only
	// refusal a client may treat as certain for the wire - and both the
	// in-band response and a journal replay rebuild from this record, so one
	// stamp covers both.
	data.Cause = appwire.JournaledRejectionCause
	record.OperationState = OperationRejected
	record.ExecutionState = "rejected"
	record.ProjectionState = appwire.MutationProjectionRemoved
	record.Payload = nil
	record.Rejection = &Rejection{
		Code:    wireErr.Code,
		Message: wireErr.Message,
		Data:    data,
	}
}

// RejectionError renders the durable rejection stored on a record.
func RejectionError(record Record) error {
	if record.Rejection == nil {
		return appwire.InternalError("client mutation rejection is missing")
	}
	data, ok := appwire.ErrorDataOf(record.Rejection.Data)
	if !ok {
		// An unreadable rejection body renders verbatim; the conservative
		// client default then treats the wire as uncertain.
		return appwire.WireError{
			Code:    record.Rejection.Code,
			Message: record.Rejection.Message,
			Data:    record.Rejection.Data,
		}
	}
	// The render-side half of the journaledRejection stamp: this helper is
	// the one home every journal-rejection render path flows through, and it
	// KNOWS it renders a record the daemon's journal holds - so the stamp is
	// set here regardless of what the persisted bytes carry. A rejection
	// persisted by pre-upgrade code carries no cause, and its replay would
	// otherwise classify delivery-uncertain on the flipped client: an
	// unchanged resend inheriting the rejected id would replay the same
	// recorded rejection forever. The write-site stamp in Reject stays as
	// belt-and-braces; both write the same constant.
	data.Cause = appwire.JournaledRejectionCause
	return appwire.WireError{
		Code:    record.Rejection.Code,
		Message: record.Rejection.Message,
		Data:    data,
	}
}

// Replay decodes the journaled response of a retried mutation and reports it
// as replayed. receipt points into response.
func Replay(record Record, response any, receipt *appwire.MutationReceipt) error {
	if err := ReplayResult(record, response); err != nil {
		return err
	}
	receipt.Disposition = appwire.MutationDispositionReplayed
	receipt.ProjectionState = record.ProjectionState
	return nil
}

// ReplayResult decodes the journaled response of a retried mutation.
func ReplayResult(record Record, response any) error {
	if len(record.Result) == 0 {
		return appwire.InternalError("client mutation result is missing")
	}
	if err := json.Unmarshal(record.Result, response); err != nil {
		return fmt.Errorf("decode client mutation result: %w", err)
	}
	return nil
}

// SettleWithoutTurn ends a mutation that leaves nothing for a turn to run.
func SettleWithoutTurn(record *Record, executionState string, response any) error {
	result, err := json.Marshal(response)
	if err != nil {
		return err
	}
	record.OperationState = OperationTerminal
	record.ExecutionState = executionState
	record.ProjectionState = appwire.MutationProjectionRemoved
	record.Payload = nil
	record.Result = result
	return nil
}

// SettlePendingTurnFromCompletion settles a pending execution from the
// transcript's recorded completion for its turn. Only an interrupted
// completion may be uncertain; any other completion state is final.
func SettlePendingTurnFromCompletion(
	snapshot *Snapshot,
	id string,
	pending appwire.PendingMutation,
	status schema.TurnCompletionStatus,
	uncertain bool,
) {
	executionState := "uncertain"
	switch status {
	case schema.TurnCompleted:
		executionState = "terminal"
	case schema.TurnFailed:
		executionState = "failed"
	case schema.TurnInterrupted:
		if !uncertain {
			executionState = "interrupted"
		}
	}
	SettlePendingTurnRecord(snapshot, id, pending, executionState)
}

// SettlePendingTurnRecord looks up the journal record for id, retires the
// pending execution, releases its budget reservation, and clears the active
// slot when this turn owns it. pending is the snapshot's PendingExecutions
// entry for id; the owner reads and updates the journal record itself.
func SettlePendingTurnRecord(
	snapshot *Snapshot,
	id string,
	pending appwire.PendingMutation,
	executionState string,
) {
	record := snapshot.Journal[id]
	record.OperationState = OperationTerminal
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

// RemoveQueueSource releases a queued message's reservations and retires its
// source record because the message left the queue without running a turn.
func RemoveQueueSource(snapshot *Snapshot, entry QueueEntry, executionState string) {
	delete(snapshot.BudgetReservations, entry.ClientMutationID)
	record, ok := snapshot.Journal[entry.ClientMutationID]
	if !ok {
		return
	}
	record.OperationState = OperationTerminal
	record.ExecutionState = executionState
	record.ProjectionState = appwire.MutationProjectionRemoved
	record.Payload = nil
	// No turn ran it, so the one it reserved names nothing.
	record.StableTurnID = ""
	snapshot.Journal[entry.ClientMutationID] = record
}

// QueueEntryIndex finds an input queue entry by its stable entry id.
func QueueEntryIndex(entries []QueueEntry, id string) int {
	for i, entry := range entries {
		if entry.ID == id {
			return i
		}
	}
	return -1
}

// QueueEntryReserved reports whether a live in-flight mutation reserves the
// queue entry.
func QueueEntryReserved(snapshot *Snapshot, entryID string) bool {
	for _, record := range snapshot.Journal {
		if record.OperationState != OperationInFlight || record.reservationReleased {
			continue
		}
		if slices.Contains(record.StableQueueEntryIDs, entryID) {
			return true
		}
	}
	return false
}

// AcknowledgeRecoveryOutcome drops a durable recovery outcome once the owner
// wrote the transcript rows it calls for. Outcomes remain until this
// acknowledgement, so a crash or write fault replays them instead of losing
// the rows.
func AcknowledgeRecoveryOutcome(snapshot *Snapshot, outcome RecoveredOutcome) {
	snapshot.RecoveryOutcomes = slices.DeleteFunc(snapshot.RecoveryOutcomes, func(existing RecoveredOutcome) bool {
		return existing.TurnID == outcome.TurnID && existing.ClientMutationID == outcome.ClientMutationID
	})
}

// retakeQueueReservation gives a retried record its queue entries back. A drain
// goes on without the ones another mutation reserved in the meantime; a record
// left with none is rejected. Entries that already left the queue are the
// effect's to settle.
func retakeQueueReservation(snapshot *Snapshot, record *Record) {
	record.reservationReleased = false
	free := slices.DeleteFunc(slices.Clone(record.StableQueueEntryIDs), func(entryID string) bool {
		return QueueEntryReserved(snapshot, entryID)
	})
	switch {
	case len(free) == len(record.StableQueueEntryIDs):
	case len(free) > 0 && record.Method == MethodDrain:
		record.StableQueueEntryIDs = free
	default:
		Reject(record, appwire.Conflict("queue entry is reserved by another mutation"))
	}
}

// ApplyCancelQueued removes the cancelled queue entry, journals the response
// carrying the removed content, and retires the cancellation as a terminal
// mutation without a turn.
func ApplyCancelQueued(
	threadID string,
	snapshot *Snapshot,
	record *Record,
	response *appwire.TurnCancelQueuedResponse,
	consumed *[]string,
) error {
	index := QueueEntryIndex(snapshot.InputQueue, record.StableQueueEntryIDs[0])
	if index < 0 {
		Reject(record, appwire.Conflict("reserved queue entry is no longer available"))
		return nil
	}
	entry := snapshot.InputQueue[index]
	text, images := queueEntryRemovedContent(entry)
	*response = appwire.TurnCancelQueuedResponse{
		RemovedText:   text,
		RemovedImages: images,
		Receipt:       Receipt(threadID, *record, appwire.MutationDispositionApplied, AcceptedProjection(record.Method)),
	}
	if entry.ClientMutationID != "" {
		response.Receipt.ConsumedClientMutationIDs = []string{entry.ClientMutationID}
		if consumed != nil {
			*consumed = []string{entry.ClientMutationID}
		}
	}
	snapshot.InputQueue = append(snapshot.InputQueue[:index], snapshot.InputQueue[index+1:]...)
	snapshot.QueueRevision++
	RemoveQueueSource(snapshot, entry, "canceled")
	return SettleWithoutTurn(record, "canceled", response)
}

// queueEntryRemovedContent reports the user-visible content a cancelled queue
// entry carried: the concatenated text items and the image count.
func queueEntryRemovedContent(entry QueueEntry) (text string, images int) {
	for _, item := range entry.Input {
		switch item.Type {
		case "text":
			text += item.Text
		case "image":
			images++
		}
	}
	return text, images
}

// settleDeadReservations decides the in-flight records that nobody carries out:
// the process that reserved them is gone, or they ended without their effect.
// owners holds the attempts that still run. No retry has to come. A cancel is
// carried out, because the person removed its message; a retry that does come is
// a replay. Every other record lets go of what it reserved but keeps the ids, so
// a retry acts on the same messages or is refused.
func settleDeadReservations(snapshot *Snapshot, sessionID string, owners map[string]owner) error {
	for id, record := range snapshot.Journal {
		if _, owned := owners[id]; owned || record.OperationState != OperationInFlight {
			continue
		}
		if record.Method == MethodCancel && len(record.StableQueueEntryIDs) != 0 {
			var response appwire.TurnCancelQueuedResponse
			if err := ApplyCancelQueued(sessionID, snapshot, &record, &response, nil); err != nil {
				return fmt.Errorf("carry out queue cancellation %q: %w", id, err)
			}
		} else {
			record.reservationReleased = true
		}
		snapshot.Journal[id] = record
	}
	return nil
}
