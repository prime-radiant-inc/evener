package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/atif"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
)

// Close shuts the session down once (subsequent calls are no-ops via
// closeOnce). It marks the session closing/closed, cancels in-flight
// LLM calls, cleans up the environment (killing child processes), runs the
// SessionEnd hooks, emits EventSessionEnd with the final state, closes
// subagents, the MCP manager, and the transcript, closes the root-owned artifact
// store after descendant shutdown, exports the ATIF trajectory when configured
// for the root session, waits for in-flight event emitters to finish, and closes
// the events channel. The bundled skills live in a content-addressed cache
// shared with every other process, so Close leaves it in place.
func (s *Session) Close() {
	s.close(context.Background(), closeOptions{cleanupEnv: true})
}

// CloseForShutdown closes the session with a terminal lifecycle boundary.
// A cancelled in-flight turn may already have published an interrupted idle
// boundary; that boundary must not suppress the session's closed notification.
//
// The close reports Claude's "prompt_input_exit": a daemon shutdown while the
// user's prompt was up is the one provable form of the user exiting a session.
// releaseRuntimeOnce downgrades it to "other" when the session still had work in
// flight (a pending ask, an in-flight turn, a running job or delegate), because
// then the user did not exit a prompt — the session died under work.
func (s *Session) CloseForShutdown() {
	s.close(context.Background(), closeOptions{cleanupEnv: true, forceTerminal: true, reason: sessionEndPromptInputExit})
}

// CloseWithReason closes the session and reports the given Claude session end
// reason to SessionEnd hooks. Evener can prove only "clear" (a thread clear
// replaced this identity); every other caller passes nothing, which reaches the
// hooks as Claude's "other". An unrecognized reason is reduced to "other" too,
// so a hook matched on a reason evener cannot prove never fires on a guess.
func (s *Session) CloseWithReason(reason string) {
	s.close(context.Background(), closeOptions{cleanupEnv: true, reason: reason})
}

type closeOptions struct {
	cleanupEnv    bool
	forceTerminal bool
	// reason is the Claude session end reason ("clear", "resume", "logout",
	// "prompt_input_exit", "other"). Empty means "other": the normal close paths
	// can prove no reason, and SessionEnd must not claim one they cannot.
	reason string
}

// claudeSessionEndReasons is Claude's closed session end vocabulary. A hook
// matcher targets exactly one of these words.
var claudeSessionEndReasons = map[string]bool{
	"clear":             true,
	"resume":            true,
	"logout":            true,
	"prompt_input_exit": true,
	"other":             true,
}

// sessionEndPromptInputExit is Claude's reason for a session the user ended
// while prompt input was up. The daemon's shutdown close reports it when the
// session is provably idle.
const sessionEndPromptInputExit = "prompt_input_exit"

// claudeSessionEndReason maps a caller's reason onto Claude's vocabulary. Evener
// proves two of these words: "clear" (a thread clear replaced this identity) and
// "prompt_input_exit" (a shutdown close with the session idle and no work in
// flight). "resume" and "logout" are accepted here but never sent by any caller,
// because evener has no resume/logout event to prove them from. An empty or
// unrecognized reason is "other" rather than a word a hook would act on.
func claudeSessionEndReason(reason string) string {
	trimmed := strings.TrimSpace(reason)
	if claudeSessionEndReasons[trimmed] {
		return trimmed
	}
	return "other"
}

// idleForPromptExit reports whether the session is idle enough for Claude's
// "prompt_input_exit" to be true: no in-flight turn, no running job or
// delegate, and no turn that was just cut short. A pending ask does NOT count —
// a question on screen is the most literal case of the user exiting while
// prompt input was visible.
//
// It reads every facet before releaseRuntimeOnce mutates any of them.
func (s *Session) idleForPromptExit() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	// turnInterrupted is the marker that survives the interrupt branch's own
	// settle: that settle sets SessionIdle and clears the pending ask, so
	// without this a turn killed mid-stream would read as an idle prompt.
	idle := s.state != SessionProcessing && !s.closing && !s.turnInterrupted && s.requestedCompaction == nil
	s.mu.Unlock()
	if !idle {
		return false
	}
	// The gates the idle-runtime release itself applies
	// (idleReleasePregatesClear), so a claim made here and a release that path
	// would refuse cannot disagree: a running job, a pending terminal flush, a
	// watch send still owed, a running child, or an unconsumed delivery, close,
	// or restore residue all mean the prompt was not the only thing left
	// standing. Queued input, undelivered notifications, and undealt attention
	// count too.
	return s.idleReleasePregatesClear() && !s.sessionWorkPending()
}

// releaseRuntime runs the session's single one-time teardown under an explicit
// policy. A prior terminal close or non-terminal release owns the pass, so a
// later deferred Close can never run a destructive second pass. Terminal
// callers keep the void/logging contract; a retirement caller gets the cleanup
// errors back.
func (s *Session) releaseRuntime(ctx context.Context, options closeOptions, policy runtimeReleasePolicy) error {
	var releaseErr error
	ran := false
	s.closeOnce.Do(func() {
		ran = true
		releaseErr = s.releaseRuntimeOnce(ctx, options, policy)
		if le, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment); ok && !sameEnvironment(le, s.parentSharedEnv) {
			le.CloseAppsDir()
		}
	})
	if !ran {
		// A terminal Close or an earlier release already owns the one pass.
		// Terminal callers keep their void/no-op contract; a retirement caller
		// must see that its release did not happen.
		if policy == releaseRetirement {
			return errRetirementTeardownSpent
		}
		return nil
	}
	return releaseErr
}

// close is the terminal-policy helper retained for internal callers and tests
// that shuts a session down without needing the cleanup error.
func (s *Session) close(ctx context.Context, options closeOptions) {
	_ = s.releaseRuntime(ctx, options, releaseTerminal)
}

// eventJoinSignals are the completion signals for the three event-stream
// producer groups. observeEventStreamJoins starts them once admissions close,
// before serial teardown can spend the close budget.
type eventJoinSignals struct {
	toolEvents <-chan struct{}
	senders    <-chan struct{}
	frontier   <-chan struct{}
}

// observeEventStreamJoins starts observing the three event-stream wait groups
// and returns channels that close when each group drains. Call it right after
// beginClosing shuts admissions, before serial teardown can spend the close
// budget, and pass the result to closeEventStream as teardown-local state.
func (s *Session) observeEventStreamJoins() eventJoinSignals {
	return eventJoinSignals{
		toolEvents: closedWhenDone(&s.toolEventsWG),
		senders:    closedWhenDone(&s.sendersWG),
		frontier:   closedWhenDone(&s.frontierEmitterWG),
	}
}

func closedWhenDone(wg *sync.WaitGroup) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		wg.Wait()
	}()
	return done
}

// joinWithinCloseBudget waits for joined, reporting false when the close
// cascade's shared budget expires before the join completes. A ready completion
// signal wins over a spent budget: a group that already drained must not be
// reported abandoned just because teardown spent the budget before observing
// the join. The joins exist for DELIVERY ORDERING — an in-flight tool's end
// event, a detached emitter's event, reaching the stream before it closes —
// which is a nicety, not a safety property:
// sendEvent takes eventStream.mu and re-checks stream.closed, so a straggler that
// emits after this gives up is dropped, never a send on a closed channel.
//
// Weighed against that: a goroutine parked in an operation nothing can cancel
// (an uncancellable tool call in a delegate the drain has already abandoned)
// holds the WaitGroup forever, and an unbounded join converts a bounded drain
// into an unbounded process. Losing an event that was never going to arrive is
// the cheaper failure.
//
// The observation goroutine started by observeEventStreamJoins holds nothing
// and exits the moment its WaitGroup drains.
func (s *Session) joinWithinCloseBudget(ctx context.Context, joined <-chan struct{}) bool {
	select {
	case <-joined:
		return true
	default:
	}
	select {
	case <-joined:
		return true
	case <-ctx.Done():
		select {
		case <-joined:
			return true
		default:
			return false
		}
	}
}

// emitCloseBudgetWarning reports the close phases whose joins the spent close
// budget abandoned. One close produces one diagnostic naming the session,
// timestamp, and every abandoned phase. It stamps Source/Title/Hint explicitly
// so downstream rendering needs no keyword classification, attempts to persist
// the warning to the session event log independent of the transcript, and
// appends the observed log outcome to the hint.
func (s *Session) emitCloseBudgetWarning(budgetCtx context.Context, phases []string) {
	message := fmt.Sprintf("session %s at %s: close budget expired; close stopped waiting for %s; late events may be dropped",
		s.id, time.Now().UTC().Format(time.RFC3339), strings.Join(phases, ", "))
	cutoff := time.Now().Add(closeBudgetLogWriteGrace)
	if budgetCtx != nil {
		if deadline, ok := budgetCtx.Deadline(); ok {
			cutoff = deadline.Add(closeBudgetLogWriteGrace)
		}
	}
	logPath, logErr := s.appendCloseBudgetLog(message, cutoff)
	info := diagnostic.CloseBudgetInfo()
	info.Hint = closeBudgetWarningHint(logPath, logErr)
	s.emit(events.WarningData{
		Message: message,
		Source:  string(info.Source),
		Code:    events.WarningCodeSessionCloseBudget,
		Title:   info.Title,
		Hint:    info.Hint,
	})
}

// closeBudgetLogWriteGrace is added to the inherited close deadline to form the
// shared cutoff for the best-effort session-log line. A small JSONL append
// takes microseconds on healthy storage, and a stalled state directory must
// not hold close open; sharing the cutoff keeps a cascade with several stalled
// sessions from paying a fresh grace per serial teardown.
const closeBudgetLogWriteGrace = time.Second

var (
	errSessionLogAppendTimeout = errors.New("session log append timed out")
	errSessionLogAppendSkipped = errors.New("session log append skipped: grace period elapsed")
)

// closeBudgetWarningHint appends the log outcome the emitter actually knows:
// the written path, a returned write failure, a skipped append when the grace
// period had already elapsed, or an unconfirmed result when an in-flight
// append outlived the grace deadline and could still complete.
func closeBudgetWarningHint(logPath string, logErr error) string {
	hint := diagnostic.CloseBudgetInfo().Hint
	switch {
	case errors.Is(logErr, errSessionLogAppendSkipped):
		return hint + " The session log append was skipped because its grace period had already elapsed; no entry was written."
	case errors.Is(logErr, errSessionLogAppendTimeout):
		return hint + " The close warning's session log entry is unconfirmed at the deadline; check the session log at " + logPath + "."
	case logErr != nil:
		if reason := delivery.SanitizeWarningText(logErr.Error()); reason != "" {
			return hint + " The close warning has no session log entry. The session log write failed: " + reason + "."
		}
		return hint + " The close warning has no session log entry."
	default:
		return hint + " The close warning was written to the session log at " + logPath + "."
	}
}

// appendCloseBudgetLog records the warning in the session's event log with a
// one-shot append, avoiding a reload of the existing log. It returns the log
// path and nil when the entry was written; on failure it returns any known log
// path with the error so the caller can distinguish a returned write failure,
// a skipped append after the shared cutoff, and an unconfirmed in-flight write.
func (s *Session) appendCloseBudgetLog(message string, cutoff time.Time) (string, error) {
	if s.stateDir == "" {
		return "", errors.New("session has no state directory")
	}
	if s.id == "" {
		return "", errors.New("session has no id")
	}
	logPath := schema.SessionLogPath(s.stateDir, s.id)
	entry := sessionlog.SessionLogEntry{
		Kind:     "advisory",
		Action:   "session_close_budget",
		Summary:  message,
		Outcome:  "failure",
		Failures: []string{message},
	}
	if err := appendSessionLogWithinGrace(cutoff, func() error {
		return sessionlog.AppendEntry(logPath, entry)
	}); err != nil {
		return logPath, fmt.Errorf("append session log: %w", err)
	}
	return logPath, nil
}

// appendSessionLogWithinGrace runs appendFn and returns its error, or a
// timeout error once the shared cutoff passes. The buffered result channel
// lets a late append goroutine exit without blocking.
func appendSessionLogWithinGrace(cutoff time.Time, appendFn func() error) error {
	remaining := time.Until(cutoff)
	if remaining <= 0 {
		return errSessionLogAppendSkipped
	}
	done := make(chan error, 1)
	go func() { done <- appendFn() }()
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("%w at shared deadline", errSessionLogAppendTimeout)
	}
}

func (s *Session) releaseAPILogRoute() {
	if err := s.client.ReleaseSessionAPILog(s.id); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("release session API log: %v", err)})
	}
}

// beginDispose admits an in-turn dispose op iff the session is not yet closing,
// registering it on disposeWG under a single s.mu hold — the sendersWG idiom
// (session.go): the closing check AND the WaitGroup Add happen atomically, so a
// successful Add happens-before Close()'s disposeWG.Wait() join. A check
// followed by an Add outside the lock would reopen the race (spec §P1, rev-9.1
// finding O5). A true return MUST be paired with a (deferred) endDispose().
func (s *Session) beginDispose() bool {
	release, err := s.beginRetirementMutation("environment")
	if err != nil {
		return false
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		release()
		return false
	}
	s.disposeWG.Add(1)
	s.disposeRetirement = append(s.disposeRetirement, release)
	s.mu.Unlock()
	return true
}

// endDispose releases a dispose admission obtained from beginDispose().
func (s *Session) endDispose() {
	s.mu.Lock()
	last := len(s.disposeRetirement) - 1
	release := s.disposeRetirement[last]
	s.disposeRetirement[last] = nil
	s.disposeRetirement = s.disposeRetirement[:last]
	s.mu.Unlock()
	s.disposeWG.Done()
	release()
}

// releaseRuntimeOnce is the body of the single teardown pass. The two policies
// run the same steps in the same order and differ in which steps they take; the
// order is the specification, so each policy is one straight-line method over
// the shared steps below.
func (s *Session) releaseRuntimeOnce(ctx context.Context, options closeOptions, policy runtimeReleasePolicy) error {
	if policy == releaseRetirement {
		return s.releaseForRetirement(ctx, options)
	}
	s.closeTerminal(ctx, options)
	return nil
}

// closeTerminal is the ordinary close: it stops the durable delegate tree and
// jobs, disposes isolation lanes, runs the SessionEnd hook and announces
// session_closed.
func (s *Session) closeTerminal(ctx context.Context, options closeOptions) {
	budgetCtx, cancelBudget := s.shutdown.publish(ctx)
	defer cancelBudget()
	// Sampled before beginClosing mutates state and closing: a shutdown close may
	// claim prompt_input_exit only if the session was idle at that instant.
	sessionEndReason := claudeSessionEndReason(options.reason)
	if sessionEndReason == sessionEndPromptInputExit && !s.idleForPromptExit() {
		sessionEndReason = "other"
	}
	turns, emitEnd := s.beginClosing(options.forceTerminal, true)
	joins := s.observeEventStreamJoins()

	s.cancelTurnContext()
	// Escalations can use a context independent of the turn. Deny their
	// human-decision waits before joining the retained environment work;
	// closing already prevents any new escalation from registering.
	s.cancelAllEscalations()
	// A delegate result is acknowledged only after its enclosing tool-result
	// turn is durable. Closing refuses that turn, so release any receipts that
	// can no longer reach their commit point before stopping the tree.
	s.abortDelegateDeliveryCommits()
	s.stopLaneTimers()
	s.joinInFlightDisposeAndEnvWork(budgetCtx)

	// The root-owned stable controller is the shutdown authority for its
	// delegate tree. Persist and join recursive stop before generic Session
	// teardown can close a child out from under that durable operation. The
	// store stays open until worktree disposal has recorded its evidence.
	//
	// joinCtx is the context the child joins below take; budgetCtx is what the
	// disposal steps and the warning retry spend. They are the same context until a
	// stop gives up, and separate from then on for the reason stated there.
	joinCtx := budgetCtx
	if failed := s.closeDelegateRuntimeTree(budgetCtx); failed {
		// A hopeless stop has already consumed its dedicated half of the cascade
		// budget, so do not spend the remaining half joining the same wedged child
		// again through its generic Session.Close path.
		//
		// The JOINS are the only thing that skips. Canceling the cascade itself
		// here also took the budget that worktree disposal and
		// retryCloseDrainWarnings spend, and those are the two steps the remaining
		// half of the cascade exists for: a retained lost-result or
		// incomplete-close warning discovered before the stop was then discarded
		// even though its receipt is already gone from the store, and otherwise
		// collectible isolation lanes were left on disk. A wedged child is a reason
		// to stop waiting on that child, never a reason to stop reporting.
		//
		// An already-cancelled context, not a cancel of the shared one: the joins
		// below return immediately, and nothing this close still owes observes it.
		skipCtx, cancelSkip := context.WithCancel(budgetCtx)
		cancelSkip()
		defer cancelSkip()
		joinCtx = skipCtx
	}

	// Reacquire the pair and drain the subagent map. Marking closing BEFORE
	// draining means a spawn or namer launch racing teardown is either
	// registered here (and cancelled below) or observes closing and refuses —
	// there is no window for a late goroutine to escape the drain. The map is
	// cleared under the lock; children are closed OUTSIDE the lock
	// (teardownChildSession's close acquires the child's own mu).
	s.responseSideEffectsMu.Lock()
	s.mu.Lock()
	subs := s.subagents.drainForClose()
	s.mu.Unlock()
	s.responseSideEffectsMu.Unlock()
	// Flush the just-accumulated work time and usage now, before any
	// teardown below: Close is the terminal event for a turn that died
	// mid-flight above, and also for a turn that was cooperatively interrupted
	// earlier — whose accumulation happened in processInputKindWithProvenance's
	// wrapper AFTER processOneInput's own deferred autosave had already fired
	// with a stale, pre-accumulation value. Neither case has any other flush
	// point once Close runs, so without this the in-memory WorkMillis and
	// CumulativeUsage are correct but never reach meta.json, and a daemon
	// restart silently loses them.
	if !s.cfg.ToolsOnly {
		s.maybeAutoSave()
	}
	s.subagents.waitForReconstructions()

	// Mark and stop durable jobs before environment cleanup can reap process
	// handles and make deliberate shutdown look like runtime failure. Keep the
	// parent store open while child sessions close; nested child jobs may still
	// need to forward their terminal events to the parent.
	var jobManagerCloseErr error
	if s.jobManager != nil {
		jobManagerCloseErr = s.jobManager.closeRuntimeState(budgetCtx)
	}

	// Close subagents before shared environment cleanup; child sessions can own
	// durable jobs whose process handles live in the parent env. The parent owns
	// cleanup of that env, so a child's teardown never runs it; what a child
	// owns is its scratch, which its teardown ends.
	for _, sub := range subs {
		teardownChildSession(joinCtx, sub.sess)
	}
	s.warnIncompleteClose("artifact store", s.closeOwnedArtifactStore())
	s.closeCodeWorkerPool()
	// Dispose the isolation delegate lanes this session created and unlock its
	// own occupied managed worktree. Both run AFTER child sessions close (a
	// mid-tree delegate parent disposes its own lanes first) and BEFORE the
	// store closes, because disposal's disposed mark is a durable append.
	// Environment cleanup below kills any residual lane process; a residual
	// writer racing the clean check is self-healing since disposal's
	// `git worktree remove` runs without --force and downgrades to keep on a
	// dirty refusal.
	s.disposeDelegateLanesAtClose(budgetCtx)
	// After this session's own disposal, collect foreign residue (other
	// cleanly-closed sessions' unlocked, merged delegate lanes) over the SAME
	// shared close budget. The store must still be open (the own-store Disposed
	// mark is a durable append); it closes below.
	s.disposeLaneResidueAtClose(budgetCtx)
	s.unlockOwnManagedWorktreeAtClose(budgetCtx)
	// The incomplete-close Notification hook dispatched before those removals is
	// joined here: it publishes on the cascade's publication cutoff, so nothing
	// below may race it for the context its sends are made on, and the retries
	// that follow must not run while a hook they did not dispatch is still
	// writing to the stream.
	s.waitCloseDrainHooks()
	// A lost-result warning whose bounded publication expired is retried here,
	// on what is left of the cascade, now that the removals it was competing
	// with have run. Its receipt is gone from the store, so this close is the
	// last chance to report it and the budget it may spend is what the removals
	// above did not need.
	s.retryCloseDrainWarnings(budgetCtx)
	// A fail-closed diagnostic a close-dispatched hook completion latched while
	// the stream was full is still pending: announceFailClosedOn leaves the latch
	// untaken when its bounded send cannot deliver, and only a later announcement
	// on a live bound reports it. This is that later announcement, on the budget
	// the removals did not spend, and it runs before the stream closes so a
	// consumer that resumes with cascade time left still receives it.
	s.announceFailClosedOn(budgetCtx)

	if s.jobManager != nil {
		jobManagerCloseErr = errors.Join(jobManagerCloseErr, s.jobManager.closeStoreOnly())
	}
	s.warnIncompleteClose("job manager", jobManagerCloseErr)
	s.warnIncompleteClose("delegate store", s.closeOwnedDelegateStoreWithContext(budgetCtx))

	s.closeMemoryEnvironments()
	if options.cleanupEnv {
		s.cleanupEnvironmentAtClose()
	}

	// SessionEnd hooks (best-effort, bounded timeout).
	if s.hookRunner != nil && s.hookRunner.Has(plugin.HookSessionEnd) {
		hookCtx, hookCancel := context.WithTimeout(context.Background(), 10*time.Second)
		in := s.hookInput(plugin.HookSessionEnd)
		in.Reason = sessionEndReason
		s.hookRunner.RunSessionEndFor(s.apiLogContext(hookCtx), in, sessionEndReason)
		hookCancel()
	}
	s.announceSessionEnd(budgetCtx, emitEnd, turns)

	s.mcp.Close()
	// The session directories go last: SessionEnd hooks and MCP servers above
	// still use them, and bubblewrap refuses a missing bind source.
	if options.cleanupEnv {
		s.endOwnedCurrentScratch()
	}
	_ = s.closeAttachedTranscript()
	if s.stateDir == "" {
		// Nothing in an unpersisted session's work dir can be resumed.
		_ = os.RemoveAll(schema.SessionWorkDir("", s.id))
	}

	// Export ATIF trajectory, after the transcript flush.
	if s.exportsATIF() {
		tpath := schema.SessionTranscriptPath(s.stateDir, s.id)
		if err := exportATIF(tpath, s.cfg.ExportATIFPath, s.cfg.ExportATIFProviderHandles); err != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("ATIF export failed: %v", err)})
		}
	}
	// Reassert closed in case an in-flight turn reached a late state transition.
	s.mu.Lock()
	s.state = SessionClosed
	s.mu.Unlock()
	s.closeEventStream(budgetCtx, joins)
	// The livelock goes last: everything above is worktree-adjacent work a
	// live process might still owe, and a reporting probe must not read this
	// one as dead-looking until none of it can run anymore.
	s.releaseSessionLivelock()
}

// exportsATIF reports whether closing this session writes an ATIF trajectory:
// an export path was asked for, there is a transcript to build it from, and this
// is a root session (delegates inherit the path but are never exported).
func (s *Session) exportsATIF() bool {
	return s.cfg.ExportATIFPath != "" && s.stateDir != "" && s.cfg.spawn.depth == 0
}

// releaseForRetirement releases only process-local runtime resources and
// returns the cleanup errors. It never stops the durable delegate tree, jobs or
// watches, disposes lanes, runs the SessionEnd hook or announces session_closed,
// and leaves the session state as it was.
func (s *Session) releaseForRetirement(ctx context.Context, options closeOptions) error {
	var releaseErr error
	budgetCtx, cancelBudget := s.shutdown.publish(ctx)
	defer cancelBudget()
	s.beginClosing(options.forceTerminal, false)
	joins := s.observeEventStreamJoins()

	s.cancelTurnContext()
	s.stopLaneTimers()
	s.joinInFlightDisposeAndEnvWork(budgetCtx)

	// Exact resident child runtimes are released leaf-first by the caller, so
	// no subagent map is drained here.
	var jobManagerCloseErr error
	if s.jobManager != nil {
		jobManagerCloseErr = s.jobManager.releaseQuiescentRuntime()
	}
	collect := func(what string, err error) {
		s.warnIncompleteClose(what, err)
		releaseErr = errors.Join(releaseErr, err)
	}
	collect("artifact store", s.closeOwnedArtifactStore())
	s.closeCodeWorkerPool()
	collect("job manager", jobManagerCloseErr)
	collect("delegate store", s.closeOwnedDelegateStoreWithContext(budgetCtx))

	// Retirement ends the parked and abandoned environments' scratch without
	// signalling any process; the current environment's goes below, after MCP
	// shutdown.
	s.endRetirementScratch()
	s.closeMemoryEnvironments()
	if options.cleanupEnv {
		s.cleanupEnvironmentAtClose()
	}

	s.mcp.Close()
	s.endOwnedCurrentScratch()

	// The fault seam is evaluated only under the non-terminal policy, so a set
	// fault can never skip the terminal close's transcript close.
	if err := retirementReleaseFailure("transcript_close"); err != nil {
		releaseErr = errors.Join(releaseErr, err)
	} else if err := s.closeAttachedTranscript(); err != nil {
		releaseErr = errors.Join(releaseErr, fmt.Errorf("close transcript: %w", err))
	}
	s.closeEventStream(budgetCtx, joins)
	// The livelock goes last, as in the terminal close: a retired root has no
	// live process, and its free flock is the dead-looking evidence probes
	// report — with the resumability caution the docs' recipe carries.
	s.releaseSessionLivelock()
	return releaseErr
}

// closeDeadline is published independently of the event stream lock: a
// blocked publisher holds that lock and needs the deadline to release it.
type closeDeadline struct {
	budgetMu sync.RWMutex
	ctx      context.Context
	signal   chan struct{}
}

func (d *closeDeadline) current() context.Context {
	d.budgetMu.RLock()
	defer d.budgetMu.RUnlock()
	return d.ctx
}

// The signal is stable even for senders that arrive before close starts.
func (d *closeDeadline) done() <-chan struct{} {
	d.budgetMu.RLock()
	signal := d.signal
	d.budgetMu.RUnlock()
	if signal == nil {
		d.budgetMu.Lock()
		if d.signal == nil {
			d.signal = make(chan struct{})
		}
		signal = d.signal
		d.budgetMu.Unlock()
	}
	return signal
}

// publish returns the close cascade's shared deadline: the
// initiating close mints it, and descendants reached via close(budgetCtx,
// closeOptions{}) reuse it rather than minting their own. The caller defers the
// returned cancel.
func (d *closeDeadline) publish(ctx context.Context) (context.Context, context.CancelFunc) {
	budgetCtx, cancelBudget := ensureCloseBudget(ctx)
	d.budgetMu.Lock()
	d.ctx = budgetCtx
	if d.signal == nil {
		d.signal = make(chan struct{})
	}
	closeSignal := d.signal
	d.budgetMu.Unlock()
	go func() {
		<-budgetCtx.Done()
		close(closeSignal)
	}()
	return budgetCtx, cancelBudget
}

// beginClosing sets the monotonic refuse-new-work flags under the documented
// lock pair (responseSideEffectsMu then mu), then releases BOTH before the
// dispose join: holding responseSideEffectsMu across the join would stall every
// tool's side-effect section on one dispose. `closing` is monotonic and every
// reader treats it as a refuse-new-work flag, so splitting the critical section
// is safe. It returns the turn count for the terminal boundary and whether the
// boundary is still owed (a forced terminal is always owed). markClosed also
// moves the state to closed; a retirement leaves the state as it was.
//
// This is the dispose-turn vs own-close protocol's step 1: set-flag → cancel
// → join → drain. An in-turn dispose op admitted via beginDispose() holds
// disposeWG; close must not begin draining/teardown while one runs (its
// dispose steps need s.mu, which drainForClose holds — joining at the drain
// point would deadlock).
func (s *Session) beginClosing(forceTerminal, markClosed bool) (turns int, emitEnd bool) {
	s.responseSideEffectsMu.Lock()
	s.mu.Lock()
	turns = s.modelResponses
	emitEnd = s.claimSessionEndLocked(forceTerminal)
	if s.state == SessionProcessing {
		s.endTurnLocked() // dying turn's work counts and it ends now
	}
	s.closing = true
	s.codeMode.ClearResultHistory()
	s.hub.CancelAllWatchesLocked()
	if markClosed {
		s.state = SessionClosed
	}
	s.mu.Unlock()
	s.responseSideEffectsMu.Unlock()
	return turns, emitEnd
}

// cancelTurnContext cancels the turn ctx BEFORE the dispose join so a
// mid-dispose git op is actually interruptible — the git runners are ctx-aware,
// which is what bounds the join. `closing` is already set, so beginDispose()
// refuses any new admission past this point; only ops admitted before it are
// joined.
func (s *Session) cancelTurnContext() {
	if s.cancelFunc != nil {
		s.cancelFunc()
	}
}

// stopLaneTimers stops the P3 open-pass and re-lock retry timers now that
// `closing` is set: a close that begins before the open-pass delay elapses
// cancels the pass outright (a timer that already fired is joined via sweepWG).
func (s *Session) stopLaneTimers() {
	s.stopLaneResidueSweepTimer()
	s.stopLaneReLockRetryTimer()
}

// joinInFlightDisposeAndEnvWork joins, with NO locks held, the in-flight
// dispose ops and any in-flight P3 open-pass residue sweep, so the two never
// race on the same lane's git ops, and then the environment work admitted
// before `closing` was set: a whole manage_worktree call, the refresh of any
// swap that call performs, the cut of a delegate's isolation lane and its
// rollback, and the rollback a refused or failed operation still owes.
//
// The environment-work join runs here, before the delegate tree closes and
// before any of this session's own worktree cleanup, because everything after
// acts on the same lanes, locks and durable records an in-flight operation is
// still moving. Nothing admitted may depend on those later steps — an
// operation that waited on the delegate-tree close would deadlock this join
// until the budget expired. It runs for a child close too (cleanupEnv false):
// no such work may outlive the session that admitted it.
func (s *Session) joinInFlightDisposeAndEnvWork(budgetCtx context.Context) {
	s.disposeWG.Wait()
	s.sweepWG.Wait()
	// testOnly seam: observation point exactly after both joins returned. See
	// testConfig.closeAfterDisposeSweepJoin. Nil in production.
	if s.cfg.testOnly.closeAfterDisposeSweepJoin != nil {
		s.cfg.testOnly.closeAfterDisposeSweepJoin()
	}
	s.joinEnvWorkWithinCloseBudget(budgetCtx)
}

// warnIncompleteClose warns that a teardown step left something open.
//
// It publishes on emit, the ordinary path, which is right for every caller that
// runs AFTER the worktree removals: by then the cascade's remaining budget has
// no other claimant, and a send parked on a stalled consumer can spend what is
// left without starving anything.
func (s *Session) warnIncompleteClose(what string, err error) {
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("%s close incomplete: %v", what, err)})
	}
}

// closeDelegateRuntimeTree stops and joins the root's delegate tree, and reports
// whether the stop failed with a spent cascade budget.
//
// The warning for a plain failure is published HERE rather than at the caller so
// the one place that decides how it is published is the one place that also knows
// why: this runs BEFORE the worktree removals, and a warning published on the
// ordinary path can park on the whole cascade behind a stalled authoritative
// consumer -- leaving collectible lanes on disk because the stop's news took the
// budget their removal needed. The failure is still reported, on the cascade's
// publication cutoff, with an undelivered warning retained for the post-removal
// retry. A caller that has no bound to give (a direct close helper in a test, an
// ordinary teardown) still reaches warnIncompleteClose and keeps today's
// behavior exactly.
func (s *Session) closeDelegateRuntimeTree(ctx context.Context) bool {
	err := s.closeOwnedDelegateRuntimeTree(ctx)
	if err == nil {
		return false
	}
	if delivery.SuppliedCallerBound(ctx) {
		s.warnIncompleteCloseBeforeDisposal(ctx, "delegate tree", err)
	} else {
		s.warnIncompleteClose("delegate tree", err)
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// warnIncompleteCloseBeforeDisposal is warnIncompleteClose for a teardown step
// that runs BEFORE the worktree removals, where a synchronous send on the full
// cascade is a deadline the removals then do not have.
//
// The delegate-tree close is the one such caller, and the drain inside it may
// have just taken the last slot in a full authoritative stream with a
// lost-result warning. The failure that follows is news -- a close that could
// not stop its tree -- but publishing it must not cost the budget that collects
// the isolatable lanes. So the first attempt is bounded by the cascade's shared
// publication cutoff, the same one every other close publication uses, and an
// undelivered warning is retained for retryCloseDrainWarnings to deliver once on
// what the removals did not need. A consumer that resumes inside the window
// still receives it, which is the guarantee the warning exists for.
func (s *Session) warnIncompleteCloseBeforeDisposal(ctx context.Context, what string, err error) {
	if err == nil {
		return
	}
	warning := events.WarningData{Message: fmt.Sprintf("%s close incomplete: %v", what, err)}
	publishCtx, cancelPublish := closeCascadePublicationContext(ctx)
	// The send is capped at the cascade's publication cutoff, but the HOOK runs
	// on the live cascade: the failure this warning reports can happen because
	// that cutoff expired, and dispatching on it would skip the notification for
	// exactly the case it exists for. One dispatch, on the cascade that is still
	// live.
	//
	// The hook is dispatched asynchronously on the live cascade, so this returns
	// while it runs and the removals below start on the budget it would otherwise
	// have spent. The publication context therefore cannot be released here: a
	// send the hook still makes through the publication bound would observe a
	// cancelled deadline. The dispatcher releases it when the dispatch finishes,
	// which waitCloseDrainHooks also waits out.
	s.emitCloseDrainWarningsReleasing(publishCtx, ctx, []events.WarningData{warning}, hookOnAttempt, cancelPublish)
}

// waitCloseDrainHooks joins the Notification hooks a close drain dispatched
// asynchronously, and the publication-context release each one owns.
//
// The close joins here, after the worktree removals and before the passes that
// still publish (retryCloseDrainWarnings, announceFailClosedOn) and the teardown
// that closes the stream. A hook that is still running past the point where the
// removals no longer need the cascade has nothing left to hold: it publishes on
// the cascade it was given, and once this returns nothing publishes through a
// hook dispatch that close did not see.
func (s *Session) waitCloseDrainHooks() {
	if s == nil {
		return
	}
	s.closeDrainHooksWG.Wait()
}

// closeOwnedArtifactStore closes the root-owned artifact store after
// descendant shutdown; a session that does not own one has nothing to close.
func (s *Session) closeOwnedArtifactStore() error {
	if s.ownsArtifactStore && s.artifactStore != nil {
		return s.artifactStore.Close()
	}
	return nil
}

// closeCodeWorkerPool shuts down the root-owned code worker pool after
// descendant shutdown, or closes only this child session's warm worker in the
// shared root pool.
func (s *Session) closeCodeWorkerPool() {
	s.codeMode.Close()
}

// cleanupEnvironmentAtClose kills any remaining child processes (SIGTERM → wait
// 2s → SIGKILL) and ends the scratch of the environments the session no longer
// reaches.
func (s *Session) cleanupEnvironmentAtClose() {
	if observe := s.cfg.testOnly.envCleanupObserved; observe != nil {
		observe(s.currentEnv())
	}
	s.currentEnv().Cleanup()
	// A session closing while entered in a worktree still holds the
	// environment it parked at enter. A child spawned before the enter
	// shares that object and may have minted a scratch there — one the
	// child's teardown skips (not its own) and the current clone's
	// Cleanup never reaches. The parked environment shares the current
	// clone's process table, which was just reaped, so only its scratch
	// is left: removed, never a second Cleanup.
	s.disposeParkedWorktreeEnvironmentScratch()
	// And every environment a later enter dropped, which the parked one
	// does not cover: worktreeRestoreEnv holds only the launch
	// environment, so a switch leaves the clone it came from reachable
	// from nothing.
	s.disposeAbandonedEnvironmentScratch()
}

// announceSessionEnd emits SESSION_END with the final state when it is still
// owed.
//
// Under the transcript door, because the terminal boundary has to be ordered
// against the one other publication that takes it: an environment append holds
// attentionMu across its entry and the event announcing it, so taking it here
// waits for an append already in flight and shuts out any that starts later (it
// re-reads `closing` under this same lock). Without that an ENVIRONMENT event
// can reach a live reader behind the SESSION_END that says the session is over.
// The send is bounded by the shared close budget, and the door is released
// before closeAttachedTranscript takes it again.
func (s *Session) announceSessionEnd(budgetCtx context.Context, emitEnd bool, turns int) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	if !emitEnd {
		return
	}
	// A live authoritative bridge gets the terminal boundary with the same
	// lossless backpressure as every other event. A wedged bridge cannot be
	// allowed to hold CloseForShutdown here: the shared close deadline releases
	// sendEventContext, after which the durable closed state and stream close
	// still complete.
	data := events.SessionEndData{
		Reason: "session_closed",
		State:  string(SessionClosed),
		Turns:  turns,
	}
	_, ev, delivered := s.sendEventContext(budgetCtx, data, s.activeCausalProvenance())
	if delivered && s.jobManager != nil {
		s.jobManager.onSessionEvent(ev)
	}
}

// closeEventStream joins the detached event producers and closes the events
// channel.
func (s *Session) closeEventStream(budgetCtx context.Context, joins eventJoinSignals) {
	s.announcements.Stop()
	var abandoned []string
	if !s.joinWithinCloseBudget(budgetCtx, joins.toolEvents) {
		abandoned = append(abandoned, "in-flight tool events")
	}
	// Join detached event emitters (subagent runs, session namer) so their
	// events are delivered before the channel closes. They are already
	// cancelled above (child Close + cancelFunc), so this normally returns
	// promptly — but "cancelled" is not the same as "returns": a delegate
	// parked inside an uncancellable tool call holds both of these WaitGroups
	// forever, and an unbudgeted join here made the drain's give-up worthless
	// because run.go prints its answer only after Close(). Both joins are
	// therefore bounded by the shared close budget.
	if !s.joinWithinCloseBudget(budgetCtx, joins.senders) {
		abandoned = append(abandoned, "detached event emitters")
	}
	if !s.joinWithinCloseBudget(budgetCtx, joins.frontier) {
		abandoned = append(abandoned, "recorded execution emitter")
	}
	if len(abandoned) > 0 {
		s.emitCloseBudgetWarning(budgetCtx, abandoned)
	}
	s.releaseAPILogRoute()
	// Close under eventStream.mu so a caller-owned emit() (the client-mutation queue
	// handlers or the ProcessInput loop — goroutines the session cannot join)
	// can never send on the closed channel.
	s.stream.close()
}

// exportATIF reads a transcript JSONL file, converts it to an ATIF v1.7
// trajectory, and writes the result to outPath.
func exportATIF(transcriptPath, outPath, providerHandleMode string) error {
	mode, err := atif.NormalizeProviderHandleMode(providerHandleMode)
	if err != nil {
		return err
	}
	transcriptData, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath, filepath.Dir(filepath.Dir(transcriptPath)))
	if err != nil {
		return fmt.Errorf("read transcript: %w", err)
	}
	opts := atif.Options{ProviderHandles: mode}
	if transcriptData.Header.SystemPrompt == "" {
		opts.LaunchSystemPrompt = schema.LaunchSystemPromptBesideTranscript(transcriptPath)
	}
	traj := atif.Convert(transcriptData.Header, transcriptData.Entries, opts)
	data, err := json.MarshalIndent(traj, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal ATIF: %w", err)
	}
	if err := atif.WriteFile(outPath, data); err != nil {
		return fmt.Errorf("write ATIF: %w", err)
	}
	return nil
}
