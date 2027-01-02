package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpdiag/diagwire"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/server"
)

type acpRun struct {
	release            func()
	id                 string
	claim              agent.HeadlessInputClaim
	updates            *acpUpdates
	done               chan struct{}
	stop               chan struct{}
	harnessExited      bool
	suppressUpdates    bool
	internalCompaction bool
	compactedThisTurn  bool
	compactionStatus   acp.CompactionStatus
}

const acpHarnessExited = "The harness exited. Saved history is available; start a new thread to continue."

type acpWorker struct {
	ctx             context.Context
	id              string
	stateDir        string
	profile         string
	turnObservation acpprofile.TurnObservation
	// launch is the binding this worker runs, without an error or a time: a
	// harness that ends on its own is classified against it.
	launch acplaunch.Input
	// serveDiag is where the worker's own [serve] lines go.
	serveDiag io.Writer
	store     *acpbridge.Store
	// input owns the durable turn-input journal shared with native sessions.
	// The root worker admits every turn verb through it; acpbridge remains the
	// vendor binding, transcript writer and legacy receipt store.
	input *agent.HeadlessClientMutationStore
	// inputProjection mirrors input for the lock-free queue sampler the server
	// calls during event commits. Emitting a queue change re-enters that
	// sampler while callers still hold mu, so it must never take mu itself.
	inputProjection atomic.Pointer[agent.HeadlessClientMutationStore]
	// srv is the serve path's server, installed once setup finishes. The
	// MCP surface reads it from its HTTP goroutines, which can serve calls
	// before the install, so both sides go through the atomic pointer and an
	// early emit just sees nil.
	srv        atomic.Pointer[server.Server]
	retirement atomic.Pointer[agent.RetirementController]
	// delegates is the delegate lifecycle controller this worker hosts, and
	// driver the runtime it drives. Both are published once setup binds them.
	delegates               atomic.Pointer[acpdelegate.Controller]
	driver                  *acpDelegateDriver
	surfaces                *acpMCPService
	fullHost                *acpFullHost
	fullRevoked             bool
	toolStates              *acpToolStateCache
	unwrapTool              func(name string, rawInput json.RawMessage) (string, json.RawMessage, bool)
	autoApprovePermission   func(acp.RequestPermissionRequest) (acp.PermissionOptionId, bool)
	compactCommandAvailable atomic.Bool
	// shuttingDown fences new admissions and new turns once the shutdown starts.
	shuttingDown atomic.Bool
	// intentional records that the shutdown was requested, not signalled: only a
	// requested shutdown durably closes every child.
	intentional       atomic.Bool
	mu                sync.Mutex // Serializes admission, observed items, and the terminal boundary.
	child             *acpclient.Session
	active            *acpRun
	pendingCompaction *acpPendingCompaction
	dead              bool
	pending           map[string]*acpPendingPermission
	nextPermission    uint64
	wg                sync.WaitGroup
	// receiptFallbackTurn and receiptFallbackMutation scope a degraded
	// mutation-status answer after a journal fault: only the turn or mutation
	// that crossed the failed boundary is withheld.
	receiptFallbackTurn     string
	receiptFallbackMutation string
	// Queue notifications follow the committed queue state. The signature
	// includes the revision and identities so an unchanged projection emits
	// nothing.
	lastQueueSignature string
	queueSigSeeded     bool
}

func (w *acpWorker) emit(event events.SessionEvent) {
	event.SessionID = w.id
	// A surface call can reach a tool before setup installs the server. There
	// are no subscribers then, so the event has nowhere to go.
	if srv := w.srv.Load(); srv != nil {
		srv.RecordAppEvent(event)
	}
}

func (w *acpWorker) setProcessingTurn(turnID string) {
	if srv := w.srv.Load(); srv != nil {
		srv.SetProcessingTurn(turnID)
	}
}

func (w *acpWorker) setProcessing(on bool) {
	if srv := w.srv.Load(); srv != nil {
		srv.SetProcessing(on)
	}
}

func (w *acpWorker) setHarnessFailure(text string) {
	if srv := w.srv.Load(); srv != nil {
		srv.SetACPHarnessFailure(text)
	}
}

func (w *acpWorker) Update(_ context.Context, n acp.SessionNotification) error {
	if n.Update.AvailableCommandsUpdate != nil {
		w.observeAvailableCommands(n.Update.AvailableCommandsUpdate)
	}
	if n.Update.CompactionUpdate != nil {
		w.observeCompactionUpdate(n.Update.CompactionUpdate)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active == nil || w.active.suppressUpdates {
		return nil
	}
	return w.active.updates.Apply(n.Update)
}

func acpWireTurnStatus(status acpbridge.ReceiptStatus) string {
	switch status {
	case acpbridge.StatusCompleted:
		return appwire.TurnStatusCompleted
	case acpbridge.StatusInterrupted, acpbridge.StatusUncertain:
		return appwire.TurnStatusInterrupted
	case acpbridge.StatusFailed:
		return appwire.TurnStatusFailed
	default:
		return appwire.TurnStatusInProgress
	}
}

func acpEngineExecutionState(status acpbridge.ReceiptStatus) string {
	switch status {
	case acpbridge.StatusInterrupted:
		return "interrupted"
	case acpbridge.StatusFailed:
		return "failed"
	case acpbridge.StatusUncertain:
		return "uncertain"
	default:
		return "terminal"
	}
}

func (w *acpWorker) unavailableLocked() bool { return w.dead || w.child == nil || w.ctx.Err() != nil }

// promptLive reports whether a prompt is in flight, so the MCP surface can
// refuse a mutating call that has no live prompt to belong to. The service
// reads it per call; it is never captured at session start.
func (w *acpWorker) promptLive() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.active != nil && !w.active.internalCompaction
}

// activeTurnID names the parent turn a delegated start belongs to. It is read
// while the turn is live, so the delegate journal records the turn that
// admitted the child.
func (w *acpWorker) activeTurnID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active == nil || w.active.internalCompaction {
		return ""
	}
	return w.active.id
}

func (w *acpWorker) settleLocked(run *acpRun, result acpclient.PromptResult) {
	status, reason := acpbridge.StatusCompleted, string(result.Reason)
	loginRequired := errors.Is(result.Err, acpclient.ErrAuthenticationRequired)
	if err := run.updates.Flush(); err != nil || (result.Err != nil && !loginRequired) {
		status, reason = acpbridge.StatusUncertain, "The harness stopped before its outcome was confirmed. Check the workspace before sending more work."
	} else if loginRequired {
		status, reason = acpbridge.StatusFailed, acpclient.ErrAuthenticationRequired.Error()
	} else {
		switch result.Reason {
		case acp.StopReasonEndTurn:
		case acp.StopReasonCancelled:
			status = acpbridge.StatusInterrupted
		default:
			status = acpbridge.StatusFailed
		}
	}
	finishErr := w.store.FinishPromptTurn(run.id, status, reason)
	var completeErr error
	// Only retire the input execution once the transcript completion row is
	// durable; otherwise recovery keeps the pending turn and closes it later.
	if finishErr == nil && w.input != nil {
		completeErr = w.input.CompleteTurn(run.claim, acpEngineExecutionState(status))
	}
	if finishErr != nil || completeErr != nil {
		status = acpbridge.StatusUncertain
		w.setReceiptFallbackLocked(run.id, "")
	}
	if loginRequired || status == acpbridge.StatusCompleted {
		w.turnObservation.RecordLoginRequired(loginRequired)
	}
	if status == acpbridge.StatusUncertain {
		if !w.dead && w.child != nil {
			w.wg.Go(func() { _ = w.child.Close() })
		}
		w.dead = true
		w.setHarnessFailure("The last turn's outcome is unknown. Check the workspace. Start a new thread to continue.")
	} else if run.harnessExited {
		w.setHarnessFailure(acpHarnessExited)
	}
	w.emit(events.New(events.ExecutionEndedData{TurnID: run.id, Status: acpWireTurnStatus(status)}))
	if w.pendingCompaction != nil && w.pendingCompaction.TurnID == run.id {
		w.pendingCompaction = nil
	}
	if run.release != nil {
		defer run.release()
	}
	w.active = nil
	close(run.done)
	started := false
	if !w.dead && !w.shuttingDown.Load() && w.ctx.Err() == nil {
		w.startNextLocked()
		started = w.active != nil
	}
	w.publishQueueLocked()
	if !started {
		w.setProcessing(false)
	}
}

// acpReplayedReceipts reports mutation-status receipts with the replay
// disposition the ACP status endpoint has always used for earlier mutations.
func acpReplayedReceipts(receipts []appwire.MutationReceipt) []appwire.MutationReceipt {
	if len(receipts) == 0 {
		return receipts
	}
	out := make([]appwire.MutationReceipt, len(receipts))
	for i, receipt := range receipts {
		receipt.Disposition = appwire.MutationDispositionReplayed
		out[i] = receipt
	}
	return out
}

// clientMutationStatus answers evener/mutation/status from the live input
// journal plus legacy acp.json receipts, or from the durable snapshots after a
// journal fault with the failed turn and mutation withheld.
func (w *acpWorker) clientMutationStatus(keys []string) []appwire.MutationReceipt {
	w.mu.Lock()
	failedTurn, failedMutation := w.receiptFallbackTurn, w.receiptFallbackMutation
	w.mu.Unlock()
	if failedTurn != "" || failedMutation != "" {
		return w.receiptsExcept(failedTurn, failedMutation)(keys)
	}
	var legacy []appwire.MutationReceipt
	if w.store != nil {
		legacy = w.store.MutationStatus(keys)
	}
	var native []appwire.MutationReceipt
	if input := w.inputProjection.Load(); input != nil {
		native = acpReplayedReceipts(input.MutationStatus(keys))
	}
	return agent.MergeMutationReceipts(keys, legacy, native)
}

// A failed journal rename may be visible without a successful sync. Only the
// turn or mutation that crossed the failed boundary is unsafe to acknowledge.
func (w *acpWorker) receiptsExcept(failedTurn, failedMutation string) func([]string) []appwire.MutationReceipt {
	return func(keys []string) []appwire.MutationReceipt {
		receipts, err := acpbridge.ReadMutationStatus(w.stateDir, schema.SessionMeta{ID: w.id, ACPHarness: w.profile}, keys)
		if err != nil {
			return nil
		}
		// Legacy turns live in acp.json and engine-owned input in
		// mutations/<id>.json. A fault can cross either journal, so the
		// fallback answers both stores and drops only the turn or mutation that
		// crossed the failed boundary.
		nativeReceipts, err := agent.ReadPersistedClientMutationStatus(w.stateDir, w.id, keys)
		if err != nil {
			// The native journal is one input, not the whole answer: a snapshot
			// that cannot be read must not discard the acp.json turn receipts
			// the caller can still rely on.
			nativeReceipts = nil
		}
		receipts = agent.MergeMutationReceipts(keys, receipts, acpReplayedReceipts(nativeReceipts))
		return slices.DeleteFunc(receipts, func(r appwire.MutationReceipt) bool {
			return failedTurn != "" && r.TurnID == failedTurn || failedMutation != "" && r.ClientMutationID == failedMutation
		})
	}
}

func (w *acpWorker) setReceiptFallbackLocked(failedTurn, failedMutation string) {
	w.receiptFallbackTurn, w.receiptFallbackMutation = failedTurn, failedMutation
}

// Admission cannot be proven once its journal or transcript write faults.
func (w *acpWorker) retireLocked(failedTurn, failedMutation string) {
	w.setReceiptFallbackLocked(failedTurn, failedMutation)
	if !w.dead && w.child != nil {
		w.wg.Go(func() { _ = w.child.Close() })
	}
	w.dead = true
	w.setHarnessFailure("The harness could not record this turn. Saved history is available; start a new thread to continue.")
}

func (w *acpWorker) interrupt(_ context.Context, p appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	w.mu.Lock()
	if w.store != nil {
		if _, legacy := w.store.Lookup(p.ClientMutationID); legacy {
			receipt, fresh, err := w.store.Interrupt(p.ClientMutationID, "")
			w.mu.Unlock()
			if err != nil {
				return appwire.TurnInterruptResponse{}, legacyACPAdmissionError(err)
			}
			return appwire.TurnInterruptResponse{Receipt: receipt.MutationReceipt(w.id, p.ClientMutationID, !fresh)}, nil
		}
	}
	if _, err := w.ensureInputLocked(); err != nil {
		w.mu.Unlock()
		normalized := agent.NormalizeClientMutationError(p.ClientMutationID, err)
		return appwire.TurnInterruptResponse{}, normalized
	}
	active := w.active
	store := w.store
	sample := agent.HeadlessInterruptSample{
		Running:           active != nil,
		SessionProcessing: active != nil,
		ExecutionRunning:  active != nil,
		// Always bind the callback: a new turn can start between this sample
		// and the fence reservation, and the fence then targets that turn.
		CancelAndWait: w.cancelActiveAndWait,
	}
	if store != nil {
		// The Stop's finalization retires the pending execution against
		// transcript rows; they must be durable first, or a crash that loses
		// them would drop the prompt from both the transcript and the
		// journal. No store means no rows to vouch for.
		sample.DurabilityProbe = store.SettleDurability
	}
	if active != nil {
		sample.ExecutionTurnID = active.id
	}
	input := w.input
	w.mu.Unlock()

	response, err := input.InterruptTurn(p, sample)
	if err != nil {
		normalized := agent.NormalizeClientMutationError(p.ClientMutationID, err)
		if acpPersistenceError(normalized) {
			w.mu.Lock()
			if !w.unavailableLocked() {
				turnID := ""
				if active != nil {
					turnID = active.id
				}
				w.retireLocked(turnID, p.ClientMutationID)
			}
			w.mu.Unlock()
		}
		return response, normalized
	}
	w.mu.Lock()
	w.publishQueueLocked()
	w.mu.Unlock()
	if w.fullHost != nil {
		w.fullHost.session.ClearExternalPendingAsk()
		if srv := w.srv.Load(); srv != nil {
			srv.RefreshPendingAskAndNotify()
		}
	}
	return response, nil
}

// cancelActiveAndWait cancels the prompt that is running when Stop's cancel
// callback runs and waits for it to settle, so a turn that started between the
// sample and the fence is the one cancelled. The latch and the cancel signal
// happen before any child drain, matching the native worker's parent-first
// order.
func (w *acpWorker) cancelActiveAndWait() {
	w.mu.Lock()
	active := w.active
	if active == nil {
		w.mu.Unlock()
		return
	}
	var drain func()
	if controller := w.delegates.Load(); controller != nil {
		// Latch the turn and its children under w.mu: a redelivered interrupt
		// keeps its recorded target, never the turn now running.
		drain = controller.LatchParentTurnInterrupt(active.id)
	}
	if w.fullHost != nil {
		// Clear pending ask before signalling stop so settleLocked's idle
		// thread/status/changed notification stamps AskPending: false.
		w.fullHost.session.ClearExternalPendingAsk()
		if srv := w.srv.Load(); srv != nil {
			srv.RefreshPendingAsk()
		}
	}
	if active.stop != nil && !w.unavailableLocked() {
		close(active.stop)
		active.stop = nil
	}
	done := active.done
	w.mu.Unlock()
	if drain != nil {
		drain()
	}
	<-done
}

// Only this run's waiter may send its cancel. The next prompt cannot start
// until the waiter returns and settles this one, even if the peer finishes first.
func (w *acpWorker) awaitPrompt(results <-chan acpclient.PromptResult, stop <-chan struct{}, stopGrace time.Duration) acpclient.PromptResult {
	select {
	case r := <-results:
		return r
	case <-stop:
	}
	timeout, cancel := context.WithTimeout(w.ctx, stopGrace)
	err := w.child.Cancel(timeout)
	cancel()
	if err == nil {
		timer := time.NewTimer(stopGrace)
		defer timer.Stop()
		select {
		case r := <-results:
			return r
		case <-w.ctx.Done():
		case <-timer.C:
		}
	}
	w.mu.Lock()
	w.dead = true
	if w.active != nil {
		w.active.harnessExited = true
	}
	w.mu.Unlock()
	_ = w.child.Close()
	return <-results
}

func (w *acpWorker) observeExit(child *acpclient.Session) {
	w.wg.Go(func() {
		<-child.Done()
		w.mu.Lock()
		if !w.dead && w.ctx.Err() == nil {
			if w.active == nil {
				w.setHarnessFailure(acpHarnessExited)
			} else {
				// Settlement publishes the exit after recording the turn's outcome.
				w.active.harnessExited = true
			}
		}
		w.dead = true
		w.mu.Unlock()
		// A turn's settlement may already have retired the worker, so the
		// diagnostic never depends on w.dead. A shutdown skips even Ended's
		// bounded wait for the harness's last stderr.
		if w.ctx.Err() == nil {
			w.recordHarnessEnd(child.Ended())
		}
	})
}

// recordHarnessEnd keeps the diagnostic of a harness that ended on its own in
// the profile's history, beside the thread, and on the thread's read. An end
// Evener caused (shutdown, Stop, a journal fault), or any end once the
// worker's context is done, leaves nothing. It runs outside w.mu and after
// observeExit's failure title, so it never delays a title, and the worker's
// context bounds the agent version probe, so teardown cancels it. A record or
// save that fails is logged and never changes the thread's outcome.
func (w *acpWorker) recordHarnessEnd(ended *acpclient.LaunchError) {
	if ended == nil || !ended.Exit.Confirmed || ended.Exit.ByEvener || w.ctx.Err() != nil {
		return
	}
	in := w.launch
	in.Err = ended
	d, ok := recordLaunchDiagnostic(w.ctx, w.serveDiag, in)
	if !ok {
		return
	}
	w.keepHarnessFailure(d, "ACP harness exit")
}

// keepHarnessFailure saves d beside the thread and publishes it on the thread's
// read. A save that fails is logged under what and never stops the publish.
func (w *acpWorker) keepHarnessFailure(d acpdiag.Diagnostic, what string) {
	if err := acpbridge.SaveHarnessFailure(w.stateDir, w.id, d); err != nil {
		serveLogf(w.serveDiag, w.id, "%s: could not save the thread's harness failure: %v", what, err)
	}
	wire := diagwire.Wire(d)
	if srv := w.srv.Load(); srv != nil {
		srv.SetACPHarnessDiagnostic(&wire, acpdiag.Render(d))
	}
}

func (w *acpWorker) close() {
	w.drainDelegates()
	w.mu.Lock()
	w.dead = true
	child := w.child
	w.mu.Unlock()
	if child != nil {
		_ = child.Close()
	}
	w.wg.Wait()
}

// closeAndReleaseStore drains the worker, stops the private MCP service and
// ToolsOnly host while the session livelock is still held, and releases store
// ownership before shutdown releases the listener dial lock so a replacement
// worker never races teardown.
func (w *acpWorker) closeAndReleaseStore() error {
	w.close()
	w.surfaces.Close()
	w.fullHost.Close()
	if w.store == nil {
		return nil
	}
	return w.store.Close()
}

// drainDelegates closes every resident delegated child before the worker
// returns. A requested shutdown also durably closes each child, so a later
// worker finds nothing to resume; the driver can confirm an exit the
// controller's own close timed out on, so the journal records that closure
// afterwards. A bare signal retires the processes and leaves a resumable child
// re-enterable.
func (w *acpWorker) drainDelegates() {
	controller := w.delegates.Load()
	if controller == nil || w.driver == nil {
		return
	}
	intentional := w.intentional.Load()
	if intentional {
		controller.ShutdownChildren(context.Background())
	}
	w.driver.closeAll()
	if intentional {
		controller.ShutdownChildren(context.Background())
	}
}
