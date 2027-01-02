package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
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
	jm.TestStageRun(job.NewRun(&jobstore.JobRecord{
		JobID:          jobID,
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusRunning,
		Background:     true,
		OwnerSessionID: sess.ID(),
		StartedAt:      jm.Now(),
	}, nil, nil))
}

// seedProgressWatch installs an active progress-interval watch on a job, the
// shape that keeps waking the session with periodic ticks even if the job
// never exits — the supervised-job contract the goal hold counts on.
func seedProgressWatch(t *testing.T, sess *Session, jobID string) {
	t.Helper()
	jm := sess.jobManager
	if _, err := jm.TestInstallWatchBelowValidation(watch.Request{
		Operation:          "create",
		Source:             "self",
		Target:             jobID,
		ProgressIntervalMS: 120000,
	}); err != nil {
		t.Fatal(err)
	}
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
