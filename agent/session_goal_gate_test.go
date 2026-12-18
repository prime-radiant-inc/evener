package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/llm"
)

// newGateSession builds a session with a fake "openai" adapter and starts
// draining its events. The returned stop func closes the session and returns
// every emitted event (call sess.Close() is performed by stop()).
func newGateSession(t *testing.T) (*Session, func() []events.SessionEvent) {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	stop := drainEvents(sess)
	return sess, func() []events.SessionEvent {
		sess.Close()
		return stop()
	}
}

func countGoalEnded(evs []events.SessionEvent) int {
	n := 0
	for _, ev := range evs {
		if ev.Kind == events.EventGoalEnded {
			n++
		}
	}
	return n
}

func lastGoalEnded(t *testing.T, evs []events.SessionEvent) events.GoalEndedData {
	t.Helper()
	var found bool
	var data events.GoalEndedData
	for _, ev := range evs {
		if ev.Kind != events.EventGoalEnded {
			continue
		}
		d, ok := ev.Data.(events.GoalEndedData)
		if !ok {
			t.Fatalf("EventGoalEnded carried %T, want GoalEndedData", ev.Data)
		}
		data = d
		found = true
	}
	if !found {
		t.Fatal("no EventGoalEnded emitted")
	}
	return data
}

// TestArmGoalContinuation: with an active goal, armGoalContinuation(true) returns
// a non-empty continuation prompt and true. After the goal is marked complete,
// armGoalContinuation returns ("", false) and the gate emits one
// EventGoalEnded{Status:"complete"}.
func TestArmGoalContinuation(t *testing.T) {
	t.Parallel()
	sess, stop := newGateSession(t)

	store := sess.getOrCreateGoalStore()
	store.Set("ship the feature", time.Now())

	prompt, ok := sess.armGoalContinuation(true, true)
	if !ok {
		t.Fatal("armGoalContinuation(true) on an active goal should return ok=true")
	}
	if prompt == "" {
		t.Fatal("armGoalContinuation(true) should return a non-empty continuation prompt")
	}

	// Model declares the goal complete via update_goal -> terminal status.
	if !store.SetTerminal(goal.StatusComplete, "", time.Now()) {
		t.Fatal("SetTerminal(complete) should succeed on the active goal")
	}

	prompt, ok = sess.armGoalContinuation(false, true)
	if ok || prompt != "" {
		t.Fatalf("armGoalContinuation after complete = (%q, %v), want (\"\", false)", prompt, ok)
	}

	evs := stop()
	if got := countGoalEnded(evs); got != 1 {
		t.Fatalf("EventGoalEnded count = %d, want 1", got)
	}
	if d := lastGoalEnded(t, evs); d.Status != "complete" {
		t.Fatalf("EventGoalEnded.Status = %q, want %q", d.Status, "complete")
	}
}

// TestArmGoalContinuationNoProgressBlocks: after ProgressCheckNonMutatingTurns
// consecutive non-mutating continuations, a first stalled evaluation steers
// without blocking, and a persistent second stalled evaluation blocks the goal
// with its concrete impediment and emits exactly one EventGoalEnded.
func TestArmGoalContinuationNoProgressBlocks(t *testing.T) {
	t.Parallel()
	sess, stop := newGateSession(t)
	wireGoalClassifier(sess,
		goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "repeating identical failure", NextStep: "change approach", ImpedimentKey: "loop"},
		goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "persistent impediment after retry", ImpedimentKey: "loop"},
	)

	store := sess.getOrCreateGoalStore()
	store.Set("do the impossible", time.Now())

	if _, ok := sess.armGoalContinuation(true, true); !ok {
		t.Fatal("first progressed continuation should keep the goal active")
	}

	// ProgressCheckNonMutatingTurns non-mutating turns fold EvalDue; the next
	// continuation's start evaluates and triggers the first stall intervention
	// (goal stays active); after that recovery turn folds, the following
	// continuation's start re-evaluates and blocks.
	runGateTurn := func(progressed bool) bool {
		_, proceed, err := sess.evaluateDueGoalProgressAtContinuationStart(context.Background(), "continue", false)
		if err != nil {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart: %v", err)
		}
		if !proceed {
			return false
		}
		_, ok := sess.armGoalContinuation(progressed, true)
		return ok
	}
	for i := range goal.ProgressCheckNonMutatingTurns + 1 {
		if !runGateTurn(false) {
			t.Fatalf("non-mutating turn %d blocked before recovery opportunity", i+1)
		}
	}
	if runGateTurn(false) {
		t.Fatal("second stalled assessment after intervention should block (ok=false)")
	}

	snap, ok := store.Snapshot()
	if !ok {
		t.Fatal("goal snapshot missing")
	}
	if snap.Status != goal.StatusBlocked {
		t.Fatalf("status = %q, want blocked", snap.Status)
	}
	if snap.StopReason != "persistent impediment after retry" {
		t.Fatalf("StopReason = %q, want concrete impediment", snap.StopReason)
	}

	evs := stop()
	if got := countGoalEnded(evs); got != 1 {
		t.Fatalf("EventGoalEnded count = %d, want 1", got)
	}
	d := lastGoalEnded(t, evs)
	if d.Status != "blocked" || d.Reason != "persistent impediment after retry" {
		t.Fatalf("EventGoalEnded = {Status:%q Reason:%q}, want blocked with concrete impediment", d.Status, d.Reason)
	}
}

// TestArmGoalContinuationNoIterationCap: a goal that keeps making progress runs
// well past the old iteration limit (10) without any iteration-based stop.
func TestArmGoalContinuationNoIterationCap(t *testing.T) {
	t.Parallel()
	sess, stop := newGateSession(t)
	defer stop()

	store := sess.getOrCreateGoalStore()
	store.Set("never-ending work", time.Now())

	const continuations = 50 // far past the old DefaultMaxIterations of 10
	for i := range continuations {
		prompt, ok := sess.armGoalContinuation(true, true)
		if !ok {
			t.Fatalf("a progressing goal stopped at continuation %d; want no iteration cap", i+1)
		}
		if prompt == "" {
			t.Fatalf("continuation %d returned an empty prompt", i+1)
		}
	}

	snap, ok := store.Snapshot()
	if !ok {
		t.Fatal("goal snapshot missing")
	}
	if snap.Status != goal.StatusActive {
		t.Fatalf("status = %q, want active (a progressing goal must not auto-stop)", snap.Status)
	}
	if snap.Iterations != continuations {
		t.Fatalf("Iterations = %d, want %d (must keep incrementing for display)", snap.Iterations, continuations)
	}
}

// TestTerminateGoalOnErrorClassification: a plain error and a DeadlineExceeded
// transition an active goal to blocked and emit EventGoalEnded; a context that
// interruptDrainConfig classifies as a genuine user interrupt leaves the goal
// active and emits no EventGoalEnded.
func TestTerminateGoalOnErrorClassification(t *testing.T) {
	t.Parallel()
	// userInterruptCtx constructs a context exactly as production does for a
	// genuine user /interrupt: a marked, cancelled turn context. Paired with a
	// bare context.Canceled error, interruptDrainConfig reports ok=true.
	userInterruptCtx := func() context.Context {
		root := context.Background()
		turnCtx, cancel := context.WithCancel(root)
		marked := WithQueuedInputDrainOnInterrupt(turnCtx, root)
		cancel()
		return marked
	}

	tests := []struct {
		name        string
		ctx         context.Context
		err         error
		wantBlocked bool
	}{
		{"plain error", context.Background(), errors.New("boom"), true},
		{"deadline exceeded", context.Background(), context.DeadlineExceeded, true},
		{"user interrupt stays active", userInterruptCtx(), context.Canceled, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess, stop := newGateSession(t)

			store := sess.getOrCreateGoalStore()
			store.Set("some objective", time.Now())

			sess.terminateGoalOnError(tc.ctx, tc.err)

			snap, ok := store.Snapshot()
			if !ok {
				t.Fatal("goal snapshot missing")
			}
			evs := stop()

			if tc.wantBlocked {
				if snap.Status != goal.StatusBlocked {
					t.Fatalf("status = %q, want blocked", snap.Status)
				}
				if snap.StopReason != tc.err.Error() {
					t.Fatalf("StopReason = %q, want %q", snap.StopReason, tc.err.Error())
				}
				if got := countGoalEnded(evs); got != 1 {
					t.Fatalf("EventGoalEnded count = %d, want 1", got)
				}
				if d := lastGoalEnded(t, evs); d.Status != "blocked" {
					t.Fatalf("EventGoalEnded.Status = %q, want blocked", d.Status)
				}
			} else {
				if snap.Status != goal.StatusActive {
					t.Fatalf("status = %q, want active (user interrupt must not block)", snap.Status)
				}
				if got := countGoalEnded(evs); got != 0 {
					t.Fatalf("EventGoalEnded count = %d, want 0 (no report on user interrupt)", got)
				}
			}
		})
	}
}

// TestTerminateGoalOnErrorDoesNotAnnounceATurn pins the difference between
// asking whether an interrupt is a user interrupt and acting on the answer.
//
// The host's next-turn factory is how a drained queue head announces itself:
// cmd/evener serve publishes processing state and registers the new turn's cancel
// from inside it. terminateGoalOnError only wants the classification, and no
// turn is starting when a goal decides whether to stay active — invoking the
// factory here tells the daemon a turn began that will never run, and nothing
// downstream corrects it, because the interrupted SessionEnd has already fired.
func TestTerminateGoalOnErrorDoesNotAnnounceATurn(t *testing.T) {
	t.Parallel()
	sess, stop := newGateSession(t)
	defer stop()

	root := context.Background()
	turnCtx, cancel := context.WithCancel(root)
	var factoryCalls int
	marked := WithQueuedInputDrainOnInterruptHandler(turnCtx, root, func(parent context.Context) (context.Context, context.CancelFunc) {
		factoryCalls++
		next, cancelNext := context.WithCancel(parent)
		return next, cancelNext
	})
	cancel()

	store := sess.getOrCreateGoalStore()
	store.Set("some objective", time.Now())

	sess.terminateGoalOnError(marked, context.Canceled)

	if factoryCalls != 0 {
		t.Fatalf("the goal decision built %d next-turn context(s); it must build none. Constructing one announces a turn to the host that will never run", factoryCalls)
	}
	snap, ok := store.Snapshot()
	if !ok || snap.Status != goal.StatusActive {
		t.Fatalf("goal snapshot = %+v ok=%v, want still active: the classification itself must be unchanged", snap, ok)
	}
}

// TestRoundCapSelection verifies the per-goal-turn round-cap selection (C13):
// continuation turns clamp an unbounded or >GoalTurnMaxRounds config down to
// GoalTurnMaxRounds; a config already <= the cap is left untouched; user-input
// turns are never clamped.
func TestRoundCapSelection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cfg  int
		kind EntryKind
		want int
	}{
		{"unbounded continuation clamps", -1, EntryContinuation, goal.GoalTurnMaxRounds},
		{"over-cap continuation clamps", 200, EntryContinuation, goal.GoalTurnMaxRounds},
		{"under-cap continuation untouched", 10, EntryContinuation, 10},
		{"user input never clamped", goal.GoalTurnMaxRounds, EntryUserInput, goal.GoalTurnMaxRounds},
		{"unbounded user input stays unbounded", -1, EntryUserInput, -1},
		{"over-cap user input stays", 200, EntryUserInput, 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := goalRoundCap(tc.cfg, tc.kind); got != tc.want {
				t.Fatalf("goalRoundCap(%d, %v) = %d, want %d", tc.cfg, tc.kind, got, tc.want)
			}
		})
	}
}
