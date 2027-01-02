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

// Deps carries immutable collaborators and test seams for Runtime operations.
type Deps struct {
	Now                       func() time.Time
	BeforeInterventionPublish func()
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// ProgressEvalInput is the lock-free snapshot required to build one
// progress-evaluation prompt.
type ProgressEvalInput struct {
	History []schema.Turn
	Runtime ProgressRuntime
}

// HoldTimerUpdate describes a parked-on-dependents change to push into the job
// manager after releasing Runtime.mu and Session.mu. Epoch 0 means unchanged.
type HoldTimerUpdate struct {
	Active bool
	Epoch  uint64
}

// IdleSettleInput is the Session.mu-guarded snapshot evaluated by
// Runtime.SettleOnIdleLocked when the drain loop reaches idle.
type IdleSettleInput struct {
	KickAvailable  bool
	WaitingOnHuman bool
	SteeringParked bool
	WakePending    bool
}

// IdleSettleEffect describes the post-unlock actions for SettleOnIdleLocked.
type IdleSettleEffect struct {
	Prompt string
	Hold   HoldTimerUpdate
}

// ArmContinuationInput supplies the pre-captured state for
// ArmContinuationLocked. QuietYield/Wired/AdmittedID/StoodDown/LoopDetected are
// captured before taking Runtime.mu; DependentsHeld is read under Session.mu
// while Runtime.mu is already held so SetGoal/ClearGoal cannot race it.
type ArmContinuationInput struct {
	Progressed      bool
	WasContinuation bool
	Hold            WakeHold
	AdmittedID      Identity
	StoodDown       bool
	LoopDetected    bool
	DependentsHeld  bool
	Now             time.Time
}

// ArmContinuationEffect describes the result and post-unlock actions of
// ArmContinuationLocked.
type ArmContinuationEffect struct {
	Prompt   string
	Continue bool
	// MarkHeld directs the caller to set dependentsHeld=true under Session.mu
	// before releasing Runtime.mu.
	MarkHeld bool
	Ended    *Snapshot
	AutoSave bool
}

// DueProgressInput supplies the pre-captured continuation-start state.
type DueProgressInput struct {
	EvalState     EvalState
	Due           bool
	FallbackInput string
	Wired         bool
}

// DueProgressEffect describes the result and post-unlock actions of
// EvaluateDueProgressAtContinuationStart.
type DueProgressEffect struct {
	Input    string
	Proceed  bool
	AutoSave bool
	Ended    *Snapshot
	// WaitCheckGeneration is non-zero when OutcomeWait saw wake-pending
	// dependents. The caller re-checks EvaluationSnapshot().Generation against
	// this value and sets dependentsHeld=true atomically under
	// Runtime.mu > Session.mu.
	WaitCheckGeneration uint64
}

// TerminateInput supplies the pre-classified turn-error context for
// TerminateOnError.
type TerminateInput struct {
	Err            error
	UserInterrupt  bool
	RootShutdown   bool
	AwaitingAnswer bool
	Now            time.Time
}

// TerminateEffect describes the post-unlock actions of TerminateOnError.
type TerminateEffect struct {
	SteeringText string
	Ended        *Snapshot
	AutoSave     bool
}

// Host supplies the narrow, lock-free session seams that goal.Runtime needs.
// Implementations own their own locking; Host exposes no lock methods and no
// *Locked callbacks.
//
// Emit and AppendSteering may be called while Runtime.mu is held.
// HasWakePendingDependents, HasRunnableUserInput,
// HasInlineDrainableTerminalCompletion, PrepareProgressEval, and
// CompleteProgressEval are never called while Runtime.mu is held.
type Host interface {
	Emit(data events.EventData)
	AppendSteering(text string)
	HasWakePendingDependents() bool
	HasRunnableUserInput() bool
	HasInlineDrainableTerminalCompletion() bool
	PrepareProgressEval() (ProgressEvalInput, error)
	CompleteProgressEval(ctx context.Context, req llm.Request) (string, error)
}

// Runtime owns a session's goal store, serialization mutex, in-turn and
// dependent-hold flags, continuation identity, and drain-local handoff state.
// The zero value is ready to use.
//
// Lock discipline:
//   - mu serializes each goal-store mutation with its GOAL_UPDATED event and
//     intervention publication. It is acquired before Session.mu and before
//     jobManager.mu (reached via Emit).
//   - inTurn, dependentsHeld, parkedOnDependents, holdEpoch, contIdentity, and
//     handoff are guarded by Session.mu.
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

// ValidateObjective trims objective and rejects an empty value.
func ValidateObjective(objective string) (string, error) {
	objective = strings.TrimSpace(objective)
	if objective == "" {
		return "", errors.New("goal objective must not be empty")
	}
	return objective, nil
}

// Store returns the session's goal store, initializing it lazily on first call.
// The initialization body never emits events or acquires Runtime.mu or Session.mu.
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
// Caller must hold Session.mu.
func (r *Runtime) InTurnLocked() bool { return r.inTurn }

// SetInTurnLocked records whether an input call is currently in flight.
// Caller must hold Session.mu.
func (r *Runtime) SetInTurnLocked(inTurn bool) { r.inTurn = inTurn }

// DependentsHeldLocked reports whether the last turn held continuation for
// wake-pending dependents. Caller must hold Session.mu.
func (r *Runtime) DependentsHeldLocked() bool { return r.dependentsHeld }

// SetDependentsHeldLocked sets the pending per-turn dependent hold flag.
// Caller must hold Session.mu.
func (r *Runtime) SetDependentsHeldLocked(held bool) { r.dependentsHeld = held }

// DependentsHoldActiveLocked reports whether either a pending per-turn hold or
// a parked-on-dependents hold is currently set. Caller must hold Session.mu.
func (r *Runtime) DependentsHoldActiveLocked() bool {
	return r.dependentsHeld || r.parkedOnDependents
}

// SetParkedOnDependentsLocked updates parkedOnDependents and returns the
// (active, epoch) pair to push into jobManager after releasing Session.mu.
// Returns epoch 0 when the state did not change. Caller must hold Session.mu.
func (r *Runtime) SetParkedOnDependentsLocked(parked bool) (bool, uint64) {
	if r.parkedOnDependents == parked {
		return parked, 0
	}
	r.parkedOnDependents = parked
	r.holdEpoch++
	return parked, r.holdEpoch
}

// ClearDependentsHoldLocked clears both dependentsHeld and parkedOnDependents
// and returns the hold-timer update to publish after releasing Session.mu.
// Caller must hold Session.mu.
func (r *Runtime) ClearDependentsHoldLocked() HoldTimerUpdate {
	r.dependentsHeld = false
	active, epoch := r.SetParkedOnDependentsLocked(false)
	return HoldTimerUpdate{Active: active, Epoch: epoch}
}

// SetLocked stores a new active objective, clears any prior dependent hold, and
// returns the in-turn flag and hold-timer update. Caller must hold Runtime.mu
// and Session.mu.
func (r *Runtime) SetLocked(objective string, now time.Time) (inTurn bool, hold HoldTimerUpdate) {
	r.Store().Set(objective, now)
	return r.inTurn, r.ClearDependentsHoldLocked()
}

// ClearLocked clears the session's goal and any prior dependent hold, returning
// the hold-timer update. Caller must hold Runtime.mu and Session.mu.
func (r *Runtime) ClearLocked() HoldTimerUpdate {
	r.Store().Clear()
	return r.ClearDependentsHoldLocked()
}

// ResetHandoffLocked clears all drain-local handoff state. Caller must hold Session.mu.
func (r *Runtime) ResetHandoffLocked() { r.handoff = Handoff{} }

// NoteBoundaryLocked records the labeled exit the worker just took.
// Caller must hold Session.mu.
func (r *Runtime) NoteBoundaryLocked(b Boundary) { r.handoff.Boundary = b }

// ArmInlineLocked marks the drain's own scheduled continuation so its
// admission may resume silently. Caller must hold Session.mu.
func (r *Runtime) ArmInlineLocked() { r.handoff.Inline = true }

// TakeHandoffLocked consumes the boundary label and inline marker while
// retaining the delivered generation. Caller must hold Session.mu.
func (r *Runtime) TakeHandoffLocked() Handoff { return r.handoff.Take() }

// MarkDriveLocked records drive origin metadata for start-of-turn evaluation.
// Caller must hold Session.mu.
func (r *Runtime) MarkDriveLocked(goalOrigin, due bool, fallbackInput string, eval EvalState) {
	r.handoff.MarkDrive(goalOrigin, due, fallbackInput, eval)
}

// RecordDeliveryLocked updates the delivered generation after a committed
// continuation turn. Caller must hold Session.mu.
func (r *Runtime) RecordDeliveryLocked(admission Handoff, eval EvalState, input string, committed bool) {
	r.handoff.RecordDelivery(admission, eval, input, committed)
}

// SetContIdentityLocked records the goal identity admitted for the current
// continuation turn. Caller must hold Session.mu.
func (r *Runtime) SetContIdentityLocked(id Identity) { r.contIdentity = id }

// TakeContIdentityLocked consumes and clears the admitted goal identity.
// Caller must hold Session.mu.
func (r *Runtime) TakeContIdentityLocked() Identity {
	id := r.contIdentity
	r.contIdentity = Identity{}
	return id
}

// ClearContIdentityLocked clears the admitted goal identity.
// Caller must hold Session.mu.
func (r *Runtime) ClearContIdentityLocked() { r.contIdentity = Identity{} }

// SettleOnIdleLocked clears inTurn at the drain loop's idle transition and
// computes whether to park on wake-pending dependents or kick an active goal
// set in the turn-tail window. Caller must hold Session.mu.
func (r *Runtime) SettleOnIdleLocked(in IdleSettleInput) IdleSettleEffect {
	r.inTurn = false
	held := r.dependentsHeld || r.parkedOnDependents
	r.dependentsHeld = false
	var prompt string
	var stayParked bool
	if in.KickAvailable && !in.WaitingOnHuman && !in.SteeringParked {
		if snap, ok := r.Store().Snapshot(); ok && snap.Status == StatusActive {
			if held && in.WakePending {
				stayParked = true
			} else {
				prompt = Render(snap.Objective)
			}
		}
	}
	active, epoch := r.SetParkedOnDependentsLocked(stayParked)
	return IdleSettleEffect{
		Prompt: prompt,
		Hold:   HoldTimerUpdate{Active: active, Epoch: epoch},
	}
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

// IsActive reports whether an active goal is currently stored.
func (r *Runtime) IsActive() bool {
	snap, ok := r.Store().Snapshot()
	return ok && snap.Status == StatusActive
}

// TakeTerminalReport returns the terminal goal snapshot exactly once.
func (r *Runtime) TakeTerminalReport() (Snapshot, bool) {
	return r.Store().TakeTerminalReport()
}

func (r *Runtime) takeTerminalReportPtr() *Snapshot {
	snap, ok := r.Store().TakeTerminalReport()
	if !ok {
		return nil
	}
	return &snap
}

// EvaluateProgress runs one cheap-model progress evaluation for eval outside
// Runtime.mu and Session.mu. Oversized objectives fail open as ProgressUncertain.
func (r *Runtime) EvaluateProgress(ctx context.Context, host Host, eval EvalState, loopDetected bool) (ProgressVerdict, error) {
	if eval.ObjectiveTooLarge() {
		return ProgressVerdict{Status: ProgressUncertain}, nil
	}
	in, err := host.PrepareProgressEval()
	if err != nil {
		return ProgressVerdict{}, err
	}
	userPrompt := BuildProgressPrompt(eval, in.Runtime, in.History, loopDetected)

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
// turn's cancellation context. Caller must not hold Runtime.mu or Session.mu.
func (r *Runtime) EvaluateDueProgressAtContinuationStart(ctx context.Context, deps Deps, host Host, in DueProgressInput) (DueProgressEffect, error) {
	if !in.Due {
		return DueProgressEffect{Input: in.FallbackInput, Proceed: true}, nil
	}
	if host.HasRunnableUserInput() {
		return DueProgressEffect{}, nil
	}
	evalState := in.EvalState
	verdict, evalErr := r.EvaluateProgress(ctx, host, evalState, evalState.LoopDetected)
	if ctx.Err() != nil {
		return DueProgressEffect{}, ctx.Err()
	}
	if evalErr != nil {
		verdict = ProgressVerdict{Status: ProgressUncertain}
	}
	if host.HasRunnableUserInput() || (verdict.Status == ProgressStalled && host.HasInlineDrainableTerminalCompletion()) {
		return DueProgressEffect{}, nil
	}

	r.mu.Lock()
	store := r.Store()
	curEval, curOK := store.EvaluationSnapshot()
	if !curOK {
		r.mu.Unlock()
		return DueProgressEffect{Ended: r.takeTerminalReportPtr()}, nil
	}
	if curEval.Generation != evalState.Generation {
		r.mu.Unlock()
		if host.HasRunnableUserInput() {
			return DueProgressEffect{}, nil
		}
		return DueProgressEffect{Input: in.FallbackInput, Proceed: true}, nil
	}

	snap, outcome := store.ApplyProgressAssessment(verdict, deps.now())
	r.emitUpdated(host, snap)
	r.mu.Unlock()

	switch outcome {
	case OutcomeWait:
		if in.Wired && host.HasWakePendingDependents() {
			return DueProgressEffect{WaitCheckGeneration: evalState.Generation}, nil
		}
	case OutcomeIntervene:
		if deps.BeforeInterventionPublish != nil {
			deps.BeforeInterventionPublish()
		}
		r.mu.Lock()
		if pubEval, pubOK := store.EvaluationSnapshot(); pubOK && pubEval.Generation == evalState.Generation {
			host.AppendSteering(RenderStallIntervention(verdict))
		}
		r.mu.Unlock()
	case OutcomeBlocked:
		host.AppendSteering(RenderBlockedSteering(snap.StopReason))
		return DueProgressEffect{Ended: r.takeTerminalReportPtr(), AutoSave: true}, nil
	}

	if host.HasRunnableUserInput() {
		return DueProgressEffect{AutoSave: true}, nil
	}
	return DueProgressEffect{Input: in.FallbackInput, Proceed: true, AutoSave: true}, nil
}

// ArmContinuationLocked folds continuation cadence into the store without
// invoking the classifier. Caller must hold Runtime.mu (and must not hold
// Session.mu, so Emit preserves Runtime.mu > jobManager.mu).
func (r *Runtime) ArmContinuationLocked(host Host, in ArmContinuationInput) ArmContinuationEffect {
	store := r.Store()
	snap, ok := store.Snapshot()
	if !ok {
		return ArmContinuationEffect{}
	}
	if snap.Status != StatusActive {
		return ArmContinuationEffect{Ended: r.takeTerminalReportPtr()}
	}
	if in.StoodDown {
		if in.DependentsHeld {
			return ArmContinuationEffect{}
		}
		return ArmContinuationEffect{Prompt: Render(snap.Objective), Continue: true}
	}
	if in.Hold == HoldBeforeFold {
		return ArmContinuationEffect{MarkHeld: true}
	}
	if !in.WasContinuation {
		return ArmContinuationEffect{Prompt: Render(snap.Objective), Continue: true}
	}
	if curBeforeFold, okBeforeFold := store.EvaluationSnapshot(); okBeforeFold && !in.AdmittedID.Matches(curBeforeFold) {
		return ArmContinuationEffect{Prompt: Render(curBeforeFold.Objective), Continue: true}
	}
	snap, stillActive := store.FoldContinuation(in.Progressed, in.LoopDetected, in.Now)
	r.emitUpdated(host, snap)
	if !stillActive {
		return ArmContinuationEffect{Ended: r.takeTerminalReportPtr()}
	}
	if in.Hold == HoldAfterFold {
		return ArmContinuationEffect{MarkHeld: true, AutoSave: true}
	}
	return ArmContinuationEffect{Prompt: Render(snap.Objective), Continue: true, AutoSave: true}
}

// RecordExternalProgress clears an active goal's accumulated NoProgressStreak
// when a non-continuation turn finishes with a mutating tool call. It reports
// whether state changed and should be autosaved.
func (r *Runtime) RecordExternalProgress(host Host, now time.Time) bool {
	r.mu.Lock()
	resetSnap, changed := r.Store().ResetNoProgressStreak(now)
	if changed {
		r.emitUpdated(host, resetSnap)
	}
	r.mu.Unlock()
	return changed
}

// TerminateOnError transitions an active goal to blocked when a turn ends in a
// non-interrupt, non-shutdown error while not awaiting a free-form answer.
func (r *Runtime) TerminateOnError(host Host, in TerminateInput) TerminateEffect {
	if snap, ok := r.Store().Snapshot(); !ok || snap.Status != StatusActive {
		return TerminateEffect{}
	}
	if in.UserInterrupt || in.RootShutdown || in.AwaitingAnswer {
		return TerminateEffect{}
	}
	if _, changed := r.SetTerminal(host, StatusBlocked, in.Err.Error(), in.Now); !changed {
		return TerminateEffect{}
	}
	return TerminateEffect{
		SteeringText: fmt.Sprintf(
			"[goal-blocked-on-error] Goal blocked after a turn failed: %s. The goal engine has stopped driving the objective; it resumes only via /goal clear or a new /goal.",
			in.Err.Error()),
		Ended:    r.takeTerminalReportPtr(),
		AutoSave: true,
	}
}

// SetTerminal commits and announces a terminal transition as one ordered unit.
func (r *Runtime) SetTerminal(host Host, status Status, reason string, now time.Time) (Snapshot, bool) {
	snap, res := r.TransitionTerminal(host, status, reason, now)
	return snap, res == SetTerminalSuccess
}

// TransitionTerminal commits a terminal transition under Runtime.mu and emits
// GoalUpdatedData on success.
func (r *Runtime) TransitionTerminal(host Host, status Status, reason string, now time.Time) (Snapshot, SetTerminalResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap, res := r.Store().TransitionTerminal(status, reason, now)
	if res == SetTerminalSuccess {
		r.emitUpdated(host, snap)
	}
	return snap, res
}

// EmitCurrentState snapshots and emits the current goal state. A missing
// snapshot emits Goal: nil. Caller must hold Runtime.mu and must not hold
// Session.mu.
func (r *Runtime) EmitCurrentState(host Host) {
	if snap, ok := r.Store().Snapshot(); ok {
		r.emitUpdated(host, snap)
		return
	}
	host.Emit(events.GoalUpdatedData{Goal: nil})
}

func (r *Runtime) emitUpdated(host Host, snap Snapshot) {
	state := events.GoalStateData{
		Objective:  snap.Objective,
		Status:     string(snap.Status),
		Iterations: snap.Iterations,
	}
	host.Emit(events.GoalUpdatedData{Goal: &state})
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
