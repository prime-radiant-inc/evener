package goal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

const progressEvalTimeout = 15 * time.Second

// Host supplies Session-owned locking, clock, mutation admission, prompt
// caches, event sinks, dependent probes, and cheap-model completion without
// coupling package goal to package agent.
//
// Methods suffixed with Locked are called while Host.Lock is held. All other
// methods may be called outside Host.Lock; methods noted as taking controller
// or job-manager locks are never called while Runtime.mu or Host.Lock is held.
type Host interface {
	Lock()
	Unlock()
	Now() time.Time
	BeginRetirementMutation() (release func(), err error)
	KickFuncLocked() func(string)
	WiredLocked() bool
	PendingAskLocked() bool
	WaitingOnHumanLocked() bool
	SteeringParkedLocked() bool
	QuietBoundaryLocked() bool
	ClearAwaitingAnswerLocked()
	RefreshPromptCachesLocked() string
	ReportPromptWarning(warning string)
	Emit(data events.EventData)
	RecordGoalEndedNotice(snap Snapshot)
	SyncHoldTimer(active bool, epoch uint64)
	AutoSave()
	HasWakePendingDependents() bool
	HasRunnableUserInput() bool
	HasInlineDrainableTerminalCompletion() bool
	TakeContinuationRunSignals() (stoodDown, loopDetected bool)
	AppendSteering(text string)
	AwaitingAnswer() bool
	IsUserInterrupt(ctx context.Context, err error) bool
	IsRootShutdown(ctx context.Context, err error) bool
	BeforeInterventionPublish()
	ProgressEvalReady() error
	ProgressHistoryTail() []schema.Turn
	ProgressRuntimeSnapshot() ProgressRuntime
	CompleteProgressEval(ctx context.Context, req llm.Request) (string, error)
}

// Runtime owns a session's goal store, serialization mutex, in-turn and
// dependent-hold flags, continuation identity, and drain-local handoff state.
// The zero value is ready to use.
//
// Lock discipline:
//   - mu serializes each goal-store mutation with its GOAL_UPDATED event and
//     intervention publication. It is acquired before Host.Lock (Session.mu)
//     and before jobManager.mu (reached via Emit).
//   - inTurn, dependentsHeld, parkedOnDependents, holdEpoch, contIdentity, and
//     handoff are guarded by Host.Lock (Session.mu).
type Runtime struct {
	mu                 locktrace.Mutex
	store              *Store
	storeOnce          sync.Once
	inTurn             bool
	dependentsHeld     bool
	parkedOnDependents bool
	holdEpoch          uint64
	contIdentity       Identity
	handoff            Handoff
}

// Store returns the session's goal store, initializing it lazily on first call.
// The initialization body never emits events or acquires Runtime.mu or Host.Lock.
func (r *Runtime) Store() *Store {
	r.storeOnce.Do(func() {
		r.store = NewStore()
	})
	return r.store
}

// Lock acquires the goal serialization mutex.
func (r *Runtime) Lock() { r.mu.Lock() }

// Unlock releases the goal serialization mutex.
func (r *Runtime) Unlock() { r.mu.Unlock() }

// TryLock attempts to acquire the goal serialization mutex without blocking.
func (r *Runtime) TryLock() bool { return r.mu.TryLock() }

// HoldLock acquires the goal serialization mutex and returns its unlock func.
func (r *Runtime) HoldLock() func() {
	r.mu.Lock()
	return r.mu.Unlock
}

// LockIdentity returns the locktrace identity of the serialization mutex.
func (r *Runtime) LockIdentity() *locktrace.Identity { return &r.mu.Identity }

// NameLock binds the serialization mutex to tracer under name.
func (r *Runtime) NameLock(name string, tracer *locktrace.Tracer) { r.mu.Name(name, tracer) }

// InTurnLocked reports whether an input call is currently in flight.
// Caller must hold Host.Lock.
func (r *Runtime) InTurnLocked() bool { return r.inTurn }

// SetInTurnLocked records whether an input call is currently in flight.
// Caller must hold Host.Lock.
func (r *Runtime) SetInTurnLocked(inTurn bool) { r.inTurn = inTurn }

// DependentsHeldLocked reports whether the last turn held continuation for
// wake-pending dependents. Caller must hold Host.Lock.
func (r *Runtime) DependentsHeldLocked() bool { return r.dependentsHeld }

// SetDependentsHeldLocked sets the pending per-turn dependent hold flag.
// Caller must hold Host.Lock.
func (r *Runtime) SetDependentsHeldLocked(held bool) { r.dependentsHeld = held }

// SetParkedOnDependentsLocked updates parkedOnDependents and returns the
// (active, epoch) pair to push into jobManager after releasing Host.Lock.
// Returns epoch 0 when the state did not change. Caller must hold Host.Lock.
func (r *Runtime) SetParkedOnDependentsLocked(parked bool) (bool, uint64) {
	if r.parkedOnDependents == parked {
		return parked, 0
	}
	r.parkedOnDependents = parked
	r.holdEpoch++
	return parked, r.holdEpoch
}

// ResetHandoffLocked clears all drain-local handoff state. Caller must hold Host.Lock.
func (r *Runtime) ResetHandoffLocked() { r.handoff = Handoff{} }

// NoteBoundaryLocked records the labeled exit the worker just took.
// Caller must hold Host.Lock.
func (r *Runtime) NoteBoundaryLocked(b Boundary) { r.handoff.Boundary = b }

// ArmInlineLocked marks the drain's own scheduled continuation so its
// admission may resume silently. Caller must hold Host.Lock.
func (r *Runtime) ArmInlineLocked() { r.handoff.Inline = true }

// TakeHandoffLocked consumes the boundary label and inline marker while
// retaining the delivered generation. Caller must hold Host.Lock.
func (r *Runtime) TakeHandoffLocked() Handoff { return r.handoff.Take() }

// RecordDeliveryLocked updates the delivered generation after a committed
// continuation turn. Caller must hold Host.Lock.
func (r *Runtime) RecordDeliveryLocked(admission Handoff, eval EvalState, input string, committed bool) {
	r.handoff.RecordDelivery(admission, eval, input, committed)
}

// SetContIdentityLocked records the goal identity admitted for the current
// continuation turn. Caller must hold Host.Lock.
func (r *Runtime) SetContIdentityLocked(id Identity) { r.contIdentity = id }

// TakeContIdentityLocked consumes and clears the admitted goal identity.
// Caller must hold Host.Lock.
func (r *Runtime) TakeContIdentityLocked() Identity {
	id := r.contIdentity
	r.contIdentity = Identity{}
	return id
}

// ClearContIdentityLocked clears the admitted goal identity.
// Caller must hold Host.Lock.
func (r *Runtime) ClearContIdentityLocked() { r.contIdentity = Identity{} }

// SetGoal sets the session's objective and starts (or arms) the goal loop. It
// rejects an empty objective. Under Host.Lock, the in-turn flag decides between
// deferring to the running drain-loop gate (started=false) and kicking an idle
// session outside the lock (started=true). Holding Host.Lock across the write
// and flag read makes this mutually exclusive with SettleOnIdle.
//
// Arm, don't kick, while a question is genuinely pending (spec §5.3).
func (r *Runtime) SetGoal(host Host, objective string) (started bool, err error) {
	release, admissionErr := host.BeginRetirementMutation()
	if admissionErr != nil {
		return false, admissionErr
	}
	defer release()
	objective = strings.TrimSpace(objective)
	if objective == "" {
		return false, errors.New("goal objective must not be empty")
	}
	store := r.Store()
	r.mu.Lock()

	host.Lock()
	store.Set(objective, host.Now())
	inTurn := r.inTurn
	kick := host.KickFuncLocked()
	pendingAsk := host.PendingAskLocked()
	host.ClearAwaitingAnswerLocked()
	r.dependentsHeld = false
	holdActive, holdEpoch := r.SetParkedOnDependentsLocked(false)
	promptWarning := host.RefreshPromptCachesLocked()
	host.Unlock()
	host.ReportPromptWarning(promptWarning)
	r.emitCurrentState(host)
	r.mu.Unlock()
	host.SyncHoldTimer(holdActive, holdEpoch)
	host.AutoSave()

	if inTurn || kick == nil || pendingAsk {
		return false, nil
	}
	kick(Render(objective))
	return true, nil
}

// ClearGoal removes the session's goal under the same lock coordination as
// SetGoal so a clear racing the drain-loop gate cannot leak an extra
// continuation.
func (r *Runtime) ClearGoal(host Host) error {
	release, err := host.BeginRetirementMutation()
	if err != nil {
		return err
	}
	defer release()
	r.mu.Lock()
	host.Lock()
	r.Store().Clear()
	r.dependentsHeld = false
	holdActive, holdEpoch := r.SetParkedOnDependentsLocked(false)
	promptWarning := host.RefreshPromptCachesLocked()
	host.Unlock()
	host.ReportPromptWarning(promptWarning)
	r.emitCurrentState(host)
	r.mu.Unlock()
	host.SyncHoldTimer(holdActive, holdEpoch)
	host.AutoSave()
	return nil
}

// Status reports the session's current /goal lifecycle state. ok is false when
// no goal is set.
func (r *Runtime) Status() (status string, iterations int, ok bool) {
	snap, ok := r.Store().Snapshot()
	if !ok {
		return "", 0, false
	}
	return string(snap.Status), snap.Iterations, true
}

// HasConfigured reports whether any goal (active or terminal) is currently
// configured on the session.
func (r *Runtime) HasConfigured() bool {
	_, ok := r.Store().Snapshot()
	return ok
}

// EvaluateProgress runs one cheap-model progress evaluation for eval outside
// Runtime.mu and Host.Lock. Oversized objectives fail open as ProgressUncertain.
func (r *Runtime) EvaluateProgress(ctx context.Context, host Host, eval EvalState, loopDetected bool) (ProgressVerdict, error) {
	if eval.ObjectiveTooLarge() {
		return ProgressVerdict{Status: ProgressUncertain}, nil
	}
	if err := host.ProgressEvalReady(); err != nil {
		return ProgressVerdict{}, err
	}
	hist := host.ProgressHistoryTail()
	rt := host.ProgressRuntimeSnapshot()
	userPrompt := BuildProgressPrompt(eval, rt, hist, loopDetected)

	callCtx, cancel := context.WithTimeout(ctx, progressEvalTimeout)
	defer cancel()

	text, err := host.CompleteProgressEval(callCtx, ProgressRequest(userPrompt))
	if err != nil {
		return ProgressVerdict{}, err
	}
	return ParseProgressVerdict(text)
}

// EvaluateDueProgressAtContinuationStart runs any due cheap-model progress
// evaluation once at the start of an admitted continuation turn under the
// turn's cancellation context.
//
// Returns (input, true, nil) to proceed, ("", false, nil) to stand down cleanly,
// or ("", false, ctx.Err()) when canceled.
func (r *Runtime) EvaluateDueProgressAtContinuationStart(ctx context.Context, host Host, fallbackInput string, goalOrigin bool) (string, bool, error) {
	store := r.Store()
	evalState, due := store.DueEvaluation()
	host.Lock()
	r.handoff.MarkDrive(goalOrigin, due, fallbackInput, evalState)
	host.Unlock()
	if !due {
		return fallbackInput, true, nil
	}
	if host.HasRunnableUserInput() {
		return "", false, nil
	}
	verdict, evalErr := r.EvaluateProgress(ctx, host, evalState, evalState.LoopDetected)
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	if evalErr != nil {
		verdict = ProgressVerdict{Status: ProgressUncertain}
	}
	if host.HasRunnableUserInput() || (verdict.Status == ProgressStalled && host.HasInlineDrainableTerminalCompletion()) {
		return "", false, nil
	}

	r.mu.Lock()
	curEval, curOK := store.EvaluationSnapshot()
	if !curOK {
		r.mu.Unlock()
		r.ReportEnded(host)
		return "", false, nil
	}
	if curEval.Generation != evalState.Generation {
		r.mu.Unlock()
		if host.HasRunnableUserInput() {
			return "", false, nil
		}
		return fallbackInput, true, nil
	}

	snap, outcome := store.ApplyProgressAssessment(verdict, host.Now())
	r.emitUpdated(host, snap)
	r.mu.Unlock()

	switch outcome {
	case OutcomeWait:
		host.Lock()
		canPark := host.WiredLocked()
		host.Unlock()
		if canPark && host.HasWakePendingDependents() {
			r.mu.Lock()
			waitEval, waitOK := store.EvaluationSnapshot()
			sameGoal := waitOK && waitEval.Generation == evalState.Generation
			if sameGoal {
				r.markDependentsHeld(host)
			}
			r.mu.Unlock()
			if sameGoal {
				host.AutoSave()
				return "", false, nil
			}
			if waitOK {
				if host.HasRunnableUserInput() {
					return "", false, nil
				}
				return fallbackInput, true, nil
			}
			return "", false, nil
		}
		host.AutoSave()
	case OutcomeIntervene:
		host.BeforeInterventionPublish()
		r.mu.Lock()
		if pubEval, pubOK := store.EvaluationSnapshot(); pubOK && pubEval.Generation == evalState.Generation {
			host.AppendSteering(RenderStallIntervention(verdict))
		}
		r.mu.Unlock()
		host.AutoSave()
	case OutcomeBlocked:
		host.AppendSteering(RenderBlockedSteering(snap.StopReason))
		r.ReportEnded(host)
		host.AutoSave()
		return "", false, nil
	default:
		host.AutoSave()
	}

	if host.HasRunnableUserInput() {
		return "", false, nil
	}
	return fallbackInput, true, nil
}

// ArmContinuation runs in the drain-loop gate after a turn completes, folding
// continuation cadence into the store without invoking the classifier directly.
func (r *Runtime) ArmContinuation(host Host, progressed, wasContinuation bool) (string, bool) {
	var hold WakeHold
	if preSnap, ok := r.Store().Snapshot(); ok && preSnap.Status == StatusActive {
		host.Lock()
		quietYield := host.QuietBoundaryLocked()
		wired := host.WiredLocked()
		host.Unlock()
		if wired {
			if when := HoldOnWake(wasContinuation, progressed, quietYield); when != NoHold && host.HasWakePendingDependents() {
				hold = when
			}
		}
	}
	host.Lock()
	admittedGoalID := r.TakeContIdentityLocked()
	host.Unlock()
	stoodDown, loopDetected := host.TakeContinuationRunSignals()

	r.mu.Lock()
	store := r.Store()
	snap, ok := store.Snapshot()
	if !ok {
		r.mu.Unlock()
		return "", false
	}
	if snap.Status != StatusActive {
		r.mu.Unlock()
		r.ReportEnded(host)
		return "", false
	}
	if stoodDown {
		host.Lock()
		held := r.dependentsHeld
		host.Unlock()
		r.mu.Unlock()
		if held {
			return "", false
		}
		return Render(snap.Objective), true
	}
	if hold == HoldBeforeFold {
		r.markDependentsHeld(host)
		r.mu.Unlock()
		return "", false
	}
	if !wasContinuation {
		r.mu.Unlock()
		return Render(snap.Objective), true
	}
	if curBeforeFold, okBeforeFold := store.EvaluationSnapshot(); okBeforeFold && !admittedGoalID.Matches(curBeforeFold) {
		r.mu.Unlock()
		return Render(curBeforeFold.Objective), true
	}
	snap, stillActive := store.FoldContinuation(progressed, loopDetected, host.Now())
	r.emitUpdated(host, snap)
	if !stillActive {
		r.mu.Unlock()
		r.ReportEnded(host)
		return "", false
	}
	if hold == HoldAfterFold {
		r.markDependentsHeld(host)
		r.mu.Unlock()
		host.AutoSave()
		return "", false
	}
	r.mu.Unlock()
	host.AutoSave()
	return Render(snap.Objective), true
}

// RecordExternalProgress clears an active goal's accumulated NoProgressStreak
// when a non-continuation turn finishes with a mutating tool call.
func (r *Runtime) RecordExternalProgress(host Host) {
	r.mu.Lock()
	resetSnap, changed := r.Store().ResetNoProgressStreak(host.Now())
	if changed {
		r.emitUpdated(host, resetSnap)
	}
	r.mu.Unlock()
	if changed {
		host.AutoSave()
	}
}

func (r *Runtime) markDependentsHeld(host Host) {
	host.Lock()
	r.dependentsHeld = true
	host.Unlock()
}

// ClearDependentsHold releases any pending or parked dependents hold once a
// real subsequent turn has been admitted.
func (r *Runtime) ClearDependentsHold(host Host) {
	host.Lock()
	r.dependentsHeld = false
	active, epoch := r.SetParkedOnDependentsLocked(false)
	host.Unlock()
	host.SyncHoldTimer(active, epoch)
}

// HoldForQuietYield parks an active goal for the idle settle when a turn that
// skipped the goal gate ended via an explicit quiet yield while wake-pending
// dependents exist and serve-loop callbacks are wired.
func (r *Runtime) HoldForQuietYield(host Host) bool {
	if preSnap, ok := r.Store().Snapshot(); !ok || preSnap.Status != StatusActive {
		return false
	}
	host.Lock()
	canHold := host.QuietBoundaryLocked() && host.WiredLocked()
	host.Unlock()
	if !canHold || !host.HasWakePendingDependents() {
		return false
	}
	r.mu.Lock()
	snap, ok := r.Store().Snapshot()
	if !ok || snap.Status != StatusActive {
		r.mu.Unlock()
		return false
	}
	r.markDependentsHeld(host)
	r.mu.Unlock()
	return true
}

// ReportEnded emits the terminal EventGoalEnded report once via the store's
// once-gate.
func (r *Runtime) ReportEnded(host Host) {
	if snap, ok := r.Store().TakeTerminalReport(); ok {
		host.RecordGoalEndedNotice(snap)
		host.Emit(events.GoalEndedData{
			Status:     string(snap.Status),
			Reason:     snap.StopReason,
			Iterations: snap.Iterations,
		})
	}
}

// SettleOnIdle clears inTurn at the drain loop's idle transition and kicks an
// active goal if one was armed in the turn-tail window and no human pause,
// parked steering, or wake-pending dependent hold suppresses it.
func (r *Runtime) SettleOnIdle(host Host) bool {
	host.Lock()
	probe := r.dependentsHeld || r.parkedOnDependents
	host.Unlock()
	wakePending := probe && host.HasWakePendingDependents()
	host.Lock()
	r.inTurn = false
	kick := host.KickFuncLocked()
	waitingOnHuman := host.WaitingOnHumanLocked()
	held := r.dependentsHeld || r.parkedOnDependents
	r.dependentsHeld = false
	parked := host.SteeringParkedLocked()
	var prompt string
	var stayParked bool
	if kick != nil && !waitingOnHuman && !parked {
		if snap, ok := r.Store().Snapshot(); ok && snap.Status == StatusActive {
			if held && wakePending {
				stayParked = true
			} else {
				prompt = Render(snap.Objective)
			}
		}
	}
	holdActive, holdEpoch := r.SetParkedOnDependentsLocked(stayParked)
	host.Unlock()
	host.SyncHoldTimer(holdActive, holdEpoch)
	if prompt != "" {
		kick(prompt)
		return true
	}
	return false
}

// TerminateOnError transitions an active goal to blocked and emits its
// terminal report when a turn ends in a non-interrupt, non-shutdown error.
func (r *Runtime) TerminateOnError(ctx context.Context, host Host, err error) {
	store := r.Store()
	if snap, ok := store.Snapshot(); !ok || snap.Status != StatusActive {
		return
	}
	if host.IsUserInterrupt(ctx, err) {
		return
	}
	if host.IsRootShutdown(ctx, err) {
		return
	}
	if host.AwaitingAnswer() {
		return
	}
	if _, changed := r.SetTerminal(host, StatusBlocked, err.Error()); changed {
		host.AppendSteering(fmt.Sprintf(
			"[goal-blocked-on-error] Goal blocked after a turn failed: %s. The goal engine has stopped driving the objective; it resumes only via /goal clear or a new /goal.",
			err.Error()))
		r.ReportEnded(host)
		host.AutoSave()
	}
}

// SetTerminal commits and announces a terminal transition as one ordered unit.
func (r *Runtime) SetTerminal(host Host, status Status, reason string) (Snapshot, bool) {
	snap, res := r.TransitionTerminal(host, status, reason)
	return snap, res == SetTerminalSuccess
}

// TransitionTerminal commits a terminal transition under Runtime.mu and emits
// GoalUpdatedData on success.
func (r *Runtime) TransitionTerminal(host Host, status Status, reason string) (Snapshot, SetTerminalResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap, res := r.Store().TransitionTerminal(status, reason, host.Now())
	if res == SetTerminalSuccess {
		r.emitUpdated(host, snap)
	}
	return snap, res
}

func (r *Runtime) emitUpdated(host Host, snap Snapshot) {
	state := events.GoalStateData{
		Objective:  snap.Objective,
		Status:     string(snap.Status),
		Iterations: snap.Iterations,
	}
	host.Emit(events.GoalUpdatedData{Goal: &state})
}

func (r *Runtime) emitCurrentState(host Host) {
	if snap, ok := r.Store().Snapshot(); ok {
		r.emitUpdated(host, snap)
		return
	}
	host.Emit(events.GoalUpdatedData{Goal: nil})
}

// RegisterTools registers the update_goal tool into reg using register and
// transition.
func RegisterTools(reg *tool.Registry, register func(*tool.Registry, tool.RegisteredTool) error, transition func(Status, string) (Snapshot, SetTerminalResult)) error {
	return register(reg, tool.RegisteredTool{
		Definition: tool.DefUpdateGoal(),
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			statusStr := fmt.Sprint(args["status"])
			var st Status
			switch statusStr {
			case "complete":
				st = StatusComplete
			case "blocked":
				st = StatusBlocked
			default:
				return nil, fmt.Errorf("update_goal: invalid status %q (must be \"complete\" or \"blocked\")", statusStr)
			}

			snap, res := transition(st, "")
			switch res {
			case SetTerminalSuccess:
				return tool.StateResult{
					Output: "Goal marked " + statusStr + ".",
					State:  stateView(snap),
				}, nil
			case SetTerminalAlreadyTerminal:
				return tool.StateResult{
					Output: "The goal for this session is already terminal (" + string(snap.Status) + "); nothing recorded — this tool only updates an active goal.",
					State:  stateView(snap),
				}, nil
			default:
				return tool.StateResult{Output: "No goal is active for this session (none was set at launch); nothing recorded — this tool only updates a goal the harness registered."}, nil
			}
		},
	})
}

func stateView(snap Snapshot) map[string]any {
	return map[string]any{
		"objective":  snap.Objective,
		"status":     string(snap.Status),
		"iterations": snap.Iterations,
		"stopReason": snap.StopReason,
	}
}
