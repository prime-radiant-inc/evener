package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
)

// normalizeACPInput validates the text-only input an ACP harness accepts and
// folds multiple text items into the single joined text the worker has always
// sent. Empty input stays empty so the engine can decide whether it is allowed
// (an empty queue draft with a non-empty queue is a valid drain).
func normalizeACPInput(items []appwire.InputItem) ([]appwire.InputItem, error) {
	if len(items) == 0 {
		return nil, nil
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		if item.Type != "text" || len(item.Mentions) != 0 {
			return nil, appwire.InvalidParams("this ACP harness accepts plain text only")
		}
		parts = append(parts, item.Text)
	}
	return []appwire.InputItem{{Type: "text", Text: strings.Join(parts, "\n")}}, nil
}

func acpHumanActor() schema.SessionActor {
	return schema.SessionActor{Kind: "human"}
}

// openInputStore opens the shared input journal for this worker and reconciles
// durable input left by a previous owner against the transcript. A corrupt or
// unreadable journal does not abort the worker: history and the task surface
// stay readable, and the next input call retries the open so a repaired file
// recovers without restarting the harness.
func (w *acpWorker) openInputStore() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.ensureInputLocked(); err != nil {
		serveLogf(w.serveDiag, w.id, "ACP input journal: %v", err)
	}
}

// ensureInputLocked returns the shared input store, opening it on first use or
// after an earlier open failed. Caller holds w.mu.
func (w *acpWorker) ensureInputLocked() (*agent.HeadlessClientMutationStore, error) {
	if w.input != nil {
		w.inputProjection.Store(w.input)
		return w.input, nil
	}
	input, err := agent.NewHeadlessClientMutationStore(w.stateDir, w.id, agent.HeadlessClientMutationConfig{
		UpdateMeta: w.store.UpdateMeta,
	})
	if err != nil {
		return nil, err
	}
	w.input = input
	w.inputProjection.Store(input)
	if err := w.recoverInputs(); err != nil {
		w.input = nil
		w.inputProjection.Store(nil)
		return nil, err
	}
	w.seedQueueSignature()
	return input, nil
}

// headlessStore is the MCP surface's entry to the shared journal. It retries a
// failed open so repair of a corrupt file restores editing on the live worker.
func (w *acpWorker) headlessStore(clientMutationID string) (*agent.HeadlessClientMutationStore, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	journal, err := w.ensureInputLocked()
	if err != nil {
		return nil, agent.NormalizeClientMutationError(clientMutationID, err)
	}
	return journal, nil
}

// conversationProvenance is the server's input-provenance sampler; it is nil
// until the shared input journal has opened.
func (w *acpWorker) conversationProvenance() *appwire.ConversationProvenanceState {
	input := w.inputProjection.Load()
	if input == nil {
		return nil
	}
	return input.ConversationProvenance()
}

// queueProjection is the server's queue-facet sampler; it is empty while the
// input journal has not opened. It runs during event commits and stays
// lock-free with respect to the worker mutex because queue events are emitted
// while callers hold that mutex.
func (w *acpWorker) queueProjection() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	input := w.inputProjection.Load()
	if input == nil {
		return appwire.QueueState{}, nil, 0
	}
	return input.QueueProjectionSnapshot()
}

func acpPersistenceError(err error) bool {
	wire, ok := errors.AsType[appwire.WireError](err)
	return ok && wire.Code == appwire.CodeInternalError
}

func (w *acpWorker) knownMutationLocked(id string) bool {
	if id == "" {
		return false
	}
	if w.receiptFallbackTurn != "" || w.receiptFallbackMutation != "" {
		// After a journal fault only the durable receipts that crossed the
		// boundary are answerable; the failed turn and mutation are withheld.
		return len(w.receiptsExcept(w.receiptFallbackTurn, w.receiptFallbackMutation)([]string{id})) > 0
	}
	if w.store != nil {
		if _, ok := w.store.Lookup(id); ok {
			return true
		}
	}
	if w.input != nil && len(w.input.MutationStatus([]string{id})) > 0 {
		return true
	}
	return false
}

// shutdownFenceLocked keeps the shutdown contract: a mutation admitted before
// the shutdown replays its receipt; a new one is refused, so the drain never
// races a fresh prompt.
func (w *acpWorker) shutdownFenceLocked(clientMutationID string) error {
	if w.shuttingDown.Load() && !w.knownMutationLocked(clientMutationID) {
		return acpShuttingDownRefusal()
	}
	return nil
}

// inputGateLocked keeps the existing shutdown and unavailable admission
// contract: a mutation admitted before the gate closed still replays its
// receipt, while a new one is refused.
func (w *acpWorker) inputGateLocked(clientMutationID string) error {
	if err := w.shutdownFenceLocked(clientMutationID); err != nil {
		return err
	}
	if w.unavailableLocked() && !w.knownMutationLocked(clientMutationID) {
		return appwire.Unavailable("the ACP harness is unavailable; saved history is readable").NotAccepted(clientMutationID)
	}
	return nil
}

// admissionErrorLocked normalizes an input error and retires the harness when
// the failure crossed the durable journal boundary.
func (w *acpWorker) admissionErrorLocked(clientMutationID string, err error) error {
	normalized := agent.NormalizeClientMutationError(clientMutationID, err)
	if acpPersistenceError(normalized) && !w.unavailableLocked() {
		w.retireLocked("", clientMutationID)
	}
	return normalized
}

// prepareExternalSessionStart executes any deferred SessionStart hooks (such as
// resume hooks) outside w.mu only while the worker is live and admitting turns.
func (w *acpWorker) prepareExternalSessionStart() {
	if w.fullHost == nil || w.fullRevoked || w.shuttingDown.Load() {
		return
	}
	w.mu.Lock()
	unavailable := w.unavailableLocked()
	w.mu.Unlock()
	if unavailable {
		return
	}
	w.fullHost.session.PrepareExternalSessionStart(w.ctx)
}

func (w *acpWorker) start(p appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	return w.startAs(p, acpHumanActor())
}

func (w *acpWorker) startAs(p appwire.TurnStartParams, actor schema.SessionActor) (appwire.TurnStartResponse, error) {
	originalInput := p.Input
	input, err := normalizeACPInput(p.Input)
	if err != nil {
		return appwire.TurnStartResponse{}, err
	}
	p.Input = input
	w.prepareExternalSessionStart()
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.inputGateLocked(p.ClientMutationID); err != nil {
		return appwire.TurnStartResponse{}, err
	}
	// Preserve the worker-local idle fence (a running prompt or a pending
	// harness permission) before the shared engine checks its durable state.
	// A known mutation still replays even while busy.
	if p.RequireIdle && !w.knownMutationLocked(p.ClientMutationID) && (w.active != nil || len(w.pending) > 0) {
		return appwire.TurnStartResponse{}, appwire.TargetBusy("target session is busy").NotAccepted(p.ClientMutationID)
	}
	if response, ok, err := w.legacyStartReplayLocked(p, originalInput); ok || err != nil {
		return response, err
	}
	journal, err := w.ensureInputLocked()
	if err != nil {
		return appwire.TurnStartResponse{}, agent.NormalizeClientMutationError(p.ClientMutationID, err)
	}
	response, err := journal.AcceptTurnStart(p, actor, len(w.pending) > 0)
	if err != nil {
		return appwire.TurnStartResponse{}, w.admissionErrorLocked(p.ClientMutationID, err)
	}
	w.startNextLocked()
	if receipts := journal.MutationStatus([]string{p.ClientMutationID}); len(receipts) == 1 {
		// A start accepted while idle is claimed and its user row recorded
		// before this reply, so the receipt already reflects it.
		response.Receipt.ProjectionState = receipts[0].ProjectionState
	}
	w.publishQueueLocked()
	return response, nil
}

func (w *acpWorker) queue(p appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
	return w.queueAs(p, acpHumanActor())
}

func (w *acpWorker) queueAs(p appwire.TurnQueueParams, actor schema.SessionActor) (appwire.TurnQueueResponse, error) {
	input, err := normalizeACPInput(p.Input)
	if err != nil {
		return appwire.TurnQueueResponse{}, err
	}
	p.Input = input
	w.prepareExternalSessionStart()
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.inputGateLocked(p.ClientMutationID); err != nil {
		return appwire.TurnQueueResponse{}, err
	}
	journal, err := w.ensureInputLocked()
	if err != nil {
		return appwire.TurnQueueResponse{}, agent.NormalizeClientMutationError(p.ClientMutationID, err)
	}
	response, err := journal.AcceptTurnQueue(p, actor)
	if err != nil {
		return appwire.TurnQueueResponse{}, w.admissionErrorLocked(p.ClientMutationID, err)
	}
	w.afterInputLocked(response.Receipt.ConsumedClientMutationIDs)
	return response, nil
}

func (w *acpWorker) steer(p appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
	return w.steerAs(p, acpHumanActor())
}

func (w *acpWorker) steerAs(p appwire.TurnSteerParams, actor schema.SessionActor) (appwire.TurnSteerResponse, error) {
	input, err := normalizeACPInput(p.Input)
	if err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	p.Input = input
	w.prepareExternalSessionStart()
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.inputGateLocked(p.ClientMutationID); err != nil {
		return appwire.TurnSteerResponse{}, err
	}
	journal, err := w.ensureInputLocked()
	if err != nil {
		return appwire.TurnSteerResponse{}, agent.NormalizeClientMutationError(p.ClientMutationID, err)
	}
	response, err := journal.AcceptTurnSteer(p, actor)
	if err != nil {
		return appwire.TurnSteerResponse{}, w.admissionErrorLocked(p.ClientMutationID, err)
	}
	w.afterInputLocked(response.Receipt.ConsumedClientMutationIDs)
	return response, nil
}

func (w *acpWorker) drain(p appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
	return w.drainAs(p, acpHumanActor())
}

func (w *acpWorker) drainAs(p appwire.TurnDrainAsSteerParams, actor schema.SessionActor) (appwire.TurnDrainAsSteerResponse, error) {
	input, err := normalizeACPInput(p.Input)
	if err != nil {
		return appwire.TurnDrainAsSteerResponse{}, err
	}
	p.Input = input
	w.prepareExternalSessionStart()
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.inputGateLocked(p.ClientMutationID); err != nil {
		return appwire.TurnDrainAsSteerResponse{}, err
	}
	journal, err := w.ensureInputLocked()
	if err != nil {
		return appwire.TurnDrainAsSteerResponse{}, agent.NormalizeClientMutationError(p.ClientMutationID, err)
	}
	response, err := journal.AcceptTurnDrainAsSteer(p, actor)
	if err != nil {
		return appwire.TurnDrainAsSteerResponse{}, w.admissionErrorLocked(p.ClientMutationID, err)
	}
	w.afterInputLocked(response.Receipt.ConsumedClientMutationIDs)
	return response, nil
}

func (w *acpWorker) promote(p appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	return w.promoteAs(p, acpHumanActor())
}

func (w *acpWorker) promoteAs(p appwire.TurnPromoteQueuedAsSteerParams, actor schema.SessionActor) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.inputGateLocked(p.ClientMutationID); err != nil {
		return appwire.TurnPromoteQueuedAsSteerResponse{}, err
	}
	journal, err := w.ensureInputLocked()
	if err != nil {
		return appwire.TurnPromoteQueuedAsSteerResponse{}, agent.NormalizeClientMutationError(p.ClientMutationID, err)
	}
	response, err := journal.AcceptTurnPromoteQueuedAsSteer(p, actor)
	if err != nil {
		return appwire.TurnPromoteQueuedAsSteerResponse{}, w.admissionErrorLocked(p.ClientMutationID, err)
	}
	w.afterInputLocked(response.Receipt.ConsumedClientMutationIDs)
	return response, nil
}

func (w *acpWorker) cancelQueued(p appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Removing an unsent queue entry needs only the input journal, so the
	// shutdown fence alone gates it; new work still requires a live harness.
	if err := w.shutdownFenceLocked(p.ClientMutationID); err != nil {
		return appwire.TurnCancelQueuedResponse{}, err
	}
	journal, err := w.ensureInputLocked()
	if err != nil {
		return appwire.TurnCancelQueuedResponse{}, agent.NormalizeClientMutationError(p.ClientMutationID, err)
	}
	response, err := journal.AcceptTurnCancelQueued(p)
	if err != nil {
		return appwire.TurnCancelQueuedResponse{}, w.admissionErrorLocked(p.ClientMutationID, err)
	}
	// The cancelled message may have been the one a waiting start stood behind.
	w.afterInputLocked(response.Receipt.ConsumedClientMutationIDs)
	return response, nil
}

// acceptPeerMessage admits another session's message on the same terms as the
// user's input: a stopping or dead harness takes nothing new.
func (w *acpWorker) acceptPeerMessage(m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
	w.prepareExternalSessionStart()
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.inputGateLocked(m.ID); err != nil {
		return "", err
	}
	journal, err := w.ensureInputLocked()
	if err != nil {
		return "", agent.NormalizeClientMutationError(m.ID, err)
	}
	delivery, err := journal.AcceptPeerMessage(m, w.askPendingLocked())
	if err != nil {
		return "", w.admissionErrorLocked(m.ID, err)
	}
	w.afterInputLocked(nil)
	return delivery, nil
}

// askPendingLocked reports whether a question to the user is waiting.
func (w *acpWorker) askPendingLocked() bool {
	return w.fullHost != nil && w.fullHost.session.HasPendingAsk()
}

// daemonSteer queues daemon-authored steering (task reminders) through the
// shared input journal, then wakes a carrier when the worker is idle.
func (w *acpWorker) daemonSteer(text, kind string) error {
	if c := w.retirement.Load(); c != nil {
		release, err := c.BeginMutation(w.id, "notification")
		if err != nil {
			return err
		}
		defer release()
	}
	w.mu.Lock()
	journal, err := w.ensureInputLocked()
	if err != nil {
		w.mu.Unlock()
		return agent.NormalizeClientMutationError("", err)
	}
	var replaceKinds []string
	if kind == events.SteeringKindCurrentTask || kind == events.SteeringKindTasksDone {
		replaceKinds = []string{events.SteeringKindCurrentTask, events.SteeringKindTasksDone}
	}
	if err := journal.AcceptDaemonSteer(text, kind, replaceKinds...); err != nil {
		err = w.admissionErrorLocked("", err)
		w.mu.Unlock()
		return err
	}
	w.mu.Unlock()
	w.kickInput()
	return nil
}

// legacyStartReplayLocked resolves a Start recorded by the pre-engine acp.json
// journal before it can enter the shared journal again. The legacy store also
// validates the retry payload against its recorded digest.
func (w *acpWorker) legacyStartReplayLocked(p appwire.TurnStartParams, originalInput []appwire.InputItem) (appwire.TurnStartResponse, bool, error) {
	if w.store == nil {
		return appwire.TurnStartResponse{}, false, nil
	}
	if _, known := w.store.Lookup(p.ClientMutationID); !known {
		return appwire.TurnStartResponse{}, false, nil
	}
	parts := make([]string, 0, len(originalInput))
	for _, item := range originalInput {
		parts = append(parts, item.Text)
	}
	payload, err := json.Marshal(originalInput)
	if err != nil {
		return appwire.TurnStartResponse{}, true, err
	}
	receipt, fresh, err := w.store.Begin(p.ClientMutationID, strings.Join(parts, "\n"), payload)
	if err != nil {
		return appwire.TurnStartResponse{}, true, legacyACPAdmissionError(err)
	}
	return appwire.TurnStartResponse{
		Turn:    appwire.Turn{ID: receipt.TurnID, Status: acpWireTurnStatus(receipt.Status)},
		Receipt: receipt.MutationReceipt(w.id, p.ClientMutationID, !fresh),
	}, true, nil
}

func legacyACPAdmissionError(err error) error {
	switch {
	case errors.Is(err, acpbridge.ErrBusy):
		return appwire.TargetBusy(err.Error())
	case errors.Is(err, acpbridge.ErrConflict):
		return appwire.Conflict(err.Error())
	default:
		return err
	}
}

// kickInput starts any runnable durable input when the worker is idle and
// publishes the queue state after an out-of-band mutation (a human-note edit or
// daemon steering) released held or pending entries.
func (w *acpWorker) kickInput() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.startNextLocked()
	w.publishQueueLocked()
}

// afterInputLocked runs runnable input (a queue or steer accepted while idle,
// or a release of a Stop park) and publishes the resulting queue state.
func (w *acpWorker) afterInputLocked(consumed []string) {
	w.startNextLocked()
	w.publishQueueLocked(consumed...)
}

func acpQueueSignature(queue appwire.QueueState, pending []appwire.PendingMutation) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d|%d|%v", queue.Depth, queue.Revision, queue.ClientMutationIDs)
	for _, mutation := range pending {
		fmt.Fprintf(&b, "|%s:%s:%s:%s", mutation.ClientMutationID, mutation.Method, mutation.ExecutionState, mutation.ProjectionState)
	}
	return b.String()
}

func (w *acpWorker) seedQueueSignature() {
	if w.input == nil {
		return
	}
	queue, pending := w.input.QueueProjection()
	w.lastQueueSignature = acpQueueSignature(queue, pending)
	w.queueSigSeeded = true
}

// publishQueueLocked emits an authoritative queue snapshot after an input
// transition. consumed names entries this transition consumed so clients can
// settle their optimistic rows.
func (w *acpWorker) publishQueueLocked(consumed ...string) {
	if w.input == nil {
		return
	}
	queue, pending := w.input.QueueProjection()
	signature := acpQueueSignature(queue, pending)
	if !w.queueSigSeeded {
		w.lastQueueSignature = signature
		w.queueSigSeeded = true
	}
	if signature == w.lastQueueSignature && len(consumed) == 0 {
		return
	}
	w.lastQueueSignature = signature
	data := events.QueueChangedData{
		Depth:             queue.Depth,
		Revision:          queue.Revision,
		Preview:           queue.Preview,
		IDs:               queue.IDs,
		ClientMutationIDs: queue.ClientMutationIDs,
		Texts:             queue.Texts,
		Actors:            queue.Actors,
		SkillNames:        queue.SkillNames,
		CommandNames:      queue.CommandNames,
		Mentions:          queue.Mentions,
		ImageCounts:       queue.ImageCounts,
		FileCounts:        queue.FileCounts,
	}
	if len(consumed) > 0 {
		data.ConsumedClientMutationIDs = append([]string(nil), consumed...)
	}
	w.emit(events.New(data))
}

// acpClaimPromptText builds the single ACP prompt for a claimed turn. A queued
// or starting turn carries its own text first and any pending user steering
// after it, in SteeringOrder, joined with the blank-line separator the drain
// contract uses. A steering carrier's text is already the joined steering.
func acpClaimPromptText(claim agent.HeadlessInputClaim) string {
	if claim.Kind == agent.HeadlessInputSteering || len(claim.Steering) == 0 {
		return claim.Text
	}
	parts := make([]string, 0, 1+len(claim.Steering))
	if claim.Text != "" {
		parts = append(parts, claim.Text)
	}
	for _, steer := range claim.Steering {
		if steer.Text != "" {
			parts = append(parts, steer.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// startNextLocked claims and starts the next runnable input turn when the
// thread is idle. The waiter or the admission handler calls it with w.mu held.
func (w *acpWorker) startNextLocked() {
	if w.active != nil || w.dead || w.shuttingDown.Load() || w.ctx.Err() != nil || w.child == nil || w.input == nil {
		return
	}
	// A prompt outlives the AppWire request that admitted it. Keep its
	// lease through settlement so none of that time counts as inactivity.
	var release func()
	if c := w.retirement.Load(); c != nil {
		var err error
		release, err = c.BeginMutation(w.id, "turn")
		if err != nil {
			return
		}
		defer func() {
			if release != nil {
				release()
			}
		}()
	}
	claim, ok, err := w.input.ClaimNextTurn(w.askPendingLocked())
	if err != nil {
		normalized := agent.NormalizeClientMutationError("", err)
		if acpPersistenceError(normalized) && !w.unavailableLocked() {
			w.retireLocked("", "")
		} else {
			serveLogf(w.serveDiag, w.id, "ACP input claim: %v", err)
		}
		return
	}
	if !ok {
		return
	}
	w.startClaimLocked(claim)
	if w.active != nil && w.active.release == nil {
		w.active.release = release
		release = nil
	}
}

// startClaimLocked writes the claimed turn's transcript rows, incorporates the
// claim, and starts its prompt. Any failure before dispatch retires the
// harness instead of letting an unrecorded turn look successful.
func (w *acpWorker) startClaimLocked(claim agent.HeadlessInputClaim) {
	if err := w.store.BeginPromptTurn(claim.TurnID); err != nil {
		_ = w.input.ReturnClaim(claim)
		serveLogf(w.serveDiag, w.id, "ACP prompt turn %s: %v", claim.TurnID, err)
		w.retireLocked(claim.TurnID, claim.ClientMutationID)
		return
	}
	wroteRows := false
	fail := func(err error) {
		if !wroteRows {
			_ = w.input.ReturnClaim(claim)
		}
		serveLogf(w.serveDiag, w.id, "ACP prompt turn %s: %v", claim.TurnID, err)
		w.retireLocked(claim.TurnID, claim.ClientMutationID)
	}
	if claim.Kind != agent.HeadlessInputSteering {
		row := agent.HeadlessUserInputTurn(claim.ClientMutationID, claim.TurnID, claim.Text, claim.Actor)
		if err := w.store.RecordPromptTurn(row); err != nil {
			fail(err)
			return
		}
		wroteRows = true
		w.store.RecordTitleFallback(claim.Text)
	}
	for _, steer := range claim.Steering {
		row := agent.HeadlessSteeringTurn(steer, claim.TurnID)
		if err := w.store.RecordPromptTurn(row); err != nil {
			fail(err)
			return
		}
		wroteRows = true
	}
	if err := w.input.IncorporateClaim(claim); err != nil {
		fail(err)
		return
	}
	w.publishQueueLocked()

	promptText := acpClaimPromptText(claim)
	if w.toolStates != nil {
		w.toolStates.Reset()
	}
	var sessionStartStopReason string
	if w.fullHost != nil {
		w.fullHost.session.BeginExternalTurn(claim)
		if acpClaimResolvesAsk(claim) {
			w.fullHost.session.ClearExternalPendingAsk()
			if srv := w.srv.Load(); srv != nil {
				// Refresh before SetProcessingTurn so the active status frame
				// stamps AskPending: false instead of the stale pending ask.
				srv.RefreshPendingAsk()
			}
		}
		if !w.fullRevoked {
			startupContexts, stopReason := w.fullHost.session.TakeExternalStartupContext()
			sessionStartStopReason = stopReason
			if len(startupContexts) > 0 {
				parts := make([]string, 0, len(startupContexts)+1)
				parts = append(parts, startupContexts...)
				if promptText != "" {
					parts = append(parts, promptText)
				}
				promptText = strings.Join(parts, "\n\n")
			}
		}
	}
	stop := make(chan struct{})
	updates := newACPUpdates(claim.TurnID, w.emit, w.store.Append)
	if w.unwrapTool != nil {
		updates.setToolUnwrapper(w.unwrapTool)
	}
	if w.toolStates != nil {
		updates.setToolStateLookup(func(callID, toolName string) json.RawMessage {
			state, internalCallID := w.toolStates.Take(callID, toolName)
			if toolName == "ask_user" && w.fullHost != nil && internalCallID != "" && internalCallID != callID {
				w.fullHost.session.RebindExternalPendingAskCallID(internalCallID, callID)
			}
			return state
		})
	}
	run := &acpRun{
		id:      claim.TurnID,
		claim:   claim,
		updates: updates,
		done:    make(chan struct{}),
		stop:    stop,
	}
	w.active = run
	w.setProcessingTurn(run.id)
	w.emit(events.New(events.ExecutionStartedData{TurnID: run.id}))
	if sessionStartStopReason != "" {
		w.emit(events.New(events.WarningData{
			Source:  "hooks",
			Title:   "SessionStart hook stopped session",
			Message: sessionStartStopReason,
		}))
		w.settleLocked(run, acpclient.PromptResult{Reason: acp.StopReason(sessionStartStopReason)})
		return
	}
	results, err := w.child.StartPrompt(w.ctx, promptText)
	if err != nil {
		w.settleLocked(run, acpclient.PromptResult{Err: err})
		return
	}
	w.wg.Go(func() {
		result := w.awaitPrompt(results, stop, 5*time.Second)
		result = w.maybeRunTurnSeamCompaction(run, result, stop)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.settleLocked(run, result)
	})
}

// acpClaimResolvesAsk reports whether an admitted ACP turn answers any pending
// ask_user question (a human prompt or a non-human-note user steer).
func acpClaimResolvesAsk(claim agent.HeadlessInputClaim) bool {
	if claim.Kind != agent.HeadlessInputSteering {
		return true
	}
	for _, steer := range claim.Steering {
		if steer.Source == events.SteeringSourceUser && steer.SteeringKind != events.SteeringKindHumanNote {
			return true
		}
	}
	return false
}

// recoverInputs reconciles durable input left by a previous owner with the
// transcript at open, then records the completion rows recovery decided on.
// A start that a Stop named before its user row was written is recorded with
// that row and an interrupted completion; a dispatched-but-unconfirmed turn gets
// an uncertain completion with its explanation. Input that was not written down
// was not sent and is left to run.
func (w *acpWorker) recoverInputs() error {
	if w.input == nil || w.store == nil {
		return nil
	}
	index := w.store.TranscriptMutationIndex()
	converted := agent.HeadlessTranscriptIndex{
		Turns:       make(map[string]agent.HeadlessTranscriptTurn, len(index.Turns)),
		Completions: make(map[string]agent.HeadlessCompletion, len(index.Completions)),
	}
	for id, mark := range index.Turns {
		converted.Turns[id] = agent.HeadlessTranscriptTurn{
			TurnID:       mark.TurnID,
			StableTurnID: mark.StableTurnID,
			User:         mark.User,
			Steering:     mark.Steering,
			Failure:      mark.Failure,
		}
	}
	for id, mark := range index.Completions {
		converted.Completions[id] = agent.HeadlessCompletion{Status: mark.Status, Uncertain: mark.Uncertain}
	}
	recovery, err := w.input.RecoverTranscribed(converted)
	if err != nil {
		return fmt.Errorf("recover ACP input: %w", err)
	}
	completedTurns := make(map[string]bool, len(index.Completions))
	for turnID := range index.Completions {
		completedTurns[turnID] = true
	}
	for _, outcome := range recovery.Outcomes {
		status := acpbridge.StatusUncertain
		if outcome.Status == "interrupted" {
			status = acpbridge.StatusInterrupted
		}
		mark, hasMark := index.Turns[outcome.ClientMutationID]
		recordedUser := hasMark && mark.User && (mark.StableTurnID == "" || mark.StableTurnID == outcome.TurnID)
		completed := completedTurns[outcome.TurnID]
		switch {
		case outcome.WriteUserText != "" && !recordedUser && !completed:
			if err := w.store.BeginPromptTurn(outcome.TurnID); err != nil {
				return fmt.Errorf("recover ACP prompt turn %s: %w", outcome.TurnID, err)
			}
			// The journal keeps the original actor, so a recovered Manager
			// prompt keeps its sender link.
			actor := w.input.MutationActor(outcome.ClientMutationID)
			row := agent.HeadlessUserInputTurn(outcome.ClientMutationID, outcome.TurnID, outcome.WriteUserText, actor)
			if err := w.store.RecordPromptTurn(row); err != nil {
				return fmt.Errorf("recover ACP prompt turn %s: %w", outcome.TurnID, err)
			}
			if err := w.store.FinishPromptTurn(outcome.TurnID, status, outcome.Reason); err != nil {
				return fmt.Errorf("recover ACP prompt turn %s: %w", outcome.TurnID, err)
			}
			completedTurns[outcome.TurnID] = true
		case !completed:
			if err := w.store.FinishRecoveredPromptTurn(outcome.TurnID, status, outcome.Reason); err != nil {
				return fmt.Errorf("recover ACP prompt turn %s: %w", outcome.TurnID, err)
			}
			completedTurns[outcome.TurnID] = true
		}
		// The outcome is acknowledged only once the rows that settle it are
		// durable: the ack drops the journal's recovery copy, and a crash that
		// loses unsynced rows would drop the turn from both places.
		if err := w.store.SettleDurability(); err != nil {
			return fmt.Errorf("settle ACP recovery durability: %w", err)
		}
		if err := w.input.AcknowledgeRecoveryOutcome(outcome); err != nil {
			return fmt.Errorf("acknowledge ACP recovery outcome %s: %w", outcome.TurnID, err)
		}
	}
	return nil
}
