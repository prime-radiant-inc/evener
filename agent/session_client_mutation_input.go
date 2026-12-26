package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// This file holds the input-mutation semantics shared by a native Session
// and a HeadlessClientMutationStore (an ACP worker). Both own one
// clientMutationStore snapshot, so the queue, steering, hold and replay
// transitions live here once.

func prepareQueueInput(
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
	params *appwire.TurnQueueParams,
	maxTurns int,
) error {
	if len(params.Input) == 0 {
		rejectClientMutation(record, appwire.InvalidParams("input is required"))
		return nil
	}
	if maxTurns > 0 && snapshot.AcceptedTurns+reservedClientMutationTurns(snapshot) >= uint64(maxTurns) {
		rejectClientMutation(record, appwire.Conflict((&budgetExhaustionError{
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
	snapshot.BudgetReservations[params.ClientMutationID] = clientMutationBudgetReservation{Slots: 1}
	return nil
}

func applyQueueInput(
	threadID string,
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
	params *appwire.TurnQueueParams,
	response *appwire.TurnQueueResponse,
) error {
	*response = appwire.TurnQueueResponse{Receipt: mutationReceipt(threadID, *record, appwire.MutationDispositionApplied, acceptedClientMutationProjection(record.Method))}
	result, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return marshalErr
	}
	// Queueing another message is re-engaging: release the wait.
	snapshot.QueueHeld = false
	// Re-engaging releases the parked steer too (issue #174).
	snapshot.SteeringHeld = false
	snapshot.InputQueue = append(snapshot.InputQueue, clientMutationQueueEntry{
		Actor:            record.Actor,
		ID:               record.StableQueueEntryIDs[0],
		ClientMutationID: record.ClientMutationID,
		Input:            cloneClientMutationInput(params.Input),
		Files:            cloneAttachedFiles(record.Files),
	})
	snapshot.QueueRevision++
	applyClientMutationRecord(record, result, acceptedClientMutationProjection(record.Method))
	return nil
}

func prepareSteerInput(
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
	params *appwire.TurnSteerParams,
) error {
	if len(params.Input) == 0 {
		rejectClientMutation(record, appwire.InvalidParams("input is required"))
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
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
	params *appwire.TurnSteerParams,
	response *appwire.TurnSteerResponse,
) error {
	*response = appwire.TurnSteerResponse{Receipt: mutationReceipt(threadID, *record, appwire.MutationDispositionApplied, acceptedClientMutationProjection(record.Method))}
	result, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return marshalErr
	}
	addPendingSteering(snapshot, record, params.Input)
	applyClientMutationRecord(record, result, acceptedClientMutationProjection(record.Method))
	return nil
}

func prepareDrainAsSteerInput(
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
	params *appwire.TurnDrainAsSteerParams,
) error {
	if snapshot.QueueRevision != params.ExpectedQueueRevision {
		rejectClientMutation(record, appwire.Conflict("queue revision changed"))
		return nil
	}
	waiting := slices.DeleteFunc(slices.Clone(snapshot.InputQueue), func(entry clientMutationQueueEntry) bool {
		return clientMutationQueueEntryReserved(snapshot, entry.ID)
	})
	if len(waiting) == 0 && len(params.Input) == 0 {
		if len(snapshot.InputQueue) != 0 {
			rejectClientMutation(record, appwire.Conflict("queue contains an entry reserved by another mutation"))
			return nil
		}
		rejectClientMutation(record, appwire.Conflict("queue is empty"))
		return nil
	}
	reserveClientMutationTurnID(snapshot, record)
	record.StableQueueEntryIDs = clientMutationQueueIDs(waiting)
	record.ExecutionState = "accepted"
	return nil
}

// ReadPersistedUnstartedInput reports the accepted messages a stopped session
// has not finished when none of its turns had begun running before the process
// died. When an execution was already incorporated into a running turn, runs is
// false so an unattended crash restart without resume_killed_sessions_on_boot
// never re-executes a mid-flight turn.
func ReadPersistedUnstartedInput(ctx context.Context, stateDir, sessionID string) (ids []string, runs bool, err error) {
	snapshot, _, err := readSettledClientMutationSnapshot(ctx, stateDir, sessionID)
	if err != nil {
		return nil, false, err
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.ExecutionState == "incorporated" {
			return nil, false, nil
		}
	}
	unfinished := make(map[string]bool, len(snapshot.PendingExecutions)+len(snapshot.InputQueue))
	for id := range snapshot.PendingExecutions {
		unfinished[id] = true
	}
	for _, entry := range snapshot.InputQueue {
		unfinished[entry.ClientMutationID] = true
	}
	return slices.Sorted(maps.Keys(unfinished)), unfinishedInputRuns(&snapshot), nil
}

// nameConversationInputs records which messages the words of an accepted
// mutation come from: its own, and those of the queued messages it reserves.
func nameConversationInputs(snapshot *clientMutationSnapshot, record *clientMutationRecord, hasInput bool) {
	var reserved []clientMutationQueueEntry
	if record.Method == clientMutationMethodDrain || record.Method == clientMutationMethodPromote {
		reserved, _ = takeClientMutationQueueEntries(snapshot.InputQueue, record.StableQueueEntryIDs)
	}
	nameConversationInputsOf(snapshot, record, reserved, hasInput)
}

func nameConversationInputsOf(snapshot *clientMutationSnapshot, record *clientMutationRecord, sources []clientMutationQueueEntry, hasInput bool) {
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
func takeWaitingStarts(snapshot *clientMutationSnapshot, queued []clientMutationQueueEntry) []clientMutationQueueEntry {
	place := func(id string) (uint64, bool) {
		return clientMutationStartSequence(snapshot.Journal[id].StableTurnID)
	}
	var starts []string
	ahead := slices.DeleteFunc(slices.Clone(snapshot.SteeringOrder), func(id string) bool {
		return snapshot.PendingExecutions[id].ExecutionState != "accepted" || !isSentSteering(snapshot.PendingExecutions[id].Method)
	})
	ahead = append(ahead, clientMutationQueueClientMutationIDs(queued)...)
	for id, pending := range snapshot.PendingExecutions {
		if _, ordered := place(id); ordered && pending.Method == clientMutationMethodStart && pending.ExecutionState == "accepted" {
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
		index := slices.IndexFunc(messages, func(entry clientMutationQueueEntry) bool {
			sequence, ordered := place(entry.ClientMutationID)
			return !ordered || sequence > start
		})
		if index < 0 {
			index = len(messages)
		}
		messages = slices.Insert(messages, index, clientMutationQueueEntry{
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

// settleWithoutTurn ends a mutation that leaves nothing for a turn to run.
func settleWithoutTurn(record *clientMutationRecord, executionState string, response any) error {
	result, err := json.Marshal(response)
	if err != nil {
		return err
	}
	record.OperationState = clientMutationOperationTerminal
	record.ExecutionState = executionState
	record.ProjectionState = appwire.MutationProjectionRemoved
	record.Payload = nil
	record.Result = result
	return nil
}

func applyDrainAsSteerInput(
	threadID string,
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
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
		*response = appwire.TurnDrainAsSteerResponse{Receipt: mutationReceipt(threadID, *record, appwire.MutationDispositionApplied, appwire.MutationProjectionRemoved)}
		return settleWithoutTurn(record, "terminal", response)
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
		removeQueuedMutationSource(snapshot, entry, "transformed")
	}
	consumedIDs := clientMutationQueueClientMutationIDs(entries)
	if consumed != nil {
		*consumed = consumedIDs
	}
	steeringInput, combinedFiles := combineClientMutationInputsWithFiles(entries, params.Input, record.Files)
	snapshot.InputQueue = remaining
	snapshot.QueueRevision++
	*response = appwire.TurnDrainAsSteerResponse{Receipt: mutationReceipt(threadID, *record, appwire.MutationDispositionApplied, acceptedClientMutationProjection(record.Method))}
	// Durable, so a replay reports it too: replayClientMutationResult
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
	applyClientMutationRecord(record, result, acceptedClientMutationProjection(record.Method))
	return nil
}

func preparePromoteQueuedInput(
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
	params *appwire.TurnPromoteQueuedAsSteerParams,
) error {
	// The entry id names the message the person chose, and the index only where
	// it stood when they chose it.
	entryID := params.ExpectedEntryID
	if entryID == "" {
		if params.Index < 0 || params.Index >= len(snapshot.InputQueue) {
			rejectClientMutation(record, appwire.Conflict(fmt.Sprintf("promote: queue index %d out of range (depth %d)", params.Index, len(snapshot.InputQueue))))
			return nil
		}
		entryID = snapshot.InputQueue[params.Index].ID
	} else if clientMutationQueueEntryIndex(snapshot.InputQueue, entryID) < 0 && !queuedMessageKnown(snapshot, entryID) {
		rejectClientMutation(record, appwire.Conflict("promote: the queue holds no such entry"))
		return nil
	}
	if clientMutationQueueEntryReserved(snapshot, entryID) {
		rejectClientMutation(record, appwire.Conflict("queue entry is reserved by another mutation"))
		return nil
	}
	reserveClientMutationTurnID(snapshot, record)
	record.StableQueueEntryIDs = []string{entryID}
	record.ExecutionState = "accepted"
	return nil
}

// queuedMessageKnown reports whether entryID names a message this session
// accepted into its queue, wherever that message is now.
func queuedMessageKnown(snapshot *clientMutationSnapshot, entryID string) bool {
	for _, record := range snapshot.Journal {
		if record.Method == clientMutationMethodQueue && slices.Contains(record.StableQueueEntryIDs, entryID) {
			return true
		}
	}
	return false
}

func applyPromoteQueuedInput(
	threadID string,
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
	params *appwire.TurnPromoteQueuedAsSteerParams,
	response *appwire.TurnPromoteQueuedAsSteerResponse,
	consumed *[]string,
) error {
	index := clientMutationQueueEntryIndex(snapshot.InputQueue, record.StableQueueEntryIDs[0])
	if index < 0 {
		// A turn or another request took the message first. It is not said
		// twice, and no other message is steered in its place.
		record.StableTurnID = ""
		*response = appwire.TurnPromoteQueuedAsSteerResponse{Receipt: mutationReceipt(threadID, *record, appwire.MutationDispositionApplied, appwire.MutationProjectionRemoved)}
		return settleWithoutTurn(record, "terminal", response)
	}
	// Promoting is the user picking one to run now. A promote that found its
	// message gone releases no hold.
	snapshot.QueueHeld = false
	// Promoting is a user-initiated run, so the parked steer is released too
	// (issue #174).
	snapshot.SteeringHeld = false
	entry := snapshot.InputQueue[index]
	carrySelectedCommandPreparations(snapshot, record, []clientMutationQueueEntry{entry})
	carryAskCaptures(snapshot, record, []clientMutationQueueEntry{entry}, false)
	snapshot.InputQueue = append(snapshot.InputQueue[:index], snapshot.InputQueue[index+1:]...)
	snapshot.QueueRevision++
	removeQueuedMutationSource(snapshot, entry, "transformed")
	*response = appwire.TurnPromoteQueuedAsSteerResponse{Receipt: mutationReceipt(threadID, *record, appwire.MutationDispositionApplied, acceptedClientMutationProjection(record.Method))}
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
	applyClientMutationRecord(record, result, acceptedClientMutationProjection(record.Method))
	return nil
}

func prepareCancelQueuedInput(
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
	params *appwire.TurnCancelQueuedParams,
) error {
	// The entry id names the message the person chose, and the index only where
	// it stood when they chose it.
	entryID := params.ExpectedEntryID
	if entryID == "" {
		if params.Index < 0 || params.Index >= len(snapshot.InputQueue) {
			rejectClientMutation(record, appwire.Conflict(fmt.Sprintf("cancel: queue index %d out of range (depth %d)", params.Index, len(snapshot.InputQueue))))
			return nil
		}
		entryID = snapshot.InputQueue[params.Index].ID
	} else if clientMutationQueueEntryIndex(snapshot.InputQueue, entryID) < 0 {
		rejectClientMutation(record, appwire.Conflict(queueDepartureReason(snapshot, entryID)))
		return nil
	}
	if clientMutationQueueEntryReserved(snapshot, entryID) {
		rejectClientMutation(record, appwire.Conflict("queue entry is reserved by another mutation"))
		return nil
	}
	record.StableQueueEntryIDs = []string{entryID}
	record.ExecutionState = "accepted"
	return nil
}

// queueDepartureReason says what became of a message the queue no longer holds.
func queueDepartureReason(snapshot *clientMutationSnapshot, entryID string) string {
	for _, record := range snapshot.Journal {
		if record.Method != clientMutationMethodQueue || !slices.Contains(record.StableQueueEntryIDs, entryID) {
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

func applyCancelQueuedInput(
	threadID string,
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
	response *appwire.TurnCancelQueuedResponse,
	consumed *[]string,
) error {
	index := clientMutationQueueEntryIndex(snapshot.InputQueue, record.StableQueueEntryIDs[0])
	if index < 0 {
		rejectClientMutation(record, appwire.Conflict("reserved queue entry is no longer available"))
		return nil
	}
	entry := snapshot.InputQueue[index]
	queued := queuedInputFromClientMutation(entry)
	*response = appwire.TurnCancelQueuedResponse{
		RemovedText:   queued.Text,
		RemovedImages: len(queued.Images),
		Receipt:       mutationReceipt(threadID, *record, appwire.MutationDispositionApplied, acceptedClientMutationProjection(record.Method)),
	}
	if entry.ClientMutationID != "" {
		response.Receipt.ConsumedClientMutationIDs = []string{entry.ClientMutationID}
		if consumed != nil {
			*consumed = []string{entry.ClientMutationID}
		}
	}
	snapshot.InputQueue = append(snapshot.InputQueue[:index], snapshot.InputQueue[index+1:]...)
	snapshot.QueueRevision++
	removeQueuedMutationSource(snapshot, entry, "canceled")
	return settleWithoutTurn(record, "canceled", response)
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
	preconditions        clientMutationPreconditions
	allowDuringInterrupt bool
	requireIdle          bool
	// idleBlocked is the caller's live sample of a non-snapshot idle blocker
	// (an ACP harness permission request, for instance).
	idleBlocked bool
}

func (s *HeadlessClientMutationStore) acceptInput(
	spec headlessInputSpec,
	prepare clientMutationPrepare,
	effect clientMutationEffect,
) (clientMutationLookup, error) {
	if spec.input != nil {
		input, err := appwire.NormalizeVoicePresentationInput(*spec.input, spec.method, spec.actor.Kind, s.store.sessionID)
		if err != nil {
			return clientMutationLookup{}, appwire.InvalidParams(err.Error())
		}
		*spec.input = input.Items
	}
	request, err := newClientMutationRequest(spec.method, spec.id, spec.payload)
	if err != nil {
		return clientMutationLookup{}, err
	}
	if spec.actor.Kind != "" {
		if err := validateSessionActor(spec.actor); err != nil {
			return clientMutationLookup{}, err
		}
		request.Actor = spec.actor
	}
	request.Preconditions = spec.preconditions
	lookup, err := s.store.executeAtomic(request, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		if snapshot.InterruptFence != nil && !spec.allowDuringInterrupt {
			if spec.requireIdle {
				return appwire.TargetBusy("turn interrupt is pending").NotAccepted(spec.id)
			}
			rejectClientMutation(record, appwire.Conflict("turn interrupt is pending"))
			return nil
		}
		if spec.requireIdle && spec.idleBlocked {
			return appwire.TargetBusy("target session is busy").NotAccepted(spec.id)
		}
		if err := prepare(snapshot, record); err != nil {
			return err
		}
		if record.OperationState != clientMutationOperationRejected {
			nameConversationInputs(snapshot, record, spec.input != nil && len(*spec.input) > 0)
		}
		return nil
	}, effect)
	if err != nil {
		return clientMutationLookup{}, err
	}
	if lookup.Record.OperationState == clientMutationOperationRejected {
		return clientMutationLookup{}, clientMutationRejectionError(lookup.Record)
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
		method:        clientMutationMethodQueue,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: clientMutationPreconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return prepareQueueInput(snapshot, record, &params, 0)
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applyQueueInput(s.store.sessionID, snapshot, record, &params, &response)
	})
	if err != nil {
		return appwire.TurnQueueResponse{}, err
	}
	if lookup.Disposition == clientMutationDispositionReplayed {
		var replayed appwire.TurnQueueResponse
		if err := replayClientMutation(lookup.Record, &replayed, &replayed.Receipt); err != nil {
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
	return s.store.mutate(func(snapshot *clientMutationSnapshot) error {
		if len(replaceKinds) > 0 {
			replace := make(map[string]bool, len(replaceKinds))
			for _, replaceKind := range replaceKinds {
				replace[replaceKind] = true
			}
			snapshot.DaemonSteering = slices.DeleteFunc(snapshot.DaemonSteering, func(entry headlessDaemonSteering) bool {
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
		snapshot.DaemonSteering = append(snapshot.DaemonSteering, headlessDaemonSteering{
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
		method:        clientMutationMethodSteer,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: clientMutationPreconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return prepareSteerInput(snapshot, record, &params)
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applySteerInput(s.store.sessionID, snapshot, record, &params, &response)
	})
	if err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	if lookup.Disposition == clientMutationDispositionReplayed {
		var replayed appwire.TurnSteerResponse
		if err := replayClientMutation(lookup.Record, &replayed, &replayed.Receipt); err != nil {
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
		method:        clientMutationMethodDrain,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: clientMutationPreconditions{ExpectedQueueRevision: &params.ExpectedQueueRevision},
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return prepareDrainAsSteerInput(snapshot, record, &params)
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applyDrainAsSteerInput(s.store.sessionID, snapshot, record, &params, &response, nil)
	})
	if err != nil {
		return appwire.TurnDrainAsSteerResponse{}, err
	}
	if lookup.Disposition == clientMutationDispositionReplayed {
		var replayed appwire.TurnDrainAsSteerResponse
		if err := replayClientMutation(lookup.Record, &replayed, &replayed.Receipt); err != nil {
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
		method:        clientMutationMethodPromote,
		id:            params.ClientMutationID,
		payload:       &params,
		preconditions: clientMutationPreconditions{ExpectedEntryID: params.ExpectedEntryID},
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return preparePromoteQueuedInput(snapshot, record, &params)
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applyPromoteQueuedInput(s.store.sessionID, snapshot, record, &params, &response, nil)
	})
	if err != nil {
		return appwire.TurnPromoteQueuedAsSteerResponse{}, err
	}
	if lookup.Disposition == clientMutationDispositionReplayed {
		var replayed appwire.TurnPromoteQueuedAsSteerResponse
		if err := replayClientMutation(lookup.Record, &replayed, &replayed.Receipt); err != nil {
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
		method:               clientMutationMethodCancel,
		id:                   params.ClientMutationID,
		payload:              &params,
		preconditions:        clientMutationPreconditions{ExpectedEntryID: params.ExpectedEntryID},
		allowDuringInterrupt: true,
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return prepareCancelQueuedInput(snapshot, record, &params)
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applyCancelQueuedInput(s.store.sessionID, snapshot, record, &response, nil)
	})
	if err != nil {
		return appwire.TurnCancelQueuedResponse{}, err
	}
	if lookup.Disposition == clientMutationDispositionReplayed {
		var replayed appwire.TurnCancelQueuedResponse
		if err := replayClientMutation(lookup.Record, &replayed, &replayed.Receipt); err != nil {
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
	snapshot := s.store.committed()
	state := &appwire.ConversationProvenanceState{
		Version:        1,
		Authoritative:  true,
		InstanceID:     s.store.sessionID,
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
		if pending.Method != clientMutationMethodSessionMessage && len(pending.Input) > 0 && len(snapshot.Journal[id].ConversationInputIDs) == 0 {
			state.Authoritative = false
		}
	}
	for _, record := range snapshot.Journal {
		if record.OperationState == clientMutationOperationRejected || record.OperationState == clientMutationOperationInFlight {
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
	snapshot := s.store.committed()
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
	snapshot := s.store.committed()
	receipts := make([]appwire.MutationReceipt, 0, len(ids))
	for _, id := range ids {
		record, ok := snapshot.Journal[id]
		if !ok {
			continue
		}
		switch record.OperationState {
		case clientMutationOperationApplied, clientMutationOperationTerminal:
			receipt := mutationReceipt(s.store.sessionID, record, appwire.MutationDispositionApplied, record.ProjectionState)
			if consumed := consumedMutationIDsFromResult(record.Result); len(consumed) > 0 {
				receipt.ConsumedClientMutationIDs = consumed
			}
			receipts = append(receipts, receipt)
		case clientMutationOperationInFlight:
			if record.Method == clientMutationMethodInterrupt {
				receipts = append(receipts, mutationReceipt(s.store.sessionID, record, appwire.MutationDispositionApplied, appwire.MutationProjectionReflected))
			}
		}
	}
	return receipts
}
