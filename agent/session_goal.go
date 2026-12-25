package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// SetKickFunc registers the callback an idle SetGoal uses to start the goal loop
// immediately by feeding the first continuation prompt back into the serve loop's
// input channel. The agent module must not import server, so serve.go wires this.
func (s *Session) SetKickFunc(f func(prompt string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kickFunc = f
}

// SetGoal sets the session's objective and starts (or arms) the goal loop. It
// rejects an empty objective. The new goal is stored active, then under s.mu the
// in-turn flag decides the start path: if a turn is already running (goalInTurn),
// its drain-loop gate will pick the goal up after the current turn, so SetGoal
// returns started=false; if the session is idle and a kick callback is wired,
// SetGoal renders the first continuation prompt and kicks (outside the lock),
// returning started=true. Holding s.mu across the goalInTurn read makes this
// mutually exclusive with the gate's "clear flag + go idle" step (spec §7), so a
// goal set as a turn ends can neither be dropped nor double-started.
//
// Arm, don't kick, while a question is pending (spec §5.3): a /goal issued
// while the session has a genuinely unanswered ask_user question has no
// in-flight turn for a drain-loop gate to back it, so without this check the
// idle-kick branch below would drive a turn straight past the unanswered ask.
// The goal is still stored active; it resumes at the first settle once the
// reply resolves the ask. The hold checks the pending-ask set directly,
// including while the session is processing.
func (s *Session) SetGoal(ctx context.Context, objective string) (started bool, err error) {
	release, admissionErr := s.beginRetirementMutation("autonomous")
	if admissionErr != nil {
		return false, admissionErr
	}
	defer release()
	_ = ctx
	objective = strings.TrimSpace(objective)
	if objective == "" {
		return false, errors.New("goal objective must not be empty")
	}
	store := s.getOrCreateGoalStore()
	s.goalUpdateMu.Lock()

	// Set the goal and read the in-turn flag and pending-ask set under s.mu so
	// the write is mutually exclusive with the gate's "clear flag + settle" step
	// (settleGoalOnIdle): a first goal set as a turn ends is then either kicked
	// here (nothing pending) or picked up by the settle re-check (turn-tail
	// window) — never stranded (spec §7). askPending is read directly under the
	// held lock (not via askPendingCount()/HasPendingAsk(), which self-lock s.mu
	// and would deadlock here).
	s.mu.Lock()
	store.Set(objective, s.sclock().Now())
	inTurn := s.goalInTurn
	kick := s.kickFunc
	pendingAsk := len(s.askPending) > 0
	// An explicit objective is the partner's direction: it answers a
	// send_and_await_answer pause, so clear that marker and the state it
	// published. A pending ask_user question (including an unparseable
	// restored ask round resting SessionAwaiting without awaitingAnswer)
	// stays untouched.
	if !pendingAsk && s.awaitingAnswer {
		s.clearAwaitingAnswerLocked()
		if s.state == SessionAwaiting {
			s.setStateIfOpenLocked(SessionIdle)
		}
	}
	// A fresh objective never waited on the old goal's dependents: void any
	// pending hold so the settle cannot suppress this goal's kick with it.
	s.goalDependentsHeld = false
	holdActive, holdEpoch := s.setGoalParkedOnDependentsLocked(false)
	promptWarning, toolsChanged := s.refreshGoalToolsLocked()
	s.mu.Unlock()
	s.reportPromptRenderFailure(promptWarning)
	s.emitCurrentGoalState()
	if toolsChanged {
		s.emit(events.ToolInventoryData{Tools: s.sessionToolInfos()})
	}
	s.goalUpdateMu.Unlock()
	s.syncGoalHoldTimer(holdActive, holdEpoch)
	// The caller's answer confirms the goal, and the kick acts on it: save it
	// before either. maybeAutoSave takes s.mu itself.
	s.maybeAutoSave()

	if inTurn || kick == nil || pendingAsk {
		// A turn is running (its gate backs the goal), there is no way to kick an
		// idle session, or a question is genuinely pending a reply; either way
		// the caller cannot rely on an immediate start.
		return false, nil
	}
	kick(goal.Render(objective))
	return true, nil
}

// ClearGoal removes the session's goal. It takes the same s.mu coordination as
// SetGoal so a clear landing exactly as the drain-loop gate arms cannot leak one
// extra unwanted continuation: the gate's terminal "clear flag + go idle" step
// and this clear are mutually exclusive on s.mu (spec §7).
func (s *Session) ClearGoal() error {
	release, err := s.beginRetirementMutation("autonomous")
	if err != nil {
		return err
	}
	defer release()
	s.goalUpdateMu.Lock()
	s.mu.Lock()
	s.getOrCreateGoalStore().Clear()
	s.goalDependentsHeld = false
	holdActive, holdEpoch := s.setGoalParkedOnDependentsLocked(false)
	promptWarning, toolsChanged := s.refreshGoalToolsLocked()
	s.mu.Unlock()
	s.reportPromptRenderFailure(promptWarning)
	s.emitCurrentGoalState()
	if toolsChanged {
		s.emit(events.ToolInventoryData{Tools: s.sessionToolInfos()})
	}
	s.goalUpdateMu.Unlock()
	s.syncGoalHoldTimer(holdActive, holdEpoch)
	// Saved before the caller confirms it, or a crash brings the goal back.
	s.maybeAutoSave()
	return nil
}

// refreshGoalToolsLocked rebuilds what the model is offered after a goal was set
// or cleared, and reports whether that changed the tools the session can call.
// The caller holds s.mu, and announces a change under goalUpdateMu, so that
// inventories leave in the order of the goals they belong to.
func (s *Session) refreshGoalToolsLocked() (promptWarning string, toolsChanged bool) {
	if s.reg == nil {
		return "", false
	}
	before := s.availableToolNamesLocked()
	s.rebuildToolDefsCache()
	promptWarning, _ = s.refreshSystemPromptCache(s.env)
	return promptWarning, !maps.Equal(before, s.availableToolNamesLocked())
}

// GoalStatus reports the session's current /goal lifecycle state. The objective
// is persisted and projected through Meta().Goal; this positional API remains
// only for callers that need status and iteration count. ok is false when no
// goal is set.
func (s *Session) GoalStatus() (status string, iterations int, ok bool) {
	snap, ok := s.getOrCreateGoalStore().Snapshot()
	if !ok {
		return "", 0, false
	}
	return string(snap.Status), snap.Iterations, true
}

// goalCompactionSteering returns the active goal's rendered objective as a
// single steering message, or nil when no goal is set or the goal is not
// active. It is appended after any plugin PreCompact output on every compaction
// path so the objective survives mid-turn compaction (spec §2b): re-injecting it
// as the trailing TurnSteering turn restores it at the strongest recency
// position, which safeCutoff then protects from the same compaction.
func (s *Session) goalCompactionSteering() []string {
	snap, ok := s.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive {
		return nil
	}
	return []string{goal.Render(snap.Objective)}
}

// currentGoalContinuation returns a fresh render of the CURRENT active objective,
// or ("", false) when no goal is set or the goal is not active. It is the read-only
// re-validation used at the drain loop's inline-continuation site: a continuation
// decided at the gate is deferred across an interleaved notification turn, during
// which the user may clear (/goal clear) or retarget (/goal <new>) the goal, making
// the gate-time render stale. Re-reading here drops a continuation for a goal that is
// no longer active and runs the new objective after a retarget. It does NOT fold the
// turn (no RecordContinuation) — the fold already happened at the gate — so it never
// advances iteration/no-progress accounting; it only re-reads and re-renders.
func (s *Session) currentGoalContinuation() (string, bool) {
	snap, ok := s.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive {
		return "", false
	}
	return goal.Render(snap.Objective), true
}

// goalRoundCap selects the per-input tool-round cap. User-input turns use the
// configured cap verbatim. Continuation turns (the goal engine) clamp an
// unbounded (cfg<0) or at-least-GoalTurnMaxRounds config down to
// GoalTurnMaxRounds, bounding per-goal-turn spend and reducing the likelihood of
// intra-turn compaction eroding the re-injected objective (spec §2b/C13). A bare
// min(cfg, cap) is wrong because cfg<0 means "unbounded", not "smallest".
func goalRoundCap(cfg int, kind EntryKind) int {
	if goalControlsRoundCap(cfg, kind) {
		return goal.GoalTurnMaxRounds
	}
	return cfg
}

func goalControlsRoundCap(cfg int, kind EntryKind) bool {
	return kind.isContinuation() && (cfg < 0 || cfg >= goal.GoalTurnMaxRounds)
}

// toolResultsMadeProgress reports whether any executed tool result in a round is
// a real mutating action for the goal no-progress signal: a result whose tool is
// !ReadOnly, is neither the result/communicate tool nor task_list, and whose
// execution actually succeeded. Read-only tools, the result tool, and plan
// updates all register ReadOnly==false or are otherwise excluded, so the
// ReadOnly flag alone is insufficient (spec §2). An unknown tool name (Get==nil)
// never counts, and neither does a failed call — including a prevalidation-only
// rejection or an invalid-argument failure — because it did no work. Crediting
// only executed successes keeps the breaker a signal of progress rather than of
// attempted mutation (CORE-04). The result carries its tool name, so the
// executed batch alone is the input.
func (s *Session) toolResultsMadeProgress(results []tool.ExecResult) bool {
	resultName := s.resultToolName()
	for _, r := range results {
		if r.ToolName == "run_code" {
			if s.codeCallMadeProgress(r, resultName) {
				return true
			}
			continue
		}
		if r.ToolName == resultName || r.ToolName == "task_list" {
			continue
		}
		t := s.reg.Get(r.ToolName)
		if t == nil || t.ReadOnly {
			continue
		}
		if r.IsError {
			continue
		}
		return true
	}
	return false
}

// codeCallMadeProgress reports whether a run_code cell completed at least one
// real mutating nested action (a succeeded !ReadOnly nested tool other than the
// result tool and task_list, or a mutating nested child agent, even if outer JS
// later threw) OR successfully persisted a changed workspace checkpoint
// relative to the committed head.
func (s *Session) codeCallMadeProgress(r tool.ExecResult, resultName string) bool {
	ev := r.CodeCallEvidence
	if ev == nil || s.reg == nil {
		return false
	}
	for _, tc := range ev.ToolCalls {
		if !tc.OK || tc.Tool == resultName || tc.Tool == "task_list" || tc.Tool == "run_code" {
			continue
		}
		if t := s.reg.Get(tc.Tool); t != nil && !t.ReadOnly {
			return true
		}
	}
	for _, ac := range ev.AgentCalls {
		if ac.Mutated {
			return true
		}
	}
	if r.IsError || ev.WorkspaceGenID == "" {
		return false
	}
	s.mu.Lock()
	ws := s.codeWorkspace
	prevGen := s.lastCodeWorkspaceGenID
	s.mu.Unlock()
	if ws != nil {
		if headGen, _, err := ws.LoadHead(); err == nil && headGen != "" {
			prevGen = headGen
		}
	}
	if prevGen != "" {
		return ev.WorkspaceGenID != prevGen
	}
	if ws != nil {
		if hasBindings, ok := ws.GenerationHasBindings(ev.WorkspaceGenID); ok {
			return hasBindings
		}
	}
	return ev.WorkspaceManifest != ""
}

// hasWakePendingDependents reports whether the session owns work that is
// guaranteed to deliver a future wake: a delegate in a non-terminal phase
// (running/settling/stopping — a report or terminal notification is coming,
// turn/drive budgets bound the run, and the quiet watchdog covers a silent
// runner), an owned background shell whose automatic silence-reminder budget
// still guarantees a future wake (or that is already transitioning to
// terminal), or a running job covered by a progress-interval watch that is
// still certain to deliver a tick (see watchGuaranteesFutureWakeLocked).
// Dependents that can never wake the session on their own do NOT count: idle
// delegates awaiting delegate_send, closed delegates, detached processes (kept
// out of the job manager), non-background kept-sync shells, and silent
// background jobs whose automatic silence reminders have capped out without a
// progress watch that can still deliver a tick — holding on any of them would
// park the goal with the no-progress breaker unreachable.
// The goal gate's no-progress hold keys on this: waiting on a guaranteed wake
// is not stalling, but holding on a dependent that will never deliver would
// strand the goal the other way.
//
// Known residual windows, accepted and documented rather than closed: a
// dependent that terminates between this read and the gate's fold (or the
// settle's re-check) can cost one no-progress fold — with a pre-loaded streak
// that can fire the breaker one turn before the already-armed report lands
// (the report still arrives and the block is now transcript-visible). A
// wedged delegate is covered: the quiet watchdog now repeats once per quiet
// window while the delegate stays silent-and-running (see
// delegateLiveState.quietNotifiedAt), so the hold parks the goal only between
// wakes and the wedge keeps resurfacing to the user and model until the
// delegate's own turn budget (or a hung-tool timeout) forces its terminal
// notification. The hold also requires both serve-loop callbacks to be wired,
// which only root daemon sessions are: delegate-child sessions are out of
// scope (see the wiring note in armGoalContinuation).
//
// It takes delegate-controller and job-manager locks and must never be called
// with goalUpdateMu or s.mu held (see the askPending lock-discipline comment
// in SetGoal): callers compute it before taking either. Callers should also
// keep it lazy — the delegate side is an O(len(c.durable)) early-exit scan
// under the controller lock — computing it only on paths that can use the
// answer.
func (s *Session) hasWakePendingDependents() bool {
	if s == nil {
		return false
	}
	if s.jobManager.hasSupervisedRunningJobs() {
		return true
	}
	return s.delegateController.hasWakePendingDelegateFor(s)
}

type goalIdentity struct {
	objective  string
	createdAt  time.Time
	generation uint64
	valid      bool
}

func (id goalIdentity) matches(eval goal.EvalState) bool {
	return !id.valid || (id.generation == eval.Generation &&
		id.objective == eval.Objective && id.createdAt.Equal(eval.CreatedAt))
}

// goalBoundary labels how the worker's last turn ended, carried to the next admission.
type goalBoundary int

const (
	// noDecision leaves whatever the prior exit decided.
	noDecision goalBoundary = iota
	// moreWork names a scheduling cut while the worker was still doing tools.
	moreWork
	// wouldStop names an exit the worker chose.
	wouldStop
)

// goalHandoff is the drain-local decision the inline resumption consumes; it
// expires with the drain, so a fresh external drive takes the full prompt.
type goalHandoff struct {
	boundary  goalBoundary
	delivered uint64
	inline    bool
	goalDrive bool
}

func (s *Session) resetGoalHandoff() {
	s.mu.Lock()
	s.goalHandoff = goalHandoff{}
	s.mu.Unlock()
}

// noteGoalBoundary records the labeled exit the worker just took.
func (s *Session) noteGoalBoundary(b goalBoundary) {
	s.mu.Lock()
	s.goalHandoff.boundary = b
	s.mu.Unlock()
}

// armInlineGoalContinuation marks the drain's own scheduled continuation so
// its admission may resume silently; external drives never carry it.
func (s *Session) armInlineGoalContinuation() {
	s.mu.Lock()
	s.goalHandoff.inline = true
	s.mu.Unlock()
}

// takeGoalHandoff consumes the boundary label and inline marker; the
// delivered generation stays for the next inline admission.
func (s *Session) takeGoalHandoff() goalHandoff {
	s.mu.Lock()
	h := s.goalHandoff
	s.goalHandoff.inline = false
	s.goalHandoff.goalDrive = false
	s.goalHandoff.boundary = noDecision
	s.mu.Unlock()
	return h
}

func (s *Session) takeContinuationGoalIdentity() goalIdentity {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.contGoalIdentity
	s.contGoalIdentity = goalIdentity{}
	return id
}

func (s *Session) takeContinuationRunSignals() (stoodDown, loopDetected bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stoodDown = s.contStoodDown
	s.contStoodDown = false
	if s.contLoopTracked {
		loopDetected = s.loopDetectionCount > s.contLoopBefore
		s.contLoopTracked = false
	}
	return stoodDown, loopDetected
}

func (s *Session) goalDependentsHeldNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.goalDependentsHeld
}

func (s *Session) hasRunnableUserInput() bool {
	if s.pendingQueueDepth() > 0 {
		return true
	}
	if s.steeringParkedNow() || (s.clientMutations != nil && s.clientMutations.queueHeld()) {
		return false
	}
	return s.hasPendingUserSteering()
}

// hasInlineDrainableNotification reports whether the inline drain loop will
// run an EntryNotification turn ahead of goal work, excluding post-reply
// completions that one-shot runs leave for the outer job drain.
func (s *Session) hasInlineDrainableNotification() bool {
	if s.hasAcceptedTerminalCommunicate() {
		return false
	}
	return s.peekNotifications() > 0 || s.pendingRootDelegateAttention()
}

// hasInlineDrainableTerminalCompletion reports whether a terminal background
// job completion or direct-delegate attention report is owed to the inline
// drain (excluding routine watch progress ticks and post-reply one-shot
// completions owned by the outer job drain).
func (s *Session) hasInlineDrainableTerminalCompletion() bool {
	if s.hasAcceptedTerminalCommunicate() {
		return false
	}
	if s.pendingRootDelegateAttention() {
		return true
	}
	s.pendingJobNotifsMu.Lock()
	defer s.pendingJobNotifsMu.Unlock()
	for _, n := range s.pendingJobNotifs {
		if n.Kind == jobNotificationKindTerminal {
			return true
		}
	}
	for _, a := range s.jobNotifsAwaitingRequest {
		if a.deliverable.notification.Kind == jobNotificationKindTerminal {
			return true
		}
	}
	return false
}

// evaluateDueGoalProgressAtContinuationStart runs any due cheap-model progress
// evaluation ONCE at the start of an admitted continuation turn, under the
// turn's own cancellation context while SessionProcessing and runningTurnID are
// live (so Stop cancels it promptly, prior turn replies are already settled,
// and user input / job notifications always run ahead of continuations).
//
// Returns (input, true, nil) to proceed into acceptContinuationInput,
// ("", false, nil) to stand down cleanly (blocked, cleared, parked on
// dependents, or higher-priority user input / notification arrived during the
// check), or ("", false, ctx.Err()) when canceled so the turn unwinds through
// the standard cancellation handler without applying a verdict.
func (s *Session) evaluateDueGoalProgressAtContinuationStart(ctx context.Context, fallbackInput string, goalOrigin bool) (string, bool, error) {
	store := s.getOrCreateGoalStore()
	evalState, due := store.DueEvaluation()
	// A goal-origin wake resolves the live goal at admission; other input is
	// only recognized as a drive when it is the current full render.
	s.mu.Lock()
	s.goalHandoff.goalDrive = goalOrigin || (due && fallbackInput == goal.Render(evalState.Objective))
	s.mu.Unlock()
	if !due {
		return fallbackInput, true, nil
	}
	if s.hasRunnableUserInput() {
		return "", false, nil
	}
	verdict, evalErr := s.evaluateGoalProgress(ctx, evalState, evalState.LoopDetected)
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	if evalErr != nil {
		verdict = goal.ProgressVerdict{Status: goal.ProgressUncertain}
	}
	if s.hasRunnableUserInput() || (verdict.Status == goal.ProgressStalled && s.hasInlineDrainableTerminalCompletion()) {
		// Runnable user input (or a terminal job completion / direct-delegate
		// report whose result could invalidate a stalled verdict) arrived while
		// the classifier ran: leave EvalDue set without applying a pre-arrival
		// verdict so the drain processes that arrival first and a later
		// assessment sees its evidence.
		return "", false, nil
	}

	s.goalUpdateMu.Lock()
	curEval, curOK := store.EvaluationSnapshot()
	if !curOK {
		s.goalUpdateMu.Unlock()
		s.reportGoalEnded()
		return "", false, nil
	}
	if curEval.Generation != evalState.Generation {
		// The live generation owns the verdict: the goal was replaced while
		// evaluation ran, so drop the stale one; the admission renders the
		// live goal for a recognized drive and keeps any supplied input.
		s.goalUpdateMu.Unlock()
		if s.hasRunnableUserInput() {
			return "", false, nil
		}
		return fallbackInput, true, nil
	}

	snap, outcome := store.ApplyProgressAssessment(verdict, s.sclock().Now())
	s.emitGoalUpdated(snap)
	s.goalUpdateMu.Unlock()

	switch outcome {
	case goal.OutcomeWait:
		s.mu.Lock()
		canPark := s.kickFunc != nil && s.notifyFunc != nil
		s.mu.Unlock()
		if canPark && s.hasWakePendingDependents() {
			s.goalUpdateMu.Lock()
			waitEval, waitOK := store.EvaluationSnapshot()
			sameGoal := waitOK && waitEval.Generation == evalState.Generation
			if sameGoal {
				s.markGoalDependentsHeld()
			}
			s.goalUpdateMu.Unlock()
			if sameGoal {
				s.maybeAutoSave()
				return "", false, nil
			}
			if waitOK {
				if s.hasRunnableUserInput() {
					return "", false, nil
				}
				return fallbackInput, true, nil
			}
			return "", false, nil
		}
		s.maybeAutoSave()
	case goal.OutcomeIntervene:
		// First supported stall finding: surface specific evidence and next step
		// to the working agent as durable steering before this recovery turn
		// runs, and persist the intervention so a later assessment examines
		// progress since this opportunity. Publish under the same serializer with
		// a generation re-check, so a replacement never carries the old steering.
		if hook := s.cfg.testOnly.beforeGoalInterventionPublish; hook != nil {
			hook()
		}
		s.goalUpdateMu.Lock()
		if pubEval, pubOK := store.EvaluationSnapshot(); pubOK && pubEval.Generation == evalState.Generation {
			s.appendTurn(schema.TurnSteering, llm.User(formatGoalStallIntervention(verdict)))
		}
		s.goalUpdateMu.Unlock()
		s.maybeAutoSave()
	case goal.OutcomeBlocked:
		// Persistent impediment after the recovery opportunity: record the block
		// durably in the transcript, emit EventGoalEnded once, and persist.
		s.appendTurn(schema.TurnSteering, llm.User(formatGoalBlockedSteering(snap.StopReason)))
		s.reportGoalEnded()
		s.maybeAutoSave()
		return "", false, nil
	default:
		s.maybeAutoSave()
	}

	if s.hasRunnableUserInput() {
		return "", false, nil
	}
	return fallbackInput, true, nil
}

// armGoalContinuation runs in the drain-loop gate (on the turn goroutine) after
// a turn completes. progressed reports whether the just-finished turn executed
// a successful mutating tool call. It folds continuation cadence into the goal
// store (setting EvalDue when a semantic progress check is owed) and never
// invokes the classifier directly; any due evaluation runs at the start of the
// next admitted continuation under that turn's cancellation context.
//
// It returns (renderedPrompt, true) to continue, or ("", false) when there is
// nothing to drive right now: no goal is set, the goal is terminal (emitting
// exactly one EventGoalEnded via the store's once-gate), or the wake-pending
// hold parked the goal until a dependent's notification lands.
func (s *Session) armGoalContinuation(progressed, wasContinuation bool) (string, bool) {
	// Lazy, and computed before goalUpdateMu: the query takes delegate-controller
	// and job-manager locks, which must never be held under the goal serializer.
	// Only an active goal on a wired session ending with a non-progressed
	// continuation or an explicit quiet yield can hold, so sessions without an
	// active goal (or unwired one-shot runs) skip the dependent scan entirely.
	var quietYield, wired, wakePending bool
	if preSnap, ok := s.getOrCreateGoalStore().Snapshot(); ok && preSnap.Status == goal.StatusActive {
		s.mu.Lock()
		quietYield = s.quietBoundaryLocked()
		wired = s.kickFunc != nil && s.notifyFunc != nil
		s.mu.Unlock()
		if wired && ((wasContinuation && !progressed) || quietYield) {
			wakePending = s.hasWakePendingDependents()
		}
	}
	admittedGoalID := s.takeContinuationGoalIdentity()
	stoodDown, loopDetected := s.takeContinuationRunSignals()

	s.goalUpdateMu.Lock()
	store := s.getOrCreateGoalStore()
	snap, ok := store.Snapshot()
	if !ok {
		s.goalUpdateMu.Unlock()
		return "", false // no goal
	}
	if snap.Status != goal.StatusActive {
		s.goalUpdateMu.Unlock()
		// Already terminal: update_goal complete/blocked set it this turn, or it
		// finished on an earlier turn (a terminated goal lingers in the store until
		// /goal clear, and the gate runs at every turn tail). reportGoalEnded emits
		// exactly once via the store's once-gate, so the terminal report does not
		// repeat on every subsequent turn.
		s.reportGoalEnded()
		return "", false
	}
	if stoodDown {
		// This continuation stood down before admitting a model turn (parked on
		// dependents by OutcomeWait or yielded to user input / notification that
		// arrived during start-of-turn evaluation). Never fold a turn that did
		// not run.
		if s.goalDependentsHeldNow() {
			s.goalUpdateMu.Unlock()
			return "", false
		}
		s.goalUpdateMu.Unlock()
		return goal.Render(snap.Objective), true
	}
	if wakePending && ((!wasContinuation && quietYield) || (wasContinuation && !progressed)) {
		// Wake-pending hold without folding: either a non-continuation turn
		// explicitly yielded quietly while wake-pending work runs, or a
		// continuation made no mutating call while owned work is guaranteed to
		// wake the session. Waiting on a guaranteed wake is not stalling, so no
		// fold runs and no further continuation is armed; the notification
		// machinery drives the session and settleGoalOnIdle honors the hold flag.
		s.markGoalDependentsHeld()
		s.goalUpdateMu.Unlock()
		return "", false
	}
	if !wasContinuation {
		s.goalUpdateMu.Unlock()
		// A user (or other non-continuation) turn completed while a goal is active:
		// resume the goal, but do NOT fold the user's own turn into the no-progress
		// streak or the iteration count — only the goal's own continuation turns
		// count toward those (/par #4).
		return goal.Render(snap.Objective), true
	}
	if curBeforeFold, okBeforeFold := store.EvaluationSnapshot(); okBeforeFold && !admittedGoalID.matches(curBeforeFold) {
		// The goal was replaced while this continuation was running: do not fold
		// the old goal's turn or loop signal into the new goal — let the drain
		// start the new objective with fresh counters.
		s.goalUpdateMu.Unlock()
		return goal.Render(curBeforeFold.Objective), true
	}
	snap, stillActive := store.FoldContinuation(progressed, loopDetected, s.sclock().Now())
	s.emitGoalUpdated(snap)
	if !stillActive {
		s.goalUpdateMu.Unlock()
		s.reportGoalEnded()
		return "", false
	}
	if quietYield && wakePending {
		// Progressed continuation that explicitly yielded quietly while wake-pending
		// work runs: fold and persist the turn's progress above, then park the goal
		// until a dependent wakes the session instead of immediately re-kicking.
		s.markGoalDependentsHeld()
		s.goalUpdateMu.Unlock()
		s.maybeAutoSave()
		return "", false
	}
	s.goalUpdateMu.Unlock()
	s.maybeAutoSave()
	return goal.Render(snap.Objective), true
}

// recordExternalGoalProgress clears an active goal's accumulated
// NoProgressStreak when a non-continuation turn (such as EntryNotification or
// EntryUserInput) finishes with a mutating tool call, without incrementing
// Iterations or changing madeProgressOnce.
func (s *Session) recordExternalGoalProgress() {
	s.goalUpdateMu.Lock()
	resetSnap, changed := s.getOrCreateGoalStore().ResetNoProgressStreak(s.sclock().Now())
	if changed {
		s.emitGoalUpdated(resetSnap)
	}
	s.goalUpdateMu.Unlock()
	if changed {
		s.maybeAutoSave()
	}
}

// markGoalDependentsHeld records that the just-finished turn held its goal
// continuation for wake-pending dependents so settleGoalOnIdle honors the hold.
func (s *Session) markGoalDependentsHeld() {
	s.mu.Lock()
	s.goalDependentsHeld = true
	s.mu.Unlock()
}

// setGoalParkedOnDependentsLocked updates goalParkedOnDependents and returns
// the (active, epoch) pair to push into jobManager after releasing s.mu.
// Returns epoch 0 when the state did not change. Caller must hold s.mu.
func (s *Session) setGoalParkedOnDependentsLocked(parked bool) (bool, uint64) {
	if s.goalParkedOnDependents == parked {
		return parked, 0
	}
	s.goalParkedOnDependents = parked
	s.goalHoldEpoch++
	return parked, s.goalHoldEpoch
}

func (s *Session) syncGoalHoldTimer(active bool, epoch uint64) {
	if epoch != 0 {
		s.jobManager.syncGoalHold(active, epoch)
	}
}

// clearGoalDependentsHoldOnAdmission releases any pending or parked dependents
// hold once a real subsequent turn has been admitted (not on a filtered or
// empty no-op notification wake that admits no turn).
func (s *Session) clearGoalDependentsHoldOnAdmission() {
	s.mu.Lock()
	s.goalDependentsHeld = false
	active, epoch := s.setGoalParkedOnDependentsLocked(false)
	s.mu.Unlock()
	s.syncGoalHoldTimer(active, epoch)
}

// holdGoalForQuietYield parks an active goal for the idle settle when a turn
// that skipped the goal gate (such as an EntryNotification turn) ended via an
// explicit quiet yield while wake-pending dependents exist and both serve-loop
// callbacks are wired. Returns true when the hold was armed.
func (s *Session) holdGoalForQuietYield() bool {
	if preSnap, ok := s.getOrCreateGoalStore().Snapshot(); !ok || preSnap.Status != goal.StatusActive {
		return false
	}
	s.mu.Lock()
	canHold := s.quietBoundaryLocked() && s.kickFunc != nil && s.notifyFunc != nil
	s.mu.Unlock()
	if !canHold || !s.hasWakePendingDependents() {
		return false
	}
	s.goalUpdateMu.Lock()
	snap, ok := s.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive {
		s.goalUpdateMu.Unlock()
		return false
	}
	s.markGoalDependentsHeld()
	s.goalUpdateMu.Unlock()
	return true
}

// reportGoalEnded emits the terminal EventGoalEnded report exactly once, via the
// store's once-gate (TakeTerminalReport). It is safe to call on every gate stop
// path and on repeated turns after the goal has already finished.
func (s *Session) reportGoalEnded() {
	if snap, ok := s.getOrCreateGoalStore().TakeTerminalReport(); ok {
		s.emitGoalEnded(snap)
	}
}

// settleGoalOnIdle runs at the drain loop's idle transition — including the
// asking turn's own tail, where the "idle" transition actually rests
// SessionAwaiting (this func runs regardless of which state the turn just
// left behind). Under s.mu it clears the in-turn flag and, if an active goal
// was set in the turn-tail window (after the gate's store read but before the
// flag clear), captures the first continuation prompt so the goal is kicked
// rather than stranded active-but-idle until the next user message (spec §7).
// The kick is issued outside the lock. Mutually exclusive on s.mu with
// SetGoal's "set goal + read flag", so the goal is kicked exactly once.
//
// Arm, don't kick, while a question is pending or a send_and_await_answer
// reply waits on the partner (spec §5.3): goalInTurn still clears — the turn
// genuinely finished — but the prompt is computed only when the pending-ask
// set is empty (len(s.askPending) == 0, read directly under the held lock —
// not via askPendingCount()/HasPendingAsk(), which self-lock s.mu and would
// deadlock here) and s.awaitingAnswer is false, so an active goal is left
// armed in the store instead of being kicked past the human it waits on. The
// normal resume fold (armGoalContinuation's non-continuation branch, folded at
// the reply turn's own drain tail) picks it up once the reply resolves it.
// This method reports whether it kicked a goal continuation.
func (s *Session) settleGoalOnIdle() bool {
	// Probe the hold flags first so the delegate-tree snapshot is paid only
	// when a hold actually stands. Both flags can only transition true→false
	// between the probe and the main section (the gate and turn-admission paths
	// run on this same goroutine; SetGoal/ClearGoal only clear), so a false
	// probe never misses a hold — and a true probe is re-read authoritatively
	// below.
	s.mu.Lock()
	probe := s.goalDependentsHeld || s.goalParkedOnDependents
	s.mu.Unlock()
	// Computed outside s.mu: the query takes delegate-controller and
	// job-manager locks, which must never be acquired under s.mu.
	wakePending := probe && s.hasWakePendingDependents()
	s.mu.Lock()
	s.goalInTurn = false
	kick := s.kickFunc
	pendingAsk := len(s.askPending) > 0
	// The same pause that suppresses an autonomous continuation for a pending
	// question suppresses it for a send_and_await_answer reply: the model must
	// not be driven past the partner it is waiting on.
	awaiting := s.awaitingAnswer
	// Consume a pending per-turn hold while keeping goalParkedOnDependents live
	// whenever wake-pending dependents still sustain the hold (so a redundant
	// empty notification wake that admits no turn cannot undo the park).
	// Recomputed now (not trusted from the gate's read) so a stale hold whose
	// dependents already drained still kicks.
	held := s.goalDependentsHeld || s.goalParkedOnDependents
	s.goalDependentsHeld = false
	// No kick while user steering is parked after a failed attempt
	// (Session.steeringParked): the continuation would drain the parked steer
	// under its own turn id. The goal stays active; the settle after the
	// carrier the next external wake runs kicks it.
	parked := s.steeringParked && s.hasPendingUserSteeringLocked()
	var prompt string
	var stayParked bool
	if kick != nil && !pendingAsk && !awaiting && !parked {
		if snap, ok := s.getOrCreateGoalStore().Snapshot(); ok && snap.Status == goal.StatusActive {
			if held && wakePending {
				stayParked = true
			} else {
				prompt = goal.Render(snap.Objective)
			}
		}
	}
	holdActive, holdEpoch := s.setGoalParkedOnDependentsLocked(stayParked)
	s.mu.Unlock()
	s.syncGoalHoldTimer(holdActive, holdEpoch)
	if prompt != "" {
		kick(prompt)
		return true
	}
	return false
}

// terminateGoalOnError transitions an active goal to blocked and emits its
// terminal report when a turn ends in a system cancellation or error. It is a
// no-op when there is no active goal, and — critically — when err is a genuine
// user /interrupt: the goal stays active and resumes after the next completed
// turn (spec §6). The discriminator is the interruptDrainConfig bool, not the
// WithQueuedInputDrainOnInterruptHandler marker (which is installed on every turn ctx and
// so discriminates nothing); a DeadlineExceeded or provider error routes the goal
// to blocked while the session remains available for later input.
//
// Classifying is all this wants, so it asks the classifier. Building the drain
// context is what announces a new turn to the host, and no turn is starting
// here — a goal decision must not tell the daemon a turn began.
func (s *Session) terminateGoalOnError(ctx context.Context, err error) {
	store := s.getOrCreateGoalStore()
	if snap, ok := store.Snapshot(); !ok || snap.Status != goal.StatusActive {
		return
	}
	if _, isUserInterrupt := interruptDrainConfig(ctx, err); isUserInterrupt {
		return // genuine user interrupt: leave the goal active
	}
	if goalRootShutdown(ctx, err) {
		// The root/daemon context is shutting down (e.g. a restart or deploy), not a
		// genuine turn failure: leave the goal active so it resumes on the next load
		// rather than being permanently blocked. This only matters now that A4
		// persists terminal transitions (/par B3, surfaced once blocks are saved).
		return
	}
	if s.AwaitingAnswer() {
		// The goal is paused waiting on the partner's free-form answer; a
		// failing background wake publishes its own failure without blocking
		// the paused goal so answering resumes it.
		return
	}
	if _, changed := s.setGoalTerminal(goal.StatusBlocked, err.Error()); changed {
		// Record the block as a steering turn (user role, the channel the goal
		// engine already speaks on): durable in the transcript and projected on
		// reload. Without this a restored session shows a blocked goal whose
		// transcript never says the goal stopped, and the only trace is the
		// ephemeral EventGoalEnded plus whatever failed turn the caller emitted
		// (provider recovery emits one; the generic lifecycle tail does not).
		s.appendTurn(schema.TurnSteering, llm.User(fmt.Sprintf(
			"[goal-blocked-on-error] Goal blocked after a turn failed: %s. The goal engine has stopped driving the objective; it resumes only via /goal clear or a new /goal.",
			err.Error())))
		s.reportGoalEnded()
		// Persist the block: terminateGoalOnError runs after processOneInput's
		// defer-save, so without this the goal is saved as still-active and would
		// resume on restart (/par A4).
		s.maybeAutoSave()
	}
}

// goalRootShutdown reports whether err is a cancellation that came from the
// root/daemon context being torn down (vs a genuine per-turn failure). On shutdown
// an active goal must be left active so it survives the restart; only a real error
// blocks it. The discriminator is the same queuedInputDrainConfig the queue uses:
// its rootCtx being Done while err is a context.Canceled is the shutdown signature.
func goalRootShutdown(ctx context.Context, err error) bool {
	if !errors.Is(err, context.Canceled) {
		return false
	}
	cfg, ok := ctx.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if !ok || cfg.rootCtx == nil {
		return false
	}
	return cfg.rootCtx.Err() != nil
}

// emitGoalEnded emits the terminal goal report from a snapshot. Every goal stop
// path routes through here so the "told why it stopped" promise holds on each one.
func (s *Session) emitGoalEnded(snap goal.Snapshot) {
	s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeGoalEnded, GoalEnded: &schema.GoalEndedNotice{Status: string(snap.Status), Reason: snap.StopReason, Iterations: snap.Iterations}})
	s.emit(events.GoalEndedData{
		Status:     string(snap.Status),
		Reason:     snap.StopReason,
		Iterations: snap.Iterations,
	})
}

// goalStateData converts the internal goal snapshot into the public event
// payload shared by every goal mutation boundary.
func goalStateData(snap goal.Snapshot) events.GoalStateData {
	return events.GoalStateData{
		Objective:  snap.Objective,
		Status:     string(snap.Status),
		Iterations: snap.Iterations,
	}
}

// emitGoalUpdated publishes one committed non-clear goal transition. Callers
// invoke it only after the store mutation has released its own mutex.
func (s *Session) emitGoalUpdated(snap goal.Snapshot) {
	state := goalStateData(snap)
	s.emit(events.GoalUpdatedData{Goal: &state})
}

// emitCurrentGoalState snapshots and publishes the current store state. A
// missing snapshot deliberately carries a nil Goal so JSON encodes goal:null.
// This helper must never be called while Session.mu is held because emit reads
// session provenance through the same mutex.
func (s *Session) emitCurrentGoalState() {
	if snap, ok := s.getOrCreateGoalStore().Snapshot(); ok {
		s.emitGoalUpdated(snap)
		return
	}
	s.emit(events.GoalUpdatedData{Goal: nil})
}

// setGoalTerminal commits and announces a terminal transition as one ordered
// unit. The goal store releases its own mutex before emission, and this helper
// never takes Session.mu.
func (s *Session) setGoalTerminal(status goal.Status, reason string) (goal.Snapshot, bool) {
	snap, res := s.transitionGoalTerminal(status, reason)
	return snap, res == goal.SetTerminalSuccess
}

func (s *Session) transitionGoalTerminal(status goal.Status, reason string) (goal.Snapshot, goal.SetTerminalResult) {
	s.goalUpdateMu.Lock()
	defer s.goalUpdateMu.Unlock()
	store := s.getOrCreateGoalStore()
	snap, res := store.TransitionTerminal(status, reason, s.sclock().Now())
	if res == goal.SetTerminalSuccess {
		s.emitGoalUpdated(snap)
	}
	return snap, res
}
