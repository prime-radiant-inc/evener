package agent

import (
	"context"
	"errors"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

const (
	goalProgressMaxShellSummaries    = 8
	goalProgressMaxShellCommandRunes = 100
)

type sessionGoalHost struct {
	s *Session
}

func (s *Session) goalHost() sessionGoalHost {
	return sessionGoalHost{s: s}
}

func (h sessionGoalHost) Lock()          { h.s.mu.Lock() }
func (h sessionGoalHost) Unlock()        { h.s.mu.Unlock() }
func (h sessionGoalHost) Now() time.Time { return h.s.sclock().Now() }
func (h sessionGoalHost) BeginRetirementMutation() (func(), error) {
	return h.s.beginRetirementMutation("autonomous")
}
func (h sessionGoalHost) KickFuncLocked() func(string) { return h.s.kickFunc }
func (h sessionGoalHost) WiredLocked() bool            { return h.s.kickFunc != nil && h.s.notifyFunc != nil }
func (h sessionGoalHost) PendingAskLocked() bool       { return h.s.questions.HasQuestions() }
func (h sessionGoalHost) WaitingOnHumanLocked() bool   { return h.s.questions.HasPendingAskOrAnswer() }
func (h sessionGoalHost) SteeringParkedLocked() bool {
	return h.s.inbox.SteeringParkedNow(h.s.questions.HasQuestions())
}
func (h sessionGoalHost) QuietBoundaryLocked() bool          { return h.s.quietBoundaryLocked() }
func (h sessionGoalHost) ReportPromptWarning(warning string) { h.s.reportPromptRenderFailure(warning) }
func (h sessionGoalHost) Emit(data events.EventData)         { h.s.emit(data) }
func (h sessionGoalHost) AutoSave()                          { h.s.maybeAutoSave() }
func (h sessionGoalHost) HasWakePendingDependents() bool     { return h.s.hasWakePendingDependents() }
func (h sessionGoalHost) HasRunnableUserInput() bool         { return h.s.hasRunnableUserInput() }
func (h sessionGoalHost) HasInlineDrainableTerminalCompletion() bool {
	return h.s.hasInlineDrainableTerminalCompletion()
}
func (h sessionGoalHost) TakeContinuationRunSignals() (bool, bool) {
	return h.s.takeContinuationRunSignals()
}
func (h sessionGoalHost) AppendSteering(text string) {
	h.s.appendTurn(schema.TurnSteering, llm.User(text))
}
func (h sessionGoalHost) AwaitingAnswer() bool { return h.s.AwaitingAnswer() }
func (h sessionGoalHost) IsUserInterrupt(ctx context.Context, err error) bool {
	_, isUserInterrupt := interruptDrainConfig(ctx, err)
	return isUserInterrupt
}
func (h sessionGoalHost) IsRootShutdown(ctx context.Context, err error) bool {
	return goalRootShutdown(ctx, err)
}
func (h sessionGoalHost) BeforeInterventionPublish() {
	if hook := h.s.cfg.testOnly.beforeGoalInterventionPublish; hook != nil {
		hook()
	}
}

func (h sessionGoalHost) ClearAwaitingAnswerLocked() {
	if h.s.questions.ClearAwaitingAnswerIfNoQuestions() {
		h.s.syncIdleBlockedLocked()
		if h.s.state == SessionAwaiting {
			h.s.setStateIfOpenLocked(SessionIdle)
		}
	}
}

func (h sessionGoalHost) RefreshPromptCachesLocked() string {
	if h.s.reg == nil {
		return ""
	}
	h.s.rebuildToolDefsCache()
	promptWarning, _ := h.s.refreshSystemPromptCache(h.s.env)
	return promptWarning
}

func (h sessionGoalHost) RecordGoalEndedNotice(snap goal.Snapshot) {
	h.s.recordNotice(schema.NoticeInfo{
		Kind:      schema.NoticeGoalEnded,
		GoalEnded: &schema.GoalEndedNotice{Status: string(snap.Status), Reason: snap.StopReason, Iterations: snap.Iterations},
	})
}

func (h sessionGoalHost) SyncHoldTimer(active bool, epoch uint64) {
	if epoch != 0 {
		h.s.jobManager.syncGoalHold(active, epoch)
	}
}

func (h sessionGoalHost) ProgressEvalReady() error {
	if h.s.auxLLM == nil {
		return errors.New("goal progress evaluator: cheap caller unavailable")
	}
	if h.s.currentProfile() == nil {
		return errors.New("goal progress evaluator: profile unavailable")
	}
	return nil
}

func (h sessionGoalHost) ProgressHistoryTail() []schema.Turn {
	h.s.mu.Lock()
	hist := goal.ProgressHistoryTail(h.s.history)
	h.s.mu.Unlock()
	return h.s.hydration.HydrateTurnsBestEffort(h.s.TranscriptPath(), h.s.stateDir, hist)
}

func (h sessionGoalHost) ProgressRuntimeSnapshot() goal.ProgressRuntime {
	var rt goal.ProgressRuntime
	if h.s.jobManager != nil {
		shells := h.s.jobManager.runningBackgroundShells()
		if len(shells) > goalProgressMaxShellSummaries {
			shells = shells[:goalProgressMaxShellSummaries]
		}
		if len(shells) > 0 {
			rt.RunningBackgroundShells = make([]string, 0, len(shells))
			for _, sh := range shells {
				cmd := delivery.LimitWatchText(strings.Join(strings.Fields(sh.Command), " "), goalProgressMaxShellCommandRunes)
				rt.RunningBackgroundShells = append(rt.RunningBackgroundShells, sh.ID+": "+cmd)
			}
		}
	}
	if h.s.delegateController != nil {
		rt.RunningDelegates = h.s.delegateController.wakePendingDelegateCountFor(h.s, 0)
	}
	return rt
}

func (h sessionGoalHost) CompleteProgressEval(ctx context.Context, req llm.Request) (string, error) {
	profile := h.s.currentProfile()
	if profile == nil {
		return "", errors.New("goal progress evaluator: profile unavailable")
	}
	completion, err := h.s.auxLLM.Complete(h.s.apiLogContext(ctx), profile, singlecall.CompleteRequest{Request: req})
	if err != nil {
		return "", err
	}
	return completion.Response.Text(), nil
}

// SetKickFunc registers the callback an idle SetGoal uses to start the goal loop
// immediately by feeding the first continuation prompt back into the serve loop's
// input channel. The agent module must not import server, so serve.go wires this.
func (s *Session) SetKickFunc(f func(prompt string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kickFunc = f
}

// SetGoal sets the session's objective and starts (or arms) the goal loop.
func (s *Session) SetGoal(ctx context.Context, objective string) (started bool, err error) {
	_ = ctx
	return s.goal.SetGoal(s.goalHost(), objective)
}

// ClearGoal removes the session's goal.
func (s *Session) ClearGoal() error {
	return s.goal.ClearGoal(s.goalHost())
}

// GoalStatus reports the session's current /goal lifecycle state.
func (s *Session) GoalStatus() (status string, iterations int, ok bool) {
	return s.goal.Status()
}

func (s *Session) getOrCreateGoalStore() *goal.Store {
	return s.goal.Store()
}

func (s *Session) toolResultsMadeProgress(results []tool.ExecResult) bool {
	return goal.ToolResultsMadeProgress(results, s.resultToolName(), s.reg, func() (*codemode.WorkspaceStore, string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.codeWorkspace, s.lastCodeWorkspaceGenID
	})
}

// hasWakePendingDependents reports whether the session owns work guaranteed to
// deliver a future wake. It takes delegate-controller and job-manager locks and
// must never be called with goal.Runtime.mu or s.mu held.
func (s *Session) hasWakePendingDependents() bool {
	if s == nil {
		return false
	}
	if s.jobManager.hasSupervisedRunningJobs() {
		return true
	}
	return s.delegateController.hasWakePendingDelegateFor(s)
}

func (s *Session) resetGoalHandoff() {
	s.mu.Lock()
	s.goal.ResetHandoffLocked()
	s.mu.Unlock()
}

func (s *Session) noteGoalBoundary(b goal.Boundary) {
	s.mu.Lock()
	s.goal.NoteBoundaryLocked(b)
	s.mu.Unlock()
}

func (s *Session) armInlineGoalContinuation() {
	s.mu.Lock()
	s.goal.ArmInlineLocked()
	s.mu.Unlock()
}

func (s *Session) takeGoalHandoff() goal.Handoff {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.goal.TakeHandoffLocked()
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

func (s *Session) hasRunnableUserInput() bool {
	if s.pendingQueueDepth() > 0 {
		return true
	}
	if s.steeringParkedNow() || (s.clientMutations != nil && s.clientMutations.Committed().QueueHeld) {
		return false
	}
	return s.hasPendingUserSteering()
}

func (s *Session) hasInlineDrainableNotification() bool {
	if s.hasAcceptedTerminalCommunicate() {
		return false
	}
	return s.peekNotifications() > 0 || s.pendingRootDelegateAttention()
}

func (s *Session) hasInlineDrainableTerminalCompletion() bool {
	if s.hasAcceptedTerminalCommunicate() {
		return false
	}
	if s.pendingRootDelegateAttention() {
		return true
	}
	s.pendingJobNotifsMu.Lock()
	defer s.pendingJobNotifsMu.Unlock()
	return s.jobNotifs.Has(delivery.JobNotificationKindTerminal)
}

func (s *Session) evaluateGoalProgress(ctx context.Context, eval goal.EvalState, loopDetected bool) (goal.ProgressVerdict, error) {
	return s.goal.EvaluateProgress(ctx, s.goalHost(), eval, loopDetected)
}

func (s *Session) evaluateDueGoalProgressAtContinuationStart(ctx context.Context, fallbackInput string, goalOrigin bool) (string, bool, error) {
	return s.goal.EvaluateDueProgressAtContinuationStart(ctx, s.goalHost(), fallbackInput, goalOrigin)
}

func (s *Session) armGoalContinuation(progressed, wasContinuation bool) (string, bool) {
	return s.goal.ArmContinuation(s.goalHost(), progressed, wasContinuation)
}

func (s *Session) recordExternalGoalProgress() {
	s.goal.RecordExternalProgress(s.goalHost())
}

func (s *Session) clearGoalDependentsHoldOnAdmission() {
	s.goal.ClearDependentsHold(s.goalHost())
}

func (s *Session) holdGoalForQuietYield() bool {
	return s.goal.HoldForQuietYield(s.goalHost())
}

func (s *Session) reportGoalEnded() {
	s.goal.ReportEnded(s.goalHost())
}

func (s *Session) settleGoalOnIdle() bool {
	return s.goal.SettleOnIdle(s.goalHost())
}

func (s *Session) terminateGoalOnError(ctx context.Context, err error) {
	s.goal.TerminateOnError(ctx, s.goalHost(), err)
}

func (s *Session) setGoalTerminal(status goal.Status, reason string) (goal.Snapshot, bool) {
	return s.goal.SetTerminal(s.goalHost(), status, reason)
}

func (s *Session) transitionGoalTerminal(status goal.Status, reason string) (goal.Snapshot, goal.SetTerminalResult) {
	return s.goal.TransitionTerminal(s.goalHost(), status, reason)
}

// goalRootShutdown reports whether err is a cancellation that came from the
// root/daemon context being torn down rather than a genuine per-turn failure.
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
