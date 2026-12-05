package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

const awaitAnswerArgs = `{"message":"Which database should I use?","next":"send_and_await_answer"}`

// awaitAnswerCall is the scripted step that stops the turn for a free-form
// human answer.
func awaitAnswerCall(id string) func(llm.Request) llm.Response {
	return func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(rawCommunicateCall(id, awaitAnswerArgs))
	}
}

// communicateNextEnum reads the advertised communicate next enum.
func communicateNextEnum(t *testing.T, s *Session) []string {
	t.Helper()
	for _, def := range s.ToolDefinitions() {
		if def.Name != "communicate" {
			continue
		}
		props, _ := def.Parameters["properties"].(map[string]any)
		next, _ := props["next"].(map[string]any)
		enum, _ := next["enum"].([]string)
		return enum
	}
	t.Fatal("communicate not advertised")
	return nil
}

// requireAwaiting asserts the session rests in the awaiting state with the
// awaiting-answer marker set and no pending ask_user question.
func requireAwaiting(t *testing.T, s *Session) {
	t.Helper()
	if got := s.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q", got, SessionAwaiting)
	}
	if !s.AwaitingAnswer() {
		t.Fatalf("AwaitingAnswer() = false, want true")
	}
	if s.HasPendingAsk() {
		t.Fatalf("HasPendingAsk() = true, want false")
	}
	if got, want := s.WireState(), string(appwire.SessionStateAwaiting); got != want {
		t.Fatalf("WireState() = %q, want %q", got, want)
	}
}

// requireAwaitAnswerToolState asserts the persisted tool verdict for call id.
func requireAwaitAnswerToolState(t *testing.T, s *Session, id string) {
	t.Helper()
	res := communicateToolResult(t, s, id)
	if res.IsError {
		t.Fatalf("await-answer call recorded as error: %s", res.Content)
	}
	var state schema.CommunicateToolState
	if err := json.Unmarshal(res.ToolState, &state); err != nil {
		t.Fatalf("decode tool state: %v", err)
	}
	if state.Accepted == nil || !*state.Accepted || state.EndTurn == nil || !*state.EndTurn || !state.IsAwaitAnswer() {
		t.Fatalf("tool state = %+v, want accepted+end_turn+await_answer", state)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(fmt.Sprint(res.Content)), &out); err != nil {
		t.Fatalf("decode tool output: %v", err)
	}
	if out["next"] != schema.CommunicateNextSendAndAwaitAnswer || out["await_answer"] != true || out["accepted"] != true {
		t.Fatalf("tool output = %v, want next=%q await_answer=true accepted=true", out, schema.CommunicateNextSendAndAwaitAnswer)
	}
}

func TestAwaitAnswerRootTurnEntersAwaiting(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", awaitAnswerCall("await"))
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	var stops atomic.Int32
	installCommunicateStopHook(s, func() string { stops.Add(1); return `{}` })

	evs, mu, done := collectEvents(s)
	ctx := tripwireCtx(t)
	if _, err := s.ProcessInput(ctx, "find the connection string", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)
	requireAwaitAnswerToolState(t, s, "await")
	if got := stops.Load(); got != 0 {
		t.Fatalf("Stop hook calls = %d, want 0 for a send_and_await_answer reply", got)
	}
	// The turn ends immediately: the model must not be asked to continue.
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider requests = %d, want 1", got)
	}

	s.Close()
	<-done
	mu.Lock()
	defer mu.Unlock()
	var communicates []events.CommunicateData
	for _, ev := range *evs {
		if d, ok := ev.Data.(events.CommunicateData); ok && ev.Kind == events.EventCommunicate {
			communicates = append(communicates, d)
		}
	}
	if len(communicates) != 1 {
		t.Fatalf("EventCommunicate count = %d, want 1", len(communicates))
	}
	if got := communicates[0]; !got.EndTurn || !got.AwaitAnswer || strings.TrimSpace(got.Message) == "" {
		t.Fatalf("CommunicateData = %+v, want end turn, await answer, non-empty message", got)
	}
}

func TestAwaitAnswerExposureGatedOnHumanPartner(t *testing.T) {
	t.Parallel()
	child := SessionConfig{}
	child.spawn.depth = 1
	child.spawn.parentSessionID = "parent-session"
	for _, tc := range []struct {
		name  string
		cfg   SessionConfig
		allow bool
	}{
		{name: "interactive root", cfg: SessionConfig{}, allow: true},
		{name: "non-interactive root", cfg: SessionConfig{NonInteractive: true}},
		{name: "turn-ends-process root", cfg: SessionConfig{TurnEndsProcess: true}},
		{name: "subagent", cfg: child},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newAskTestSession(t, tc.cfg)
			enum := communicateNextEnum(t, s)
			if got := slices.Contains(enum, schema.CommunicateNextSendAndAwaitAnswer); got != tc.allow {
				t.Fatalf("communicate next enum = %v, want send_and_await_answer exposed=%v", enum, tc.allow)
			}
			if !slices.Contains(enum, schema.CommunicateNextSendAndEndTurn) || !slices.Contains(enum, schema.CommunicateNextLogQuietlyAndEndTurn) {
				t.Fatalf("communicate next enum = %v, lost an existing value", enum)
			}
			// The advertised tool list is KV-cache invariant: it must not
			// change between turns of the same session.
			if again := communicateNextEnum(t, s); !slices.Equal(enum, again) {
				t.Fatalf("communicate next enum changed between samples: %v then %v", enum, again)
			}
			if tc.allow {
				return
			}
			res := s.reg.ExecuteCall(tripwireCtx(t), execenv.NewLocalExecutionEnvironment(t.TempDir()), rawCommunicateCall("await", awaitAnswerArgs))
			if !res.IsError {
				t.Fatalf("direct send_and_await_answer on a session without a human partner succeeded: %+v", res)
			}
			if got := s.State(); got == SessionAwaiting || s.AwaitingAnswer() {
				t.Fatalf("rejected call left state=%q awaiting=%v", got, s.AwaitingAnswer())
			}
		})
	}
}

func TestAwaitAnswerArgumentValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "empty message", args: `{"next":"send_and_await_answer"}`},
		{name: "blank message", args: `{"message":"   ","next":"send_and_await_answer"}`},
		{name: "meaningful output", args: `{"message":"Which db?","next":"send_and_await_answer","output":{"data":{"answer":1}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := newFakeAdapter("openai",
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("await", tc.args))
				},
				func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") },
			)
			s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
			if _, err := s.ProcessInput(tripwireCtx(t), "ask", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if res := communicateToolResult(t, s, "await"); !res.IsError {
				t.Fatalf("invalid send_and_await_answer accepted: %s", res.Content)
			}
			if s.AwaitingAnswer() || s.State() == SessionAwaiting {
				t.Fatalf("rejected call left awaiting=%v state=%q", s.AwaitingAnswer(), s.State())
			}
		})
	}
}

func TestAwaitAnswerBypassesStopHooks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		args     string
		wantStop int32
	}{
		{name: "await answer", args: awaitAnswerArgs, wantStop: 0},
		{name: "end turn", args: `{"message":"done","next":"send_and_end_turn"}`, wantStop: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(rawCommunicateCall("probe", tc.args))
			})
			s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
			var stops atomic.Int32
			installCommunicateStopHook(s, func() string { stops.Add(1); return `{}` })
			if _, err := s.ProcessInput(tripwireCtx(t), "go", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if got := stops.Load(); got != tc.wantStop {
				t.Fatalf("Stop hook calls = %d, want %d", got, tc.wantStop)
			}
			if tc.wantStop == 0 {
				requireAwaiting(t, s)
			}
		})
	}
}

func TestAwaitAnswerSupersedesStopBlockedEndTurn(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(rawCommunicateCall("blocked", `{"message":"first reply","next":"send_and_end_turn"}`))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(rawCommunicateCall("supersede", awaitAnswerArgs))
		},
	)
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	var stops atomic.Int32
	installCommunicateStopHook(s, func() string {
		if stops.Add(1) == 1 {
			return `{"decision":"block","reason":"keep working"}`
		}
		return `{}`
	})
	if _, err := s.ProcessInput(tripwireCtx(t), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)
	requireAwaitAnswerToolState(t, s, "supersede")
	if got := stops.Load(); got != 1 {
		t.Fatalf("Stop hook calls = %d, want 1 (bypassed on the superseding await-answer)", got)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("provider requests = %d, want 2", got)
	}
}

func TestAwaitAnswerNotificationWakeQuietPreserves(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai",
		awaitAnswerCall("await"),
		func(llm.Request) llm.Response {
			return quietYieldResponse("quiet", `{"message":"checked the build","next":"log_quietly_and_end_turn"}`)
		},
	)
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	enqueueCompletedJobNotification(t, s, "job-1")
	if _, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
		t.Fatalf("notification wake: %v", err)
	}
	requireAwaiting(t, s)
}

func TestAwaitAnswerNotificationWakeEndTurnClears(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai",
		awaitAnswerCall("await"),
		func(llm.Request) llm.Response { return agenttest.FinalResponse("finished after the wake") },
	)
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	enqueueCompletedJobNotification(t, s, "job-1")
	if _, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
		t.Fatalf("notification wake: %v", err)
	}
	if s.AwaitingAnswer() {
		t.Fatalf("AwaitingAnswer() = true after a terminal reply, want cleared")
	}
	if got := s.State(); got != SessionIdle {
		t.Fatalf("state = %q, want %q", got, SessionIdle)
	}
}

func TestAwaitAnswerWokenFailurePublishesSystemError(t *testing.T) {
	t.Parallel()
	policy := llm.RetryPolicy{MaxRetries: 0}
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(llm.Request) llm.Response {
			if calls.Add(1) == 1 {
				return agenttest.ToolCallResponse(rawCommunicateCall("await", awaitAnswerArgs))
			}
			return agenttest.FinalResponse("unexpected")
		},
		FaultResponder: func(llm.Request) error {
			if calls.Load() >= 1 {
				return errors.New("provider unavailable")
			}
			return nil
		},
	}
	c := llm.NewClient()
	c.Register(adapter)
	s := newSession(t, withClient(c), withStateDir(t.TempDir()), withConfig(SessionConfig{LLMRetryPolicy: &policy}))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	enqueueCompletedJobNotification(t, s, "job-1")
	if _, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err == nil {
		t.Fatal("woken turn did not fail")
	}
	if !s.AwaitingAnswer() {
		t.Fatalf("AwaitingAnswer() = false after a failed woken turn, want preserved")
	}
	if got := s.WireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("WireState() = %q, want %q", got, appwire.ThreadStatusSystemError)
	}

	meta, dir := s.Meta(), s.stateDir
	s.Close()
	restored := restoreAskSession(t, meta, dir)
	if !restored.AwaitingAnswer() {
		t.Fatalf("restored AwaitingAnswer() = false, want preserved across a failed turn")
	}
	if got := restored.WireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("restored WireState() = %q, want %q", got, appwire.ThreadStatusSystemError)
	}
}

func TestAwaitAnswerRestoreBackwardWalk(t *testing.T) {
	t.Parallel()
	s, dir := newAskStateSession(t, awaitAnswerCall("await"))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	meta := s.Meta()
	s.Close()
	restored := restoreAskSession(t, meta, dir)
	requireAwaiting(t, restored)

	// A second restore walks the same transcript again; the backward walk must
	// stay deterministic and keep the paused turn identity.
	meta2, dir2 := restored.Meta(), restored.stateDir
	restored.Close()
	restored2 := restoreAskSession(t, meta2, dir2)
	requireAwaiting(t, restored2)
	if got := restored2.pendingAnswerTurnIDs(); len(got) == 0 {
		t.Fatalf("pendingAnswerTurnIDs = %v; want a non-empty paused turn", got)
	}
}

func TestAwaitAnswerCompactionPreserves(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const quietWakes = 6
	steps := []func(llm.Request) llm.Response{
		// Two earlier exchanges so /compact has foldable history before the pause.
		func(llm.Request) llm.Response { return agenttest.FinalResponse("setup step 1") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("setup step 2") },
		awaitAnswerCall("await"),
	}
	for i := range quietWakes {
		id := fmt.Sprintf("quiet-%d", i)
		steps = append(steps, func(llm.Request) llm.Response {
			return quietYieldResponse(id, `{"message":"background check complete; still waiting","next":"log_quietly_and_end_turn"}`)
		})
	}
	// Scripted response for /compact's summarization request.
	steps = append(steps, func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nPaused waiting on database choice.\n[END SUMMARY]")}
	})
	adapter := newFakeAdapter("openai", steps...)
	s := newSession(t, withAdapter(adapter), withStateDir(dir))
	s.contextMgr.PreserveRecentTurns = 4

	ctx := tripwireCtx(t)
	if _, err := s.ProcessInput(ctx, "setup 1", nil); err != nil {
		t.Fatalf("setup 1: %v", err)
	}
	if _, err := s.ProcessInput(ctx, "setup 2", nil); err != nil {
		t.Fatalf("setup 2: %v", err)
	}
	if _, err := s.ProcessInput(ctx, "which database?", nil); err != nil {
		t.Fatalf("await ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	var awaitTurnID string
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnCommunicate && turn.Communicate != nil && turn.Communicate.AwaitAnswer {
			awaitTurnID = turn.TurnID
		}
	}
	if awaitTurnID == "" {
		t.Fatal("no awaiting TurnCommunicate recorded before compaction")
	}

	// Move the original paused turn well past PreserveRecentTurns = 4.
	for i := range quietWakes {
		enqueueCompletedJobNotification(t, s, fmt.Sprintf("job-quiet-%d", i))
		if _, err := s.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("quiet wake %d: %v", i, err)
		}
		requireAwaiting(t, s)
	}

	preCompactLen := len(currentHistory(t, s))
	if err := s.Compact(ctx); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	requireAwaiting(t, s)

	// Older quiet wakes after the pause must leave model history rather than
	// being pinned behind send_and_await_answer until context exhaustion.
	postCompact := currentHistory(t, s)
	if len(postCompact) >= preCompactLen {
		t.Fatalf("Compact did not reclaim history: post=%d pre=%d", len(postCompact), preCompactLen)
	}
	for _, turn := range postCompact {
		if turn.Kind == schema.TurnSteering && strings.Contains(turn.Message.Text(), "job-quiet-0") {
			t.Fatalf("older quiet wake job-quiet-0 stayed pinned in model history after compaction (len %d -> %d)", preCompactLen, len(postCompact))
		}
	}

	// Confirm a real compaction record landed in the transcript.
	compactionRecords := 0
	for _, entry := range readPersistedTranscriptEntries(t, dir, s.ID()) {
		if entry.Turn.Kind == schema.TurnSummary || entry.Turn.Kind == schema.TurnCheckpoint {
			compactionRecords++
		}
	}
	if compactionRecords == 0 {
		t.Fatal("Compact wrote no TurnSummary/TurnCheckpoint record; compaction retention path was not exercised")
	}

	// Reopen from disk after compaction: the session must still await a reply,
	// further compaction after reopen must still reclaim older quiet wakes
	// (never pinning every turn from the pause onward), and the next user answer
	// must link to the original paused turn.
	meta := s.Meta()
	s.Close()

	restoredSteps := []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nStill waiting on database choice after quiet wakes.\n[END SUMMARY]")}
		},
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("using postgres")
		},
	}
	restoredAdapter := newFakeAdapter("openai", restoredSteps...)
	c := llm.NewClient()
	c.Register(restoredAdapter)
	restored, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta after compaction: %v", err)
	}
	defer restored.Close()
	requireAwaiting(t, restored)
	if !slices.Contains(restored.pendingAnswerTurnIDs(), awaitTurnID) {
		t.Fatalf("restored pendingAnswerTurnIDs = %v, want original paused turn %q", restored.pendingAnswerTurnIDs(), awaitTurnID)
	}
	// Restored model history must NOT hold the older quiet wake (job-quiet-0)
	// that the first compaction folded away.
	for _, turn := range currentHistory(t, restored) {
		if turn.Kind == schema.TurnSteering && strings.Contains(turn.Message.Text(), "job-quiet-0") {
			t.Fatalf("post-compaction restore re-pinned older quiet wake job-quiet-0 into model history (len=%d)", len(currentHistory(t, restored)))
		}
	}

	// Run a second compaction on the restored session (where TurnIDs are stamped
	// on history): older quiet wakes must still be reclaimable.
	restored.contextMgr.PreserveRecentTurns = 4
	for i := range quietWakes {
		enqueueCompletedJobNotification(t, restored, fmt.Sprintf("job-quiet-after-%d", i))
		restoredAdapter.script.Reset([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return quietYieldResponse(fmt.Sprintf("quiet-after-%d", i), `{"message":"still waiting","next":"log_quietly_and_end_turn"}`)
			},
		})
		if _, err := restored.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("post-restore quiet wake %d: %v", i, err)
		}
		requireAwaiting(t, restored)
	}
	restoredAdapter.script.Reset(restoredSteps)
	if err := restored.Compact(ctx); err != nil {
		t.Fatalf("second Compact on restored session: %v", err)
	}
	for _, turn := range currentHistory(t, restored) {
		if turn.Kind == schema.TurnSteering && strings.Contains(turn.Message.Text(), "job-quiet-after-0") {
			t.Fatalf("second compaction pinned older quiet wake job-quiet-after-0 in model history")
		}
	}

	if _, err := restored.ProcessInput(ctx, "use postgres", nil); err != nil {
		t.Fatalf("answer after compacted restore: %v", err)
	}
	if restored.AwaitingAnswer() || restored.State() != SessionIdle {
		t.Fatalf("after answering compacted restore: awaiting=%v state=%q, want cleared and idle", restored.AwaitingAnswer(), restored.State())
	}
	var answerTurn schema.Turn
	for _, turn := range transcriptTurnsOf(t, restored) {
		if turn.Kind == schema.TurnUserInput && strings.Contains(turn.Message.Text(), "use postgres") {
			answerTurn = turn
		}
	}
	if !slices.Contains(answerTurn.AnswerToTurnIDs, awaitTurnID) {
		t.Fatalf("post-compaction AnswerToTurnIDs = %v, want original paused turn %q", answerTurn.AnswerToTurnIDs, awaitTurnID)
	}
}

func TestAwaitAnswerClearedByUserInputAndAnsweredTurnLink(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", awaitAnswerCall("await"))
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider requests after the awaiting turn = %d, want 1", got)
	}

	awaitTurnID := ""
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnCommunicate {
			awaitTurnID = turn.TurnID
		}
	}
	if awaitTurnID == "" {
		t.Fatal("no TurnCommunicate recorded for the await-answer reply")
	}

	adapter.script.Reset([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("using postgres") },
	})
	if _, err := s.ProcessInput(tripwireCtx(t), "use postgres", nil); err != nil {
		for _, turn := range transcriptTurnsOf(t, s) {
			for _, part := range turn.Message.Content {
				if part.ToolResult != nil && part.ToolResult.IsError {
					t.Logf("failed tool result %q: %v", part.ToolResult.Name, part.ToolResult.Content)
				}
			}
		}
		t.Fatalf("answer input: %v", err)
	}
	if s.AwaitingAnswer() || s.State() != SessionIdle {
		t.Fatalf("awaiting=%v state=%q after user input, want cleared and idle", s.AwaitingAnswer(), s.State())
	}
	var answerTurn schema.Turn
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnUserInput && strings.Contains(turn.Message.Text(), "use postgres") {
			answerTurn = turn
		}
	}
	if answerTurn.TurnID == "" {
		t.Fatal("no user-input turn recorded for the answer")
	}
	if !slices.Contains(answerTurn.AnswerToTurnIDs, awaitTurnID) {
		t.Fatalf("AnswerToTurnIDs = %v, want the paused turn %q", answerTurn.AnswerToTurnIDs, awaitTurnID)
	}
}

func TestAwaitAnswerSetGoalClearsAwaiting(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", awaitAnswerCall("await"))
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	if _, err := s.SetGoal(tripwireCtx(t), "keep working on the migration"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if s.AwaitingAnswer() {
		t.Fatalf("AwaitingAnswer() = true after SetGoal, want cleared")
	}
	if got := s.State(); got == SessionAwaiting {
		t.Fatalf("state = %q after SetGoal, want not awaiting", got)
	}
}

func TestAwaitAnswerHumanNotePreservesAndAskClearClears(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", awaitAnswerCall("await"))
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	if _, err := s.SetHumanNote("note-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if !s.AwaitingAnswer() {
		t.Fatalf("AwaitingAnswer() = false after a human-note steer, want preserved")
	}

	// A human-note steer does not resolve the pause.
	s.clearAskPendingForResolvingSteer(schema.Turn{SteeringSource: events.SteeringSourceUser, SteeringKind: events.SteeringKindHumanNote})
	if !s.AwaitingAnswer() {
		t.Fatalf("AwaitingAnswer() = false after a human-note steer, want preserved")
	}

	// A resolving steer goes through the ask-clearing helper; clearing
	// askPending must clear the awaiting-answer marker with it.
	s.clearAskPendingForResolvingSteer(schema.Turn{SteeringSource: events.SteeringSourceUser})
	if s.AwaitingAnswer() {
		t.Fatalf("AwaitingAnswer() = true after resolving-steer clearing, want cleared")
	}
}

func TestAwaitAnswerConcurrentSampling(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", awaitAnswerCall("await"))
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() { defer wg.Done(); s.AwaitingAnswer() }()
		go func() { defer wg.Done(); s.Meta() }()
	}
	wg.Wait()
	if !s.AwaitingAnswer() {
		t.Fatalf("AwaitingAnswer() = false after concurrent sampling")
	}
}

func TestAwaitAnswerPausesActiveGoalUntilCleared(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", awaitAnswerCall("await"))
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	var mu sync.Mutex
	kicks := 0
	s.SetKickFunc(func(string) {
		mu.Lock()
		kicks++
		mu.Unlock()
	})
	if started, err := s.SetGoal(tripwireCtx(t), "finish the migration"); err != nil || !started {
		t.Fatalf("SetGoal started=%v err=%v", started, err)
	}
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider requests while awaiting = %d, want 1", got)
	}

	kickCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return kicks
	}
	if kickCount() != 1 {
		t.Fatalf("goal kicks after the awaiting turn = %d, want 1 (the initial SetGoal kick); an active goal must pause while awaiting", kickCount())
	}
	if s.settleGoalOnIdle() {
		t.Fatal("settleGoalOnIdle kicked a goal continuation while AwaitingAnswer() is true")
	}
	if kickCount() != 1 {
		t.Fatalf("goal kicks after settling while awaiting = %d, want 1 (paused)", kickCount())
	}

	s.mu.Lock()
	s.clearAwaitingAnswerLocked()
	s.mu.Unlock()
	if s.AwaitingAnswer() {
		t.Fatal("AwaitingAnswer() = true after clearing the waiting marker")
	}
	if !s.settleGoalOnIdle() {
		t.Fatal("settleGoalOnIdle did not resume the goal after AwaitingAnswer() cleared")
	}
	if kickCount() != 2 {
		t.Fatalf("goal kicks after clearing the pause = %d, want 2 (the resumed continuation)", kickCount())
	}
}

func TestAwaitAnswerDoesNotRequireOutputWithBoundResultSchema(t *testing.T) {
	t.Parallel()
	profile, err := provider.WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), map[string]any{"type": "string"})
	if err != nil {
		t.Fatalf("WithCommunicateOutputSchema: %v", err)
	}
	for _, tc := range []struct {
		name      string
		args      string
		wantError bool
	}{
		{name: "await answer without output", args: awaitAnswerArgs},
		{name: "end turn without output", args: `{"message":"done","next":"send_and_end_turn"}`, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := newFakeAdapter("openai",
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("probe", tc.args))
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("recover", `{"message":"recovered","output":"recovered","next":"send_and_end_turn"}`))
				},
			)
			s := newSession(t, withAdapter(adapter), withProfile(profile))
			if _, err := s.ProcessInput(tripwireCtx(t), "go", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if got := communicateToolResult(t, s, "probe").IsError; got != tc.wantError {
				t.Fatalf("tool error = %v, want %v", got, tc.wantError)
			}
			if tc.wantError {
				return
			}
			requireAwaiting(t, s)
			requireAwaitAnswerToolState(t, s, "probe")
		})
	}
}

func TestAwaitAnswerSameRoundAskFencedAnswerClearsPause(t *testing.T) {
	t.Parallel()
	s, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
	adapter.script.Reset([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(
				askUserCall("ask1", askUserArgsValid()),
				rawCommunicateCall("await", awaitAnswerArgs),
			)
		},
	})
	ctx := seedDurableAdmissionAsk(t, s)
	if !s.AwaitingAnswer() {
		t.Fatal("same-round ask_user + send_and_await_answer did not set the awaiting marker")
	}
	if !s.HasPendingAsk() {
		t.Fatal("same-round ask_user question missing")
	}

	awaitTurnID := ""
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnCommunicate && turn.Communicate != nil && turn.Communicate.AwaitAnswer {
			awaitTurnID = turn.TurnID
		}
	}
	if awaitTurnID == "" {
		t.Fatal("no awaiting TurnCommunicate recorded")
	}

	s.SetBootGeneration("boot-current")
	_, pair := s.PendingAskSnapshot()
	if len(pair.Calls) != 1 {
		t.Fatalf("pending ask calls = %+v, want exactly the round's question", pair.Calls)
	}
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID:          "fenced-answer",
		Input:                     clientMutationInput("use postgres", nil, nil),
		ExpectedAskRevision:       &pair.Revision,
		ExpectedAskBootGeneration: pair.BootGeneration,
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	// A question appended after admission must survive the fenced answer.
	appendFenceAsk(t, s, "ask-after-answer", pair.Calls[0].TurnID)

	adapter.script.Reset([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("using postgres") },
	})
	if _, ran, err := s.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput ran=%v err=%v", ran, err)
	}
	if s.AwaitingAnswer() {
		t.Fatalf("AwaitingAnswer() = true after a fenced answer, want cleared")
	}
	if !s.HasPendingAsk() {
		t.Fatalf("HasPendingAsk() = false; the fenced answer cleared the question appended after admission")
	}
	_, after := s.PendingAskSnapshot()
	if len(after.Calls) != 1 || after.Calls[0].CallID != "ask-after-answer" {
		t.Fatalf("surviving asks = %+v, want only ask-after-answer", after.Calls)
	}

	var answerTurn schema.Turn
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnUserInput && strings.Contains(turn.Message.Text(), "use postgres") {
			answerTurn = turn
		}
	}
	if answerTurn.TurnID == "" {
		t.Fatal("no user-input turn recorded for the fenced answer")
	}
	for _, want := range []string{awaitTurnID, pair.Calls[0].TurnID} {
		if !slices.Contains(answerTurn.AnswerToTurnIDs, want) {
			t.Fatalf("AnswerToTurnIDs = %v, want paused turns including %q", answerTurn.AnswerToTurnIDs, want)
		}
	}
}

func TestAwaitAnswerDrainsNotificationQueuedDuringTurn(t *testing.T) {
	t.Parallel()
	var s *Session
	var calls atomic.Int32
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			calls.Add(1)
			enqueueCompletedJobNotification(t, s, "job-mid-turn")
			return agenttest.ToolCallResponse(rawCommunicateCall("await", awaitAnswerArgs))
		},
		func(llm.Request) llm.Response {
			calls.Add(1)
			return quietYieldResponse("quiet", `{"message":"checked finished job","next":"log_quietly_and_end_turn"}`)
		},
	)
	s = newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 (send_and_await_answer turn + drained notification turn)", got)
	}
	if got := s.peekNotifications(); got != 0 {
		t.Fatalf("pending notifications = %d, want 0 after drain loop ran notification", got)
	}
	requireAwaiting(t, s)
}

func TestAwaitAnswerRestorePreservesAcrossKindlessHumanNoteSteer(t *testing.T) {
	t.Parallel()
	s, dir := newAskStateSession(t, awaitAnswerCall("await"))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	// Record a legacy kindless human-note steer whose note origin lives only in
	// the client-mutation journal, then persist it onto the transcript.
	const noteID = "cm-legacy-note"
	if err := s.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		req := testClientMutationRequest(t, clientMutationMethodNotesHumanSet, noteID, struct{ Note string }{Note: "watch ingest"})
		snapshot.Journal[noteID] = clientMutationRecord{
			ClientMutationID:  req.ClientMutationID,
			Method:            req.Method,
			Payload:           req.Payload,
			PayloadHash:       req.PayloadHash,
			OperationState:    clientMutationOperationTerminal,
			ExecutionState:    "incorporated",
			ProjectionState:   appwire.MutationProjectionReflected,
			AttemptGeneration: 1,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed client mutation journal: %v", err)
	}
	steerTurn := schema.NewTurn(schema.TurnSteering, llm.User("watch ingest"))
	steerTurn.SteeringSource = events.SteeringSourceUser
	steerTurn.ClientMutationID = noteID
	if rec := s.recordTurn(steerTurn, steerTurn); !rec.Recorded {
		t.Fatalf("recordTurn legacy kindless note steer did not record")
	}

	meta := s.Meta()
	s.Close()
	restored := restoreAskSession(t, meta, dir)
	requireAwaiting(t, restored)
}

func TestSetGoalPreservesUnparseableAskAwaitingState(t *testing.T) {
	t.Parallel()
	s := newSession(t, withAdapter(newFakeAdapter("openai")), withStateDir(t.TempDir()))
	// Mirror a restored session whose trailing ask_user round failed to parse:
	// state is SessionAwaiting, while both askPending and awaitingAnswer are empty.
	s.mu.Lock()
	s.state = SessionAwaiting
	s.mu.Unlock()

	if _, err := s.SetGoal(tripwireCtx(t), "continue migrating"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if got := s.State(); got != SessionAwaiting {
		t.Fatalf("state = %q after SetGoal on an unparseable ask round, want %q", got, SessionAwaiting)
	}
}

func TestAwaitAnswerPromptUsesCustomResultToolName(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		ResultToolName: "submit_report",
		StateDir:       t.TempDir(),
		testOnly: testConfig{
			skipGitSnapshot: true,
			noSyncJobStore:  true,
		},
	}))
	prompt := stripToolInventory(s.cachedSystemPrompt)
	mentions := toolMentionCounts(prompt, map[string]bool{
		"communicate":   true,
		"submit_report": true,
	})
	if mentions["communicate"] != 0 {
		t.Fatalf("assembled prompt with custom ResultToolName named unregistered `communicate` %d time(s)", mentions["communicate"])
	}
	if mentions["submit_report"] == 0 {
		t.Fatalf("assembled prompt did not name custom result tool `submit_report`")
	}
}

func TestAwaitAnswerRetiredEndTurnErrorOmitsAwaitAnswerWhenUnavailable(t *testing.T) {
	t.Parallel()
	childCfg := SessionConfig{}
	childCfg.spawn.depth = 1
	childCfg.spawn.parentSessionID = "parent-session"

	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(rawCommunicateCall("legacy", `{"message":"done","end_turn":true}`))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(rawCommunicateCall("fixed", `{"message":"done","next":"send_and_end_turn"}`))
		},
	)
	s := newSession(t, withAdapter(adapter), withConfig(childCfg))
	if _, err := s.ProcessInput(tripwireCtx(t), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	// Pre-validation repair path (retiredResultToolShapeError) must not suggest
	// send_and_await_answer on a session that refuses it.
	res := communicateToolResult(t, s, "legacy")
	if !res.IsError {
		t.Fatalf("retired end_turn call succeeded unexpectedly: %s", res.Content)
	}
	if strings.Contains(fmt.Sprint(res.Content), schema.CommunicateNextSendAndAwaitAnswer) {
		t.Fatalf("pre-validation error on subagent suggested unavailable %q: %s", schema.CommunicateNextSendAndAwaitAnswer, res.Content)
	}
	// Direct registry Exec path must likewise omit send_and_await_answer.
	execRes := s.reg.ExecuteCall(tripwireCtx(t), execenv.NewLocalExecutionEnvironment(t.TempDir()), rawCommunicateCall("legacy-exec", `{"message":"done","end_turn":true}`))
	if !execRes.IsError {
		t.Fatalf("direct retired end_turn call succeeded unexpectedly: %s", execRes.Output)
	}
	if strings.Contains(execRes.Output, schema.CommunicateNextSendAndAwaitAnswer) {
		t.Fatalf("exec error on subagent suggested unavailable %q: %s", schema.CommunicateNextSendAndAwaitAnswer, execRes.Output)
	}
}

func TestAwaitAnswerRestorePreservesStopBlockedQuietWake(t *testing.T) {
	t.Parallel()
	t.Run("stop blocked then quiet yield preserves wait on restore", func(t *testing.T) {
		t.Parallel()
		s, dir := newAskStateSession(t,
			awaitAnswerCall("await"),
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(rawCommunicateCall("blocked", `{"message":"draft reply","next":"send_and_end_turn"}`))
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet", `{"message":"still waiting on partner","next":"log_quietly_and_end_turn"}`)
			},
		)
		var stops atomic.Int32
		installCommunicateStopHook(s, func() string {
			if stops.Add(1) == 1 {
				return `{"decision":"block","reason":"do not finish yet"}`
			}
			return `{}`
		})
		ctx := tripwireCtx(t)
		if _, err := s.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		requireAwaiting(t, s)

		enqueueCompletedJobNotification(t, s, "job-stop-blocked")
		if _, err := s.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("notification wake: %v", err)
		}
		// Live session preserved awaitingAnswer because Stop blocked the draft
		// and round 2 yielded quietly.
		requireAwaiting(t, s)

		meta := s.Meta()
		s.Close()
		restored := restoreAskSession(t, meta, dir)
		requireAwaiting(t, restored)
	})

	t.Run("stop approved end_turn clears wait on restore", func(t *testing.T) {
		t.Parallel()
		s, dir := newAskStateSession(t,
			awaitAnswerCall("await"),
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(rawCommunicateCall("approved", `{"message":"all done","next":"send_and_end_turn"}`))
			},
		)
		installCommunicateStopHook(s, func() string { return `{}` })
		ctx := tripwireCtx(t)
		if _, err := s.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		requireAwaiting(t, s)

		enqueueCompletedJobNotification(t, s, "job-stop-approved")
		if _, err := s.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("notification wake: %v", err)
		}
		if s.AwaitingAnswer() || s.State() != SessionIdle {
			t.Fatalf("live after approved end_turn: awaiting=%v state=%q, want cleared and idle", s.AwaitingAnswer(), s.State())
		}

		meta := s.Meta()
		s.Close()
		restored := restoreAskSession(t, meta, dir)
		if restored.AwaitingAnswer() || restored.State() != SessionIdle {
			t.Fatalf("restored after approved end_turn: awaiting=%v state=%q, want cleared and idle", restored.AwaitingAnswer(), restored.State())
		}
	})
}

func TestAwaitAnswerGoalContinuationClearsOnRestore(t *testing.T) {
	t.Parallel()
	t.Run("goal continuation yielding quietly keeps wait cleared on restore", func(t *testing.T) {
		t.Parallel()
		s, dir := newAskStateSession(t,
			awaitAnswerCall("await"),
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet-goal", `{"message":"waiting on migration job","next":"log_quietly_and_end_turn"}`)
			},
		)
		wireKickAndNotify(s)
		seedRunningBackgroundJob(t, s, "job-migration")
		seedProgressWatch(t, s, "job-migration")
		ctx := tripwireCtx(t)
		if _, err := s.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		requireAwaiting(t, s)

		if _, err := s.SetGoal(ctx, "finish the migration"); err != nil {
			t.Fatalf("SetGoal: %v", err)
		}
		if _, err := s.ProcessInputKind(ctx, "continue migration", nil, EntryContinuation); err != nil {
			t.Fatalf("goal continuation: %v", err)
		}
		if s.AwaitingAnswer() || s.State() != SessionIdle {
			t.Fatalf("live after quiet goal continuation: awaiting=%v state=%q, want cleared and idle", s.AwaitingAnswer(), s.State())
		}

		meta := s.Meta()
		s.Close()
		restored := restoreAskSession(t, meta, dir)
		if restored.AwaitingAnswer() || restored.State() != SessionIdle {
			t.Fatalf("restored after quiet goal continuation: awaiting=%v state=%q, want cleared and idle", restored.AwaitingAnswer(), restored.State())
		}
	})

	t.Run("newer send_and_await_answer after goal continuation still restores awaiting", func(t *testing.T) {
		t.Parallel()
		s, dir := newAskStateSession(t,
			awaitAnswerCall("await-old"),
			awaitAnswerCall("await-new"),
		)
		ctx := tripwireCtx(t)
		if _, err := s.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		requireAwaiting(t, s)

		if _, err := s.SetGoal(ctx, "finish the migration"); err != nil {
			t.Fatalf("SetGoal: %v", err)
		}
		if _, err := s.ProcessInputKind(ctx, "continue migration", nil, EntryContinuation); err != nil {
			t.Fatalf("goal continuation: %v", err)
		}
		requireAwaiting(t, s)

		meta := s.Meta()
		s.Close()
		restored := restoreAskSession(t, meta, dir)
		requireAwaiting(t, restored)
	})
}

func TestAwaitAnswerHumanNoteBareReplyPreservesLiveAndRestore(t *testing.T) {
	t.Parallel()
	s, dir := newAskStateSession(t,
		awaitAnswerCall("await"),
		func(llm.Request) llm.Response { return bareTextResponse("noted", llm.FinishReasonStop) },
	)
	ctx := tripwireCtx(t)
	if _, err := s.ProcessInput(ctx, "which database?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	if _, err := s.SetHumanNote("note-ack-1", "remember to check indexes too"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := s.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput(human note) ran=%v err=%v", ran, err)
	}
	requireAwaiting(t, s)

	meta := s.Meta()
	s.Close()
	restored := restoreAskSession(t, meta, dir)
	requireAwaiting(t, restored)

	// Explicit send_and_end_turn on a human-note carrier still clears the wait.
	s2, dir2 := newAskStateSession(t,
		awaitAnswerCall("await"),
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(rawCommunicateCall("finish", `{"message":"done after note","next":"send_and_end_turn"}`))
		},
	)
	if _, err := s2.ProcessInput(ctx, "which database?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s2)
	if _, err := s2.SetHumanNote("note-ack-2", "use postgres; ship it"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := s2.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput(explicit end_turn) ran=%v err=%v", ran, err)
	}
	if s2.AwaitingAnswer() || s2.State() != SessionIdle {
		t.Fatalf("explicit send_and_end_turn on note carrier left awaiting=%v state=%q, want cleared and idle", s2.AwaitingAnswer(), s2.State())
	}
	meta2 := s2.Meta()
	s2.Close()
	restored2 := restoreAskSession(t, meta2, dir2)
	if restored2.AwaitingAnswer() || restored2.State() != SessionIdle {
		t.Fatalf("restored after explicit send_and_end_turn left awaiting=%v state=%q, want cleared and idle", restored2.AwaitingAnswer(), restored2.State())
	}
}

func TestAwaitAnswerHumanNoteQuietYieldAllowedWithoutBackgroundWork(t *testing.T) {
	t.Parallel()
	s, dir := newAskStateSession(t,
		awaitAnswerCall("await"),
		func(llm.Request) llm.Response {
			return quietYieldResponse("quiet-note-ack", `{"message":"noted whiteboard update; still waiting on partner","next":"log_quietly_and_end_turn"}`)
		},
	)
	ctx := tripwireCtx(t)
	if _, err := s.ProcessInput(ctx, "which database?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	if _, err := s.SetHumanNote("note-quiet-1", "also keep backups in mind"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := s.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput(human note quiet ack) ran=%v err=%v", ran, err)
	}
	if res := communicateToolResult(t, s, "quiet-note-ack"); res == nil || res.IsError {
		t.Fatalf("log_quietly_and_end_turn on human-note wake failed: %+v", res)
	}
	requireAwaiting(t, s)

	meta := s.Meta()
	s.Close()
	restored := restoreAskSession(t, meta, dir)
	requireAwaiting(t, restored)
}

func TestAwaitAnswerFailedWakePreservesPausedGoal(t *testing.T) {
	t.Parallel()
	policy := llm.RetryPolicy{MaxRetries: 0}
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(llm.Request) llm.Response {
			switch calls.Add(1) {
			case 1:
				return agenttest.ToolCallResponse(rawCommunicateCall("await", awaitAnswerArgs))
			default:
				return agenttest.FinalResponse("resumed after answer")
			}
		},
		FaultResponder: func(llm.Request) error {
			if calls.Load() == 1 {
				calls.Add(1)
				return errors.New("provider unavailable during background wake")
			}
			return nil
		},
	}
	c := llm.NewClient()
	c.Register(adapter)
	s := newSession(t, withClient(c), withStateDir(t.TempDir()), withConfig(SessionConfig{LLMRetryPolicy: &policy}))
	wireKickAndNotify(s)

	ctx := tripwireCtx(t)
	if started, err := s.SetGoal(ctx, "finish the migration"); err != nil || !started {
		t.Fatalf("SetGoal started=%v err=%v", started, err)
	}
	if _, err := s.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("initial ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	// A background notification wake exhausts retries while awaitingAnswer is set.
	enqueueCompletedJobNotification(t, s, "job-failed-wake")
	if _, err := s.ProcessInputKind(ctx, "", nil, EntryNotification); err == nil {
		t.Fatal("background notification wake unexpectedly succeeded")
	}
	if !s.AwaitingAnswer() {
		t.Fatal("AwaitingAnswer() cleared after failed background wake, want preserved")
	}
	if got := s.WireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("WireState() = %q, want %q", got, appwire.ThreadStatusSystemError)
	}
	if snap := goalSnapshot(t, s); snap.Status != "active" {
		t.Fatalf("paused goal status after failed background wake = %q, want active", snap.Status)
	}

	// Answering clears the wait and the still-active goal resumes driving
	// continuation turns instead of staying blocked by the failed wake.
	if _, err := s.ProcessInput(ctx, "use postgres", nil); err != nil {
		t.Fatalf("answer ProcessInput: %v", err)
	}
	if s.AwaitingAnswer() {
		t.Fatal("AwaitingAnswer() still true after answer")
	}
	if snap := goalSnapshot(t, s); snap.Iterations < 1 {
		t.Fatalf("goal did not resume after answer: iterations=%d status=%q", snap.Iterations, snap.Status)
	}
}
