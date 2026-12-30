package agent

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestSetGoalIdleKicks: on an idle session with a kick callback wired, SetGoal
// stores the goal, kicks with the rendered first continuation prompt, and reports
// started=true.
func TestSetGoalIdleKicks(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	var mu sync.Mutex
	var kicks []string
	sess.SetKickFunc(func(prompt string) {
		mu.Lock()
		kicks = append(kicks, prompt)
		mu.Unlock()
	})

	started, err := sess.SetGoal(context.Background(), "ship the feature")
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if !started {
		t.Fatal("SetGoal on an idle session with a kick wired should report started=true")
	}

	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		t.Fatal("SetGoal should store an active goal")
	}
	if snap.Objective != "ship the feature" || snap.Status != goal.StatusActive {
		t.Fatalf("stored goal = {Objective:%q Status:%q}, want {ship the feature, active}", snap.Objective, snap.Status)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(kicks) != 1 {
		t.Fatalf("kick count = %d, want exactly 1", len(kicks))
	}
	if kicks[0] != goal.Render("ship the feature") {
		t.Fatalf("kick prompt = %q, want the rendered continuation prompt", kicks[0])
	}
}

// TestSetGoalInTurnDefersToGate: while a turn is running (goalInTurn set), SetGoal
// stores the goal but does NOT kick — the running drain-loop gate will pick it up
// — and reports started=false.
func TestSetGoalInTurnDefersToGate(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	var kicked bool
	sess.SetKickFunc(func(prompt string) { kicked = true })

	// Simulate an in-flight turn.
	sess.mu.Lock()
	sess.goalInTurn = true
	sess.mu.Unlock()

	started, err := sess.SetGoal(context.Background(), "ship the feature")
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if started {
		t.Fatal("SetGoal during a running turn should report started=false (the gate backs it)")
	}
	if kicked {
		t.Fatal("SetGoal during a running turn must NOT kick")
	}
	if _, ok := sess.getOrCreateGoalStore().Snapshot(); !ok {
		t.Fatal("SetGoal should still store the goal even when deferring to the gate")
	}
}

// TestSetGoalNoKickFuncDoesNotStart: with no kick callback wired, an idle SetGoal
// stores the goal but reports started=false (there is no way to start it
// immediately; a later turn's gate is the backstop).
func TestSetGoalNoKickFuncDoesNotStart(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	started, err := sess.SetGoal(context.Background(), "ship the feature")
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if started {
		t.Fatal("SetGoal with no kick callback should report started=false")
	}
	if _, ok := sess.getOrCreateGoalStore().Snapshot(); !ok {
		t.Fatal("SetGoal should still store the goal")
	}
}

// A goal set after the gate reads the store but before the turn ends must
// start at the idle transition without waiting for the next user message.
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

// A continuation that asks a question leaves the goal active. Neither the
// drain-loop gate nor idle settlement may advance it past the unanswered ask.
func TestGoalHoldsAwaiting_ContinuationEndsViaAsk(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach a second LLM call: a continuation that asks must end the turn at the ask boundary, and the goal hold must not kick a further continuation")
		return llm.Response{}
	})
	sess := newSession(t, withAdapter(f))

	kicks := 0
	sess.SetKickFunc(func(string) { kicks++ })
	sess.getOrCreateGoalStore().Set("ship the feature", time.Now())

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}

	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q", got, SessionAwaiting)
	}
	if kicks != 0 {
		t.Fatalf("kick count at the ask boundary = %d, want 0 (arm, don't kick)", kicks)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1 (no further continuation offered at the ask boundary)", got)
	}
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive {
		t.Fatalf("goal snapshot = %+v ok=%v, want still active (unresolved, not folded)", snap, ok)
	}
	if snap.Iterations != 0 || snap.NoProgressStreak != 0 {
		t.Fatalf("goal snapshot = %+v, want Iterations=0 NoProgressStreak=0 (the asking turn must not fold into the breaker)", snap)
	}
}

// A notification may run between deferring and starting the next continuation.
// Its unanswered question holds even the continuation already queued to run.
func TestGoalHoldsAwaiting_DeferredContinuationHeldPastNotificationAsk(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	enqueueNotif := llm.ToolCallData{ID: "notif1", Name: "enqueue_test_notification_goal", Arguments: json.RawMessage(`{}`), Type: "function"}
	comm := communicateCall("c1", "made some progress")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(enqueueNotif, comm) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach a third LLM call: the continuation deferred before the notification interleaved must not run past the notification turn's own unanswered ask")
		return llm.Response{}
	})
	sess := newSession(t, withAdapter(f))
	sess.registerTool("enqueue_test_notification_goal",
		"test-only: enqueues a job notification mid-round, simulating a job finishing during the goal's own continuation turn",
		map[string]any{"type": "object", "properties": map[string]any{}},
		func(context.Context, any) (any, error) {
			sess.enqueueJobNotification(delivery.WatchNotification("job_during_goal_turn", "output_match: done"))
			return "queued", nil
		})

	kicks := 0
	sess.SetKickFunc(func(string) { kicks++ })
	sess.getOrCreateGoalStore().Set("ship the feature", time.Now())

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}

	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q", got, SessionAwaiting)
	}
	if got := len(f.Requests()); got != 2 {
		t.Fatalf("requests = %d, want 2 (the continuation turn + the interleaved notification turn that asked — no further continuation past the ask)", got)
	}
	if kicks != 0 {
		t.Fatalf("kick count = %d, want 0 (arm, don't kick)", kicks)
	}
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive {
		t.Fatalf("goal snapshot = %+v ok=%v, want still active", snap, ok)
	}
}

// An awaiting projection alone does not hold a goal. Both newly set and
// restored goals wait on the pending question until a reply clears it.
func holdGoalForQuestion(sess *Session) {
	sess.mu.Lock()
	sess.state = SessionAwaiting
	sess.questions.Replace([]admission.AskQuestion{{Header: "h", Question: "q"}})
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()
}

func settleGoalAfterReply(sess *Session) {
	sess.mu.Lock()
	sess.state = SessionIdle
	sess.questions.Replace(nil)
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()
	sess.settleGoalOnIdle()
}

func TestGoalHoldsAwaiting_SetGoalArmsWithoutKick(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	var kicked []string
	sess.SetKickFunc(func(prompt string) { kicked = append(kicked, prompt) })

	holdGoalForQuestion(sess)

	started, err := sess.SetGoal(context.Background(), "ship the feature")
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if started {
		t.Fatal("SetGoal with a pending ask should report started=false (arm, don't kick)")
	}
	if len(kicked) != 0 {
		t.Fatalf("SetGoal with a pending ask must NOT kick, got %d kicks", len(kicked))
	}
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive || snap.Objective != "ship the feature" {
		t.Fatalf("SetGoal must still store the goal while a question is pending, got %+v ok=%v", snap, ok)
	}

	settleGoalAfterReply(sess)

	if len(kicked) != 1 {
		t.Fatalf("kick count at the post-reply boundary = %d, want exactly 1 (the armed goal resumes)", len(kicked))
	}
	if kicked[0] != goal.Render("ship the feature") {
		t.Fatalf("kick prompt = %q, want the rendered continuation prompt", kicked[0])
	}
}

// Restore loads an active goal before the bridge wires the kick callback.
// Idle settlement still respects a pending question after wiring.
func TestGoalHoldsAwaiting_RestoredActiveGoalNoStartupKick(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	now := time.Now()
	meta := schema.SessionMeta{
		ID:        "resume-goal-awaiting",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
		Goal: &schema.GoalSnapshot{
			Objective: "finish the migration",
			Status:    string(goal.StatusActive),
			CreatedAt: now,
			UpdatedAt: now,
		},
	}
	sess, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, t.TempDir())
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()

	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive || snap.Objective != "finish the migration" {
		t.Fatalf("restore must load the active goal, got %+v ok=%v", snap, ok)
	}

	// Wire the kick callback the way bridgeSession does post-restore (production
	// order: restore first, then SetKickFunc) and confirm restore itself kicked
	// nothing before this callback even existed.
	kicked := 0
	sess.SetKickFunc(func(string) { kicked++ })
	if kicked != 0 {
		t.Fatalf("kick count immediately after restore + wiring = %d, want 0 (no startup kick)", kicked)
	}

	holdGoalForQuestion(sess)
	sess.settleGoalOnIdle()
	if kicked != 0 {
		t.Fatalf("kick count while the restored session has a pending ask = %d, want 0 (no startup kick)", kicked)
	}
	snap, ok = sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive {
		t.Fatalf("goal must remain active while held, got %+v ok=%v", snap, ok)
	}

	settleGoalAfterReply(sess)
	if kicked != 1 {
		t.Fatalf("kick count after the pending ask resolves = %d, want exactly 1 (the restored goal resumes)", kicked)
	}
}

// Neither asking nor completing the goal after the reply counts as a
// non-progressing continuation. Both bypass the active-goal fold.
func TestGoalHoldsAwaiting_NoProgressBreakerUnaffected(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	completeGoal := updateGoalCall("ug1", "complete")
	comm := communicateCall("c1", "goal complete")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("thanks, going with Postgres") }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(completeGoal, comm) })
	sess := newSession(t, withAdapter(f))
	sess.getOrCreateGoalStore().Set("ship the feature", time.Now())

	before, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		t.Fatal("precondition: goal must be set")
	}

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state after the asking continuation = %q, want %q", got, SessionAwaiting)
	}
	afterAsk, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		t.Fatal("goal snapshot missing after the ask")
	}
	if afterAsk.Iterations != before.Iterations || afterAsk.NoProgressStreak != before.NoProgressStreak {
		t.Fatalf("snapshot after the ask = %+v, want unchanged from before = %+v", afterAsk, before)
	}

	if _, err := sess.ProcessInput(ctx, "let's go with Postgres", nil); err != nil {
		t.Fatalf("reply ProcessInput: %v", err)
	}

	afterReply, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		t.Fatal("goal snapshot missing after the reply")
	}
	if afterReply.Status != goal.StatusComplete {
		t.Fatalf("status after the reply = %q, want complete (the resumed continuation must have run)", afterReply.Status)
	}
	if afterReply.Iterations != before.Iterations || afterReply.NoProgressStreak != before.NoProgressStreak {
		t.Fatalf("snapshot after the reply = %+v, want Iterations/NoProgressStreak unchanged from before = %+v across the whole awaiting span (both the asking and the completing continuation short-circuit before RecordContinuation)", afterReply, before)
	}
	if got := len(f.Requests()); got != 3 {
		t.Fatalf("requests = %d, want 3 (ask + reply + the resumed completing continuation)", got)
	}
}

// --- SetGoal must not over-hold on an awaiting rest with nothing pending ---
//
// An awaiting projection with no parsed pending ask must not hold a goal.
func TestSetGoal_KicksOnAwaitingProjectionWithoutPendingAsk(t *testing.T) {
	t.Parallel()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("here is my answer") })
	sess := newSession(t, withAdapter(f))

	var kicked []string
	sess.SetKickFunc(func(prompt string) { kicked = append(kicked, prompt) })

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	sess.mu.Lock()
	sess.state = SessionAwaiting
	sess.mu.Unlock()
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount on the awaiting projection = %d, want 0 (an awaiting projection, no pending question — test setup broken)", got)
	}

	started, err := sess.SetGoal(ctx, "ship it")
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if !started {
		t.Fatal("SetGoal on an awaiting projection with nothing pending must report started=true and kick immediately (the arm-don't-kick hold is for a genuine pending question, not this needs_response rest)")
	}
	if len(kicked) != 1 {
		t.Fatalf("kick count = %d, want exactly 1", len(kicked))
	}
	if kicked[0] != goal.Render("ship it") {
		t.Fatalf("kick prompt = %q, want the rendered continuation prompt", kicked[0])
	}
}

// TestGoal_NoRaceSetClearVsGate hammers SetGoal/ClearGoal from several goroutines
// while another goroutine drives ProcessInput (the real drain-loop gate) and a
// third drives armGoalContinuation directly. It mirrors session_sync_race_test.go
// and is meant to run under -race.
//
// The coordination under test is the in-turn flag: SetGoal/ClearGoal touch the
// goal store (its own mutex) and read goalInTurn (s.mu); the gate runs
// armGoalContinuation (goal mutex) and the drain loop clears goalInTurn (s.mu).
// The primary correctness signal is the -race detector and test completion
// (no panic, no deadlock); see the post-hammer drain assertion for details.
func TestGoal_NoRaceSetClearVsGate(t *testing.T) {
	if !raceDetectorEnabled {
		t.Skip("race-detector stress test; run with -race")
	}
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	// A non-blocking kick callback: the idle-kick path must never block the
	// hammering goroutine, so we just count invocations.
	var kickMu sync.Mutex
	var kicks int
	sess.SetKickFunc(func(prompt string) {
		kickMu.Lock()
		kicks++
		kickMu.Unlock()
	})

	stop := make(chan struct{})
	var drivers sync.WaitGroup

	// Driver 1: real ProcessInput turns (exercises the drain-loop gate + the
	// goalInTurn entry/exit flag).
	drivers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = sess.ProcessInput(context.Background(), "go", nil)
		}
	})

	// Driver 2: the gate's arming step, called directly to hammer the goal mutex
	// from the turn-goroutine side independent of a full turn.
	drivers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = sess.armGoalContinuation(true, true)
		}
	})

	// Hammerers: SetGoal / ClearGoal from the appwire-goroutine side.
	var hammer sync.WaitGroup
	for _, fn := range []func(){
		func() { _, _ = sess.SetGoal(context.Background(), "race objective") },
		func() {
			if err := sess.ClearGoal(); err != nil {
				t.Error(err)
			}
		},
	} {

		hammer.Go(func() {
			for range 300 {
				fn()
			}
		})
	}

	hammer.Wait()
	close(stop)
	drivers.Wait()

	// The test's real value is the -race detector: reaching here without panic
	// or deadlock is the primary correctness signal. Any realistic mutation to
	// the goal state machine still produces one of the three legal status
	// constants, so a status-switch assertion cannot falsify any goal-logic bug.
	// Instead, verify liveness: non-blockingly drain buffered session events to
	// confirm the event pipeline is responsive after concurrent access.
	for draining := true; draining; {
		select {
		case <-sess.Events():
		default:
			draining = false
		}
	}

	// Touch the kick counter so the race detector covers the callback's shared
	// state too; the exact value is nondeterministic and not asserted.
	kickMu.Lock()
	_ = kicks
	kickMu.Unlock()
}
