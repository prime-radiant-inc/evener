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

func (s *Session) goalDeps() goal.Deps {
	return goal.Deps{
		Now:                       func() time.Time { return s.sclock().Now() },
		BeforeInterventionPublish: s.cfg.testOnly.beforeGoalInterventionPublish,
	}
}

func (h sessionGoalHost) Emit(data events.EventData) { h.s.emit(data) }

func (h sessionGoalHost) AppendSteering(text string) {
	h.s.appendTurn(schema.TurnSteering, llm.User(text))
}

func (h sessionGoalHost) HasWakePendingDependents() bool {
	return h.s.hasWakePendingDependents()
}

func (h sessionGoalHost) HasRunnableUserInput() bool {
	return h.s.hasRunnableUserInput()
}

func (h sessionGoalHost) HasInlineDrainableTerminalCompletion() bool {
	return h.s.hasInlineDrainableTerminalCompletion()
}

func (h sessionGoalHost) PrepareProgressEval() (goal.ProgressEvalInput, error) {
	if h.s.auxLLM == nil {
		return goal.ProgressEvalInput{}, errors.New("goal progress evaluator: cheap caller unavailable")
	}
	if h.s.currentProfile() == nil {
		return goal.ProgressEvalInput{}, errors.New("goal progress evaluator: profile unavailable")
	}
	h.s.mu.Lock()
	hist := goal.ProgressHistoryTail(h.s.history)
	h.s.mu.Unlock()
	hydrated := h.s.hydration.HydrateTurnsBestEffort(h.s.TranscriptPath(), h.s.stateDir, hist)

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
	return goal.ProgressEvalInput{History: hydrated, Runtime: rt}, nil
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
	release, admissionErr := s.beginRetirementMutation("autonomous")
	if admissionErr != nil {
		return false, admissionErr
	}
	defer release()
	objective, err = goal.ValidateObjective(objective)
	if err != nil {
		return false, err
	}
	s.goal.Lock()
	s.mu.Lock()
	inTurn, hold := s.goal.SetLocked(objective, s.sclock().Now())
	kick := s.kickFunc
	pendingAsk := s.questions.HasQuestions()
	if s.questions.ClearAwaitingAnswerIfNoQuestions() {
		s.syncIdleBlockedLocked()
		if s.state == SessionAwaiting {
			s.setStateIfOpenLocked(SessionIdle)
		}
	}
	promptWarning := s.refreshGoalPromptCachesLocked()
	s.mu.Unlock()
	s.reportPromptRenderFailure(promptWarning)
	s.goal.EmitCurrentState(s.goalHost())
	s.goal.Unlock()
	s.syncGoalHoldTimer(hold)
	s.maybeAutoSave()

	if inTurn || kick == nil || pendingAsk {
		return false, nil
	}
	kick(goal.Render(objective))
	return true, nil
}

// ClearGoal removes the session's goal.
func (s *Session) ClearGoal() error {
	release, err := s.beginRetirementMutation("autonomous")
	if err != nil {
		return err
	}
	defer release()
	s.goal.Lock()
	s.mu.Lock()
	hold := s.goal.ClearLocked()
	promptWarning := s.refreshGoalPromptCachesLocked()
	s.mu.Unlock()
	s.reportPromptRenderFailure(promptWarning)
	s.goal.EmitCurrentState(s.goalHost())
	s.goal.Unlock()
	s.syncGoalHoldTimer(hold)
	s.maybeAutoSave()
	return nil
}

func (s *Session) refreshGoalPromptCachesLocked() string {
	if s.reg == nil {
		return ""
	}
	s.rebuildToolDefsCache()
	promptWarning, _ := s.refreshSystemPromptCache(s.env)
	return promptWarning
}

func (s *Session) syncGoalHoldTimer(hold goal.HoldTimerUpdate) {
	if hold.Epoch != 0 {
		s.jobManager.syncGoalHold(hold.Active, hold.Epoch)
	}
}

func (s *Session) recordGoalEnded(snap goal.Snapshot) {
	s.recordNotice(schema.NoticeInfo{
		Kind:      schema.NoticeGoalEnded,
		GoalEnded: &schema.GoalEndedNotice{Status: string(snap.Status), Reason: snap.StopReason, Iterations: snap.Iterations},
	})
	s.emit(events.GoalEndedData{
		Status:     string(snap.Status),
		Reason:     snap.StopReason,
		Iterations: snap.Iterations,
	})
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
		return s.codeMode.GoalWorkspaceSnapshot()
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
	return s.takeContinuationRunSignalsLocked()
}

func (s *Session) takeContinuationRunSignalsLocked() (stoodDown, loopDetected bool) {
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
	evalState, due := s.getOrCreateGoalStore().DueEvaluation()
	s.mu.Lock()
	s.goal.MarkDriveLocked(goalOrigin, due, fallbackInput, evalState)
	wired := s.kickFunc != nil && s.notifyFunc != nil
	s.mu.Unlock()

	eff, err := s.goal.EvaluateDueProgressAtContinuationStart(ctx, s.goalDeps(), s.goalHost(), goal.DueProgressInput{
		EvalState:     evalState,
		Due:           due,
		FallbackInput: fallbackInput,
		Wired:         wired,
	})
	if err != nil {
		return "", false, err
	}
	if eff.WaitCheckGeneration != 0 {
		s.goal.Lock()
		waitEval, waitOK := s.getOrCreateGoalStore().EvaluationSnapshot()
		sameGoal := waitOK && waitEval.Generation == eff.WaitCheckGeneration
		if sameGoal {
			s.mu.Lock()
			s.goal.SetDependentsHeldLocked(true)
			s.mu.Unlock()
		}
		s.goal.Unlock()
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
	if eff.Ended != nil {
		s.recordGoalEnded(*eff.Ended)
	}
	if eff.AutoSave {
		s.maybeAutoSave()
	}
	return eff.Input, eff.Proceed, nil
}

func (s *Session) armGoalContinuation(progressed, wasContinuation bool) (string, bool) {
	var hold goal.WakeHold
	if s.goal.IsActive() {
		s.mu.Lock()
		quietYield := s.quietBoundaryLocked()
		wired := s.kickFunc != nil && s.notifyFunc != nil
		s.mu.Unlock()
		if wired {
			if when := goal.HoldOnWake(wasContinuation, progressed, quietYield); when != goal.NoHold && s.hasWakePendingDependents() {
				hold = when
			}
		}
	}
	s.mu.Lock()
	admittedID := s.goal.TakeContIdentityLocked()
	stoodDown, loopDetected := s.takeContinuationRunSignalsLocked()
	s.mu.Unlock()

	s.goal.Lock()
	s.mu.Lock()
	dependentsHeld := s.goal.DependentsHeldLocked()
	s.mu.Unlock()
	eff := s.goal.ArmContinuationLocked(s.goalHost(), goal.ArmContinuationInput{
		Progressed:      progressed,
		WasContinuation: wasContinuation,
		Hold:            hold,
		AdmittedID:      admittedID,
		StoodDown:       stoodDown,
		LoopDetected:    loopDetected,
		DependentsHeld:  dependentsHeld,
		Now:             s.sclock().Now(),
	})
	if eff.MarkHeld {
		s.mu.Lock()
		s.goal.SetDependentsHeldLocked(true)
		s.mu.Unlock()
	}
	s.goal.Unlock()

	if eff.Ended != nil {
		s.recordGoalEnded(*eff.Ended)
	}
	if eff.AutoSave {
		s.maybeAutoSave()
	}
	return eff.Prompt, eff.Continue
}

func (s *Session) recordExternalGoalProgress() {
	if s.goal.RecordExternalProgress(s.goalHost(), s.sclock().Now()) {
		s.maybeAutoSave()
	}
}

func (s *Session) clearGoalDependentsHoldOnAdmission() {
	s.mu.Lock()
	hold := s.goal.ClearDependentsHoldLocked()
	s.mu.Unlock()
	s.syncGoalHoldTimer(hold)
}

func (s *Session) holdGoalForQuietYield() bool {
	if !s.goal.IsActive() {
		return false
	}
	s.mu.Lock()
	canHold := s.quietBoundaryLocked() && s.kickFunc != nil && s.notifyFunc != nil
	s.mu.Unlock()
	if !canHold || !s.hasWakePendingDependents() {
		return false
	}
	s.goal.Lock()
	active := s.goal.IsActive()
	if active {
		s.mu.Lock()
		s.goal.SetDependentsHeldLocked(true)
		s.mu.Unlock()
	}
	s.goal.Unlock()
	return active
}

func (s *Session) reportGoalEnded() {
	if snap, ok := s.goal.TakeTerminalReport(); ok {
		s.recordGoalEnded(snap)
	}
}

func (s *Session) settleGoalOnIdle() bool {
	s.mu.Lock()
	probe := s.goal.DependentsHoldActiveLocked()
	s.mu.Unlock()
	wakePending := probe && s.hasWakePendingDependents()

	s.mu.Lock()
	kick := s.kickFunc
	eff := s.goal.SettleOnIdleLocked(goal.IdleSettleInput{
		KickAvailable:  kick != nil,
		WaitingOnHuman: s.questions.HasPendingAskOrAnswer(),
		SteeringParked: s.inbox.SteeringParkedNow(s.questions.HasQuestions()),
		WakePending:    wakePending,
	})
	s.mu.Unlock()
	s.syncGoalHoldTimer(eff.Hold)
	if eff.Prompt != "" {
		kick(eff.Prompt)
		return true
	}
	return false
}

func (s *Session) terminateGoalOnError(ctx context.Context, err error) {
	_, isUserInterrupt := interruptDrainConfig(ctx, err)
	eff := s.goal.TerminateOnError(s.goalHost(), goal.TerminateInput{
		Err:            err,
		UserInterrupt:  isUserInterrupt,
		RootShutdown:   goalRootShutdown(ctx, err),
		AwaitingAnswer: s.AwaitingAnswer(),
		Now:            s.sclock().Now(),
	})
	if eff.SteeringText != "" {
		s.appendTurn(schema.TurnSteering, llm.User(eff.SteeringText))
	}
	if eff.Ended != nil {
		s.recordGoalEnded(*eff.Ended)
	}
	if eff.AutoSave {
		s.maybeAutoSave()
	}
}

func (s *Session) setGoalTerminal(status goal.Status, reason string) (goal.Snapshot, bool) {
	return s.goal.SetTerminal(s.goalHost(), status, reason, s.sclock().Now())
}

func (s *Session) transitionGoalTerminal(status goal.Status, reason string) (goal.Snapshot, goal.SetTerminalResult) {
	return s.goal.TransitionTerminal(s.goalHost(), status, reason, s.sclock().Now())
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
