package agent

import (
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// headlessInputSpec is what a headless input mutation needs from the wire
// layer. The ACP worker rejects non-text input before calling it, so there is
// no file staging or ask-fence capture here.
type headlessInputSpec struct {
	actor                schema.SessionActor
	method               string
	id                   string
	payload              any
	input                *[]appwire.InputItem
	preconditions        mutationstore.Preconditions
	allowDuringInterrupt bool
	requireIdle          bool
	// idleBlocked is the caller's live sample of a non-snapshot idle blocker
	// (an ACP harness permission request, for instance).
	idleBlocked bool
}

func (s *HeadlessClientMutationStore) acceptInput(
	spec headlessInputSpec,
	prepare mutationstore.Prepare,
	effect mutationstore.Effect,
) (mutationstore.Lookup, error) {
	if spec.input != nil {
		input, err := appwire.NormalizeVoicePresentationInput(*spec.input, spec.method, spec.actor.Kind, s.store.SessionID())
		if err != nil {
			return mutationstore.Lookup{}, appwire.InvalidParams(err.Error())
		}
		*spec.input = input.Items
	}
	request, err := mutationstore.NewRequest(spec.method, spec.id, spec.payload)
	if err != nil {
		return mutationstore.Lookup{}, err
	}
	if spec.actor.Kind != "" {
		if err := validateSessionActor(spec.actor, spec.method); err != nil {
			return mutationstore.Lookup{}, err
		}
		request.Actor = spec.actor
	}
	request.Preconditions = spec.preconditions
	lookup, err := s.store.ExecuteAtomic(request, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		if snapshot.InterruptFence != nil && !spec.allowDuringInterrupt {
			if spec.requireIdle {
				return appwire.TargetBusy("turn interrupt is pending").NotAccepted(spec.id)
			}
			mutationstore.Reject(record, appwire.Conflict("turn interrupt is pending"))
			return nil
		}
		if spec.requireIdle && spec.idleBlocked {
			return appwire.TargetBusy("target session is busy").NotAccepted(spec.id)
		}
		if err := prepare(snapshot, record); err != nil {
			return err
		}
		if record.OperationState != mutationstore.OperationRejected {
			admission.NameConversationInputs(snapshot, record, spec.input != nil && len(*spec.input) > 0)
		}
		return nil
	}, effect)
	if err != nil {
		return mutationstore.Lookup{}, err
	}
	if lookup.Record.OperationState == mutationstore.OperationRejected {
		return mutationstore.Lookup{}, mutationstore.RejectionError(lookup.Record)
	}
	return lookup, nil
}

func rejectAskFencePreconditions(revision *uint64, bootGeneration string) error {
	if revision != nil || bootGeneration != "" {
		return appwire.InvalidParams("this thread does not accept native answers")
	}
	return nil
}

// AcceptTurnQueue durably accepts or replays one queued input on a headless
// store.
func (s *HeadlessClientMutationStore) AcceptTurnQueue(params appwire.TurnQueueParams, actor schema.SessionActor) (appwire.TurnQueueResponse, error) {
	if err := rejectAskFencePreconditions(params.ExpectedAskRevision, params.ExpectedAskBootGeneration); err != nil {
		return appwire.TurnQueueResponse{}, err
	}
	var response appwire.TurnQueueResponse
	lookup, err := s.acceptInput(headlessInputSpec{
		actor:         actor,
		method:        mutationstore.MethodQueue,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: mutationstore.Preconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.PrepareQueue(snapshot, record, &params, nil)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.ApplyQueue(s.store.SessionID(), snapshot, record, &params, &response)
	})
	if err != nil {
		return appwire.TurnQueueResponse{}, err
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		var replayed appwire.TurnQueueResponse
		if err := mutationstore.Replay(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		return replayed, nil
	}
	return response, nil
}

// AcceptDaemonSteer queues daemon-authored steering (task reminders and the
// like) for the next turn boundary, or for its own carrier turn when idle.
// replaceKinds supersedes pending daemon entries of those kinds, so a newer
// task reminder replaces a stale one instead of replaying both at the boundary.
func (s *HeadlessClientMutationStore) AcceptDaemonSteer(text, kind string, replaceKinds ...string) error {
	if strings.TrimSpace(text) == "" {
		return appwire.InvalidParams("steering text is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if len(replaceKinds) > 0 {
			replace := make(map[string]bool, len(replaceKinds))
			for _, replaceKind := range replaceKinds {
				replace[replaceKind] = true
			}
			snapshot.DaemonSteering = slices.DeleteFunc(snapshot.DaemonSteering, func(entry mutationstore.DaemonSteering) bool {
				return replace[entry.Kind]
			})
		}
		var id, turnID string
		for {
			snapshot.NextTurnSequence++
			seq := snapshot.NextTurnSequence
			id = fmt.Sprintf("daemon-steer-%d", seq)
			if _, used := snapshot.Journal[id]; used {
				continue
			}
			turnID = appwire.ClientMutationTurnID(seq)
			break
		}
		snapshot.DaemonSteering = append(snapshot.DaemonSteering, mutationstore.DaemonSteering{
			ID:     id,
			TurnID: turnID,
			Text:   text,
			Kind:   kind,
		})
		return nil
	})
}

// AcceptTurnSteer durably accepts or replays one steering input on a headless
// store.
func (s *HeadlessClientMutationStore) AcceptTurnSteer(params appwire.TurnSteerParams, actor schema.SessionActor) (appwire.TurnSteerResponse, error) {
	if err := rejectAskFencePreconditions(params.ExpectedAskRevision, params.ExpectedAskBootGeneration); err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	var response appwire.TurnSteerResponse
	lookup, err := s.acceptInput(headlessInputSpec{
		actor:         actor,
		method:        mutationstore.MethodSteer,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: mutationstore.Preconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.PrepareSteer(snapshot, record, &params)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.ApplySteer(s.store.SessionID(), snapshot, record, &params, &response)
	})
	if err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		var replayed appwire.TurnSteerResponse
		if err := mutationstore.Replay(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		return replayed, nil
	}
	return response, nil
}

// AcceptTurnDrainAsSteer durably drains the queue as one steering message.
func (s *HeadlessClientMutationStore) AcceptTurnDrainAsSteer(params appwire.TurnDrainAsSteerParams, actor schema.SessionActor) (appwire.TurnDrainAsSteerResponse, error) {
	var response appwire.TurnDrainAsSteerResponse
	lookup, err := s.acceptInput(headlessInputSpec{
		actor:         actor,
		method:        mutationstore.MethodDrain,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: mutationstore.Preconditions{ExpectedQueueRevision: &params.ExpectedQueueRevision},
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.PrepareDrainAsSteer(snapshot, record, &params)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.ApplyDrainAsSteer(s.store.SessionID(), snapshot, record, &params, &response, nil, combineClientMutationInputsWithFiles)
	})
	if err != nil {
		return appwire.TurnDrainAsSteerResponse{}, err
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		var replayed appwire.TurnDrainAsSteerResponse
		if err := mutationstore.Replay(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		return replayed, nil
	}
	return response, nil
}

// AcceptTurnPromoteQueuedAsSteer durably promotes one queued entry to steering.
func (s *HeadlessClientMutationStore) AcceptTurnPromoteQueuedAsSteer(params appwire.TurnPromoteQueuedAsSteerParams, actor schema.SessionActor) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	var response appwire.TurnPromoteQueuedAsSteerResponse
	lookup, err := s.acceptInput(headlessInputSpec{
		actor:         actor,
		method:        mutationstore.MethodPromote,
		id:            params.ClientMutationID,
		payload:       &params,
		preconditions: mutationstore.Preconditions{ExpectedEntryID: params.ExpectedEntryID},
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.PreparePromoteQueued(snapshot, record, &params)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.ApplyPromoteQueued(s.store.SessionID(), snapshot, record, &params, &response, nil)
	})
	if err != nil {
		return appwire.TurnPromoteQueuedAsSteerResponse{}, err
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		var replayed appwire.TurnPromoteQueuedAsSteerResponse
		if err := mutationstore.Replay(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		return replayed, nil
	}
	return response, nil
}

// AcceptTurnCancelQueued durably removes one queued entry without consuming it.
func (s *HeadlessClientMutationStore) AcceptTurnCancelQueued(params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	var response appwire.TurnCancelQueuedResponse
	lookup, err := s.acceptInput(headlessInputSpec{
		method:               mutationstore.MethodCancel,
		id:                   params.ClientMutationID,
		payload:              &params,
		preconditions:        mutationstore.Preconditions{ExpectedEntryID: params.ExpectedEntryID},
		allowDuringInterrupt: true,
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return admission.PrepareCancelQueued(snapshot, record, &params)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return mutationstore.ApplyCancelQueued(s.store.SessionID(), snapshot, record, &response, nil)
	})
	if err != nil {
		return appwire.TurnCancelQueuedResponse{}, err
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		var replayed appwire.TurnCancelQueuedResponse
		if err := mutationstore.Replay(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		return replayed, nil
	}
	return response, nil
}

// ConversationProvenance derives the materialized input provenance for an
// owner with no native Session (an ACP root): admitted input IDs from journal
// records and retired IDs for queue entries canceled before history.
func (s *HeadlessClientMutationStore) ConversationProvenance() *appwire.ConversationProvenanceState {
	snapshot := s.store.Committed()
	state := &appwire.ConversationProvenanceState{
		Version:        1,
		Authoritative:  true,
		InstanceID:     s.store.SessionID(),
		Revision:       snapshot.ConversationRevision,
		AdmittedInputs: []string{},
		RetiredInputs:  []string{},
		Frontiers:      []appwire.ConversationFrontier{},
	}
	admitted := make(map[string]bool)
	retired := make(map[string]bool)
	for _, entry := range snapshot.InputQueue {
		if len(snapshot.Journal[entry.ClientMutationID].ConversationInputIDs) == 0 {
			state.Authoritative = false
		}
	}
	for id, pending := range snapshot.PendingExecutions {
		if pending.Method != mutationstore.MethodSessionMessage && len(pending.Input) > 0 && len(snapshot.Journal[id].ConversationInputIDs) == 0 {
			state.Authoritative = false
		}
	}
	for _, record := range snapshot.Journal {
		if record.OperationState == mutationstore.OperationRejected || record.OperationState == mutationstore.OperationInFlight {
			continue
		}
		for _, id := range record.ConversationInputIDs {
			admitted[id] = true
			if record.ExecutionState == "canceled" {
				retired[id] = true
			}
		}
	}
	for id := range admitted {
		state.AdmittedInputs = append(state.AdmittedInputs, id)
	}
	for id := range retired {
		state.RetiredInputs = append(state.RetiredInputs, id)
	}
	slices.Sort(state.AdmittedInputs)
	slices.Sort(state.RetiredInputs)
	return state
}

// QueueProjection returns the reconstructible queue and pending-input view
// drawn from the headless store's committed snapshot.
func (s *HeadlessClientMutationStore) QueueProjection() (appwire.QueueState, []appwire.PendingMutation) {
	queue, pending, _ := s.QueueProjectionSnapshot()
	return queue, pending
}

// QueueProjectionSnapshot returns the queue and pending-input view together
// with the mutation-store revision it was read at, from one committed snapshot.
func (s *HeadlessClientMutationStore) QueueProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	snapshot := s.store.Committed()
	queue, pending := clientMutationProjection(snapshot)
	return queue, pending, snapshot.ConversationRevision
}

// MutationStatus reports the durable state of the named mutations, omitting
// unknown IDs. A Stop whose fence is still pending answers with its target turn
// so a polling client sees the admission before cancellation settles.
func (s *HeadlessClientMutationStore) MutationStatus(ids []string) []appwire.MutationReceipt {
	if len(ids) == 0 {
		return []appwire.MutationReceipt{}
	}
	snapshot := s.store.Committed()
	receipts := make([]appwire.MutationReceipt, 0, len(ids))
	for _, id := range ids {
		record, ok := snapshot.Journal[id]
		if !ok {
			continue
		}
		switch record.OperationState {
		case mutationstore.OperationApplied, mutationstore.OperationTerminal:
			receipt := mutationstore.Receipt(s.store.SessionID(), record, appwire.MutationDispositionApplied, record.ProjectionState)
			if consumed := consumedMutationIDsFromResult(record.Result); len(consumed) > 0 {
				receipt.ConsumedClientMutationIDs = consumed
			}
			receipts = append(receipts, receipt)
		case mutationstore.OperationInFlight:
			if record.Method == mutationstore.MethodInterrupt {
				receipts = append(receipts, mutationstore.Receipt(s.store.SessionID(), record, appwire.MutationDispositionApplied, appwire.MutationProjectionReflected))
			}
		}
	}
	return receipts
}

// MutationActor returns the actor recorded with a client mutation, or the
// human actor when the journal holds none for it.
func (s *HeadlessClientMutationStore) MutationActor(clientMutationID string) schema.SessionActor {
	if clientMutationID != "" {
		if record, ok := s.store.Committed().Journal[clientMutationID]; ok && record.Actor.Kind != "" {
			return record.Actor
		}
	}
	return schema.SessionActor{Kind: "human"}
}
