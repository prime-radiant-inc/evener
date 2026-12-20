package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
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
	ClientMutationID string
	StableTurnID     string
	Text             string
	Actor            schema.SessionActor
	Source           string
	SteeringKind     string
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
}

// HeadlessUserInputTurn builds the transcript row for a start or queued input
// the headless engine claimed. The fields match what a native session records
// for client-authored input.
func HeadlessUserInputTurn(clientMutationID, stableTurnID, text string, actor schema.SessionActor) schema.Turn {
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	turn.ClientMutationID = clientMutationID
	turn.StableTurnID = stableTurnID
	turn.Actor = actor
	if clientMutationID != "" {
		turn.ConversationInputIDs = []string{"client:" + clientMutationID}
	}
	turn.Authorship = humanTranscriptAuthorship()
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
	turn.Actor = steer.Actor
	if steer.ClientMutationID != "" {
		turn.ConversationInputIDs = []string{"client:" + steer.ClientMutationID}
	}
	turn.Authorship = humanTranscriptAuthorship()
	return turn
}

// applyStartInput is the shared effect of a turn/start acceptance.
func applyStartInput(
	threadID string,
	snapshot *clientMutationSnapshot,
	record *clientMutationRecord,
	params *appwire.TurnStartParams,
	response *appwire.TurnStartResponse,
) error {
	*response = appwire.TurnStartResponse{
		Turn: appwire.Turn{
			ID:     record.StableTurnID,
			Status: appwire.TurnStatusInProgress,
		},
		Receipt: mutationReceipt(threadID, *record, appwire.MutationDispositionApplied, acceptedClientMutationProjection(record.Method)),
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
		Input:            cloneClientMutationInput(params.Input),
		ExecutionState:   "accepted",
		TurnID:           record.StableTurnID,
		ProjectionState:  acceptedClientMutationProjection(record.Method),
	}
	applyClientMutationRecord(record, result, acceptedClientMutationProjection(record.Method))
	return nil
}

// headlessStartStatus maps a settled start record back to the turn status a
// replayed TurnStartResponse reports.
func headlessStartStatus(record clientMutationRecord) string {
	if record.OperationState != clientMutationOperationTerminal {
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
		method:        clientMutationMethodStart,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		requireIdle:   params.RequireIdle,
		idleBlocked:   idleBlocked,
		preconditions: clientMutationPreconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		if len(params.Input) == 0 {
			rejectClientMutation(record, appwire.InvalidParams("input is required"))
			return nil
		}
		if params.RequireIdle {
			if snapshot.ActiveTurnID != "" || len(snapshot.InputQueue) > 0 || hasPendingClientExecution(snapshot) {
				return appwire.TargetBusy("target session is busy").NotAccepted(record.ClientMutationID)
			}
		}
		if snapshot.ActiveTurnID != "" {
			rejectClientMutation(record, appwire.Conflict("turn is already active"))
			return nil
		}
		if !params.RequireIdle {
			// The user is speaking again, so the wait a Stop started is over.
			snapshot.QueueHeld = false
			// A user-initiated run releases the parked steer too: the opening
			// turn drains the steering queue at its boundary.
			snapshot.SteeringHeld = false
		}
		reserveClientMutationTurnID(snapshot, record)
		record.ExecutionState = "accepted"
		snapshot.BudgetReservations[record.ClientMutationID] = clientMutationBudgetReservation{
			TurnID: record.StableTurnID,
			Slots:  1,
		}
		return nil
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applyStartInput(s.store.sessionID, snapshot, record, &params, &response)
	})
	if err != nil {
		return appwire.TurnStartResponse{}, err
	}
	if lookup.Disposition == clientMutationDispositionReplayed {
		var replayed appwire.TurnStartResponse
		if err := replayClientMutation(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		replayed.Turn.Status = headlessStartStatus(lookup.Record)
		return replayed, nil
	}
	return response, nil
}

// headlessSteeringInputs collects pending user steering entries in
// SteeringOrder, the same order native drains them, then daemon steering.
func headlessSteeringInputs(snapshot *clientMutationSnapshot) []HeadlessSteeringInput {
	var out []HeadlessSteeringInput
	for _, id := range snapshot.SteeringOrder {
		pending, ok := snapshot.PendingExecutions[id]
		if !ok || pending.ExecutionState != "accepted" {
			continue
		}
		queued := queuedInputFromClientMutation(clientMutationQueueEntry{Input: pending.Input})
		origin := steeringOriginFromJournal(snapshot.Journal, id)
		out = append(out, HeadlessSteeringInput{
			ClientMutationID: id,
			StableTurnID:     pending.TurnID,
			Text:             rebuiltSteeringText(origin, queued.Text),
			Actor:            schema.SessionActor{Kind: pending.Actor.Kind, ManagerRef: pending.Actor.ManagerRef},
			Source:           events.SteeringSourceUser,
			SteeringKind:     origin.steeringKind(),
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
// The order is native's: an accepted turn/start claims first, then a
// claimable queue head, then a pending-user-steering carrier when no queue
// head exists. No claim is made while a Stop fence exists or a different turn
// owns the active slot. Pending user steering rides in the same claim as the
// start or queue head, and a claim's steering entries stay pending until
// IncorporateClaim records their transcript append.
func (s *HeadlessClientMutationStore) ClaimNextTurn() (HeadlessInputClaim, bool, error) {
	var claim HeadlessInputClaim
	found := false
	err := s.store.mutate(func(snapshot *clientMutationSnapshot) error {
		if snapshot.InterruptFence != nil {
			return nil
		}
		// A turn whose transcript is not yet recorded owns the active slot;
		// never claim over it.
		if owner := headlessActivePending(snapshot); owner != nil && owner.ExecutionState == "incorporated" {
			return nil
		}
		// 1. Accepted turn/start. Selection mirrors native's oldest-first
		// claimable start ordering.
		startIDs := make([]string, 0, 1)
		for id, pending := range snapshot.PendingExecutions {
			if pending.Method != clientMutationMethodStart || pending.ExecutionState != "accepted" {
				continue
			}
			if snapshot.ActiveTurnID != "" && snapshot.ActiveTurnID != pending.TurnID {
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
		if len(startIDs) > 0 {
			id := startIDs[0]
			pending := snapshot.PendingExecutions[id]
			record := snapshot.Journal[id]
			record.ExecutionState = "claimed"
			projection := acceptedClientMutationProjection(record.Method)
			record.ProjectionState = projection
			pending.ExecutionState = "claimed"
			pending.ProjectionState = projection
			delete(snapshot.BudgetReservations, id)
			snapshot.AcceptedTurns++
			snapshot.Journal[id] = record
			snapshot.PendingExecutions[id] = pending
			snapshot.ActiveTurnID = pending.TurnID
			queued := queuedInputFromClientMutation(clientMutationQueueEntry{Input: pending.Input})
			claim = HeadlessInputClaim{
				Kind:             HeadlessInputStart,
				ClientMutationID: id,
				Actor:            schema.SessionActor{Kind: pending.Actor.Kind, ManagerRef: pending.Actor.ManagerRef},
				TurnID:           pending.TurnID,
				Text:             queued.Text,
				QueuedEntryIDs:   slices.Clone(pending.QueueEntryIDs),
			}
			if !snapshot.SteeringHeld {
				claim.Steering = headlessSteeringInputs(snapshot)
			}
			found = true
			return nil
		}
		if snapshot.ActiveTurnID != "" {
			return nil
		}
		// 2. Claimable queue head.
		if queueHeadClaimable(snapshot) {
			entry := snapshot.InputQueue[0]
			record := snapshot.Journal[entry.ClientMutationID]
			if record.StableTurnID == "" {
				reserveClientMutationTurnID(snapshot, &record)
			}
			projection := acceptedClientMutationProjection(record.Method)
			record.ExecutionState = "claimed"
			record.ProjectionState = projection
			snapshot.Journal[entry.ClientMutationID] = record
			snapshot.PendingExecutions[entry.ClientMutationID] = appwire.PendingMutation{
				ClientMutationID: entry.ClientMutationID,
				Method:           record.Method,
				Input:            cloneClientMutationInput(entry.Input),
				ExecutionState:   "claimed",
				TurnID:           record.StableTurnID,
				QueueEntryIDs:    []string{entry.ID},
				ProjectionState:  projection,
			}
			snapshot.InputQueue = snapshot.InputQueue[1:]
			snapshot.QueueRevision++
			delete(snapshot.BudgetReservations, entry.ClientMutationID)
			snapshot.AcceptedTurns++
			snapshot.ActiveTurnID = record.StableTurnID
			queued := queuedInputFromClientMutation(entry)
			claim = HeadlessInputClaim{
				Kind:             HeadlessInputQueue,
				ClientMutationID: entry.ClientMutationID,
				Actor:            entry.Actor,
				TurnID:           record.StableTurnID,
				Text:             queued.Text,
				QueuedEntryIDs:   []string{entry.ID},
			}
			if !snapshot.SteeringHeld {
				claim.Steering = headlessSteeringInputs(snapshot)
			}
			found = true
			return nil
		}
		// 3. Pending user steering carrier.
		if steeringCarrierRailOpen(snapshot) {
			if id, turnID := claimableSteeringCarrier(snapshot, nil); id != "" && turnID != "" {
				steering := headlessSteeringInputs(snapshot)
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
		}
		return nil
	})
	if err != nil {
		return HeadlessInputClaim{}, false, err
	}
	return claim, found, nil
}

func headlessActivePending(snapshot *clientMutationSnapshot) *appwire.PendingMutation {
	if snapshot.ActiveTurnID == "" {
		return nil
	}
	for _, pending := range snapshot.PendingExecutions {
		if (pending.Method == clientMutationMethodStart || pending.Method == clientMutationMethodQueue) &&
			pending.TurnID == snapshot.ActiveTurnID &&
			pending.ExecutionState == "incorporated" {
			p := pending
			return &p
		}
	}
	return nil
}

// IncorporateClaim records that the claimed prompt's user and steering rows
// were durably written to the transcript: a start or queue entry becomes
// incorporated and each delivered steer is finalized.
func (s *HeadlessClientMutationStore) IncorporateClaim(claim HeadlessInputClaim) error {
	return s.store.mutate(func(snapshot *clientMutationSnapshot) error {
		if pending, ok := snapshot.PendingExecutions[claim.ClientMutationID]; ok {
			switch pending.Method {
			case clientMutationMethodStart, clientMutationMethodQueue:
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
		for _, steer := range claim.Steering {
			if _, ok := snapshot.PendingExecutions[steer.ClientMutationID]; !ok {
				continue
			}
			finalizeSteeringInSnapshot(snapshot, steer.ClientMutationID, "incorporated")
		}
		deliveredDaemon := make(map[string]bool)
		for _, steer := range claim.Steering {
			deliveredDaemon[steer.ClientMutationID] = true
		}
		if len(deliveredDaemon) > 0 {
			snapshot.DaemonSteering = slices.DeleteFunc(snapshot.DaemonSteering, func(entry headlessDaemonSteering) bool {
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
	return s.store.mutate(func(snapshot *clientMutationSnapshot) error {
		pending, ok := snapshot.PendingExecutions[claim.ClientMutationID]
		if ok && pending.ExecutionState == "claimed" {
			record := snapshot.Journal[claim.ClientMutationID]
			switch pending.Method {
			case clientMutationMethodQueue:
				if err := returnClaimedQueuedMutation(snapshot, claim.ClientMutationID, pending, &record); err != nil {
					return err
				}
				record.ExecutionState = "accepted"
				snapshot.Journal[claim.ClientMutationID] = record
				snapshot.QueueRevision++
			case clientMutationMethodStart:
				record.ExecutionState = "accepted"
				projection := acceptedClientMutationProjection(record.Method)
				record.ProjectionState = projection
				pending.ExecutionState = "accepted"
				pending.ProjectionState = projection
				snapshot.Journal[claim.ClientMutationID] = record
				snapshot.PendingExecutions[claim.ClientMutationID] = pending
				if snapshot.AcceptedTurns > 0 {
					snapshot.AcceptedTurns--
				}
				snapshot.BudgetReservations[claim.ClientMutationID] = clientMutationBudgetReservation{
					TurnID: pending.TurnID,
					Slots:  1,
				}
			}
		}
		if snapshot.ActiveTurnID == claim.TurnID {
			snapshot.ActiveTurnID = ""
		}
		return nil
	})
}

// CompleteTurn settles one claimed prompt turn. executionState is "terminal"
// for a confirmed completion, "interrupted" for a stopped or cancelled turn,
// "failed" for a refused one, or "uncertain" when no outcome was confirmed.
// Completing the turn a Stop fenced finalizes that Stop.
func (s *HeadlessClientMutationStore) CompleteTurn(claim HeadlessInputClaim, executionState string) error {
	return s.store.mutate(func(snapshot *clientMutationSnapshot) error {
		if pending, ok := snapshot.PendingExecutions[claim.ClientMutationID]; ok {
			record := snapshot.Journal[claim.ClientMutationID]
			switch pending.Method {
			case clientMutationMethodQueue, clientMutationMethodStart:
				if pending.ExecutionState == "claimed" {
					// The transcript never recorded this turn, so it did not
					// run: return the claim instead of spending it.
					if pending.Method == clientMutationMethodQueue {
						if err := returnClaimedQueuedMutation(snapshot, claim.ClientMutationID, pending, &record); err != nil {
							return err
						}
						record.ExecutionState = "accepted"
						snapshot.Journal[claim.ClientMutationID] = record
						snapshot.QueueRevision++
					} else {
						record.ExecutionState = "accepted"
						projection := acceptedClientMutationProjection(record.Method)
						record.ProjectionState = projection
						pending.ExecutionState = "accepted"
						pending.ProjectionState = projection
						snapshot.Journal[claim.ClientMutationID] = record
						snapshot.PendingExecutions[claim.ClientMutationID] = pending
						if snapshot.AcceptedTurns > 0 {
							snapshot.AcceptedTurns--
						}
						snapshot.BudgetReservations[claim.ClientMutationID] = clientMutationBudgetReservation{
							TurnID: pending.TurnID,
							Slots:  1,
						}
					}
				} else if pending.Method == clientMutationMethodStart || pending.Method == clientMutationMethodQueue {
					record.OperationState = clientMutationOperationTerminal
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
			if _, err := finalizeClientMutationInterrupt(snapshot, s.store.sessionID, recorded, nil); err != nil {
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
	ctx context.Context,
	params appwire.TurnInterruptParams,
	sample HeadlessInterruptSample,
) (appwire.TurnInterruptResponse, error) {
	request, err := newClientMutationRequest(clientMutationMethodInterrupt, params.ClientMutationID, params)
	if err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	for {
		lookup, err := s.store.reservePrepared(request, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
			if snapshot.InterruptFence != nil {
				rejectClientMutation(record, appwire.Conflict("turn interrupt is already pending"))
				return nil
			}
			if sessionIsQuiesced(sample.Running, snapshot.ActiveTurnID) {
				rejectClientMutation(record, appwire.Conflict("session is not processing"))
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
			snapshot.InterruptFence = &clientMutationInterruptFence{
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
		if lookup.Record.OperationState == clientMutationOperationRejected {
			return appwire.TurnInterruptResponse{}, clientMutationRejectionError(lookup.Record)
		}
		if lookup.Disposition == clientMutationDispositionReplayed {
			s.store.clearInterruptCallbackCompleted(params.ClientMutationID)
			return interruptResponseFromRecord(lookup.Record, appwire.MutationDispositionReplayed)
		}
		if lookup.Disposition == clientMutationDispositionJoined {
			// The original Stop is still cancelling its turn. A retry must not
			// wait on it or cancel again; answer the already-admitted target
			// turn immediately.
			return appwire.TurnInterruptResponse{
				Receipt: mutationReceipt(s.store.sessionID, lookup.Record, appwire.MutationDispositionReplayed, appwire.MutationProjectionReflected),
			}, nil
		}
		if lookup.Lease == nil {
			return appwire.TurnInterruptResponse{}, appwire.InternalError("interrupt mutation owner is missing")
		}
		response, err := s.finishInterruptMutation(ctx, lookup, params, sample)
		lookup.Lease.Release()
		return response, err
	}
}

func (s *HeadlessClientMutationStore) finishInterruptMutation(
	ctx context.Context,
	lookup clientMutationLookup,
	params appwire.TurnInterruptParams,
	sample HeadlessInterruptSample,
) (appwire.TurnInterruptResponse, error) {
	if err := ctx.Err(); err != nil {
		return appwire.TurnInterruptResponse{}, err
	}
	if sample.CancelAndWait != nil && !s.store.interruptCallbackCompleted(params.ClientMutationID) {
		sample.CancelAndWait()
		current, terminal, err := s.store.markInterruptCallbackCompleted(lookup.Lease)
		if err != nil {
			return appwire.TurnInterruptResponse{}, err
		}
		if terminal {
			s.store.clearInterruptCallbackCompleted(params.ClientMutationID)
			return interruptResponseFromRecord(current, appwire.MutationDispositionApplied)
		}
	}
	current := s.store.snapshot().Journal[params.ClientMutationID]
	if current.OperationState == clientMutationOperationTerminal {
		s.store.clearInterruptCallbackCompleted(params.ClientMutationID)
		return interruptResponseFromRecord(current, appwire.MutationDispositionApplied)
	}
	recorded := sample.RecordedSteering
	if recorded == nil {
		recorded = func(string) string { return "" }
	}
	if err := s.store.update(lookup.Lease, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		if _, err := finalizeClientMutationInterrupt(snapshot, s.store.sessionID, recorded, sample.ClaimedQueuedRecorded); err != nil {
			return err
		}
		terminal, ok := snapshot.Journal[record.ClientMutationID]
		if !ok {
			return fmt.Errorf("interrupt mutation %q has no terminal journal record", record.ClientMutationID)
		}
		*record = terminal
		return nil
	}); err != nil {
		current := s.store.snapshot().Journal[params.ClientMutationID]
		if current.OperationState == clientMutationOperationTerminal {
			s.store.clearInterruptCallbackCompleted(params.ClientMutationID)
			return interruptResponseFromRecord(current, appwire.MutationDispositionApplied)
		}
		return appwire.TurnInterruptResponse{}, err
	}
	s.store.clearInterruptCallbackCompleted(params.ClientMutationID)
	return interruptResponseFromRecord(s.store.snapshot().Journal[params.ClientMutationID], appwire.MutationDispositionApplied)
}
