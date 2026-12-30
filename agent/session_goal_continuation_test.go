package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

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

// A user interrupt cancels the marked turn while leaving its root alive.
func goalInterruptedTurn() context.Context {
	root := context.Background()
	turnCtx, cancel := context.WithCancel(root)
	marked := WithQueuedInputDrainOnInterrupt(turnCtx, root)
	cancel()
	return marked
}

func TestTerminateGoalOnErrorClassification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		ctx         context.Context
		err         error
		wantBlocked bool
	}{
		{"plain error", context.Background(), errors.New("boom"), true},
		{"deadline exceeded", context.Background(), context.DeadlineExceeded, true},
		{"user interrupt stays active", goalInterruptedTurn(), context.Canceled, false},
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

// A blocking error records the stop once as user-role steering so it survives
// reload. A user interrupt or root shutdown leaves the goal active and silent.
func TestGoalErrorSystemTurnAppendedOnce(t *testing.T) {
	t.Parallel()

	rootShutdownCtx := func() context.Context {
		rootCtx, cancel := context.WithCancel(context.Background())
		cancel()
		return WithQueuedInputDrainOnInterrupt(context.Background(), rootCtx)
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
		{"user interrupt leaves active", goalInterruptedTurn(), context.Canceled, 0, ""},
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

// The no-progress breaker also records the stall once as steering, separate
// from the ordinary continuation turns that precede it.
func TestGoalBreakerSystemTurnAppendedOnce(t *testing.T) {
	t.Parallel()
	const totalTurns = goal.ProgressCheckNonMutatingTurns + 1
	steps := make([]func(req llm.Request) llm.Response, 0, totalTurns+1)
	for i := range totalTurns {
		steps = append(steps, func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall(fmt.Sprintf("c%d", i), "poll"))
		})
	}
	steps = append(steps, func(req llm.Request) llm.Response {
		t.Fatalf("reached a further LLM call: the blocked goal must stop driving continuations")
		return llm.Response{}
	})
	sess := newSession(t, withSteps(steps...))
	wireGoalClassifier(sess,
		goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "polling with no change", NextStep: "stop polling", ImpedimentKey: "poll_loop"},
		goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "sentinel_poll_impediment", ImpedimentKey: "poll_loop"},
	)
	wireKickAndNotify(sess)
	sess.getOrCreateGoalStore().Set("doomed polling loop", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}

	snap := goalSnapshot(t, sess)
	if snap.Status != goal.StatusBlocked {
		t.Fatalf("goal status = %q, want blocked after persistent stall", snap.Status)
	}
	sess.mu.Lock()
	breakerNotes := 0
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering && strings.Contains(turn.Message.Text(), "sentinel_poll_impediment") {
			breakerNotes++
		}
	}
	sess.mu.Unlock()
	if breakerNotes != 1 {
		t.Fatalf("block steering notes in history = %d, want exactly 1", breakerNotes)
	}
}

// lastSteeringText returns the text of the final TurnSteering turn in the
// session history, or "" with ok=false when the last turn is not steering.
func lastSteeringText(sess *Session) (string, bool) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if len(sess.history) == 0 {
		return "", false
	}
	last := sess.history[len(sess.history)-1]
	if last.Kind != schema.TurnSteering {
		return "", false
	}
	return last.Message.Text(), true
}

// TestCompactionReInjectsActiveGoalObjective: with an active goal set, forcing a
// compaction must append a trailing TurnSteering turn carrying the rendered
// objective so the goal survives mid-turn compaction erosion.
func TestCompactionReInjectsActiveGoalObjective(t *testing.T) {
	t.Parallel()
	const objective = "REINJECTMARKER ship the payments refactor end to end"
	sess := compactSession(t)
	defer sess.Close()

	sess.getOrCreateGoalStore().Set(objective, time.Now())

	if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	text, ok := lastSteeringText(sess)
	if !ok {
		t.Fatalf("post-compaction history must end with a TurnSteering turn; kinds=%s", turnKinds(sess.history))
	}
	if !strings.Contains(text, "REINJECTMARKER") {
		t.Fatalf("trailing steering turn must contain the objective marker; got %q", text)
	}
	// It must be the full rendered continuation prompt, not a bare objective.
	if text != goal.Render(objective) {
		t.Fatalf("trailing steering text is not the rendered continuation prompt")
	}
}

// TestCompactionNoSteeringWithoutActiveGoal: with no goal set, forcing a
// compaction must NOT append a goal steering turn.
func TestCompactionNoSteeringWithoutActiveGoal(t *testing.T) {
	t.Parallel()
	sess := compactSession(t)
	defer sess.Close()

	if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if _, ok := lastSteeringText(sess); ok {
		t.Fatalf("compaction with no active goal must not append a steering turn; kinds=%s", turnKinds(sess.history))
	}
}

// TestCompactionNoSteeringForTerminalGoal: a terminal (complete/blocked) goal
// must NOT be re-injected on compaction — only an active goal is.
func TestCompactionNoSteeringForTerminalGoal(t *testing.T) {
	t.Parallel()
	sess := compactSession(t)
	defer sess.Close()

	store := sess.getOrCreateGoalStore()
	store.Set("COMPLETEDMARKER done work", time.Now())
	if !store.SetTerminal(goal.StatusComplete, "", time.Now()) {
		t.Fatal("precondition: SetTerminal(complete) should succeed")
	}

	if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if _, ok := lastSteeringText(sess); ok {
		t.Fatalf("compaction with a terminal goal must not append a steering turn; kinds=%s", turnKinds(sess.history))
	}
}

// TestProcessInputDelegatesAsUserInput verifies that the unchanged
// ProcessInput(ctx, input, images) entry point still records a user-input turn
// (i.e. it delegates with kind=EntryUserInput). The model is scripted to finish
// the turn immediately via the result tool.
func TestProcessInputDelegatesAsUserInput(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t, func(llm.Request) llm.Response { return agenttest.FinalResponse("all done") })
	defer sess.Close()

	if _, err := sess.ProcessInput(context.Background(), "do the thing", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	var sawUserInput bool
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnUserInput {
			sawUserInput = true
			break
		}
	}
	if !sawUserInput {
		t.Fatalf("ProcessInput should append a TurnUserInput turn; history kinds=%s", turnKinds(sess.history))
	}
}

// TestAcceptContinuationIsSteeringNotUser verifies that acceptContinuationInput
// appends a TurnSteering turn (not TurnUserInput), does not bump s.turns, emits
// EventGoalContinuation, and does NOT emit EventUserInput.
func TestAcceptContinuationIsSteeringNotUser(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	stop := drainEvents(sess)

	sess.mu.Lock()
	beforeTurns := sess.turns
	sess.mu.Unlock()

	sess.acceptContinuationInput(context.Background(), "CONTINUE", "")

	sess.mu.Lock()
	afterTurns := sess.turns
	last := sess.history[len(sess.history)-1]
	sess.mu.Unlock()

	if afterTurns != beforeTurns {
		t.Fatalf("acceptContinuationInput must not increment s.turns: before=%d after=%d", beforeTurns, afterTurns)
	}
	if last.Kind != schema.TurnSteering {
		t.Fatalf("last history turn kind = %v, want TurnSteering", last.Kind)
	}

	sess.Close()
	evs := stop()

	var sawContinuation, sawUserInput bool
	for _, ev := range evs {
		switch ev.Kind {
		case events.EventGoalContinuation:
			sawContinuation = true
			if d, ok := ev.Data.(events.GoalContinuationData); ok {
				if d.Text == "" || d.Text == last.Message.Text() || last.GoalContinuation == nil || d.Text != last.GoalContinuation.Text {
					t.Fatalf("fallback display marker = %q, turn = %+v", d.Text, last)
				}
			} else {
				t.Fatalf("EventGoalContinuation carried %T, want GoalContinuationData", ev.Data)
			}
		case events.EventUserInput:
			sawUserInput = true
		}
	}
	if !sawContinuation {
		t.Fatal("acceptContinuationInput should emit EventGoalContinuation")
	}
	if sawUserInput {
		t.Fatal("acceptContinuationInput must NOT emit EventUserInput")
	}
}

// The web projection gets a compact objective marker. Only the model's
// steering turn carries the full continuation prompt.
func TestContinuationEventOmitsFullPrompt(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	const objective = "make the tests pass"
	sess.getOrCreateGoalStore().Set(objective, time.Now())

	stop := drainEvents(sess)

	fullPrompt := "BEGIN " + strings.Repeat("scaffolding ", 300) + " END" // ~3.6KB
	sess.acceptContinuationInput(context.Background(), fullPrompt, "")

	sess.mu.Lock()
	last := sess.history[len(sess.history)-1]
	sess.mu.Unlock()
	sess.Close()
	evs := stop()

	var marker string
	var found bool
	for _, ev := range evs {
		if ev.Kind == events.EventGoalContinuation {
			d, ok := ev.Data.(events.GoalContinuationData)
			if !ok {
				t.Fatalf("EventGoalContinuation carried %T, want GoalContinuationData", ev.Data)
			}
			marker, found = d.Text, true
		}
	}
	if !found {
		t.Fatal("expected an EventGoalContinuation")
	}
	// The marker must contain the objective so the UI surfaces which goal is running,
	// but must not re-encode the exact prefix format (that is presentation, not behaviour).
	if !strings.Contains(marker, objective) {
		t.Fatalf("marker %q does not contain the objective %q", marker, objective)
	}
	if strings.Contains(marker, "scaffolding") {
		t.Fatalf("marker leaked the full prompt: %q", marker)
	}
	// The model must still receive the full prompt as the steering turn.
	if !strings.Contains(last.Message.Text(), "scaffolding") {
		t.Fatal("steering turn did not carry the full continuation prompt to the model")
	}
}

func TestGoalContinuationPersistsDisplayAndModelInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{}))
	path := filepath.Join(dir, "goal.transcript.jsonl")
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: sess.ID()})
	if err != nil {
		t.Fatal(err)
	}
	sess.attachTranscript(writer, nil)
	const objective = "d27552e0-5245-49e0-819d-4d8876602c94"
	const input = "e83bb9b1-7447-4fa2-9dba-e4cbfce61a17"
	const turnID = "turn_goal_1"
	sess.getOrCreateGoalStore().Set(objective, time.Now())
	stop := drainEvents(sess)
	sess.acceptContinuationInput(context.Background(), input, turnID)
	sess.mu.Lock()
	live := sess.history[len(sess.history)-1]
	sess.mu.Unlock()
	sess.Close()
	evs := stop()
	var notice events.GoalContinuationData
	for _, ev := range evs {
		if ev.Kind == events.EventGoalContinuation {
			notice = ev.Data.(events.GoalContinuationData)
		}
	}
	if notice.Text == "" || notice.StableTurnID != turnID {
		t.Fatal("continuation event lost its notice or reserved turn identity")
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("persisted %d entries, want one continuation", len(entries))
	}
	persisted := entries[0].Turn
	// The daemon stamps the resident turn's own byte range; the recorded entry
	// it points at carries no such field.
	live.Stored = nil
	if !reflect.DeepEqual(live, withoutRecordedIdentity(persisted)) {
		t.Fatal("persisted continuation differs from live model history")
	}
	if persisted.Kind != schema.TurnSteering || persisted.Message.Text() != input {
		t.Fatal("continuation model input did not survive persistence")
	}
	if persisted.GoalContinuation == nil || persisted.GoalContinuation.Text != notice.Text || persisted.StableTurnID != notice.StableTurnID {
		t.Fatal("persisted continuation lost the live display notice or turn identity")
	}
}
