package admission

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func PrepareDrainAsSteer(
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnDrainAsSteerParams,
) error {
	if snapshot.QueueRevision != params.ExpectedQueueRevision {
		mutationstore.Reject(record, appwire.Conflict("queue revision changed"))
		return nil
	}
	waiting := slices.DeleteFunc(slices.Clone(snapshot.InputQueue), func(entry mutationstore.QueueEntry) bool {
		return mutationstore.QueueEntryReserved(snapshot, entry.ID)
	})
	if len(waiting) == 0 && len(params.Input) == 0 {
		if len(snapshot.InputQueue) != 0 {
			mutationstore.Reject(record, appwire.Conflict("queue contains an entry reserved by another mutation"))
			return nil
		}
		mutationstore.Reject(record, appwire.Conflict("queue is empty"))
		return nil
	}
	ReserveTurnID(snapshot, record)
	record.StableQueueEntryIDs = queueIDs(waiting)
	record.ExecutionState = "accepted"
	return nil
}

// NameConversationInputs records which messages the words of an accepted
// mutation come from: its own, and those of the queued messages it reserves.
func NameConversationInputs(snapshot *mutationstore.Snapshot, record *mutationstore.Record, hasInput bool) {
	var reserved []mutationstore.QueueEntry
	if record.Method == mutationstore.MethodDrain || record.Method == mutationstore.MethodPromote {
		reserved, _ = takeQueueEntries(snapshot.InputQueue, record.StableQueueEntryIDs)
	}
	nameConversationInputsOf(snapshot, record, reserved, hasInput)
}

func nameConversationInputsOf(snapshot *mutationstore.Snapshot, record *mutationstore.Record, sources []mutationstore.QueueEntry, hasInput bool) {
	var ids []string
	if hasInput {
		ids = append(ids, "client:"+record.ClientMutationID)
	}
	for _, source := range sources {
		ids = append(ids, snapshot.Journal[source.ClientMutationID].ConversationInputIDs...)
	}
	slices.Sort(ids)
	record.ConversationInputIDs = slices.Compact(ids)
}

// takeWaitingStarts takes the starts that wait out of the snapshot and returns
// the messages a drain steers: queued, with those starts between them in the
// order they were accepted. A start that waits is a message that waits, and one
// left behind would run after words accepted later.
//
// Three kinds of start keep their own turn: the one that runs next anyway, whose
// prompt the drained words follow; the reply to a question, which settles that
// question alone; and the one with a voice presentation, which is evidence about
// its own words alone. So does one whose id carries no place in the order of
// acceptance.
func takeWaitingStarts(snapshot *mutationstore.Snapshot, queued []mutationstore.QueueEntry) []mutationstore.QueueEntry {
	place := func(id string) (uint64, bool) {
		return StartSequence(snapshot.Journal[id].StableTurnID)
	}
	var starts []string
	ahead := slices.DeleteFunc(slices.Clone(snapshot.SteeringOrder), func(id string) bool {
		return snapshot.PendingExecutions[id].ExecutionState != "accepted" || !IsSentSteering(snapshot.PendingExecutions[id].Method)
	})
	ahead = append(ahead, QueueMutationIDs(queued)...)
	for id, pending := range snapshot.PendingExecutions {
		if _, ordered := place(id); ordered && pending.Method == mutationstore.MethodStart && pending.ExecutionState == "accepted" {
			starts = append(starts, id)
		}
	}
	slices.SortFunc(starts, func(a, b string) int {
		first, _ := place(a)
		second, _ := place(b)
		return cmp.Compare(first, second)
	})
	messages := slices.Clone(queued)
	for i, id := range starts {
		start, _ := place(id)
		runsNext := i == 0 && ActiveSlotFree(snapshot) && !slices.ContainsFunc(ahead, func(other string) bool {
			sequence, ordered := place(other)
			return ordered && sequence < start
		})
		pending, record := snapshot.PendingExecutions[id], snapshot.Journal[id]
		spoken := slices.ContainsFunc(pending.Input, func(item appwire.InputItem) bool { return item.VoicePresentation != nil })
		if runsNext || spoken || answersQuestion(appwire.TurnStartParams{Input: pending.Input, ExpectedAskRevision: record.Preconditions.ExpectedAskRevision}) {
			continue
		}
		index := slices.IndexFunc(messages, func(entry mutationstore.QueueEntry) bool {
			sequence, ordered := place(entry.ClientMutationID)
			return !ordered || sequence > start
		})
		if index < 0 {
			index = len(messages)
		}
		messages = slices.Insert(messages, index, mutationstore.QueueEntry{
			Actor:            record.Actor,
			ClientMutationID: id,
			Input:            pending.Input,
			Files:            record.Files,
		})
		delete(snapshot.PendingExecutions, id)
		if snapshot.ActiveTurnID == pending.TurnID {
			snapshot.ActiveTurnID = ""
		}
	}
	return messages
}

func ApplyDrainAsSteer(
	threadID string,
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnDrainAsSteerParams,
	response *appwire.TurnDrainAsSteerResponse,
	consumed *[]string,
	combine func([]mutationstore.QueueEntry, []appwire.InputItem, []schema.AttachedFile) ([]appwire.InputItem, []schema.AttachedFile),
) error {
	entries, remaining := takeQueueEntries(snapshot.InputQueue, record.StableQueueEntryIDs)
	if len(entries) != len(record.StableQueueEntryIDs) {
		// A drain cut off between its reservation and this effect: the messages
		// that ran in the meantime are not said twice.
		record.StableQueueEntryIDs = queueIDs(entries)
	}
	if len(entries) == 0 && len(params.Input) == 0 {
		record.StableTurnID = ""
		*response = appwire.TurnDrainAsSteerResponse{Receipt: mutationstore.Receipt(threadID, *record, appwire.MutationDispositionApplied, appwire.MutationProjectionRemoved)}
		return mutationstore.SettleWithoutTurn(record, "terminal", response)
	}
	// Draining IS the user asking for the queue to run. A drain that found
	// nothing to run releases no hold.
	snapshot.QueueHeld = false
	// Draining is a user-initiated run, so the parked steer is released too
	// (issue #174).
	snapshot.SteeringHeld = false
	entries = takeWaitingStarts(snapshot, entries)
	nameConversationInputsOf(snapshot, record, entries, len(params.Input) > 0)
	carrySelectedCommandPreparations(snapshot, record, entries)
	carryAskCaptures(snapshot, record, entries, len(params.Input) > 0)
	for _, entry := range entries {
		mutationstore.RemoveQueueSource(snapshot, entry, "transformed")
	}
	consumedIDs := QueueMutationIDs(entries)
	if consumed != nil {
		*consumed = consumedIDs
	}
	steeringInput, combinedFiles := combine(entries, params.Input, record.Files)
	snapshot.InputQueue = remaining
	snapshot.QueueRevision++
	*response = appwire.TurnDrainAsSteerResponse{Receipt: mutationstore.Receipt(threadID, *record, appwire.MutationDispositionApplied, mutationstore.AcceptedProjection(record.Method))}
	// Durable, so a replay reports it too: mutationstore.ReplayResult
	// unmarshals this same JSON, and the replay branch never calls
	// reflectDurableInputQueue to re-announce it any other way.
	response.Receipt.ConsumedClientMutationIDs = consumedIDs
	result, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return marshalErr
	}
	// Drain combines entries from potentially different authors into one
	// message, so attribute it to the draining actor. The drained entries'
	// attachments keep their original order ahead of any files the drain
	// itself carried in params.Input, with colliding markers renumbered
	// consistently across prose, pending items, and Files.
	record.Files = combinedFiles
	AddPendingSteering(snapshot, record, steeringInput)
	mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
	return nil
}

func PreparePromoteQueued(
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnPromoteQueuedAsSteerParams,
) error {
	// The entry id names the message the person chose, and the index only where
	// it stood when they chose it.
	entryID := params.ExpectedEntryID
	if entryID == "" {
		if params.Index < 0 || params.Index >= len(snapshot.InputQueue) {
			mutationstore.Reject(record, appwire.Conflict(fmt.Sprintf("promote: queue index %d out of range (depth %d)", params.Index, len(snapshot.InputQueue))))
			return nil
		}
		entryID = snapshot.InputQueue[params.Index].ID
	} else if mutationstore.QueueEntryIndex(snapshot.InputQueue, entryID) < 0 && !queuedMessageKnown(snapshot, entryID) {
		mutationstore.Reject(record, appwire.Conflict("promote: the queue holds no such entry"))
		return nil
	}
	if mutationstore.QueueEntryReserved(snapshot, entryID) {
		mutationstore.Reject(record, appwire.Conflict("queue entry is reserved by another mutation"))
		return nil
	}
	ReserveTurnID(snapshot, record)
	record.StableQueueEntryIDs = []string{entryID}
	record.ExecutionState = "accepted"
	return nil
}

// queuedMessageKnown reports whether entryID names a message this session
// accepted into its queue, wherever that message is now.
func queuedMessageKnown(snapshot *mutationstore.Snapshot, entryID string) bool {
	for _, record := range snapshot.Journal {
		if record.Method == mutationstore.MethodQueue && slices.Contains(record.StableQueueEntryIDs, entryID) {
			return true
		}
	}
	return false
}

func ApplyPromoteQueued(
	threadID string,
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnPromoteQueuedAsSteerParams,
	response *appwire.TurnPromoteQueuedAsSteerResponse,
	consumed *[]string,
) error {
	index := mutationstore.QueueEntryIndex(snapshot.InputQueue, record.StableQueueEntryIDs[0])
	if index < 0 {
		// A turn or another request took the message first. It is not said
		// twice, and no other message is steered in its place.
		record.StableTurnID = ""
		*response = appwire.TurnPromoteQueuedAsSteerResponse{Receipt: mutationstore.Receipt(threadID, *record, appwire.MutationDispositionApplied, appwire.MutationProjectionRemoved)}
		return mutationstore.SettleWithoutTurn(record, "terminal", response)
	}
	// Promoting is the user picking one to run now. A promote that found its
	// message gone releases no hold.
	snapshot.QueueHeld = false
	// Promoting is a user-initiated run, so the parked steer is released too
	// (issue #174).
	snapshot.SteeringHeld = false
	entry := snapshot.InputQueue[index]
	carrySelectedCommandPreparations(snapshot, record, []mutationstore.QueueEntry{entry})
	carryAskCaptures(snapshot, record, []mutationstore.QueueEntry{entry}, false)
	snapshot.InputQueue = append(snapshot.InputQueue[:index], snapshot.InputQueue[index+1:]...)
	snapshot.QueueRevision++
	mutationstore.RemoveQueueSource(snapshot, entry, "transformed")
	*response = appwire.TurnPromoteQueuedAsSteerResponse{Receipt: mutationstore.Receipt(threadID, *record, appwire.MutationDispositionApplied, mutationstore.AcceptedProjection(record.Method))}
	if entry.ClientMutationID != "" {
		response.Receipt.ConsumedClientMutationIDs = []string{entry.ClientMutationID}
		if consumed != nil {
			*consumed = []string{entry.ClientMutationID}
		}
	}
	result, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return marshalErr
	}
	record.Files = slices.Clone(entry.Files)
	addPendingSteeringAs(snapshot, record, entry.Input, entry.Actor)
	mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
	return nil
}

func PrepareCancelQueued(
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnCancelQueuedParams,
) error {
	// The entry id names the message the person chose, and the index only where
	// it stood when they chose it.
	entryID := params.ExpectedEntryID
	if entryID == "" {
		if params.Index < 0 || params.Index >= len(snapshot.InputQueue) {
			mutationstore.Reject(record, appwire.Conflict(fmt.Sprintf("cancel: queue index %d out of range (depth %d)", params.Index, len(snapshot.InputQueue))))
			return nil
		}
		entryID = snapshot.InputQueue[params.Index].ID
	} else if mutationstore.QueueEntryIndex(snapshot.InputQueue, entryID) < 0 {
		mutationstore.Reject(record, appwire.Conflict(queueDepartureReason(snapshot, entryID)))
		return nil
	}
	if mutationstore.QueueEntryReserved(snapshot, entryID) {
		mutationstore.Reject(record, appwire.Conflict("queue entry is reserved by another mutation"))
		return nil
	}
	record.StableQueueEntryIDs = []string{entryID}
	record.ExecutionState = "accepted"
	return nil
}

// queueDepartureReason says what became of a message the queue no longer holds.
func queueDepartureReason(snapshot *mutationstore.Snapshot, entryID string) string {
	for _, record := range snapshot.Journal {
		if record.Method != mutationstore.MethodQueue || !slices.Contains(record.StableQueueEntryIDs, entryID) {
			continue
		}
		switch record.ExecutionState {
		case "canceled":
			return "the message was already removed from the queue"
		case "transformed":
			return "the message was already sent as a steer"
		default:
			return "the message has already started"
		}
	}
	return "the queue holds no such message"
}

// takeQueueEntries splits queue into the entries ids names and
// the rest, both in queue order. An id no entry has is not reported.
func takeQueueEntries(queue []mutationstore.QueueEntry, ids []string) (selected, remaining []mutationstore.QueueEntry) {
	remaining = make([]mutationstore.QueueEntry, 0, len(queue))
	for _, entry := range queue {
		if slices.Contains(ids, entry.ID) {
			selected = append(selected, entry)
		} else {
			remaining = append(remaining, entry)
		}
	}
	return selected, remaining
}

// A transformation changes input ownership, not the external effects already
// attempted by its sources. Uncertainty dominates completed evidence for the
// same name, regardless of queue order: dedup must never conceal an unknown run.
func carrySelectedCommandPreparations(snapshot *mutationstore.Snapshot, record *mutationstore.Record, entries []mutationstore.QueueEntry) {
	for _, entry := range entries {
		for _, prepared := range snapshot.Journal[entry.ClientMutationID].CommandPreparations {
			index := slices.IndexFunc(record.CommandPreparations, func(row mutationstore.CommandPreparation) bool { return row.Name == prepared.Name })
			if index < 0 {
				record.CommandPreparations = append(record.CommandPreparations, prepared)
			} else if prepared.State != "completed" {
				record.CommandPreparations[index] = prepared
			}
		}
	}
}

// carryAskCaptures keeps unfenced dominance, including fresh text added by a
// drain. That text is a new unfenced user input, not a captured source entry.
func carryAskCaptures(snapshot *mutationstore.Snapshot, record *mutationstore.Record, entries []mutationstore.QueueEntry, extraInput bool) {
	record.Preconditions.AskCaptures = nil
	if extraInput || len(entries) == 0 {
		return
	}
	var captures []mutationstore.AskCapture
	for _, entry := range entries {
		source := snapshot.Journal[entry.ClientMutationID].Preconditions.AskCaptures
		if len(source) == 0 {
			return
		}
		captures = append(captures, mutationstore.CloneAskCaptures(source)...)
	}
	record.Preconditions.AskCaptures = captures
}
