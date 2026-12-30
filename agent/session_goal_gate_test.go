package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// newGateSession builds a session with a fake "openai" adapter and starts
// draining its events. The returned stop func closes the session and returns
// every emitted event (call sess.Close() is performed by stop()).
func newGateSession(t *testing.T) (*Session, func() []events.SessionEvent) {
	t.Helper()
	sess := newGoalMethodSession(t)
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

// TestGoalTerminalReportEmittedOnce pins the fix for the re-emit defect: a
// terminated goal lingers in the store (only /goal clear removes it) and the gate
// runs at every turn tail, so the gate must emit EventGoalEnded exactly once, not
// on every subsequent turn. Simulates update_goal("complete") followed by three
// further turn tails.
func TestGoalTerminalReportEmittedOnce(t *testing.T) {
	t.Parallel()
	sess, stop := newGateSession(t)
	store := sess.getOrCreateGoalStore()
	store.Set("obj", time.Now())
	store.SetTerminal(goal.StatusComplete, "", time.Now()) // as update_goal("complete") would

	for i := range 3 {
		if _, ok := sess.armGoalContinuation(false, true); ok {
			t.Fatalf("turn %d: a terminal goal must not continue", i)
		}
	}
	evs := stop()
	if n := countGoalEnded(evs); n != 1 {
		t.Fatalf("EventGoalEnded emitted %d times across 3 post-completion turns, want exactly 1", n)
	}
}

// TestSettleGoalOnIdleKicksWindowGoal pins the fix for the idle-kick stall: a goal
// set in the turn-tail window (goalInTurn still true, after the gate's store read)
// must be kicked at the idle transition rather than stranded active-but-idle until
// the next user message (spec §7).
func TestSettleGoalOnIdleKicksWindowGoal(t *testing.T) {
	t.Parallel()
	sess, stop := newGateSession(t)
	defer stop()

	var kicked []string
	sess.SetKickFunc(func(prompt string) { kicked = append(kicked, prompt) })

	// Window: a turn is "in progress" and a goal was just set under it.
	sess.mu.Lock()
	sess.goalInTurn = true
	sess.mu.Unlock()
	sess.getOrCreateGoalStore().Set("window goal", time.Now())

	sess.settleGoalOnIdle()

	sess.mu.Lock()
	inTurn := sess.goalInTurn
	sess.mu.Unlock()
	if inTurn {
		t.Fatal("settleGoalOnIdle must clear goalInTurn")
	}
	if len(kicked) != 1 {
		t.Fatalf("window goal kicked %d times, want exactly 1", len(kicked))
	}
}

// TestSettleGoalOnIdleNoKickWhenTerminal confirms the idle settle does not kick a
// goal that already finished (only a fresh active goal set in the window is kicked).
func TestSettleGoalOnIdleNoKickWhenTerminal(t *testing.T) {
	t.Parallel()
	sess, stop := newGateSession(t)
	defer stop()

	kicked := 0
	sess.SetKickFunc(func(string) { kicked++ })
	store := sess.getOrCreateGoalStore()
	store.Set("g", time.Now())
	store.SetTerminal(goal.StatusComplete, "", time.Now())

	sess.settleGoalOnIdle()
	if kicked != 0 {
		t.Fatalf("a terminal goal must not be kicked at idle, got %d kicks", kicked)
	}
}

// TestGoalErrorSystemTurnAppendedOnce pins the error-path visibility companion:
// when terminateGoalOnError blocks an active goal, exactly one steering turn
// records the stop in the transcript (and the live context), so a restored
// session no longer shows a blocked goal whose transcript never says it
// stopped. Before this, the block existed only in meta.json and the ephemeral
// live event stream. The note rides the steering channel (user role), the same
// channel the breaker note uses, so appwire's ProjectTurn carries it on reload.
//
// The user-interrupt and root-shutdown classes leave the goal active and must
// append no note. The blocking cases assert the failing reason crosses into the
// turn as data (the sentinel), not any particular wording.
func TestGoalErrorSystemTurnAppendedOnce(t *testing.T) {
	t.Parallel()

	rootShutdownCtx := func() context.Context {
		rootCtx, cancel := context.WithCancel(context.Background())
		cancel()
		return WithQueuedInputDrainOnInterrupt(context.Background(), rootCtx)
	}
	userInterruptCtx := func() context.Context {
		root := context.Background()
		turnCtx, cancel := context.WithCancel(root)
		marked := WithQueuedInputDrainOnInterrupt(turnCtx, root)
		cancel()
		return marked
	}

	const sentinel = "sentinel-provider-error-589"
	tests := []struct {
		name       string
		ctx        context.Context
		err        error
		wantNotes  int
		wantReason string
	}{
		{"provider error blocks", context.Background(), errors.New(sentinel), 1, sentinel},
		{"deadline exceeded blocks", context.Background(), context.DeadlineExceeded, 1, ""},
		{"user interrupt leaves active", userInterruptCtx(), context.Canceled, 0, ""},
		{"root shutdown leaves active", rootShutdownCtx(), context.Canceled, 0, ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, stop := newGateSession(t)
			defer stop()

			sess.getOrCreateGoalStore().Set("some objective", time.Now())
			sess.terminateGoalOnError(tc.ctx, tc.err)

			sess.mu.Lock()
			var notes []schema.Turn
			for _, turn := range sess.history {
				if turn.Kind == schema.TurnSteering {
					notes = append(notes, turn)
				}
			}
			sess.mu.Unlock()

			if len(notes) != tc.wantNotes {
				t.Fatalf("steering turns in history = %d, want %d", len(notes), tc.wantNotes)
			}
			if tc.wantNotes == 0 {
				return
			}
			if notes[0].Message.Role != llm.RoleUser {
				t.Fatalf("steering note role = %q, want %q (appwire projection carries user steering)", notes[0].Message.Role, llm.RoleUser)
			}
			if tc.wantReason != "" && !strings.Contains(notes[0].Message.Text(), tc.wantReason) {
				t.Fatalf("steering note does not carry the failing reason %q", tc.wantReason)
			}
		})
	}
}

// writeFileCall builds a write_file tool call. write_file is !ReadOnly and is
// neither the result tool nor task_list, so it is a "progress" call for the goal
// no-progress signal (spec §2). It writes to path under the session's working
// directory through the real execution environment.
func writeFileCall(id, path, content string) llm.ToolCallData {
	args, _ := json.Marshal(map[string]any{"file_path": path, "content": content})
	return llm.ToolCallData{ID: id, Name: "write_file", Arguments: args, Type: "function"}
}

// updateGoalCall builds an update_goal tool call with the given status.
func updateGoalCall(id, status string) llm.ToolCallData {
	args, _ := json.Marshal(map[string]any{"status": status})
	return llm.ToolCallData{ID: id, Name: "update_goal", Arguments: args, Type: "function"}
}

func countGoalContinuations(evs []events.SessionEvent) int {
	n := 0
	for _, ev := range evs {
		if ev.Kind == events.EventGoalContinuation {
			n++
		}
	}
	return n
}

// TestGoalLoopRunsContinuationToComplete is THE deterministic proof: it drives
// the real ProcessInputKind drain loop and the continuation gate through multiple
// turns to a clean completion, with no API key and no live model.
//
// The fake model is scripted so that:
//   - turn 1 (the user's "begin") makes a mutating write_file call, then ends the
//     turn via the result tool WITHOUT calling update_goal — the gate must inject
//     a continuation because the goal is still active and the turn progressed;
//   - turn 2 (the injected continuation) calls update_goal{status:complete}, then
//     ends the turn — the gate sees the terminal status and stops the loop.
//
// The non-negotiable assertions are count(EventGoalContinuation) >= 1 (the loop
// actually ran a continuation) and exactly one EventGoalEnded{complete}. It also
// asserts the continuation turn entered history as schema.TurnSteering, not a
// user turn.
func TestGoalLoopRunsContinuationToComplete(t *testing.T) {
	t.Parallel()
	sess, _, stop := newHandoffSession(t, scriptedSteps(
		agenttest.ToolCallResponse(writeFileCall("w1", "progress.txt", "work")),
		agenttest.FinalResponse("did some work"),
		agenttest.ToolCallResponse(updateGoalCall("g1", "complete")),
		agenttest.FinalResponse("goal achieved"),
	)...)

	sess.getOrCreateGoalStore().Set("demo objective", time.Now())

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "begin", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// The continuation turn(s) must have entered history as steering, not as user
	// input. Capture this before Close so the assertion reflects the loop's turns.
	sess.mu.Lock()
	var sawSteeringContinuation bool
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering {
			sawSteeringContinuation = true
			break
		}
	}
	historyKinds := turnKinds(sess.history)
	sess.mu.Unlock()

	sess.Close()
	evs := stop()

	gotContinuations := countGoalContinuations(evs)
	if gotContinuations < 1 {
		t.Fatalf("count(EventGoalContinuation) = %d, want >= 1 (the gate must have run a continuation); history kinds=%s", gotContinuations, historyKinds)
	}
	if got := countGoalEnded(evs); got != 1 {
		t.Fatalf("count(EventGoalEnded) = %d, want exactly 1", got)
	}
	ended := lastGoalEnded(t, evs)
	if ended.Status != "complete" {
		t.Fatalf("EventGoalEnded.Status = %q, want %q", ended.Status, "complete")
	}
	t.Logf("PROOF: count(EventGoalContinuation)=%d (>=1); EventGoalEnded{Status:%q Iterations:%d}; history kinds=%s",
		gotContinuations, ended.Status, ended.Iterations, historyKinds)
	if !sawSteeringContinuation {
		t.Fatalf("continuation turn should be schema.TurnSteering, not a user turn; history kinds=%s", historyKinds)
	}
}
