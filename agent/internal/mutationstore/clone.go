package mutationstore

import (
	"encoding/json"
	"maps"
	"slices"

	"primeradiant.com/evener/appwire"
)

// CloneSnapshot returns a copy that shares no mutable state with src. Published
// generations are immutable; mutation callbacks build their successor on one of
// these copies.
func CloneSnapshot(src Snapshot) Snapshot {
	dst := src
	if src.HumanNote != nil {
		note := *src.HumanNote
		dst.HumanNote = &note
	}
	dst.Journal = make(map[string]Record, len(src.Journal))
	for id, record := range src.Journal {
		dst.Journal[id] = CloneRecord(record)
	}
	dst.InputQueue = make([]QueueEntry, len(src.InputQueue))
	for i, entry := range src.InputQueue {
		dst.InputQueue[i] = entry
		dst.InputQueue[i].Input = CloneInput(entry.Input)
		dst.InputQueue[i].Files = slices.Clone(entry.Files)
	}
	dst.BudgetReservations = make(map[string]BudgetReservation, len(src.BudgetReservations))
	maps.Copy(dst.BudgetReservations, src.BudgetReservations)
	if src.InterruptFence != nil {
		fence := *src.InterruptFence
		dst.InterruptFence = &fence
	}
	dst.PendingExecutions = make(PendingExecutions, len(src.PendingExecutions))
	for id, pending := range src.PendingExecutions {
		pending.Input = CloneInput(pending.Input)
		pending.QueueEntryIDs = append([]string(nil), pending.QueueEntryIDs...)
		dst.PendingExecutions[id] = pending
	}
	dst.SteeringOrder = slices.Clone(src.SteeringOrder)
	dst.DaemonSteering = slices.Clone(src.DaemonSteering)
	dst.RecoveryOutcomes = slices.Clone(src.RecoveryOutcomes)
	return dst
}

// CloneRecord returns a copy that shares no mutable state with src.
func CloneRecord(src Record) Record {
	dst := src
	dst.AnswerToTurnIDs = slices.Clone(src.AnswerToTurnIDs)
	dst.Payload = append(json.RawMessage(nil), src.Payload...)
	dst.Preconditions = ClonePreconditions(src.Preconditions)
	dst.StableQueueEntryIDs = slices.Clone(src.StableQueueEntryIDs)
	dst.ConversationInputIDs = slices.Clone(src.ConversationInputIDs)
	dst.CommandPreparations = slices.Clone(src.CommandPreparations)
	dst.Files = slices.Clone(src.Files)
	dst.Result = append(json.RawMessage(nil), src.Result...)
	if src.Rejection != nil {
		rejection := *src.Rejection
		dst.Rejection = &rejection
	}
	if src.Failure != nil {
		failure := *src.Failure
		dst.Failure = &failure
	}
	return dst
}

// ClonePreconditions returns a copy that shares no mutable state with src.
func ClonePreconditions(src Preconditions) Preconditions {
	dst := src
	if src.ExpectedQueueRevision != nil {
		revision := *src.ExpectedQueueRevision
		dst.ExpectedQueueRevision = &revision
	}
	dst.ExpectedAskRevision = appwire.ClonePointer(src.ExpectedAskRevision)
	dst.AskCaptures = CloneAskCaptures(src.AskCaptures)
	return dst
}

// CloneInput returns a copy that shares no mutable state with src.
func CloneInput(src []appwire.InputItem) []appwire.InputItem {
	dst := make([]appwire.InputItem, len(src))
	for i, item := range src {
		dst[i] = item
		dst[i].VoicePresentation = appwire.CloneVoicePresentation(item.VoicePresentation)
		dst[i].Data = append([]byte(nil), item.Data...)
		dst[i].Mentions = slices.Clone(item.Mentions)
		if item.Metadata != nil {
			dst[i].Metadata = make(map[string]string, len(item.Metadata))
			maps.Copy(dst[i].Metadata, item.Metadata)
		}
	}
	return dst
}

// CloneAskCaptures returns captures whose call slices share no mutable state
// with src.
func CloneAskCaptures(src []AskCapture) []AskCapture {
	out := slices.Clone(src)
	for i := range out {
		out[i].Resolution.Calls = slices.Clone(out[i].Resolution.Calls)
	}
	return out
}
