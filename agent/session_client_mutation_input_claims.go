package agent

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// HeadlessInputKind names the input a claimed prompt carries.
type HeadlessInputKind string

const (
	// HeadlessInputStart is a turn/start prompt.
	HeadlessInputStart HeadlessInputKind = "start"
	// HeadlessInputQueue is a queued message becoming its turn.
	HeadlessInputQueue HeadlessInputKind = "queue"
	// HeadlessInputSteering is a carrier turn whose only input is pending
	// user steering.
	HeadlessInputSteering HeadlessInputKind = "steering"
)

// HeadlessSteeringInput is one pending steering entry claimed for a prompt
// turn, either user-authored or daemon-authored.
type HeadlessSteeringInput struct {
	ClientMutationID     string
	StableTurnID         string
	Text                 string
	Actor                schema.SessionActor
	Source               string
	SteeringKind         string
	ConversationInputIDs []string
	// Provenance is the lineage another session's message arrived with.
	Provenance *provenance.Causal
}

// HeadlessInputClaim is the input one ACP prompt turn delivers. The headless
// driver writes the transcript rows, starts the prompt, then calls
// IncorporateClaim so the store knows the user row landed and the steering
// entries are consumed.
type HeadlessInputClaim struct {
	Kind             HeadlessInputKind
	ClientMutationID string
	// Actor is the author of the primary input (start or queued entry).
	Actor  schema.SessionActor
	TurnID string
	// Text is the prompt's primary text (start or queued input), or the
	// steering entries joined in order for a steering carrier.
	Text string
	// QueuedEntryIDs names the queue entry a queue claim consumed.
	QueuedEntryIDs []string
	// Steering carries the pending user steering entries delivered in this
	// same turn, in SteeringOrder.
	Steering []HeadlessSteeringInput
}

// HeadlessInterruptSample is the worker's live view of the turn a Stop would
// cancel. Every field is sampled before the store serializer runs.
type HeadlessInterruptSample struct {
	// Running reports whether the thread is processing (a prompt is running or
	// accepted work is about to run); an idle thread refuses Stop.
	Running bool
	// SessionProcessing distinguishes a running prompt from an idle session
	// that merely holds an accepted input.
	SessionProcessing bool
	// ExecutionRunning and ExecutionTurnID name the prompt actually in flight.
	ExecutionRunning bool
	ExecutionTurnID  string
	// CancelAndWait asks the worker to cancel the active prompt and wait for
	// it to settle. It runs outside the store serializer.
	CancelAndWait func()
	// RecordedSteering answers the terminal state a steering transcript entry
	// stands for when the worker already recorded it, or "" otherwise.
	RecordedSteering func(clientMutationID string) string
	// ClaimedQueuedRecorded marks claimed queue entries whose user turn is
	// already in the transcript.
	ClaimedQueuedRecorded map[string]bool
	// DurabilityProbe settles the transcript rows the Stop's finalization
	// retires pending executions against. It runs after the cancel, and a
	// refusal leaves the fence pending with the recovery payload intact,
	// the state an owner that died mid-Stop leaves. Callers without a
	// durability discipline leave it nil and finalize unprobed.
	DurabilityProbe func() error
}

// HeadlessUserInputTurn builds the transcript row for a start or queued input
// the headless engine claimed. The fields match what a native session records
// for client-authored input.
func HeadlessUserInputTurn(clientMutationID, stableTurnID, text string, actor schema.SessionActor) schema.Turn {
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	turn.ClientMutationID = clientMutationID
	turn.StableTurnID = stableTurnID
	setInputAuthor(&turn, actor)
	if clientMutationID != "" {
		turn.ConversationInputIDs = []string{"client:" + clientMutationID}
	}
	return turn
}

// HeadlessSteeringTurn builds the user-sourced steering row for a steer the
// headless engine delivers with a prompt turn.
func HeadlessSteeringTurn(steer HeadlessSteeringInput, owningTurnID string) schema.Turn {
	turn := schema.NewTurn(schema.TurnSteering, llm.User(steer.Text))
	turn.SteeringSource = steer.Source
	turn.SteeringKind = steer.SteeringKind
	turn.ClientMutationID = steer.ClientMutationID
	turn.StableTurnID = steer.StableTurnID
	turn.OwningTurnID = owningTurnID
	turn.Actor = turnActor(steer.Actor)
	if steer.Source == events.SteeringSourceUser {
		ids := slices.Clone(steer.ConversationInputIDs)
		if len(ids) == 0 && steer.ClientMutationID != "" {
			ids = []string{"client:" + steer.ClientMutationID}
		}
		turn.ConversationInputIDs = ids
		turn.Authorship = humanTranscriptAuthorship()
	}
	return turn
}

// applyStartInput is the shared effect of a turn/start acceptance.
func applyStartInput(
	threadID string,
	snapshot *mutationstore.Snapshot,
	record *mutationstore.Record,
	params *appwire.TurnStartParams,
	response *appwire.TurnStartResponse,
) error {
	*response = appwire.TurnStartResponse{
		Turn: appwire.Turn{
			ID:     record.StableTurnID,
			Status: appwire.TurnStatusInProgress,
		},
		Receipt: mutationstore.Receipt(threadID, *record, appwire.MutationDispositionApplied, mutationstore.AcceptedProjection(record.Method)),
	}
	result, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		return marshalErr
	}
	// Name the new turn only when the slot is free. The slot names the turn
	// that is RUNNING, and a running turn keeps its name: an accepted reply or
	// follow-up admitted beside it has not run yet, so repointing the slot at
	// it would aim a Stop at the wrong turn and clear the guard it was admitted
	// through. claimClientMutationStart names the pending turn when it is
	// claimed, and there it is authoritative.
	if snapshot.ActiveTurnID == "" {
		snapshot.ActiveTurnID = record.StableTurnID
	}
	snapshot.PendingExecutions[record.ClientMutationID] = appwire.PendingMutation{
		Actor:            wireSessionActor(record.Actor),
		ClientMutationID: record.ClientMutationID,
		Method:           record.Method,
		Input:            mutationstore.CloneInput(params.Input),
		ExecutionState:   "accepted",
		TurnID:           record.StableTurnID,
		ProjectionState:  mutationstore.AcceptedProjection(record.Method),
	}
	mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
	return nil
}

// headlessStartStatus maps a settled start record back to the turn status a
// replayed TurnStartResponse reports.
func headlessStartStatus(record mutationstore.Record) string {
	if record.OperationState != mutationstore.OperationTerminal {
		return appwire.TurnStatusInProgress
	}
	switch record.ExecutionState {
	case "terminal":
		return appwire.TurnStatusCompleted
	case "interrupted", "uncertain":
		return appwire.TurnStatusInterrupted
	case "failed":
		return appwire.TurnStatusFailed
	default:
		return appwire.TurnStatusInProgress
	}
}

// AcceptTurnStart durably accepts or replays one turn/start on a headless
// store. idleBlocked is the worker's extra live idle blocker (a pending
// harness permission request); the snapshot's own busy state is checked here.
func (s *HeadlessClientMutationStore) AcceptTurnStart(params appwire.TurnStartParams, actor schema.SessionActor, idleBlocked bool) (appwire.TurnStartResponse, error) {
	if err := rejectAskFencePreconditions(params.ExpectedAskRevision, params.ExpectedAskBootGeneration); err != nil {
		return appwire.TurnStartResponse{}, err
	}
	var response appwire.TurnStartResponse
	lookup, err := s.acceptInput(headlessInputSpec{
		actor:         actor,
		method:        mutationstore.MethodStart,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		requireIdle:   params.RequireIdle,
		idleBlocked:   idleBlocked,
		preconditions: mutationstore.Preconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		if len(params.Input) == 0 {
			mutationstore.Reject(record, appwire.InvalidParams("input is required"))
			return nil
		}
		if params.RequireIdle {
			if snapshot.ActiveTurnID != "" || len(snapshot.InputQueue) > 0 || hasPendingClientExecution(snapshot) {
				return appwire.TargetBusy("target session is busy").NotAccepted(record.ClientMutationID)
			}
		}
		// A question takes one reply, as in Session.AcceptClientMutationStartAs.
		// Everything else waits behind the turn that runs.
		if answersQuestion(params) && (snapshot.ActiveTurnID != "" || startWaitsToRun(snapshot)) {
			mutationstore.Reject(record, appwire.Conflict("turn is already active"))
			return nil
		}
		reserveClientMutationTurnID(snapshot, record)
		if !params.RequireIdle {
			// The user is speaking again, so the wait a Stop started is over.
			// A user-initiated run releases the parked steer too: the opening
			// turn drains the steering queue at its boundary.
			releaseHoldsBehindStart(snapshot)
		}
		record.ExecutionState = "accepted"
		snapshot.BudgetReservations[record.ClientMutationID] = mutationstore.BudgetReservation{
			TurnID: record.StableTurnID,
			Slots:  1,
		}
		return nil
	}, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		return applyStartInput(s.store.SessionID(), snapshot, record, &params, &response)
	})
	if err != nil {
		return appwire.TurnStartResponse{}, err
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		var replayed appwire.TurnStartResponse
		if err := mutationstore.Replay(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		replayed.Turn.Status = headlessStartStatus(lookup.Record)
		return replayed, nil
	}
	return response, nil
}

// headlessSteeringInputs collects pending user steering entries in
// SteeringOrder, the same order native drains them, then daemon steering.
// While askPending, other sessions' messages stay pending unless the batch holds
// the user's answer.
func headlessSteeringInputs(snapshot *mutationstore.Snapshot, askPending bool) []HeadlessSteeringInput {
	var out []HeadlessSteeringInput
	holdPeers := askPending && !slices.ContainsFunc(snapshot.SteeringOrder, func(id string) bool {
		origin := steeringOriginFromJournal(snapshot.Journal, id)
		return snapshot.PendingExecutions[id].ExecutionState == "accepted" && steeringAnswersAsk(origin.source(), origin, "")
	})
	for _, id := range snapshot.SteeringOrder {
		pending, ok := snapshot.PendingExecutions[id]
		if !ok || pending.ExecutionState != "accepted" {
			continue
		}
		if holdPeers && pending.Method == mutationstore.MethodSessionMessage {
			continue
		}
		queued := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: pending.Input})
		origin := steeringOriginFromJournal(snapshot.Journal, id)
		out = append(out, HeadlessSteeringInput{
			ClientMutationID:     id,
			StableTurnID:         pending.TurnID,
			Text:                 rebuiltSteeringText(origin, queued.Text),
			Actor:                pendingSteeringActor(pending),
			Source:               origin.source(),
			SteeringKind:         origin.steeringKind(),
			ConversationInputIDs: slices.Clone(snapshot.Journal[id].ConversationInputIDs),
			Provenance:           peerMessageProvenance(snapshot.Journal[id]),
		})
	}
	for _, entry := range snapshot.DaemonSteering {
		out = append(out, HeadlessSteeringInput{
			ClientMutationID: entry.ID,
			StableTurnID:     entry.TurnID,
			Text:             entry.Text,
			SteeringKind:     entry.Kind,
		})
	}
	return out
}

func joinHeadlessSteering(steering []HeadlessSteeringInput) string {
	parts := make([]string, 0, len(steering))
	for _, entry := range steering {
		if entry.Text != "" {
			parts = append(parts, entry.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// ClaimNextTurn claims the next runnable input turn, or reports ok=false when
// the thread is idle or every runnable input is parked.
//
// The order is native's: an accepted turn/start, a claimable queue head and the
// steers a person sent, in the order they were accepted. No claim is made while
// a Stop fence exists or a different turn owns the active slot. A claim takes
// all pending user steering along: a start or queue head the steers accepted
// after it, a steering carrier the whole batch. A claim's steering entries stay
// pending until IncorporateClaim records their transcript append.
//
// askPending is the worker's knowledge that a question to the user is waiting.
// A start or queue head answers it, so other sessions' messages ride along; a
// steering carrier leaves them pending.
func (s *HeadlessClientMutationStore) ClaimNextTurn(askPending bool) (HeadlessInputClaim, bool, error) {
	var claim HeadlessInputClaim
	found := false
	err := s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if snapshot.InterruptFence != nil || !activeSlotFree(snapshot) {
			return nil
		}
		// 1. Accepted turn/start. Selection mirrors native's oldest-first
		// claimable start ordering.
		startIDs := make([]string, 0, 1)
		for id, pending := range snapshot.PendingExecutions {
			if pending.Method != mutationstore.MethodStart || pending.ExecutionState != "accepted" || startParked(snapshot, pending) {
				continue
			}
			startIDs = append(startIDs, id)
		}
		slices.SortFunc(startIDs, func(a, b string) int {
			aID := snapshot.PendingExecutions[a].TurnID
			bID := snapshot.PendingExecutions[b].TurnID
			aSeq, aOK := clientMutationStartSequence(aID)
			bSeq, bOK := clientMutationStartSequence(bID)
			switch {
			case aOK && bOK:
				return cmp.Compare(aSeq, bSeq)
			case aOK:
				return -1
			case bOK:
				return 1
			default:
				return strings.Compare(aID, bID)
			}
		})
		// Steering reaches a headless session only between turns, so the store
		// holds all there is to know about it.
		queueFirst := queueHeadClaimable(snapshot, steeringSample{})
		if len(startIDs) > 0 && !queueFirst && !steeringWaitsAheadOfStart(snapshot, steeringSample{}, snapshot.PendingExecutions[startIDs[0]]) {
			id := startIDs[0]
			pending := snapshot.PendingExecutions[id]
			record := snapshot.Journal[id]
			record.ExecutionState = "claimed"
			projection := mutationstore.AcceptedProjection(record.Method)
			record.ProjectionState = projection
			pending.ExecutionState = "claimed"
			pending.ProjectionState = projection
			delete(snapshot.BudgetReservations, id)
			snapshot.AcceptedTurns++
			snapshot.Journal[id] = record
			snapshot.PendingExecutions[id] = pending
			snapshot.ActiveTurnID = pending.TurnID
			queued := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: pending.Input})
			claim = HeadlessInputClaim{
				Kind:             HeadlessInputStart,
				ClientMutationID: id,
				Actor:            schema.SessionActor(pending.Actor),
				TurnID:           pending.TurnID,
				Text:             queued.Text,
				QueuedEntryIDs:   slices.Clone(pending.QueueEntryIDs),
			}
			if !snapshot.SteeringHeld {
				claim.Steering = headlessSteeringInputs(snapshot, false)
			}
			found = true
			return nil
		}
		// 2. Claimable queue head.
		if queueFirst {
			entry, _, ok := claimQueueHeadInput(snapshot, queueHeadClaimOptions{reserveTurnID: true, setActiveTurnID: true})
			if !ok {
				return nil
			}
			queued := queuedInputFromClientMutation(entry)
			claim = HeadlessInputClaim{
				Kind:             HeadlessInputQueue,
				ClientMutationID: entry.ClientMutationID,
				Actor:            entry.Actor,
				TurnID:           snapshot.ActiveTurnID,
				Text:             queued.Text,
				QueuedEntryIDs:   []string{entry.ID},
			}
			if !snapshot.SteeringHeld {
				claim.Steering = headlessSteeringInputs(snapshot, false)
			}
			found = true
			return nil
		}
		// 3. Pending user steering carrier.
		if id, turnID := claimableSteeringCarrier(snapshot, steeringSample{}, askPending); id != "" && turnID != "" {
			steering := headlessSteeringInputs(snapshot, askPending)
			if len(steering) > 0 {
				snapshot.ActiveTurnID = turnID
				claim = HeadlessInputClaim{
					Kind:             HeadlessInputSteering,
					ClientMutationID: id,
					TurnID:           turnID,
					Text:             joinHeadlessSteering(steering),
					Steering:         steering,
				}
				found = true
			}
		}
		return nil
	})
	if err != nil {
		return HeadlessInputClaim{}, false, err
	}
	return claim, found, nil
}

// IncorporateClaim records that the claimed prompt's user and steering rows
// were written to the transcript: a start or queue entry becomes
// incorporated and each delivered steer is finalized.
func (s *HeadlessClientMutationStore) IncorporateClaim(claim HeadlessInputClaim) error {
	return s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if pending, ok := snapshot.PendingExecutions[claim.ClientMutationID]; ok {
			switch pending.Method {
			case mutationstore.MethodStart, mutationstore.MethodQueue:
				record, ok := snapshot.Journal[claim.ClientMutationID]
				if !ok {
					return fmt.Errorf("claimed client mutation %q has no journal record", claim.ClientMutationID)
				}
				record.ExecutionState = "incorporated"
				record.ProjectionState = appwire.MutationProjectionReflected
				pending.ExecutionState = "incorporated"
				pending.ProjectionState = appwire.MutationProjectionReflected
				snapshot.Journal[claim.ClientMutationID] = record
				snapshot.PendingExecutions[claim.ClientMutationID] = pending
			}
		}
		deliveredDaemon := make(map[string]bool)
		for _, steer := range claim.Steering {
			if steer.Source == "" {
				deliveredDaemon[steer.ClientMutationID] = true
				continue
			}
			if _, ok := snapshot.PendingExecutions[steer.ClientMutationID]; !ok {
				continue
			}
			finalizeSteeringInSnapshot(snapshot, steer.ClientMutationID, "incorporated")
		}
		if len(deliveredDaemon) > 0 {
			snapshot.DaemonSteering = slices.DeleteFunc(snapshot.DaemonSteering, func(entry mutationstore.DaemonSteering) bool {
				return deliveredDaemon[entry.ID]
			})
		}
		return nil
	})
}

// ReturnClaim puts a claim back when the worker could not start its prompt:
// a queue entry returns to the head of the queue, a start returns to accepted,
// and a steering carrier releases its active slot while leaving its steering
// entries pending.
func (s *HeadlessClientMutationStore) ReturnClaim(claim HeadlessInputClaim) error {
	return s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending, ok := snapshot.PendingExecutions[claim.ClientMutationID]
		if ok && pending.ExecutionState == "claimed" {
			record := snapshot.Journal[claim.ClientMutationID]
			if err := returnClaimedInput(snapshot, claim.ClientMutationID, pending, &record); err != nil {
				return err
			}
		}
		if snapshot.ActiveTurnID == claim.TurnID {
			snapshot.ActiveTurnID = ""
		}
		return nil
	})
}

// returnClaimedInput undoes one unrecorded claim: a queue entry returns to the
// head with a fresh revision, and a start returns to accepted with its budget
// reservation restored.
func returnClaimedInput(snapshot *mutationstore.Snapshot, id string, pending appwire.PendingMutation, record *mutationstore.Record) error {
	switch pending.Method {
	case mutationstore.MethodQueue:
		if err := returnClaimedQueuedMutation(snapshot, id, pending, record); err != nil {
			return err
		}
		record.ExecutionState = "accepted"
		snapshot.QueueRevision++
	case mutationstore.MethodStart:
		record.ExecutionState = "accepted"
		projection := mutationstore.AcceptedProjection(record.Method)
		record.ProjectionState = projection
		pending.ExecutionState = "accepted"
		pending.ProjectionState = projection
		snapshot.PendingExecutions[id] = pending
		if snapshot.AcceptedTurns > 0 {
			snapshot.AcceptedTurns--
		}
		snapshot.BudgetReservations[id] = mutationstore.BudgetReservation{
			TurnID: pending.TurnID,
			Slots:  1,
		}
	}
	snapshot.Journal[id] = *record
	return nil
}

// CompleteTurn settles one claimed prompt turn. executionState is "terminal"
// for a confirmed completion, "interrupted" for a stopped or cancelled turn,
// "failed" for a refused one, or "uncertain" when no outcome was confirmed.
// Completing the turn a Stop fenced finalizes that Stop.
func (s *HeadlessClientMutationStore) CompleteTurn(claim HeadlessInputClaim, executionState string) error {
	return s.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if pending, ok := snapshot.PendingExecutions[claim.ClientMutationID]; ok {
			record := snapshot.Journal[claim.ClientMutationID]
			switch pending.Method {
			case mutationstore.MethodQueue, mutationstore.MethodStart:
				if pending.ExecutionState == "claimed" {
					// The transcript never recorded this turn, so it did not
					// run: return the claim instead of spending it.
					if err := returnClaimedInput(snapshot, claim.ClientMutationID, pending, &record); err != nil {
						return err
					}
				} else {
					record.OperationState = mutationstore.OperationTerminal
					record.ExecutionState = executionState
					if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == pending.TurnID && executionState != "terminal" {
						record.ExecutionState = "interrupted"
					}
					record.ProjectionState = appwire.MutationProjectionReflected
					record.Payload = nil
					snapshot.Journal[claim.ClientMutationID] = record
					delete(snapshot.PendingExecutions, claim.ClientMutationID)
					delete(snapshot.BudgetReservations, claim.ClientMutationID)
				}
			}
		}
		if snapshot.ActiveTurnID == claim.TurnID {
			snapshot.ActiveTurnID = ""
		}
		if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == claim.TurnID {
			recorded := func(string) string { return "" }
			if _, err := finalizeClientMutationInterrupt(snapshot, s.store.SessionID(), recorded, nil); err != nil {
				return err
			}
		}
		return nil
	})
}

// InterruptTurn accepts or replays one Stop, parks the queue and pending
// steering while its fence is pending, cancels the running prompt through the
// caller's callback, and finalizes the fence.
func (s *HeadlessClientMutationStore) InterruptTurn(
	params appwire.TurnInterruptParams,
	sample HeadlessInterruptSample,
) (appwire.TurnInterruptResponse, error) {
	request, err := mutationstore.NewRequest(mutationstore.MethodInterrupt, params.ClientMutationID, params)
	if err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	lookup, err := s.store.ReservePrepared(request, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		if snapshot.InterruptFence != nil {
			mutationstore.Reject(record, appwire.Conflict("turn interrupt is already pending"))
			return nil
		}
		if sessionIsQuiesced(sample.Running, snapshot.ActiveTurnID) {
			mutationstore.Reject(record, appwire.TurnNotRunning())
			return nil
		}
		target := snapshot.ActiveTurnID
		if (sample.SessionProcessing || sample.ExecutionRunning) && activeTurnIsUnrunReservation(snapshot) {
			target = ""
			if sample.ExecutionRunning && sample.ExecutionTurnID != "" &&
				!pendingTurnIsUnrunReservation(snapshot, sample.ExecutionTurnID) {
				target = sample.ExecutionTurnID
			}
		}
		record.StableTurnID = target
		record.ExecutionState = "interruptRequested"
		snapshot.InterruptFence = &mutationstore.InterruptFence{
			ClientMutationID: params.ClientMutationID,
			ExpectedTurnID:   target,
		}
		// Park the queue and pending steering from the moment the Stop is
		// accepted, not when the fence finalizes.
		snapshot.QueueHeld = true
		snapshot.SteeringHeld = snapshotHasPendingUserSteering(snapshot)
		return nil
	})
	if err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	if lookup.Record.OperationState == mutationstore.OperationRejected {
		return appwire.TurnInterruptResponse{}, mutationstore.RejectionError(lookup.Record)
	}
	if lookup.Disposition == mutationstore.DispositionReplayed {
		s.store.ClearInterruptCallbackCompleted(params.ClientMutationID)
		return interruptResponseFromRecord(lookup.Record, appwire.MutationDispositionReplayed)
	}
	if lookup.Disposition == mutationstore.DispositionJoined {
		// The original Stop is still cancelling its turn. A retry must not
		// wait on it or cancel again; answer the already-admitted target
		// turn immediately.
		return appwire.TurnInterruptResponse{
			Receipt: mutationstore.Receipt(s.store.SessionID(), lookup.Record, appwire.MutationDispositionReplayed, appwire.MutationProjectionReflected),
		}, nil
	}
	if lookup.Lease == nil {
		return appwire.TurnInterruptResponse{}, appwire.InternalError("interrupt mutation owner is missing")
	}
	response, err := s.finishInterruptMutation(lookup, params, sample)
	lookup.Lease.Release()
	return response, err
}

// finishInterruptMutation completes an admitted Stop regardless of a client
// disconnect. The reservation is durable and its fence blocks the input store;
// abandoning it would leave the fence in flight and let a retry take over and
// report applied instead of replayed.
func (s *HeadlessClientMutationStore) finishInterruptMutation(
	lookup mutationstore.Lookup,
	params appwire.TurnInterruptParams,
	sample HeadlessInterruptSample,
) (appwire.TurnInterruptResponse, error) {
	if sample.CancelAndWait != nil && !s.store.InterruptCallbackCompleted(params.ClientMutationID) {
		sample.CancelAndWait()
		current, terminal, err := s.store.MarkInterruptCallbackCompleted(lookup.Lease)
		if err != nil {
			return appwire.TurnInterruptResponse{}, err
		}
		if terminal {
			s.store.ClearInterruptCallbackCompleted(params.ClientMutationID)
			return interruptResponseFromRecord(current, appwire.MutationDispositionApplied)
		}
	}
	current := s.store.Committed().Journal[params.ClientMutationID]
	if current.OperationState == mutationstore.OperationTerminal {
		s.store.ClearInterruptCallbackCompleted(params.ClientMutationID)
		return interruptResponseFromRecord(current, appwire.MutationDispositionApplied)
	}
	// The fence retires pending executions against transcript rows the
	// caller owns; they must be durable, not merely recorded, or a crash
	// that loses them would drop the input from both the transcript and
	// the journal. A refusal leaves the fence pending -- the state an
	// owner that died mid-Stop leaves -- and the recovery pass finalizes.
	if sample.DurabilityProbe != nil {
		if err := sample.DurabilityProbe(); err != nil {
			return appwire.TurnInterruptResponse{}, err
		}
	}
	recorded := sample.RecordedSteering
	if recorded == nil {
		recorded = func(string) string { return "" }
	}
	if err := s.store.Update(lookup.Lease, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		if _, err := finalizeClientMutationInterrupt(snapshot, s.store.SessionID(), recorded, sample.ClaimedQueuedRecorded); err != nil {
			return err
		}
		terminal, ok := snapshot.Journal[record.ClientMutationID]
		if !ok {
			return fmt.Errorf("interrupt mutation %q has no terminal journal record", record.ClientMutationID)
		}
		*record = terminal
		return nil
	}); err != nil {
		current := s.store.Committed().Journal[params.ClientMutationID]
		if current.OperationState == mutationstore.OperationTerminal {
			s.store.ClearInterruptCallbackCompleted(params.ClientMutationID)
			return interruptResponseFromRecord(current, appwire.MutationDispositionApplied)
		}
		return appwire.TurnInterruptResponse{}, err
	}
	s.store.ClearInterruptCallbackCompleted(params.ClientMutationID)
	return interruptResponseFromRecord(s.store.Committed().Journal[params.ClientMutationID], appwire.MutationDispositionApplied)
}
