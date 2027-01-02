package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestSubagentInheritsSelectedPluginDirs(t *testing.T) {
	t.Parallel()
	want := []string{"/plugins/selected-alpha", "/plugins/selected-beta"}
	parent := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		PluginDirs:       want,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	prepared := prepareStableChild(t, parent, delegateArgs{Task: "inspect"})
	defer prepared.sub.sess.Close()
	if !slices.Equal(prepared.sub.sess.cfg.PluginDirs, want) {
		t.Fatalf("child PluginDirs = %v, want %v", prepared.sub.sess.cfg.PluginDirs, want)
	}
}

func TestDefaultToolSummaryMatchesSpawnCeiling(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.delegationAllowance = 1

	explorer, ok := s.plugins.agents["explorer"]
	if !ok {
		t.Fatal("session missing built-in explorer agent")
	}

	// Also check the registered delegate definition in s.reg!
	regDef := s.reg.Get("delegate").Definition
	regProps, _ := regDef.Parameters["properties"].(map[string]any)
	regAgentType, _ := regProps["agent_type"].(map[string]any)
	regDesc, _ := regAgentType["description"].(string)
	if !strings.Contains(regDesc, "explorer (read-only)") {
		t.Fatalf("registered delegate tool in reg description = %q, want explorer (read-only)", regDesc)
	}

	toolNames := s.defaultToolNamesForAgent(explorer)
	if !slices.Contains(toolNames, "read_transcript") {
		t.Fatalf("explorer defaultToolNames = %v, want read_transcript", toolNames)
	}

	// delegate tool definition enum description roster must also classify explorer accurately
	delegateDef := s.delegateToolDefinition()
	props, _ := delegateDef.Parameters["properties"].(map[string]any)
	agentTypeProp, _ := props["agent_type"].(map[string]any)
	desc, _ := agentTypeProp["description"].(string)
	if !strings.Contains(desc, "explorer (read-only)") {
		t.Fatalf("delegate enum description = %q, want explorer (read-only)", desc)
	}

	// The prompt roster lists the role but carries no tool list: the delegate
	// schema above is the single source for current per-role capabilities, so
	// the role's presence there is all this block must show.
	entries := s.availableAgentEntries()
	if !slices.ContainsFunc(entries, func(entry agentEntry) bool { return entry.Name == "explorer" }) {
		t.Fatalf("available_agents lists no explorer role: %+v", entries)
	}
}

// TestToolSummaryAdvertisesWhatTheDefaultGrantGrants proves the roster against a
// real spawn instead of against the roster's own predicate: for every allowance,
// each role's advertised tool set is the registry of a delegate this session
// actually builds with no delegation_allowance. prepareStableChild runs the
// production construct path synchronously, so the child registry is final and
// no launch can clear it underneath the assertion.
func TestToolSummaryAdvertisesWhatTheDefaultGrantGrants(t *testing.T) {
	t.Parallel()
	for _, allowance := range []int{1, 2, 3} {
		for _, role := range []string{"default", "subagent", "explorer"} {
			t.Run(fmt.Sprintf("allowance=%d/%s", allowance, role), func(t *testing.T) {
				t.Parallel()
				root, _, _ := newDelegateResourceBootstrapSession(t)
				root.mu.Lock()
				root.delegationAllowance = allowance
				root.mu.Unlock()
				if _, ok := root.plugins.agents[role]; !ok {
					t.Fatalf("session has no %q agent: the roster comparison would test a zero role", role)
				}

				advertised := root.defaultToolNamesForAgent(root.plugins.agents[role])
				prepared := prepareStableChild(t, root, delegateArgs{Task: "probe", AgentType: role})
				child := prepared.sub.sess
				registered := child.reg.RegisteredNames()
				got := make([]string, 0, len(registered))
				for name := range registered {
					if name == "tool_search" && child.hasDeferredToolsLocked() {
						continue
					}
					got = append(got, name)
				}
				slices.Sort(got)
				childTools := child.providerVisibleToolNames(got)
				if !slices.Equal(advertised, childTools) {
					t.Fatalf("advertised tools = %v, child registry = %v (child allowance %d)", advertised, childTools, child.delegationAllowance)
				}
			})
		}
	}
}

func TestEnsureRecoveryReaderPreservesPolicyShape(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	register := func(name string, limit schema.ToolOutputLimit) {
		t.Helper()
		if err := reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{Name: name, Description: "test tool"},
			Limit:      limit,
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return "ok", nil
			},
		}); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	register("limited_text", schema.ToolOutputLimit{MaxChars: 10})
	register("control_only", schema.ToolOutputLimit{MaxChars: -1})
	register("read_transcript", schema.ToolOutputLimit{MaxChars: 10})

	storage := []string{"first", "limited_text", "hidden-sentinel", "second-sentinel"}
	backing := storage[:2]
	got := ensureRecoveryReader(backing, reg)
	if !slices.Equal(got, []string{"first", "limited_text", "read_transcript"}) {
		t.Fatalf("limited policy = %v", got)
	}
	if !slices.Equal(backing, []string{"first", "limited_text"}) {
		t.Fatalf("caller-owned input mutated: %v", backing)
	}
	if !slices.Equal(storage, []string{"first", "limited_text", "hidden-sentinel", "second-sentinel"}) {
		t.Fatalf("caller backing storage mutated: %v", storage)
	}
	if &got[0] == &backing[0] {
		t.Fatal("injected result aliases caller-owned backing storage")
	}

	already := []string{"limited_text", "read_transcript"}
	if got := ensureRecoveryReader(already, reg); !slices.Equal(got, already) {
		t.Fatalf("existing reader changed policy: %v", got)
	}
	control := []string{"control_only", "unknown"}
	if got := ensureRecoveryReader(control, reg); !slices.Equal(got, control) {
		t.Fatalf("unlimited/control-only policy changed: %v", got)
	}
	if got := ensureRecoveryReader(control, nil); !slices.Equal(got, control) {
		t.Fatalf("nil registry changed policy: %v", got)
	}
}

func TestExplicitAllowedToolsInjectRecoveryReaderOnly(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		spawn:    spawnConfig{allowedToolNames: []string{"grep"}},
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	registered := s.reg.RegisteredNames()
	for _, want := range []string{"grep", "read_transcript", "communicate"} {
		if !registered[want] {
			t.Fatalf("explicit tools = %v, want %q", s.reg.Names(), want)
		}
	}
	if registered["read_file"] || registered["shell"] {
		t.Fatalf("recovery policy broadened unrelated tools: %v", s.reg.Names())
	}
}

func TestFrozenSubagentToolNamesIncludeRecoveryReader(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.plugins.agents["task7-reader"] = plugin.Agent{
		Name:         "task7-reader",
		PluginName:   "test",
		SystemPrompt: "Read the requested files.",
		Tools:        []string{"read_file"},
	}
	prepared := prepareStableChild(t, s, delegateArgs{Task: "inspect", AgentType: "task7-reader"})
	defer prepared.sub.sess.Close()
	got := prepared.frozenToolNames
	if !slices.Equal(got, []string{"communicate", "compact_context", "job_list", "job_status", "job_stop", "job_watch", "read_file", "read_transcript", "task_list", "use_skill"}) {
		t.Fatalf("frozen names = %v", got)
	}
}

func TestSubagentFollowUpProvenanceUnionsLaunchActiveAndCompleted(t *testing.T) {
	t.Parallel()
	child := &Session{state: SessionProcessing}
	child.replaceActiveProvenance(testProvenance("watch_completed", "wg_1"))
	child.finishProcessingAtBoundary(context.Background(), SessionIdle)
	child.unionActiveProvenance(testProvenance("watch_active", "wg_1"))

	sub := &subagent{sess: child}
	got := sub.followUpProvenance(testProvenance("watch_launch", "wg_1"))

	for _, watchID := range []string{"watch_launch", "watch_completed", "watch_active"} {
		if !provenance.ContainsWatch(got, watchID, "wg_1") {
			t.Fatalf("follow-up provenance = %+v, want %s/wg_1", got, watchID)
		}
	}
}

func TestSubagentRunSnapshotsFinalProvenance(t *testing.T) {
	t.Parallel()
	child := newTestSession(t)
	sub := &subagent{
		id:      child.ID(),
		sess:    child,
		done:    make(chan struct{}),
		running: true,
		status:  SubagentRunning,
	}

	sub.run(context.Background(), "do the task", testProvenance("watch_launch", "wg_1"))

	sub.mu.Lock()
	got := provenance.Clone(sub.runProvenance)
	running := sub.running
	sub.mu.Unlock()
	if running {
		t.Fatal("subagent run should be terminal after run returns")
	}
	if !provenance.ContainsWatch(got, "watch_launch", "wg_1") {
		t.Fatalf("run provenance = %+v, want watch_launch/wg_1", got)
	}
}

// spawnRuntimeDelegate creates and launches a stable delegate.
func spawnRuntimeDelegate(t *testing.T, sess *Session, args delegateArgs) delegateResult {
	t.Helper()
	result := sess.createDelegate(context.Background(), args)
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	if result.DelegateID == "" || result.ChildSessionID == "" {
		t.Fatalf("create result missing delegate identity: %+v", result)
	}
	return result
}

// spawnRuntimeAgent is spawnRuntimeDelegate returning the child session id,
// which getSub resolves to the tracked run.
func spawnRuntimeAgent(t *testing.T, sess *Session, args delegateArgs) string {
	t.Helper()
	return spawnRuntimeDelegate(t, sess, args).ChildSessionID
}

func waitForRuntimeSubagent(t *testing.T, sess *Session, agentID string) subagentResult {
	t.Helper()
	sub := sess.getSub(agentID)
	if sub == nil {
		t.Fatalf("subagent %q not found", agentID)
	}
	select {
	case <-sub.done:
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for subagent %q", agentID)
	}
	sub.mu.Lock()
	result := sub.resultSnapshotLocked()
	sub.resultConsumed = true
	sub.mu.Unlock()
	return result
}

// TestResultSnapshot_CurrentShape verifies baseline snapshot fields for a completed subagent.
func TestResultSnapshot_CurrentShape(t *testing.T) {
	t.Parallel()
	a := &subagent{id: "01CHILD", status: SubagentCompleted, result: "done", turnsUsed: 3, sess: newTestSession(t)}
	snap := a.resultSnapshotLocked()
	if snap.Status != SubagentCompleted || snap.Output != "done" || !snap.Success || snap.TurnsUsed != 3 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if snap.TranscriptRef == "" {
		t.Fatal("transcript_ref must be set")
	}
}

// TestResultSnapshot_CarriesAgentIDAndStatus verifies that agent_id and the run
// outcome (status) are stamped on the snapshot, and success derives from status.
func TestResultSnapshot_CarriesAgentIDAndStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		status      SubagentStatus
		err         error
		wantStatus  SubagentStatus
		wantSuccess bool
	}{
		{"completed", SubagentCompleted, nil, SubagentCompleted, true},
		{"failed", SubagentFailed, errors.New("boom"), SubagentFailed, false},
		{"cancelled", SubagentCancelled, context.Canceled, SubagentCancelled, false},
		{"exhausted", SubagentExhausted, &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 1}, SubagentExhausted, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &subagent{id: "01CHILD", status: tc.status, err: tc.err, sess: newTestSession(t)}
			snap := a.resultSnapshotLocked()
			if snap.AgentID != "01CHILD" || snap.Status != tc.wantStatus || snap.Success != tc.wantSuccess {
				t.Fatalf("got %+v", snap)
			}
		})
	}
}

func TestSubagentStatusExhaustedIsTerminal(t *testing.T) {
	t.Parallel()
	if !terminalStatus(SubagentExhausted) {
		t.Fatal("exhausted subagent status must be terminal")
	}
}

// TestMarkSalvagedTurnPersistedAndHasSalvageFromFinalRound covers
// markSalvagedTurnPersisted and hasSalvageFromFinalRound.
func TestMarkSalvagedTurnPersistedAndHasSalvageFromFinalRound(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	// Fresh session: no salvage.
	if s.hasSalvageFromFinalRound() {
		t.Fatal("fresh session should not have salvage")
	}
	// Simulate a salvage in round 1.
	s.mu.Lock()
	s.totalRounds = 1
	s.mu.Unlock()
	s.markSalvagedTurnPersisted()
	if !s.hasSalvageFromFinalRound() {
		t.Fatal("should have salvage from final round after marking in current round")
	}
	// Advance to round 2: salvage is stale.
	s.mu.Lock()
	s.totalRounds = 2
	s.mu.Unlock()
	if s.hasSalvageFromFinalRound() {
		t.Fatal("should not have salvage from final round after advancing rounds")
	}
}

// TestJobFinishedData_JSONShape verifies JOB_FINISHED carries the job terminal
// notification fields under the wire keys used by appwire/UI consumers.
func TestJobFinishedData_JSONShape(t *testing.T) {
	t.Parallel()
	code := 0
	d := events.JobFinishedData{
		JobID:         "job_X",
		JobType:       "shell",
		Status:        "completed",
		Reason:        "communicated",
		ExitCode:      &code,
		OutputBytes:   42,
		TranscriptRef: "local:child",
	}
	b, _ := json.Marshal(d)
	if !strings.Contains(string(b), `"status":"completed"`) {
		t.Fatalf("missing status: %s", b)
	}
	for _, want := range []string{`"job_id":"job_X"`, `"job_type":"shell"`, `"reason":"communicated"`, `"exit_code":0`, `"output_bytes":42`, `"transcript_ref":"local:child"`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("missing %s: %s", want, b)
		}
	}
}

// cancelBlockAdapter blocks on its first Complete call until the run context is
// cancelled (returning context.Canceled, like a real interrupted LLM call), then
// returns finalResponse on every subsequent call. The single-shot `blocked` close
// signals the test that the first call is in-flight so it can deterministically
// drive the cancel without sleeps.
type cancelBlockAdapter struct {
	name    string
	blocked chan struct{}

	mu      sync.Mutex
	started bool
	resume  string
}

func (a *cancelBlockAdapter) Name() string { return a.name }

func (a *cancelBlockAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	first := !a.started
	a.started = true
	a.mu.Unlock()
	if first {
		close(a.blocked)
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	resp := agenttest.FinalResponse(a.resume)
	resp.Provider = a.name
	resp.Model = req.Model
	return resp, nil
}

func (a *cancelBlockAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_ = ctx
	_ = req
	return nil, llm.ErrStreamUnsupported
}

// TestDelegate_StopRunningChildThenResume stops a delegate whose run is
// blocked inside an in-flight LLM call, asserts the run finalizes as cancelled
// and the delegate goes idle and resumable, then sends it a message and asserts
// a fresh round runs to completion. Timing is controlled by the adapter's
// `blocked` channel and the context cancel — no sleeps.
func TestDelegate_StopRunningChildThenResume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	blocked := make(chan struct{})
	c.Register(&cancelBlockAdapter{name: "openai", blocked: blocked, resume: "resumed work"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	created := spawnRuntimeDelegate(t, sess, delegateArgs{Task: "do long work"})
	agentID := created.ChildSessionID

	// Wait until the child's run is blocked inside the in-flight LLM call.
	<-blocked

	value, stopErr := jobStopTool(context.Background(), sess, map[string]any{
		"job_id":      created.DelegateID,
		"max_wait_ms": 60_000,
	}, jobToolResultDefaultMaxChar)
	invocation := stableJobStopInvocation{value: value, err: stopErr}
	assertStableStopCompleted(t, invocation, created.DelegateID, delegateLifecycleRunning, "cancelled_by_request")
	if state := stableJobStopState(t, invocation); state.Resumable == nil || !*state.Resumable {
		t.Fatalf("stopped delegate resumable = %#v, want true", state.Resumable)
	}

	// The child must be idle (resumable), not removed from tracking.
	sub := sess.getSub(agentID)
	if sub == nil {
		t.Fatal("stopped child must remain tracked")
	}
	sub.mu.Lock()
	running := sub.running
	sub.mu.Unlock()
	if running {
		t.Fatal("child must be idle after stop")
	}

	// A following send runs a fresh round to completion.
	outcome := (delegateRuntime{owner: sess}).send(context.Background(), created.DelegateID, "continue", 60_000)
	abortUnpersistedDelegateOutcome(t, outcome)
	if outcome.result.Err != nil {
		t.Fatalf("send after stop: %v", outcome.result.Err)
	}
	if outcome.result.Status != jobstore.StatusCompleted {
		t.Fatalf("resumed status = %q, want %q (result: %+v)", outcome.result.Status, jobstore.StatusCompleted, outcome.result)
	}
}

// A nil session and one with no parent report nothing, and a bound one reports
// the phase it was given.
func TestNoteParentJobActivity(t *testing.T) {
	t.Parallel()
	var s *Session
	s.noteParentJobActivity("phase") // must not panic
	bound := newTestSession(t)
	bound.noteParentJobActivity("before any binding") // must not panic

	var got []string
	bound.parentReports.Store(&parentReportBinding{
		activity: func(phase string) { got = append(got, phase) },
		intent:   func(string) { t.Error("a phase reached the intent channel") },
	})
	bound.noteParentJobActivity("running")
	if len(got) != 1 || got[0] != "running" {
		t.Fatalf("reported phases = %q, want the given one", got)
	}
}

// TestCancelAgent_GenuineFailureRacingCancelStaysFailed proves the discriminator
// keys on error identity: when the run finishes with a genuine non-context.Canceled
// error while a cancel was requested, the status must be SubagentFailed (the real
// failure is surfaced), never SubagentCancelled.
//
// The injected error ("provider boom 500") is a plain errors.New, which Classify
// treats as retryable. To prevent the retry layer from masking it with a downstream
// substitute error, we set LLMRetryPolicy.MaxRetries=0: the Retry loop executes
// exactly one attempt and returns the injected error verbatim regardless of its
// retryability class (the loop exits when attempt==maxRetries). No sleeps occur.
func TestCancelAgent_GenuineFailureRacingCancelStaysFailed(t *testing.T) {
	t.Parallel()
	const wantErrMarker = "provider boom 500"
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeErrAdapter("openai", []func(req llm.Request) (llm.Response, error){
		func(req llm.Request) (llm.Response, error) {
			return llm.Response{}, errors.New(wantErrMarker)
		},
	}))
	noRetry := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxSubagentDepth: 1,
		LLMRetryPolicy:   &noRetry,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// The sub drives sub.run directly (not via the manager), so it is intentionally
	// not tracked: tracking a sub whose sess is the parent session would make the
	// deferred sess.Close() drain it and re-enter Close on the same session.
	sub := &subagent{
		id:              sess.id,
		sess:            sess,
		running:         true,
		status:          SubagentRunning,
		done:            make(chan struct{}),
		cancelRequested: true, // a cancel is racing this run's genuine failure
	}

	sub.run(context.Background(), "do work", nil)

	sub.mu.Lock()
	status := sub.status
	runErr := sub.err
	sub.mu.Unlock()
	if status != SubagentFailed {
		t.Fatalf("status = %q, want %q (genuine failure must not be masked as cancelled)", status, SubagentFailed)
	}
	if runErr == nil || !strings.Contains(runErr.Error(), wantErrMarker) {
		t.Fatalf("sub.err = %v, want it to contain %q (injected non-context error must reach finalize verbatim)", runErr, wantErrMarker)
	}
}

// TestCancelAgent_JoinedCanceledAndExhaustionStaysCancelledWithJoinedError pins
// the interaction between the cancelled status and the budget-exhaustion payload
// when both are present in one joined run error: cancelRequested with
// errors.Join(context.Canceled, budgetExhaustionError) publishes SubagentCancelled
// (the cancel branch wins the status) and must keep the joined error verbatim —
// errors.Is(a.err, context.Canceled) stays true and the exhaustion component is
// not substituted for the whole error. The pre-classifier switch overwrote a.err
// only inside its budgetExhausted case, which this branch never reached.
func TestCancelAgent_JoinedCanceledAndExhaustionStaysCancelledWithJoinedError(t *testing.T) {
	t.Parallel()
	joined := errors.Join(context.Canceled, &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 23, Resumable: false})
	sess := newSession(t,
		withAdapter(newFakeErrAdapter("openai", []func(req llm.Request) (llm.Response, error){
			func(req llm.Request) (llm.Response, error) {
				return llm.Response{}, joined
			},
		})),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			LLMRetryPolicy:   &llm.RetryPolicy{MaxRetries: 0},
		}),
	)
	// The sub drives sub.run directly (not via the manager), so it is
	// intentionally not tracked; see the note in
	// TestCancelAgent_GenuineFailureRacingCancelStaysFailed.
	sub := &subagent{
		id:              sess.id,
		sess:            sess,
		running:         true,
		status:          SubagentRunning,
		done:            make(chan struct{}),
		cancelRequested: true, // a cancel is racing this joined cancel+exhaustion error
	}

	sub.run(context.Background(), "do work", nil)

	sub.mu.Lock()
	status := sub.status
	runErr := sub.err
	sub.mu.Unlock()
	if status != SubagentCancelled {
		t.Fatalf("status = %q, want %q (cancel plus context.Canceled must publish cancelled even with a joined exhaustion component)", status, SubagentCancelled)
	}
	if runErr == nil || !errors.Is(runErr, context.Canceled) {
		t.Fatalf("sub.err = %v, want the joined error kept verbatim so errors.Is(sub.err, context.Canceled) holds", runErr)
	}
	if runErr.Error() != joined.Error() {
		t.Fatalf("sub.err = %q, want the original joined error text %q", runErr.Error(), joined.Error())
	}
	var exhaustion *budgetExhaustionError
	if !errors.As(runErr, &exhaustion) || exhaustion == nil {
		t.Fatalf("sub.err = %v, want the joined error preserved (errors.As still finds its exhaustion component)", runErr)
	}
}

// resumeBlockAdapter is a two-step adapter used by TestSubagentTimestamps_ResetOnResume.
// Step 0 (first run): completes immediately.
// Step 1 (resumed run): closes started to signal the test that the run is in-flight,
// then blocks until the test closes release, allowing in-flight inspection.
type resumeBlockAdapter struct {
	name    string
	started chan struct{} // closed by step 1 when in-flight
	release chan struct{} // closed by the test to unblock step 1

	mu   sync.Mutex
	step int
}

func (a *resumeBlockAdapter) Name() string { return a.name }

func (a *resumeBlockAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	step := a.step
	a.step++
	a.mu.Unlock()

	if step == 0 {
		resp := agenttest.FinalResponse("first run")
		resp.Provider = a.name
		resp.Model = req.Model
		return resp, nil
	}
	// Step 1: signal in-flight, then block until released.
	close(a.started)
	select {
	case <-a.release:
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
	resp := agenttest.FinalResponse("second run")
	resp.Provider = a.name
	resp.Model = req.Model
	return resp, nil
}

func (a *resumeBlockAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_ = ctx
	_ = req
	return nil, llm.ErrStreamUnsupported
}

// TestSubagentTimestamps_ResetOnResume verifies that timestamp fields are set at
// spawn, stamped at run-end, and correctly reset when the idle agent is resumed:
// createdAt is preserved, startedAt is re-stamped to a strictly later time, and
// endedAt is cleared to nil. The resumed run is observed IN-FLIGHT (blocked inside
// the adapter's second step) so the assertions see the reset state before finalize
// re-sets the fields. This makes the test fail if either reset line is removed.
func TestSubagentTimestamps_ResetOnResume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	adapter := &resumeBlockAdapter{
		name:    "openai",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)

	// Non-blocking spawn; the first run (adapter step 0) completes immediately.
	created := spawnRuntimeDelegate(t, sess, delegateArgs{Task: "timestamp test"})
	agentID := created.ChildSessionID

	// Wait for the first run to complete so we observe a stable post-finalize state.
	waitForRuntimeSubagent(t, sess, agentID)

	// Capture timestamps and agentType after first run.
	sub := sess.getSub(agentID)
	if sub == nil {
		t.Fatal("sub must be tracked after first run")
	}

	sub.mu.Lock()
	createdAt0 := sub.createdAt
	startedAt0 := sub.startedAt
	endedAt0 := sub.endedAt
	agentTypeVal := sub.agentType
	sub.mu.Unlock()

	if createdAt0.IsZero() {
		t.Error("createdAt must be set after spawn")
	}
	if startedAt0.IsZero() {
		t.Error("startedAt must be set after spawn")
	}
	if endedAt0 == nil {
		t.Error("endedAt must be non-nil after first run completes")
	}
	// An untyped create resolves to the default agent type.
	if agentTypeVal != "default" {
		t.Errorf("agentType = %q, want %q for an untyped create", agentTypeVal, "default")
	}

	// Capture a reference point just before the sleep so we can make a robust
	// clock-independent assertion: the resume timestamp must be after beforeResume.
	// Using beforeResume (captured here, after startedAt0) plus a 50ms guard is more
	// reliable than comparing against startedAt0 directly, because on platforms with
	// coarse clock resolution (e.g. 10-15ms ticks) a 2ms sleep cannot guarantee the
	// two time.Now() calls land in different ticks.
	beforeResume := time.Now()
	time.Sleep(50 * time.Millisecond)

	// Non-blocking resume: a send with no wait starts the run and returns
	// immediately while adapter step 1 blocks inside Complete waiting for release.
	if outcome := (delegateRuntime{owner: sess}).send(ctx, created.DelegateID, "continue", 0); outcome.result.Err != nil {
		t.Fatalf("send: %v", outcome.result.Err)
	}

	// Wait (channel receive, no sleep) until the resumed run is blocked in-flight.
	select {
	case <-adapter.started:
	case <-ctx.Done():
		t.Fatal("timed out waiting for resumed run to reach in-flight state")
	}

	// Inspect IN-FLIGHT: the send has already reset the fields but finalize has not
	// yet run. These are the load-bearing assertions:
	//   - endedAt == nil proves resume CLEARED it (catches deleted `sub.endedAt = nil`)
	//   - startedAt.After(beforeResume) proves resume RE-STAMPED it to a strictly later
	//     time (catches deleted `sub.startedAt = resumeTime`); beforeResume >= startedAt0
	//     so this transitively proves startedAt advanced past the first-run value.
	sub.mu.Lock()
	createdAtInFlight := sub.createdAt
	startedAtInFlight := sub.startedAt
	endedAtInFlight := sub.endedAt
	runningInFlight := sub.running
	sub.mu.Unlock()

	if endedAtInFlight != nil {
		t.Errorf("endedAt must be nil in-flight (resume must clear it); got %v", endedAtInFlight)
	}
	if !startedAtInFlight.After(beforeResume) {
		t.Errorf("startedAt must be strictly after pre-resume snapshot; beforeResume=%v startedAtInFlight=%v", beforeResume, startedAtInFlight)
	}
	if !runningInFlight {
		t.Error("running must be true while resumed run is in-flight")
	}
	if !createdAtInFlight.Equal(createdAt0) {
		t.Errorf("createdAt must be unchanged on resume; was %v now %v", createdAt0, createdAtInFlight)
	}

	// Release the adapter so the resumed run can finish; then wait for it.
	close(adapter.release)
	waitForRuntimeSubagent(t, sess, agentID)

	// Secondary: finalize must have re-set endedAt.
	sub.mu.Lock()
	endedAtFinal := sub.endedAt
	sub.mu.Unlock()
	if endedAtFinal == nil {
		t.Error("endedAt must be non-nil after resumed run completes (finalize must set it)")
	}
}

// TestSubagentCannotCallRootOnlyControlTools asserts depth>0 subagents keep
// delegate_send for caller-route messages while root-only controls stay unavailable.
func TestSubagentCannotCallRootOnlyControlTools(t *testing.T) {
	t.Parallel()
	if len(rootOnlyJobPresenceTools) != 1 || rootOnlyJobPresenceTools[0] != "delegate" {
		t.Fatalf("rootOnlyJobPresenceTools = %v, want exactly [delegate]", rootOnlyJobPresenceTools)
	}
	if !isRootOnlySubagentTool("delegate") {
		t.Fatal("delegate must be a root-only subagent tool")
	}
	if isRootOnlySubagentTool("job_watch") {
		t.Fatal("job_watch must NOT be a root-only subagent tool: each cross-session watch source authorizes itself")
	}
	if !isRootOnlySubagentTool("manage_worktree") {
		t.Fatal("manage_worktree must be a root-only subagent tool")
	}
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	subCfg := SessionConfig{MaxSubagentDepth: 2}
	subCfg.spawn.depth = 1
	subCfg.spawn.parentSessionID = "parent" // real child: allowance comes from the spawn carrier (0), not MaxSubagentDepth
	child, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), subCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()

	if child.reg.Get("delegate") != nil {
		t.Fatal("depth>0 child must not have delegate registered")
	}
	if child.reg.Get("job_watch") == nil {
		t.Fatal("depth>0 child must keep job_watch registered: it can run jobs, so it can watch its own")
	}
	if child.reg.Get("manage_worktree") != nil {
		t.Fatal("depth>0 child must not have manage_worktree registered")
	}
	if child.reg.Get("delegate_send") == nil {
		t.Fatal("depth>0 child must keep delegate_send registered")
	}
	for _, name := range []string{"shell", "job_status", "job_list", "job_stop", "read_transcript"} {
		if child.reg.Get(name) == nil {
			t.Fatalf("depth>0 child must keep %s registered", name)
		}
	}
	if !hasCachedCallableToolDefinition(child, "job_watch") {
		t.Fatal("depth>0 child must advertise job_watch")
	}
	if hasCachedCallableToolDefinition(child, "manage_worktree") {
		t.Fatal("depth>0 child must not advertise manage_worktree")
	}
	if !hasCachedCallableToolDefinition(child, "delegate_send") {
		t.Fatal("depth>0 child must advertise delegate_send")
	}
	for _, name := range []string{"shell", "job_status", "job_list", "job_stop", "read_transcript"} {
		if !hasCachedCallableToolDefinition(child, name) {
			t.Fatalf("depth>0 child must advertise %s", name)
		}
	}
}

func TestWatchParentChildGetsJobWatchButNotDelegate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	subCfg := SessionConfig{MaxSubagentDepth: 2}
	subCfg.spawn.depth = 1
	subCfg.spawn.parentSessionID = "parent"
	subCfg.spawn.parentWatchGranted = true

	child, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), subCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()

	if child.reg.Get("job_watch") == nil {
		t.Fatal("watch_parent child must have job_watch registered")
	}
	if !hasCachedCallableToolDefinition(child, "job_watch") {
		t.Fatal("watch_parent child must advertise job_watch")
	}
	if child.reg.Get("delegate") != nil {
		t.Fatal("watch_parent child must not get delegate without delegation_allowance")
	}
	if hasCachedCallableToolDefinition(child, "delegate") {
		t.Fatal("watch_parent child must not advertise delegate without delegation_allowance")
	}
}

func TestWatchParentGrantIsNotInheritedByGrandchild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	subCfg := SessionConfig{MaxSubagentDepth: 3, StateDir: t.TempDir()}
	subCfg.spawn.depth = 1
	subCfg.spawn.parentSessionID = "parent"
	subCfg.spawn.delegationAllowance = 1
	subCfg.spawn.parentWatchGranted = true
	subCfg.testOnly.sandboxProber = bwrapCapableProber(dir)

	child, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), subCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(child.Close)
	if child.reg.Get("job_watch") == nil {
		t.Fatal("test setup: watch_parent child must have job_watch registered")
	}

	child.plugins.agents = map[string]plugin.Agent{
		"typed-child": {
			Name:  "typed-child",
			Tools: []string{"read_file"},
		},
	}
	prepared := prepareStableChild(t, child, delegateArgs{Task: "grandchild task", AgentType: "typed-child", DelegationAllowance: new(0)})

	grandchild := prepared.sub.sess
	if grandchild.cfg.spawn.parentWatchGranted {
		t.Fatal("grandchild must not inherit parentWatchGranted without watch_parent")
	}
	// job_watch is not the parent-watch grant: a typed leaf keeps it to wait on
	// its OWN jobs. What closes `parent` is the grant flag below (and the watch
	// source's own authorization), never tool absence — the old absence pin
	// would re-break #2645 for any typed leaf.
	if grandchild.reg.Get("job_watch") == nil {
		t.Fatal("grandchild must keep job_watch to watch its own jobs")
	}
	if !hasCachedCallableToolDefinition(grandchild, "job_watch") {
		t.Fatal("grandchild must advertise the job_watch it can call")
	}
	if grandchild.reg.Get("delegate") != nil {
		t.Fatal("grandchild with delegation_allowance 0 must not have delegate registered")
	}
	// Presence is not isolation: the grandchild holds the job tools for its own
	// jobs but must not reach its parent's, so the non-inheritance claim stays
	// behavioral rather than a tool-presence check.
	assertCannotReachParentJobs(t, grandchild, startBackgroundJob(t, child))
}

func hasCachedCallableToolDefinition(s *Session, name string) bool {
	if mappedName := s.profile.ToolNameMap()[name]; mappedName != "" {
		name = mappedName
	}
	for _, def := range s.ToolDefinitions() {
		if def.Name == name {
			return true
		}
	}
	return false
}

// TestSelectSubagentModelAllowsRecursionWithAllowance verifies that a depth-1
// session with delegationAllowance == 1 passes the delegation gate (spec §1
// seam 1): the gate checks the allowance, not the session's depth.
func TestSelectSubagentModelAllowsRecursionWithAllowance(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	// Construct a depth-1 child session with delegationAllowance = 1 via spawnConfig,
	// mirroring a real recursion-capable child handed down from a root.
	cfg := SessionConfig{
		MaxSubagentDepth: 1,
	}
	cfg.spawn.depth = 1
	cfg.spawn.parentSessionID = "parent-session"
	cfg.spawn.delegationAllowance = 1

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.selectSubagentModel(context.Background(), "", ""); err != nil {
		t.Fatalf("delegation gate fired on a session with delegationAllowance=1: %v", err)
	}
}

// TestBaseSubagentPolicyAllowsDelegateWithAllowance verifies seam 4 (spec §1):
// baseSubagentToolPolicy is allowance-aware in its default (untyped) case.
//
// Positive case (canDelegate=true): the default child gets NO deny-list, so
// delegate and job_watch are NOT denied.
// Negative case (canDelegate=false): the default child denies delegate but
// keeps job_watch — a session that runs jobs watches its own jobs.
// Typed cases: allowance NEVER injects delegate into a typed agent's
// allow-list; job_watch is intrinsic to every typed surface regardless of it.
func TestBaseSubagentPolicyAllowsDelegateWithAllowance(t *testing.T) {
	t.Parallel()
	t.Run("default child with canDelegate=true: delegate and job_watch not denied", func(t *testing.T) {
		allTools, allowed, denied := baseSubagentToolPolicy(nil, true)
		if allTools {
			t.Fatal("default child must not be allTools")
		}
		if len(allowed) != 0 {
			t.Fatalf("default child must not have an allow-list, got %v", allowed)
		}
		for _, tool := range []string{"delegate", "job_watch"} {
			for _, d := range denied {
				if d == tool {
					t.Errorf("default child with canDelegate=true: %q must not be in denied list (got %v)", tool, denied)
				}
			}
		}
		for _, tool := range []string{"urls_add", "urls_remove"} {
			if !slices.Contains(denied, tool) {
				t.Errorf("default child with canDelegate=true: %s must be denied (got %v)", tool, denied)
			}
		}
	})

	t.Run("default child with canDelegate=false: delegate denied, job_watch kept", func(t *testing.T) {
		_, _, denied := baseSubagentToolPolicy(nil, false)
		if !slices.Contains(denied, "delegate") {
			t.Errorf("default child with canDelegate=false: delegate must be in denied list (got %v)", denied)
		}
		if slices.Contains(denied, "job_watch") {
			t.Errorf("default child with canDelegate=false: job_watch must NOT be denied — a session that can run jobs watches its own jobs (got %v)", denied)
		}
		for _, tool := range []string{"urls_add", "urls_remove"} {
			if !slices.Contains(denied, tool) {
				t.Errorf("default child with canDelegate=false: %s must be denied (got %v)", tool, denied)
			}
		}
	})

	t.Run("AllTools agent: canDelegate does not change allTools result", func(t *testing.T) {
		allTools, allowed, denied := baseSubagentToolPolicy(&plugin.Agent{AllTools: true}, false)
		if !allTools {
			t.Fatal("AllTools agent must return allTools=true")
		}
		if len(allowed) != 0 || len(denied) != 0 {
			t.Fatalf("AllTools agent must return empty allowed/denied, got allowed=%v denied=%v", allowed, denied)
		}
		// canDelegate=true must also leave AllTools case alone
		allTools2, _, _ := baseSubagentToolPolicy(&plugin.Agent{AllTools: true}, true)
		if !allTools2 {
			t.Fatal("AllTools agent with canDelegate=true must still return allTools=true")
		}
	})

	t.Run("explicit-Tools agent: canDelegate=true does NOT inject delegate into allow-list", func(t *testing.T) {
		ag := &plugin.Agent{Tools: []string{"read_file", "urls_add", "urls_remove"}}
		_, allowed, denied := baseSubagentToolPolicy(ag, true)
		if len(denied) != 0 {
			t.Fatalf("explicit-Tools agent must have no deny-list, got %v", denied)
		}
		if slices.Contains(allowed, "delegate") {
			t.Errorf("canDelegate=true must NOT inject delegate into a typed agent's allow-list (got %v)", allowed)
		}
		for _, tool := range []string{"urls_add", "urls_remove"} {
			if slices.Contains(allowed, tool) {
				t.Errorf("a typed role must not keep %s in its allow-list (got %v)", tool, allowed)
			}
		}
		// The job-supervision tools are intrinsic, not injected for delegation:
		// every allow-list carries them so a leaf can enumerate, await, inspect,
		// and stop its own promoted background job (#2645).
		for _, want := range []string{"read_file", "task_list", "job_list", "job_status", "job_stop", "job_watch"} {
			if !slices.Contains(allowed, want) {
				t.Errorf("explicit-Tools agent must contain %q in allow-list (got %v)", want, allowed)
			}
		}
	})
}

// Issue #6080: only the coordinator writes the session URL list. A stable
// delegate's frozen ceiling is computed by the policy and must not carry the
// URL tools, whichever role (including the all-tools default) it names. The
// session-init gate is covered separately by the in-process and restored-ceiling
// tests below, which bypass the ceiling.
func TestStableSubagentCeilingHasNoSessionURLTools(t *testing.T) {
	t.Parallel()
	coordinatorAgents := coordinatorWorkflowPublicAgentsForTest(t)
	for _, agentType := range []string{"", "default", "subagent", "explorer", "implementer"} {
		t.Run(agentType, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withConfig(SessionConfig{
				MaxSubagentDepth: 3,
				StateDir:         t.TempDir(),
				testOnly: testConfig{
					skipGitSnapshot:     true,
					minimalSystemPrompt: true,
					noSyncJobStore:      true,
					sandboxProber:       bwrapCapableProber(t.TempDir()),
				},
			}))
			maps.Copy(s.plugins.agents, coordinatorAgents)
			s.delegationAllowance = 1
			if s.reg.Get("urls_add") == nil {
				t.Fatal("root session does not register urls_add; the fixture no longer proves the child gate")
			}
			prepared := prepareStableChild(t, s, delegateArgs{Task: "task", AgentType: agentType})
			for _, name := range []string{"urls_add", "urls_remove"} {
				if prepared.sub.sess.reg.Get(name) != nil {
					t.Errorf("agent_type=%q: child registry has %q; only the coordinator writes session links", agentType, name)
				}
			}
			prepared.sub.sess.Close()
		})
	}
}

// The builtin default role is all-tools and an in-process spawn leaves the
// registry unrestricted, so the session-init gate is the only removal on that
// path. Issue #6080: a subagent asks its parent to add a session link.
func TestInProcessAllToolsSubagentHasNoCoordinatorOnlyTools(t *testing.T) {
	parent := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 3,
		StateDir:         t.TempDir(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       bwrapCapableProber(t.TempDir()),
		},
	}))
	if parent.reg.Get("urls_add") == nil {
		t.Fatal("root session does not register urls_add; the fixture no longer proves the child gate")
	}
	prepared, err := prepareSubagentRunForTest(parent, "default", parent.currentEnv().WorkingDirectory())
	if err != nil {
		t.Fatalf("prepare a default subagent run: %v", err)
	}
	defer prepared.disposeUnadopted()
	for _, name := range []string{"urls_add", "urls_remove"} {
		if prepared.sub.sess.reg.Get(name) != nil {
			t.Errorf("in-process all-tools subagent has %q; only the coordinator writes session links", name)
		}
	}
}

func TestApplyChildToolPolicyRefusesProtectedGrants(t *testing.T) {
	parent := newTestSession(t)
	for _, name := range []string{"ask_user", "urls_add", "urls_remove"} {
		if _, _, _, err := parent.applyChildToolPolicy(&SessionConfig{}, nil, nil, false, []string{name}); err == nil {
			t.Errorf("%s was grantable to a subagent", name)
		}
	}
}

// A delegate restored from a descriptor written before the protected-tool rule
// still carries urls_add in its frozen ceiling. The session-init gate is the
// only removal on that path, and it must leave the child without the tool.
func TestRestoredSubagentCeilingCannotServeSessionURLTools(t *testing.T) {
	child := newSession(t, withConfig(SessionConfig{
		StateDir: t.TempDir(),
		spawn: spawnConfig{
			parentSessionID: "01PARENTSESSION00000000010",
			depth:           1,
			toolNameCeiling: []string{"urls_add", "urls_remove", "read_file", "communicate", "task_list"},
		},
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       bwrapCapableProber(t.TempDir()),
		},
	}))
	for _, name := range []string{"urls_add", "urls_remove"} {
		if child.reg.Get(name) != nil {
			t.Errorf("restored child serving the old ceiling has %q; only the coordinator writes session links", name)
		}
	}
}

func TestMintBootGenerationWithoutStateDirServesWithoutCounterFile(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.stateDir = ""
	if err := s.mintBootGeneration(); err != nil {
		t.Fatal(err)
	}
	if got := s.BootGeneration(); got != "1" {
		t.Fatalf("boot generation = %q, want 1", got)
	}
}

func TestMintBootGenerationPersistsAndAdvancesWithStateDir(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.stateDir = t.TempDir()
	for _, want := range []string{"1", "2"} {
		if err := s.mintBootGeneration(); err != nil {
			t.Fatal(err)
		}
		if got := s.BootGeneration(); got != want {
			t.Fatalf("boot generation = %q, want %s", got, want)
		}
	}
}

// Launch: tool policy, ceilings and configuration.

// ---------------------------------------------------------------------------
// hasString
// ---------------------------------------------------------------------------

func TestHasString(t *testing.T) {
	t.Parallel()
	items := []string{"a", "b", "c"}
	if !hasString(items, "b") {
		t.Fatalf("expected true for existing item")
	}
	if hasString(items, "d") {
		t.Fatalf("expected false for non-existing item")
	}
	if hasString(nil, "a") {
		t.Fatalf("expected false for nil slice")
	}
}

// TestCovHasString2 covers hasString.
func TestCovHasString2(t *testing.T) {
	t.Parallel()
	if !hasString([]string{"a", "b", "c"}, "b") {
		t.Fatal("should find b")
	}
	if hasString([]string{"a", "b"}, "x") {
		t.Fatal("should not find x")
	}
	if hasString(nil, "x") {
		t.Fatal("nil should not find")
	}
}

// ---------------------------------------------------------------------------
// appendUniqueStrings
// ---------------------------------------------------------------------------

func TestAppendUniqueStrings(t *testing.T) {
	t.Parallel()
	t.Run("new items added", func(t *testing.T) {
		result := appendUniqueStrings([]string{"a"}, "b", "c")
		if want := []string{"a", "b", "c"}; !slices.Equal(result, want) {
			t.Fatalf("result = %v, want %v", result, want)
		}
	})
	t.Run("duplicates skipped", func(t *testing.T) {
		result := appendUniqueStrings([]string{"a", "b"}, "b", "c")
		if want := []string{"a", "b", "c"}; !slices.Equal(result, want) {
			t.Fatalf("result = %v, want %v", result, want)
		}
	})
	t.Run("empty and duplicate extras skipped", func(t *testing.T) {
		result := appendUniqueStrings([]string{"a"}, "", "a", "b", "")
		if want := []string{"a", "b"}; !slices.Equal(result, want) {
			t.Fatalf("result = %v, want %v", result, want)
		}
	})
	t.Run("nil base", func(t *testing.T) {
		result := appendUniqueStrings(nil, "a", "b")
		if want := []string{"a", "b"}; !slices.Equal(result, want) {
			t.Fatalf("result = %v, want %v", result, want)
		}
	})
	t.Run("no extras", func(t *testing.T) {
		result := appendUniqueStrings([]string{"a"})
		if want := []string{"a"}; !slices.Equal(result, want) {
			t.Fatalf("result = %v, want %v", result, want)
		}
	})
}

// ---------------------------------------------------------------------------
// removeStrings
// ---------------------------------------------------------------------------

func TestRemoveStrings(t *testing.T) {
	t.Parallel()
	t.Run("items removed", func(t *testing.T) {
		result := removeStrings([]string{"a", "b", "c"}, []string{"b"})
		if len(result) != 2 || result[0] != "a" || result[1] != "c" {
			t.Fatalf("result = %v", result)
		}
	})
	t.Run("no removals returns copy", func(t *testing.T) {
		result := removeStrings([]string{"a", "b"}, nil)
		if len(result) != 2 {
			t.Fatalf("expected 2, got %d", len(result))
		}
		// Should be a copy, not the same slice
		result[0] = "modified"
	})
	t.Run("empty items", func(t *testing.T) {
		result := removeStrings(nil, []string{"a"})
		if len(result) != 0 {
			t.Fatalf("expected 0, got %d", len(result))
		}
	})
	t.Run("remove all", func(t *testing.T) {
		result := removeStrings([]string{"a", "b"}, []string{"a", "b"})
		if len(result) != 0 {
			t.Fatalf("expected 0, got %d", len(result))
		}
	})
}

// TestCovRemoveStrings2 covers removeStrings.
func TestCovRemoveStrings2(t *testing.T) {
	t.Parallel()
	// No removals — copy of input.
	original := []string{"a", "b"}
	got := removeStrings(original, nil)
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("no removals: %+v", got)
	}
	got[0] = "mutated"
	if original[0] != "a" {
		t.Fatalf("no-removal result shares storage with input: input=%v", original)
	}
	// Remove some.
	got = removeStrings([]string{"a", "b", "c"}, []string{"b"})
	if len(got) != 2 || got[0] != "a" || got[1] != "c" {
		t.Fatalf("remove b: %+v", got)
	}
	// Remove nothing matching.
	got = removeStrings([]string{"a"}, []string{"x"})
	if len(got) != 1 || got[0] != "a" {
		t.Fatalf("no match: %+v", got)
	}
}

// ---------------------------------------------------------------------------
// ensureRecoveryReader
// ---------------------------------------------------------------------------

func TestEnsureRecoveryReaderNilRegistry(t *testing.T) {
	t.Parallel()
	names := []string{"read_file", "exec_command"}
	result := ensureRecoveryReader(names, nil)
	if len(result) != 2 {
		t.Fatalf("expected 2 (unchanged for nil registry), got %d", len(result))
	}
}

func TestEnsureRecoveryReaderNoRecoveryNeeded(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	names := []string{"read_file", "exec_command"}
	result := ensureRecoveryReader(names, reg)
	if len(result) != 2 {
		t.Fatalf("expected 2 (no recovery needed), got %d", len(result))
	}
}

// TestCovEnsureRecoveryReader covers ensureRecoveryReader.
func TestCovEnsureRecoveryReader(t *testing.T) {
	t.Parallel()
	// nil registry — returns names unchanged.
	got := ensureRecoveryReader([]string{"read_file", "exec_command"}, nil)
	if !slices.Equal(got, []string{"read_file", "exec_command"}) {
		t.Fatalf("nil registry tools = %v, want [read_file exec_command]", got)
	}

	// Non-nil registry without recovery requirement — unchanged.
	reg := tool.NewRegistry()
	got = ensureRecoveryReader([]string{"read_file"}, reg)
	if !slices.Equal(got, []string{"read_file"}) {
		t.Fatalf("no recovery needed: got %+v", got)
	}
}

// ---------------------------------------------------------------------------
// removeRootOnlySubagentTools
// ---------------------------------------------------------------------------

func TestRemoveRootOnlySubagentTools(t *testing.T) {
	t.Parallel()
	input := []string{"read_file", "delegate", "exec_command", "manage_worktree"}
	result := removeRootOnlySubagentTools(input)
	if want := []string{"read_file", "exec_command"}; !slices.Equal(result, want) {
		t.Fatalf("tools after root-only removal = %v, want %v", result, want)
	}
}

// TestCovRootOnlySubagentTools covers rootOnlySubagentTools.
func TestCovRootOnlySubagentTools(t *testing.T) {
	t.Parallel()
	tools := rootOnlySubagentTools()
	if want := []string{"delegate", "manage_worktree"}; !slices.Equal(tools, want) {
		t.Fatalf("root-only tools = %v, want exact ordered list %v", tools, want)
	}
}

// TestCovIsRootOnlySubagentTool covers isRootOnlySubagentTool.
func TestCovIsRootOnlySubagentTool(t *testing.T) {
	t.Parallel()
	if !isRootOnlySubagentTool("delegate") {
		t.Fatal("delegate should be root-only")
	}
	if !isRootOnlySubagentTool("manage_worktree") {
		t.Fatal("manage_worktree should be root-only")
	}
	if isRootOnlySubagentTool("read_file") {
		t.Fatal("read_file should not be root-only")
	}
}

// TestCovProtectedGrantTools covers protectedGrantTools and isProtectedGrantTool.
func TestCovProtectedGrantTools(t *testing.T) {
	t.Parallel()
	tools := protectedGrantTools()
	if want := []string{"ask_user", "urls_add", "urls_remove", startSessionToolName}; !slices.Equal(tools, want) {
		t.Fatalf("protected grant tools = %v, want exact ordered list %v", tools, want)
	}
	for _, name := range []string{"ask_user", "urls_add", "urls_remove", startSessionToolName} {
		if !isProtectedGrantTool(name) {
			t.Fatalf("%s should be protected", name)
		}
	}
	if isProtectedGrantTool("exec_command") {
		t.Fatal("exec_command should not be protected")
	}
}

// ---------------------------------------------------------------------------
// baseSubagentToolPolicy
// ---------------------------------------------------------------------------

func TestBaseSubagentToolPolicy(t *testing.T) {
	t.Parallel()
	t.Run("all_tools", func(t *testing.T) {
		t.Parallel()
		allTools, allowed, denied := baseSubagentToolPolicy(&plugin.Agent{AllTools: true}, false)
		if !allTools {
			t.Fatalf("expected allTools=true")
		}
		if allowed != nil || denied != nil {
			t.Fatalf("expected nil allowed and denied")
		}
	})
	t.Run("with_tools", func(t *testing.T) {
		t.Parallel()
		allTools, allowed, denied := baseSubagentToolPolicy(&plugin.Agent{Tools: []string{"read_file", "exec_command"}}, false)
		if allTools {
			t.Fatalf("expected allTools=false")
		}
		if denied != nil {
			t.Fatalf("expected nil denied")
		}
		for _, want := range []string{"read_file", "exec_command", "task_list", "compact_context"} {
			if !hasString(allowed, want) {
				t.Fatalf("expected %s to be in allowed: %v", want, allowed)
			}
		}
	})
	t.Run("can_delegate", func(t *testing.T) {
		t.Parallel()
		allTools, allowed, denied := baseSubagentToolPolicy(nil, true)
		if allTools {
			t.Fatalf("expected allTools=false")
		}
		if allowed != nil {
			t.Fatalf("expected nil allowed for can-delegate untyped")
		}
		for _, kept := range []string{"delegate", "job_watch"} {
			if hasString(denied, kept) {
				t.Fatalf("%s must not be denied for can-delegate untyped (got %v)", kept, denied)
			}
		}
		for _, forbidden := range []string{"ask_user", "urls_add", "urls_remove"} {
			if !hasString(denied, forbidden) {
				t.Fatalf("%s must be denied for every subagent (got %v)", forbidden, denied)
			}
		}
	})
	t.Run("no_delegate", func(t *testing.T) {
		t.Parallel()
		allTools, _, denied := baseSubagentToolPolicy(nil, false)
		if allTools {
			t.Fatalf("expected allTools=false")
		}
		if denied == nil {
			t.Fatalf("expected non-nil denied for no-delegate untyped")
		}
	})
}

// ---------------------------------------------------------------------------
// frozenSubagentToolNames / frozenDelegateSandboxMatches / localEnvPolicyName
// ---------------------------------------------------------------------------

func TestFrozenSubagentToolNames(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		allTools bool
		allowed  []string
		denied   []string
		want     []string
		checkMut bool
	}{
		{name: "all_tools", allTools: true, want: []string{"*"}},
		{name: "allowed_copied", allowed: []string{"read_file", "exec_command"}, want: []string{"read_file", "exec_command"}, checkMut: true},
		{name: "denied_only", denied: []string{"delegate"}, want: nil},
		{name: "empty", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := frozenSubagentToolNames(tc.allTools, tc.allowed, tc.denied)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("frozenSubagentToolNames() = %v, want %v", got, tc.want)
			}
			if tc.checkMut {
				got[0] = "mutated"
				if tc.allowed[0] != "read_file" {
					t.Fatalf("frozen tool names share storage with allowed input: %v", tc.allowed)
				}
			}
		})
	}
}

func TestFrozenDelegateSandboxMatches(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		got  execenv.ExecutionEnvironment
		want *delegatestore.SandboxSnapshot
		ok   bool
	}{
		{name: "nil_nil", ok: true},
		{name: "nil_want", want: &delegatestore.SandboxSnapshot{}, ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := frozenDelegateSandboxMatches(tc.got, tc.want); got != tc.ok {
				t.Fatalf("frozenDelegateSandboxMatches() = %v, want %v", got, tc.ok)
			}
		})
	}
}

func TestLocalEnvPolicyNameNonLocal(t *testing.T) {
	t.Parallel()
	if got := localEnvPolicyName(nil); got != "" {
		t.Fatalf("expected empty for non-local env, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// cloneMap
// ---------------------------------------------------------------------------

// TestCovCloneMap2 covers cloneMap.
func TestCovCloneMap2(t *testing.T) {
	t.Parallel()
	// Empty/nil — nil.
	if cloneMap(nil) != nil {
		t.Fatal("nil should return nil")
	}
	if cloneMap(map[string]any{}) != nil {
		t.Fatal("empty should return nil")
	}

	// Valid map.
	original := map[string]any{
		"key": "value",
		"num": 42.0,
		"nested": map[string]any{
			"items": []any{"first", "second"},
		},
	}
	cloned := cloneMap(original)
	if cloned["key"] != "value" || cloned["num"] != 42.0 {
		t.Fatalf("clone mismatch: %+v", cloned)
	}
	// Mutating both the outer and nested clone must not affect the source.
	cloned["key"] = "changed"
	clonedNested := cloned["nested"].(map[string]any)
	clonedNested["items"].([]any)[0] = "changed"
	originalNested := original["nested"].(map[string]any)
	if original["key"] != "value" || originalNested["items"].([]any)[0] != "first" {
		t.Fatalf("mutating deep clone changed source: %+v", original)
	}
}

// ---------------------------------------------------------------------------
// cloneShallowMap
// ---------------------------------------------------------------------------

// TestCovCloneShallowMap covers cloneShallowMap.
func TestCovCloneShallowMap(t *testing.T) {
	t.Parallel()
	// Empty/nil — nil.
	if cloneShallowMap(nil) != nil {
		t.Fatal("nil should return nil")
	}
	if cloneShallowMap(map[string]any{}) != nil {
		t.Fatal("empty should return nil")
	}

	// Valid map.
	original := map[string]any{"key": "value"}
	cloned := cloneShallowMap(original)
	if cloned["key"] != "value" {
		t.Fatalf("clone mismatch: %+v", cloned)
	}
	cloned["key"] = "changed"
	if original["key"] != "value" {
		t.Fatalf("mutating shallow clone changed source map: %+v", original)
	}
}

// ---------------------------------------------------------------------------
// sharedWorkspaceDelegateWarning / subagentNeedsCommunicateNudge / defaults
// ---------------------------------------------------------------------------

func TestSharedWorkspaceDelegateWarning_NilAndIsolation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		s         *Session
		isolation string
	}{
		{name: "nil_session", s: nil, isolation: ""},
		{name: "nil_subagents", s: &Session{}, isolation: ""},
		{name: "with_isolation", s: &Session{}, isolation: "worktree"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.s.sharedWorkspaceDelegateWarning(tc.isolation); got != "" {
				t.Fatalf("sharedWorkspaceDelegateWarning(%q) = %q, want empty", tc.isolation, got)
			}
		})
	}
}

func TestSubagentNeedsCommunicateNudge(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		agent *plugin.Agent
		want  bool
	}{
		{name: "nil_agent", agent: nil, want: true},
		{name: "builtin_subagent", agent: &plugin.Agent{PluginName: "builtin", Name: "subagent"}, want: true},
		{name: "other_agent", agent: &plugin.Agent{PluginName: "builtin", Name: "other"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := subagentNeedsCommunicateNudge(tc.agent); got != tc.want {
				t.Fatalf("subagentNeedsCommunicateNudge() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSubagentDefaultsAndRootOnlyLists(t *testing.T) {
	t.Parallel()
	if defaultSubagentInstructions == "" {
		t.Fatalf("expected non-empty defaultSubagentInstructions")
	}
	if defaultDelegatingSubagentInstructions == "" {
		t.Fatalf("expected non-empty defaultDelegatingSubagentInstructions")
	}
	if !hasString(rootOnlyJobPresenceTools, "delegate") {
		t.Fatalf("expected delegate in rootOnlyJobPresenceTools: %v", rootOnlyJobPresenceTools)
	}
	if !hasString(rootOnlyWorktreeTools, "manage_worktree") {
		t.Fatalf("expected manage_worktree in rootOnlyWorktreeTools: %v", rootOnlyWorktreeTools)
	}
}

// ---------------------------------------------------------------------------
// Delegate tool grant with nil registry
// ---------------------------------------------------------------------------

func TestDelegateToolNameCeilingNilRegistry(t *testing.T) {
	t.Parallel()
	grant := newSubagentToolGrant(nil, false, "", nil, nil, "communicate")
	if grant.ceiling(nil, nil) != nil {
		t.Fatalf("expected nil for nil registry")
	}
}

// Control: disposal and delegate supervision guards.

// ---------------------------------------------------------------------------
// subagent dispose gate
// ---------------------------------------------------------------------------

// TestTrySetDisposeGate covers trySetDisposeGate:
// returns false when running or driving, true and sets gate when quiescent.
func TestTrySetDisposeGate(t *testing.T) {
	t.Parallel()
	sub := &subagent{id: "sub_1"}
	// Quiescent subagent -> gate set, returns true.
	if !sub.trySetDisposeGate() {
		t.Fatal("quiescent subagent should set gate")
	}
	if !sub.disposeGated {
		t.Fatal("disposeGated should be true after trySetDisposeGate")
	}
	// Running subagent -> gate refused.
	sub2 := &subagent{id: "sub_2", running: true}
	if sub2.trySetDisposeGate() {
		t.Fatal("running subagent should not set gate")
	}
	if sub2.disposeGated {
		t.Fatal("disposeGated should not be set on running subagent")
	}
	// Driving subagent -> gate refused.
	sub3 := &subagent{id: "sub_3", driving: true}
	if sub3.trySetDisposeGate() {
		t.Fatal("driving subagent should not set gate")
	}
}

// TestClearDisposeGate covers clearDisposeGate:
// reverses the dispose gate set by trySetDisposeGate.
func TestClearDisposeGate(t *testing.T) {
	t.Parallel()
	sub := &subagent{id: "sub_1", disposeGated: true}
	sub.clearDisposeGate()
	if sub.disposeGated {
		t.Fatal("disposeGated should be false after clearDisposeGate")
	}
	// Clearing an already-cleared gate is a no-op.
	sub.clearDisposeGate()
	if sub.disposeGated {
		t.Fatal("disposeGated should still be false")
	}
}

// ---------------------------------------------------------------------------
// preparedSubagentRun.disposeUnadopted
// ---------------------------------------------------------------------------

func TestPreparedSubagentRunDisposeUnadoptedNil(t *testing.T) {
	t.Parallel()
	var p *preparedSubagentRun
	p.disposeUnadopted() // should be a no-op for nil
}

func TestPreparedSubagentRunDisposeUnadoptedNilSub(t *testing.T) {
	t.Parallel()
	p := &preparedSubagentRun{sub: nil}
	p.disposeUnadopted() // should be a no-op for nil sub
}

// ---------------------------------------------------------------------------
// disposeUnadoptedSubagentSession
// ---------------------------------------------------------------------------

func TestDisposeUnadoptedSubagentSessionNil(t *testing.T) {
	t.Parallel()
	disposeUnadoptedSubagentSession(nil) // should be a no-op
}

// ---------------------------------------------------------------------------
// Session delegate supervision guards
// ---------------------------------------------------------------------------

// TestCovHasPendingDelegateAttentionArmRetry_NilSession covers
// hasPendingDelegateAttentionArmRetry.
func TestCovHasPendingDelegateAttentionArmRetry_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.hasPendingDelegateAttentionArmRetry() {
		t.Fatal("nil session should return false")
	}
}

// TestCovHasPendingDelegateAttentionArmRetry_NoArms covers with no arms.
func TestCovHasPendingDelegateAttentionArmRetry_NoArms(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.hasPendingDelegateAttentionArmRetry() {
		t.Fatal("no arms should return false")
	}
}

// TestCovPendingDelegateAttentionIDs_NilSession covers
// pendingDelegateAttentionIDs.
func TestCovPendingDelegateAttentionIDs_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	ids, err := s.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("nil session: %v", err)
	}
	if ids != nil {
		t.Fatal("nil session should return nil ids")
	}
}

// TestCovDelegateRowsForSession_NilSession covers
// delegateRowsForSession.
func TestCovDelegateRowsForSession_NilSession(t *testing.T) {
	t.Parallel()
	if got := delegateRowsForSession(nil, false); got != nil {
		t.Fatal("nil session should return nil")
	}
	// No controller.
	s := &Session{}
	if got := delegateRowsForSession(s, false); got != nil {
		t.Fatal("no controller should return nil")
	}
}

// Completion: salvage and follow-up projections.

// ---------------------------------------------------------------------------
// delegateSalvagedDraftNote constant
// ---------------------------------------------------------------------------

func TestDelegateSalvagedDraftNote(t *testing.T) {
	t.Parallel()
	if delegateSalvagedDraftNote == "" {
		t.Fatalf("expected non-empty constant")
	}
}

// ---------------------------------------------------------------------------
// followUpProvenance
// ---------------------------------------------------------------------------

// TestCovFollowUpProvenance covers followUpProvenance: nil subagent and nil session.
func TestCovFollowUpProvenance(t *testing.T) {
	t.Parallel()
	// nil subagent — returns clone of input.
	var a *subagent
	input := &provenance.Causal{
		WatchKeys:      []provenance.WatchKey{{WatchID: "watch_original", WatchGeneration: "generation_original"}},
		Chain:          []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_original"}},
		ChainTruncated: true,
	}
	wantInput := &provenance.Causal{
		WatchKeys:      []provenance.WatchKey{{WatchID: "watch_original", WatchGeneration: "generation_original"}},
		Chain:          []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_original"}},
		ChainTruncated: true,
	}
	got := a.followUpProvenance(input)
	if got == nil || !reflect.DeepEqual(got, wantInput) {
		t.Fatalf("nil-subagent provenance = %#v, want %#v", got, wantInput)
	}
	got.WatchKeys[0].WatchID = "watch_mutated"
	got.Chain[0].DeliveryID = "delivery_mutated"
	got.ChainTruncated = false
	if !reflect.DeepEqual(input, wantInput) {
		t.Fatalf("nil-subagent result shares storage with input: got %#v, want %#v", input, wantInput)
	}

	// Non-nil subagent with nil sess — returns clone of input.
	a = &subagent{}
	got = a.followUpProvenance(input)
	if got == nil || !reflect.DeepEqual(got, wantInput) {
		t.Fatalf("nil-session provenance = %#v, want %#v", got, wantInput)
	}
	got.WatchKeys[0].WatchGeneration = "generation_mutated"
	got.Chain[0].Kind = "mutated"
	got.ChainTruncated = false
	if !reflect.DeepEqual(input, wantInput) {
		t.Fatalf("nil-session result shares storage with input: got %#v, want %#v", input, wantInput)
	}

	// nil input — nil result (Clone(nil) is nil).
	got = a.followUpProvenance(nil)
	if got != nil {
		t.Fatal("nil input should return nil")
	}
}

// ---------------------------------------------------------------------------
// subagent time fields
// ---------------------------------------------------------------------------

func TestSubagentTimeFields(t *testing.T) {
	t.Parallel()
	now := time.Now()
	sub := &subagent{
		createdAt: now,
		startedAt: now,
	}
	if !sub.createdAt.Equal(now) || !sub.startedAt.Equal(now) {
		t.Fatalf("time fields wrong: %+v", sub)
	}
}

func TestS5Cov_LocalEnvPolicyName(t *testing.T) {
	t.Parallel()
	cases := map[execenv.EnvVarPolicy]string{
		execenv.EnvPolicyAll:      "all",
		execenv.EnvPolicyNone:     "none",
		execenv.EnvPolicyCoreOnly: "core_only",
		execenv.EnvPolicyDefault:  "default",
	}
	for policy, want := range cases {
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		env.EnvPolicy = policy
		if got := localEnvPolicyName(env); got != want {
			t.Errorf("localEnvPolicyName(%v) = %q, want %q", policy, got, want)
		}
	}
	// A non-local environment has no policy label.
	if got := localEnvPolicyName(nil); got != "" {
		t.Errorf("nil env policy name = %q, want empty", got)
	}
}

// uncomparableEnv is an execution environment Go cannot compare with `==`: a
// struct VALUE carrying a map. Nothing calls its methods; the embedded
// interface is there to satisfy the type.
type uncomparableEnv struct {
	execenv.ExecutionEnvironment
	roots map[string]string
}

// Environment ownership is decided by identity — a child settles the
// environment it holds unless that is the very object its live parent works in
// — so the comparison has to answer for any environment a session can run on,
// including a double whose dynamic type `==` refuses to compare.
func TestS5Cov_SameEnvironment(t *testing.T) {
	t.Parallel()
	first := execenv.NewLocalExecutionEnvironment(t.TempDir())
	second := execenv.NewLocalExecutionEnvironment(t.TempDir())
	if !sameEnvironment(first, first) {
		t.Error("an environment is not the same as itself")
	}
	if sameEnvironment(first, second) {
		t.Error("two distinct environments compared equal")
	}
	if sameEnvironment(first, first.WithWorkingDirectory(t.TempDir())) {
		t.Error("a clone compared equal to the environment it was built from")
	}
	if !sameEnvironment(nil, nil) {
		t.Error("two absent environments are not the same")
	}
	if sameEnvironment(first, nil) || sameEnvironment(nil, first) {
		t.Error("an environment compared equal to none at all")
	}
	// `==` would panic on this pair rather than answer.
	one := uncomparableEnv{roots: map[string]string{"a": "b"}}
	if sameEnvironment(one, one) {
		t.Error("an environment nothing can alias compared equal")
	}
	if sameEnvironment(first, one) {
		t.Error("environments of different types compared equal")
	}
}

// w3init_stopHookSession builds a subagent whose session carries a SubagentStop
// command hook emitting the given JSON, so runSubagentStopHook can be exercised.
func w3init_stopHookSession(t *testing.T, hookJSON string) (*subagent, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("continued") })
	subSess := newSession(t, withAdapter(adapter))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "printf '%s' '" + hookJSON + "'",
		Timeout: 5,
	})
	subSess.hookRunner = runner
	return &subagent{id: subSess.id, sess: subSess, status: SubagentRunning}, adapter
}

// A block starts one follow-up turn whose input is the hook's reason, or a
// default when it gave none, with the hook's model context beside it. The run's
// result is that turn's reply.
func TestW3Init_RunSubagentStopHook_BlockedContinues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, hookJSON string
		wantInput      []string
	}{
		{
			name:      "reason and context",
			hookJSON:  `{"decision":"block","reason":"address the feedback","hookSpecificOutput":{"additionalContext":"model context note"},"systemMessage":"user visible note"}`,
			wantInput: []string{"address the feedback", "model context note"},
		},
		{name: "no reason", hookJSON: `{"decision":"block"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sub, adapter := w3init_stopHookSession(t, tc.hookJSON)
			out, err := sub.runSubagentStopHook(context.Background(), "done", nil, nil)
			if err != nil || out != "continued" {
				t.Fatalf("runSubagentStopHook = (%q, %v), want the follow-up turn's reply", out, err)
			}
			requests := adapter.Requests()
			if len(requests) != 1 {
				t.Fatalf("follow-up requests = %d, want 1", len(requests))
			}
			var input strings.Builder
			for _, msg := range requests[0].Messages {
				if msg.Role == llm.RoleUser {
					input.WriteString(msg.Text())
				}
			}
			for _, want := range tc.wantInput {
				if !strings.Contains(input.String(), want) {
					t.Errorf("follow-up input %q lacks %q", input.String(), want)
				}
			}
			sub.sess.mu.Lock()
			turns := slices.Clone(sub.sess.history)
			sub.sess.mu.Unlock()
			i := slices.IndexFunc(turns, func(turn schema.Turn) bool { return turn.Kind == schema.TurnUserInput })
			if i < 0 || strings.TrimSpace(turns[i].Message.Text()) == "" {
				t.Error("follow-up turn has no input")
			}
		})
	}
}

// TestCovFatalRunGatedSnapshot covers fatalRunGatedSnapshot.
func TestCovFatalRunGatedSnapshot(t *testing.T) {
	t.Parallel()
	// Nil subagent.
	var a *subagent
	if a.fatalRunGatedSnapshot() {
		t.Fatal("nil subagent should return false")
	}

	// Non-nil with flag false.
	a = &subagent{}
	if a.fatalRunGatedSnapshot() {
		t.Fatal("false flag should return false")
	}

	// Non-nil with flag true.
	a = &subagent{fatalRunGated: true}
	if !a.fatalRunGatedSnapshot() {
		t.Fatal("true flag should return true")
	}
}

// TestCovChildFatalRunGated covers childFatalRunGated.
func TestCovChildFatalRunGated(t *testing.T) {
	t.Parallel()
	// Nil session.
	var s *Session
	if s.childFatalRunGated("child1") {
		t.Fatal("nil session should return false")
	}

	// Empty child session ID.
	s = &Session{}
	if s.childFatalRunGated("") {
		t.Fatal("empty child should return false")
	}

	s.subagents = newSubagentManager(nil)
	child := &subagent{id: "child1", fatalRunGated: true}
	s.subagents.track(child)
	if !s.childFatalRunGated("child1") {
		t.Fatal("tracked fatal-gated child should return true")
	}
	if s.childFatalRunGated("other") {
		t.Fatal("unknown child should return false")
	}
}

// TestClassifyRunEnd pins the shared run-end taxonomy table: for every input
// class in the matrix (nil, canceled, wrapped canceled, bare-text,
// empty-response, each budget type, generic error, joined combos) and both
// cancelRequested values, the settlement-mode, fatality, status, and
// exhaustion-payload projections must match the pre-refactor per-site logic:
//
//   - delegateSettlementModeForRun: terminal iff cancelRequested,
//     budget-exhausted, or any error outside {nil, bare-text,
//     empty-response}. Budget exhaustion is tested BEFORE the
//     bare-text/empty-response sentinels, so Join(bareText, exhaustion)
//     settles terminally.
//   - delegateFatalRun: fatal iff err non-nil AND NOT (canceled,
//     bare-text, empty-response, budget-exhausted). cancelRequested is not an
//     input — a cancellation without ctx.Canceled is NOT fatal.
//   - (*subagent).run final-status switch: Cancelled iff cancelRequested AND
//     errors.Is(err, context.Canceled); else Exhausted iff budget-exhausted
//     (with the exhaustion payload exposed for the a.err overwrite); else
//     Failed iff err non-nil; else Completed.
func TestClassifyRunEnd(t *testing.T) {
	t.Parallel()
	turnsExhausted := &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 23, Resumable: false}
	toolRoundsExhausted := &budgetExhaustionError{Budget: exhaustedBudgetToolRounds, Limit: 17, Resumable: true}
	wrappedCanceled := fmt.Errorf("provider stream: %w", context.Canceled)
	wrappedBareText := fmt.Errorf("round ended: %w", errBareTextWithoutResultTool)
	joinedExhaustionAndCanceled := errors.Join(toolRoundsExhausted, context.Canceled)
	joinedGenericAndCanceled := errors.Join(errors.New("boom"), context.Canceled)
	joinedGenericAndBareText := errors.Join(errors.New("boom"), errBareTextWithoutResultTool)
	joinedBareTextAndExhaustion := errors.Join(errBareTextWithoutResultTool, turnsExhausted)

	cases := []struct {
		name       string
		err        error
		cancel     bool
		mode       delegateSettlementMode
		fatal      bool
		status     SubagentStatus
		exhaustion *budgetExhaustionError
	}{
		// --- cancelRequested = false ---
		{name: "nil", err: nil, cancel: false, mode: delegateSettlementOrdinary, fatal: false, status: SubagentCompleted},
		{name: "canceled", err: context.Canceled, cancel: false, mode: delegateSettlementTerminal, fatal: false, status: SubagentFailed},
		{name: "wrapped canceled", err: wrappedCanceled, cancel: false, mode: delegateSettlementTerminal, fatal: false, status: SubagentFailed},
		{name: "bare text", err: errBareTextWithoutResultTool, cancel: false, mode: delegateSettlementOrdinary, fatal: false, status: SubagentFailed},
		{name: "wrapped bare text", err: wrappedBareText, cancel: false, mode: delegateSettlementOrdinary, fatal: false, status: SubagentFailed},
		{name: "empty response", err: errEmptyResponseExhausted, cancel: false, mode: delegateSettlementOrdinary, fatal: false, status: SubagentFailed},
		{name: "turns exhaustion", err: turnsExhausted, cancel: false, mode: delegateSettlementTerminal, fatal: false, status: SubagentExhausted, exhaustion: turnsExhausted},
		{name: "tool-rounds exhaustion", err: toolRoundsExhausted, cancel: false, mode: delegateSettlementTerminal, fatal: false, status: SubagentExhausted, exhaustion: toolRoundsExhausted},
		{name: "generic error", err: errors.New("boom"), cancel: false, mode: delegateSettlementTerminal, fatal: true, status: SubagentFailed},
		{name: "joined exhaustion+canceled", err: joinedExhaustionAndCanceled, cancel: false, mode: delegateSettlementTerminal, fatal: false, status: SubagentExhausted, exhaustion: toolRoundsExhausted},
		{name: "joined generic+canceled", err: joinedGenericAndCanceled, cancel: false, mode: delegateSettlementTerminal, fatal: false, status: SubagentFailed},
		{name: "joined generic+bare-text", err: joinedGenericAndBareText, cancel: false, mode: delegateSettlementOrdinary, fatal: false, status: SubagentFailed},
		// Exhaustion precedence over the bare-text sentinel in settlement mode.
		{name: "joined bare-text+exhaustion", err: joinedBareTextAndExhaustion, cancel: false, mode: delegateSettlementTerminal, fatal: false, status: SubagentExhausted, exhaustion: turnsExhausted},

		// --- cancelRequested = true ---
		// Mode is terminal regardless of err; status Cancelled additionally
		// requires errors.Is(err, context.Canceled). Fatality never depends
		// on cancelRequested (a cancel without ctx.Canceled is not fatal).
		{name: "cancel with nil err", err: nil, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentCompleted},
		{name: "cancel with canceled err", err: context.Canceled, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentCancelled},
		{name: "cancel with wrapped canceled err", err: wrappedCanceled, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentCancelled},
		{name: "cancel with bare text", err: errBareTextWithoutResultTool, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentFailed},
		{name: "cancel with empty response", err: errEmptyResponseExhausted, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentFailed},
		// Budget exhaustion wins the status projection over the cancel
		// branch ONLY when the error is not ctx.Canceled (the original
		// switch ordered Cancelled first). A cancelled run carries NO
		// exhaustion payload — the caller's a.err overwrite keys on payload
		// presence, so the joined error must be kept verbatim.
		{name: "cancel with turns exhaustion", err: turnsExhausted, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentExhausted, exhaustion: turnsExhausted},
		{name: "cancel with tool-rounds exhaustion", err: toolRoundsExhausted, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentExhausted, exhaustion: toolRoundsExhausted},
		{name: "cancel with generic err", err: errors.New("boom"), cancel: true, mode: delegateSettlementTerminal, fatal: true, status: SubagentFailed},
		{name: "cancel with joined exhaustion+canceled", err: joinedExhaustionAndCanceled, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentCancelled},
		{name: "cancel with joined generic+canceled", err: joinedGenericAndCanceled, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentCancelled},
		{name: "cancel with joined generic+bare-text", err: joinedGenericAndBareText, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentFailed},
		{name: "cancel with joined bare-text+exhaustion", err: joinedBareTextAndExhaustion, cancel: true, mode: delegateSettlementTerminal, fatal: false, status: SubagentExhausted, exhaustion: turnsExhausted},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cls := classifyRunEnd(tc.err, tc.cancel)
			if cls.mode != tc.mode {
				t.Errorf("mode = %v, want %v", cls.mode, tc.mode)
			}
			if cls.fatal != tc.fatal {
				t.Errorf("fatal = %v, want %v", cls.fatal, tc.fatal)
			}
			if cls.status != tc.status {
				t.Errorf("status = %q, want %q", cls.status, tc.status)
			}
			if cls.exhaustion != tc.exhaustion {
				t.Errorf("exhaustion = %v, want %v", cls.exhaustion, tc.exhaustion)
			}
		})
	}
}

// TestClassifyRunEndProjectionsMatchLegacySites cross-checks the classifier
// against the original per-site logic over an expanded join matrix, guarding
// the behavior-preserving property directly rather than only the pinned
// table above.
func TestClassifyRunEndProjectionsMatchLegacySites(t *testing.T) {
	t.Parallel()
	baseErrs := []error{
		nil,
		context.Canceled,
		errBareTextWithoutResultTool,
		errEmptyResponseExhausted,
		errors.New("generic"),
		&budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 23, Resumable: false},
		&budgetExhaustionError{Budget: exhaustedBudgetToolRounds, Limit: 17, Resumable: true},
	}
	extras := []error{nil, context.Canceled, errBareTextWithoutResultTool, errors.New("other")}
	for _, base := range baseErrs {
		for _, extra := range extras {
			joined := base
			if extra != nil {
				if base == nil {
					joined = extra
				} else {
					joined = errors.Join(base, extra)
				}
			}
			// Loop-invariant precomputations for both cancelRequested values.
			_, exhausted := budgetExhaustionFromError(joined)
			wantFatal := joined != nil &&
				!errors.Is(joined, context.Canceled) &&
				!errors.Is(joined, errBareTextWithoutResultTool) &&
				!errors.Is(joined, errEmptyResponseExhausted) &&
				!exhausted
			exhaustion, budgetExhausted := budgetExhaustionFromError(joined)
			for _, cancelRequested := range []bool{false, true} {
				cls := classifyRunEnd(joined, cancelRequested)

				// Site 1: delegateSettlementModeForRun (subagents.go).
				wantMode := delegateSettlementTerminal
				if !cancelRequested {
					_, exhausted := budgetExhaustionFromError(joined)
					if !exhausted && (joined == nil ||
						errors.Is(joined, errBareTextWithoutResultTool) || errors.Is(joined, errEmptyResponseExhausted)) {
						wantMode = delegateSettlementOrdinary
					}
				}
				if cls.mode != wantMode {
					t.Errorf("err=%v cancel=%t: mode=%v, want %v", joined, cancelRequested, cls.mode, wantMode)
				}

				// Site 2: delegateFatalRun (subagents.go).
				if cls.fatal != wantFatal {
					t.Errorf("err=%v cancel=%t: fatal=%v, want %v", joined, cancelRequested, cls.fatal, wantFatal)
				}

				// Site 3: the final-status switch in (*subagent).run.
				var wantStatus SubagentStatus
				switch {
				case cancelRequested && errors.Is(joined, context.Canceled):
					wantStatus = SubagentCancelled
				case budgetExhausted:
					wantStatus = SubagentExhausted
				case joined != nil:
					wantStatus = SubagentFailed
				default:
					wantStatus = SubagentCompleted
				}
				if cls.status != wantStatus {
					t.Errorf("err=%v cancel=%t: status=%q, want %q", joined, cancelRequested, cls.status, wantStatus)
				}
				wantExhaustion := exhaustion
				if wantStatus != SubagentExhausted {
					wantExhaustion = nil
				}
				if cls.exhaustion != wantExhaustion {
					t.Errorf("err=%v cancel=%t: exhaustion payload = %v, want %v", joined, cancelRequested, cls.exhaustion, wantExhaustion)
				}
			}
		}
	}
}

// TestCovDelegateSettlementModeForRun covers delegateSettlementModeForRun.
func TestCovDelegateSettlementModeForRun(t *testing.T) {
	t.Parallel()
	// cancelRequested — terminal.
	if delegateSettlementModeForRun(nil, true) != delegateSettlementTerminal {
		t.Fatal("cancelRequested should be terminal")
	}
	// Budget exhaustion is terminal even when its descriptor says resumable.
	exhausted := &budgetExhaustionError{Budget: exhaustedBudgetToolRounds, Limit: 4, Resumable: true}
	if delegateSettlementModeForRun(exhausted, false) != delegateSettlementTerminal {
		t.Fatal("budget exhaustion should be terminal")
	}
	// nil error, not cancelled — ordinary.
	if delegateSettlementModeForRun(nil, false) != delegateSettlementOrdinary {
		t.Fatal("nil error should be ordinary")
	}
	// errBareTextWithoutResultTool — ordinary.
	if delegateSettlementModeForRun(errBareTextWithoutResultTool, false) != delegateSettlementOrdinary {
		t.Fatal("errBareTextWithoutResultTool should be ordinary")
	}
	// errEmptyResponseExhausted — ordinary.
	if delegateSettlementModeForRun(errEmptyResponseExhausted, false) != delegateSettlementOrdinary {
		t.Fatal("errEmptyResponseExhausted should be ordinary")
	}
	// Generic error — terminal.
	if delegateSettlementModeForRun(errors.New("boom"), false) != delegateSettlementTerminal {
		t.Fatal("generic error should be terminal")
	}
}

// TestCovDelegateFatalRun covers delegateFatalRun.
func TestCovDelegateFatalRun2(t *testing.T) {
	t.Parallel()
	// nil error — not fatal.
	if delegateFatalRun(nil) {
		t.Fatal("nil should not be fatal")
	}
	// context.Canceled — not fatal.
	if delegateFatalRun(context.Canceled) {
		t.Fatal("context.Canceled should not be fatal")
	}
	// errBareTextWithoutResultTool — not fatal.
	if delegateFatalRun(errBareTextWithoutResultTool) {
		t.Fatal("errBareTextWithoutResultTool should not be fatal")
	}
	// errEmptyResponseExhausted — not fatal.
	if delegateFatalRun(errEmptyResponseExhausted) {
		t.Fatal("errEmptyResponseExhausted should not be fatal")
	}
	// Generic error — fatal.
	if !delegateFatalRun(errors.New("boom")) {
		t.Fatal("generic error should be fatal")
	}
}

// waitForDriveCount waits for the drive-down budget counter to reach want.
func waitForDriveCount(t *testing.T, c *supervision.TreeCounter, want int64) {
	t.Helper()
	waitForCount(t, "drive counter", c, want)
}

func waitForCount(t *testing.T, name string, c *supervision.TreeCounter, want int64) {
	t.Helper()
	testwait.UntilSeen(t, fmt.Sprintf("%s = %d", name, want), func() (bool, string) {
		got, _ := c.Occupancy()
		return got == want, strconv.FormatInt(got, 10)
	})
}

// waitForControllerTurns waits for the delegate controller's admitted job-turn
// count to reach want. Controller slots are reserved and released around run
// finalization, so the count is observed asynchronously.
func waitForControllerTurns(t *testing.T, c *delegateTreeController, want int64) {
	t.Helper()
	testwait.UntilSeen(t, fmt.Sprintf("controller turns = %d", want), func() (bool, string) {
		got, _ := c.admittedTurns()
		return got == want, strconv.FormatInt(got, 10)
	})
}

// TestReserveTreeSlot_NilSession covers the nil-session guard on the live
// session reservation adapter: an unminted counter leaves the session
// unbounded.
func TestReserveTreeSlot_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	slot, ok := s.reserveDriveSlot()
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil session")
	}
}

// TestReserveTreeSlot_NilCounter covers the nil-counter guard on the live
// session reservation adapter: an unminted counter leaves the session
// unbounded.
func TestReserveTreeSlot_NilCounter(t *testing.T) {
	t.Parallel()
	s := &Session{}
	slot, ok := s.reserveDriveSlot()
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil counter")
	}
}

// TestReserveDriveSlot_NilSession covers the nil-session guard.
func TestReserveDriveSlot_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	slot, ok := s.reserveDriveSlot()
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil session")
	}
}

// TestReserveDriveSlot_NilCounter covers the nil-counter guard.
func TestReserveDriveSlot_NilCounter(t *testing.T) {
	t.Parallel()
	s := &Session{}
	slot, ok := s.reserveDriveSlot()
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil counter")
	}
}

// TestTreeCounterSharedAcrossTree verifies that a child session's driveCounter
// is the SAME pointer as the one threaded through the root's spawnConfig.
// Reservations made on the root counter are visible via the child session's
// counter because they share a pointer.
//
// Approach: construct a root session (parentSessionID == "") and a child
// session (parentSessionID set), both built via NewSession. The root mints a
// fresh driveCounter; the child inherits the pointer via cfg.spawn.driveCounter.
// Assert both sessions hold the same pointer.
func TestTreeCounterSharedAcrossTree(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	c := llm.NewClient()
	env := execenv.NewLocalExecutionEnvironment(workDir)

	// Build a root session — parentSessionID == "" triggers minting.
	rootCfg := SessionConfig{
		StateDir: stateDir,
	}
	root, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, rootCfg)
	if err != nil {
		t.Fatalf("NewSession (root): %v", err)
	}
	defer root.Close()

	rootCounter := root.driveCounter
	if rootCounter == nil {
		t.Fatal("root session driveCounter is nil; expected a minted counter")
	}

	// Build a child session carrying the root's counter pointer.
	childStateDir := t.TempDir()
	childCfg := SessionConfig{
		StateDir: childStateDir,
	}
	childCfg.spawn.parentSessionID = "root-session-id"
	childCfg.spawn.depth = 1
	childCfg.spawn.driveCounter = rootCounter

	child, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, childCfg)
	if err != nil {
		t.Fatalf("NewSession (child): %v", err)
	}
	defer child.Close()

	// The child must hold the SAME pointer.
	if child.driveCounter != rootCounter {
		t.Fatalf("child driveCounter %p != root driveCounter %p; pointer not shared", child.driveCounter, rootCounter)
	}

	// Demonstrate shared state: reserve via root counter, verify child counter
	// (same pointer) reflects the reservation.
	reservation := rootCounter.Reserve()
	if reservation == nil {
		t.Fatal("root counter reserve: expected a reservation")
	}
	if inUse, _ := child.driveCounter.Occupancy(); inUse != 1 {
		t.Fatalf("child counter occupancy = %d after root reserve, want 1", inUse)
	}
	// child.driveCounter IS rootCounter, so the count is already reflected.
	// Release to keep the counter balanced.
	reservation.Release()
}

// TestDriveAtCapacityDoesNotLaunchOrSettle proves the drive-budget/§3
// interaction: when the drive budget is at capacity, a drive does NOT launch
// (driveSubagentNotificationTurn returns false), does NOT settle, and the
// child's durable signal persists so the next loop boundary retries (spec §3:
// the ledger is durable; no retry daemon).
func TestDriveAtCapacityDoesNotLaunchOrSettle(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(_ llm.Request) llm.Response { return agenttest.FinalResponse("coordinator idle") }, func(_ llm.Request) llm.Response { return agenttest.FinalResponse("must not run") }))
	sess := newSession(t, withClient(c), withConfig(SessionConfig{MaxSubagentDepth: 2, StateDir: t.TempDir()}))

	coord := sess.createDelegate(context.Background(), delegateArgs{
		Task: "coordinate",
	})
	if coord.Err != nil {
		t.Fatalf("createDelegate (coordinator): %v", coord.Err)
	}
	waitForRuntimeSubagent(t, sess, coord.ChildSessionID)

	coordSub := sess.subagents.get(coord.ChildSessionID)
	if coordSub == nil || coordSub.sess == nil {
		t.Fatalf("coordinator subagent %q not found", coord.ChildSessionID)
	}
	enqueueCompletedJobNotification(t, coordSub.sess, "worker-1")
	if got := coordSub.sess.peekNotifications(); got == 0 {
		t.Fatal("coordinator has no pending notification; test setup failed")
	}

	// Saturate the drive budget directly so the drive cannot claim a slot.
	sess.driveCounter = supervision.NewTreeCounter(1)
	slot, ok := sess.reserveDriveSlot()
	if !ok {
		t.Fatal("manual saturating drive reserve failed")
	}

	if sess.driveSubagentNotificationTurn(coordSub) {
		t.Fatal("driveSubagentNotificationTurn returned true at capacity; the drive must not launch")
	}
	// No slot was consumed by the (rejected) drive — still exactly 1 held.
	if got, _ := sess.driveCounter.Occupancy(); got != 1 {
		t.Fatalf("drive counter = %d after rejected drive, want 1 (drive reserved nothing)", got)
	}
	// The durable signal persists: the coordinator's queued notification is not
	// drained or settled, so a later boundary (with a free slot) can retry.
	if got := coordSub.sess.peekNotifications(); got == 0 {
		t.Fatal("coordinator's pending notification was drained by a drive that should not have launched")
	}

	// Free one slot; the retry now launches and drains the signal.
	slot.Release()
	if !sess.driveSubagentNotificationTurn(coordSub) {
		t.Fatal("driveSubagentNotificationTurn returned false after a slot freed; the retry should launch")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && coordSub.sess.peekNotifications() != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := coordSub.sess.peekNotifications(); got != 0 {
		t.Fatalf("coordinator still has %d pending after the retry drive drained it", got)
	}
}

// TestRestoredRootMintsTreeCounter proves that restoring a ROOT session through
// the real restore path mints the tree-wide drive counter, so the drive budget
// is operative after a process restart. It also preserves the resolved
// controller-free turn cap for reused metadata with absent limits.
func TestRestoredRootMintsTreeCounter(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	meta := schema.SessionMeta{
		ID:        "01TESTRESTORECOUNTER",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if restored.driveCounter == nil {
		t.Fatal("restored root driveCounter is nil; expected a minted counter (drive budget inoperative after restart)")
	}
	if got := counterLimit(restored.driveCounter); got != defaultMaxConcurrentDriveTurns {
		t.Fatalf("restored root drive limit = %d, want %d", got, defaultMaxConcurrentDriveTurns)
	}
	if restored.cfg.MaxConcurrentDelegateTurns != defaultMaxConcurrentDelegateTurns {
		t.Fatalf("restored root turn limit = %d, want %d", restored.cfg.MaxConcurrentDelegateTurns, defaultMaxConcurrentDelegateTurns)
	}
}

// TestTreeCounterConfigurableCapAndErrorText pins the configured cap and the
// formatted capacity error: the text names the live cap, preserves the
// tree_at_capacity prefix token and trailing-period guidance, and matches the
// errTreeAtCapacity sentinel via errors.Is.
func TestTreeCounterConfigurableCapAndErrorText(t *testing.T) {
	t.Parallel()
	c := supervision.NewTreeCounter(3)
	for i := range 3 {
		if c.Reserve() == nil {
			t.Fatalf("reserve %d failed below cap 3", i+1)
		}
	}
	if c.Reserve() != nil {
		t.Fatal("reserve succeeded at cap 3")
	}
	err := &treeCapacityError{cap: 3}
	want := "tree_at_capacity: 3 delegate turn slots in use across this session tree (0 delegate jobs, 0 drive turns). " +
		"Wait for completions to free slots, job_stop work you no longer need, or narrow your fan-out and retry."
	if err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, errTreeAtCapacity) {
		t.Fatal("treeCapacityError does not match errTreeAtCapacity via errors.Is")
	}
}

// TestTreeCapacityErrorOccupancyClause pins the occupancy breakdown in the
// formatted capacity error: the text names the cap and the job/drive split.
func TestTreeCapacityErrorOccupancyClause(t *testing.T) {
	t.Parallel()
	err := &treeCapacityError{cap: 50, jobs: 12, drives: 4}
	want := "tree_at_capacity: 50 delegate turn slots in use across this session tree (12 delegate jobs, 4 drive turns). " +
		"Wait for completions to free slots, job_stop work you no longer need, or narrow your fan-out and retry."
	if err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, errTreeAtCapacity) {
		t.Fatal("treeCapacityError lost errTreeAtCapacity matching")
	}
}

// TestTreeCapacityErrorForReadsDriveBudget pins the occupancy-honesty rule:
// job turns are admitted by the controller and notification drives reserve on
// the separate driveCounter, so capacity reporting must source its drive
// figure from the drive budget as well as the controller's attention drives.
func TestTreeCapacityErrorForReadsDriveBudget(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 2,
		StateDir:         t.TempDir(),
	}))
	s.delegateController.mu.Lock()
	reserved := s.delegateController.reserveCapacityLocked(delegateTurnCapacity)
	s.delegateController.mu.Unlock()
	if !reserved {
		t.Fatal("tree reserve failed")
	}
	t.Cleanup(func() {
		s.delegateController.mu.Lock()
		s.delegateController.releaseCapacityLocked(delegateTurnCapacity)
		s.delegateController.mu.Unlock()
	})
	for range 3 {
		slot, ok := s.reserveDriveSlot()
		if !ok {
			t.Fatal("drive reserve failed")
		}
		t.Cleanup(slot.Release)
	}
	occ := turnSlotOccupancyOf(s)
	if occ == nil {
		t.Fatal("occupied tree has no turn slots")
	}
	err := &treeCapacityError{cap: occ.Cap, jobs: occ.Jobs, drives: occ.Drives}
	want := "tree_at_capacity: 50 delegate turn slots in use across this session tree (1 delegate jobs, 3 drive turns). " +
		"Wait for completions to free slots, job_stop work you no longer need, or narrow your fan-out and retry."
	if err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, errTreeAtCapacity) {
		t.Fatal("capacity error lost errTreeAtCapacity matching")
	}
}

// TestTurnSlotOccupancyShowsDriveOnlyTree pins the job_list/status surface:
// with zero spawn slots held but drive turns in flight, occupancy is still
// reported (not elided), and the drive figure comes from the drive budget.
func TestTurnSlotOccupancyShowsDriveOnlyTree(t *testing.T) {
	t.Parallel()
	s := &Session{
		driveCounter: supervision.NewTreeCounter(defaultMaxConcurrentDriveTurns),
	}
	if occ := turnSlotOccupancyOf(s); occ != nil {
		t.Fatalf("idle tree should report no occupancy, got %+v", occ)
	}
	if _, ok := s.reserveDriveSlot(); !ok {
		t.Fatal("drive reserve failed")
	}
	occ := turnSlotOccupancyOf(s)
	if occ == nil {
		t.Fatal("drive-held tree must report occupancy, got nil")
	}
	if occ.InUse != 0 || occ.Jobs != 0 || occ.Drives != 1 || occ.Cap != 50 {
		t.Fatalf("occupancy = %+v, want InUse=0 Jobs=0 Drives=1 Cap=50", occ)
	}
}

// TestTurnSlotOccupancySumsControllerAndLegacyDrives pins the drive figure to
// both live drive paths: attention drives reserve on the delegate controller
// and legacy notification drives reserve on driveCounter. A controller session
// must sum both so drive-only trees report occupancy instead of eliding it.
func TestTurnSlotOccupancySumsControllerAndLegacyDrives(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_drive_slots"
		delegateID  = "dlg_target"
		attentionID = "attention-drive-slot"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	runtime.owningDelegateID = delegateID
	s := &Session{
		delegateController: c,
		driveCounter:       supervision.NewTreeCounter(defaultMaxConcurrentDriveTurns),
	}
	if occ := turnSlotOccupancyOf(s); occ != nil {
		t.Fatalf("idle tree should report no occupancy, got %+v", occ)
	}
	reservation, err := c.ReserveAttention(runtime, attentionID)
	if err != nil {
		t.Fatalf("ReserveAttention: %v", err)
	}
	t.Cleanup(func() {
		if err := c.AbortStart(reservation); err != nil {
			t.Errorf("AbortStart: %v", err)
		}
	})
	occ := turnSlotOccupancyOf(s)
	if occ == nil {
		t.Fatal("controller drive must report occupancy, got nil")
	}
	if occ.InUse != 0 || occ.Jobs != 0 || occ.Drives != 1 || occ.Cap != 1 {
		t.Fatalf("occupancy after controller drive = %+v, want InUse=0 Jobs=0 Drives=1 Cap=1", occ)
	}
	legacy, ok := s.reserveDriveSlot()
	if !ok {
		t.Fatal("legacy drive reserve failed")
	}
	t.Cleanup(legacy.Release)
	occ = turnSlotOccupancyOf(s)
	if occ == nil {
		t.Fatal("controller and legacy drives must report occupancy, got nil")
	}
	if occ.InUse != 0 || occ.Jobs != 0 || occ.Drives != 2 || occ.Cap != 1 {
		t.Fatalf("occupancy after both drives = %+v, want InUse=0 Jobs=0 Drives=2 Cap=1", occ)
	}
}

// TestLiveDelegateTurnSlotsSurfaceInJobListAndStatus pins the job_list and
// DetailedStatus occupancy surfaces to the controller that admits and releases
// delegate turns. A second create at capacity is refused, and finishing the
// admitted child releases the slot so an idle tree omits the field again.
func TestLiveDelegateTurnSlotsSurfaceInJobListAndStatus(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	adapter := newSessionScriptAdapter("openai")
	adapter.otherwise = func(ctx context.Context, _ llm.Request) (llm.Response, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return agenttest.FinalResponse("delegate done"), nil
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
	}
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:                   t.TempDir(),
		MaxSubagentDepth:           2,
		MaxConcurrentDelegateTurns: 1,
	}))
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	first := sess.createDelegate(context.Background(), delegateArgs{Task: "hold the only turn"})
	if first.Err != nil {
		t.Fatalf("createDelegate (first): %v", first.Err)
	}
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("delegate first request did not reach the provider")
	}

	want := &turnSlotOccupancy{InUse: 1, Cap: 1, Jobs: 1, Drives: 0}
	if got := sess.DetailedStatus().TurnSlots; got == nil || *got != *want {
		t.Fatalf("DetailedStatus turn slots = %#v, want %+v", got, want)
	}
	if got := jobListState(t, sess, nil).TurnSlots; got == nil || *got != *want {
		t.Fatalf("job_list turn slots = %#v, want %+v", got, want)
	}

	second := sess.createDelegate(context.Background(), delegateArgs{Task: "refused"})
	if !errors.Is(second.Err, errTreeAtCapacity) {
		t.Fatalf("second createDelegate error = %v, want %v", second.Err, errTreeAtCapacity)
	}

	releaseOnce.Do(func() { close(release) })
	waitForRuntimeSubagent(t, sess, first.ChildSessionID)
	if got := sess.DetailedStatus().TurnSlots; got != nil {
		t.Fatalf("idle DetailedStatus turn slots = %#v, want nil", got)
	}
	if got := jobListState(t, sess, nil).TurnSlots; got != nil {
		t.Fatalf("idle job_list turn slots = %#v, want nil", got)
	}
}

// TestDriveBudgetIndependentOfSpawnBudget proves the drive-down budget split:
// a saturated spawn (tree) budget does not block a drive turn, and a saturated
// drive budget does not block a spawn reservation.
func TestDriveBudgetIndependentOfSpawnBudget(t *testing.T) {
	t.Parallel()

	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	sess := &Session{delegateController: c, driveCounter: supervision.NewTreeCounter(1)}

	// Part 1: saturated drive budget never blocks a spawn reservation.
	driveSlot, ok := sess.reserveDriveSlot()
	if !ok {
		t.Fatal("setup: drive reserve failed")
	}
	t.Cleanup(driveSlot.Release)
	c.mu.Lock()
	reserved := c.reserveCapacityLocked(delegateTurnCapacity)
	c.mu.Unlock()
	if !reserved {
		t.Fatal("spawn slot blocked by saturated drive budget")
	}
	t.Cleanup(func() {
		c.mu.Lock()
		c.releaseCapacityLocked(delegateTurnCapacity)
		c.mu.Unlock()
	})
	if turns, limit := c.admittedTurns(); turns != 1 || limit != 1 {
		t.Fatalf("controller turns = %d/%d, want 1/1", turns, limit)
	}

	// Part 2: saturated spawn budget never blocks a drive reservation.
	driveSlot.Release()
	nextDriveSlot, ok := sess.reserveDriveSlot()
	if !ok {
		t.Fatal("drive slot blocked by saturated spawn budget")
	}
	t.Cleanup(nextDriveSlot.Release)
	if turns, limit := c.admittedTurns(); turns != 1 || limit != 1 {
		t.Fatalf("controller turns = %d/%d after drive reserve, want 1/1", turns, limit)
	}
}

// TestDriveTurnReservesFromDriveCounter proves a drive turn holds a
// driveCounter slot, not a spawn-budget slot: with the spawn budget
// saturated, the drive still launches, holds a drive slot for its duration,
// and releases it at turn end.
func TestDriveTurnReservesFromDriveCounter(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var releaseOnce sync.Once
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(_ llm.Request) llm.Response { return agenttest.FinalResponse("coordinator idle") }, func(_ llm.Request) llm.Response {
		<-release
		return agenttest.FinalResponse("drive done")
	}))
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	sess := newSession(t, withClient(c), withConfig(SessionConfig{
		MaxSubagentDepth:           2,
		MaxConcurrentDelegateTurns: 1,
		StateDir:                   t.TempDir(),
	}))

	coord := sess.createDelegate(context.Background(), delegateArgs{
		Task: "coordinate",
	})
	if coord.Err != nil {
		t.Fatalf("createDelegate (coordinator): %v", coord.Err)
	}
	waitForRuntimeSubagent(t, sess, coord.ChildSessionID)
	waitForControllerTurns(t, sess.delegateController, 0)

	coordSub := sess.subagents.get(coord.ChildSessionID)
	if coordSub == nil || coordSub.sess == nil {
		t.Fatalf("coordinator subagent %q not found", coord.ChildSessionID)
	}
	enqueueCompletedJobNotification(t, coordSub.sess, "worker-1")

	// Saturate the spawn budget: the drive must still launch.
	sess.delegateController.mu.Lock()
	reserved := sess.delegateController.reserveCapacityLocked(delegateTurnCapacity)
	sess.delegateController.mu.Unlock()
	if !reserved {
		t.Fatal("setup: controller turn reserve failed")
	}
	t.Cleanup(func() {
		sess.delegateController.mu.Lock()
		sess.delegateController.releaseCapacityLocked(delegateTurnCapacity)
		sess.delegateController.mu.Unlock()
	})
	if turns, limit := sess.delegateController.admittedTurns(); turns != 1 || limit != 1 {
		t.Fatalf("controller turns = %d/%d, want 1/1", turns, limit)
	}
	if !sess.driveSubagentNotificationTurn(coordSub) {
		t.Fatal("drive did not launch with the spawn budget saturated")
	}
	// While the drive turn runs, the drive counter holds the slot and the
	// spawn budget is untouched (still exactly its pinned 1).
	waitForDriveCount(t, sess.driveCounter, 1)
	if turns, limit := sess.delegateController.admittedTurns(); turns != 1 || limit != 1 {
		t.Fatalf("spawn budget moved to %d/%d during drive, want pinned 1/1", turns, limit)
	}

	releaseOnce.Do(func() { close(release) })
	waitForDriveCount(t, sess.driveCounter, 0)
}

// firstCompleteThenBlockAdapter completes the first request (the coordinator's
// own turn) and blocks every later request (drive turns) until the request
// context is done, modeling a hung provider call that only a context cancel
// can interrupt.
type firstCompleteThenBlockAdapter struct {
	mu sync.Mutex
	i  int
}

func (a *firstCompleteThenBlockAdapter) Name() string { return "openai" }
func (a *firstCompleteThenBlockAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.i++
	n := a.i
	a.mu.Unlock()
	if n == 1 {
		resp := agenttest.FinalResponse("coordinator idle")
		resp.Provider = "openai"
		resp.Model = req.Model
		return resp, nil
	}
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}
func (a *firstCompleteThenBlockAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

// TestDriveTurnTimeoutFreesSlot proves a drive turn whose child hangs is
// cancelled at driveTurnTimeout and its drive-budget slot is freed — a hung
// child cannot pin the budget until parent close.
func TestDriveTurnTimeoutFreesSlot(t *testing.T) {
	// NOT parallel: this test shrinks a package-level timing var; parallel
	// siblings must never observe the mutated value.
	old := driveTurnTimeout
	driveTurnTimeout = 100 * time.Millisecond
	t.Cleanup(func() { driveTurnTimeout = old })

	c := llm.NewClient()
	c.Register(&firstCompleteThenBlockAdapter{})
	sess := newSession(t, withClient(c), withConfig(SessionConfig{MaxSubagentDepth: 2, StateDir: t.TempDir()}))

	coord := sess.createDelegate(context.Background(), delegateArgs{
		Task: "coordinate",
	})
	if coord.Err != nil {
		t.Fatalf("createDelegate (coordinator): %v", coord.Err)
	}
	waitForRuntimeSubagent(t, sess, coord.ChildSessionID)
	coordSub := sess.subagents.get(coord.ChildSessionID)
	if coordSub == nil || coordSub.sess == nil {
		t.Fatalf("coordinator subagent %q not found", coord.ChildSessionID)
	}
	enqueueCompletedJobNotification(t, coordSub.sess, "worker-1")

	if !sess.driveSubagentNotificationTurn(coordSub) {
		t.Fatal("drive did not launch")
	}
	waitForDriveCount(t, sess.driveCounter, 1)
	// The child hangs; the timeout must cancel the turn and free the slot.
	waitForDriveCount(t, sess.driveCounter, 0)
}

// TestDriveRedriveIsPaced proves the post-turn re-drive waits
// driveRedriveMinInterval instead of launching immediately: with attention
// still queued on the child, no drive is in flight shortly after the re-check
// begins, but one launches after the interval.
func TestDriveRedriveIsPaced(t *testing.T) {
	// NOT parallel: this test shrinks a package-level timing var; parallel
	// siblings must never observe the mutated value.
	old := driveRedriveMinInterval
	driveRedriveMinInterval = 300 * time.Millisecond
	t.Cleanup(func() { driveRedriveMinInterval = old })

	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(_ llm.Request) llm.Response { return agenttest.FinalResponse("coordinator idle") }, func(_ llm.Request) llm.Response { return agenttest.FinalResponse("drive done") }))
	sess := newSession(t, withClient(c), withConfig(SessionConfig{MaxSubagentDepth: 2, StateDir: t.TempDir()}))

	coord := sess.createDelegate(context.Background(), delegateArgs{
		Task: "coordinate",
	})
	if coord.Err != nil {
		t.Fatalf("createDelegate (coordinator): %v", coord.Err)
	}
	waitForRuntimeSubagent(t, sess, coord.ChildSessionID)
	coordSub := sess.subagents.get(coord.ChildSessionID)
	if coordSub == nil || coordSub.sess == nil {
		t.Fatalf("coordinator subagent %q not found", coord.ChildSessionID)
	}
	// Queue attention on the child but drive nothing: the re-check owns the
	// (paced) launch.
	enqueueCompletedJobNotification(t, coordSub.sess, "worker-1")

	done := make(chan struct{})
	go func() {
		defer close(done)
		sess.redriveChildIfAttentionRemains(context.Background(), coordSub, coordSub.sess)
	}()
	// Inside the pacing interval, no drive may be in flight.
	time.Sleep(100 * time.Millisecond)
	if got, _ := sess.driveCounter.Occupancy(); got != 0 {
		t.Fatalf("re-drive launched inside the pacing interval: drive counter = %d", got)
	}
	// The counter check alone is necessary but not sufficient: a full pacing
	// removal launches the fast fake drive at ~0ms, which reserves AND
	// releases the counter back to 0 well before this 100ms sample — so
	// counter==0 passes whether the re-drive never launched OR already
	// launched and finished. An early drive would also have drained the
	// child's queued notification, so peekNotifications() staying > 0 at the
	// same sample point is the necessary companion: it can only hold if the
	// re-drive genuinely has not run yet.
	if got := coordSub.sess.peekNotifications(); got == 0 {
		t.Fatalf("re-drive already drained notifications inside the pacing interval: peekNotifications = %d", got)
	}
	// After the interval, the paced re-drive launches, runs, and drains the
	// child's queued attention. Awaiting the drain (peek→0) is the reliable
	// completion signal that the paced drive actually ran — a drive turn is the
	// only path that drains the child's notifications. The live drive-slot gauge
	// peaks at 1 for only the turn's brief duration, so sampling it for ==1
	// races the reserve→release and is the source of the historical flake.
	<-done
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && coordSub.sess.peekNotifications() != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := coordSub.sess.peekNotifications(); got != 0 {
		t.Fatalf("paced re-drive left %d notifications undrained", got)
	}
	// The drive released its budget slot once the turn completed.
	waitForDriveCount(t, sess.driveCounter, 0)
}

func assertOrdinaryManagerChild(t *testing.T, child *Session) {
	t.Helper()
	meta := child.Meta()
	if meta.Manager || meta.Config.Manager || child.cfg.Manager {
		t.Errorf("ordinary child inherited Manager: metadata=%v snapshot=%v runtime=%v", meta.Manager, meta.Config.Manager, child.cfg.Manager)
	}
	if meta.ProjectManager || meta.Config.ProjectManager || child.cfg.ProjectManager {
		t.Error("ordinary child inherited Project Manager scope")
	}
	if child.reg.Get("session_control") != nil {
		t.Error("ordinary child registered session_control")
	}
}

func assertOrdinaryManagerRequest(t *testing.T, req llm.Request) {
	t.Helper()
	for _, tool := range req.Tools {
		if tool.Name == "session_control" {
			t.Error("ordinary child advertised session_control")
		}
		props, _ := tool.Parameters["properties"].(map[string]any)
		if _, ok := props["hub"]; ok {
			t.Errorf("ordinary child advertised hub on %s", tool.Name)
		}
	}
}

func TestManagerForkAsideDoNotInheritRole(t *testing.T) {
	t.Parallel()
	for _, aside := range []bool{false, true} {
		t.Run(map[bool]string{false: "fork", true: "aside"}[aside], func(t *testing.T) {
			stateDir, parentID := transcripttest.BuildParentSession(t)
			meta, err := schema.LoadSessionMeta(stateDir, parentID)
			if err != nil {
				t.Fatal(err)
			}
			meta.Manager, meta.Config.Manager = true, true
			meta.ProjectManager, meta.Config.ProjectManager = true, true
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				t.Fatal(err)
			}
			var childID string
			if aside {
				childID, err = AsideSession(stateDir, parentID)
			} else {
				childID, err = ForkSession(stateDir, parentID, 3, "fork-input", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			for cycle := range 2 {
				childMeta, err := schema.LoadSessionMeta(stateDir, childID)
				if err != nil {
					t.Fatal(err)
				}
				if childMeta.Manager || childMeta.Config.Manager || childMeta.ProjectManager || childMeta.Config.ProjectManager {
					t.Errorf("cycle %d persisted child inherited Manager", cycle)
				}
				client := llm.NewClient()
				client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
					assertOrdinaryManagerRequest(t, req)
					return agenttest.FinalResponse("child-result")
				}))
				child, err := RestoreSessionFromMeta(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), childMeta, stateDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(child.Close)
				assertOrdinaryManagerChild(t, child)
				if _, err := child.ProcessInput(t.Context(), "child-input", nil); err != nil {
					t.Fatal(err)
				}
				child.Close()
			}
			unchanged, err := schema.LoadSessionMeta(stateDir, parentID)
			if err != nil {
				t.Fatal(err)
			}
			if !unchanged.Manager || !unchanged.Config.Manager || !unchanged.ProjectManager || !unchanged.Config.ProjectManager {
				t.Error("fork changed parent Manager role")
			}
		})
	}
}

func TestDelegateManagerRoleNotInheritedOnCreateOrResume(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	requests := make(chan llm.Request, 8)
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { requests <- req; return agenttest.FinalResponse("child-result") }))
	root := newSession(t, withClient(client), withConfig(SessionConfig{Manager: true, ProjectManager: true, StateDir: t.TempDir(), MaxSubagentDepth: 1, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}}))
	defer root.Close()
	result := root.createDelegate(context.Background(), delegateArgs{Task: "child-input", DelegationAllowance: new(0)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	for cycle := range 2 {
		sub := root.getSub(result.ChildSessionID)
		if sub == nil {
			t.Fatal("missing child runtime")
		}
		sub.mu.Lock()
		done := sub.done
		sub.mu.Unlock()
		testwait.Receive(t, "the scripted child to complete", done)
		assertOrdinaryManagerChild(t, sub.sess)
		descriptor := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID).Descriptor
		if descriptor.Config.Manager || descriptor.Config.ProjectManager {
			t.Error("frozen delegate descriptor inherited Manager")
		}
		select {
		case req := <-requests:
			assertOrdinaryManagerRequest(t, req)
		default:
			t.Fatal("no captured provider request")
		}
		if cycle == 0 {
			root.delegateController.mu.Lock()
			root.delegateController.maxRetainedTerminal = 1
			root.delegateController.mu.Unlock()
			if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
				t.Fatal(err)
			}
			if root.getSub(result.ChildSessionID) != nil {
				t.Fatal("child runtime not reclaimed")
			}
			client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { requests <- req; return agenttest.FinalResponse("resumed-result") }))
			outcome := (delegateRuntime{owner: root}).send(context.Background(), result.DelegateID, "followup-input", 0)
			if outcome.result.Err != nil {
				t.Fatal(outcome.result.Err)
			}
		}
	}
	if meta := root.Meta(); !meta.Manager || !meta.ProjectManager || !root.cfg.Manager || !root.cfg.ProjectManager {
		t.Error("delegate changed root Manager role")
	}
}

// TestManagerSurvivesConfigRoundTrip pins that the start-time Manager property
// is durable: it is written into the persisted config and read back on resume.
//
// Manager is not a setting, so nothing in the hub re-asserts it after launch. If
// the round trip dropped it, a resumed Manager session would come back ordinary
// and no later call could fix that.
func TestManagerSurvivesConfigRoundTrip(t *testing.T) {
	for _, want := range []bool{true, false} {
		cfg := SessionConfig{Manager: want}
		if got := configFromSnapshot(cfg.toSnapshot()); got.Manager != want {
			t.Fatalf("Manager=%v round-tripped to %v", want, got.Manager)
		}
	}

	// The persisted JSON carries the property, so a meta written by this build
	// reloads as a Manager. Field name is the contract; a rename would silently
	// demote every saved Manager session.
	raw, err := json.Marshal(SessionConfig{Manager: true}.toSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["manager"] != true {
		t.Fatalf("persisted snapshot has no manager property: %s", raw)
	}

	// A session started without the flag must not acquire it by loading a meta
	// that never mentioned it.
	var ordinary SessionConfig
	if err := json.Unmarshal([]byte(`{}`), &ordinary); err != nil {
		t.Fatal(err)
	}
	if configFromSnapshot(ordinary.toSnapshot()).Manager {
		t.Fatal("a session without the flag restored as a Manager")
	}
}

// ---------------------------------------------------------------------------
// delegateCommittedStartFailureError
// ---------------------------------------------------------------------------

func TestDelegateCommittedStartFailureError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		disposition delegateCommittedStartFailureDisposition
		msg         string
	}{
		{name: "stop_won", disposition: delegateCommittedStartFailureStopWon, msg: "underlying error"},
		{name: "append_failed", disposition: delegateCommittedStartFailureAppendFailed, msg: "append failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cause := errors.New(tc.msg)
			err := &delegateCommittedStartFailureError{disposition: tc.disposition, cause: cause}
			if err.Error() != tc.msg {
				t.Fatalf("error = %q, want %q", err.Error(), tc.msg)
			}
			if !errors.Is(err, cause) {
				t.Fatalf("expected Unwrap to return cause")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// committedStartFailureDisposition
// ---------------------------------------------------------------------------

func TestCommittedStartFailureDisposition(t *testing.T) {
	t.Parallel()
	t.Run("with failure error", func(t *testing.T) {
		err := &delegateCommittedStartFailureError{
			disposition: delegateCommittedStartFailureStopWon,
			cause:       errors.New("stop won"),
		}
		if d := committedStartFailureDisposition(err); d != delegateCommittedStartFailureStopWon {
			t.Fatalf("disposition = %d, want %d", d, delegateCommittedStartFailureStopWon)
		}
	})
	t.Run("without failure error", func(t *testing.T) {
		err := errors.New("plain error")
		if d := committedStartFailureDisposition(err); d != 0 {
			t.Fatalf("disposition = %d, want 0", d)
		}
	})
	t.Run("nil error", func(t *testing.T) {
		if d := committedStartFailureDisposition(nil); d != 0 {
			t.Fatalf("disposition = %d, want 0", d)
		}
	})
}

// ---------------------------------------------------------------------------
// normalizeDelegateStartFailure
// ---------------------------------------------------------------------------

func TestNormalizeDelegateStartFailure(t *testing.T) {
	t.Parallel()
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("all fields empty", func(t *testing.T) {
		f := normalizeDelegateStartFailure(delegateFinish{}, "fallback_reason", "fallback message", now)
		if f.outcome != delegatestore.OutcomeFailed {
			t.Fatalf("outcome = %v, want failed", f.outcome)
		}
		if f.reason != "fallback_reason" {
			t.Fatalf("reason = %q", f.reason)
		}
		if !f.endedAt.Equal(now) {
			t.Fatalf("endedAt = %v, want %v", f.endedAt, now)
		}
		if f.packet == nil {
			t.Fatalf("expected packet to be set")
		}
		if f.packet.Kind != delegatestore.PacketTerminalError {
			t.Fatalf("packet kind = %v", f.packet.Kind)
		}
		var msg string
		if err := json.Unmarshal(f.packet.Message, &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if msg != "fallback message" {
			t.Fatalf("message = %q", msg)
		}
	})
	t.Run("all fields provided", func(t *testing.T) {
		packet := &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"custom"`)}
		f := normalizeDelegateStartFailure(delegateFinish{
			outcome: delegatestore.OutcomeCompleted,
			reason:  "custom_reason",
			endedAt: now.Add(-time.Hour),
			packet:  packet,
		}, "fallback", "fallback msg", now)
		if f.outcome != delegatestore.OutcomeCompleted {
			t.Fatalf("outcome = %v", f.outcome)
		}
		if f.reason != "custom_reason" {
			t.Fatalf("reason = %q", f.reason)
		}
		if !f.endedAt.Equal(now.Add(-time.Hour)) {
			t.Fatalf("endedAt = %v", f.endedAt)
		}
		if f.packet != packet {
			t.Fatalf("packet should be preserved")
		}
	})
	t.Run("whitespace reason", func(t *testing.T) {
		f := normalizeDelegateStartFailure(delegateFinish{reason: "   "}, "fallback", "msg", now)
		if f.reason != "fallback" {
			t.Fatalf("reason = %q, want 'fallback'", f.reason)
		}
	})
}

// ---------------------------------------------------------------------------
// delegateCommittedStartFailureDisposition constants
// ---------------------------------------------------------------------------

func TestDelegateCommittedStartFailureDispositionConstants(t *testing.T) {
	t.Parallel()
	if delegateCommittedStartFailureStopWon != 1 {
		t.Fatalf("delegateCommittedStartFailureStopWon = %d, want 1", delegateCommittedStartFailureStopWon)
	}
	if delegateCommittedStartFailureAppendFailed != 2 {
		t.Fatalf("delegateCommittedStartFailureAppendFailed = %d, want 2", delegateCommittedStartFailureAppendFailed)
	}
}

// ---------------------------------------------------------------------------
// normalizeDelegateStartFailure: long message truncation
// ---------------------------------------------------------------------------

func TestNormalizeDelegateStartFailureLongMessage(t *testing.T) {
	t.Parallel()
	now := time.Now()
	longMessage := strings.Repeat("x", 600)
	f := normalizeDelegateStartFailure(delegateFinish{reason: longMessage}, "fallback", longMessage, now)
	// normalizeDelegateStartFailure does not truncate the reason; a long
	// reason must be preserved intact.
	if len(f.reason) != len(longMessage) {
		t.Fatalf("reason truncated: got len %d, want %d", len(f.reason), len(longMessage))
	}
	// The packet message should be the full message (json.Marshal doesn't truncate).
	if f.packet == nil {
		t.Fatalf("expected packet")
	}
}

// ---------------------------------------------------------------------------
// startInputFailureBatch
// ---------------------------------------------------------------------------

func TestStartInputFailureBatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{now: time.Now}
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	terminal, finish := c.startInputFailureBatch(lease, delegateFinish{})
	if terminal.Kind != delegatestore.EventDelegateTerminalPrepared {
		t.Fatalf("terminal kind = %v", terminal.Kind)
	}
	if finish.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v, want failed (default)", finish.RunFinished.Outcome.Status)
	}
	if finish.RunFinished.Outcome.Reason != "input_persist_failed" {
		t.Fatalf("reason = %q", finish.RunFinished.Outcome.Reason)
	}
}

// ---------------------------------------------------------------------------
// committedStartFailureBatch
// ---------------------------------------------------------------------------

func TestCommittedStartFailureBatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{now: time.Now}
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	terminal, finish := c.committedStartFailureBatch(lease, delegateFinish{})
	if terminal.Kind != delegatestore.EventDelegateTerminalPrepared {
		t.Fatalf("terminal kind = %v", terminal.Kind)
	}
	if finish.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v, want failed (default)", finish.RunFinished.Outcome.Status)
	}
	if finish.RunFinished.Outcome.Reason != "construction_failed" {
		t.Fatalf("reason = %q", finish.RunFinished.Outcome.Reason)
	}
}

func TestDelegateControllerInputAndCompensatingFinishFailureKeepsExactBinding(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, runtime := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	beforeBytes := readDelegateControllerFile(t, path)
	inputErr := errors.New("injected input persistence failure")
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	plan, err := c.AdmitStartInput(started.lease, func() error { return inputErr })
	if !errors.Is(err, inputErr) || !errors.Is(err, delegatestore.ErrStoreClosed) {
		t.Fatalf("AdmitStartInput error = %v, want input and compensating append failures", err)
	}
	if row := plan.updates[0].rows[0]; row.lifecycle != delegateLifecycleRunning || row.lastOutcome != nil {
		t.Fatalf("double-failure plan = %#v, want captured running state", row)
	}
	live := c.live["dlg_target"]
	if live == nil || live.binding == nil || live.binding.Lease() != started.lease || live.binding.Runtime() != runtime || !live.recoveryRequired {
		t.Fatalf("double-failure live state = %#v, want exact latched binding", live)
	}
	if turns, _ := c.capacityInUse(); turns != 1 {
		t.Fatalf("double-failure capacity = %d, want 1", turns)
	}
	if aggregate := c.durable["dlg_target"]; aggregate.Phase != delegatestore.PhaseRunning || !aggregate.CurrentRunOpen {
		t.Fatalf("double-failure aggregate = %#v, want durable running", aggregate)
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, beforeBytes) {
		t.Fatalf("double-failure bytes changed:\n got %q\nwant %q", got, beforeBytes)
	}
	if _, err := c.BeginModelRequest(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("recovery-required model admission error = %v, want busy", err)
	}
}

func TestDelegateControllerStopCanSettleRecoveryRequiredStart(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	inputErr := errors.New("injected input persistence failure")
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	if _, err := c.AdmitStartInput(started.lease, func() error { return inputErr }); err == nil {
		t.Fatal("AdmitStartInput double failure returned nil")
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()

	plan, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeStopped, reason: "stopped_for_recovery"})
	if err != nil {
		t.Fatalf("FinishGeneration recovery-required lease: %v", err)
	}
	if row := plan.updates[0].rows[0]; row.lifecycle != delegateLifecycleIdle || row.lastOutcome == nil || row.lastOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("recovery stop plan = %#v, want idle stopped", row)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil || live.recoveryRequired {
		t.Fatalf("live state after recovery stop = %#v, want resident without binding or latch", live)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("capacity after recovery stop = %d, want zero", turns)
	}
}

func TestDelegateControllerInputPersistFailureUsesCanonicalAtomicFinish(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	inputErr := errors.New("injected input persistence failure")
	plan, err := c.AdmitStartInput(started.lease, func() error { return inputErr })
	if !errors.Is(err, inputErr) {
		t.Fatalf("AdmitStartInput error = %v, want input failure", err)
	}
	row := plan.updates[0].rows[0]
	if row.lifecycle != delegateLifecycleIdle || row.lastOutcome == nil || row.lastOutcome.Status != delegatestore.OutcomeFailed || row.lastOutcome.Reason != "input_persist_failed" {
		t.Fatalf("input-failure plan = %#v", row)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("capacity after input failure = %d, want zero", turns)
	}
	if live := c.live["dlg_target"]; live == nil || live.binding != nil {
		t.Fatalf("binding after settled input failure = %#v, want released resident", live)
	}
	raw := readDelegateControllerFile(t, path)
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'})
	if len(lines) != 4 {
		t.Fatalf("store lines = %d, want version/create/start/input-failure batches\n%s", len(lines), raw)
	}
	if !bytes.Contains(lines[3], []byte(`"delegate_terminal_prepared"`)) || !bytes.Contains(lines[3], []byte(`"delegate_run_finished"`)) {
		t.Fatalf("input-failure batch is not canonical terminal+finish: %s", lines[3])
	}
}
