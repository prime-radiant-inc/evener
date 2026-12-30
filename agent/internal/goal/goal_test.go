package goal

import (
	"reflect"
	"testing"
	"time"
)

// clock returns a fixed time for deterministic tests.
func clock() time.Time { return time.Unix(0, 0).UTC() }

func TestStoreSetGetClear(t *testing.T) {
	s := NewStore()
	if _, ok := s.Snapshot(); ok {
		t.Fatal("empty store should report no goal")
	}
	s.Set("make tests pass", clock())
	snap, ok := s.Snapshot()
	if !ok || snap.Status != StatusActive || snap.Objective != "make tests pass" {
		t.Fatalf("after Set: %+v ok=%v", snap, ok)
	}
	first, ok := s.EvaluationSnapshot()
	if !ok || first.Generation == 0 {
		t.Fatalf("after Set: EvaluationSnapshot = (%+v, %v), want a nonzero live generation", first, ok)
	}
	s.Set("make tests pass again", clock())
	second, _ := s.EvaluationSnapshot()
	if second.Generation == 0 || second.Generation == first.Generation {
		t.Fatalf("generations across sets = %d then %d, want distinct and nonzero", first.Generation, second.Generation)
	}
	s.RestoreState(PersistedState{Objective: "restored objective", Status: string(StatusActive), CreatedAt: clock(), UpdatedAt: clock()})
	restored, _ := s.EvaluationSnapshot()
	if restored.Generation == 0 || restored.Generation == second.Generation {
		t.Fatalf("generations across restore = %d after %d, want distinct and nonzero", restored.Generation, second.Generation)
	}
	s.Clear()
	if _, ok := s.Snapshot(); ok {
		t.Fatal("after Clear should report no goal")
	}
	if _, ok := s.EvaluationSnapshot(); ok {
		t.Fatal("after Clear should report no active evaluation snapshot")
	}
}

// TestRecordContinuationTracksCountersWithoutAutoBlocking verifies that
// RecordContinuation advances Iterations, TurnsSinceEval, and NoProgressStreak
// without hard-blocking solely on mutation counts — progress judgment belongs
// to the R06 progress assessment path.
func TestRecordContinuationTracksCountersWithoutAutoBlocking(t *testing.T) {
	t.Parallel()
	s := NewStore()
	s.Set("investigate architecture", clock())
	for i := range 10 {
		snap, active := s.RecordContinuation(false, clock().Add(time.Duration(i+1)*time.Minute))
		if !active || snap.Status != StatusActive {
			t.Fatalf("read-only turn %d must stay active without evaluator block, got %+v active=%v", i+1, snap, active)
		}
		if snap.Iterations != i+1 || snap.NoProgressStreak != i+1 {
			t.Fatalf("turn %d snapshot = %+v, want Iterations=%d NoProgressStreak=%d", i+1, snap, i+1, i+1)
		}
	}
	snap, active := s.RecordContinuation(true, clock().Add(11*time.Minute))
	if !active || snap.Status != StatusActive || snap.NoProgressStreak != 0 || snap.Iterations != 11 {
		t.Fatalf("after mutating turn: %+v active=%v", snap, active)
	}
}

// TestWillEvaluateAfterContinuationCadence pins the four R06 evaluation
// triggers through the single production cadence predicate: 3 consecutive
// non-mutating turns, periodic 8-turn check during sustained mutating work,
// intra-turn loop detection, and any active stall intervention.
func TestWillEvaluateAfterContinuationCadence(t *testing.T) {
	t.Parallel()
	t0 := clock()

	// 1. Non-mutating suspicion trigger at ProgressCheckNonMutatingTurns (3).
	s := NewStore()
	s.Set("research", t0)
	for i := 1; i < ProgressCheckNonMutatingTurns; i++ {
		s.FoldContinuation(false, false, t0.Add(time.Duration(i)*time.Minute))
		if _, due := s.DueEvaluation(); due {
			t.Fatalf("evaluated too early after non-mutating turn %d", i)
		}
	}
	s.FoldContinuation(false, false, t0.Add(ProgressCheckNonMutatingTurns*time.Minute))
	eval, due := s.DueEvaluation()
	if !due || eval.Iterations != ProgressCheckNonMutatingTurns || eval.NoProgressStreak != ProgressCheckNonMutatingTurns {
		t.Fatalf("at turn %d: DueEvaluation = (%+v, %v), want due with Iterations/NoProgressStreak=%d",
			ProgressCheckNonMutatingTurns, eval, due, ProgressCheckNonMutatingTurns)
	}

	// 2. Intra-turn loop detection triggers immediately even on a mutating turn.
	sLoop := NewStore()
	sLoop.Set("fix build", t0)
	sLoop.FoldContinuation(true, false, t0.Add(time.Minute))
	if _, due := sLoop.DueEvaluation(); due {
		t.Fatal("single mutating turn without loop must not trigger evaluation")
	}
	sLoop.FoldContinuation(true, true, t0.Add(2*time.Minute))
	if evalLoop, due := sLoop.DueEvaluation(); !due || !evalLoop.LoopDetected {
		t.Fatalf("intra-turn loop detection must trigger evaluation immediately, got (%+v, %v)", evalLoop, due)
	}

	// 3. Periodic check during sustained mutating work at ProgressCheckPeriodicTurns (8).
	sPeriodic := NewStore()
	sPeriodic.Set("refactor", t0)
	for i := 1; i < ProgressCheckPeriodicTurns; i++ {
		sPeriodic.FoldContinuation(true, false, t0.Add(time.Duration(i)*time.Minute))
		if _, due := sPeriodic.DueEvaluation(); due {
			t.Fatalf("periodic check fired early after mutating turn %d", i)
		}
	}
	sPeriodic.FoldContinuation(true, false, t0.Add(ProgressCheckPeriodicTurns*time.Minute))
	if _, due := sPeriodic.DueEvaluation(); !due {
		t.Fatalf("expected periodic evaluation at %d mutating turns", ProgressCheckPeriodicTurns)
	}

	// 4. Active stall intervention triggers on the very next continuation turn.
	sInt := NewStore()
	sInt.Set("ship", t0)
	sInt.FoldContinuation(false, false, t0.Add(time.Minute))
	_, outcome := sInt.ApplyProgressAssessment(ProgressVerdict{
		Status:   ProgressStalled,
		Evidence: "repeating the same failing command",
		NextStep: "inspect the compiler error",
	}, t0.Add(2*time.Minute))
	if outcome != OutcomeIntervene {
		t.Fatalf("first stall outcome = %v, want OutcomeIntervene", outcome)
	}
	if _, due := sInt.DueEvaluation(); due {
		t.Fatal("applying assessment must clear EvalDue until the recovery turn folds")
	}
	sInt.FoldContinuation(true, false, t0.Add(3*time.Minute))
	if _, due := sInt.DueEvaluation(); !due {
		t.Fatal("active stall intervention must trigger evaluation after the next continuation turn")
	}
}

// TestApplyProgressAssessmentTwoStepAndFailOpen pins the R06 evaluator state
// transitions: progressing resets streaks and clears intervention, waiting
// returns OutcomeWait, first stalled records intervention without blocking,
// second stalled blocks with concrete evidence, and uncertain fails open while
// preserving any active intervention.
func TestApplyProgressAssessmentTwoStepAndFailOpen(t *testing.T) {
	t.Parallel()
	t0 := clock()
	s := NewStore()
	s.Set("investigate and fix", t0)

	// Read-only research judged progressing resets non-mutating streak and stays active.
	for i := range ProgressCheckNonMutatingTurns {
		s.RecordContinuation(false, t0.Add(time.Duration(i+1)*time.Minute))
	}
	snap, outcome := s.ApplyProgressAssessment(ProgressVerdict{
		Status:   ProgressProgressing,
		Evidence: "read three distinct packages narrowing down the bug",
	}, t0.Add(4*time.Minute))
	if outcome != OutcomeContinue || snap.Status != StatusActive || snap.NoProgressStreak != 0 {
		t.Fatalf("progressing verdict = (%+v, %v), want active/continue/streak=0", snap, outcome)
	}

	// Waiting returns OutcomeWait and resets streak.
	s.RecordContinuation(false, t0.Add(5*time.Minute))
	snap, outcome = s.ApplyProgressAssessment(ProgressVerdict{
		Status:   ProgressWaiting,
		Evidence: "background job still running",
	}, t0.Add(6*time.Minute))
	if outcome != OutcomeWait || snap.Status != StatusActive || snap.NoProgressStreak != 0 {
		t.Fatalf("waiting verdict = (%+v, %v), want active/wait/streak=0", snap, outcome)
	}

	// First stalled verdict gives a recovery opportunity instead of blocking.
	s.RecordContinuation(false, t0.Add(7*time.Minute))
	snap, outcome = s.ApplyProgressAssessment(ProgressVerdict{
		Status:        ProgressStalled,
		Evidence:      "ran the identical failing test command three times",
		NextStep:      "read the fixture setup before re-running",
		ImpedimentKey: "repeated_test_failure",
	}, t0.Add(8*time.Minute))
	if outcome != OutcomeIntervene || snap.Status != StatusActive {
		t.Fatalf("first stall = (%+v, %v), want active/OutcomeIntervene", snap, outcome)
	}
	eval, ok := s.EvaluationSnapshot()
	if !ok || eval.StallIntervention == nil || eval.StallIntervention.ImpedimentKey != "repeated_test_failure" {
		t.Fatalf("EvaluationSnapshot after first stall = (%+v, %v), want recorded intervention", eval, ok)
	}

	// Uncertain fails open and preserves the active intervention.
	s.RecordContinuation(false, t0.Add(9*time.Minute))
	snap, outcome = s.ApplyProgressAssessment(ProgressVerdict{Status: ProgressUncertain}, t0.Add(10*time.Minute))
	if outcome != OutcomeContinue || snap.Status != StatusActive {
		t.Fatalf("uncertain verdict = (%+v, %v), want active/OutcomeContinue", snap, outcome)
	}
	eval, _ = s.EvaluationSnapshot()
	if eval.StallIntervention == nil {
		t.Fatal("uncertain verdict must preserve active StallIntervention")
	}

	// Progressing after intervention clears StallIntervention.
	s.RecordContinuation(false, t0.Add(11*time.Minute))
	snap, outcome = s.ApplyProgressAssessment(ProgressVerdict{
		Status:   ProgressProgressing,
		Evidence: "changed approach and isolated root cause",
	}, t0.Add(12*time.Minute))
	if outcome != OutcomeContinue || snap.Status != StatusActive {
		t.Fatalf("recovery progressing = (%+v, %v), want active/OutcomeContinue", snap, outcome)
	}
	eval, _ = s.EvaluationSnapshot()
	if eval.StallIntervention != nil {
		t.Fatalf("progressing verdict must clear StallIntervention, got %+v", eval.StallIntervention)
	}

	// First stall then persistent second stall blocks with the concrete impediment.
	s.RecordContinuation(false, t0.Add(13*time.Minute))
	if _, outcome = s.ApplyProgressAssessment(ProgressVerdict{
		Status:        ProgressStalled,
		Evidence:      "missing AWS credentials for staging deploy",
		NextStep:      "check local credential env or ask partner",
		ImpedimentKey: "missing_credentials",
	}, t0.Add(14*time.Minute)); outcome != OutcomeIntervene {
		t.Fatalf("re-stall first outcome = %v, want OutcomeIntervene", outcome)
	}
	s.RecordContinuation(false, t0.Add(15*time.Minute))
	snap, outcome = s.ApplyProgressAssessment(ProgressVerdict{
		Status:        ProgressStalled,
		Evidence:      "staging deploy still fails due to missing AWS credentials after checking env",
		ImpedimentKey: "missing_credentials",
	}, t0.Add(16*time.Minute))
	if outcome != OutcomeBlocked || snap.Status != StatusBlocked {
		t.Fatalf("persistent second stall = (%+v, %v), want blocked/OutcomeBlocked", snap, outcome)
	}
	if snap.StopReason != "staging deploy still fails due to missing AWS credentials after checking env" {
		t.Fatalf("StopReason = %q, want concrete impediment evidence", snap.StopReason)
	}

	// Distinct non-empty impediment_key after first intervention gets one fresh
	// recovery opportunity, bounded at MaxStallInterventions so key paraphrasing
	// cannot loop forever.
	s2 := NewStore()
	s2.Set("build and verify", t0)
	s2.RecordContinuation(false, t0.Add(time.Minute))
	if snap, outcome := s2.ApplyProgressAssessment(ProgressVerdict{
		Status:        ProgressStalled,
		Evidence:      "build config missing flag",
		NextStep:      "add build flag",
		ImpedimentKey: "build_config",
	}, t0.Add(2*time.Minute)); outcome != OutcomeIntervene || snap.Status != StatusActive {
		t.Fatalf("distinct-key first stall = (%+v, %v), want active/OutcomeIntervene", snap, outcome)
	}
	s2.RecordContinuation(false, t0.Add(3*time.Minute))
	if snap, outcome := s2.ApplyProgressAssessment(ProgressVerdict{
		Status:        ProgressStalled,
		Evidence:      "integration tests need staging token",
		NextStep:      "check env for token",
		ImpedimentKey: "test_credentials",
	}, t0.Add(4*time.Minute)); outcome != OutcomeIntervene || snap.Status != StatusActive {
		t.Fatalf("distinct-key second stall = (%+v, %v), want fresh active/OutcomeIntervene", snap, outcome)
	}
	eval2, ok := s2.EvaluationSnapshot()
	if !ok || eval2.StallIntervention == nil || eval2.StallIntervention.ImpedimentKey != "test_credentials" {
		t.Fatalf("EvaluationSnapshot after distinct-key intervention = %+v, want test_credentials", eval2.StallIntervention)
	}
	// Third consecutive stall (even with yet another key) must block at the cap.
	s2.RecordContinuation(false, t0.Add(5*time.Minute))
	if snap, outcome := s2.ApplyProgressAssessment(ProgressVerdict{
		Status:        ProgressStalled,
		Evidence:      "still blocked after second intervention",
		ImpedimentKey: "third_paraphrased_key",
	}, t0.Add(6*time.Minute)); outcome != OutcomeBlocked || snap.Status != StatusBlocked {
		t.Fatalf("third consecutive stall at cap = (%+v, %v), want blocked/OutcomeBlocked", snap, outcome)
	}
}

func TestSetTerminal(t *testing.T) {
	s := NewStore()
	s.Set("obj", clock())
	if !s.SetTerminal(StatusComplete, "", clock()) {
		t.Fatal("SetTerminal on active should succeed")
	}
	snap, _ := s.Snapshot()
	if snap.Status != StatusComplete {
		t.Fatalf("want complete, got %v", snap.Status)
	}
	// Second call on a non-active goal is a no-op returning false.
	if s.SetTerminal(StatusBlocked, "x", clock()) {
		t.Fatal("SetTerminal on non-active should be no-op")
	}
	// G3: verify status and stop reason are unchanged after the no-op call.
	snap, _ = s.Snapshot()
	if snap.Status != StatusComplete {
		t.Fatalf("after no-op SetTerminal: want status=complete, got %v", snap.Status)
	}
	if snap.StopReason != "" {
		t.Fatalf("after no-op SetTerminal: want StopReason empty, got %q", snap.StopReason)
	}
}

func TestTransitionTerminal(t *testing.T) {
	t.Parallel()
	// 1. No goal configured.
	s := NewStore()
	snap, res := s.TransitionTerminal(StatusComplete, "", clock())
	if res != SetTerminalNoGoal {
		t.Fatalf("on empty store: want SetTerminalNoGoal, got %v", res)
	}
	if snap != (Snapshot{}) {
		t.Fatalf("on empty store: want empty snapshot, got %+v", snap)
	}

	// 2. Transition active to complete.
	s.Set("obj", clock())
	snap, res = s.TransitionTerminal(StatusComplete, "", clock())
	if res != SetTerminalSuccess {
		t.Fatalf("on active goal: want SetTerminalSuccess, got %v", res)
	}
	if snap.Status != StatusComplete || snap.Objective != "obj" {
		t.Fatalf("want complete status on obj, got %+v", snap)
	}

	// 3. Goal already terminal (complete) - call again.
	snap, res = s.TransitionTerminal(StatusBlocked, "stuck", clock())
	if res != SetTerminalAlreadyTerminal {
		t.Fatalf("on already complete goal: want SetTerminalAlreadyTerminal, got %v", res)
	}
	if snap.Status != StatusComplete {
		t.Fatalf("want complete status unchanged, got %v", snap.Status)
	}
	if snap.StopReason != "" {
		t.Fatalf("want stop reason unchanged (empty), got %q", snap.StopReason)
	}

	// 4. Transition active to blocked, then call again.
	s2 := NewStore()
	s2.Set("obj2", clock())
	snap, res = s2.TransitionTerminal(StatusBlocked, "reason", clock())
	if res != SetTerminalSuccess {
		t.Fatalf("on active goal: want SetTerminalSuccess, got %v", res)
	}
	if snap.Status != StatusBlocked || snap.StopReason != "reason" {
		t.Fatalf("want blocked with reason, got %+v", snap)
	}
	snap, res = s2.TransitionTerminal(StatusComplete, "", clock())
	if res != SetTerminalAlreadyTerminal {
		t.Fatalf("on already blocked goal: want SetTerminalAlreadyTerminal, got %v", res)
	}
	if snap.Status != StatusBlocked || snap.StopReason != "reason" {
		t.Fatalf("want blocked with reason unchanged, got %+v", snap)
	}

	// 5. Invalid status.
	s3 := NewStore()
	s3.Set("obj3", clock())
	_, res = s3.TransitionTerminal("invalid", "", clock())
	if res != SetTerminalInvalidStatus {
		t.Fatalf("on invalid status: want SetTerminalInvalidStatus, got %v", res)
	}
	_, res = s3.TransitionTerminal(StatusActive, "", clock())
	if res != SetTerminalInvalidStatus {
		t.Fatalf("on active status (non-terminal): want SetTerminalInvalidStatus, got %v", res)
	}
}

// TestPersistSnapshotRestoreRoundTrip verifies that PersistSnapshot captures all
// fields including TurnsSinceEval and StallIntervention and Restore
// reconstitutes them faithfully.
func TestPersistSnapshotRestoreRoundTrip(t *testing.T) {
	t.Parallel()
	t0 := clock()
	s := NewStore()
	s.Set("obj", t0)
	s.RecordContinuation(true, t0.Add(time.Minute))
	s.RecordContinuation(false, t0.Add(2*time.Minute))
	s.ApplyProgressAssessment(ProgressVerdict{
		Status:        ProgressStalled,
		Evidence:      "same error twice",
		NextStep:      "inspect config",
		ImpedimentKey: "config_error",
	}, t0.Add(3*time.Minute))
	s.RecordContinuation(false, t0.Add(4*time.Minute))

	ps, ok := s.PersistState()
	if !ok {
		t.Fatal("PersistState: expected ok=true")
	}
	if ps.Objective != "obj" || ps.Status != string(StatusActive) || ps.Iterations != 3 || ps.NoProgressStreak != 1 || ps.TurnsSinceEval != 1 {
		t.Fatalf("PersistState unexpected values: %+v", ps)
	}
	if ps.StallIntervention == nil || ps.StallIntervention.ImpedimentKey != "config_error" || ps.StallIntervention.IterationAt != 2 {
		t.Fatalf("PersistState StallIntervention = %+v, want recorded intervention", ps.StallIntervention)
	}

	s2 := NewStore()
	s2.RestoreState(ps)

	// After restoring an active StallIntervention + folded recovery turn, EvalDue
	// is preserved and a second stalled verdict blocks directly.
	if _, due := s2.DueEvaluation(); !due {
		t.Fatal("restored goal with EvalDue must trigger evaluation")
	}
	snap, outcome := s2.ApplyProgressAssessment(ProgressVerdict{
		Status:        ProgressStalled,
		Evidence:      "config error persists after retry",
		ImpedimentKey: "config_error",
	}, t0.Add(5*time.Minute))
	if outcome != OutcomeBlocked || snap.Status != StatusBlocked || snap.StopReason != "config error persists after retry" {
		t.Fatalf("restored second stall = (%+v, %v), want blocked with concrete impediment", snap, outcome)
	}
}

func TestResetNoProgressStreak(t *testing.T) {
	t.Parallel()
	t0 := clock()
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)

	// Empty store is a no-op.
	empty := NewStore()
	if snap, changed := empty.ResetNoProgressStreak(t1); changed || snap != (Snapshot{}) {
		t.Fatalf("empty ResetNoProgressStreak = (%+v, %v), want zero/false", snap, changed)
	}

	// Active goal with zero streak is a no-op and keeps UpdatedAt unchanged.
	s := NewStore()
	s.Set("obj", t0)
	if _, changed := s.ResetNoProgressStreak(t1); changed {
		t.Fatal("ResetNoProgressStreak on zero streak must return changed=false")
	}
	ps, _ := s.PersistState()
	if !ps.UpdatedAt.Equal(t0) {
		t.Fatalf("UpdatedAt after no-op reset = %v, want %v", ps.UpdatedAt, t0)
	}

	// Active never-progressed goal with nonzero streak clears streak while
	// preserving Iterations and madeProgressOnce.
	s.RecordContinuation(false, t0)
	s.RecordContinuation(false, t0)
	snap, changed := s.ResetNoProgressStreak(t1)
	if !changed {
		t.Fatal("ResetNoProgressStreak on nonzero streak must return changed=true")
	}
	if snap.NoProgressStreak != 0 || snap.Iterations != 2 || snap.Status != StatusActive {
		t.Fatalf("after reset: %+v, want active Iterations=2 NoProgressStreak=0", snap)
	}
	ps, _ = s.PersistState()
	if ps.Iterations != 2 || ps.NoProgressStreak != 0 || !ps.UpdatedAt.Equal(t1) {
		t.Fatalf("persisted after reset = %+v, want iters=2 streak=0 updated=%v", ps, t1)
	}

	// Active goal with prior progress preserves Iterations when streak clears.
	s.RecordContinuation(true, t1)
	s.RecordContinuation(false, t1)
	s.RecordContinuation(false, t1)
	snap, changed = s.ResetNoProgressStreak(t2)
	if !changed || snap.NoProgressStreak != 0 || snap.Iterations != 5 {
		t.Fatalf("after second reset: (%+v, %v), want changed=true Iterations=5 NoProgressStreak=0", snap, changed)
	}

	// Terminal goal is a no-op even if it ended with a nonzero streak.
	s.RecordContinuation(false, t2)
	s.SetTerminal(StatusBlocked, "impediment", t2)
	if _, changed := s.ResetNoProgressStreak(t2.Add(time.Minute)); changed {
		t.Fatal("ResetNoProgressStreak on blocked goal must return changed=false")
	}
}

func TestSetTerminalWithoutGoalReturnsFalse(t *testing.T) {
	t.Parallel()
	if NewStore().SetTerminal(StatusComplete, "done", clock()) {
		t.Fatal("SetTerminal succeeded without a goal")
	}
}

func TestPersistStateReportsNoGoalWhenAbsent(t *testing.T) {
	t.Parallel()
	s := NewStore()
	if ps, ok := s.PersistState(); ok || ps != (PersistedState{}) {
		t.Fatalf("new store PersistState = (%+v, %v), want zero and false", ps, ok)
	}
	s.Set("obj", clock())
	s.Clear()
	if ps, ok := s.PersistState(); ok || ps != (PersistedState{}) {
		t.Fatalf("cleared store PersistState = (%+v, %v), want zero and false", ps, ok)
	}
}

// TestRestoreStateReproducesPersistedGoal verifies that every persisted field
// survives a restore, for both an active goal carrying a stall intervention and
// a terminal goal.
func TestRestoreStateReproducesPersistedGoal(t *testing.T) {
	t.Parallel()
	t0 := clock()

	active := NewStore()
	active.Set("finish <task>", t0)
	active.RecordContinuation(true, t0.Add(time.Second))
	active.RecordContinuation(false, t0.Add(2*time.Second))
	active.ApplyProgressAssessment(ProgressVerdict{Status: ProgressStalled, Evidence: "same error", NextStep: "inspect", ImpedimentKey: "key"}, t0.Add(3*time.Second))
	active.FoldContinuation(false, true, t0.Add(4*time.Second))

	if persisted, _ := active.PersistState(); !persisted.EvalLoopDetected {
		t.Fatalf("active goal PersistState = %+v, want EvalLoopDetected", persisted)
	}

	blocked := NewStore()
	blocked.Set("investigate", t0)
	blocked.SetTerminal(StatusBlocked, "stalled", t0.Add(time.Second))

	for name, store := range map[string]*Store{"active": active, "blocked": blocked} {
		persisted, ok := store.PersistState()
		if !ok || !persisted.CreatedAt.Equal(t0) {
			t.Fatalf("%s: PersistState = (%+v, %v), want a goal created at %v", name, persisted, ok, t0)
		}
		restored := NewStore()
		restored.RestoreState(persisted)
		got, ok := restored.PersistState()
		if !ok || !reflect.DeepEqual(got, persisted) {
			t.Fatalf("%s: restored PersistState = (%+v, %v), want %+v", name, got, ok, persisted)
		}
		want, _ := store.Snapshot()
		if snap, ok := restored.Snapshot(); !ok || snap != want {
			t.Fatalf("%s: restored Snapshot = (%+v, %v), want %+v", name, snap, ok, want)
		}
	}
}

// TestTerminalGoalIgnoresFurtherContinuationsAndReportsStallBlockOnce verifies
// that a goal blocked by a repeated stall stays blocked, reports its concrete
// impediment exactly once, and records no further continuation turns.
func TestTerminalGoalIgnoresFurtherContinuationsAndReportsStallBlockOnce(t *testing.T) {
	t.Parallel()
	t0 := clock()
	s := NewStore()
	s.Set("ship", t0)
	s.RecordContinuation(false, t0.Add(time.Second))
	s.ApplyProgressAssessment(ProgressVerdict{Status: ProgressStalled, Evidence: "first stall", NextStep: "pivot"}, t0.Add(2*time.Second))
	s.ApplyProgressAssessment(ProgressVerdict{Status: ProgressStalled, Evidence: "persistent impediment"}, t0.Add(3*time.Second))
	before, _ := s.PersistState()

	if snap, active := s.RecordContinuation(true, t0.Add(4*time.Second)); active || snap.Status != StatusBlocked {
		t.Fatalf("continuation on blocked goal = (%+v, %v), want blocked and inactive", snap, active)
	}
	if after, _ := s.PersistState(); !reflect.DeepEqual(after, before) {
		t.Fatalf("continuation on blocked goal changed state: %+v, want %+v", after, before)
	}
	if snap, outcome := s.ApplyProgressAssessment(ProgressVerdict{Status: ProgressProgressing}, t0.Add(4*time.Second)); outcome != OutcomeBlocked || snap.Status != StatusBlocked {
		t.Fatalf("assessment on blocked goal = (%+v, %v), want blocked", snap, outcome)
	}
	if after, _ := s.PersistState(); !reflect.DeepEqual(after, before) {
		t.Fatalf("assessment on blocked goal changed state: %+v, want %+v", after, before)
	}
	if s.SetTerminal(StatusComplete, "late", t0.Add(5*time.Second)) {
		t.Fatal("SetTerminal replaced an auto-blocked goal")
	}
	report, reported := s.TakeTerminalReport()
	if !reported || report.Status != StatusBlocked || report.StopReason != "persistent impediment" {
		t.Fatalf("terminal report = (%+v, %v), want blocked with the concrete impediment", report, reported)
	}
	if _, reported := s.TakeTerminalReport(); reported {
		t.Fatal("terminal report emitted twice")
	}
}

func TestTakeTerminalReportOnlyOnceForTerminalGoal(t *testing.T) {
	s := NewStore()

	if snap, ok := s.TakeTerminalReport(); ok || snap != (Snapshot{}) {
		t.Fatalf("empty store TakeTerminalReport() = (%+v, %v), want zero snapshot and false", snap, ok)
	}

	now := time.Unix(123, 0).UTC()
	s.Set("test goal", now)
	if snap, ok := s.TakeTerminalReport(); ok || snap != (Snapshot{}) {
		t.Fatalf("active goal TakeTerminalReport() = (%+v, %v), want zero snapshot and false", snap, ok)
	}

	if !s.SetTerminal(StatusComplete, "done", now.Add(time.Minute)) {
		t.Fatal("SetTerminal() = false, want true")
	}
	want := Snapshot{Objective: "test goal", Status: StatusComplete, StopReason: "done"}
	snap, ok := s.TakeTerminalReport()
	if !ok || snap != want {
		t.Fatalf("first terminal TakeTerminalReport() = (%+v, %v), want (%+v, true)", snap, ok, want)
	}

	if snap, ok := s.TakeTerminalReport(); ok || snap != (Snapshot{}) {
		t.Fatalf("second terminal TakeTerminalReport() = (%+v, %v), want zero snapshot and false", snap, ok)
	}
}

func TestRecordContinuationWithoutGoalIsInactive(t *testing.T) {
	snap, active := NewStore().RecordContinuation(true, time.Unix(123, 0).UTC())
	if active || snap != (Snapshot{}) {
		t.Fatalf("RecordContinuation() without goal = (%+v, %v), want zero snapshot and false", snap, active)
	}
}
