package agent

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// This file holds the input-mutation semantics shared by a native Session
// and a HeadlessClientMutationStore (an ACP worker). Both own one
// mutationstore.Store snapshot, so the queue, steering, hold and replay
// transitions live here once.

func prepareQueueInput(
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnQueueParams,
	maxTurns int,
) error {
	if len(params.Input) == 0 {
		mutationstore.Reject(record, appwire.InvalidParams("input is required"))
		return nil
	}
	if maxTurns > 0 && snapshot.AcceptedTurns+reservedClientMutationTurns(snapshot) >= uint64(maxTurns) {
		mutationstore.Reject(record, appwire.Conflict((&budgetExhaustionError{
			Budget: exhaustedBudgetTurns, Limit: maxTurns, Resumable: true,
		}).Error()))
		return nil
	}
	snapshot.NextQueueEntrySequence++
	entryID := fmt.Sprintf("queue_%d", snapshot.NextQueueEntrySequence)
	record.StableQueueEntryIDs = []string{entryID}
	// The turn id is the message's place among everything accepted.
	reserveClientMutationTurnID(snapshot, record)
	record.ExecutionState = "accepted"
	snapshot.BudgetReservations[params.ClientMutationID] = mutationstore.BudgetReservation{Slots: 1}
	return nil
}

func applyQueueInput(
	threadID string,
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnQueueParams,
	response *appwire.TurnQueueResponse,
) error {
	*response = appwire.TurnQueueResponse{Receipt: mutationstore.Receipt(threadID, *record, appwire.MutationDispositionApplied, mutationstore.AcceptedProjection(record.Method))}
	result, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return marshalErr
	}
	// Queueing another message is re-engaging: release the wait.
	snapshot.QueueHeld = false
	// Re-engaging releases the parked steer too (issue #174).
	snapshot.SteeringHeld = false
	snapshot.InputQueue = append(snapshot.InputQueue, mutationstore.QueueEntry{
		Actor:            record.Actor,
		ID:               record.StableQueueEntryIDs[0],
		ClientMutationID: record.ClientMutationID,
		Input:            mutationstore.CloneInput(params.Input),
		Files:            cloneAttachedFiles(record.Files),
	})
	snapshot.QueueRevision++
	mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
	return nil
}

func prepareSteerInput(
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnSteerParams,
) error {
	if len(params.Input) == 0 {
		mutationstore.Reject(record, appwire.InvalidParams("input is required"))
		return nil
	}
	// Steering is the user speaking again, so it re-engages a turn a Stop
	// parked: both holds release (lifecycle ruling 2026-11-09, issue #191).
	// Clearing SteeringHeld is what lets the carrier run the steer at all;
	// clearing QueueHeld is what unparks the messages the Stop left behind.
	// A second steer while held therefore releases the first too: new user
	// activity re-engages the parked rail rather than inheriting its hold.
	snapshot.QueueHeld = false
	snapshot.SteeringHeld = false
	reserveClientMutationTurnID(snapshot, record)
	record.ExecutionState = "accepted"
	return nil
}

func applySteerInput(
	threadID string,
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnSteerParams,
	response *appwire.TurnSteerResponse,
) error {
	*response = appwire.TurnSteerResponse{Receipt: mutationstore.Receipt(threadID, *record, appwire.MutationDispositionApplied, mutationstore.AcceptedProjection(record.Method))}
	result, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return marshalErr
	}
	addPendingSteering(snapshot, record, params.Input)
	mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
	return nil
}

func prepareDrainAsSteerInput(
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
	reserveClientMutationTurnID(snapshot, record)
	record.StableQueueEntryIDs = clientMutationQueueIDs(waiting)
	record.ExecutionState = "accepted"
	return nil
}

// nameConversationInputs records which messages the words of an accepted
// mutation come from: its own, and those of the queued messages it reserves.
func nameConversationInputs(snapshot *mutationstore.Snapshot, record *mutationstore.Record, hasInput bool) {
	var reserved []mutationstore.QueueEntry
	if record.Method == mutationstore.MethodDrain || record.Method == mutationstore.MethodPromote {
		reserved, _ = takeClientMutationQueueEntries(snapshot.InputQueue, record.StableQueueEntryIDs)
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
		return clientMutationStartSequence(snapshot.Journal[id].StableTurnID)
	}
	var starts []string
	ahead := slices.DeleteFunc(slices.Clone(snapshot.SteeringOrder), func(id string) bool {
		return snapshot.PendingExecutions[id].ExecutionState != "accepted" || !isSentSteering(snapshot.PendingExecutions[id].Method)
	})
	ahead = append(ahead, clientMutationQueueClientMutationIDs(queued)...)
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
		runsNext := i == 0 && activeSlotFree(snapshot) && !slices.ContainsFunc(ahead, func(other string) bool {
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

func applyDrainAsSteerInput(
	threadID string,
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnDrainAsSteerParams,
	response *appwire.TurnDrainAsSteerResponse,
	consumed *[]string,
) error {
	entries, remaining := takeClientMutationQueueEntries(snapshot.InputQueue, record.StableQueueEntryIDs)
	if len(entries) != len(record.StableQueueEntryIDs) {
		// A drain cut off between its reservation and this effect: the messages
		// that ran in the meantime are not said twice.
		record.StableQueueEntryIDs = clientMutationQueueIDs(entries)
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
	consumedIDs := clientMutationQueueClientMutationIDs(entries)
	if consumed != nil {
		*consumed = consumedIDs
	}
	steeringInput, combinedFiles := combineClientMutationInputsWithFiles(entries, params.Input, record.Files)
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
	addPendingSteering(snapshot, record, steeringInput)
	mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
	return nil
}

func preparePromoteQueuedInput(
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
	reserveClientMutationTurnID(snapshot, record)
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

func applyPromoteQueuedInput(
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
	record.Files = cloneAttachedFiles(entry.Files)
	addPendingSteeringAs(snapshot, record, entry.Input, entry.Actor)
	mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
	return nil
}

func prepareCancelQueuedInput(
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
			nameConversationInputs(snapshot, record, spec.input != nil && len(*spec.input) > 0)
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
		return prepareQueueInput(snapshot, record, &params, 0)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return applyQueueInput(s.store.SessionID(), snapshot, record, &params, &response)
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
		return prepareSteerInput(snapshot, record, &params)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return applySteerInput(s.store.SessionID(), snapshot, record, &params, &response)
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
		return prepareDrainAsSteerInput(snapshot, record, &params)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return applyDrainAsSteerInput(s.store.SessionID(), snapshot, record, &params, &response, nil)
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
		return preparePromoteQueuedInput(snapshot, record, &params)
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return applyPromoteQueuedInput(s.store.SessionID(), snapshot, record, &params, &response, nil)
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
		return prepareCancelQueuedInput(snapshot, record, &params)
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
