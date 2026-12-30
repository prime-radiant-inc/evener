package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// TestSetGoalRejectsEmpty: SetGoal rejects an empty or whitespace objective and
// does not store a goal.
func TestSetGoalRejectsEmpty(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	for _, obj := range []string{"", "   ", "\t\n"} {
		started, err := sess.SetGoal(context.Background(), obj)
		if err == nil {
			t.Fatalf("SetGoal(%q) should reject empty objective", obj)
		}
		if started {
			t.Fatalf("SetGoal(%q) should not report started", obj)
		}
	}
	if _, ok := sess.getOrCreateGoalStore().Snapshot(); ok {
		t.Fatal("SetGoal with empty objective must not store a goal")
	}
}

// TestClearGoalRemovesGoal: ClearGoal removes a previously set goal.
func TestClearGoalRemovesGoal(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	sess.getOrCreateGoalStore().Set("some objective", time.Now())
	if _, ok := sess.getOrCreateGoalStore().Snapshot(); !ok {
		t.Fatal("precondition: goal should be set")
	}

	if err := sess.ClearGoal(); err != nil {

		t.Error(err)

	}
	if _, ok := sess.getOrCreateGoalStore().Snapshot(); ok {
		t.Fatal("ClearGoal should remove the goal")
	}
}

func TestGoalStatusReturnsStatusAndIterations(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	sess.getOrCreateGoalStore().Set("ship the footer", time.Now())
	status, iterations, ok := sess.GoalStatus()
	if !ok || status != "active" || iterations != 0 {
		t.Fatalf("GoalStatus() = %q, %d, %v", status, iterations, ok)
	}
	meta := sess.Meta()
	if meta.Goal == nil || meta.Goal.Objective != "ship the footer" {
		t.Fatalf("Meta().Goal = %+v, want persisted objective", meta.Goal)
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
	_, err := s.SetGoal(context.Background(), "bare session goal")
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := s.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
}

func nextGoalUpdated(t *testing.T, sess *Session) events.GoalUpdatedData {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("session event stream closed before GOAL_UPDATED")
			}
			if ev.Kind != events.EventGoalUpdated {
				continue
			}
			data, ok := ev.Data.(events.GoalUpdatedData)
			if !ok {
				t.Fatalf("GOAL_UPDATED payload = %T, want events.GoalUpdatedData", ev.Data)
			}
			return data
		case <-timer.C:
			t.Fatal("timed out waiting for GOAL_UPDATED")
		}
	}
}

func assertNoGoalUpdated(t *testing.T, sess *Session) {
	t.Helper()
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				return
			}
			if ev.Kind == events.EventGoalUpdated {
				t.Fatalf("unexpected extra GOAL_UPDATED: %+v", ev.Data)
			}
		default:
			return
		}
	}
}

func assertSingleGoalUpdate(t *testing.T, sess *Session) {
	t.Helper()
	data := nextGoalUpdated(t, sess)
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		if data.Goal != nil {
			t.Fatalf("GOAL_UPDATED goal = %+v, want nil clear matching empty store", data.Goal)
		}
	} else if data.Goal == nil {
		t.Fatalf("GOAL_UPDATED goal = nil, want %+v", snap)
	} else if data.Goal.Objective != snap.Objective || data.Goal.Status != string(snap.Status) || data.Goal.Iterations != snap.Iterations {
		t.Fatalf("GOAL_UPDATED goal = %+v, want store snapshot %+v", data.Goal, snap)
	}
	assertNoGoalUpdated(t, sess)
}

func TestGoalUpdatedEventSetClearAndContinuation(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	if _, err := sess.SetGoal(context.Background(), "ship focus sentence"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	assertSingleGoalUpdate(t, sess)

	if _, continued := sess.armGoalContinuation(true, true); !continued {
		t.Fatal("active progressing goal should continue")
	}
	assertSingleGoalUpdate(t, sess)

	if err := sess.ClearGoal(); err != nil {

		t.Error(err)

	}
	assertSingleGoalUpdate(t, sess)
}

func TestGoalUpdatedEventErrorBlocking(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	if _, err := sess.SetGoal(context.Background(), "survive failure"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	_ = nextGoalUpdated(t, sess)

	sess.terminateGoalOnError(context.Background(), errors.New("provider failed"))
	assertSingleGoalUpdate(t, sess)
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

func TestConcurrentGoalMutationsEmitInCommittedOrder(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	type observation struct {
		objective          string
		sessionMuUnlocked  bool
		goalSerializerHeld bool
	}
	observed := make(chan observation, 2)
	releaseFirstEmission := make(chan struct{})
	var firstEmission sync.Once
	sess.descendantEvent = func(ev events.SessionEvent) {
		if ev.Kind != events.EventGoalUpdated {
			return
		}
		data, ok := ev.Data.(events.GoalUpdatedData)
		if !ok || data.Goal == nil {
			return
		}

		sessionMuUnlocked := sess.mu.TryLock()
		if sessionMuUnlocked {
			sess.mu.Unlock()
		}
		goalSerializerHeld := !sess.goalUpdateMu.TryLock()
		if !goalSerializerHeld {
			sess.goalUpdateMu.Unlock()
		}

		block := false
		firstEmission.Do(func() { block = true })
		observed <- observation{
			objective:          data.Goal.Objective,
			sessionMuUnlocked:  sessionMuUnlocked,
			goalSerializerHeld: goalSerializerHeld,
		}
		if block {
			<-releaseFirstEmission
		}
	}

	type mutationResult struct {
		objective string
		err       error
	}
	mutate := func(objective string, started chan<- struct{}) <-chan mutationResult {
		done := make(chan mutationResult, 1)
		go func() {
			if started != nil {
				started <- struct{}{}
			}
			_, err := sess.SetGoal(context.Background(), objective)
			done <- mutationResult{objective: objective, err: err}
		}()
		return done
	}

	firstDone := mutate("first committed objective", nil)
	firstObserved := <-observed
	firstCommitted, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		t.Fatal("first concurrent mutation did not commit a goal")
	}

	secondStarted := make(chan struct{})
	secondDone := mutate("second committed objective", secondStarted)
	<-secondStarted
	close(releaseFirstEmission)

	firstResult := <-firstDone
	secondResult := <-secondDone
	if firstResult.err != nil || secondResult.err != nil {
		t.Fatalf("concurrent SetGoal results = %q: %v, %q: %v", firstResult.objective, firstResult.err, secondResult.objective, secondResult.err)
	}
	secondObserved := <-observed
	secondCommitted, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		t.Fatal("second concurrent mutation did not commit a goal")
	}

	committedOrder := []string{firstCommitted.Objective, secondCommitted.Objective}
	observedOrder := []string{firstObserved.objective, secondObserved.objective}
	if !slices.Equal(observedOrder, committedOrder) {
		t.Fatalf("GOAL_UPDATED order = %q, committed mutation order = %q", observedOrder, committedOrder)
	}
	for i, got := range []observation{firstObserved, secondObserved} {
		if !got.sessionMuUnlocked {
			t.Fatalf("GOAL_UPDATED %d (%q) was emitted while Session.mu was held", i, got.objective)
		}
		if !got.goalSerializerHeld {
			t.Fatalf("GOAL_UPDATED %d (%q) was emitted after goalUpdateMu was released", i, got.objective)
		}
	}
}

// testGoalSession builds a minimal Session with a registered fakeAdapter, suitable
// for invoking tools through sess.reg.ExecuteCall.
func testGoalSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

// testGoalNow returns a fixed time for deterministic tests.
func testGoalNow() time.Time { return time.Unix(0, 0).UTC() }

func executeGoalUpdate(sess *Session, id, args string) tool.ExecResult {
	return sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        id,
		Name:      "update_goal",
		Arguments: json.RawMessage(args),
	})
}

func TestUpdateGoalTool_Complete(t *testing.T) {
	t.Parallel()
	sess := testGoalSession(t)
	sess.getOrCreateGoalStore().Set("write a test", testGoalNow())

	res := executeGoalUpdate(sess, "g1", `{"status":"complete"}`)
	if res.IsError {
		t.Fatalf("update_goal complete: unexpected error: %s", res.Output)
	}
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		t.Fatal("expected goal to still exist after update")
	}
	if snap.Status != goal.StatusComplete {
		t.Fatalf("status = %v, want complete", snap.Status)
	}
	assertSingleGoalUpdate(t, sess)
}

func TestUpdateGoalTool_Blocked(t *testing.T) {
	t.Parallel()
	sess := testGoalSession(t)
	sess.getOrCreateGoalStore().Set("do something impossible", testGoalNow())

	res := executeGoalUpdate(sess, "g2", `{"status":"blocked"}`)
	if res.IsError {
		t.Fatalf("update_goal blocked: unexpected error: %s", res.Output)
	}
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		t.Fatal("expected goal to still exist after update")
	}
	if snap.Status != goal.StatusBlocked {
		t.Fatalf("status = %v, want blocked", snap.Status)
	}
	assertSingleGoalUpdate(t, sess)
}

func TestUpdateGoalTool_RejectsBadStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		id   string
		args string
		kind string
	}{
		{"invalid status", "g3", `{"status":"frobnicate"}`, "invalid"},
		{"missing status", "g4", `{}`, "missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := testGoalSession(t)
			sess.getOrCreateGoalStore().Set("obj", testGoalNow())

			res := executeGoalUpdate(sess, tc.id, tc.args)
			if !res.IsError {
				t.Fatalf("%s status should produce IsError=true, got output: %s", tc.kind, res.Output)
			}
		})
	}
}

func TestUpdateGoalTool_NoActiveGoal(t *testing.T) {
	t.Parallel()
	sess := testGoalSession(t)
	// Explicitly ensure no goal is set (store is empty on creation, but be explicit).
	sess.getOrCreateGoalStore().Clear()

	res := executeGoalUpdate(sess, "g5", `{"status":"complete"}`)
	if res.IsError {
		t.Fatalf("no active goal should not be IsError, got: %s", res.Output)
	}
	if res.Output == "" || len(res.ToolState) != 0 {
		t.Fatalf("missing goal should return a notice without goal state: %+v", res)
	}
	assertNoGoalUpdated(t, sess)
	// The goal store should remain empty (no goal to transition).
	_, ok := sess.getOrCreateGoalStore().Snapshot()
	if ok {
		t.Fatal("no goal should be present after update on empty store")
	}
}

func TestUpdateGoalTool_AlreadyTerminal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		initialStatus goal.Status
		updateStatus  string
		wantStatus    string
	}{
		{
			name:          "already complete",
			initialStatus: goal.StatusComplete,
			updateStatus:  "blocked",
			wantStatus:    "complete",
		},
		{
			name:          "already blocked",
			initialStatus: goal.StatusBlocked,
			updateStatus:  "complete",
			wantStatus:    "blocked",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := testGoalSession(t)
			sess.getOrCreateGoalStore().Set("seeded objective", testGoalNow())
			if !sess.getOrCreateGoalStore().SetTerminal(tc.initialStatus, "seed-reason", testGoalNow()) {
				t.Fatalf("setup: failed to set goal %v", tc.initialStatus)
			}

			noGoalSess := testGoalSession(t)
			noGoalRes := executeGoalUpdate(noGoalSess, "g-none", `{"status":"complete"}`)

			res := executeGoalUpdate(sess, "g-term", `{"status":"`+tc.updateStatus+`"}`)
			if res.IsError {
				t.Fatalf("update_goal on already terminal goal should not be IsError, got: %s", res.Output)
			}
			snap, ok := sess.getOrCreateGoalStore().Snapshot()
			if !ok || snap.Status != tc.initialStatus || snap.StopReason != "seed-reason" {
				t.Fatalf("goal store changed: %+v", snap)
			}
			assertNoGoalUpdated(t, sess)
			if len(res.ToolState) == 0 {
				t.Fatal("expected non-empty ToolState for already-terminal goal")
			}
			var state map[string]any
			if err := json.Unmarshal(res.ToolState, &state); err != nil {
				t.Fatalf("unmarshal ToolState: %v", err)
			}
			if state["status"] != tc.wantStatus {
				t.Fatalf("ToolState status = %v, want %q", state["status"], tc.wantStatus)
			}
			if state["stopReason"] != "seed-reason" {
				t.Fatalf("ToolState stopReason = %v, want seed-reason", state["stopReason"])
			}
			if res.Output == "" || res.Output == noGoalRes.Output {
				t.Fatalf("expected distinct output from no-goal fallback, got %q", res.Output)
			}
		})
	}
}

func TestUpdateGoal_VisibilityFollowsGoalConfiguration(t *testing.T) {
	t.Parallel()
	sess := testGoalSession(t)

	// Goal-less session at launch: update_goal must NOT be advertised by ToolDefinitions.
	if hasToolDef(sess.ToolDefinitions(), "update_goal") {
		t.Fatal("update_goal should not be advertised when no goal is configured")
	}
	if hasToolDef(sess.ToolDefinitions(), "update_goal") {
		t.Fatal("update_goal should not be advertised in ToolDefinitions() when no goal is configured")
	}

	// Dynamically attaching a goal via SetGoal: update_goal becomes visible.
	ctx := context.Background()
	if _, err := sess.SetGoal(ctx, "dynamic objective"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if !hasToolDef(sess.ToolDefinitions(), "update_goal") {
		t.Fatal("update_goal should be advertised after SetGoal")
	}
	if !hasToolDef(sess.ToolDefinitions(), "update_goal") {
		t.Fatal("update_goal should be advertised in ToolDefinitions() after SetGoal")
	}

	// Clearing the goal via ClearGoal: update_goal is hidden again.
	if err := sess.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
	if hasToolDef(sess.ToolDefinitions(), "update_goal") {
		t.Fatal("update_goal should not be advertised after ClearGoal")
	}
	if hasToolDef(sess.ToolDefinitions(), "update_goal") {
		t.Fatal("update_goal should not be advertised in ToolDefinitions() after ClearGoal")
	}
}
