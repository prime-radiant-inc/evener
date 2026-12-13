// Package goal implements the per-session objective engine state for /goal.
package goal

import (
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
)

// Status represents the lifecycle state of a goal. It is the declared goal
// machine in appwire, so the goal engine, the wire's GoalState and the client
// union name the same states.
type Status = appwire.GoalStatus

const (
	StatusActive   = appwire.GoalStatusActive
	StatusComplete = appwire.GoalStatusComplete
	StatusBlocked  = appwire.GoalStatusBlocked
)

// Caps and evaluation cadence. There is no iteration cap — progress is judged
// semantically by the goal progress evaluator rather than by mutation count
// alone, so useful read-only investigation, planning, and review stay active.
// ProgressCheckNonMutatingTurns triggers evaluation after consecutive
// non-mutating continuation turns; ProgressCheckPeriodicTurns triggers periodic
// checks during sustained mutating work to catch fruitless edit churn.
// GoalTurnMaxRounds bounds the tool rounds within a single goal turn.
const (
	ProgressCheckNonMutatingTurns = 3
	ProgressCheckPeriodicTurns    = 8
	GoalTurnMaxRounds             = 30
	// MaxStallInterventions bounds consecutive stall interventions without an
	// intervening progressing verdict so distinct impediment_keys get a fresh
	// recovery turn while key paraphrasing cannot loop indefinitely.
	MaxStallInterventions = 2
)

// ProgressStatus is the structured verdict returned by the goal progress
// evaluator.
type ProgressStatus string

const (
	ProgressProgressing ProgressStatus = "progressing"
	ProgressWaiting     ProgressStatus = "waiting"
	ProgressStalled     ProgressStatus = "stalled"
	ProgressUncertain   ProgressStatus = "uncertain"
)

// ProgressVerdict is the parsed outcome of one goal progress evaluation.
type ProgressVerdict struct {
	Status        ProgressStatus
	Evidence      string
	NextStep      string
	ImpedimentKey string
}

// ProgressOutcome is the drain-gate action produced by ApplyProgressAssessment.
type ProgressOutcome int

const (
	OutcomeContinue ProgressOutcome = iota
	OutcomeWait
	OutcomeIntervene
	OutcomeBlocked
)

// StallIntervention records the first supported stall finding so a later
// assessment can examine progress since the intervention before blocking.
type StallIntervention struct {
	Evidence      string
	NextStep      string
	ImpedimentKey string
	IterationAt   int
	Count         int
}

func cloneStallIntervention(in *StallIntervention) *StallIntervention {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

// Goal is the per-session objective. Guarded by Store.mu.
type Goal struct {
	Objective         string
	Status            Status
	Iterations        int                // goal continuation turns taken
	NoProgressStreak  int                // consecutive continuation turns without a successful mutation or progressing evaluation
	TurnsSinceEval    int                // continuation turns since the last progress evaluation
	EvalDue           bool               // true once a continuation fold triggers a pending semantic progress check
	EvalLoopDetected  bool               // true when intra-turn loop detection triggered the pending check
	StallIntervention *StallIntervention // non-nil after the first supported stall finding until recovery or block
	StopReason        string             // set on blocked or error termination
	reported          bool               // terminal report (EventGoalEnded) already emitted once
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// EvalState is the immutable goal snapshot passed to the out-of-lock progress
// evaluator and compared on re-entry so cleared or retargeted goals drop stale
// verdicts.
type EvalState struct {
	Objective string
	// Generation names the store-local epoch the goal belongs to. Every Set and
	// RestoreState starts a new one, so a replacement is distinguishable from
	// the goal it replaced even when objective text and CreatedAt are identical.
	Generation        uint64
	Iterations        int
	NoProgressStreak  int
	LoopDetected      bool
	StallIntervention *StallIntervention
	CreatedAt         time.Time
}

// PersistedState is the full-fidelity serializable form of Goal stored in
// SessionMeta. "reported" is intentionally omitted; it is runtime-only state.
type PersistedState struct {
	Objective         string
	Status            string
	StopReason        string
	Iterations        int
	NoProgressStreak  int
	TurnsSinceEval    int
	EvalDue           bool
	EvalLoopDetected  bool
	StallIntervention *StallIntervention
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// Snapshot is an immutable value copy of the goal for read surfaces (the status
// chip, /goal status, the appwire projection). The authoritative continue/stop
// decision lives in RecordContinuation, not a pure predicate over this.
type Snapshot struct {
	Objective        string
	Status           Status
	Iterations       int
	NoProgressStreak int
	StopReason       string
}

// Store holds one goal per session behind its own mutex (mirrors agent TaskStore).
type Store struct {
	mu         sync.Mutex
	goal       *Goal // nil = no goal set
	generation uint64
}

// NewStore returns an empty Store.
func NewStore() *Store { return &Store{} }

// Set creates a new active goal, replacing any previous goal.
func (s *Store) Set(objective string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generation++
	s.goal = &Goal{
		Objective: objective,
		Status:    StatusActive,
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// Clear removes the current goal.
func (s *Store) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.goal = nil
}

// Snapshot returns a value copy of the current goal, or (zero, false) if no goal is set.
func (s *Store) Snapshot() (Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goal == nil {
		return Snapshot{}, false
	}
	return s.snapLocked(), true
}

// SetTerminalResult describes the outcome of an attempt to transition a goal to a terminal status.
type SetTerminalResult int

const (
	SetTerminalSuccess SetTerminalResult = iota
	SetTerminalNoGoal
	SetTerminalAlreadyTerminal
	SetTerminalInvalidStatus
)

// TransitionTerminal transitions an active goal to a terminal status, distinguishing
// success, no configured goal, an already-terminal goal, and invalid status.
func (s *Store) TransitionTerminal(status Status, reason string, now time.Time) (Snapshot, SetTerminalResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !status.Valid() || !status.IsTerminal() {
		return Snapshot{}, SetTerminalInvalidStatus
	}
	if s.goal == nil {
		return Snapshot{}, SetTerminalNoGoal
	}
	if s.goal.Status != StatusActive {
		return s.snapLocked(), SetTerminalAlreadyTerminal
	}
	s.goal.Status = status
	s.goal.StopReason = reason
	s.goal.UpdatedAt = now
	return s.snapLocked(), SetTerminalSuccess
}

// SetTerminal transitions an active goal to a terminal status (used by update_goal
// and terminateGoalOnError). Returns false (no-op) if there is no active goal.
func (s *Store) SetTerminal(status Status, reason string, now time.Time) bool {
	_, res := s.TransitionTerminal(status, reason, now)
	return res == SetTerminalSuccess
}

// TakeTerminalReport returns (snapshot, true) exactly once for a terminal goal —
// the first time it is called after the goal stops — and (zero, false) thereafter
// (or when there is no goal, or the goal is still active). This makes the
// EventGoalEnded terminal report fire exactly once even though a terminated goal
// lingers in the store until /goal clear and the gate runs at every turn tail.
func (s *Store) TakeTerminalReport() (Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goal == nil || s.goal.Status == StatusActive || s.goal.reported {
		return Snapshot{}, false
	}
	s.goal.reported = true
	return s.snapLocked(), true
}

// RecordContinuation folds one finished goal turn's mutation signal without an
// intra-turn loop signal. See FoldContinuation for the full cadence rule.
func (s *Store) RecordContinuation(progressed bool, now time.Time) (Snapshot, bool) {
	return s.FoldContinuation(progressed, false, now)
}

// FoldContinuation folds one finished goal turn's mutation and loop signals
// into the goal counters and marks EvalDue when a semantic progress evaluation
// is owed before the next admitted continuation starts work: on every turn
// following an active stall intervention, immediately when intra-turn loop
// detection fired, after ProgressCheckNonMutatingTurns consecutive non-mutating
// turns, or every ProgressCheckPeriodicTurns turns during sustained mutating
// work. Mutation absence alone never blocks the goal.
func (s *Store) FoldContinuation(progressed, loopDetected bool, now time.Time) (Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goal == nil {
		return Snapshot{}, false
	}
	g := s.goal
	if g.Status != StatusActive {
		return s.snapLocked(), false
	}
	g.Iterations++
	g.TurnsSinceEval++
	g.UpdatedAt = now
	if progressed {
		g.NoProgressStreak = 0
	} else {
		g.NoProgressStreak++
	}
	if loopDetected {
		g.EvalLoopDetected = true
	}
	if g.StallIntervention != nil ||
		loopDetected ||
		g.NoProgressStreak >= ProgressCheckNonMutatingTurns ||
		g.TurnsSinceEval >= ProgressCheckPeriodicTurns {
		g.EvalDue = true
	}
	return s.snapLocked(), true
}

// DueEvaluation returns the active goal's EvalState when a semantic progress
// evaluation is due before the next admitted continuation starts work.
func (s *Store) DueEvaluation() (EvalState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goal == nil || s.goal.Status != StatusActive || !s.goal.EvalDue {
		return EvalState{}, false
	}
	g := s.goal
	return EvalState{
		Objective:         g.Objective,
		Generation:        s.generation,
		Iterations:        g.Iterations,
		NoProgressStreak:  g.NoProgressStreak,
		LoopDetected:      g.EvalLoopDetected,
		StallIntervention: cloneStallIntervention(g.StallIntervention),
		CreatedAt:         g.CreatedAt,
	}, true
}

// EvaluationSnapshot captures the active goal's identity and evaluation context
// for comparison on re-entry after an out-of-lock evaluation.
func (s *Store) EvaluationSnapshot() (EvalState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goal == nil || s.goal.Status != StatusActive {
		return EvalState{}, false
	}
	g := s.goal
	return EvalState{
		Objective:         g.Objective,
		Generation:        s.generation,
		Iterations:        g.Iterations,
		NoProgressStreak:  g.NoProgressStreak,
		StallIntervention: cloneStallIntervention(g.StallIntervention),
		CreatedAt:         g.CreatedAt,
	}, true
}

// ApplyProgressAssessment folds one semantic progress evaluation verdict into
// the active goal. Progressing clears any prior stall intervention and resets
// streaks; waiting yields OutcomeWait; a first stalled verdict records the
// intervention and yields OutcomeIntervene so the agent can change approach; a
// subsequent stalled verdict while an intervention is active blocks the goal
// with the concrete impediment as StopReason; uncertain/unrecognized verdicts
// fail open while preserving any active intervention.
func (s *Store) ApplyProgressAssessment(verdict ProgressVerdict, now time.Time) (Snapshot, ProgressOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goal == nil {
		return Snapshot{}, OutcomeBlocked
	}
	g := s.goal
	if g.Status != StatusActive {
		return s.snapLocked(), OutcomeBlocked
	}
	g.TurnsSinceEval = 0
	g.EvalDue = false
	g.EvalLoopDetected = false
	g.UpdatedAt = now
	switch verdict.Status {
	case ProgressProgressing:
		g.NoProgressStreak = 0
		g.StallIntervention = nil
		return s.snapLocked(), OutcomeContinue
	case ProgressWaiting:
		g.NoProgressStreak = 0
		return s.snapLocked(), OutcomeWait
	case ProgressStalled:
		g.NoProgressStreak = 0
		evidence := strings.TrimSpace(verdict.Evidence)
		key := strings.TrimSpace(verdict.ImpedimentKey)
		if g.StallIntervention == nil {
			g.StallIntervention = &StallIntervention{
				Evidence:      evidence,
				NextStep:      strings.TrimSpace(verdict.NextStep),
				ImpedimentKey: key,
				IterationAt:   g.Iterations,
				Count:         1,
			}
			return s.snapLocked(), OutcomeIntervene
		}
		prevKey := strings.TrimSpace(g.StallIntervention.ImpedimentKey)
		count := max(1, g.StallIntervention.Count)
		if prevKey != "" && key != "" && key != prevKey && count < MaxStallInterventions {
			g.StallIntervention = &StallIntervention{
				Evidence:      evidence,
				NextStep:      strings.TrimSpace(verdict.NextStep),
				ImpedimentKey: key,
				IterationAt:   g.Iterations,
				Count:         count + 1,
			}
			return s.snapLocked(), OutcomeIntervene
		}
		reason := evidence
		if reason == "" {
			reason = key
		}
		if reason == "" {
			reason = "persistent stall after intervention"
		}
		g.Status = StatusBlocked
		g.StopReason = reason
		return s.snapLocked(), OutcomeBlocked
	default:
		// Uncertain or unavailable evaluator fails open while keeping any
		// existing StallIntervention intact for a later check.
		g.NoProgressStreak = 0
		return s.snapLocked(), OutcomeContinue
	}
}

// ResetNoProgressStreak clears an active goal's accumulated NoProgressStreak
// when real mutating work completes outside a goal continuation turn (such as
// during an EntryNotification or EntryUserInput turn), without advancing
// Iterations or altering madeProgressOnce. Returns the updated snapshot and
// true only when an active goal had a nonzero streak to clear.
func (s *Store) ResetNoProgressStreak(now time.Time) (Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goal == nil || s.goal.Status != StatusActive || s.goal.NoProgressStreak == 0 {
		return Snapshot{}, false
	}
	s.goal.NoProgressStreak = 0
	s.goal.UpdatedAt = now
	return s.snapLocked(), true
}

// PersistState returns a full-fidelity copy of the current goal for persistence
// in meta.json. ok is false when no goal is set.
func (s *Store) PersistState() (PersistedState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goal == nil {
		return PersistedState{}, false
	}
	g := s.goal
	return PersistedState{
		Objective:         g.Objective,
		Status:            string(g.Status),
		StopReason:        g.StopReason,
		Iterations:        g.Iterations,
		NoProgressStreak:  g.NoProgressStreak,
		TurnsSinceEval:    g.TurnsSinceEval,
		EvalDue:           g.EvalDue,
		EvalLoopDetected:  g.EvalLoopDetected,
		StallIntervention: cloneStallIntervention(g.StallIntervention),
		CreatedAt:         g.CreatedAt,
		UpdatedAt:         g.UpdatedAt,
	}, true
}

// RestoreState installs a fully reconstructed goal from persisted primitives,
// replacing any current goal. "reported" always starts false on load.
func (s *Store) RestoreState(ps PersistedState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generation++
	intervention := cloneStallIntervention(ps.StallIntervention)
	if intervention != nil && intervention.Count < 1 {
		intervention.Count = 1
	}
	s.goal = &Goal{
		Objective:         ps.Objective,
		Status:            Status(ps.Status),
		Iterations:        ps.Iterations,
		NoProgressStreak:  ps.NoProgressStreak,
		TurnsSinceEval:    ps.TurnsSinceEval,
		EvalDue:           ps.EvalDue,
		EvalLoopDetected:  ps.EvalLoopDetected,
		StallIntervention: intervention,
		StopReason:        ps.StopReason,
		CreatedAt:         ps.CreatedAt,
		UpdatedAt:         ps.UpdatedAt,
	}
}

// snapLocked returns a Snapshot of s.goal. Caller must hold s.mu.
func (s *Store) snapLocked() Snapshot {
	g := s.goal
	return Snapshot{
		Objective:        g.Objective,
		Status:           g.Status,
		Iterations:       g.Iterations,
		NoProgressStreak: g.NoProgressStreak,
		StopReason:       g.StopReason,
	}
}
