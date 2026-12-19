package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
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
	id            string
	updates       *acpUpdates
	done          chan struct{}
	stop          chan struct{}
	harnessExited bool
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
	// srv is the serve path's server, installed once setup finishes. The
	// MCP surface reads it from its HTTP goroutines, which can serve calls
	// before the install, so both sides go through the atomic pointer and an
	// early emit just sees nil.
	srv atomic.Pointer[server.Server]
	// delegates is the delegate lifecycle controller this worker hosts, and
	// driver the runtime it drives. Both are published once setup binds them.
	delegates atomic.Pointer[acpdelegate.Controller]
	driver    *acpDelegateDriver
	// shuttingDown fences new admissions and new turns once the shutdown starts.
	shuttingDown atomic.Bool
	// intentional records that the shutdown was requested, not signalled: only a
	// requested shutdown durably closes every child.
	intentional    atomic.Bool
	mu             sync.Mutex // Serializes admission, observed items, and the terminal boundary.
	child          *acpclient.Session
	active         *acpRun
	dead           bool
	pending        map[string]*acpPendingPermission
	nextPermission uint64
	wg             sync.WaitGroup
}

func (w *acpWorker) emit(event events.SessionEvent) {
	event.SessionID = w.id
	// A surface call can reach a tool before setup installs the server. There
	// are no subscribers then, so the event has nowhere to go.
	if srv := w.srv.Load(); srv != nil {
		srv.RecordAppEvent(event)
	}
}

func (w *acpWorker) Update(_ context.Context, n acp.SessionNotification) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active == nil {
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

func acpAdmissionError(err error) error {
	if errors.Is(err, acpbridge.ErrBusy) {
		return appwire.TargetBusy(err.Error())
	}
	if errors.Is(err, acpbridge.ErrConflict) {
		return appwire.Conflict(err.Error())
	}
	return err
}

func (w *acpWorker) start(p appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	var out appwire.TurnStartResponse
	parts := make([]string, 0, len(p.Input))
	for _, item := range p.Input {
		if item.Type != "text" || len(item.Mentions) != 0 {
			return out, appwire.InvalidParams("this ACP harness accepts plain text only")
		}
		parts = append(parts, item.Text)
	}
	if p.ExpectedAskRevision != nil || p.ExpectedAskBootGeneration != "" {
		return out, appwire.InvalidParams("this thread does not accept native answers")
	}
	text := strings.Join(parts, "\n")
	payload, err := json.Marshal(p.Input)
	if err != nil {
		return out, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.shuttingDown.Load() {
		// A turn admitted before the shutdown replays its receipt; a new one is
		// refused, so the drain never races a fresh prompt.
		if _, known := w.store.Lookup(p.ClientMutationID); !known {
			return out, acpShuttingDownRefusal()
		}
	}
	if w.unavailableLocked() {
		if _, known := w.store.Lookup(p.ClientMutationID); !known {
			return out, appwire.Unavailable("the ACP harness is unavailable; saved history is readable").NotAccepted(p.ClientMutationID)
		}
	}
	if p.RequireIdle {
		if _, known := w.store.Lookup(p.ClientMutationID); !known && (w.active != nil || len(w.pending) > 0) {
			return out, appwire.TargetBusy("target session is busy").NotAccepted(p.ClientMutationID)
		}
	}
	r, fresh, err := w.store.Begin(p.ClientMutationID, text, payload)
	if err != nil {
		if w.store.Fault() != nil {
			w.retireLocked("", p.ClientMutationID)
		}
		return out, acpAdmissionError(err)
	}
	out = appwire.TurnStartResponse{Turn: appwire.Turn{ID: r.TurnID, Status: acpWireTurnStatus(r.Status)}, Receipt: r.MutationReceipt(w.id, p.ClientMutationID, !fresh)}
	if !fresh {
		return out, nil
	}
	stop := make(chan struct{})
	run := &acpRun{id: r.TurnID, updates: newACPUpdates(r.TurnID, w.emit, w.store.Append), done: make(chan struct{}), stop: stop}
	w.active = run
	w.srv.Load().SetProcessingTurn(run.id)
	w.emit(events.New(events.ExecutionStartedData{TurnID: run.id}))
	results, err := w.child.StartPrompt(w.ctx, text)
	if err != nil {
		w.settleLocked(run, acpclient.PromptResult{Err: err})
		return out, nil
	}
	w.wg.Go(func() {
		result := w.awaitPrompt(results, stop, 5*time.Second)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.settleLocked(run, result)
	})
	return out, nil
}

func (w *acpWorker) unavailableLocked() bool { return w.dead || w.child == nil || w.ctx.Err() != nil }

// promptLive reports whether a prompt is in flight, so the MCP surface can
// refuse a mutating call that has no live prompt to belong to. The service
// reads it per call; it is never captured at session start.
func (w *acpWorker) promptLive() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.active != nil
}

// activeTurnID names the parent turn a delegated start belongs to. It is read
// while the turn is live, so the delegate journal records the turn that
// admitted the child.
func (w *acpWorker) activeTurnID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active == nil {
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
	err := w.store.Finish(run.id, status, reason)
	if err != nil {
		status = acpbridge.StatusUncertain
		w.srv.Load().SetClientMutationStatusFunc(w.receiptsExcept(run.id, ""))
	}
	if loginRequired || status == acpbridge.StatusCompleted {
		w.turnObservation.RecordLoginRequired(loginRequired)
	}
	if status == acpbridge.StatusUncertain {
		if !w.dead {
			w.wg.Go(func() { _ = w.child.Close() })
		}
		w.dead = true
		w.srv.Load().SetACPHarnessFailure("The last turn's outcome is unknown. Check the workspace. Start a new thread to continue.")
	} else if run.harnessExited {
		w.srv.Load().SetACPHarnessFailure(acpHarnessExited)
	}
	w.emit(events.New(events.ExecutionEndedData{TurnID: run.id, Status: acpWireTurnStatus(status)}))
	w.active = nil
	close(run.done)
	w.srv.Load().SetProcessing(false)
}

// A failed journal rename may be visible without a successful sync. Only the
// turn or mutation that crossed the failed boundary is unsafe to acknowledge.
func (w *acpWorker) receiptsExcept(failedTurn, failedMutation string) func([]string) []appwire.MutationReceipt {
	return func(keys []string) []appwire.MutationReceipt {
		receipts, err := acpbridge.ReadMutationStatus(w.stateDir, schema.SessionMeta{ID: w.id, ACPHarness: w.profile}, keys)
		if err != nil {
			return nil
		}
		// The vendor turns live in acp.json and the headless human surfaces in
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
		receipts = agent.MergeMutationReceipts(keys, receipts, nativeReceipts)
		return slices.DeleteFunc(receipts, func(r appwire.MutationReceipt) bool {
			return failedTurn != "" && r.TurnID == failedTurn || failedMutation != "" && r.ClientMutationID == failedMutation
		})
	}
}

// Admission cannot be proven once its journal or transcript write faults.
func (w *acpWorker) retireLocked(failedTurn, failedMutation string) {
	w.srv.Load().SetClientMutationStatusFunc(w.receiptsExcept(failedTurn, failedMutation))
	if !w.dead {
		w.wg.Go(func() { _ = w.child.Close() })
	}
	w.dead = true
	w.srv.Load().SetACPHarnessFailure("The harness could not record this turn. Saved history is available; start a new thread to continue.")
}

func (w *acpWorker) interrupt(_ context.Context, p appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	var out appwire.TurnInterruptResponse
	w.mu.Lock()
	id := ""
	if w.active != nil {
		id = w.active.id
	}
	r, fresh, err := w.store.Interrupt(p.ClientMutationID, id)
	if err != nil {
		if !w.unavailableLocked() && w.store.Fault() != nil {
			w.retireLocked(id, p.ClientMutationID)
		}
		w.mu.Unlock()
		return out, acpAdmissionError(err)
	}
	out.Receipt = r.MutationReceipt(w.id, p.ClientMutationID, !fresh)
	var drain func()
	if controller := w.delegates.Load(); controller != nil {
		// Latch the turn and its children under w.mu: a redelivered interrupt
		// keeps its recorded target, never the turn now running.
		drain = controller.LatchParentTurnInterrupt(r.TurnID)
	}
	if fresh && !w.unavailableLocked() && w.active.stop != nil {
		// The parent's cancel goes out before any child's stop budget is spent,
		// and the drain below runs outside w.mu so its turn can settle.
		close(w.active.stop)
		w.active.stop = nil
	}
	w.mu.Unlock()
	if drain != nil {
		drain()
	}
	return out, nil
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
	w.active.harnessExited = true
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
				w.srv.Load().SetACPHarnessFailure(acpHarnessExited)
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
	w.srv.Load().SetACPHarnessDiagnostic(&wire, acpdiag.Render(d))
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

// closeAndReleaseStore drains the worker and releases the store's session
// ownership before shutdown releases the listener dial lock, so a replacement
// launched as the lock clears can mint the session livelock.
func (w *acpWorker) closeAndReleaseStore() error {
	w.close()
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
