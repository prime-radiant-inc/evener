package agent

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/llm"
)

func TestGoalSessionWiringAndMeta(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	kicks := collectGoalKicks(sess)
	started, err := sess.SetGoal(context.Background(), "ship the footer")
	if err != nil || !started {
		t.Fatalf("SetGoal = (%v, %v), want (true, nil)", started, err)
	}
	if got := kicks(); len(got) != 1 || got[0] != goal.Render("ship the footer") {
		t.Fatalf("kicks = %q, want single rendered objective", got)
	}
	status, iterations, ok := sess.GoalStatus()
	if !ok || status != "active" || iterations != 0 {
		t.Fatalf("GoalStatus() = %q, %d, %v", status, iterations, ok)
	}
	if meta := sess.Meta(); meta.Goal == nil || meta.Goal.Objective != "ship the footer" {
		t.Fatalf("Meta().Goal = %+v, want persisted objective", meta.Goal)
	}
	if err := sess.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
	if _, ok := sess.getOrCreateGoalStore().Snapshot(); ok {
		t.Fatal("ClearGoal should remove the goal")
	}
}

func TestHasGoalConfigured_RaceWithGoalStoreInit(t *testing.T) {
	t.Parallel()
	for range 100 {
		sess := &Session{}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = sess.hasGoalConfigured()
		}()
		go func() {
			defer wg.Done()
			_, _, _ = sess.GoalStatus()
		}()
		wg.Wait()
	}
}

func TestBareSession_SetGoalClearGoalDoesNotPanic(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if _, err := s.SetGoal(context.Background(), "bare session goal"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := s.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
}

func TestGoalUpdatedEmissionDoesNotHoldSessionMutex(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	checked := make(chan bool, 1)
	sess.descendantEvent = func(ev events.SessionEvent) {
		if ev.Kind != events.EventGoalUpdated {
			return
		}
		unlocked := sess.mu.TryLock()
		if unlocked {
			sess.mu.Unlock()
		}
		checked <- unlocked
	}

	if _, err := sess.SetGoal(context.Background(), "check lock boundary"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if unlocked := <-checked; !unlocked {
		t.Fatal("GOAL_UPDATED was emitted while Session.mu was held")
	}
}

func TestConcurrentSetGoalEmitsInOrder(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	type obs struct {
		obj      string
		hostFree bool
		goalHeld bool
	}
	seen := make(chan obs, 2)
	releaseFirst := make(chan struct{})
	var first sync.Once
	sess.descendantEvent = func(ev events.SessionEvent) {
		if ev.Kind != events.EventGoalUpdated {
			return
		}
		data, ok := ev.Data.(events.GoalUpdatedData)
		if !ok || data.Goal == nil {
			return
		}
		hostFree := sess.mu.TryLock()
		if hostFree {
			sess.mu.Unlock()
		}
		goalHeld := !sess.goal.TryLock()
		if !goalHeld {
			sess.goal.Unlock()
		}
		block := false
		first.Do(func() { block = true })
		seen <- obs{obj: data.Goal.Objective, hostFree: hostFree, goalHeld: goalHeld}
		if block {
			<-releaseFirst
		}
	}

	firstDone := make(chan error, 1)
	go func() {
		_, err := sess.SetGoal(context.Background(), "first")
		firstDone <- err
	}()
	firstObs := <-seen
	firstSnap, _ := sess.getOrCreateGoalStore().Snapshot()

	secondDone := make(chan error, 1)
	go func() {
		_, err := sess.SetGoal(context.Background(), "second")
		secondDone <- err
	}()
	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("first SetGoal: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second SetGoal: %v", err)
	}
	secondObs := <-seen
	secondSnap, _ := sess.getOrCreateGoalStore().Snapshot()

	if got, want := []string{firstObs.obj, secondObs.obj}, []string{firstSnap.Objective, secondSnap.Objective}; !slices.Equal(got, want) {
		t.Fatalf("emit order = %v, want %v", got, want)
	}
	for i, o := range []obs{firstObs, secondObs} {
		if !o.hostFree || !o.goalHeld {
			t.Fatalf("emit %d lock state = %+v, want hostFree=true goalHeld=true", i, o)
		}
	}
}

func TestUpdateGoal_VisibilityFollowsGoalConfiguration(t *testing.T) {
	t.Parallel()
	sess := newGoalTestSession(t, SessionConfig{})
	defer sess.Close()

	if hasToolDef(sess.ToolDefinitions(), "update_goal") {
		t.Fatal("update_goal should not be advertised when no goal is configured")
	}
	if _, err := sess.SetGoal(context.Background(), "dynamic objective"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if !hasToolDef(sess.ToolDefinitions(), "update_goal") {
		t.Fatal("update_goal should be advertised after SetGoal")
	}
	if err := sess.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
	if hasToolDef(sess.ToolDefinitions(), "update_goal") {
		t.Fatal("update_goal should not be advertised after ClearGoal")
	}
}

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

func collectGoalKicks(sess *Session) func() []string {
	var mu sync.Mutex
	var kicks []string
	sess.SetKickFunc(func(prompt string) {
		mu.Lock()
		kicks = append(kicks, prompt)
		mu.Unlock()
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), kicks...)
	}
}

func TestGoalHoldsAwaiting_ContinuationEndsViaAsk(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	f := newFakeAdapter("openai",
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
		func(llm.Request) llm.Response {
			t.Fatal("continuation that asks must not trigger a second LLM call")
			return llm.Response{}
		},
	)
	sess := newSession(t, withAdapter(f))
	kicks := 0
	sess.SetKickFunc(func(string) { kicks++ })
	sess.getOrCreateGoalStore().Set("ship the feature", time.Now())

	if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q", got, SessionAwaiting)
	}
	if kicks != 0 || len(f.Requests()) != 1 {
		t.Fatalf("kicks=%d requests=%d, want 0/1", kicks, len(f.Requests()))
	}
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive || snap.Iterations != 0 || snap.NoProgressStreak != 0 {
		t.Fatalf("goal snapshot = %+v ok=%v, want active unfolded", snap, ok)
	}
}

func TestGoalHoldsAwaiting_DeferredContinuationHeldPastNotificationAsk(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	enqueueNotif := llm.ToolCallData{ID: "notif1", Name: "enqueue_test_notification_goal", Arguments: json.RawMessage(`{}`), Type: "function"}
	comm := communicateCall("c1", "made some progress")
	f := newFakeAdapter("openai",
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(enqueueNotif, comm) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
		func(llm.Request) llm.Response {
			t.Fatal("deferred continuation must not run past notification ask")
			return llm.Response{}
		},
	)
	sess := newSession(t, withAdapter(f))
	sess.registerTool("enqueue_test_notification_goal", "test-only", map[string]any{"type": "object", "properties": map[string]any{}},
		func(context.Context, any) (any, error) {
			sess.enqueueJobNotification(delivery.WatchNotification("job_during_goal_turn", "output_match: done"))
			return "queued", nil
		})
	kicks := 0
	sess.SetKickFunc(func(string) { kicks++ })
	sess.getOrCreateGoalStore().Set("ship the feature", time.Now())

	if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q", got, SessionAwaiting)
	}
	if len(f.Requests()) != 2 || kicks != 0 {
		t.Fatalf("requests=%d kicks=%d, want 2/0", len(f.Requests()), kicks)
	}
	if snap, ok := sess.getOrCreateGoalStore().Snapshot(); !ok || snap.Status != goal.StatusActive {
		t.Fatalf("goal snapshot = %+v ok=%v, want active", snap, ok)
	}
}

func TestGoalHoldsAwaiting_SetGoalArmsWithoutKick(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	kicks := collectGoalKicks(sess)
	holdGoalForQuestion(sess)

	started, err := sess.SetGoal(context.Background(), "ship the feature")
	if err != nil || started {
		t.Fatalf("SetGoal = (%v, %v), want (false, nil)", started, err)
	}
	if got := kicks(); len(got) != 0 {
		t.Fatalf("SetGoal with pending ask kicked %d times", len(got))
	}
	if snap, ok := sess.getOrCreateGoalStore().Snapshot(); !ok || snap.Status != goal.StatusActive || snap.Objective != "ship the feature" {
		t.Fatalf("goal snapshot = %+v ok=%v", snap, ok)
	}

	settleGoalAfterReply(sess)
	if got := kicks(); len(got) != 1 || got[0] != goal.Render("ship the feature") {
		t.Fatalf("post-reply kicks = %q, want single rendered objective", got)
	}
}

func TestGoalHoldsAwaiting_RestoredActiveGoalNoStartupKick(t *testing.T) {
	t.Parallel()
	meta := goalRestoreMeta("resume-goal-awaiting", "finish the migration", string(goal.StatusActive), time.Now())
	sess, err := restoreGoalMetaSession(t, meta)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()

	if snap, ok := sess.getOrCreateGoalStore().Snapshot(); !ok || snap.Status != goal.StatusActive || snap.Objective != "finish the migration" {
		t.Fatalf("restore goal = %+v ok=%v", snap, ok)
	}
	kicked := 0
	sess.SetKickFunc(func(string) { kicked++ })
	if kicked != 0 {
		t.Fatalf("startup kick after restore + wiring = %d, want 0", kicked)
	}
	holdGoalForQuestion(sess)
	sess.settleGoalOnIdle()
	if kicked != 0 {
		t.Fatalf("kick while ask pending = %d, want 0", kicked)
	}
	if snap, ok := sess.getOrCreateGoalStore().Snapshot(); !ok || snap.Status != goal.StatusActive {
		t.Fatalf("goal must remain active while held, got %+v ok=%v", snap, ok)
	}
	settleGoalAfterReply(sess)
	if kicked != 1 {
		t.Fatalf("post-reply kicks = %d, want 1", kicked)
	}
}

func TestGoalHoldsAwaiting_NoProgressBreakerUnaffected(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	completeGoal := updateGoalCall("ug1", "complete")
	comm := communicateCall("c1", "goal complete")
	f := newFakeAdapter("openai",
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("thanks, going with Postgres") },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(completeGoal, comm) },
	)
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
		t.Fatalf("state after ask = %q, want %q", got, SessionAwaiting)
	}
	if afterAsk, ok := sess.getOrCreateGoalStore().Snapshot(); !ok || afterAsk.Iterations != before.Iterations || afterAsk.NoProgressStreak != before.NoProgressStreak {
		t.Fatalf("snapshot after ask = %+v, want unchanged %+v", afterAsk, before)
	}
	if _, err := sess.ProcessInput(ctx, "let's go with Postgres", nil); err != nil {
		t.Fatalf("reply ProcessInput: %v", err)
	}
	afterReply, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || afterReply.Status != goal.StatusComplete || afterReply.Iterations != before.Iterations || afterReply.NoProgressStreak != before.NoProgressStreak {
		t.Fatalf("snapshot after reply = %+v ok=%v, want complete with unchanged counters %+v", afterReply, ok, before)
	}
	if got := len(f.Requests()); got != 3 {
		t.Fatalf("requests = %d, want 3", got)
	}
}

func TestSetGoal_KicksOnAwaitingProjectionWithoutPendingAsk(t *testing.T) {
	t.Parallel()
	f := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("here is my answer") })
	sess := newSession(t, withAdapter(f))
	kicks := collectGoalKicks(sess)
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.mu.Lock()
	sess.state = SessionAwaiting
	sess.mu.Unlock()
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0", got)
	}
	started, err := sess.SetGoal(ctx, "ship it")
	if err != nil || !started {
		t.Fatalf("SetGoal = (%v, %v), want (true, nil)", started, err)
	}
	if got := kicks(); len(got) != 1 || got[0] != goal.Render("ship it") {
		t.Fatalf("kicks = %q, want single rendered objective", got)
	}
}

func TestGoal_NoRaceSetClearVsGate(t *testing.T) {
	if !raceDetectorEnabled {
		t.Skip("race-detector stress test; run with -race")
	}
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	var kickMu sync.Mutex
	var kicks int
	sess.SetKickFunc(func(string) {
		kickMu.Lock()
		kicks++
		kickMu.Unlock()
	})

	stop := make(chan struct{})
	var drivers sync.WaitGroup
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

	for draining := true; draining; {
		select {
		case <-sess.Events():
		default:
			draining = false
		}
	}
	kickMu.Lock()
	_ = kicks
	kickMu.Unlock()
}
