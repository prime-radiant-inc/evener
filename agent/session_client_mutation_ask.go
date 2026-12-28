package agent

import (
	"slices"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func captureAskFence(question *appwire.PendingQuestion, state *appwire.PendingAskState, expected *uint64, generation string) (mutationstore.AskCapture, error) {
	if err := appwire.ValidateAskFence(expected, generation); err != nil {
		return mutationstore.AskCapture{}, err
	}
	if expected == nil {
		return mutationstore.AskCapture{}, nil
	}
	if question == nil || state == nil || state.BootGeneration != generation || state.Revision != *expected || (len(state.Calls) == 0 && state.CalllessCount == 0) {
		return mutationstore.AskCapture{}, appwire.WireError{Code: appwire.CodeConflict, Message: "pending question set changed", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorAskFenceMismatch}}
	}
	return mutationstore.AskCapture{BootGeneration: state.BootGeneration, Revision: state.Revision, Resolution: schema.AskResolution{Calls: slices.Clone(state.Calls), LegacyCount: state.CalllessCount}}, nil
}

func (s *Session) clientMutationAskResolution(id string) *schema.AskResolution {
	if id == "" || s.clientMutations == nil {
		return nil
	}
	var resolution *schema.AskResolution
	s.clientMutations.Read(func(snapshot *mutationstore.Snapshot) {
		resolution = snapshot.Journal[id].Preconditions.AskResolution()
	})
	return resolution
}

func askResolutionTurnIDs(resolution *schema.AskResolution, exclude string) []string {
	var ids []string
	for _, call := range resolution.Calls {
		if call.TurnID != exclude {
			ids = appendAnswerTurnIDs(ids, call.TurnID)
		}
	}
	return ids
}

func (s *Session) setClientMutationAskEvidence(turn *schema.Turn, id, exclude string) {
	turn.AskResolution = s.clientMutationAskResolution(id)
	if turn.AskResolution != nil {
		ids := askResolutionTurnIDs(turn.AskResolution, exclude)
		if awaitID := s.awaitingAnswerTurnIDValue(); awaitID != "" && awaitID != exclude {
			ids = appendAnswerTurnIDs(ids, awaitID)
		}
		turn.AnswerToTurnIDs = ids
	} else {
		turn.AnswerToTurnIDs = s.pendingAnswerTurnIDs()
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
