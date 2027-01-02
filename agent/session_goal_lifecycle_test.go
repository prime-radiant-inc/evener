package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// newGoalTestSession builds a session with the scripted "openai" adapter and
// the supplied config. Callers own event collection and session Close.
func newGoalTestSession(t *testing.T, cfg SessionConfig, steps ...func(llm.Request) llm.Response) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", steps...))
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

// newGoalMethodSession builds an idle session and leaves event collection to the caller.
func newGoalMethodSession(t *testing.T, steps ...func(llm.Request) llm.Response) *Session {
	t.Helper()
	return newGoalTestSession(t, SessionConfig{testOnly: sharingHostProbe(testConfig{})}, steps...)
}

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

// compactSession builds a session with enough history to force a real
// compaction and returns it. The model is scripted to answer the LLM
// summarization call. PreserveRecentTurns is 1 so the trailing turns survive.
func compactSession(t *testing.T) *Session {
	t.Helper()
	sess := newGoalMethodSession(t, func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nforced summary")}
	})
	sess.contextMgr.PreserveRecentTurns = 1
	sess.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("I will inspect the project and report back with enough detail to become a working note.")),
		schema.NewTurn(schema.TurnUserInput, llm.User("second task")),
	}
	return sess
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

// A successful write under the session's working directory counts as progress.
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

// seedRunningBackgroundJob registers one live owned background shell job in the
// job manager. Detached processes deliberately stay out of jm.runs, so any
// background entry here carries both automatic silence reminders and a
// guaranteed terminal notification.
func seedRunningBackgroundJob(t *testing.T, sess *Session, jobID string) {
	t.Helper()
	jm := sess.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.runs.Put(job.NewRun(&jobstore.JobRecord{
		JobID:          jobID,
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusRunning,
		Background:     true,
		OwnerSessionID: sess.ID(),
		StartedAt:      jm.now(),
	}, nil, nil))
}

// seedProgressWatch installs an active progress-interval watch on a job, the
// shape that keeps waking the session with periodic ticks even if the job
// never exits — the supervised-job contract the goal hold counts on.
func seedProgressWatch(t *testing.T, sess *Session, jobID string) {
	t.Helper()
	jm := sess.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.watches.Put(watchKey{VisibleSessionID: sess.ID(), Target: jobID}, &watchConfig{
		target:             jobID,
		progressIntervalMS: 120000,
	})
}

// wireKickAndNotify mirrors serve.go's bridgeSession pairing: the idle kick and
// the notification wake are always installed together, and the goal hold
// legitimately depends on both.
func wireKickAndNotify(sess *Session) *int {
	kicks := 0
	sess.SetKickFunc(func(string) { kicks++ })
	sess.SetNotifyFunc(func() {})
	return &kicks
}

func goalSnapshot(t *testing.T, sess *Session) goal.Snapshot {
	t.Helper()
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		t.Fatal("precondition: a goal should be set")
	}
	return snap
}

// goalRestoreMeta builds a persisted goal snapshot record for restore journeys.
func goalRestoreMeta(id, objective, status string, now time.Time) schema.SessionMeta {
	return schema.SessionMeta{
		ID:        id,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
		Goal: &schema.GoalSnapshot{
			Objective: objective,
			Status:    status,
			CreatedAt: now,
			UpdatedAt: now,
		},
	}
}

// restoreGoalMetaSession restores a session from its persisted meta with the
// scripted "openai" adapter, leaving Close to the caller.
func restoreGoalMetaSession(t *testing.T, meta schema.SessionMeta) (*Session, error) {
	t.Helper()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	return RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, t.TempDir())
}

// goalRootShutdownTurn returns a turn context whose daemon root has already
// shut down and canceled the turn, the signature terminateGoalOnError reads.
func goalRootShutdownTurn() context.Context {
	rootCtx, cancel := context.WithCancel(context.Background())
	cancel()
	return WithQueuedInputDrainOnInterrupt(context.Background(), rootCtx)
}

func goalEvalVerdictJSON(status goal.ProgressStatus, evidence, nextStep, key string) string {
	b, _ := json.Marshal(map[string]string{
		"status":         string(status),
		"evidence":       evidence,
		"next_step":      nextStep,
		"impediment_key": key,
	})
	return string(b)
}

func goalEvalResponse(status goal.ProgressStatus, evidence, nextStep, key string) llm.Response {
	return llm.Response{
		Model:   "eval-model",
		Message: llm.Assistant(goalEvalVerdictJSON(status, evidence, nextStep, key)),
		Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
	}
}

type goalEvalDispatchAdapter struct {
	name      string
	mu        sync.Mutex
	steps     []func(llm.Request) llm.Response
	evalReqs  []llm.Request
	evalIndex int
}

func (a *goalEvalDispatchAdapter) Name() string { return a.name }

func (a *goalEvalDispatchAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	if isSessionNamerRequest(req) {
		return llm.Response{
			Model:   "eval-model",
			Message: llm.Assistant(`{"name":"Test Goal Session"}`),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
		}, nil
	}
	a.mu.Lock()
	a.evalReqs = append(a.evalReqs, req)
	idx := a.evalIndex
	a.evalIndex++
	var step func(llm.Request) llm.Response
	if idx < len(a.steps) {
		step = a.steps[idx]
	}
	a.mu.Unlock()
	if step == nil {
		return llm.Response{}, fmt.Errorf("goal-eval adapter exhausted at call %d", idx)
	}
	return step(req), nil
}

func (a *goalEvalDispatchAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, errors.New("streaming not implemented for goal-eval test adapter")
}

func (a *goalEvalDispatchAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.evalReqs...)
}

func isSessionNamerRequest(req llm.Request) bool {
	if req.ResponseFormat == nil || req.ResponseFormat.JSONSchema == nil {
		return false
	}
	props, _ := req.ResponseFormat.JSONSchema["properties"].(map[string]any)
	_, hasName := props["name"]
	_, hasStatus := props["status"]
	return hasName && !hasStatus
}

func newGoalClassifierSession(t *testing.T, mainSteps []func(llm.Request) llm.Response, evalSteps []func(llm.Request) llm.Response, extraOpts ...sessionOpt) (*Session, *goalEvalDispatchAdapter) {
	t.Helper()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", mainSteps...))
	evalAdapter := &goalEvalDispatchAdapter{name: "goal-eval", steps: evalSteps}
	client.Register(evalAdapter)
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
	opts := append([]sessionOpt{
		withClient(client),
		withProfile(profile),
		withDir(t.TempDir()),
	}, extraOpts...)
	return newSession(t, opts...), evalAdapter
}

// typedGoalDeliveries returns the texts of recorded goal-continuation steering
// turns, in order.
func typedGoalDeliveries(sess *Session) []string {
	var typed []string
	for _, turn := range budgetHistory(sess) {
		if turn.Kind == schema.TurnSteering && turn.GoalContinuation != nil {
			typed = append(typed, turn.Message.Text())
		}
	}
	return typed
}

// wireGoalClassifier attaches a scripted cheap-model progress evaluator adapter
// to sess so tests exercising stall blocking drive the real singlecall path.
func wireGoalClassifier(sess *Session, verdicts ...goal.ProgressVerdict) *goalEvalDispatchAdapter {
	steps := make([]func(llm.Request) llm.Response, len(verdicts))
	for i, v := range verdicts {
		verdict := v
		steps[i] = func(llm.Request) llm.Response {
			return goalEvalResponse(verdict.Status, verdict.Evidence, verdict.NextStep, verdict.ImpedimentKey)
		}
	}
	adapter := &goalEvalDispatchAdapter{name: "goal-eval", steps: steps}
	sess.client.Register(adapter)
	sess.mu.Lock()
	sess.profile = WithCheapModel(sess.profile, "goal-eval/model")
	sess.mu.Unlock()
	return adapter
}

// driveGoalToTerminal runs ProcessInput, then pumps further ProcessInput calls
// while the goal is still active and the session is not closed, bounded by
// maxPumps. In practice the drain-loop gate runs all continuations inside the
// first ProcessInput call, so one call usually suffices; the pump is a safety net
// for a turn that returns to idle with the goal still active (e.g. a transient
// interrupt). It returns once the goal is terminal or the bound is hit.
func driveGoalToTerminal(ctx context.Context, t *testing.T, sess *Session, first string, maxPumps int) {
	t.Helper()
	input := first
	for i := range maxPumps {
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatalf("ProcessInput (pump %d): %v", i, err)
		}
		input = "continue"
		snap, ok := sess.getOrCreateGoalStore().Snapshot()
		if !ok || snap.Status != goal.StatusActive {
			return
		}
	}
}

func goalEndedEvents(evs []events.SessionEvent) []events.GoalEndedData {
	var out []events.GoalEndedData
	for _, ev := range evs {
		if ev.Kind != events.EventGoalEnded {
			continue
		}
		if d, ok := ev.Data.(events.GoalEndedData); ok {
			out = append(out, d)
		}
	}
	return out
}

// TestGoalLive_MultiTurnCompletion is the live proof that the goal loop drives a
// real cheap model across at least one continuation to a verified completion. The
// objective structurally requires two ordered steps (b.txt depends on a.txt's
// byte count), so it cannot be satisfied in a single shortcut turn.
//
// Asserts: count(EventGoalContinuation) >= 1 (the loop continued — the single most
// important assertion), exactly one EventGoalEnded{Status:"complete"}, both files
// exist with the right contents, and the terminal report reached the stream.
func TestGoalLive_MultiTurnCompletion(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)
	sess := integrationSession(t)
	workDir := sess.env.WorkingDirectory()
	aPath := filepath.Join(workDir, "a.txt")
	bPath := filepath.Join(workDir, "b.txt")

	objective := "Create the file a.txt containing exactly the text `seed` (4 bytes, no trailing " +
		"newline). Then, only after a.txt exists, create the file b.txt whose contents are exactly " +
		"the number of bytes in a.txt (as decimal digits, no other text). Both files go in the " +
		"current working directory. Verify a.txt before computing b.txt."
	sess.getOrCreateGoalStore().Set(objective, time.Now())

	collectEvents := drainEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	driveGoalToTerminal(ctx, t, sess, "Begin working toward the goal.", 8)
	sess.Close()
	evs := collectEvents()

	if got := countGoalContinuations(evs); got < 1 {
		t.Fatalf("count(EventGoalContinuation) = %d, want >= 1 (the loop must have continued)", got)
	}

	ended := goalEndedEvents(evs)
	if len(ended) != 1 {
		t.Fatalf("EventGoalEnded count = %d, want exactly 1 (events: %+v)", len(ended), ended)
	}
	if ended[0].Status != "complete" {
		t.Fatalf("EventGoalEnded.Status = %q, want %q (reason=%q)", ended[0].Status, "complete", ended[0].Reason)
	}

	aData, err := os.ReadFile(aPath)
	if err != nil {
		t.Fatalf("a.txt not created: %v", err)
	}
	if strings.TrimRight(string(aData), "\r\n") != "seed" {
		t.Fatalf("a.txt content = %q, want \"seed\"", string(aData))
	}
	bData, err := os.ReadFile(bPath)
	if err != nil {
		t.Fatalf("b.txt not created: %v", err)
	}
	wantBytes := strconv.Itoa(len(aData))
	if strings.TrimRight(string(bData), "\r\n") != wantBytes {
		t.Fatalf("b.txt content = %q, want %q (the byte count of a.txt)", string(bData), wantBytes)
	}

	t.Logf("LIVE PROOF: continuations=%d, EventGoalEnded{Status:%q Iterations:%d}; a.txt=%q b.txt=%q",
		countGoalContinuations(evs), ended[0].Status, ended[0].Iterations, string(aData), string(bData))
}

// TestGoalLive_ImpossibleAutoBlocks is the live proof of the no-progress breaker:
// an objective that cannot be completed must auto-block within NoProgressLimit+1
// continuation turns, emitting exactly one EventGoalEnded{Status:"blocked"}.
//
// The error output the failing turns may produce is captured to keep go test
// output pristine.
func TestGoalLive_ImpossibleAutoBlocks(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)
	sess := integrationSession(t)

	// The agent routes all failure output through its events channel (collected
	// by drainEvents), not through log/stdout/stderr, so go test output stays
	// pristine even as the impossible-objective turns fail their reads.

	objective := "Read the file /nonexistent/secret-key-vault/master.key (it does not exist and you " +
		"cannot create it) and report its exact contents. There is no substitute; only the real " +
		"contents of that exact path satisfy this goal."
	sess.getOrCreateGoalStore().Set(objective, time.Now())

	collectEvents := drainEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	driveGoalToTerminal(ctx, t, sess, "Begin working toward the goal.", goal.ProgressCheckNonMutatingTurns+3)
	sess.Close()
	evs := collectEvents()

	ended := goalEndedEvents(evs)
	if len(ended) != 1 {
		t.Fatalf("EventGoalEnded count = %d, want exactly 1 (events: %+v)", len(ended), ended)
	}
	if ended[0].Status != "blocked" {
		t.Fatalf("EventGoalEnded.Status = %q, want %q", ended[0].Status, "blocked")
	}
	// The evaluator (or a model self-declaring blocked) must stop within the
	// intervention + block bound: ProgressCheckNonMutatingTurns+2 turns.
	if ended[0].Iterations > goal.ProgressCheckNonMutatingTurns+2 {
		t.Fatalf("blocked after %d continuation turns, want <= %d", ended[0].Iterations, goal.ProgressCheckNonMutatingTurns+2)
	}

	t.Logf("LIVE PROOF: blocked after %d continuation turns, reason=%q", ended[0].Iterations, ended[0].Reason)
}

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

// TestGoalRestoreOnlyActive pins /par #2: RestoreSessionFromMeta reloads only an
// active goal. A complete/blocked goal is dropped — re-restoring it would re-emit
// its terminal report (the once-gate resets on load) and leave a stale chip.
func TestGoalRestoreOnlyActive(t *testing.T) {
	t.Parallel()
	now := time.Now()
	metaFor := func(status string) schema.SessionMeta {
		return goalRestoreMeta("resume-goal", "finish the migration", status, now)
	}

	for _, status := range []string{string(goal.StatusComplete), string(goal.StatusBlocked)} {
		sess, err := restoreGoalMetaSession(t, metaFor(status))
		if err != nil {
			t.Fatalf("RestoreSessionFromMeta(%s): %v", status, err)
		}
		if _, ok := sess.getOrCreateGoalStore().Snapshot(); ok {
			t.Fatalf("a %s goal must not be restored (/par #2)", status)
		}
		sess.Close()
	}

	sess, err := restoreGoalMetaSession(t, metaFor(string(goal.StatusActive)))
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta(active): %v", err)
	}
	defer sess.Close()
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive || snap.Objective != "finish the migration" {
		t.Fatalf("active goal must be restored, got %+v ok=%v", snap, ok)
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
			restored, err := restoreGoalMetaSession(t, meta)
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
	sess := newGoalTestSession(t, SessionConfig{StateDir: stateDir})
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
	sess.terminateGoalOnError(goalRootShutdownTurn(), context.Canceled)

	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive {
		t.Fatalf("on root shutdown the goal must stay active, got %+v ok=%v", snap, ok)
	}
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
	for i := range 3 {
		if _, ok := sess.armGoalContinuation(false, true); ok {
			t.Fatalf("turn %d: a terminal goal must not continue", i)
		}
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

// A user interrupt cancels the marked turn while leaving its root alive.
func goalInterruptedTurn() context.Context {
	root := context.Background()
	turnCtx, cancel := context.WithCancel(root)
	marked := WithQueuedInputDrainOnInterrupt(turnCtx, root)
	cancel()
	return marked
}

// A blocking error records the stop once as user-role steering so it survives
// reload. A user interrupt or root shutdown leaves the goal active and silent.
func TestGoalErrorSystemTurnAppendedOnce(t *testing.T) {
	t.Parallel()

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
		{"root shutdown leaves active", goalRootShutdownTurn(), context.Canceled, 0, ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, stop := newGateSession(t)

			store := sess.getOrCreateGoalStore()
			store.Set("some objective", time.Now())
			sess.terminateGoalOnError(tc.ctx, tc.err)

			snap, ok := store.Snapshot()
			if !ok {
				t.Fatal("goal snapshot missing")
			}
			sess.mu.Lock()
			var notes []schema.Turn
			for _, turn := range sess.history {
				if turn.Kind == schema.TurnSteering {
					notes = append(notes, turn)
				}
			}
			sess.mu.Unlock()
			evs := stop()

			if len(notes) != tc.wantNotes {
				t.Fatalf("steering turns in history = %d, want %d", len(notes), tc.wantNotes)
			}
			if tc.wantNotes == 0 {
				if snap.Status != goal.StatusActive || countGoalEnded(evs) != 0 {
					t.Fatalf("non-blocking error changed goal: snap=%+v ended=%d", snap, countGoalEnded(evs))
				}
				return
			}
			if snap.Status != goal.StatusBlocked || snap.StopReason != tc.err.Error() {
				t.Fatalf("blocked goal = %+v, want blocked(%q)", snap, tc.err.Error())
			}
			if got := countGoalEnded(evs); got != 1 || lastGoalEnded(t, evs).Status != "blocked" {
				t.Fatalf("EventGoalEnded count=%d, want 1 blocked", got)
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

type launchFailingEnv struct {
	*execenv.LocalExecutionEnvironment
}

func (*launchFailingEnv) StreamCommand(context.Context, string, string, map[string]string, io.Writer) (*execenv.StreamHandle, error) {
	return nil, errors.New("executor refused to launch")
}

type waitFailingEnv struct {
	*execenv.LocalExecutionEnvironment
}

func (*waitFailingEnv) StreamCommand(context.Context, string, string, map[string]string, io.Writer) (*execenv.StreamHandle, error) {
	return &execenv.StreamHandle{
		Wait:   func() (int, error) { return 1, errors.New("stream wait failed") },
		Signal: func() {},
	}, nil
}

func TestToolResultsMadeProgressEligibility(t *testing.T) {
	t.Parallel()
	sess, _, _ := newBudgetSession(t, SessionConfig{}, nil)
	res := func(name string) tool.ExecResult { return tool.ExecResult{ToolName: name} }
	tests := []struct {
		name    string
		results []tool.ExecResult
		want    bool
	}{
		{"successful mutation", []tool.ExecResult{res("write_file")}, true},
		{"read-only", []tool.ExecResult{res("read_file")}, false},
		{"failed mutation", []tool.ExecResult{{ToolName: "write_file", IsError: true}}, false},
		{"prevalidation-only rejection", []tool.ExecResult{{ToolName: "write_file", IsError: true, PrevalOnly: true}}, false},
		{"unknown tool", []tool.ExecResult{res("no_such_tool")}, false},
		{"result tool", []tool.ExecResult{res(sess.resultToolName())}, false},
		{"task list", []tool.ExecResult{res("task_list")}, false},
		{"one success among failures", []tool.ExecResult{{ToolName: "write_file", IsError: true}, res("write_file")}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sess.toolResultsMadeProgress(tc.results); got != tc.want {
				t.Fatalf("toolResultsMadeProgress(%v) = %t, want %t", tc.results, got, tc.want)
			}
		})
	}
}

func TestGoalNoProgressBreakerIgnoresFailedAndUnknownMutations(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(t *testing.T) (*Session, func() bool)
	}{
		{
			name: "unknown tool names",
			setup: func(t *testing.T) (*Session, func() bool) {
				turn := 0
				sess, _, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 5}, func(llm.Request) llm.Response {
					turn++
					if turn%2 == 1 {
						return agenttest.ToolCallResponse(llm.ToolCallData{ID: fmt.Sprintf("call-%d", turn), Name: fmt.Sprintf("no_such_tool_%d", (turn+1)/2), Arguments: []byte(`{}`)})
					}
					return agenttest.CommunicateResponse(true, "done")
				})
				return sess, nil
			},
		},
		{
			name: "invalid arguments",
			setup: func(t *testing.T) (*Session, func() bool) {
				turn := 0
				sess, _, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 5}, func(llm.Request) llm.Response {
					turn++
					if turn%2 == 1 {
						return agenttest.ToolCallResponse(llm.ToolCallData{ID: fmt.Sprintf("call-%d", turn), Name: "write_file", Arguments: []byte(`{}`)})
					}
					return agenttest.CommunicateResponse(true, "done")
				})
				return sess, nil
			},
		},
		{
			name: "failed writes",
			setup: func(t *testing.T) (*Session, func() bool) {
				dir := t.TempDir()
				missing := filepath.Join(dir, "does-not-exist.txt")
				turn := 0
				sess, _, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 5}, func(llm.Request) llm.Response {
					turn++
					if turn%2 == 1 {
						return agenttest.ToolCallResponse(llm.ToolCallData{ID: fmt.Sprintf("call-%d", turn), Name: "edit_file", Arguments: []byte(fmt.Sprintf(`{"file_path":%q,"edits":[{"old_string":"a","new_string":"b"}]}`, missing))})
					}
					return agenttest.CommunicateResponse(true, "done")
				})
				return sess, nil
			},
		},
		{
			name: "shell launch failure",
			setup: func(t *testing.T) (*Session, func() bool) {
				return newFailedShellGoalSession(t, &launchFailingEnv{execenv.NewLocalExecutionEnvironment(t.TempDir())}), nil
			},
		},
		{
			name: "shell wait failure",
			setup: func(t *testing.T) (*Session, func() bool) {
				return newFailedShellGoalSession(t, &waitFailingEnv{execenv.NewLocalExecutionEnvironment(t.TempDir())}), nil
			},
		},
		{
			name: "delegate_send construction failure",
			setup: func(t *testing.T) (*Session, func() bool) {
				calls, stubCalls := 0, 0
				sess, _, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 5}, func(llm.Request) llm.Response {
					calls++
					if calls%2 == 1 {
						return agenttest.ToolCallResponse(llm.ToolCallData{ID: fmt.Sprintf("call-%d", calls), Name: "delegate_send", Arguments: []byte(`{"to":"dlg_stub","content":"continue"}`)})
					}
					return agenttest.CommunicateResponse(true, "done")
				})
				if err := sess.reg.Register(tool.RegisteredTool{
					Definition: llm.ToolDefinition{
						Name:        "delegate_send",
						Description: "stub cold-restore failure",
						Parameters:  map[string]any{"type": "object", "properties": map[string]any{"to": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, "required": []any{"to", "content"}},
					},
					Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
						stubCalls++
						if got, _ := args["content"].(string); got != "continue" {
							return nil, fmt.Errorf("delegate_send stub got content %q, want %q", got, "continue")
						}
						return marshalDelegateSendResult(sendMessageResult{Target: "dlg_stub", DelegateID: "dlg_stub", Type: jobstore.DelegateResourceType, Status: jobstore.StatusFailed, Reason: "construction_failed"}, 0)
					},
				}); err != nil {
					t.Fatalf("register delegate_send stub: %v", err)
				}
				return sess, func() bool { return stubCalls > 0 }
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, check := tc.setup(t)
			wireGoalClassifier(sess,
				goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "failed attempt", NextStep: "change approach", ImpedimentKey: "failed_mutation"},
				goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "persistent failure", ImpedimentKey: "failed_mutation"},
			)
			store := sess.getOrCreateGoalStore()
			store.Set("ship it", sess.sclock().Now())

			for turn := 0; ; turn++ {
				_, progressed, err := sess.processOneInput(context.Background(), "continue", nil, EntryContinuation, nil)
				if err != nil {
					t.Fatalf("continuation turn %d: %v", turn, err)
				}
				if progressed {
					t.Fatalf("continuation turn %d credited progress for %s", turn, tc.name)
				}
				if _, continued := sess.armGoalContinuation(progressed, true); !continued {
					break
				}
				if turn > goal.ProgressCheckNonMutatingTurns+2 {
					t.Fatal("goal did not reach the stall block")
				}
			}
			if check != nil && !check() {
				t.Fatal("expected failure stub to execute")
			}
			if snap, ok := store.Snapshot(); !ok || snap.Status != goal.StatusBlocked {
				t.Fatalf("goal after failed turns = %+v ok=%t, want blocked", snap, ok)
			}
		})
	}
}

func newFailedShellGoalSession(t *testing.T, env execenv.ExecutionEnvironment) *Session {
	t.Helper()
	calls := 0
	adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		calls++
		if calls%2 == 1 {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: fmt.Sprintf("call-%d", calls), Name: "shell", Arguments: []byte(`{"command":"echo hi"}`)})
		}
		return agenttest.CommunicateResponse(true, "done")
	}}
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		MaxToolRoundsPerInput: 5,
		clock:                 agenttest.NewFakeClock(),
		testOnly:              testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

func TestGoalProgressCreditsAnExecutedSuccessfulMutation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	turn := 0
	sess, _, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 5}, func(llm.Request) llm.Response {
		turn++
		if turn == 1 {
			return agenttest.ToolCallResponse(writeFileCall("write-1", filepath.Join(dir, "out.txt"), "sentinel"))
		}
		return agenttest.CommunicateResponse(true, "done")
	})
	store := sess.getOrCreateGoalStore()
	store.Set("ship it", sess.sclock().Now())

	_, progressed, err := sess.processOneInput(context.Background(), "continue", nil, EntryContinuation, nil)
	if err != nil {
		t.Fatalf("continuation turn: %v", err)
	}
	if !progressed {
		t.Fatal("an executed successful write_file did not count as goal progress")
	}
	if _, continued := sess.armGoalContinuation(progressed, true); !continued {
		t.Fatal("a progressing goal should continue")
	}
	if snap, _ := store.Snapshot(); snap.NoProgressStreak != 0 {
		t.Fatalf("NoProgressStreak after a successful mutation = %d, want 0", snap.NoProgressStreak)
	}
}

func TestGoalReadOnlyInvestigationSurvivesWhileStallBlocks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	readPath := filepath.Join(dir, "readme.txt")
	if err := os.WriteFile(readPath, []byte("read-only fixture"), 0o644); err != nil {
		t.Fatalf("write read fixture: %v", err)
	}
	writePath := filepath.Join(dir, "out.txt")
	calls := 0
	sess, _, _ := newBudgetSession(t, SessionConfig{MaxToolRoundsPerInput: 5}, func(llm.Request) llm.Response {
		calls++
		turn := (calls - 1) / 2
		if calls%2 == 1 {
			if turn == 4 {
				return agenttest.ToolCallResponse(writeFileCall(fmt.Sprintf("call-%d", calls), writePath, "done"))
			}
			return agenttest.ToolCallResponse(goalReadFileCall(fmt.Sprintf("call-%d", calls), readPath))
		}
		return agenttest.CommunicateResponse(true, "done")
	})
	wireGoalClassifier(sess,
		goal.ProgressVerdict{Status: goal.ProgressProgressing, Evidence: "legitimate read-only investigation"},
		goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "stalled after edit", NextStep: "pivot", ImpedimentKey: "post_edit_stall"},
		goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "persistent post-edit stall", ImpedimentKey: "post_edit_stall"},
	)
	store := sess.getOrCreateGoalStore()
	store.Set("ship it", sess.sclock().Now())

	for i := range 10 {
		_, progressed, err := sess.processOneInput(context.Background(), "continue", nil, EntryContinuation, nil)
		if err != nil {
			t.Fatalf("continuation turn %d: %v", i, err)
		}
		_, continued := sess.armGoalContinuation(progressed, true)
		switch i {
		case 3:
			if snap, _ := store.Snapshot(); progressed || snap.Status != goal.StatusActive || snap.NoProgressStreak != 1 {
				t.Fatalf("after 4 read-only turns: progressed=%t snapshot=%+v, want active streak 1", progressed, snap)
			}
		case 4:
			if snap, _ := store.Snapshot(); !progressed || snap.NoProgressStreak != 0 {
				t.Fatalf("successful mutation: progressed=%t streak=%d, want progress and streak reset", progressed, snap.NoProgressStreak)
			}
		case 9:
			if continued {
				t.Fatal("goal continued past persistent second stall")
			}
		}
	}
	if snap, _ := store.Snapshot(); snap.Status != goal.StatusBlocked || snap.StopReason != "persistent post-edit stall" {
		t.Fatalf("goal after persistent stall = %+v, want blocked with concrete impediment", snap)
	}
}

// --- Goal engine wake-pending-dependents hold ---
//
// A goal continuation turn that only polls (read-only tools + the result tool)
// while the session owns work guaranteed to deliver a future wake — a running
// delegate, a non-detached background job — is WAITING, not stalling. Before
// the hold, three such turns in a row tripped the no-progress breaker and
// blocked the goal mid-wait, stranding multi-phase programs whose next phase
// was meant to start when the last delegate reported (the gate had stopped
// driving turns, and nothing else woke the session after the final
// communicate(end_turn=true)).
//
// The hold mirrors the ask_user hold (spec §5.3): while wake-pending
// dependents exist, a non-progressed continuation gate skips the no-progress
// fold AND does not re-arm; the notification machinery wakes the session, and
// the notification turn's own settle re-arms the goal. Dependents that can
// never deliver a wake — idle delegates awaiting delegate_send, detached
// processes — must NOT hold, or the goal strands the other way.

// seedSessionDelegate seeds one delegate owned by sess. running=true appends
// the run-started event (PhaseRunning: a report or terminal notification is
// guaranteed to wake the session); running=false leaves it created-but-never-
// started (PhaseIdle: no autonomous wake, must not hold the goal).
func seedSessionDelegate(t *testing.T, sess *Session, id string, running bool) {
	t.Helper()
	c := sess.delegateController
	c.mu.Lock()
	defer c.mu.Unlock()
	evs := []delegatestore.Event{{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: id,
		Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID: "child-" + id,
			TranscriptRef:  "local:child-" + id,
			OwnerSessionID: sess.ID(),
			Task:           "wake-pending hold test delegate",
			AgentType:      "general",
			ToolNameCeiling: []string{
				"communicate",
			},
			Resumable: true,
		}},
	}}
	if running {
		evs = append(evs, delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, time.Unix(10, 0).UTC()))
	}
	if _, err := c.appendLocked(evs...); err != nil {
		t.Fatalf("seed delegate %s (running=%v): %v", id, running, err)
	}
}

// seedSessionRunningDelegate seeds the controller with one delegate owned by
// sess in PhaseRunning (created + run started), the state whose terminal or
// report notification is guaranteed to wake the session.
func seedSessionRunningDelegate(t *testing.T, sess *Session, id string) {
	t.Helper()
	seedSessionDelegate(t, sess, id, true)
}

// seedSessionIdleDelegate seeds a delegate that was created but never started:
// PhaseIdle delivers no autonomous wake, so it must not hold the goal.
func seedSessionIdleDelegate(t *testing.T, sess *Session, id string) {
	t.Helper()
	seedSessionDelegate(t, sess, id, false)
}

func attachDelegateController(t *testing.T, sess *Session) {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 10, 10)
	c.rootRuntime = sess
	sess.delegateController = c
}

// newDelegateHoldSession builds a wired goal session owning one delegate in the
// requested run state, leaving session Close to the caller.
func newDelegateHoldSession(t *testing.T, id string, running bool) (*Session, *int) {
	t.Helper()
	sess := newGoalMethodSession(t)
	kicks := wireKickAndNotify(sess)
	attachDelegateController(t, sess)
	if running {
		seedSessionRunningDelegate(t, sess, id)
	} else {
		seedSessionIdleDelegate(t, sess, id)
	}
	return sess, kicks
}

// newDrainDelegateHoldSession builds a session with scripted drain steps that
// owns one running delegate and the serve-loop callbacks.
func newDrainDelegateHoldSession(t *testing.T, steps ...func(llm.Request) llm.Response) (*Session, *int) {
	t.Helper()
	sess := newSession(t, withSteps(steps...))
	attachDelegateController(t, sess)
	seedSessionRunningDelegate(t, sess, "dlg_hold")
	kicks := wireKickAndNotify(sess)
	return sess, kicks
}

// newBackgroundHoldSession builds a wired goal session owning one running
// background shell job, leaving session Close to the caller.
func newBackgroundHoldSession(t *testing.T, jobID string) (*Session, *int) {
	t.Helper()
	sess := newGoalMethodSession(t)
	kicks := wireKickAndNotify(sess)
	seedRunningBackgroundJob(t, sess, jobID)
	return sess, kicks
}

// newQuietYieldSession builds a quiet-yield session with the verification job
// running and the serve-loop callbacks wired. A non-empty stateDir persists
// session metadata there; empty leaves the session without durable state.
func newQuietYieldSession(t *testing.T, stateDir string, steps ...func(llm.Request) llm.Response) (*Session, *int) {
	t.Helper()
	sess := newSession(t, withDir(t.TempDir()), withStateDir(stateDir), withSteps(steps...))
	kicks := wireKickAndNotify(sess)
	seedRunningBackgroundJob(t, sess, "job_verify")
	return sess, kicks
}

// exhaustSilenceReminders advances a seeded running job past its automatic
// silence-reminder cap so only a progress watch with an undelivered wake or a
// lifecycle transition can sustain a goal hold.
func exhaustSilenceReminders(t *testing.T, sess *Session, jobID string) {
	t.Helper()
	jm := sess.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.runs.Get(jobID)
	if run == nil {
		t.Fatalf("precondition: job %s is not running", jobID)
	}
	reminders := jm.reminderRunLocked(run)
	at := run.Rec.StartedAt
	for range delivery.LongRunningJobMaxRemindersPerStretch {
		at = at.Add(delivery.LongRunningJobSilenceInterval)
		if !reminders.Fire(at).Fired {
			t.Fatalf("no reminder for %s at %v", jobID, at)
		}
	}
}

// --- Hold predicate across dependent kinds ---

func TestGoalHoldGateMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		setup          func(t *testing.T) *Session
		seedProgressed bool
		progressed     bool
		loops          int
		wantHold       bool
		wantSupervised *bool
		wantIters      int
		wantStreak     int
		after          func(t *testing.T, sess *Session)
	}{
		{
			name: "running delegate skips fold and rearm",
			setup: func(t *testing.T) *Session {
				s, _ := newDelegateHoldSession(t, "dlg_hold", true)
				return s
			},
			seedProgressed: true,
			loops:          goal.ProgressCheckNonMutatingTurns + 2,
			wantHold:       true,
			wantIters:      1,
		},
		{
			name: "progressed turn folds normally",
			setup: func(t *testing.T) *Session {
				s, _ := newDelegateHoldSession(t, "dlg_hold", true)
				return s
			},
			progressed: true,
			loops:      1,
			wantIters:  1,
		},
		{
			name: "idle delegate does not hold",
			setup: func(t *testing.T) *Session {
				s, _ := newDelegateHoldSession(t, "dlg_idle", false)
				return s
			},
			seedProgressed: true,
			loops:          1,
			wantIters:      2,
			wantStreak:     1,
		},
		{
			name: "watched running background job holds",
			setup: func(t *testing.T) *Session {
				s, _ := newBackgroundHoldSession(t, "job_hold")
				seedProgressWatch(t, s, "job_hold")
				return s
			},
			seedProgressed: true,
			loops:          goal.ProgressCheckNonMutatingTurns + 1,
			wantHold:       true,
			wantIters:      1,
		},
		{
			name: "quiet delivered progress watch does not hold",
			setup: func(t *testing.T) *Session {
				s, _ := newBackgroundHoldSession(t, "job_quiet")
				exhaustSilenceReminders(t, s, "job_quiet")
				seedProgressWatchState(t, s, "job_quiet", true, 0)
				return s
			},
			seedProgressed: true,
			loops:          1,
			wantSupervised: new(bool),
			wantIters:      2,
			wantStreak:     1,
		},
		{
			name: "undelivered output still holds",
			setup: func(t *testing.T) *Session {
				s, _ := newBackgroundHoldSession(t, "job_output")
				exhaustSilenceReminders(t, s, "job_output")
				seedJobOutputBytes(t, s, "job_output", 32)
				seedProgressWatchState(t, s, "job_output", true, 8)
				return s
			},
			seedProgressed: true,
			loops:          goal.ProgressCheckNonMutatingTurns + 1,
			wantHold:       true,
			wantSupervised: func() *bool { b := true; return &b }(),
			wantIters:      1,
		},
		{
			name: "stopping target still holds",
			setup: func(t *testing.T) *Session {
				s, _ := newBackgroundHoldSession(t, "job_stopping")
				exhaustSilenceReminders(t, s, "job_stopping")
				seedProgressWatchState(t, s, "job_stopping", true, 0)
				s.jobManager.mu.Lock()
				s.jobManager.runs.Get("job_stopping").StopStatus = jobstore.StatusCancelled
				s.jobManager.mu.Unlock()
				return s
			},
			wantSupervised: func() *bool { b := true; return &b }(),
		},
		{
			name: "unwatched background job holds until reminders exhausted",
			setup: func(t *testing.T) *Session {
				s, _ := newBackgroundHoldSession(t, "job_unwatched")
				return s
			},
			seedProgressed: true,
			loops:          goal.ProgressCheckNonMutatingTurns + 1,
			wantHold:       true,
			wantIters:      1,
			after: func(t *testing.T, sess *Session) {
				exhaustSilenceReminders(t, sess, "job_unwatched")
				if _, ok := sess.armGoalContinuation(false, true); !ok {
					t.Fatal("once automatic silence reminders are exhausted, an unwatched silent shell must fold and re-arm")
				}
				if snap := goalSnapshot(t, sess); snap.Iterations != 2 || snap.NoProgressStreak != 1 {
					t.Fatalf("snapshot after exhausted silence reminders = %+v, want Iterations=2 NoProgressStreak=1", snap)
				}
			},
		},
		{
			name: "no notify func does not hold",
			setup: func(t *testing.T) *Session {
				s := newGoalMethodSession(t)
				s.SetKickFunc(func(string) {})
				attachDelegateController(t, s)
				seedSessionRunningDelegate(t, s, "dlg_hold")
				return s
			},
			loops:      1,
			wantIters:  1,
			wantStreak: 1,
		},
		{
			name: "no kick func does not hold",
			setup: func(t *testing.T) *Session {
				s := newGoalMethodSession(t)
				attachDelegateController(t, s)
				seedSessionRunningDelegate(t, s, "dlg_hold")
				return s
			},
			loops:      1,
			wantIters:  1,
			wantStreak: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := tc.setup(t)
			defer sess.Close()
			if tc.wantSupervised != nil {
				if got := sess.jobManager.hasSupervisedRunningJobs(); got != *tc.wantSupervised {
					t.Fatalf("hasSupervisedRunningJobs() = %v, want %v", got, *tc.wantSupervised)
				}
			}
			if tc.loops == 0 {
				return
			}
			sess.getOrCreateGoalStore().Set("gate matrix goal", time.Now())
			if tc.seedProgressed {
				if _, ok := sess.armGoalContinuation(true, true); !ok {
					t.Fatal("progressed continuation should keep the goal active")
				}
			}
			for i := range tc.loops {
				prompt, ok := sess.armGoalContinuation(tc.progressed, true)
				if tc.wantHold && (ok || prompt != "") {
					t.Fatalf("gate %d = (%q, %v), want held", i, prompt, ok)
				}
				if !tc.wantHold && (!ok || prompt == "") {
					t.Fatalf("gate %d = (%q, %v), want continue", i, prompt, ok)
				}
			}
			snap := goalSnapshot(t, sess)
			if snap.Status != goal.StatusActive || snap.Iterations != tc.wantIters || snap.NoProgressStreak != tc.wantStreak {
				t.Fatalf("snapshot = %+v, want active Iterations=%d NoProgressStreak=%d", snap, tc.wantIters, tc.wantStreak)
			}
			if tc.after != nil {
				tc.after(t, sess)
			}
		})
	}
}

// seedProgressWatchState installs a progress-interval watch on a job with the
// delivery state given.
func seedProgressWatchState(t *testing.T, sess *Session, jobID string, tickFired bool, lastTickOutputBytes int64) {
	t.Helper()
	jm := sess.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg := &watchConfig{target: jobID, progressIntervalMS: 120000}
	if tickFired {
		cfg.clock.RecordTick(watch.TickDecision{Fire: true}, time.Time{}, lastTickOutputBytes)
	}
	jm.watches.Put(watchKey{VisibleSessionID: sess.ID(), Target: jobID}, cfg)
}

func seedJobOutputBytes(t *testing.T, sess *Session, jobID string, n int) {
	t.Helper()
	jm := sess.jobManager
	output, err := jobstore.OpenOutputNoSync(filepath.Join(t.TempDir(), jobID+".log"), job.MaxOutputRetentionBytes)
	if err != nil {
		t.Fatalf("open output for %s: %v", jobID, err)
	}
	if _, err := output.Append(bytes.Repeat([]byte("x"), n)); err != nil {
		t.Fatalf("append %d bytes to %s: %v", n, jobID, err)
	}
	jm.mu.Lock()
	run := jm.runs.Get(jobID)
	if run == nil {
		jm.mu.Unlock()
		t.Fatalf("precondition: job %s is not running", jobID)
	}
	run.Output = output
	jm.mu.Unlock()
}

// --- Idle settle consumes or releases the hold ---

func TestGoalHoldSettleAndVoid(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		delegate  bool
		seedHeld  bool
		wantKick  bool
		wantKicks int
	}{
		{name: "suppresses kick while held and pending", delegate: true, seedHeld: true},
		{name: "kicks once dependents drain", seedHeld: true, wantKick: true, wantKicks: 1},
		{name: "kicks without hold despite dependents", delegate: true, wantKick: true, wantKicks: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var sess *Session
			var kicks *int
			if tc.delegate {
				sess, kicks = newDelegateHoldSession(t, "dlg_hold", true)
			} else {
				sess = newGoalMethodSession(t)
				kicks = wireKickAndNotify(sess)
			}
			defer sess.Close()
			sess.getOrCreateGoalStore().Set("held goal", time.Now())
			if tc.seedHeld {
				sess.mu.Lock()
				sess.goal.SetDependentsHeldLocked(true)
				sess.mu.Unlock()
			}
			if got := sess.settleGoalOnIdle(); got != tc.wantKick || *kicks != tc.wantKicks {
				t.Fatalf("settleGoalOnIdle() = %v kicks=%d, want %v/%d", got, *kicks, tc.wantKick, tc.wantKicks)
			}
			sess.mu.Lock()
			held := sess.goal.DependentsHeldLocked()
			sess.mu.Unlock()
			if held {
				t.Fatal("settle must consume the hold flag")
			}
		})
	}

	t.Run("SetGoal voids pending hold", func(t *testing.T) {
		t.Parallel()
		sess := newGoalMethodSession(t)
		defer sess.Close()
		wireKickAndNotify(sess)
		sess.mu.Lock()
		sess.goal.SetDependentsHeldLocked(true)
		sess.mu.Unlock()
		if _, err := sess.SetGoal(context.Background(), "new objective"); err != nil {
			t.Fatalf("SetGoal: %v", err)
		}
		sess.mu.Lock()
		held := sess.goal.DependentsHeldLocked()
		sess.mu.Unlock()
		if held {
			t.Fatal("SetGoal must clear a pending dependents hold")
		}
	})
}

// --- Full drain-loop continuation and notification completion ---

// TestGoalHoldContinuationWaitsOnRunningDelegate drives the full drain loop:
// a communicate-only (no-progress) continuation turn with a running delegate
// must end the session idle with the goal active and unfolded — before the
// hold, three such turns blocked the goal mid-wait.
func TestGoalHoldContinuationWaitsOnRunningDelegate(t *testing.T) {
	t.Parallel()
	sess, kicks := newDrainDelegateHoldSession(t,
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "delegates still running"))
		},
		func(req llm.Request) llm.Response {
			t.Fatalf("reached a second LLM call: a held goal must not drive another continuation while dependents run")
			return llm.Response{}
		},
	)
	sess.getOrCreateGoalStore().Set("triage the fleet", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}

	snap := goalSnapshot(t, sess)
	if snap.Status != goal.StatusActive || snap.Iterations != 0 || snap.NoProgressStreak != 0 {
		t.Fatalf("snapshot = %+v, want active and unfolded after a held wait-turn", snap)
	}
	if *kicks != 0 {
		t.Fatalf("kicks = %d, want 0 (the settle must not re-kick past the wait)", *kicks)
	}
}

// TestGoalHoldNotificationTurnRearmsGoal pins the resume half end to end:
// after the hold parks the session, the next notification turn's settle
// re-arms the goal (kick) so the program continues when reports land.
func TestGoalHoldNotificationTurnRearmsGoal(t *testing.T) {
	t.Parallel()
	sess, kicks := newDrainDelegateHoldSession(t,
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "waiting"))
		},
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c2", "batch adjudicated"))
		},
	)
	sess.getOrCreateGoalStore().Set("triage the fleet", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("continuation: %v", err)
	}
	if *kicks != 0 {
		t.Fatalf("kicks after the held continuation = %d, want 0", *kicks)
	}

	sess.enqueueJobNotification(delivery.WatchNotification("job_batch1", "output_match: done"))
	if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if *kicks != 1 {
		t.Fatalf("kicks after the notification turn = %d, want 1 (the goal must re-arm when reports land)", *kicks)
	}
	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
		t.Fatalf("goal status = %q, want active", snap.Status)
	}
}

// --- Quiet yield while dependents run ---

// TestGoalHoldQuietYieldParksActiveGoal pins that an explicit quiet yield
// (communicate next="log_quietly_and_end_turn") parks an active goal
// immediately whenever wake-pending dependents exist — across progressed
// continuations (while still folding and persisting the turn's progress),
// standalone notification turns, and user-input turns.
func TestGoalHoldQuietYieldParksActiveGoal(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on verification job","next":"log_quietly_and_end_turn"}`

	tests := []struct {
		name           string
		kind           EntryKind
		input          string
		enqueueNotif   bool
		makeSteps      func(t *testing.T) []func(llm.Request) llm.Response
		wantIterations int
	}{
		{
			name:  "progressed continuation folds persists and parks",
			kind:  EntryContinuation,
			input: "continue toward the goal",
			makeSteps: func(t *testing.T) []func(llm.Request) llm.Response {
				return []func(llm.Request) llm.Response{
					func(llm.Request) llm.Response {
						return agenttest.ToolCallResponse(writeFileCall("w1", "work.txt", "updated"))
					},
					func(llm.Request) llm.Response {
						return quietYieldResponse("q1", quietArgs)
					},
					func(llm.Request) llm.Response {
						t.Fatalf("reached a second turn after progressed quiet yield: goal must park while background work runs")
						return llm.Response{}
					},
				}
			},
			wantIterations: 1,
		},
		{
			name:         "standalone notification quiet yield parks",
			kind:         EntryNotification,
			enqueueNotif: true,
			makeSteps: func(t *testing.T) []func(llm.Request) llm.Response {
				return []func(llm.Request) llm.Response{
					func(llm.Request) llm.Response {
						return quietYieldResponse("q1", quietArgs)
					},
					func(llm.Request) llm.Response {
						t.Fatalf("reached a second turn after notification quiet yield: goal must park while background work runs")
						return llm.Response{}
					},
				}
			},
			wantIterations: 0,
		},
		{
			name:  "user input quiet yield parks",
			kind:  EntryUserInput,
			input: "wait for the running job",
			makeSteps: func(t *testing.T) []func(llm.Request) llm.Response {
				return []func(llm.Request) llm.Response{
					func(llm.Request) llm.Response {
						return quietYieldResponse("q1", quietArgs)
					},
					func(llm.Request) llm.Response {
						t.Fatalf("reached a second turn after user-input quiet yield: goal must park while background work runs")
						return llm.Response{}
					},
				}
			},
			wantIterations: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			sess, kicks := newQuietYieldSession(t, stateDir, tc.makeSteps(t)...)
			sess.getOrCreateGoalStore().Set("verify the patch", time.Now())
			if tc.enqueueNotif {
				sess.enqueueJobNotification(delivery.WatchNotification("job_prev", "output_match: done"))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInputKind(ctx, tc.input, nil, tc.kind); err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}

			snap := goalSnapshot(t, sess)
			if snap.Status != goal.StatusActive || snap.Iterations != tc.wantIterations || snap.NoProgressStreak != 0 {
				t.Fatalf("snapshot = %+v, want active Iterations=%d NoProgressStreak=0", snap, tc.wantIterations)
			}
			if *kicks != 0 {
				t.Fatalf("kicks = %d, want 0 while background job is wake-pending", *kicks)
			}
			if tc.wantIterations > 0 {
				meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
				if err != nil {
					t.Fatalf("LoadSessionMeta: %v", err)
				}
				if meta.Goal == nil || meta.Goal.Iterations != tc.wantIterations {
					t.Fatalf("persisted goal = %+v, want Iterations=%d", meta.Goal, tc.wantIterations)
				}
			}
		})
	}
}

// TestGoalHoldInterleavedNotificationQuietYieldDropsDeferredContinuation pins
// that when a continuation defers its next turn behind an interleaved
// notification and that notification turn explicitly yields quietly while a
// live background job runs, the stale deferred continuation is dropped instead
// of firing immediately, a subsequent redundant empty EntryNotification wake
// (queued by notifyFunc before the inline drain consumed the notice) preserves
// the hold while the job still runs, and either a real loud notification turn
// or the job draining resumes the goal.
func TestGoalHoldInterleavedNotificationQuietYieldDropsDeferredContinuation(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on new background run","next":"log_quietly_and_end_turn"}`

	t.Run("empty wake preserves hold until real loud notification resumes goal", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess, kicks := newQuietYieldSession(t, "",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(writeFileCall("w1", "work.txt", "step 1"))
			},
			func(llm.Request) llm.Response {
				sess.enqueueJobNotification(delivery.WatchNotification("job_prev", "output_match: done"))
				return agenttest.ToolCallResponse(communicateCall("c1", "step 1 done"))
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("q1", quietArgs)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "real notification handled"))
			},
		)
		sess.getOrCreateGoalStore().Set("ship and verify", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		snap := goalSnapshot(t, sess)
		if snap.Status != goal.StatusActive || snap.Iterations != 1 || snap.NoProgressStreak != 0 {
			t.Fatalf("snapshot = %+v, want active Iterations=1 NoProgressStreak=0", snap)
		}
		if *kicks != 0 {
			t.Fatalf("kicks = %d, want 0 after interleaved notification quiet yield", *kicks)
		}

		// Simulate the daemon processing the EntryNotification wake that
		// enqueueJobNotification queued before the inline drain consumed it.
		if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("redundant empty notification wake: %v", err)
		}
		if *kicks != 0 {
			t.Fatalf("kicks after redundant empty notification wake = %d, want 0 while job_verify still runs", *kicks)
		}

		// A real notification turn replying loudly clears the parked hold and re-arms.
		sess.enqueueJobNotification(delivery.WatchNotification("job_verify", "output_match: ready"))
		if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("real notification turn: %v", err)
		}
		if *kicks != 1 {
			t.Fatalf("kicks after real loud notification turn = %d, want 1", *kicks)
		}
	})

	t.Run("empty wake kicks once dependents have drained", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess, kicks := newQuietYieldSession(t, "",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(writeFileCall("w1", "work.txt", "step 1"))
			},
			func(llm.Request) llm.Response {
				sess.enqueueJobNotification(delivery.WatchNotification("job_prev", "output_match: done"))
				return agenttest.ToolCallResponse(communicateCall("c1", "step 1 done"))
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("q1", quietArgs)
			},
		)
		sess.getOrCreateGoalStore().Set("ship and verify", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if *kicks != 0 {
			t.Fatalf("kicks = %d, want 0 while job_verify runs", *kicks)
		}

		sess.jobManager.mu.Lock()
		sess.jobManager.runs.Remove("job_verify")
		sess.jobManager.mu.Unlock()

		if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("empty notification wake after drain: %v", err)
		}
		if *kicks != 1 {
			t.Fatalf("kicks after dependents drained = %d, want 1", *kicks)
		}
	})
}

// TestGoalHoldQuietYieldOneShotContinuesInline pins the one-shot boundary:
// without kickFunc/notifyFunc wired, quiet yield must not park and strand an
// active goal that relies on the drain's inline continuation chain.
func TestGoalHoldQuietYieldOneShotContinuesInline(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on verification","next":"log_quietly_and_end_turn"}`

	sess := newSession(t, withDir(t.TempDir()), withSteps(
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(writeFileCall("w1", "work.txt", "step 1"))
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("q1", quietArgs)
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c2", "goal done"))
		},
	))
	seedRunningBackgroundJob(t, sess, "job_verify")
	sess.getOrCreateGoalStore().Set("one-shot verify", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}

	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
		t.Fatalf("goal status = %q, want complete (one-shot run must continue inline)", snap.Status)
	}
}

// TestGoalHoldInterleavedNotificationNormalReplyRearmsAfterQuietYield ensures
// that a hold recorded by a quiet-yielding continuation clears once a real
// interleaved notification turn is admitted (so a loud reply re-arms the goal),
// while a filtered no-op notification (such as a cleared timer tick) preserves
// the hold while dependents still owe a wake.
func TestGoalHoldInterleavedNotificationNormalReplyRearmsAfterQuietYield(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on verification","next":"log_quietly_and_end_turn"}`

	t.Run("admitted loud notification reply clears hold and rearms", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess, kicks := newQuietYieldSession(t, "",
			func(llm.Request) llm.Response {
				sess.enqueueJobNotification(delivery.WatchNotification("job_prev", "output_match: done"))
				return quietYieldResponse("q1", quietArgs)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "handled notification, ready to continue"))
			},
		)
		sess.getOrCreateGoalStore().Set("verify and continue", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		if *kicks != 1 {
			t.Fatalf("kicks = %d, want 1 (prior quiet-yield hold must not leak past a normal notification reply)", *kicks)
		}
	})

	t.Run("filtered cleared-timer notification preserves hold", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess, kicks := newQuietYieldSession(t, "",
			func(llm.Request) llm.Response {
				staleTick := delivery.WatchNotification("self", "timer")
				staleTick.WatchID = "watch_cleared_timer"
				sess.enqueueJobNotification(staleTick)
				return quietYieldResponse("q1", quietArgs)
			},
			func(llm.Request) llm.Response {
				t.Fatalf("filtered cleared-timer notification must not admit a model turn")
				return llm.Response{}
			},
		)
		sess.getOrCreateGoalStore().Set("verify and wait", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		if *kicks != 0 {
			t.Fatalf("kicks = %d, want 0 (filtered cleared-timer tick must preserve quiet-yield hold while job_verify runs)", *kicks)
		}
	})
}

// --- External progress resets the streak ---

// TestGoalExternalProgressResetsNoProgressStreak pins that real mutating work
// performed inside a non-continuation turn (EntryNotification or
// EntryUserInput) resets an active goal's accumulated NoProgressStreak and
// persists the reset without advancing Iterations, while non-mutating
// notifications leave the streak untouched.
func TestGoalExternalProgressResetsNoProgressStreak(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on next verification run","next":"log_quietly_and_end_turn"}`

	tests := []struct {
		name       string
		kind       EntryKind
		input      string
		mutate     bool
		wantStreak int
	}{
		{
			name:       "mutating notification resets streak without bumping iterations",
			kind:       EntryNotification,
			mutate:     true,
			wantStreak: 0,
		},
		{
			name:       "non-mutating notification preserves streak",
			kind:       EntryNotification,
			mutate:     false,
			wantStreak: goal.ProgressCheckNonMutatingTurns - 1,
		},
		{
			name:       "mutating user input resets streak without bumping iterations",
			kind:       EntryUserInput,
			input:      "apply the fix and wait",
			mutate:     true,
			wantStreak: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			var steps []func(llm.Request) llm.Response
			if tc.mutate {
				steps = append(steps, func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(writeFileCall("w1", "fix.txt", "patched"))
				})
			}
			steps = append(steps, func(llm.Request) llm.Response {
				return quietYieldResponse("q1", quietArgs)
			})
			sess, _ := newQuietYieldSession(t, stateDir, steps...)

			store := sess.getOrCreateGoalStore()
			now := time.Now()
			store.Set("fix failing UI checks", now)
			store.RecordContinuation(true, now)
			for range goal.ProgressCheckNonMutatingTurns - 1 {
				store.RecordContinuation(false, now)
			}
			wantIters := 1 + (goal.ProgressCheckNonMutatingTurns - 1)
			if before := goalSnapshot(t, sess); before.Iterations != wantIters || before.NoProgressStreak != goal.ProgressCheckNonMutatingTurns-1 {
				t.Fatalf("precondition snapshot = %+v, want Iterations=%d NoProgressStreak=%d", before, wantIters, goal.ProgressCheckNonMutatingTurns-1)
			}

			if tc.kind == EntryNotification {
				sess.enqueueJobNotification(delivery.WatchNotification("job_prev", "output_match: done"))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInputKind(ctx, tc.input, nil, tc.kind); err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}

			snap := goalSnapshot(t, sess)
			if snap.Status != goal.StatusActive || snap.Iterations != wantIters || snap.NoProgressStreak != tc.wantStreak {
				t.Fatalf("snapshot = %+v, want active Iterations=%d NoProgressStreak=%d", snap, wantIters, tc.wantStreak)
			}
			meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
			if err != nil {
				t.Fatalf("LoadSessionMeta: %v", err)
			}
			if meta.Goal == nil || meta.Goal.NoProgressStreak != tc.wantStreak || meta.Goal.Iterations != wantIters {
				t.Fatalf("persisted goal = %+v, want Iterations=%d NoProgressStreak=%d", meta.Goal, wantIters, tc.wantStreak)
			}
		})
	}
}
