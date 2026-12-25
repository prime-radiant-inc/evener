package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

const clientMutationMethodQueue = "turn/queue"

const (
	clientMutationMethodSteer   = "turn/steer"
	clientMutationMethodDrain   = "turn/drainAsSteer"
	clientMutationMethodPromote = "turn/promoteQueuedAsSteer"
	clientMutationMethodCancel  = "turn/cancelQueued"
)

type clientMutationTranscriptItems struct {
	StableTurnID string
	User         bool
	Failure      bool
	// Interruption: the transcript says that the person stopped the turn. The
	// entry names no mutation, so only Session.clientMutationTranscriptItems
	// sets it.
	Interruption bool
	// Steering: the transcript holds a steering turn for the mutation.
	Steering bool
}

// recordsEnd reports whether the transcript holds the message of an input that
// ended as record says, and how it ended.
func (items clientMutationTranscriptItems) recordsEnd(record clientMutationRecord) bool {
	return items.User && (record.stopped() && items.Interruption || !record.stopped() && items.Failure)
}

// steeringOutcome is the terminal state the transcript's entry for a steer
// stands for: a steering turn was incorporated, a failure turn is a skill
// selection that could not be prepared. It is empty when neither is recorded.
func (items clientMutationTranscriptItems) steeringOutcome() string {
	switch {
	case items.Failure:
		return "failed"
	case items.Steering:
		return "incorporated"
	}
	return ""
}

// noteClientMutationTranscriptItem folds one recorded turn into what the
// transcript holds for each client mutation.
func noteClientMutationTranscriptItem(recorded map[string]clientMutationTranscriptItems, turn schema.Turn) {
	if turn.ClientMutationID == "" {
		return
	}
	items := recorded[turn.ClientMutationID]
	items.StableTurnID = turn.StableTurnID
	switch turn.Kind {
	case schema.TurnUserInput:
		items.User = true
	case schema.TurnFailure:
		items.Failure = true
	case schema.TurnSteering:
		items.Steering = true
	}
	recorded[turn.ClientMutationID] = items
}

// ClientMutationProjection returns the reconstructible retry-safe queue and
// pending-input view from one durable mutation-store generation.
func (s *Session) ClientMutationProjection() (appwire.QueueState, []appwire.PendingMutation) {
	queue, pending, _ := s.ClientMutationProjectionSnapshot()
	return queue, pending
}

// ClientMutationProjectionSnapshot returns the queue and pending-input view
// together with the mutation-store revision it was read at, from one committed
// snapshot.
func (s *Session) ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	if s == nil || s.clientMutations == nil {
		return appwire.QueueState{}, nil, 0
	}
	snapshot := s.clientMutations.committed()
	queue, pending := clientMutationProjection(snapshot)
	return queue, pending, snapshot.ConversationRevision
}

// clientMutationProjection projects one committed client-mutation generation
// into the queue and pending-input view every owner reports. Native sessions
// and the headless ACP input store both call it, so the projection cannot
// drift between them.
func clientMutationProjection(snapshot clientMutationSnapshot) (appwire.QueueState, []appwire.PendingMutation) {
	queue := appwire.QueueState{
		Depth:    len(snapshot.InputQueue),
		Revision: snapshot.QueueRevision,
	}
	if len(snapshot.InputQueue) > 0 {
		queue.Preview = make([]string, len(snapshot.InputQueue))
		queue.IDs = make([]string, len(snapshot.InputQueue))
		queue.ClientMutationIDs = make([]string, len(snapshot.InputQueue))
		queue.Texts = make([]string, len(snapshot.InputQueue))
		queue.SkillNames = make([][]string, len(snapshot.InputQueue))
		queue.CommandNames = make([][]string, len(snapshot.InputQueue))
		queue.Mentions = make([][]appwire.InputMention, len(snapshot.InputQueue))
		queue.ImageCounts = make([]int, len(snapshot.InputQueue))
		queue.FileCounts = make([]int, len(snapshot.InputQueue))
	}
	pendingByID := make(map[string]appwire.PendingMutation, len(snapshot.PendingExecutions)+len(snapshot.InputQueue))
	for id, pending := range snapshot.PendingExecutions {
		if pending.ExecutionState == "incorporated" &&
			(pending.Method == clientMutationMethodStart || pending.Method == clientMutationMethodQueue) {
			continue
		}
		// Clients render this projection as the user's own unsent input.
		if pending.Method == clientMutationMethodSessionMessage {
			continue
		}
		pending.Input = cloneClientMutationInput(pending.Input)
		pendingFileInputMetadata(pending.Input, snapshot.Journal[id].Files)
		pending.QueueEntryIDs = append([]string(nil), pending.QueueEntryIDs...)
		pendingByID[id] = pending
	}
	for i, entry := range snapshot.InputQueue {
		queued := queuedInputFromClientMutation(entry)
		queue.Preview[i] = queuedEntryPreviewLine(queued)
		queue.IDs[i] = entry.ID
		queue.ClientMutationIDs[i] = entry.ClientMutationID
		queue.Texts[i] = queued.Text
		queue.SkillNames[i] = slices.Clone(queued.SkillNames)
		queue.CommandNames[i] = slices.Clone(queued.CommandNames)
		queue.Mentions[i] = slices.Clone(queued.Mentions)
		queue.ImageCounts[i] = len(queued.Images)
		queue.FileCounts[i] = len(queued.Files)
		if _, exists := pendingByID[entry.ClientMutationID]; exists {
			continue
		}
		record := snapshot.Journal[entry.ClientMutationID]
		input := cloneClientMutationInput(entry.Input)
		pendingFileInputMetadata(input, record.Files)
		pendingByID[entry.ClientMutationID] = appwire.PendingMutation{
			Actor:            wireSessionActor(record.Actor),
			ClientMutationID: entry.ClientMutationID,
			Method:           record.Method,
			Input:            input,
			ExecutionState:   record.ExecutionState,
			QueueEntryIDs:    []string{entry.ID},
			ProjectionState:  record.ProjectionState,
		}
	}
	queue.FileCounts = nonZeroFileCounts(queue.FileCounts)
	pending := make([]appwire.PendingMutation, 0, len(pendingByID))
	for _, mutation := range pendingByID {
		pending = append(pending, mutation)
	}
	sortPendingInSessionOrder(&snapshot, pending)
	return queue, pending
}

// sortPendingInSessionOrder sorts pending mutations in the order the session
// accepted them: by the turn each reserved then. Claims at rest follow that
// order. A running turn does not: it takes the steers that are not held while
// messages accepted before them still wait in the queue. The steering rail and
// the input queue each run front to back, so an entry never sorts ahead of the
// one before it on its own rail. An id that carries no place belongs to an
// inherited start, which goes first, or to a queued message, which waits for
// every start.
func sortPendingInSessionOrder(snapshot *clientMutationSnapshot, pending []appwire.PendingMutation) {
	type sessionPlace struct {
		sequence uint64
		index    int
	}
	places := make(map[string]sessionPlace, len(pending))
	for _, mutation := range pending {
		sequence, _ := clientMutationStartSequence(cmp.Or(mutation.TurnID, snapshot.Journal[mutation.ClientMutationID].StableTurnID))
		places[mutation.ClientMutationID] = sessionPlace{sequence: sequence}
	}
	queued := clientMutationQueueClientMutationIDs(snapshot.InputQueue)
	for _, id := range queued {
		if places[id].sequence == 0 {
			places[id] = sessionPlace{sequence: math.MaxUint64}
		}
	}
	for _, rail := range [][]string{snapshot.SteeringOrder, queued} {
		var last uint64
		for i, id := range rail {
			last = max(last, places[id].sequence)
			places[id] = sessionPlace{sequence: last, index: i}
		}
	}
	slices.SortFunc(pending, func(a, b appwire.PendingMutation) int {
		left, right := places[a.ClientMutationID], places[b.ClientMutationID]
		return cmp.Or(
			cmp.Compare(left.sequence, right.sequence),
			cmp.Compare(left.index, right.index),
			strings.Compare(a.ClientMutationID, b.ClientMutationID),
		)
	})
}

func (s *Session) ensureClientMutationStore() error {
	s.clientMutationsInitMu.Lock()
	defer s.clientMutationsInitMu.Unlock()
	if s.clientMutations != nil {
		return nil
	}
	store, err := newClientMutationStore(s.stateDir, s.id)
	if err != nil {
		return err
	}
	s.clientMutations = store
	return nil
}

// AcceptClientMutationQueue durably accepts or replays one client-authored
// queued input.
func (s *Session) AcceptClientMutationQueue(params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
	return s.AcceptClientMutationQueueAs(params, schema.SessionActor{Kind: "human"})
}

// AcceptClientMutationQueueAs accepts or replays a queued input attributed to actor.
func (s *Session) AcceptClientMutationQueueAs(params appwire.TurnQueueParams, actor schema.SessionActor) (appwire.TurnQueueResponse, error) {
	var response appwire.TurnQueueResponse
	lookup, err := s.acceptClientMutation(clientMutationSpec{
		actor:         actor,
		method:        clientMutationMethodQueue,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: clientMutationPreconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return prepareQueueInput(snapshot, record, &params, s.cfg.MaxTurns)
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applyQueueInput(s.ID(), snapshot, record, &params, &response)
	})
	if err != nil {
		return appwire.TurnQueueResponse{}, err
	}
	// Only a FRESH application unparks: a replayed accept re-runs no effect
	// callback, so it releases no QueueHeld, and a Stop that landed after the
	// original must keep the rail parked.
	if lookup.Disposition != clientMutationDispositionReplayed {
		s.unparkRootDelegateAttention()
	}
	if lookup.Disposition == clientMutationDispositionReplayed {
		// A retry of a queue that was accepted but never run -- the process died
		// between the commit and the wake -- must still provoke a run. Replay is
		// idempotent in the store; the wake is what makes it idempotent in
		// effect.
		s.wakeForPendingQueuedInput()
		return queueResponseFromRecord(s.ID(), lookup.Record, appwire.MutationDispositionReplayed)
	}
	s.reflectDurableInputQueue()
	// A model call waiting out a usage limit tries once more: the user may
	// know the quota came back.
	s.wakeQuotaWait()
	s.wakeForPendingQueuedInput()
	return response, nil
}

// hasPendingUserInputToRun reports whether ProcessPendingUserInput could find
// anything to run, without claiming it or taking a retirement lease. It asks
// the claim path's own questions -- a claimable queue head, or user steering
// that is neither parked nor held and has a carrier to claim -- on the
// committed store generation. It may over-report (the claims under the lease
// re-decide on the generation they commit against) but never under-reports: a
// store not yet opened may hold a durable queue, so it counts as work.
//
// It reads the generation in place. This runs once per serve-loop iteration
// since the queued-input probe landed, and the journal only ever grows, so
// taking a snapshot here would deep-copy every mutation the session has ever
// accepted to answer a question about a few scalars and two list heads.
func (s *Session) hasPendingUserInputToRun() bool {
	s.clientMutationsInitMu.Lock()
	store := s.clientMutations
	s.clientMutationsInitMu.Unlock()
	if store == nil {
		return true
	}
	// The in-flight sample comes from s.mu, and store.read holds stateMu, so
	// both samples are taken before the store read rather than inside it: the
	// store's serializer must never wait on s.mu.
	steering := s.sampleSteering()
	steeringRunnable := s.hasPendingUserSteering() && !steering.parked
	askPending := s.HasPendingAsk()
	runnable := false
	store.read(func(snapshot *clientMutationSnapshot) {
		if queueHeadClaimable(snapshot, steering) {
			runnable = true
			return
		}
		if !steeringRunnable {
			return
		}
		_, turnID := claimableSteeringCarrier(snapshot, steering, askPending)
		runnable = turnID != ""
	})
	return runnable
}

// ProcessPendingUserInput runs input the user has already given but the session
// has not delivered -- a queued message, or steering with no turn to land in --
// and reports whether it ran a turn.
//
// It is the counterpart to ProcessClientMutationStart, and exists for the same
// reason: the entry gate refuses every non-user kind while a question is
// pending, so this work delivered as a notification never reaches the drain
// loop that would run it. The gate is right to refuse autonomous wakes, and
// this is not one -- it is the user speaking.
//
// A queued message enters as EntryUserInput, which is also what makes it
// supersede an unanswered question: someone who types instead of answering has
// moved past it. The drain loop already agrees -- selectDrainNextAction runs
// queued input ahead of everything else while awaiting.
//
// A queued message runs as its own turn. Pending steering has no turn of its
// own to run: it runs as a synthetic queued entry with no content
// (claimSteeringCarrierInput), so it passes the same pending-question gate a
// queued message does (steering is the user speaking too), and its acceptance
// drains the steering the way a queued message's would -- without a user turn
// of its own, a MaxTurns slot, or a transcript append.
//
// onRunnable, when non-nil, is called with the turn id at the moment a claim
// becomes real, so the daemon can publish the running turn and wire
// cancellation to it before the turn starts producing. For steering that id is
// the pending steer's own reserved id, not a freshly minted one, so the id the
// client was told in its Applied receipt is the id that actually runs.
func (s *Session) ProcessPendingUserInput(ctx context.Context, onRunnable func(string)) (string, bool, error) {
	// Wakes are unconditional and coalesce, so one can arrive after the work
	// it was sent for has already run. A wake that finds nothing is not
	// admitted work and must not take a retirement lease: beginning one
	// restarts the idle interval, which would move the deadline from the
	// settlement to whenever the wake happened to run. Returning without a
	// lease is safe because input queued after this check sends its own wake,
	// and until it is claimed queued input and pending steering are
	// themselves retirement evidence (retirementInputBlockers). Input that is
	// present here is claimed under the lease below, which re-decides it.
	if s.inputWaitsForDisk() || !s.hasPendingUserInputToRun() {
		return "", false, nil
	}
	release, admissionErr := s.beginRetirementMutation("turn")
	if admissionErr != nil {
		return "", false, admissionErr
	}
	defer release()
	if err := s.ensureClientMutationStore(); err != nil {
		return "", false, err
	}
	// A message the transcript is owed goes before every one behind it.
	if err := s.recordOwedClientInputAtRest(); err != nil {
		return "", false, err
	}
	// Each claim below decides the poisoned-transcript refusal on the same
	// generation it claims on, so nothing here has to read a claimability
	// snapshot the claim might then contradict. A wake that claims nothing --
	// an idle poll, or work a Stop parked in the meantime -- stands down
	// quietly, because answering it with an error would turn every poll into a
	// logged failure for the rest of the session's life; a wake that would
	// claim a poisoned transcript refuses before announcing a turn it cannot
	// record.
	queued, refusal := s.popQueueHeadRefusingPoison()
	if refusal != nil {
		return "", false, refusal
	}
	if !inputHasContent(queued.Text, queued.Images, queued.Files, queued.SkillNames, queued.CommandNames) && s.steeringParkedNow() {
		// A wake the daemon buffered before the last attempt failed -- the
		// steer's own acceptance wake, held while the input that then ran the
		// carrier inline was still running. That attempt spent it; the next
		// wake sender unparks (Session.steeringParked).
		return "", false, nil
	}
	if !inputHasContent(queued.Text, queued.Images, queued.Files, queued.SkillNames, queued.CommandNames) && s.hasPendingUserSteering() {
		carrier, carrierRefusal := s.claimSteeringCarrierInput()
		if carrierRefusal != nil {
			return "", false, carrierRefusal
		}
		if !carrier.SteeringCarrier {
			// Another mutation already owns the active-turn slot, or an
			// interrupt fence is ending one: this wake cannot name itself.
			// Stand down rather than run unaddressable -- the steering stays
			// queued for whichever turn runs next, the same stand-down
			// contract mintRunningTurnID's callers rely on.
			return "", false, nil
		}
		queued = carrier
		// The claim is handed back by the run itself, on every exit: the
		// drain loop after each turn, and the entry gate when it refuses a
		// closed session before the loop (releaseSteeringCarrierClaim). One
		// owner, so nothing here releases it a second time.
	}
	if inputHasContent(queued.Text, queued.Images, queued.Files, queued.SkillNames, queued.CommandNames) || queued.SteeringCarrier {
		// The claims above decided their refusals on the generations they
		// committed against, so a poisoning can still land between a decision and
		// its commit; announceClaimedInput orders the announce against it.
		if err := s.announceClaimedInput(func() {
			if onRunnable != nil && queued.StableTurnID != "" {
				onRunnable(queued.StableTurnID)
			}
		}, func() error {
			if queued.SteeringCarrier {
				s.releaseSteeringCarrierClaim(queuedClientMutationIdentityOf(queued))
				return nil
			}
			if queued.ClientMutationID != "" {
				return s.completeClientMutationTurn(queued.ClientMutationID)
			}
			return nil
		}); err != nil {
			return "", false, err
		}
		if queued.SteeringCarrier {
			// The stand-down set is per-carrier-run: clear anything a previous
			// run left so this claim's membership test reads only this call's
			// stand-downs.
			s.resetSteeringCarrierStoodDown()
		}
		result, err := s.ProcessInputKind(s.claimedInputContext(ctx, queued), queued.Text, queued.Images, EntryUserInput)
		// The pop above is durable and the turn loop's gate can refuse after it,
		// when poisoning lands in between. Put the message back rather than
		// leave it in no queue and no transcript; turn completion is the queue's
		// own restore, the same one the environment-append failure uses.
		//
		// Keyed on the transcript's own refusals -- poisoned or closed -- and
		// nothing wider, deliberately. Every other pre-incorporation failure
		// either unwinds where it happened or is reclaimed by startup recovery,
		// and a wider key would re-queue a turn already recorded in the
		// transcript — an incorporation marking that fails after the entry is
		// durable would deliver the message twice. A close can land after the
		// claim and announce, so it owes the same give-back the poisoned case
		// gets; left claimed, its active turn stays pinned until a restart.
		if transcriptRefusedClaim(err) &&
			!s.clientMutationUserTranscriptIncorporated(queued.ClientMutationID, queued.StableTurnID) {
			if restoreErr := s.completeClientMutationTurn(queued.ClientMutationID); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("return queued input: %w", restoreErr))
			}
		}
		// A steering carrier that stood down ran no model turn -- its steer was
		// already gone, or its skill selection failed and nothing was carried.
		// Report ran=false so the caller clears the interrupt runner it armed
		// on the claim instead of leaving it pointed at a turn that never
		// started (issue #185 item 3).
		ran := true
		if queued.SteeringCarrier && s.steeringCarrierStoodDown(queued.StableTurnID) {
			ran = false
		}
		return result, ran, err
	}
	return "", false, nil
}

// claimSteeringCarrierInput reserves the durable turn identity for a turn whose
// only job is to carry already-accepted user steering, and returns the entry
// that turn runs as: queued input with no content, whose identity is the head
// steer's. It reuses the id that steer already reserved at its own acceptance
// -- reserveClientMutationTurnID, called from AcceptClientMutationSteer/Drain/Promote
// -- rather than minting a fresh one, so the id returned in that mutation's
// Applied receipt is the id that actually runs.
//
// It returns a zero carrier when nothing is claimable: an interrupt fence is
// ending a turn, another mutation already holds the active-turn slot or goes
// first, or (a benign race with whatever cleared hasPendingUserSteering's
// answer between the caller's check and this call) no user steering is left
// pending. The caller
// treats every such case the same way -- stand down -- because the steering
// that prompted the wake, if still queued, stays queued for whichever turn runs
// next; nothing is lost by waiting.
//
// It returns a refusal instead when it would have claimed on a poisoned
// transcript. That refusal is decided on the same generation the claim acts on
// (inside the mutate below), so a poisoning or a Stop that lands after the
// caller decided the steer was runnable cannot hand the steer to a turn the
// transcript cannot record.
func (s *Session) claimSteeringCarrierInput() (queuedInput, error) {
	release, admissionErr := s.beginRetirementMutation("input")
	if admissionErr != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("steering carrier admission failed: %v", admissionErr)})
		return queuedInput{}, nil
	}
	defer release()
	if err := s.ensureClientMutationStore(); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("open client mutation store: %v", err)})
		return queuedInput{}, nil
	}
	// Eligibility is decided on one sample: the store as the serializer holds
	// it, plus the in-flight set taken under s.mu just before -- the serializer
	// never waits on s.mu, and the set changes only on the input goroutine
	// that is calling here.
	steering := s.sampleSteering()
	if s.cfg.testOnly.steeringCarrierClaiming != nil {
		s.cfg.testOnly.steeringCarrierClaiming()
	}
	// The writer is sampled under s.mu here, before the serializer takes
	// clientMutations.mu; the claim reads only the writer's own lock inside, so
	// the serializer never waits on s.mu.
	writer := s.attachedTranscript()
	answerToTurnIDs := s.pendingAnswerTurnIDs()
	askPending := s.HasPendingAsk()
	var carrier queuedInput
	err := s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		if id, turnID := claimableSteeringCarrier(snapshot, steering, askPending); turnID != "" {
			// The refusal is part of the claim decision, on the generation this
			// claim commits against. Returning it from the mutation is what
			// keeps the refusal from committing anything -- a nil return would
			// save the generation the claim then declined to change.
			if refusal := s.refuseOnUnhealthyTranscript(writer); refusal != nil {
				return refusal
			}
			origin := steeringOriginFromJournal(snapshot.Journal, id)
			if steeringAnswersAsk(origin.source(), origin, "") {
				record := snapshot.Journal[id]
				if resolution := record.Preconditions.askResolution(); resolution != nil {
					record.AnswerToTurnIDs = askResolutionTurnIDs(resolution, turnID)
				} else {
					record.AnswerToTurnIDs = appendAnswerTurnIDs(record.AnswerToTurnIDs, answerToTurnIDs...)
				}
				snapshot.Journal[id] = record
			}
			snapshot.ActiveTurnID = turnID
			carrier = queuedInput{ClientMutationID: id, StableTurnID: turnID, SteeringCarrier: true}
		}
		return nil
	})
	// A refusal is the transcript's, not the store's: distinguish it from a
	// claim write that failed, which parks the steer with a warning instead.
	if transcriptRefusedClaim(err) {
		return queuedInput{}, err
	}
	if err != nil {
		// A refused write parks the steer the way a refused append does: it
		// stays accepted and queued, runnable (hasRunnableUserSteering keeps
		// the session from resting), and the session's retry of the disk
		// claims it again. A closed rail or an occupied slot returns nil
		// above.
		s.emit(events.WarningData{Message: fmt.Sprintf("claim steering carrier turn failed: %v; the steering stays queued", err)})
		// Only a steer the claim would have taken waits for the disk.
		if carrier.SteeringCarrier {
			s.parkSteeringForDisk()
		} else {
			s.parkSteering()
		}
		return queuedInput{}, nil
	}
	return carrier, nil
}

// steeringCarrierRailOpen reports whether the steering rail is open to a claim
// at all, before asking whether any steer is ready to use it.
//
// A Stop parks pending user steering until the user asks for something to run,
// the same way QueueHeld parks the input queue. Claiming the steering carrier
// while it is parked would hand the steer to a turn the Stop just ended, so it
// is refused -- mirroring popQueueHead's QueueHeld gate (issue #174). The steer
// stays in PendingExecutions/SteeringOrder; nothing moves, so its causal
// provenance is never at risk (issue #146, Option C).
func steeringCarrierRailOpen(snapshot *clientMutationSnapshot) bool {
	return snapshot.InterruptFence == nil && !snapshot.SteeringHeld && activeSlotFree(snapshot)
}

// activeSlotFree reports whether no turn holds the active slot. A start
// accepted into a free slot names it before it runs, which holds nothing: the
// order of acceptance says what runs first.
func activeSlotFree(snapshot *clientMutationSnapshot) bool {
	if snapshot.ActiveTurnID == "" {
		return true
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.Method == clientMutationMethodStart && pending.TurnID == snapshot.ActiveTurnID {
			return pending.ExecutionState == "accepted"
		}
	}
	return false
}

// claimableSteeringCarrier names the first eligible pending steer and the
// reserved turn it already owns, or "" when no steer is ready to carry one: the
// rail is closed, or a waiting start goes first and carries the steering in its
// own turn. The claim above walks the order once through this; nothing else
// decides carrier eligibility, so a caller cannot ask a different question of
// the same order.
//
// steering.inFlight holds the steers a turn popped and is appending, and those
// whose append landed and whose incorporation write the store refused: accepted
// in the store and absent from the queue. A carrier claimed for one would drain
// nothing of its own, so it is not eligible.
//
// A carrier enters as user input, which a pending ask_user question accepts.
// While askPending, another session's message is therefore not eligible: it
// waits for the turn that carries the user's answer.
func claimableSteeringCarrier(snapshot *clientMutationSnapshot, steering steeringSample, askPending bool) (clientMutationID, turnID string) {
	if !steeringCarrierRailOpen(snapshot) {
		return "", ""
	}
	for _, pending := range snapshot.PendingExecutions {
		if !steering.noStartRunner && isClaimableStartPending(pending) && !startParked(snapshot, pending) && !steeringWaitsAheadOfStart(snapshot, steering, pending) {
			return "", ""
		}
	}
	for _, id := range snapshot.SteeringOrder {
		pending, exists := snapshot.PendingExecutions[id]
		if !exists || pending.ExecutionState != "accepted" || pending.TurnID == "" {
			continue
		}
		if _, ok := steering.inFlight[id]; ok {
			continue
		}
		if askPending && pending.Method == clientMutationMethodSessionMessage {
			continue
		}
		return id, pending.TurnID
	}
	if len(snapshot.DaemonSteering) > 0 {
		entry := snapshot.DaemonSteering[0]
		if entry.TurnID != "" {
			return entry.ID, entry.TurnID
		}
	}
	return "", ""
}

// carrierSteerOutcome is the carrier's own question after it drained: what
// became of the steer it was claimed for?
type carrierSteerOutcome int

const (
	// carrierSteerDelivered: the transcript holds the steering turn -- the
	// store marked it, or the mark is the only thing missing -- and the model
	// reads it on this turn's request.
	carrierSteerDelivered carrierSteerOutcome = iota
	// carrierSteerUndelivered: the append failed and the steer is back in the
	// queue, accepted.
	carrierSteerUndelivered
	// carrierSteerFailed: the steer's skill selection could not be prepared;
	// the failure is recorded and announced, and there is nothing to carry.
	carrierSteerFailed
)

func (s *Session) carrierSteerOutcome(identity queuedClientMutationIdentity) carrierSteerOutcome {
	if identity.ClientMutationID == "" || s.clientMutations == nil {
		return carrierSteerDelivered
	}
	snapshot := s.clientMutations.committed()
	s.mu.Lock()
	recorded, inFlight := s.steeringInFlight[identity.ClientMutationID]
	s.mu.Unlock()
	if recorded == "failed" || snapshot.Journal[identity.ClientMutationID].ExecutionState == "failed" {
		return carrierSteerFailed
	}
	if _, pending := snapshot.PendingExecutions[identity.ClientMutationID]; pending && (!inFlight || recorded == "") {
		return carrierSteerUndelivered
	}
	return carrierSteerDelivered
}

// markSteeringCarrierStoodDown records that the carrier turn named turnID
// stood down without running a model turn, so ProcessPendingUserInput can
// report ran=false truthfully instead of claiming it ran a turn that never
// started (issue #185 item 3).
func (s *Session) markSteeringCarrierStoodDown(turnID string) {
	if turnID == "" {
		return
	}
	s.mu.Lock()
	if s.steeringCarrierStoodDowns == nil {
		s.steeringCarrierStoodDowns = map[string]struct{}{}
	}
	s.steeringCarrierStoodDowns[turnID] = struct{}{}
	s.mu.Unlock()
}

// steeringCarrierStoodDown reports whether the carrier turn named turnID stood
// down. Keyed by turn id so a stand-down of a different carrier drained in the
// same input cannot false-positive on this one, and stored as a set so an
// earlier stand-down is not erased by a later one (RoboRev #3437). The caller
// resets the set at the start of the next carrier run.
func (s *Session) steeringCarrierStoodDown(turnID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, stoodDown := s.steeringCarrierStoodDowns[turnID]
	return turnID != "" && stoodDown
}

// resetSteeringCarrierStoodDown empties the stand-down set so it never grows
// past the one ProcessPendingUserInput call that observes it.
func (s *Session) resetSteeringCarrierStoodDown() {
	s.mu.Lock()
	s.steeringCarrierStoodDowns = nil
	s.mu.Unlock()
}

func rejectClientMutation(record *clientMutationRecord, err error) {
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
	record.OperationState = clientMutationOperationRejected
	record.ExecutionState = "rejected"
	record.ProjectionState = appwire.MutationProjectionRemoved
	record.Payload = nil
	record.Rejection = &clientMutationRejection{
		Code:    wireErr.Code,
		Message: wireErr.Message,
		Data:    data,
	}
}

func clientMutationRejectionError(record clientMutationRecord) error {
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
	// recorded rejection forever. The write-site stamp in
	// rejectClientMutation stays as belt-and-braces; both write the same
	// constant.
	data.Cause = appwire.JournaledRejectionCause
	return appwire.WireError{
		Code:    record.Rejection.Code,
		Message: record.Rejection.Message,
		Data:    data,
	}
}

func reservedClientMutationTurns(snapshot *clientMutationSnapshot) uint64 {
	var reserved uint64
	for _, reservation := range snapshot.BudgetReservations {
		reserved += reservation.Slots
	}
	return reserved
}

// claimDirectClientMutationTurn takes one turn of the budget for an input that
// comes without a client mutation. userSpeaks says that a person wrote it: like
// an accepted turn/start it ends the wait a Stop began, so what the Stop parked
// goes with this turn or runs after it. A refused prompt releases nothing.
func (s *Session) claimDirectClientMutationTurn(acceptedTurnsFloor uint64, userSpeaks bool) error {
	if err := s.ensureClientMutationStore(); err != nil {
		return err
	}
	released := false
	err := s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		if snapshot.AcceptedTurns < acceptedTurnsFloor {
			snapshot.AcceptedTurns = acceptedTurnsFloor
		}
		if s.cfg.MaxTurns > 0 && snapshot.AcceptedTurns+reservedClientMutationTurns(snapshot) >= uint64(s.cfg.MaxTurns) {
			return &budgetExhaustionError{
				Budget:    exhaustedBudgetTurns,
				Limit:     s.cfg.MaxTurns,
				Resumable: false,
			}
		}
		snapshot.AcceptedTurns++
		if userSpeaks && (snapshot.QueueHeld || snapshot.SteeringHeld) {
			snapshot.QueueHeld = false
			snapshot.SteeringHeld = false
			released = true
		}
		return nil
	})
	if err == nil && released {
		s.unparkRootDelegateAttention()
	}
	return err
}

// returnClaimedDirectClientMutationTurn gives back the one turn a direct input's
// claim took. A claim is a unit and a release returns that unit, whoever else
// claimed in between: measuring against the returning caller's own floor instead
// makes the outcome depend on the order two failed inputs unwind in, and the
// order that loses leaves a turn nobody is using counted against MaxTurns for
// the rest of the session. The caller's failure path runs once per claim
// (session_lifecycle.go's environment-append failure branch), and the zero guard
// is the same one returnClaimedClientMutationStart keeps for the queued claims.
func (s *Session) returnClaimedDirectClientMutationTurn() error {
	return s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		if snapshot.AcceptedTurns > 0 {
			snapshot.AcceptedTurns--
		}
		return nil
	})
}

func queueResponseFromRecord(threadID string, record clientMutationRecord, disposition appwire.MutationDisposition) (appwire.TurnQueueResponse, error) {
	var response appwire.TurnQueueResponse
	if len(record.Result) != 0 {
		if err := json.Unmarshal(record.Result, &response); err != nil {
			return appwire.TurnQueueResponse{}, fmt.Errorf("decode queue mutation result: %w", err)
		}
	}
	response.Receipt.ClientMutationID = record.ClientMutationID
	response.Receipt.Disposition = disposition
	response.Receipt.ThreadID = threadID
	response.Receipt.QueueEntryIDs = append([]string(nil), record.StableQueueEntryIDs...)
	response.Receipt.ProjectionState = record.ProjectionState
	return response, nil
}

// reflectDurableInputQueue publishes the durable queue's current state as a
// QUEUE_CHANGED event. consumedClientMutationIDs names entries a caller's own
// transition just consumed (a drain folding the queue into steering) so the
// push carries that one-shot fact alongside the durable snapshot; every other
// caller passes none, and the field is absent on the wire (issue #1704).
func (s *Session) reflectDurableInputQueue(consumedClientMutationIDs ...string) {
	s.queueEventsMu.Lock()
	defer s.queueEventsMu.Unlock()
	snapshot := s.clientMutations.committed()
	if snapshot.QueueRevision < s.publishedQueueRevision {
		return
	}
	s.publishedQueueRevision = snapshot.QueueRevision
	queue := make([]queuedInput, 0, len(snapshot.InputQueue))
	for _, entry := range snapshot.InputQueue {
		queue = append(queue, queuedInputFromClientMutation(entry))
	}
	s.mu.Lock()
	s.inputQueue = queue
	data := s.queueChangedDataLocked()
	data.Revision = snapshot.QueueRevision
	data.ClientMutationIDs = clientMutationQueueClientMutationIDs(snapshot.InputQueue)
	s.mu.Unlock()
	data.ConsumedClientMutationIDs = consumedClientMutationIDs
	s.emit(data)
}

func queuedInputFromClientMutation(entry clientMutationQueueEntry) queuedInput {
	queued := queuedInput{Files: cloneAttachedFiles(entry.Files)}
	queued.ID = entry.ID
	for _, item := range entry.Input {
		switch item.Type {
		case "text":
			queued.VoicePresentation = appwire.CloneVoicePresentation(item.VoicePresentation)
			if len(item.Mentions) > 0 {
				offset := len(utf16.Encode([]rune(queued.Text)))
				for _, mention := range item.Mentions {
					mention.Offset += offset
					queued.Mentions = append(queued.Mentions, mention)
				}
			}
			queued.Text += item.Text
		case "image":
			queued.Images = append(queued.Images, ImageAttachment{MediaType: item.MediaType, Data: append([]byte(nil), item.Data...), Name: item.Name, Marker: attachmentMarker(item.Metadata)})
		case "skill":
			// Canonical identities only: bodies load from the recorded sources
			// at actual consumption, never from the input wire.
			queued.SkillNames = append(queued.SkillNames, item.Name)
		case "command":
			queued.CommandNames = append(queued.CommandNames, item.Name)
		}
	}
	return queued
}

func clientMutationInputWithMentions(text string, images []ImageAttachment, skillNames []string, mentions []appwire.InputMention, commandNames ...[]string) []appwire.InputItem {
	input := make([]appwire.InputItem, 0, 1+len(images)+len(skillNames))
	if text != "" {
		input = append(input, appwire.InputItem{Type: "text", Text: text, Mentions: slices.Clone(mentions)})
	}
	for _, image := range images {
		item := appwire.InputItem{
			Type:      "image",
			MediaType: image.MediaType,
			Data:      append([]byte(nil), image.Data...),
			Name:      image.Name,
		}
		if image.Marker > 0 {
			item.Metadata = map[string]string{"marker": strconv.Itoa(image.Marker)}
		}
		input = append(input, item)
	}
	for _, name := range skillNames {
		input = append(input, appwire.InputItem{Type: "skill", Name: name})
	}
	for _, names := range commandNames {
		for _, name := range names {
			input = append(input, appwire.InputItem{Type: "command", Name: name})
		}
	}
	return input
}

// AcceptClientMutationSteer durably accepts or replays one client-authored
// steering input.
func (s *Session) AcceptClientMutationSteer(params appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
	return s.AcceptClientMutationSteerAs(params, schema.SessionActor{Kind: "human"})
}

// AcceptClientMutationSteerAs accepts or replays steering attributed to actor.
func (s *Session) AcceptClientMutationSteerAs(params appwire.TurnSteerParams, actor schema.SessionActor) (appwire.TurnSteerResponse, error) {
	var response appwire.TurnSteerResponse
	lookup, err := s.acceptClientMutation(clientMutationSpec{
		actor:         actor,
		method:        clientMutationMethodSteer,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: clientMutationPreconditions{ExpectedAskRevision: params.ExpectedAskRevision, ExpectedAskBootGeneration: params.ExpectedAskBootGeneration},
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return prepareSteerInput(snapshot, record, &params)
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applySteerInput(s.ID(), snapshot, record, &params, &response)
	})
	if err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	// Only a FRESH application unparks: replay re-runs no accept callback, so
	// it releases no hold, and a Stop that landed after the original steer
	// must keep the attention rail silent. A fresh steer is a re-engagement
	// like turn/start, so the deferred root attention re-arms with it
	// (lifecycle ruling 2026-11-09, issue #191).
	if lookup.Disposition != clientMutationDispositionReplayed {
		s.unparkRootDelegateAttention()
	}
	if lookup.Disposition == clientMutationDispositionReplayed {
		var replayed appwire.TurnSteerResponse
		if err := replayClientMutation(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		// A retry of a steer that was accepted but never delivered -- the
		// process died between the commit and the wake -- must still provoke
		// delivery. Replay is idempotent in the store; the wake is what makes
		// it idempotent in effect.
		s.wakeForPendingSteering()
		return replayed, nil
	}
	s.reflectDurableClientSteering()
	// A model call waiting out a usage limit tries once more, carrying the
	// steer: the user may know the quota came back.
	s.wakeQuotaWaitForSteer()
	s.wakeForPendingSteering()
	return response, nil
}

// wakeForPendingSteering asks the session to run a turn when steering is
// waiting and nothing is going to pick it up on its own.
//
// Accepting a steer is only half of landing it: steering sitting in a queue
// nobody drains is lost more quietly than the rejection it replaced. The kick
// is unconditional rather than gated on "is a turn running", because that gate
// loses a race it cannot win -- a turn can pass its final steering drain and
// still own the turn id, so a steer arriving in that window would be skipped
// here and then never looked at again.
//
// An unneeded kick is cheap and safe: the wake finds nothing to deliver and
// no-ops, repeated kicks coalesce into one parked send, and a wake that cannot
// name its turn stands down rather than running unaddressable.
func (s *Session) wakeForPendingSteering() {
	// A Stop parks pending user steering behind the SteeringHeld gate (issue
	// #174). Waking here would restart the session and deliver the steer to the
	// model anyway -- exactly the open steering rail the gate exists to close.
	// The steer stays parked in PendingExecutions/SteeringOrder until a
	// user-initiated run trigger clears the gate, so its causal provenance is
	// never at risk (issue #146, Option C — park in place).
	//
	// Only the user's own steering provokes a turn. Daemon-authored steering --
	// the current-task reminder, hook context, a transcript pointer -- is
	// context for whatever turn runs next, and the round loop drains it into
	// that turn. Waking for it would start a turn before the user has said
	// anything, which is both a turn nobody asked for and a turn that can hold
	// the session's turn identity when the opening turn/start arrives.
	s.reconcileRecordedSteering()
	if !s.hasRunnableUserSteering() {
		return
	}
	s.wakePendingUserInput()
}

// wakeForPendingQueuedInput is wakeForPendingSteering's counterpart for
// turn/queue. Control is session-scoped, so a queue is accepted with no turn
// running -- and an idle session is parked awaiting input, so nothing runs what
// was just accepted unless it is asked to.
//
// It is unconditional on turn state for the same reason steering's is: a turn
// can pass its final queue check and still own the turn id, so gating on "is a
// turn running" would skip exactly the arrival that needs the kick. An unneeded
// wake is cheap -- it finds nothing runnable and no-ops, and repeated wakes
// coalesce into one parked send.
func (s *Session) wakeForPendingQueuedInput() {
	if s.queueDepth() == 0 {
		return
	}
	s.wakePendingUserInput()
}

// AcceptClientMutationDrainAsSteer durably accepts or replays one queued-
// input drain into steering.
func (s *Session) AcceptClientMutationDrainAsSteer(params appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
	return s.AcceptClientMutationDrainAsSteerAs(params, schema.SessionActor{Kind: "human"})
}

// AcceptClientMutationDrainAsSteerAs accepts or replays drain-and-steer attributed to actor.
func (s *Session) AcceptClientMutationDrainAsSteerAs(params appwire.TurnDrainAsSteerParams, actor schema.SessionActor) (appwire.TurnDrainAsSteerResponse, error) {
	var response appwire.TurnDrainAsSteerResponse
	var consumedClientMutationIDs []string
	lookup, err := s.acceptClientMutation(clientMutationSpec{
		actor:         actor,
		method:        clientMutationMethodDrain,
		id:            params.ClientMutationID,
		payload:       &params,
		input:         &params.Input,
		preconditions: clientMutationPreconditions{ExpectedQueueRevision: &params.ExpectedQueueRevision},
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return prepareDrainAsSteerInput(snapshot, record, &params)
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applyDrainAsSteerInput(s.ID(), snapshot, record, &params, &response, &consumedClientMutationIDs)
	})
	if err != nil {
		return appwire.TurnDrainAsSteerResponse{}, err
	}
	if lookup.Disposition != clientMutationDispositionReplayed && lookup.Record.OperationState == clientMutationOperationTerminal {
		return response, nil // Its messages left the queue before it came.
	}
	// Only a FRESH application unparks (see the queue accept's note).
	if lookup.Disposition != clientMutationDispositionReplayed {
		s.unparkRootDelegateAttention()
	}
	if lookup.Disposition == clientMutationDispositionReplayed {
		var replayed appwire.TurnDrainAsSteerResponse
		if err := replayClientMutation(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		// A retry of steering that was accepted but never delivered must still
		// provoke delivery; replay is idempotent in the store and useless to the
		// user without the wake.
		s.wakeForPendingSteering()
		return replayed, nil
	}
	s.reflectDurableInputQueue(consumedClientMutationIDs...)
	s.reflectDurableClientSteering()
	// The drained messages are steering now: a waiting call carries them in
	// one more try, as it does a steer.
	s.wakeQuotaWaitForSteer()
	s.wakeForPendingSteering()
	return response, nil
}

func combineClientMutationInputs(entries []clientMutationQueueEntry, extra []appwire.InputItem) []appwire.InputItem {
	input, _ := combineClientMutationInputsWithFiles(entries, extra, nil)
	return input
}

var attachedRefPattern = regexp.MustCompile(`\(attached (image|file) ([1-9][0-9]*)([:)])`)

type markerKey struct {
	kind   string
	marker int
}

// combineClientMutationInputsWithFiles folds FIFO-ordered queued entries and an
// optional extra draft into one steering input and attachment list. When two
// folded drafts used the same attachment marker number, the later draft's
// colliding markers are renumbered to distinct monotonic numbers across its
// prose references, pending input items, and durable schema.AttachedFile
// descriptors while preserving UTF-16 mention offsets.
func combineClientMutationInputsWithFiles(entries []clientMutationQueueEntry, extra []appwire.InputItem, extraFiles []schema.AttachedFile) ([]appwire.InputItem, []schema.AttachedFile) {
	texts := make([]string, 0, len(entries)+1)
	var images []ImageAttachment
	var skillNames []string
	var commandNames []string
	var mentions []appwire.InputMention
	var fileItems []appwire.InputItem
	var combinedFiles []schema.AttachedFile
	var textOffset int
	usedMarkers := make(map[int]bool)
	maxMarker := 0

	allocMarker := func(current int) int {
		if current <= 0 {
			return 0
		}
		if !usedMarkers[current] {
			usedMarkers[current] = true
			if current > maxMarker {
				maxMarker = current
			}
			return current
		}
		next := maxMarker + 1
		for usedMarkers[next] {
			next++
		}
		usedMarkers[next] = true
		maxMarker = next
		return next
	}

	appendSegment := func(queued queuedInput, segmentFiles []schema.AttachedFile, segmentFileItems []appwire.InputItem) {
		remap := make(map[markerKey]int)

		// Assign distinct markers to this segment's images first.
		for i := range queued.Images {
			oldM := queued.Images[i].Marker
			if oldM > 0 {
				newM := allocMarker(oldM)
				if newM != oldM {
					remap[markerKey{kind: "image", marker: oldM}] = newM
					queued.Images[i].Marker = newM
				}
			}
		}

		// Assign distinct markers to this segment's files, keeping durable
		// schema.AttachedFile descriptors and pending {type:"file"} items paired.
		filesOut := cloneAttachedFiles(segmentFiles)
		itemsOut := make([]appwire.InputItem, len(segmentFileItems))
		copy(itemsOut, segmentFileItems)
		count := max(len(filesOut), len(itemsOut))
		for i := range count {
			oldM := 0
			if i < len(filesOut) {
				oldM = filesOut[i].Marker
			}
			if oldM == 0 && i < len(itemsOut) {
				oldM = attachmentMarker(itemsOut[i].Metadata)
			}
			if oldM <= 0 {
				continue
			}
			newM := allocMarker(oldM)
			if newM != oldM {
				remap[markerKey{kind: "file", marker: oldM}] = newM
				if i < len(filesOut) {
					filesOut[i].Marker = newM
				}
				if i < len(itemsOut) {
					meta := maps.Clone(itemsOut[i].Metadata)
					if meta == nil {
						meta = make(map[string]string, 1)
					}
					meta["marker"] = strconv.Itoa(newM)
					itemsOut[i].Metadata = meta
				}
			}
		}

		if len(remap) > 0 && queued.Text != "" {
			queued.Text, queued.Mentions = rewriteAttachedMarkersInText(queued.Text, queued.Mentions, remap)
		}

		if strings.TrimSpace(queued.Text) != "" {
			if len(texts) > 0 {
				textOffset += 2 // The retained text entries are joined by "\n\n".
			}
			for _, mention := range queued.Mentions {
				mention.Offset += textOffset
				mentions = append(mentions, mention)
			}
			texts = append(texts, queued.Text)
			textOffset += len(utf16.Encode([]rune(queued.Text)))
		}
		images = append(images, queued.Images...)
		skillNames = append(skillNames, queued.SkillNames...)
		commandNames = append(commandNames, queued.CommandNames...)
		combinedFiles = append(combinedFiles, filesOut...)
		fileItems = append(fileItems, itemsOut...)
	}

	for _, entry := range entries {
		appendSegment(queuedInputFromClientMutation(entry), entry.Files, clientMutationFileInputItems(entry.Files))
	}
	if len(extra) > 0 {
		appendSegment(queuedInputFromClientMutation(clientMutationQueueEntry{Input: extra}), extraFiles, sanitizedFileInputItems(extra))
	}
	input := clientMutationInputWithMentions(strings.Join(texts, "\n\n"), images, skillNames, mentions, commandNames)
	return append(input, fileItems...), combinedFiles
}

// rewriteAttachedMarkersInText rewrites every "(attached <kind> <old>:" or
// "(attached <kind> <old>)" span whose (kind, old) is in remap in one left-to-
// right pass and shifts UTF-16 mention offsets past each changed span.
func rewriteAttachedMarkersInText(text string, mentions []appwire.InputMention, remap map[markerKey]int) (string, []appwire.InputMention) {
	matches := attachedRefPattern.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, mentions
	}
	outMentions := slices.Clone(mentions)
	var b strings.Builder
	b.Grow(len(text))
	lastByte := 0
	deltaUTF16 := 0
	for _, loc := range matches {
		kind := text[loc[2]:loc[3]]
		oldStr := text[loc[4]:loc[5]]
		oldNum, err := strconv.Atoi(oldStr)
		if err != nil {
			continue
		}
		newNum, ok := remap[markerKey{kind: kind, marker: oldNum}]
		if !ok {
			continue
		}
		newStr := strconv.Itoa(newNum)
		b.WriteString(text[lastByte:loc[4]])
		b.WriteString(newStr)
		lastByte = loc[5]

		diff := len(utf16.Encode([]rune(newStr))) - len(utf16.Encode([]rune(oldStr)))
		if diff != 0 && len(outMentions) > 0 {
			// Mentions sit in original UTF-16 coordinates; compare against the
			// end of the original marker digits before accumulating deltaUTF16.
			spanEndOrigUTF16 := len(utf16.Encode([]rune(text[:loc[5]])))
			for i := range outMentions {
				if mentions[i].Offset >= spanEndOrigUTF16 {
					outMentions[i].Offset += diff
				}
			}
			deltaUTF16 += diff
		}
	}
	_ = deltaUTF16
	if lastByte == 0 {
		return text, mentions
	}
	b.WriteString(text[lastByte:])
	return b.String(), outMentions
}

// clientMutationFileInputItems describes the given attachments as the
// {type:"file"} items a stored pending input carries: name, media type, and
// marker only, never bytes. The projection states each attachment's size,
// serving-host path, and content hash from the durable record.
func clientMutationFileInputItems(files []schema.AttachedFile) []appwire.InputItem {
	if len(files) == 0 {
		return nil
	}
	items := make([]appwire.InputItem, 0, len(files))
	for _, file := range files {
		item := appwire.InputItem{Type: "file", Name: file.Name, MediaType: file.MediaType}
		if file.Marker > 0 {
			item.Metadata = map[string]string{"marker": strconv.Itoa(file.Marker)}
		}
		items = append(items, item)
	}
	return items
}

// pendingFileInputMetadata states each durable attachment's staged byte size,
// serving-host path (its existing attachment reference), and content hash on
// the pending {type:"file"} item that describes it. A client's own wire input
// drops size and local identity, so a projection echoing that input would
// leave another client's pending chip without the identity needed to fetch
// its bytes on demand. Items and attachments pair in the order they were
// staged.
func pendingFileInputMetadata(input []appwire.InputItem, files []schema.AttachedFile) {
	next := 0
	for i := range input {
		if input[i].Type != "file" {
			continue
		}
		if next == len(files) {
			break
		}
		file := files[next]
		if file.Path != "" {
			input[i].Path = file.Path
		}
		if input[i].Metadata == nil {
			input[i].Metadata = make(map[string]string, 3)
		}
		input[i].Metadata["size"] = strconv.FormatInt(file.Size, 10)
		if file.SHA != "" {
			input[i].Metadata["sha"] = file.SHA
		}
		next++
	}
}

// sanitizedFileInputItems returns copies of the {type:"file"} items in input
// with the byte and path fields cleared, so an input rebuilt from a canonical
// payload still names its attachments without carrying their bytes.
func sanitizedFileInputItems(input []appwire.InputItem) []appwire.InputItem {
	var items []appwire.InputItem
	for _, item := range input {
		if item.Type != "file" {
			continue
		}
		item.Data = nil
		item.Path = ""
		items = append(items, item)
	}
	return items
}

// userInputFilesFromAttachments converts recorded attachments into the
// UserInputFile payload shape, returning nil when there are none.
func userInputFilesFromAttachments(files []schema.AttachedFile) []events.UserInputFile {
	if len(files) == 0 {
		return nil
	}
	out := make([]events.UserInputFile, 0, len(files))
	for _, file := range files {
		out = append(out, events.UserInputFile{
			Name:      file.Name,
			MediaType: file.MediaType,
			Size:      file.Size,
			SHA:       file.SHA,
			Path:      file.Path,
			Marker:    file.Marker,
		})
	}
	return out
}

// AcceptClientMutationPromoteQueuedAsSteer durably accepts or replays one
// queued-input promotion into steering.
func (s *Session) AcceptClientMutationPromoteQueuedAsSteer(params appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	return s.AcceptClientMutationPromoteQueuedAsSteerAs(params, schema.SessionActor{Kind: "human"})
}

// AcceptClientMutationPromoteQueuedAsSteerAs accepts or replays promotion attributed to actor.
func (s *Session) AcceptClientMutationPromoteQueuedAsSteerAs(params appwire.TurnPromoteQueuedAsSteerParams, actor schema.SessionActor) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	var response appwire.TurnPromoteQueuedAsSteerResponse
	var consumedClientMutationIDs []string
	lookup, err := s.acceptClientMutation(clientMutationSpec{
		actor:         actor,
		method:        clientMutationMethodPromote,
		id:            params.ClientMutationID,
		payload:       &params,
		preconditions: clientMutationPreconditions{ExpectedEntryID: params.ExpectedEntryID},
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return preparePromoteQueuedInput(snapshot, record, &params)
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applyPromoteQueuedInput(s.ID(), snapshot, record, &params, &response, &consumedClientMutationIDs)
	})
	if err != nil {
		return appwire.TurnPromoteQueuedAsSteerResponse{}, err
	}
	if lookup.Disposition != clientMutationDispositionReplayed && lookup.Record.OperationState == clientMutationOperationTerminal {
		return response, nil // Its messages left the queue before it came.
	}
	// Only a FRESH application unparks (see the queue accept's note).
	if lookup.Disposition != clientMutationDispositionReplayed {
		s.unparkRootDelegateAttention()
	}
	if lookup.Disposition == clientMutationDispositionReplayed {
		var replayed appwire.TurnPromoteQueuedAsSteerResponse
		if err := replayClientMutation(lookup.Record, &replayed, &replayed.Receipt); err != nil {
			return replayed, err
		}
		// A retry of steering that was accepted but never delivered must still
		// provoke delivery; replay is idempotent in the store and useless to the
		// user without the wake.
		s.wakeForPendingSteering()
		return replayed, nil
	}
	s.reflectDurableInputQueue(consumedClientMutationIDs...)
	s.reflectDurableClientSteering()
	// The promoted message is steering now: a waiting call carries it in one
	// more try, as it does a steer.
	s.wakeQuotaWaitForSteer()
	s.wakeForPendingSteering()
	return response, nil
}

// AcceptClientMutationCancelQueued durably accepts or replays one queued-
// input cancellation.
func (s *Session) AcceptClientMutationCancelQueued(params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	var response appwire.TurnCancelQueuedResponse
	var consumedClientMutationIDs []string
	lookup, err := s.acceptClientMutation(clientMutationSpec{
		method:               clientMutationMethodCancel,
		id:                   params.ClientMutationID,
		payload:              &params,
		preconditions:        clientMutationPreconditions{ExpectedEntryID: params.ExpectedEntryID},
		allowDuringInterrupt: true,
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return prepareCancelQueuedInput(snapshot, record, &params)
	}, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		return applyCancelQueuedInput(s.ID(), snapshot, record, &response, &consumedClientMutationIDs)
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
	s.reflectDurableInputQueue(consumedClientMutationIDs...)
	s.wakeForPendingQueuedInput()
	// The cancelled message may have been the one a waiting start stood behind.
	s.wakeRunnableClientMutationStartAfterFence()
	return response, nil
}

func reserveClientMutationTurnID(snapshot *clientMutationSnapshot, record *clientMutationRecord) {
	snapshot.NextTurnSequence++
	record.StableTurnID = appwire.ClientMutationTurnID(snapshot.NextTurnSequence)
}

// releaseHoldsBehindStart lets go of what a Stop parked. The start that ends
// the wait, just accepted, runs ahead of all of it, so the parked messages, steers
// and starts get new places behind it, in the order they had.
func releaseHoldsBehindStart(snapshot *clientMutationSnapshot) {
	var parked []string
	if snapshot.SteeringHeld {
		parked = append(parked, snapshot.SteeringOrder...)
	}
	if snapshot.QueueHeld {
		parked = append(parked, clientMutationQueueClientMutationIDs(snapshot.InputQueue)...)
	}
	for id, pending := range snapshot.PendingExecutions {
		if pending.Method == clientMutationMethodStart && startParked(snapshot, pending) {
			parked = append(parked, id)
		}
	}
	place := func(id string) uint64 {
		sequence, _ := clientMutationStartSequence(snapshot.Journal[id].StableTurnID)
		return sequence
	}
	slices.SortStableFunc(parked, func(a, b string) int { return cmp.Compare(place(a), place(b)) })
	for _, id := range parked {
		record, ok := snapshot.Journal[id]
		if !ok {
			continue
		}
		reserveClientMutationTurnID(snapshot, &record)
		snapshot.Journal[id] = record
		if pending, ok := snapshot.PendingExecutions[id]; ok {
			pending.TurnID = record.StableTurnID
			snapshot.PendingExecutions[id] = pending
		}
		if reservation, ok := snapshot.BudgetReservations[id]; ok && reservation.TurnID != "" {
			reservation.TurnID = record.StableTurnID
			snapshot.BudgetReservations[id] = reservation
		}
	}
	snapshot.QueueHeld = false
	snapshot.SteeringHeld = false
}

// acceptedClientMutationProjection reports the projection state a mutation
// carries the moment it is accepted. Accepted input is durable, but nothing in
// authoritative state describes it until transcript incorporation, so the
// input-bearing methods report pending: a client told `reflected` here would
// drop its optimistic copy while no authoritative item had replaced it.
// Interrupt and cancel are terminal at acceptance -- their whole effect is
// already carried by state the client can read.
//
// This is the only place the method-to-state mapping lives. Call sites pass the
// result rather than repeating the switch.
func acceptedClientMutationProjection(method string) appwire.MutationProjectionState {
	switch method {
	case clientMutationMethodNotesHumanSet, clientMutationMethodSessionMessage, clientMutationMethodStart,
		clientMutationMethodSteer,
		clientMutationMethodQueue,
		clientMutationMethodDrain,
		clientMutationMethodPromote:
		return appwire.MutationProjectionPending
	case clientMutationMethodInterrupt:
		return appwire.MutationProjectionReflected
	case clientMutationMethodCancel:
		return appwire.MutationProjectionRemoved
	default:
		// An unrecognized method has not proven its effect is visible.
		return appwire.MutationProjectionPending
	}
}

func mutationReceipt(
	threadID string,
	record clientMutationRecord,
	disposition appwire.MutationDisposition,
	projectionState appwire.MutationProjectionState,
) appwire.MutationReceipt {
	turnID := record.StableTurnID
	if record.Method == clientMutationMethodQueue && record.ExecutionState == "accepted" {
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

func applyClientMutationRecord(
	record *clientMutationRecord,
	result json.RawMessage,
	projectionState appwire.MutationProjectionState,
) {
	record.OperationState = clientMutationOperationApplied
	record.ExecutionState = "accepted"
	record.ProjectionState = projectionState
	record.Result = append(json.RawMessage(nil), result...)
}

func addPendingSteering(snapshot *clientMutationSnapshot, record *clientMutationRecord, input []appwire.InputItem) {
	addPendingSteeringAs(snapshot, record, input, record.Actor)
}

func addPendingSteeringAs(snapshot *clientMutationSnapshot, record *clientMutationRecord, input []appwire.InputItem, actor schema.SessionActor) {
	snapshot.PendingExecutions[record.ClientMutationID] = appwire.PendingMutation{
		Actor:            wireSessionActor(actor),
		ClientMutationID: record.ClientMutationID,
		Method:           record.Method,
		Input:            cloneClientMutationInput(input),
		ExecutionState:   "accepted",
		TurnID:           record.StableTurnID,
		QueueEntryIDs:    slices.Clone(record.StableQueueEntryIDs),
		ProjectionState:  acceptedClientMutationProjection(record.Method),
	}
	snapshot.SteeringOrder = append(snapshot.SteeringOrder, record.ClientMutationID)
}

// replayClientMutation decodes the journaled response of a retried mutation
// and reports it as replayed. receipt points into response.
func replayClientMutation(record clientMutationRecord, response any, receipt *appwire.MutationReceipt) error {
	if err := replayClientMutationResult(record, response); err != nil {
		return err
	}
	receipt.Disposition = appwire.MutationDispositionReplayed
	receipt.ProjectionState = record.ProjectionState
	return nil
}

func replayClientMutationResult(record clientMutationRecord, response any) error {
	if len(record.Result) == 0 {
		return appwire.InternalError("client mutation result is missing")
	}
	if err := json.Unmarshal(record.Result, response); err != nil {
		return fmt.Errorf("decode client mutation result: %w", err)
	}
	return nil
}

func clientMutationQueueIDs(entries []clientMutationQueueEntry) []string {
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = entry.ID
	}
	return ids
}

// clientMutationQueueClientMutationIDs is clientMutationQueueIDs' counterpart
// for the CLIENT's own identity on each entry (ClientMutationID), rather than
// the daemon-minted stable queue-entry id: it names entries by the identity a
// client's own optimistic record was enqueued under.
func clientMutationQueueClientMutationIDs(entries []clientMutationQueueEntry) []string {
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = entry.ClientMutationID
	}
	return ids
}

func removeQueuedMutationSource(snapshot *clientMutationSnapshot, entry clientMutationQueueEntry, executionState string) {
	delete(snapshot.BudgetReservations, entry.ClientMutationID)
	record, ok := snapshot.Journal[entry.ClientMutationID]
	if !ok {
		return
	}
	record.OperationState = clientMutationOperationTerminal
	record.ExecutionState = executionState
	record.ProjectionState = appwire.MutationProjectionRemoved
	record.Payload = nil
	// No turn ran it, so the one it reserved names nothing.
	record.StableTurnID = ""
	snapshot.Journal[entry.ClientMutationID] = record
}

func clientMutationQueueEntryReserved(snapshot *clientMutationSnapshot, entryID string) bool {
	for _, record := range snapshot.Journal {
		if record.OperationState != clientMutationOperationInFlight || record.reservationReleased {
			continue
		}
		if slices.Contains(record.StableQueueEntryIDs, entryID) {
			return true
		}
	}
	return false
}

// settleDeadReservations decides the in-flight records that nobody carries out:
// the process that reserved them is gone, or they ended without their effect.
// owners holds the attempts that still run. No retry has to come. A cancel is
// carried out, because the person removed its message; a retry that does come is
// a replay. Every other record lets go of what it reserved but keeps the ids, so
// a retry acts on the same messages or is refused.
func settleDeadReservations(snapshot *clientMutationSnapshot, sessionID string, owners map[string]clientMutationOwner) error {
	for id, record := range snapshot.Journal {
		if _, owned := owners[id]; owned || record.OperationState != clientMutationOperationInFlight {
			continue
		}
		if record.Method == clientMutationMethodCancel && len(record.StableQueueEntryIDs) != 0 {
			var response appwire.TurnCancelQueuedResponse
			if err := applyCancelQueuedInput(sessionID, snapshot, &record, &response, nil); err != nil {
				return fmt.Errorf("carry out queue cancellation %q: %w", id, err)
			}
		} else {
			record.reservationReleased = true
		}
		snapshot.Journal[id] = record
	}
	return nil
}

// retakeQueueReservation gives a retried record its queue entries back. A drain
// goes on without the ones another mutation reserved in the meantime; a record
// left with none is rejected. Entries that already left the queue are the
// effect's to settle.
func retakeQueueReservation(snapshot *clientMutationSnapshot, record *clientMutationRecord) {
	record.reservationReleased = false
	free := slices.DeleteFunc(slices.Clone(record.StableQueueEntryIDs), func(entryID string) bool {
		return clientMutationQueueEntryReserved(snapshot, entryID)
	})
	switch {
	case len(free) == len(record.StableQueueEntryIDs):
	case len(free) > 0 && record.Method == clientMutationMethodDrain:
		record.StableQueueEntryIDs = free
	default:
		rejectClientMutation(record, appwire.Conflict("queue entry is reserved by another mutation"))
	}
}

func clientMutationQueueEntryIndex(entries []clientMutationQueueEntry, id string) int {
	for i, entry := range entries {
		if entry.ID == id {
			return i
		}
	}
	return -1
}

// takeClientMutationQueueEntries splits queue into the entries ids names and
// the rest, both in queue order. An id no entry has is not reported.
func takeClientMutationQueueEntries(queue []clientMutationQueueEntry, ids []string) (selected, remaining []clientMutationQueueEntry) {
	remaining = make([]clientMutationQueueEntry, 0, len(queue))
	for _, entry := range queue {
		if slices.Contains(ids, entry.ID) {
			selected = append(selected, entry)
		} else {
			remaining = append(remaining, entry)
		}
	}
	return selected, remaining
}

func (s *Session) reflectDurableClientSteering() {
	s.queueEventsMu.Lock()
	defer s.queueEventsMu.Unlock()
	snapshot := s.clientMutations.committed()
	client := clientSteeringFromSnapshot(snapshot)
	s.mu.Lock()
	daemon := s.steeringQueue[:0]
	for _, entry := range s.steeringQueue {
		if entry.ClientMutationID == "" {
			daemon = append(daemon, entry)
		}
	}
	for _, entry := range client {
		// A steer a turn has popped and is appending is accepted in the store
		// until its incorporation lands; it is not back in the queue.
		if _, inFlight := s.steeringInFlight[entry.ClientMutationID]; !inFlight {
			daemon = append(daemon, entry)
		}
	}
	s.steeringQueue = daemon
	s.mu.Unlock()
}

// snapshotHasPendingUserSteering reports whether the durable store holds user
// steering that could still be delivered -- the steering a Stop has something
// to park. It reads the durable store rather than s.steeringQueue because a
// steer is recorded there first (AcceptClientMutationSteer commits, then reflects)
// and stays there across a restart, which is the delivery this answer governs.
// A steer is pending from its acceptance until its transcript append is
// recorded (finalizeIncorporatedSteering), a turn appending it included: if
// that append fails the steer is still deliverable and still needs parking,
// and if it lands the steer is gone and rule H releases a hold that named it.
func snapshotHasPendingUserSteering(snapshot *clientMutationSnapshot) bool {
	if len(snapshot.DaemonSteering) > 0 {
		return true
	}
	for _, id := range snapshot.SteeringOrder {
		if pending, ok := snapshot.PendingExecutions[id]; ok && pending.ExecutionState == "accepted" {
			return true
		}
	}
	return false
}

// pendingSteeringActor names who wrote a pending steer. Another session's
// message has no actor: its source and frame name the sender.
func pendingSteeringActor(pending appwire.PendingMutation) schema.SessionActor {
	if pending.Method == clientMutationMethodSessionMessage {
		return schema.SessionActor{}
	}
	return schema.SessionActor{Kind: pending.Actor.Kind, ManagerRef: pending.Actor.ManagerRef}
}

func clientSteeringFromSnapshot(snapshot clientMutationSnapshot) []steeringMessage {
	client := make([]steeringMessage, 0, len(snapshot.SteeringOrder))
	for _, id := range snapshot.SteeringOrder {
		pending, ok := snapshot.PendingExecutions[id]
		if !ok || pending.ExecutionState != "accepted" {
			continue
		}
		queued := queuedInputFromClientMutation(clientMutationQueueEntry{Input: pending.Input})
		origin := steeringOriginFromJournal(snapshot.Journal, id)
		client = append(client, steeringMessage{
			VoicePresentation: appwire.CloneVoicePresentation(queued.VoicePresentation),
			Actor:             pendingSteeringActor(pending),
			// A journal written before the write-path strip can carry controls in
			// a note-origin pending text: the rebuilt entry reaches the model and
			// the transcript, so that text is stripped like every other load path,
			// while ordinary steering keeps the bytes the user typed. The record's
			// method decides a kindless record, so a normal steer whose text
			// imitates the note prefix is not mistaken for a note update.
			Text:         rebuiltSteeringText(origin, queued.Text),
			Images:       queued.Images,
			SkillNames:   queued.SkillNames,
			CommandNames: queued.CommandNames,
			Source:       origin.source(),
			Provenance:   peerMessageProvenance(snapshot.Journal[id]),
			// The kind survives the restart because it rode the durable
			// journal record (see SteeringKind on clientMutationRecord),
			// not the reflected in-memory entry. Plain user steering
			// carries no stamp and keeps its empty kind, while a record
			// whose method proves the note write rebuilds with the note
			// kind even though no kind was recorded.
			Kind:             origin.steeringKind(),
			ClientMutationID: id,
			StableTurnID:     pending.TurnID,
			Files:            cloneAttachedFiles(snapshot.Journal[id].Files),
		})
	}
	return client
}

// restoreDurableClientMutationQueues projects the mutation snapshot into the
// runtime queues before a restored Session becomes visible. It emits nothing:
// reconnect projections read the already-restored fields.
func (s *Session) restoreDurableClientMutationQueues() {
	// The turn this process inherited from the durable snapshot, and only when a
	// client turn/start owns it (see the recoveredTurnID field).
	s.recoveredTurnID = s.recoveredStartTurnID()
	incorporated := make(map[string]string, len(s.restoredClientMutationTurns))
	maps.Copy(incorporated, s.restoredClientMutationTurns)
	// steeringOutcome is read from the FULL transcript index
	// (restoredClientMutationItems) and the resumed history both: the history
	// starts at the last compaction, and a steer recorded before it is still
	// recorded.
	steeringOutcome := map[string]string{}
	for id, items := range s.restoredClientMutationItems {
		if outcome := items.steeringOutcome(); outcome != "" {
			steeringOutcome[id] = outcome
		}
	}
	for _, turn := range s.history {
		if turn.ClientMutationID != "" {
			incorporated[turn.ClientMutationID] = turn.StableTurnID
			switch turn.Kind {
			case schema.TurnSteering:
				steeringOutcome[turn.ClientMutationID] = "incorporated"
			case schema.TurnFailure:
				steeringOutcome[turn.ClientMutationID] = "failed"
			}
		}
	}
	if err := s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		if snapshot.AcceptedTurns < uint64(s.turns) {
			snapshot.AcceptedTurns = uint64(s.turns)
		}
		return reconcileClientMutationsWithTranscript(snapshot, incorporated, steeringOutcome)
	}); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("restore client mutations failed: %v", err)})
	}
	snapshot := s.clientMutations.committed()
	s.inputQueue = make([]queuedInput, 0, len(snapshot.InputQueue))
	for _, entry := range snapshot.InputQueue {
		s.inputQueue = append(s.inputQueue, queuedInputFromClientMutation(entry))
	}
	s.publishedQueueRevision = snapshot.QueueRevision
	s.steeringQueue = append(s.steeringQueue, clientSteeringFromSnapshot(snapshot)...)
}

// reconcileClientMutationsWithTranscript settles a snapshot whose process is
// gone against what the transcript holds: an execution it recorded is
// incorporated, and a claim it does not hold never ran and waits again.
// incorporated maps each recorded mutation to its stable turn; steeringOutcome
// holds the terminal state of the recorded steers.
//
// It is a pure function of its arguments. Restore commits its result, and a
// read of a session no daemon runs projects it without saving, so both answer
// the same waiting input.
func reconcileClientMutationsWithTranscript(snapshot *clientMutationSnapshot, incorporated, steeringOutcome map[string]string) error {
	for id, pending := range snapshot.PendingExecutions {
		record := snapshot.Journal[id]
		if pending.ExecutionState == appwire.PendingMutationEnded {
			// It ended; what is left is its record (recordOwedClientInput).
			continue
		}
		if pending.Method != clientMutationMethodQueue && pending.Method != clientMutationMethodStart {
			// Client steering: the table below, not this loop.
			continue
		}
		if stableTurnID, ok := incorporated[id]; ok && stableTurnID == pending.TurnID {
			record.ExecutionState = "incorporated"
			record.ProjectionState = appwire.MutationProjectionReflected
			pending.ExecutionState = "incorporated"
			pending.ProjectionState = appwire.MutationProjectionReflected
			snapshot.PendingExecutions[id] = pending
			snapshot.Journal[id] = record
			continue
		}
		if pending.ExecutionState != "claimed" {
			continue
		}
		if pending.Method == clientMutationMethodQueue {
			if err := returnClaimedQueuedMutation(snapshot, id, pending, &record); err != nil {
				return err
			}
		} else {
			pending.ExecutionState = "accepted"
			snapshot.PendingExecutions[id] = pending
			if snapshot.AcceptedTurns > 0 {
				snapshot.AcceptedTurns--
			}
			snapshot.BudgetReservations[id] = clientMutationBudgetReservation{
				TurnID: pending.TurnID,
				Slots:  1,
			}
		}
		record.ExecutionState = "accepted"
		snapshot.Journal[id] = record
	}
	// Compatibility, and the only such rule: a store written before steers
	// were accepted until recorded can hold a steer the old popSteeringHead
	// marked "claimed". It is accepted again here, so the table below
	// decides it like any other: recorded, it is finalized; unrecorded, it
	// never landed and is queued once.
	for _, id := range snapshot.SteeringOrder {
		if pending, ok := snapshot.PendingExecutions[id]; ok && pending.ExecutionState == "claimed" {
			pending.ExecutionState = "accepted"
			snapshot.PendingExecutions[id] = pending
			record := snapshot.Journal[id]
			record.ExecutionState = "accepted"
			snapshot.Journal[id] = record
		}
	}
	// Client steering: the transcript is the record of delivery. A steer
	// it holds (by id and reserved turn) was delivered by a turn that died
	// before the store's incorporation write and is finalized; one it does
	// not hold is still queued, accepted. A hold naming nothing (a snapshot
	// written before #710 could park steering unconditionally at Stop, and
	// the finalization can retire the last steer a Stop parked) is released
	// by rule H; release only, never arm, since restore is not a Stop
	// (TestRestoredSteeringWakesWhenTheDaemonAttaches).
	reconcileClientSteering(snapshot, func(id string) string {
		if stableTurnID, ok := incorporated[id]; !ok || stableTurnID != snapshot.PendingExecutions[id].TurnID {
			return ""
		}
		// A steer the transcript holds under its reserved turn is
		// recorded whatever the entry's kind; a match never reads as
		// unrecorded.
		if state := steeringOutcome[id]; state != "" {
			return state
		}
		return "incorporated"
	}, false)
	snapshot.QueueRevision++
	return nil
}

// markClaimedUserTranscriptIncorporated records in the store that the
// transcript holds a claimed message. The transcript is what makes it so, so
// the mark holds whether or not the disk saves it: errClientMutationUnsaved
// leaves the message incorporated and the session saving it later.
func (s *Session) markClaimedUserTranscriptIncorporated(clientMutationID string) error {
	if clientMutationID == "" {
		return nil
	}
	err := s.clientMutations.mutateSettled(func(snapshot *clientMutationSnapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok {
			return nil
		}
		if pending.Method != clientMutationMethodQueue && pending.Method != clientMutationMethodStart {
			return fmt.Errorf("client mutation %q is %q, want user input", clientMutationID, pending.Method)
		}
		record, ok := snapshot.Journal[clientMutationID]
		if !ok {
			return fmt.Errorf("claimed client mutation %q has no journal record", clientMutationID)
		}
		record.ExecutionState = "incorporated"
		record.ProjectionState = appwire.MutationProjectionReflected
		pending.ExecutionState = "incorporated"
		pending.ProjectionState = appwire.MutationProjectionReflected
		snapshot.Journal[clientMutationID] = record
		snapshot.PendingExecutions[clientMutationID] = pending
		return nil
	})
	if errors.Is(err, errClientMutationUnsaved) {
		s.waitForDisk()
	}
	return err
}

func (s *Session) clientMutationUserTranscriptIncorporated(clientMutationID, stableTurnID string) bool {
	if clientMutationID == "" || s.clientMutations == nil {
		return false
	}
	pending, ok := s.clientMutations.committed().PendingExecutions[clientMutationID]
	return ok &&
		(pending.Method == clientMutationMethodQueue || pending.Method == clientMutationMethodStart) &&
		pending.ExecutionState == "incorporated" &&
		pending.TurnID == stableTurnID
}

// clientMutationTranscriptHolds reports whether this session's history already
// holds a turn for this client mutation and stable turn id. It is not the store's
// incorporation mark: the user-input turn is written to the transcript before
// that mark is stored, so a mark that failed leaves an execution the store still
// calls "claimed" whose turn is already on disk. Requeueing that one appends and
// processes the message twice.
func (s *Session) clientMutationTranscriptHolds(clientMutationID, stableTurnID string) bool {
	items := s.clientMutationTranscriptItems(clientMutationID, stableTurnID)
	return items.User || items.Failure
}

// claimedInputRecordedInTranscript samples which of this session's claimed starts
// and queue entries the transcript already holds, keyed by client mutation id.
//
// Callers MUST take this before they enter the store serializer: the transcript
// scan takes Session.mu, and the serializer never waits on it. It is the same
// shape as recordedSteeringAwaitingMark, which exists for the same reason.
func (s *Session) claimedInputRecordedInTranscript() map[string]bool {
	if s == nil || s.clientMutations == nil {
		return nil
	}
	var recorded map[string]bool
	for id, pending := range s.clientMutations.committed().PendingExecutions {
		if pending.Method != clientMutationMethodQueue && pending.Method != clientMutationMethodStart ||
			pending.ExecutionState != "claimed" {
			continue
		}
		if s.clientMutationTranscriptHolds(id, pending.TurnID) {
			if recorded == nil {
				recorded = make(map[string]bool)
			}
			recorded[id] = true
		}
	}
	return recorded
}

func (s *Session) beginClientMutationFailure(clientMutationID string, cause error) error {
	return s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok || (pending.Method != clientMutationMethodStart && pending.Method != clientMutationMethodQueue) {
			return fmt.Errorf("client input %q is not pending", clientMutationID)
		}
		record := snapshot.Journal[clientMutationID]
		record.ExecutionState = appwire.PendingMutationEnded
		record.Failure = &clientMutationFailure{Message: cause.Error()}
		pending.ExecutionState = appwire.PendingMutationEnded
		snapshot.Journal[clientMutationID] = record
		snapshot.PendingExecutions[clientMutationID] = pending
		return nil
	})
}

// owesClientInput reports whether the transcript is owed the message of an
// input that ended without it: one whose start failed, or a start a Stop ended
// first.
func (s *Session) owesClientInput() bool {
	if s == nil || s.clientMutations == nil {
		return false
	}
	owed := false
	s.clientMutations.read(func(snapshot *clientMutationSnapshot) { owed = len(owedClientInputs(snapshot)) != 0 })
	return owed
}

// owesStoppedInput reports whether the transcript is owed the message of this
// input because a Stop ended it first.
func (s *Session) owesStoppedInput(clientMutationID string) bool {
	snapshot := s.clientMutations.committed()
	return snapshot.PendingExecutions[clientMutationID].ExecutionState == appwire.PendingMutationEnded &&
		snapshot.Journal[clientMutationID].stopped()
}

// owedClientInputs names the inputs whose record the transcript is owed, in the
// order they were accepted.
func owedClientInputs(snapshot *clientMutationSnapshot) []string {
	var ids []string
	for id, pending := range snapshot.PendingExecutions {
		if pending.Method != clientMutationMethodStart && pending.Method != clientMutationMethodQueue {
			continue
		}
		if pending.ExecutionState == appwire.PendingMutationEnded && snapshot.Journal[id].Failure != nil {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		first, _ := clientMutationStartSequence(snapshot.PendingExecutions[a].TurnID)
		second, _ := clientMutationStartSequence(snapshot.PendingExecutions[b].TurnID)
		return cmp.Or(cmp.Compare(first, second), strings.Compare(a, b))
	})
	return ids
}

// recordOwedClientInputAtRest records what recordOwedClientInputs does while no
// turn runs, and settles the session as the end of a stopped turn does. Only
// the runner calls it, before it claims or runs anything else, so a message
// keeps its place ahead of the ones behind it.
func (s *Session) recordOwedClientInputAtRest() error {
	if !s.owesClientInput() {
		return nil
	}
	s.inputsInFlight.Add(1)
	defer s.inputsInFlight.Add(-1)
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return nil // the next resume records it
	}
	s.rearmSessionEndLocked()
	s.mu.Unlock()
	s.repairOrphanedToolResults(context.Background(), "before recording a message that did not run")
	stopped, err := s.recordOwedClientInputs(true)
	s.mu.Lock()
	if (stopped || err == nil) && s.state == SessionAwaiting && len(s.askPending) == 0 {
		s.state = SessionIdle
	}
	goalDue := err == nil && s.goalAwaitsRecord
	s.goalAwaitsRecord = s.goalAwaitsRecord && !goalDue
	s.mu.Unlock()
	if stopped {
		s.endInputAtInterruption()
	} else if err == nil {
		s.endInputAtTurnFailure()
	}
	if goalDue {
		s.settleGoalOnIdle()
	}
	return err
}

// recordOwedClientInputs records every message the transcript is owed, and
// reports whether one of them was stopped. live is false only while a resume
// has announced nothing yet. A live session whose disk refuses a record keeps
// the message and tries again (waitForDisk).
func (s *Session) recordOwedClientInputs(live bool) (stopped bool, err error) {
	if !s.owesClientInput() {
		return false, nil
	}
	snapshot := s.clientMutations.snapshot()
	for _, id := range owedClientInputs(&snapshot) {
		pending, record := snapshot.PendingExecutions[id], snapshot.Journal[id]
		s.mu.Lock()
		execution := s.execution
		s.mu.Unlock()
		if execution.running && execution.slotID != pending.TurnID {
			// Another turn runs, and what is recorded now would join it.
			continue
		}
		if err := s.recordOwedClientInput(id, pending, record, live); err != nil {
			if live {
				s.waitForDisk()
			}
			return stopped, err
		}
		stopped = stopped || record.stopped()
	}
	return stopped, nil
}

// recordOwedClientInput records the turn of one input that ended without its
// message in the transcript, and then settles the input. It writes only what
// the transcript does not hold yet, so a retry and a resume repeat nothing.
func (s *Session) recordOwedClientInput(id string, pending appwire.PendingMutation, record clientMutationRecord, live bool) error {
	ended := schema.TurnFailed
	if record.stopped() {
		ended = schema.TurnInterrupted
	}
	// With no execution running, the input's entries form its own execution,
	// which ends as the input did. Inside a running turn they join it. An
	// input whose entries are all recorded has nothing to add, but a crash may
	// have left its execution open without a completion: that is completed
	// here, not left for a later restart to call interrupted.
	items := s.clientMutationTranscriptItems(id, pending.TurnID)
	s.mu.Lock()
	idle := !s.execution.running
	s.mu.Unlock()
	own := idle && !items.recordsEnd(record)
	// Only peeked here: taking it now, before the record below runs,
	// would drop it for good if that record fails — closeAbandonedExecutions
	// can then never close the turn. It is taken below, once the record
	// that lets this branch complete the turn has actually succeeded.
	wasOpen := idle && s.hasOpenPendingExecution(pending.TurnID)
	if own {
		s.beginExecution(pending.TurnID)
	}
	err := s.recordOwedClientInputEntries(id, pending, record, live)
	_, owed := s.clientMutations.committed().PendingExecutions[id]
	switch {
	case owed && err != nil && (own || !idle):
		// The turn stays open for the next try.
		s.leaveExecutionOpen(ended)
	case own:
		s.completeExecution(ended)
	case wasOpen && err == nil:
		// Take the marker only once the completion it lets close has
		// actually landed: taking it first, before the write below runs,
		// would drop it for good if that write fails, and nothing else
		// ever completes this turn -- a later restart would then close
		// it interrupted instead of failed.
		rec, completeErr := s.completeTurn(pending.TurnID, ended)
		if retained := retainedUnsyncedError(completeErr); retained != nil {
			// Recorded but not yet durable: adopted, not an error --
			// chase durability the same way completeExecution does,
			// rather than leaving the debt with nothing to retry it.
			s.settleRetainedUnsynced(retained, "a turn completion")
		} else if completeErr != nil {
			err = fmt.Errorf("complete recovered turn: %w", completeErr)
		}
		if rec.Recorded {
			s.takeOpenPendingExecution(pending.TurnID)
			s.mu.Lock()
			s.clientMutationAppendedTurn = true // restore re-reads what it appended
			s.mu.Unlock()
		}
	}
	return err
}

func (s *Session) recordOwedClientInputEntries(
	clientMutationID string,
	pending appwire.PendingMutation,
	record clientMutationRecord,
	live bool,
) error {
	stopped := record.stopped()
	items := s.clientMutationTranscriptItems(clientMutationID, pending.TurnID)
	queued := queuedInputFromClientMutation(clientMutationQueueEntry{Input: pending.Input, Files: record.Files})
	if !items.User {
		if err := s.clientMutationFailureFault("before_user"); err != nil {
			return err
		}
		if err := s.appendEnvironmentContext(live); err != nil {
			return fmt.Errorf("append environment context: %w", err)
		}
		// Persist the input's attachments before its turn is built so the
		// message can name their durable paths (agent/attachment_persist.go);
		// idempotent by content, so a first attempt that already wrote the
		// bytes rewrites the same path.
		queued.Images = s.persistInputImages(queued.Images)
		turn := schema.NewTurn(schema.TurnUserInput, buildSelectedUserInputMessage(queued.Text, queued.Images, s.modelFacingFiles(queued.Files), queued.SkillNames))
		turn.Authorship = humanTranscriptAuthorship()
		turn.CommandInput = commandInputRecordFromQueued(queued)
		turn.ClientMutationID = clientMutationID
		if stopped {
			// The next request carries a stopped message, so it counts as one
			// the conversation admitted. A failed start's never does.
			turn.ConversationInputIDs = s.conversationInputIDs(clientMutationID)
		}
		attachVoicePresentation(&turn, queued.VoicePresentation, clientMutationID)
		turn.Actor = s.clientMutationActor(clientMutationID)
		turn.StableTurnID = pending.TurnID
		turn.Files = cloneAttachedFiles(queued.Files)
		s.setClientMutationAskEvidence(&turn, clientMutationID, "")
		// The typed selection must ride the persisted input before the
		// journal payload cleanup below clears it: the record keeps both the
		// names and the original prose for correction and explicit retry.
		if len(queued.SkillNames) > 0 {
			turn.SkillState = &schema.SkillTurnState{Input: skillInputRecordFromQueued(queued)}
		}
		if err := s.appendTurnAfterTranscriptWrite(
			turn,
			func() error { return s.writeTranscriptSyncedLocked(turn) },
			func() {
				s.clientMutationAppendedTurn = true
				s.history = append(s.history, turn)
			},
		); err != nil {
			return fmt.Errorf("append client input: %w", err)
		}
		// The entry answers its questions, whatever becomes of the ones after it.
		// A stopped message counts as a turn and leaves no question waiting.
		if stopped {
			s.mu.Lock()
			s.turns++
			s.mu.Unlock()
			if live {
				s.clearAskPending()
				s.announceUnrunInput(clientMutationID, pending.TurnID, queued)
			}
		} else if live {
			s.clearAskPendingResolution(turn.AskResolution)
		}
		if err := s.clientMutationFailureFault("after_user"); err != nil {
			return err
		}
	}
	if stopped && !items.Interruption {
		// The model reads that the message was interrupted.
		if err := s.appendInterruption(live); err != nil {
			return fmt.Errorf("append interruption: %w", err)
		}
		if err := s.clientMutationFailureFault("after_interruption"); err != nil {
			return err
		}
	}
	if !stopped && !items.Failure {
		if err := s.clientMutationFailureFault("before_failure"); err != nil {
			return err
		}
		failure := *record.Failure
		info := &schema.TurnFailureInfo{Message: failure.Message}
		turn := schema.NewTurn(schema.TurnFailure, llm.System(failure.Message))
		turn.ClientMutationID = clientMutationID
		turn.StableTurnID = pending.TurnID
		turn.Error = info
		if err := s.appendTurnAfterTranscriptWrite(
			turn,
			func() error { return s.writeTranscriptSyncedLocked(turn) },
			func() {
				s.clientMutationAppendedTurn = true
				s.history = append(s.history, turn)
			},
		); err != nil {
			return fmt.Errorf("append failed client start diagnostic: %w", err)
		}
		if err := s.clientMutationFailureFault("after_failure"); err != nil {
			return err
		}
	}
	if err := s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok {
			return nil
		}
		record := snapshot.Journal[clientMutationID]
		record.OperationState = clientMutationOperationTerminal
		if stopped {
			record.Failure = nil
		} else {
			record.ExecutionState = "failed"
		}
		record.ProjectionState = appwire.MutationProjectionReflected
		record.Payload = nil
		snapshot.Journal[clientMutationID] = record
		delete(snapshot.PendingExecutions, clientMutationID)
		if snapshot.ActiveTurnID == pending.TurnID {
			snapshot.ActiveTurnID = ""
		}
		return nil
	}); err != nil {
		return err
	}
	if live && !stopped {
		s.announceUnrunInput(clientMutationID, pending.TurnID, queued)
		s.emit(errorDataFromError(errors.New(record.Failure.Message)))
	}
	return nil
}

// announceUnrunInput tells clients of a recorded message that did not run.
func (s *Session) announceUnrunInput(clientMutationID, turnID string, queued queuedInput) {
	s.mu.Lock()
	position := len(s.history)
	s.mu.Unlock()
	s.emit(events.UserInputData{
		Text:             queued.Text,
		Images:           userInputImagesFromAttachments(queued.Images),
		Files:            userInputFilesFromAttachments(queued.Files),
		ClientMutationID: clientMutationID,
		StableTurnID:     turnID,
		Turn:             s.recordedUserInputTurn(position),
	})
}

// appendInterruption records, in the running execution, that the person stopped
// it.
func (s *Session) appendInterruption(live bool) error {
	turn := kindedSteeringTurn(interruptedTurnReminder(), events.SteeringKindInterrupted, s.activeTurnOwner())
	if err := s.appendTurnAfterTranscriptWrite(
		turn,
		func() error { return s.writeTranscriptSyncedLocked(turn) },
		func() {
			s.clientMutationAppendedTurn = true
			s.history = append(s.history, turn)
		},
	); err != nil {
		return err
	}
	if live {
		s.emit(events.SteeringInjectedData{Text: interruptedTurnReminder(), Kind: events.SteeringKindInterrupted})
	}
	return nil
}

func (s *Session) clientMutationTranscriptItems(clientMutationID, stableTurnID string) clientMutationTranscriptItems {
	items := s.restoredClientMutationItems[clientMutationID]
	if items.StableTurnID != "" && items.StableTurnID != stableTurnID {
		items = clientMutationTranscriptItems{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, turn := range s.history {
		if turn.SteeringKind == events.SteeringKindInterrupted && turn.OwningTurnID == stableTurnID {
			items.Interruption = true
		}
		if turn.ClientMutationID != clientMutationID || turn.StableTurnID != stableTurnID {
			continue
		}
		items.StableTurnID = stableTurnID
		switch turn.Kind {
		case schema.TurnUserInput:
			items.User = true
		case schema.TurnFailure:
			items.Failure = true
		}
	}
	return items
}

func (s *Session) clientMutationFailureFault(boundary string) error {
	if s.clientMutationFailureRecoveryFault == nil {
		return nil
	}
	return s.clientMutationFailureRecoveryFault(boundary)
}

// finalizeIncorporatedSteering records in the store that a client steer's
// transcript append landed: the steer is incorporated and leaves the pending
// executions and the steering order.
func (s *Session) finalizeIncorporatedSteering(clientMutationID string) error {
	if clientMutationID == "" {
		return nil
	}
	return s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok {
			return nil
		}
		if pending.Method == clientMutationMethodQueue {
			return fmt.Errorf("queued input %q cannot finalize at transcript append", clientMutationID)
		}
		finalizeSteeringInSnapshot(snapshot, clientMutationID, "incorporated")
		return nil
	})
}

// finalizeSteeringInSnapshot retires a steer the transcript holds to its
// terminal state -- "incorporated" for a steering turn, "failed" for a
// recorded selection failure. finalizeIncorporatedSteering's write, shared
// with the steering table, which marks from the transcript the steers whose
// own write the store refused or a dead process never made.
func finalizeSteeringInSnapshot(snapshot *clientMutationSnapshot, clientMutationID, terminalState string) {
	record := snapshot.Journal[clientMutationID]
	record.OperationState = clientMutationOperationTerminal
	record.ExecutionState = terminalState
	record.ProjectionState = appwire.MutationProjectionReflected
	record.Payload = nil
	snapshot.Journal[clientMutationID] = record
	delete(snapshot.PendingExecutions, clientMutationID)
	removeClientMutationSteeringOrder(snapshot, clientMutationID)
}

// completeClientMutationTurn is the lifecycle completion hook for Task 4.
// Queue transcript incorporation retains the payload and stable turn identity;
// only durable terminal completion may remove the runnable execution.
func (s *Session) completeClientMutationTurn(clientMutationID string) error {
	_, err := s.completeClientMutationTurnWithState(clientMutationID, "terminal")
	return err
}

// completeClientMutationTurnWithState settles one client-mutation turn and
// reports whether doing so finalized an interrupt fence naming that turn --
// i.e. whether a Stop is what ended it. The drain loop needs that fact: a turn
// ended by a Stop must leave the queue head parked (wms7's ruling), while a
// turn ended by a bare host cancellation may still drain it, and by the time
// the drain loop asks, the fence this call just finalized is already gone.
//
// The turn is over whatever the disk says: a refused save does not make it run
// again. The error is then errClientMutationUnsaved, and the session keeps
// trying to save the settlement.
func (s *Session) completeClientMutationTurnWithState(clientMutationID, executionState string) (stopFinalized bool, err error) {
	returned := false
	// For the fence this completion may finalize; sampled outside the mutate.
	recordedIDs, recorded := s.recordedSteeringAwaitingMark()
	// Whether the transcript already holds this execution's turn, also sampled
	// outside the mutate: the transcript scan takes Session.mu, and the store
	// serializer must never wait on it.
	claimedRecorded := s.claimedInputRecordedInTranscript()
	fenceFinalized := false
	err = s.clientMutations.mutateSettled(func(snapshot *clientMutationSnapshot) error {
		pending, ok := snapshot.PendingExecutions[clientMutationID]
		if !ok {
			return nil
		}
		// A queued turn that was claimed and never recorded did not run, and
		// settling it here would lose it: the entry is already out of the input
		// queue and nothing else puts it back within this process. Return the
		// claim instead. The ordinary way to reach this is a cancelled context,
		// and a Stop is what cancels it (katas e519 + nss1).
		//
		// "claimed" is not enough: the user-input turn is written to the
		// transcript before its incorporation mark, so a mark that failed leaves
		// a claimed execution whose turn is already on disk. Requeueing that one
		// appends and processes the message a second time, so the transcript
		// decides, on the fact the caller sampled outside this serializer.
		//
		// A recorded claim is not left claimed either: that would keep the active
		// turn pinned on a message the session already ran, wedging every later
		// turn until a restart. The transcript holding the turn IS the thing
		// incorporation records, so the execution is promoted and settles through
		// the same path an incorporated one takes -- no second append, no second
		// run, and the active turn is cleared below.
		if pending.ExecutionState == "claimed" && pending.Method == clientMutationMethodQueue {
			if claimedRecorded[clientMutationID] {
				pending.ExecutionState = "incorporated"
				snapshot.PendingExecutions[clientMutationID] = pending
			} else {
				record := snapshot.Journal[clientMutationID]
				if err := returnClaimedQueuedMutation(snapshot, clientMutationID, pending, &record); err != nil {
					return err
				}
				record.ExecutionState = "accepted"
				snapshot.Journal[clientMutationID] = record
				snapshot.QueueRevision++
				returned = true
				// The turn-boundary half of wms7. A turn claimed out of the queue and
				// stopped during its PRE-TURN WORK ends here, not in the incorporated
				// branch below, so reporting the Stop only from there left the drain
				// loop hearing "a bare host cancellation" -- and running the very
				// message the user stopped, which it has just put back on the queue.
				//
				// Nothing is finalized here: the interrupt does that after this
				// completion returns, which is exactly why the fence is still legible
				// from this branch and why reporting it costs nothing.
				if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == pending.TurnID {
					stopFinalized = true
				}
				return nil
			}
		}
		if pending.ExecutionState == "claimed" && pending.Method == clientMutationMethodStart &&
			snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == pending.TurnID {
			// A Stop ended this start before its turn marked the message as
			// recorded. The fence settles it: interrupted when the transcript
			// holds the message, owed to the transcript when it does not.
			stopFinalized = true
			fenceFinalized = true
			finalized, finalizeErr := finalizeClientMutationInterrupt(snapshot, s.ID(), recorded, claimedRecorded)
			returned = finalized
			return finalizeErr
		}
		if pending.ExecutionState != "incorporated" {
			return nil
		}
		if pending.Method != clientMutationMethodQueue && pending.Method != clientMutationMethodStart {
			return fmt.Errorf("client mutation %q is not a user turn", clientMutationID)
		}
		record := snapshot.Journal[clientMutationID]
		record.OperationState = clientMutationOperationTerminal
		record.ExecutionState = executionState
		if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == pending.TurnID {
			record.ExecutionState = "interrupted"
		}
		record.ProjectionState = appwire.MutationProjectionReflected
		record.Payload = nil
		snapshot.Journal[clientMutationID] = record
		delete(snapshot.PendingExecutions, clientMutationID)
		if snapshot.ActiveTurnID == pending.TurnID {
			snapshot.ActiveTurnID = ""
		}
		if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == pending.TurnID {
			stopFinalized = true
			fenceFinalized = true
			finalized, finalizeErr := finalizeClientMutationInterrupt(snapshot, s.ID(), recorded, claimedRecorded)
			returned = returned || finalized
			return finalizeErr
		}
		return nil
	})
	if errors.Is(err, errClientMutationUnsaved) {
		s.waitForDisk()
	} else if err != nil {
		return false, err
	}
	if fenceFinalized {
		s.steeringMarked(recordedIDs)
		// The Stop that fenced this turn has finalized, so a start the fence was
		// holding back can now be claimed. Nothing else wakes it: a Stop parks
		// the input queue, and wakeForPendingSteering only serves steering.
		s.wakeRunnableClientMutationStartAfterFence()
	}
	if returned {
		// The durable queue grew a message back. queueDepth,
		// WireState and the queued-input wake all read the process-local copy,
		// so without this the message is durably present and invisible -- and
		// the wake that would run it gates on that same stale depth.
		s.reflectDurableInputQueue()
		s.wakeForPendingQueuedInput()
	}
	return stopFinalized, err
}

// returnClaimedQueuedMutation puts a claimed queue entry back the way
// popQueueHead found it: at the head of the input queue, holding the turn
// budget the claim consumed, and no longer naming a running turn.
//
// It runs from two places and both are load-bearing. At startup it recovers a
// claim whose process died. At turn completion it recovers a claim whose turn
// returned before incorporating anything -- which is what a cancelled context
// does, and a Stop is what cancels it. Without the second, the message leaves
// the queue, never runs, and its turn id pins ActiveTurnID for the life of the
// process, so no steer gets a carrier and no turn of the daemon's own gets a
// name (katas e519 + nss1).
//
// The record goes back to the not-yet-visible projection a fresh queue entry
// starts in, not the reflected state a genuine incorporation earns: nothing was
// written to the transcript, so a client told "reflected" would drop its
// optimistic copy with nothing authoritative to replace it.
func returnClaimedQueuedMutation(
	snapshot *clientMutationSnapshot,
	clientMutationID string,
	pending appwire.PendingMutation,
	record *clientMutationRecord,
) error {
	if len(pending.QueueEntryIDs) != 1 {
		return fmt.Errorf("claimed queue mutation %q has %d queue entry IDs", clientMutationID, len(pending.QueueEntryIDs))
	}
	snapshot.InputQueue = append([]clientMutationQueueEntry{{
		// The journal record is the durable author: the pending entry's copy
		// is empty after a restart until the codec restores it, but promotion
		// reads the queue entry, so a returned claim must keep the author.
		Actor:            record.Actor,
		ID:               pending.QueueEntryIDs[0],
		ClientMutationID: clientMutationID,
		Input:            cloneClientMutationInput(pending.Input),
		Files:            cloneAttachedFiles(record.Files),
	}}, snapshot.InputQueue...)
	if snapshot.AcceptedTurns > 0 {
		snapshot.AcceptedTurns--
	}
	snapshot.BudgetReservations[clientMutationID] = clientMutationBudgetReservation{TurnID: pending.TurnID, Slots: 1}
	delete(snapshot.PendingExecutions, clientMutationID)
	if snapshot.ActiveTurnID == pending.TurnID {
		snapshot.ActiveTurnID = ""
	}
	// Callers own the queue revision and the runtime reflection: restore bumps
	// the revision once for the whole rebuild, and the completion path bumps it
	// per return. Both must reflect afterwards -- queueDepth,
	// WireState and the queued-input wake all read the process-local copy, so a
	// message restored only here would be durably present and invisible.
	record.ProjectionState = acceptedClientMutationProjection(record.Method)
	return nil
}

func removeClientMutationSteeringOrder(snapshot *clientMutationSnapshot, clientMutationID string) {
	for i, id := range snapshot.SteeringOrder {
		if id == clientMutationID {
			snapshot.SteeringOrder = append(snapshot.SteeringOrder[:i], snapshot.SteeringOrder[i+1:]...)
			return
		}
	}
}

// appendClientMutationTranscriptLocked writes a client-mutation turn's
// transcript entry; callers hold attentionMu (their append/write pair —
// appendTurnAfterTranscriptWrite). The test seam runs under that hold; seam
// closures only record turns or inject errors.
func (s *Session) appendClientMutationTranscriptLocked(turn schema.Turn) error {
	if s.clientMutationTranscriptAppend != nil {
		return s.clientMutationTranscriptAppend(turn)
	}
	// Durability owner: the client-mutation journal and the steering/user-input
	// claim consumers advance on this record, so it must be synced, not merely
	// recorded, before they do (H1).
	return s.writeTranscriptSyncedLocked(turn)
}
