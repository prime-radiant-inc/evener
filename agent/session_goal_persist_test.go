package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestGoalPersist_MetaPopulated verifies that Meta() includes a populated
// GoalSnapshot when a goal has been set and advanced (non-zero Iterations and
// NoProgressStreak).
func TestGoalPersist_MetaPopulated(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	store := sess.getOrCreateGoalStore()
	store.Set("refactor the world", now)
	// Advance to a progressed state so madeProgressOnce=true and Iterations=2,
	// NoProgressStreak=1.
	store.RecordContinuation(true /*progressed*/, now.Add(time.Minute))
	store.RecordContinuation(false /*progressed*/, now.Add(2*time.Minute))

	meta := sess.Meta()

	if meta.Goal == nil {
		t.Fatal("Meta().Goal must not be nil when a goal is set")
	}
	g := meta.Goal
	if g.Objective != "refactor the world" {
		t.Errorf("Objective: got %q, want %q", g.Objective, "refactor the world")
	}
	if g.Status != string(goal.StatusActive) {
		t.Errorf("Status: got %q, want %q", g.Status, goal.StatusActive)
	}
	if g.Iterations != 2 {
		t.Errorf("Iterations: got %d, want 2", g.Iterations)
	}
	if g.NoProgressStreak != 1 {
		t.Errorf("NoProgressStreak: got %d, want 1", g.NoProgressStreak)
	}
	if !g.CreatedAt.Equal(now) {
		t.Errorf("CreatedAt: got %v, want %v", g.CreatedAt, now)
	}
	if !g.UpdatedAt.Equal(now.Add(2 * time.Minute)) {
		t.Errorf("UpdatedAt: got %v, want %v", g.UpdatedAt, now.Add(2*time.Minute))
	}
}

// TestGoalPersist_NoGoalIsNil verifies that Meta().Goal is nil when no goal is set.
func TestGoalPersist_NoGoalIsNil(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	meta := sess.Meta()
	if meta.Goal != nil {
		t.Fatalf("Meta().Goal must be nil when no goal is set, got %+v", meta.Goal)
	}
}

// TestGoalPersist_RestoreRoundTrip sets a goal, extracts its snapshot via
// Meta(), restores it into a fresh store, and asserts the reconstructed
// Snapshot matches in all observable fields.
func TestGoalPersist_RestoreRoundTrip(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()

	now := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	store := sess.getOrCreateGoalStore()
	store.Set("ship the feature", now)
	store.RecordContinuation(true, now.Add(time.Minute))
	store.RecordContinuation(false, now.Add(2*time.Minute))
	store.RecordContinuation(false, now.Add(3*time.Minute))

	meta := sess.Meta()
	if meta.Goal == nil {
		t.Fatal("Meta().Goal must not be nil")
	}

	// Restore into a fresh store.
	fresh := goal.NewStore()
	g := meta.Goal
	fresh.RestoreState(goal.PersistedState{
		Objective:        g.Objective,
		Status:           g.Status,
		StopReason:       g.StopReason,
		Iterations:       g.Iterations,
		NoProgressStreak: g.NoProgressStreak,
		TurnsSinceEval:   g.TurnsSinceEval,
		CreatedAt:        g.CreatedAt,
		UpdatedAt:        g.UpdatedAt,
	})

	snap, ok := fresh.Snapshot()
	if !ok {
		t.Fatal("Restored store must have a goal")
	}
	if snap.Objective != g.Objective {
		t.Errorf("Objective: got %q, want %q", snap.Objective, g.Objective)
	}
	if string(snap.Status) != g.Status {
		t.Errorf("Status: got %q, want %q", snap.Status, g.Status)
	}
	if snap.Iterations != g.Iterations {
		t.Errorf("Iterations: got %d, want %d", snap.Iterations, g.Iterations)
	}
	if snap.NoProgressStreak != g.NoProgressStreak {
		t.Errorf("NoProgressStreak: got %d, want %d", snap.NoProgressStreak, g.NoProgressStreak)
	}
}

// TestGoalPersist_RestorePreservesStallIntervention exercises the full
// production session save and RestoreSessionFromMetaWithConfig path: a first
// stall is driven through the classifier and persisted to meta.json, the
// session is closed and restored through RestoreSessionFromMetaWithConfig, and
// a persistent stall on the next continuation blocks directly without issuing
// a second first-stall intervention.
func TestGoalPersist_RestorePreservesStallIntervention(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()

	// Session 1: drive 3 non-mutating continuations; turn 3 triggers the first
	// stall intervention (persisted to meta.json) and turn 4 completes via ask
	// or quiet pause so we can cleanly close and restore while the goal is still
	// active with StallIntervention pending.
	mainSteps1 := []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "try 1")) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "try 2")) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c3", "try 3")) },
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(rawCommunicateCall("c4", `{"content":"pausing for partner","next":"send_and_await_answer"}`))
		},
	}
	evalSteps1 := []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return goalEvalResponse(goal.ProgressStalled, "sentinel_persisted_stall_1", "try checking credentials", "missing_creds")
		},
	}
	sess1, _ := newGoalClassifierSession(t, mainSteps1, evalSteps1, withDir(workDir), withStateDir(stateDir))
	sess1.getOrCreateGoalStore().Set("persist stall across restart", time.Now())

	if _, err := sess1.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
		t.Fatalf("sess1 ProcessInputKind: %v", err)
	}
	sessID := sess1.ID()
	sess1.Close()

	meta, err := schema.LoadSessionMeta(stateDir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if meta.Goal == nil || meta.Goal.Status != string(goal.StatusActive) || meta.Goal.StallIntervention == nil {
		t.Fatalf("persisted meta.Goal = %+v, want active with StallIntervention", meta.Goal)
	}
	if meta.Goal.StallIntervention.Evidence != "sentinel_persisted_stall_1" || meta.Goal.StallIntervention.ImpedimentKey != "missing_creds" || meta.Goal.StallIntervention.Count != 1 {
		t.Fatalf("persisted StallIntervention = %+v, want sentinel_persisted_stall_1 / missing_creds / count=1", meta.Goal.StallIntervention)
	}

	// Session 2: restore via production RestoreSessionFromMetaWithConfig and
	// drive one continuation turn; the persistent second stall must block
	// immediately rather than repeating step 1.
	client2 := llm.NewClient()
	client2.Register(newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("r1", "still stuck after restart"))
		},
		func(llm.Request) llm.Response {
			t.Errorf("restored session continued instead of blocking on persistent second stall")
			return llm.Response{}
		},
	))
	evalAdapter2 := &goalEvalDispatchAdapter{
		name: "goal-eval",
		steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "sentinel_persisted_stall_2", "", "missing_creds")
			},
		},
	}
	client2.Register(evalAdapter2)
	profile2 := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
	restored, err := RestoreSessionFromMetaWithConfig(
		client2,
		profile2,
		execenv.NewLocalExecutionEnvironment(workDir),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if _, err := restored.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
		t.Fatalf("restored ProcessInputKind: %v", err)
	}
	if got := len(evalAdapter2.Requests()); got != 1 {
		t.Fatalf("restored classifier calls = %d, want 1", got)
	}
	snap := goalSnapshot(t, restored)
	if snap.Status != goal.StatusBlocked || snap.StopReason != "sentinel_persisted_stall_2" {
		t.Fatalf("restored goal = %+v, want blocked with sentinel_persisted_stall_2", snap)
	}
	meta2, err := schema.LoadSessionMeta(stateDir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta after restored block: %v", err)
	}
	if meta2.Goal == nil || meta2.Goal.Status != string(goal.StatusBlocked) || meta2.Goal.StopReason != "sentinel_persisted_stall_2" {
		t.Fatalf("persisted restored block = %+v, want blocked with sentinel_persisted_stall_2", meta2.Goal)
	}
}

// TestGoalPersist_ConfirmedChangeSurvivesCrash loads the session a second time
// from what is on disk when the change returns, without closing the first one:
// a killed daemon gets no later chance to save.
func TestGoalPersist_ConfirmedChangeSurvivesCrash(t *testing.T) {
	t.Parallel()
	set := func(objective string) func(*testing.T, *Session) {
		return func(t *testing.T, sess *Session) {
			t.Helper()
			if _, err := sess.SetGoal(context.Background(), objective); err != nil {
				t.Fatalf("SetGoal: %v", err)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		before string // the goal already on disk
		change func(*testing.T, *Session)
		want   string // "" means no goal
	}{
		{name: "set", change: set("ship it"), want: "ship it"},
		{name: "replace", before: "old objective", change: set("ship it"), want: "ship it"},
		{name: "clear", before: "old objective", change: func(t *testing.T, sess *Session) {
			t.Helper()
			if err := sess.ClearGoal(); err != nil {
				t.Fatalf("ClearGoal: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, stateDir, stop := newStateGoalSession(t)
			defer stop()
			if tc.before != "" {
				sess.getOrCreateGoalStore().Set(tc.before, time.Now())
			}
			if err := sess.autoSaveMeta(); err != nil {
				t.Fatalf("autoSaveMeta: %v", err)
			}

			tc.change(t, sess)

			meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
			if err != nil {
				t.Fatalf("LoadSessionMeta: %v", err)
			}
			c := llm.NewClient()
			c.Register(&fakeAdapter{name: "openai"})
			restored, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, t.TempDir())
			if err != nil {
				t.Fatalf("RestoreSessionFromMeta: %v", err)
			}
			defer restored.Close()
			snap, ok := restored.getOrCreateGoalStore().Snapshot()
			if ok != (tc.want != "") || snap.Objective != tc.want {
				t.Fatalf("restored goal = %+v (set=%v), want objective %q", snap, ok, tc.want)
			}
		})
	}
}

// TestGoalPersist_SavedBeforeKick reads the disk from inside the kick: the goal
// must be saved before the work it starts.
func TestGoalPersist_SavedBeforeKick(t *testing.T) {
	t.Parallel()
	sess, stateDir, stop := newStateGoalSession(t)
	defer stop()
	if err := sess.autoSaveMeta(); err != nil {
		t.Fatalf("autoSaveMeta: %v", err)
	}
	var atKick *schema.GoalSnapshot
	sess.SetKickFunc(func(string) {
		meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
		if err != nil {
			t.Errorf("LoadSessionMeta: %v", err)
		}
		atKick = meta.Goal
	})
	started, err := sess.SetGoal(context.Background(), "ship it")
	if err != nil || !started {
		t.Fatalf("SetGoal = %v, %v; want started", started, err)
	}
	if atKick == nil || atKick.Objective != "ship it" {
		t.Fatalf("goal on disk at the kick = %+v, want the new objective", atKick)
	}
}

// TestGoalPersist_FailedSaveWarns covers a change that cannot be written: it
// applies to the running session, and a warning goes out before it returns.
func TestGoalPersist_FailedSaveWarns(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{
		StateDir: stateDir,
		testOnly: testConfig{metaFS: afero.NewReadOnlyFs(afero.NewMemMapFs())},
	}))
	warned := func() bool {
		for {
			select {
			case ev := <-sess.Events():
				if _, ok := ev.Data.(events.WarningData); ok {
					return true
				}
			default:
				return false
			}
		}
	}
	for warned() {
	}
	if _, err := sess.SetGoal(context.Background(), "ship it"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if _, ok := sess.getOrCreateGoalStore().Snapshot(); !ok {
		t.Error("the goal must apply to the running session")
	}
	if !warned() {
		t.Error("an unsaved goal must raise a warning")
	}
	if err := sess.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
	if _, ok := sess.getOrCreateGoalStore().Snapshot(); ok {
		t.Error("the clear must apply to the running session")
	}
	if !warned() {
		t.Error("an unsaved clear must raise a warning")
	}
}

// newStateGoalSession builds a session whose StateDir is enabled (so maybeAutoSave
// actually persists) and returns it alongside that dir and a stop func.
func newStateGoalSession(t *testing.T) (*Session, string, func()) {
	t.Helper()
	stateDir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	stop := drainEvents(sess)
	return sess, stateDir, func() { sess.Close(); stop() }
}

// TestGoalGateBlockIsPersisted pins /par A4 for the no-progress breaker path: the
// gate flips the goal to blocked AFTER processOneInput's defer-save has already run,
// so only the gate's own maybeAutoSave can persist it. Without that save the goal
// would be saved as still-active and wrongly resume on restart.
func TestGoalGateBlockIsPersisted(t *testing.T) {
	t.Parallel()
	sess, stateDir, stop := newStateGoalSession(t)
	defer stop()
	wireGoalClassifier(sess,
		goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "stalled once", NextStep: "pivot", ImpedimentKey: "stall"},
		goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "stalled persistently", ImpedimentKey: "stall"},
	)

	store := sess.getOrCreateGoalStore()
	store.Set("do the impossible", time.Now())
	if _, ok := sess.armGoalContinuation(true, true); !ok {
		t.Fatal("first progressed continuation should keep the goal active")
	}
	for range goal.ProgressCheckNonMutatingTurns + 2 {
		_, proceed, err := sess.evaluateDueGoalProgressAtContinuationStart(context.Background(), "continue", false)
		if err != nil {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart: %v", err)
		}
		if !proceed {
			break
		}
		sess.armGoalContinuation(false, true)
	}

	meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if meta.Goal == nil || meta.Goal.Status != string(goal.StatusBlocked) {
		t.Fatalf("persisted goal = %+v, want status blocked (A4: gate block must be saved)", meta.Goal)
	}
}

// TestGoalErrorBlockIsPersisted pins /par A4 for the error path: terminateGoalOnError
// runs after the defer-save too, so its block must be persisted by its own save.
func TestGoalErrorBlockIsPersisted(t *testing.T) {
	t.Parallel()
	sess, stateDir, stop := newStateGoalSession(t)
	defer stop()

	sess.getOrCreateGoalStore().Set("ship it", time.Now())
	sess.terminateGoalOnError(context.Background(), errors.New("provider exploded"))

	meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if meta.Goal == nil || meta.Goal.Status != string(goal.StatusBlocked) {
		t.Fatalf("persisted goal = %+v, want status blocked (A4: error block must be saved)", meta.Goal)
	}
	if meta.Goal.StopReason != "provider exploded" {
		t.Fatalf("StopReason = %q, want the error text", meta.Goal.StopReason)
	}
}

// TestGoalRootShutdownLeavesGoalActive pins /par B3 (surfaced by A4): when the
// failure is the root/daemon context being torn down, terminateGoalOnError must
// leave the goal ACTIVE so it resumes on restart, not block it. Without the
// goalRootShutdown discriminator, A4's persist would write a permanent block on
// every shutdown.
func TestGoalRootShutdownLeavesGoalActive(t *testing.T) {
	t.Parallel()
	sess, _, stop := newStateGoalSession(t)
	defer stop()

	sess.getOrCreateGoalStore().Set("long task", time.Now())

	// Simulate the daemon root context shutting down: rootCtx is canceled and the
	// turn surfaces the resulting context.Canceled.
	rootCtx, cancel := context.WithCancel(context.Background())
	cancel()
	turnCtx := WithQueuedInputDrainOnInterrupt(context.Background(), rootCtx)
	sess.terminateGoalOnError(turnCtx, context.Canceled)

	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive {
		t.Fatalf("on root shutdown the goal must stay active, got %+v ok=%v", snap, ok)
	}
}

// TestGoalRestoreOnlyActive pins /par #2: RestoreSessionFromMeta reloads only an
// active goal. A complete/blocked goal is dropped — re-restoring it would re-emit
// its terminal report (the once-gate resets on load) and leave a stale chip.
func TestGoalRestoreOnlyActive(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	now := time.Now()
	metaFor := func(status string) schema.SessionMeta {
		return schema.SessionMeta{
			ID:        "resume-goal",
			ProfileID: "openai",
			Model:     "gpt-5.2",
			Config:    (SessionConfig{}).toSnapshot(),
			Goal: &schema.GoalSnapshot{
				Objective: "finish the migration",
				Status:    status,
				CreatedAt: now,
				UpdatedAt: now,
			},
		}
	}

	for _, status := range []string{string(goal.StatusComplete), string(goal.StatusBlocked)} {
		sess, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), metaFor(status), t.TempDir())
		if err != nil {
			t.Fatalf("RestoreSessionFromMeta(%s): %v", status, err)
		}
		if _, ok := sess.getOrCreateGoalStore().Snapshot(); ok {
			t.Fatalf("a %s goal must not be restored (/par #2)", status)
		}
		sess.Close()
	}

	sess, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), metaFor(string(goal.StatusActive)), t.TempDir())
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta(active): %v", err)
	}
	defer sess.Close()
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive || snap.Objective != "finish the migration" {
		t.Fatalf("active goal must be restored, got %+v ok=%v", snap, ok)
	}
}
