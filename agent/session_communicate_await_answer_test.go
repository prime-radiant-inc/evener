package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

const awaitAnswerArgs = `{"content":"Which database should I use?","next":"send_and_await_answer"}`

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
	if awaiting, turnID := s.AwaitingAnswerState(); !awaiting || turnID == "" {
		t.Fatalf("AwaitingAnswerState() = (%v, %q), want (true, non-empty)", awaiting, turnID)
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
		{name: "blank message", args: `{"content":"   ","next":"send_and_await_answer"}`},
		{name: "meaningful output", args: `{"content":"Which db?","next":"send_and_await_answer","output":{"data":{"answer":1}}}`},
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
		{name: "end turn", args: `{"content":"done","next":"send_and_end_turn"}`, wantStop: 1},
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
			return agenttest.ToolCallResponse(rawCommunicateCall("blocked", `{"content":"first reply","next":"send_and_end_turn"}`))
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
			return quietYieldResponse("quiet", `{"content":"checked the build","next":"log_quietly_and_end_turn"}`)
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
			return quietYieldResponse(id, `{"content":"background check complete; still waiting","next":"log_quietly_and_end_turn"}`)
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
	for _, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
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
				return quietYieldResponse(fmt.Sprintf("quiet-after-%d", i), `{"content":"still waiting","next":"log_quietly_and_end_turn"}`)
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

// Status readers may sample the marker while an answer clears it.
func TestAwaitAnswerConcurrentSampling(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", awaitAnswerCall("await"))
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requireAwaiting(t, s)

	var wg sync.WaitGroup
	wg.Go(s.clearAskPending)
	for range 4 {
		wg.Add(2)
		go func() { defer wg.Done(); s.AwaitingAnswer() }()
		go func() { defer wg.Done(); s.Meta() }()
	}
	wg.Wait()
	if s.AwaitingAnswer() {
		t.Fatalf("AwaitingAnswer() = true after the answer cleared it")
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
	s.questions.SetAwaitingAnswer(false, "")
	s.syncIdleBlockedLocked()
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
		{name: "end turn without output", args: `{"content":"done","next":"send_and_end_turn"}`, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := newFakeAdapter("openai",
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("probe", tc.args))
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("recover", `{"content":"recovered","output":"recovered","next":"send_and_end_turn"}`))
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
				agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()),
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
			return quietYieldResponse("quiet", `{"content":"checked finished job","next":"log_quietly_and_end_turn"}`)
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
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		req := testClientMutationRequest(t, mutationstore.MethodNotesHumanSet, noteID, struct{ Note string }{Note: "watch ingest"})
		snapshot.Journal[noteID] = mutationstore.Record{
			ClientMutationID:  req.ClientMutationID,
			Method:            req.Method,
			Payload:           req.Payload,
			PayloadHash:       req.PayloadHash,
			OperationState:    mutationstore.OperationTerminal,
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
			return agenttest.ToolCallResponse(rawCommunicateCall("legacy", `{"content":"done","end_turn":true}`))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(rawCommunicateCall("fixed", `{"content":"done","next":"send_and_end_turn"}`))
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
	execRes := s.reg.ExecuteCall(tripwireCtx(t), execenv.NewLocalExecutionEnvironment(t.TempDir()), rawCommunicateCall("legacy-exec", `{"content":"done","end_turn":true}`))
	if !execRes.IsError {
		t.Fatalf("direct retired end_turn call succeeded unexpectedly: %s", execRes.Output)
	}
	if strings.Contains(execRes.Output, schema.CommunicateNextSendAndAwaitAnswer) {
		t.Fatalf("exec error on subagent suggested unavailable %q: %s", schema.CommunicateNextSendAndAwaitAnswer, execRes.Output)
	}
}

func closeAndRestoreSession(t *testing.T, s *Session, dir string) *Session {
	t.Helper()
	meta := s.Meta()
	s.Close()
	return restoreAskSession(t, meta, dir)
}

func requireAwaitState(t *testing.T, s *Session, wantAwaiting bool, label string) {
	t.Helper()
	if wantAwaiting {
		requireAwaiting(t, s)
		return
	}
	if s.AwaitingAnswer() || s.State() != SessionIdle {
		t.Fatalf("%s: awaiting=%v state=%q, want cleared and idle", label, s.AwaitingAnswer(), s.State())
	}
}

func TestAwaitAnswerRestoreBoundaries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		steps        []func(llm.Request) llm.Response
		setup        func(t *testing.T, s *Session)
		run          func(t *testing.T, s *Session)
		wantAwaiting bool
	}{
		{
			name: "stop blocked then quiet yield preserves wait",
			steps: []func(llm.Request) llm.Response{
				awaitAnswerCall("await"),
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("blocked", `{"content":"draft reply","next":"send_and_end_turn"}`))
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet", `{"content":"still waiting on partner","next":"log_quietly_and_end_turn"}`)
				},
			},
			setup: func(t *testing.T, s *Session) {
				var stops atomic.Int32
				installCommunicateStopHook(s, func() string {
					if stops.Add(1) == 1 {
						return `{"decision":"block","reason":"do not finish yet"}`
					}
					return `{}`
				})
			},
			run: func(t *testing.T, s *Session) {
				enqueueCompletedJobNotification(t, s, "job-stop-blocked")
				if _, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
					t.Fatalf("notification wake: %v", err)
				}
			},
			wantAwaiting: true,
		},
		{
			name: "stop approved end_turn clears wait",
			steps: []func(llm.Request) llm.Response{
				awaitAnswerCall("await"),
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("approved", `{"content":"all done","next":"send_and_end_turn"}`))
				},
			},
			setup: func(t *testing.T, s *Session) {
				installCommunicateStopHook(s, func() string { return `{}` })
			},
			run: func(t *testing.T, s *Session) {
				enqueueCompletedJobNotification(t, s, "job-stop-approved")
				if _, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
					t.Fatalf("notification wake: %v", err)
				}
			},
			wantAwaiting: false,
		},
		{
			name: "goal continuation yielding quietly keeps wait cleared",
			steps: []func(llm.Request) llm.Response{
				awaitAnswerCall("await"),
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-goal", `{"content":"waiting on migration job","next":"log_quietly_and_end_turn"}`)
				},
			},
			setup: func(t *testing.T, s *Session) {
				wireKickAndNotify(s)
				seedRunningBackgroundJob(t, s, "job-migration")
				seedProgressWatch(t, s, "job-migration")
			},
			run: func(t *testing.T, s *Session) {
				ctx := tripwireCtx(t)
				if _, err := s.SetGoal(ctx, "finish the migration"); err != nil {
					t.Fatalf("SetGoal: %v", err)
				}
				if _, err := s.ProcessInputKind(ctx, "continue migration", nil, EntryContinuation); err != nil {
					t.Fatalf("goal continuation: %v", err)
				}
			},
			wantAwaiting: false,
		},
		{
			name: "newer send_and_await_answer after goal continuation restores awaiting",
			steps: []func(llm.Request) llm.Response{
				awaitAnswerCall("await-old"),
				awaitAnswerCall("await-new"),
			},
			run: func(t *testing.T, s *Session) {
				ctx := tripwireCtx(t)
				if _, err := s.SetGoal(ctx, "finish the migration"); err != nil {
					t.Fatalf("SetGoal: %v", err)
				}
				if _, err := s.ProcessInputKind(ctx, "continue migration", nil, EntryContinuation); err != nil {
					t.Fatalf("goal continuation: %v", err)
				}
			},
			wantAwaiting: true,
		},
		{
			name: "human-note tool-free ack preserves wait",
			steps: []func(llm.Request) llm.Response{
				awaitAnswerCall("await"),
				func(llm.Request) llm.Response { return bareTextResponse("noted", llm.FinishReasonStop) },
			},
			run: func(t *testing.T, s *Session) {
				if _, err := s.SetHumanNote("note-ack-1", "remember to check indexes too"); err != nil {
					t.Fatalf("SetHumanNote: %v", err)
				}
				if _, ran, err := s.ProcessPendingUserInput(tripwireCtx(t), nil); err != nil || !ran {
					t.Fatalf("ProcessPendingUserInput(human note) ran=%v err=%v", ran, err)
				}
			},
			wantAwaiting: true,
		},
		{
			name: "human-note explicit send_and_end_turn clears wait",
			steps: []func(llm.Request) llm.Response{
				awaitAnswerCall("await"),
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("finish", `{"content":"done after note","next":"send_and_end_turn"}`))
				},
			},
			run: func(t *testing.T, s *Session) {
				if _, err := s.SetHumanNote("note-ack-2", "use postgres; ship it"); err != nil {
					t.Fatalf("SetHumanNote: %v", err)
				}
				if _, ran, err := s.ProcessPendingUserInput(tripwireCtx(t), nil); err != nil || !ran {
					t.Fatalf("ProcessPendingUserInput(explicit end_turn) ran=%v err=%v", ran, err)
				}
			},
			wantAwaiting: false,
		},
		{
			name: "human-note quiet yield allowed without background work",
			steps: []func(llm.Request) llm.Response{
				awaitAnswerCall("await"),
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-note-ack", `{"content":"noted whiteboard update; still waiting on partner","next":"log_quietly_and_end_turn"}`)
				},
			},
			run: func(t *testing.T, s *Session) {
				if _, err := s.SetHumanNote("note-quiet-1", "also keep backups in mind"); err != nil {
					t.Fatalf("SetHumanNote: %v", err)
				}
				if _, ran, err := s.ProcessPendingUserInput(tripwireCtx(t), nil); err != nil || !ran {
					t.Fatalf("ProcessPendingUserInput(human note quiet ack) ran=%v err=%v", ran, err)
				}
				if res := communicateToolResult(t, s, "quiet-note-ack"); res == nil || res.IsError {
					t.Fatalf("log_quietly_and_end_turn on human-note wake failed: %+v", res)
				}
			},
			wantAwaiting: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, dir := newAskStateSession(t, tc.steps...)
			if tc.setup != nil {
				tc.setup(t, s)
			}
			if _, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			requireAwaiting(t, s)

			tc.run(t, s)
			requireAwaitState(t, s, tc.wantAwaiting, "live")
			restored := closeAndRestoreSession(t, s, dir)
			requireAwaitState(t, restored, tc.wantAwaiting, "restored")
		})
	}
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

// newTestSessionForState builds a fresh idle session (no events drained) for
// direct testing of the settle-state helpers, mirroring the construction
// pattern used by session_lifecycle_test.go / session_goal_test.go.
func newTestSessionForState(t *testing.T) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai"))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("test-model")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func TestSettleGoalOnIdle_ReportsKick(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForState(t)
	// No goal set: settle must report kicked=false.
	if kicked := sess.settleGoalOnIdle(); kicked {
		t.Fatal("settleGoalOnIdle with no goal reported kicked=true")
	}
	// Active goal + wired kick: settle must kick and report it.
	kickCh := make(chan string, 1)
	sess.SetKickFunc(func(p string) { kickCh <- p })
	if _, err := sess.SetGoal(context.Background(), "test objective"); err != nil {
		t.Fatal(err)
	}
	<-kickCh // drain the SetGoal idle-kick itself
	sess.mu.Lock()
	sess.goal.SetInTurnLocked(true) // simulate the turn-tail window
	sess.mu.Unlock()
	if kicked := sess.settleGoalOnIdle(); !kicked {
		t.Fatal("settleGoalOnIdle with an active goal did not report kicked=true")
	}
	select {
	case <-kickCh:
	default:
		t.Fatal("settleGoalOnIdle reported kicked but no kick arrived")
	}
}

func TestProcessInput_InterruptStaysIdle(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	called, blocker := make(chan struct{}), make(chan struct{})
	// The reply that arrives after the interrupt asks a question, which is what
	// would arm awaiting had the turn not been interrupted.
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { close(called); <-blocker; return askAwaitingResponse(req) }))
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(t.TempDir()), withConfig(SessionConfig{}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _, _ = sess.ProcessInput(ctx, "hello", nil); close(done) }()
	<-called
	cancel()
	close(blocker)
	<-done
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("interrupted turn left state %q, want idle", got)
	}
}

func TestProcessInput_NextInputClearsAwaiting(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", askAwaitingResponse, func(llm.Request) llm.Response { return agenttest.FinalResponse("answered") }))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("test-model")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "first", nil); err != nil {
		t.Fatal(err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want awaiting before second input", got)
	}
	if _, err := sess.ProcessInput(ctx, "second", nil); err != nil {
		t.Fatal(err)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after the answering turn = %q, want idle", got)
	}
}

func TestWireState_RunningChildDoesNotMakeIdleParentActive(t *testing.T) {
	t.Parallel()
	parent := newTestSessionForState(t)
	child := newTestSessionForState(t)
	parent.subagents.track(&subagent{id: child.ID(), sess: child, running: true})

	if got := parent.WireState(); got != string(SessionIdle) {
		t.Fatalf("WireState with only a running child = %q, want %q", got, SessionIdle)
	}
	if !parent.autonomyInFlight() {
		t.Fatal("a running child must remain autonomy in flight for settle and restore")
	}
}

// Only a child doing work counts as autonomy: running, being driven, or
// finalizing a generation. A finished child's runtime kept warm for a quick
// follow-up will not move its parent, nor will a closed one.
func TestAutonomyInFlight_CountsOnlyWorkingChildren(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                 string
		running, driving, finalizing, closed bool
		want                                 bool
	}{
		{name: "running", running: true, want: true},
		{name: "driving", driving: true, want: true},
		{name: "finalizing", finalizing: true, want: true},
		{name: "warm idle", want: false},
		{name: "closed", running: true, closed: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent := newTestSessionForState(t)
			child := newTestSessionForState(t)
			parent.subagents.track(&subagent{id: child.ID(), sess: child, running: tc.running, driving: tc.driving, finalizing: tc.finalizing, closed: tc.closed})
			if got := parent.autonomyInFlight(); got != tc.want {
				t.Fatalf("autonomyInFlight = %v, want %v", got, tc.want)
			}
		})
	}
}

// A child that has stopped finalizing locally still counts as work until its
// finalize tail releases the delegate's finalization: its report may not have
// reached the parent yet.
func TestAutonomyInFlight_CountsChildInFinalizeTail(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	parent := newTestSessionForState(t)
	parent.delegateController = c
	child := newTestSessionForState(t)
	child.owningDelegateID = "dlg_tail"
	parent.subagents.track(&subagent{id: child.ID(), sess: child})
	if parent.autonomyInFlight() {
		t.Fatal("a warm idle child with no finalization counted as work")
	}
	c.mu.Lock()
	c.live["dlg_tail"] = &delegateLiveState{runtime: child, finalizing: children.NewFinalization(delegateLease{delegateID: "dlg_tail"}, child)}
	c.mu.Unlock()
	if !parent.autonomyInFlight() {
		t.Fatal("a child in its finalize tail must count as work")
	}
}

func TestWireState_PendingParentWorkMakesIdleParentActive(t *testing.T) {
	t.Parallel()
	withNotification := newTestSessionForState(t)
	// Idle with no autonomy: wire state == raw state.
	if got := withNotification.WireState(); got != string(SessionIdle) {
		t.Fatalf("WireState idle = %q", got)
	}
	withNotification.enqueueJobNotification(delivery.JobNotification{})
	if got := withNotification.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState with pending notification = %q, want %q", got, SessionProcessing)
	}

	withQueuedInput := newTestSessionForState(t)
	if err := withQueuedInput.Enqueue(context.Background(), "queued follow-up"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if got := withQueuedInput.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState with queued input = %q, want %q", got, SessionProcessing)
	}
}

// TestWireState_AwaitingOutranksAutonomy pins the projection precedence rule:
// the autonomy-in-flight override upgrades idle ONLY — awaiting is never
// masked as "active". Today the settle suppressors keep the two from
// coexisting at the settle itself, but a notification can land after the
// session has settled awaiting, and the ask-user-question design makes the
// coexistence routine: an asking session rests awaiting while its children
// run and their completion notifications queue behind the entry gate. If the
// override ever outranked awaiting, the question would read as "working"
// forever while the wakes that could clear it stay gated on the very answer
// the user was never told to give.
func TestWireState_AwaitingOutranksAutonomy(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", askAwaitingResponse))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("test-model")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state after clean completion = %q, want %q", got, SessionAwaiting)
	}
	// A job notification lands after the session settled awaiting.
	sess.enqueueJobNotification(delivery.JobNotification{})
	if got := sess.WireState(); got != string(SessionAwaiting) {
		t.Fatalf("WireState awaiting+pending notification = %q, want %q (awaiting outranks autonomy)", got, SessionAwaiting)
	}
}

func TestRestore_UserLastTurnStaysIdle(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	blocker := make(chan struct{})
	c.Register(newFakeAdapter("openai", askAwaitingResponse, func(req llm.Request) llm.Response { <-blocker; return agenttest.FinalResponse("late") }))
	dir := t.TempDir()
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("test-model")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := sess.ProcessInput(ctx, "question", nil); err != nil {
		t.Fatal(err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state after ask_user = %q, want %q (test setup broken)", got, SessionAwaiting)
	}
	done := make(chan struct{})
	go func() { _, _ = sess.ProcessInput(ctx, "dangling question", nil); close(done) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	close(blocker)
	<-done
	id := sess.ID()
	sess.Close()

	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}

	c2 := llm.NewClient()
	c2.Register(&fakeAdapter{name: "openai"})
	restored, err := RestoreSessionFromMeta(c2, withTestSessionNamer(c2, NewOpenAIProfile("test-model")), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer restored.Close()
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored user-last session state = %q, want idle", got)
	}
}

// A live child must not replace the pending ask as the resting state.
func TestAwaitingWithLiveChild(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", askAwaitingResponse))
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	child := newTestSessionForState(t)
	sess.subagents.mu.Lock()
	sess.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child, running: true})
	sess.subagents.mu.Unlock()
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want awaiting while the question remains pending", got)
	}
}

// restoreAfter runs inputs through a fresh session scripted with steps, then
// restores it, returning the live and restored states.
func restoreAfter(t *testing.T, steps []func(llm.Request) llm.Response, run func(context.Context, *Session)) (live, restored SessionState) {
	t.Helper()
	dir, meta, live := saveAfter(t, steps, run)
	again := restoreSaved(t, dir, meta, RestoreSessionConfig{})
	defer again.Close()
	return live, again.State()
}

// saveAfter runs inputs through a fresh session scripted with steps, closes
// it, and returns its state dir, saved meta, and the state it closed in.
func saveAfter(t *testing.T, steps []func(llm.Request) llm.Response, run func(context.Context, *Session)) (string, schema.SessionMeta, SessionState) {
	t.Helper()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", steps...))
	dir := t.TempDir()
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("test-model")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run(ctx, sess)
	live := sess.State()
	id := sess.ID()
	sess.Close()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	return dir, meta, live
}

// restoreSaved restores a session saveAfter saved, with cfg's runtime-only
// restore configuration. The caller closes it.
func restoreSaved(t *testing.T, dir string, meta schema.SessionMeta, cfg RestoreSessionConfig) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	cfg.StateDir = dir
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, NewOpenAIProfile("test-model")), execenv.NewLocalExecutionEnvironment(dir), meta, cfg)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	return sess
}

// A tool result replaced by a failed PostToolUse hook keeps its typed state.
func TestExecTool_HookContextFailureKeepsToolState(t *testing.T) {
	t.Parallel()
	sess, _ := intg_hookSession(t, `{
		"hooks": {
			"PostToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PostToolUse\",\"additionalContext\":\"post-context-note\"}}'"}]}
			]
		}
	}`)
	defer sess.Close()
	sess.registerTool("stateful_probe", "returns tool state", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		quiet := true
		return tool.StateResult{Output: "ok", State: schema.CommunicateToolState{Quiet: &quiet}}, nil
	})
	// A retiring session refuses the hook context's steering.
	retirement, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	retirement.mu.Lock()
	retirement.phase = "claimed"
	retirement.mu.Unlock()
	sess.retirementController.Store(retirement)

	res := sess.execTool(context.Background(), llm.ToolCallData{ID: "call_state", Name: "stateful_probe", Arguments: json.RawMessage(`{}`)}, "")
	if !res.IsError {
		t.Fatalf("result = %+v, want the hook-failure error", res)
	}
	if string(res.ToolState) != `{"communicate_quiet":true}` {
		t.Fatalf("tool state = %s, want the original kept", res.ToolState)
	}
}

// A delegate report must not displace a pending question.
func TestAwaitingAtSettleWithPendingDelegateReport(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	f := newFakeAdapter("openai", askAwaitingResponse)
	sess := newSession(t, withDir(stateDir), withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}), withAdapter(f))
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	// Settle again from idle, now beside a warm idle reporter whose report is
	// armed: the delegate finished while the turn was writing its question.
	sess.mu.Lock()
	sess.state = SessionIdle
	sess.mu.Unlock()
	child := newTestSessionForState(t)
	sess.subagents.track(&subagent{id: child.ID(), sess: child})
	const id = "delegate:dlg_x/delivery/1"
	if ok, err := sess.appendDelegateNotificationDurably(id, `<delegate-notification delegate_id="dlg_x">done</delegate-notification>`); err != nil || !ok {
		t.Fatalf("append delegate notification: %v %v", ok, err)
	}
	if err := sess.armDelegateAttention(id); err != nil {
		t.Fatal(err)
	}
	sess.armAwaitingAtSettle()
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want awaiting with a pending ask and delegate report", got)
	}
}

func askAwaitingResponse(llm.Request) llm.Response {
	return agenttest.ToolCallResponse(agenttest.AskUserCall("ask-awaiting", agenttest.AskUserArgsValid()))
}

func TestPendingQuestionRestsAwaitingWithInputQueued(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withSteps(askAwaitingResponse))
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	// Settle again from idle with a message queued, as a human-note carrier
	// round that left the question pending would.
	sess.mu.Lock()
	sess.state = SessionIdle
	sess.mu.Unlock()
	if err := sess.Enqueue(ctx, "later"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	sess.armAwaitingAtSettle()
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want awaiting while the question is pending", got)
	}
}

// A pending question upgrades only an open, idle session: a settle that
// finds the session still processing, or closing, leaves that state alone.
func TestPendingQuestionUpgradesOnlyAnOpenIdleSession(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withSteps(askAwaitingResponse))
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()
	sess.armAwaitingAtSettle()
	if got := sess.State(); got != SessionProcessing {
		t.Fatalf("state = %q, want processing left alone", got)
	}
	// A retiring session is closing while its state still reads idle, so
	// only the closing check keeps the settle from upgrading it.
	sess.mu.Lock()
	sess.state = SessionIdle
	sess.closing = true
	sess.mu.Unlock()
	sess.armAwaitingAtSettle()
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state = %q while closing, want idle left alone", got)
	}
}

func TestFilteredWakeKeepsAnIdleRest(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("filtered wake: %v", err)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after a filtered wake = %q, want idle", got)
	}
}

// TestSessionHasWakeableWork pins every wake source hasWakeableWork counts
// for a resting session, plus the bare session it must refuse: a wake exists
// when autonomous work or user steering is runnable, a managed job runs or
// finalizes, a question waits on the user, or any holder manager keeps an armed
// watch that can deliver a wake. Detached processes and held or daemon steering
// do not count.
func TestSessionHasWakeableWork(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		want bool
		seed func(t *testing.T, s *Session)
	}{
		{
			name: "bare session has no wakeable work",
			want: false,
			seed: func(_ *testing.T, _ *Session) {},
		},
		{
			name: "pending job notification wakes",
			want: true,
			seed: func(_ *testing.T, s *Session) {
				s.enqueueJobNotificationAndNotify(delivery.JobNotification{})
			},
		},
		{
			name: "working subagent wakes",
			want: true,
			seed: func(t *testing.T, s *Session) {
				child := newTestSessionForState(t)
				s.subagents.track(&subagent{id: child.ID(), sess: child, running: true})
			},
		},
		{
			name: "running detached process alone cannot wake",
			want: false,
			seed: func(_ *testing.T, s *Session) {
				s.recordDetachedProcess(execenv.DetachedProcess{PID: 4321, Done: make(chan struct{})})
			},
		},
		{
			name: "running managed job wakes",
			want: true,
			seed: func(t *testing.T, s *Session) {
				now := time.Now().UTC()
				if err := s.jobManager.appendEvent(jobstore.Event{
					Kind: jobstore.EventJobStarted, TS: now, JobID: "job_x",
					Type: jobstore.JobShell, OwnerSessionID: s.ID(), StartedAt: &now,
				}); err != nil {
					t.Fatal(err)
				}
				if ids := sessionRunningJobIDs(s); len(ids) != 1 || ids[0] != "job_x" {
					t.Fatalf("sessionRunningJobIDs = %v, want [job_x]", ids)
				}
			},
		},
		{
			name: "runnable user steering wakes",
			want: true,
			seed: func(t *testing.T, s *Session) {
				if err := s.SteerFromUser("please continue"); err != nil {
					t.Fatal(err)
				}
				if !s.hasRunnableUserSteering() {
					t.Fatal("user steering was not admitted")
				}
			},
		},
		{
			name: "Stop-held user steering cannot wake",
			want: false,
			seed: func(t *testing.T, s *Session) {
				if err := s.SteerFromUser("please continue"); err != nil {
					t.Fatal(err)
				}
				if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
					snapshot.SteeringHeld = true
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if !s.hasPendingUserSteering() || s.hasRunnableUserSteering() {
					t.Fatal("user steering must remain pending but held")
				}
			},
		},
		{
			name: "daemon steering alone cannot wake",
			want: false,
			seed: func(t *testing.T, s *Session) {
				if err := s.Steer("context for the next turn"); err != nil {
					t.Fatal(err)
				}
				if !s.hasPendingSteering() || s.hasRunnableUserSteering() {
					t.Fatal("only daemon steering must be pending")
				}
			},
		},
		{
			name: "live managed run wakes without a running journal record",
			want: true,
			seed: func(_ *testing.T, s *Session) {
				jm := s.jobManager
				jm.mu.Lock()
				jm.runs.Put(&job.Run{Rec: &jobstore.JobRecord{JobID: "job_finalizing"}})
				jm.mu.Unlock()
			},
		},
		{
			name: "pending question wakes",
			want: true,
			seed: func(_ *testing.T, s *Session) {
				s.mu.Lock()
				s.questions.Replace(append(s.questions.Questions(), admission.AskQuestion{}))
				s.mu.Unlock()
			},
		},
		{
			name: "armed timer watch in own manager wakes",
			want: true,
			seed: func(t *testing.T, s *Session) {
				t.Cleanup(s.Close)
				if _, err := s.jobManager.configureWatch(watch.Request{
					Target:       watch.Caller,
					Source:       "self",
					AfterSeconds: 3600,
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "idle child manager watch wakes root receiver",
			want: true,
			seed: func(t *testing.T, s *Session) {
				child := newTestSessionForState(t)
				t.Cleanup(child.Close)
				s.subagents.track(&subagent{id: child.ID(), sess: child})
				if _, err := child.jobManager.configureWatch(watch.Request{
					Target: watch.Caller, Source: "self", AfterSeconds: 3600,
					ReceiverSessionID: s.ID(), ReceiverNotify: s.enqueueJobNotificationAndNotify,
				}); err != nil {
					t.Fatal(err)
				}
				if s.hasWorkingSubagent() || child.autonomyInFlight() {
					t.Fatal("child must be idle")
				}
				if s.jobManager.hasArmedWatch() || !child.jobManager.hasArmedWatch() {
					t.Fatal("only the child's manager must hold an armed watch")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestSessionForState(t)
			tc.seed(t, s)
			if got := s.hasWakeableWork(); got != tc.want {
				t.Fatalf("hasWakeableWork = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSessionHasWakeableWorkTimerHandoff(t *testing.T) {
	t.Parallel()
	s := newTestSessionForState(t)
	t.Cleanup(s.Close)
	jm := s.jobManager
	res, err := jm.configureWatch(watch.Request{
		Target: watch.Caller, Source: "self", AfterSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	key, cfg, ok := jm.watchConfigByIDLocked(res.WatchID)
	jm.mu.Unlock()
	if !ok {
		t.Fatal("timer was not registered")
	}
	enqueue := jm.enqueue
	observed := false
	jm.enqueue = func(n delivery.JobNotification) {
		observed = true
		if !jm.hasNoticeEmissionInFlight() {
			t.Error("timer emission must remain in flight during enqueue")
		}
		if jm.hasArmedWatch() || s.peekNotifications() != 0 {
			t.Error("timer must be spent before its notification reaches the queue")
		}
		if !s.hasWakeableWork() {
			t.Error("firing timer must remain wakeable until enqueue")
		}
		enqueue(n)
	}
	if jm.fireProgressTick(key, cfg) {
		t.Fatal("one-shot timer must retire")
	}
	jm.mu.Lock()
	inFlight := jm.noticesInFlight
	jm.mu.Unlock()
	if inFlight != 0 || jm.hasArmedWatch() {
		t.Fatal("spent timer must have no remaining producer signal")
	}
	if !observed || s.peekNotifications() != 1 || !s.hasWakeableWork() {
		t.Fatal("timer must hand off to one queued notification")
	}
}

// An event watch's notification must keep the receiving session wakeable
// from the fire until it is queued, on every fire.
func TestSessionHasWakeableWorkEventWatchHandoff(t *testing.T) {
	t.Parallel()
	root := newTestSessionForState(t)
	t.Cleanup(root.Close)
	child := newTestSessionForState(t)
	t.Cleanup(child.Close)
	root.subagents.track(&subagent{id: child.ID(), sess: child})
	jm := child.jobManager
	observed := 0
	_, err := jm.configureWatch(watch.Request{
		Target: "*", Events: []string{"job.notification"}, ReceiverSessionID: root.ID(),
		ReceiverNotify: func(n delivery.JobNotification) {
			observed++
			if !jm.hasNoticeEmissionInFlight() {
				t.Error("event watch emission must be in flight until its notification is queued")
			}
			if !root.hasWakeableWork() {
				t.Error("event watch must keep the receiver wakeable until enqueue")
			}
			root.enqueueJobNotificationAndNotify(n)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fire := func() {
		jm.onSessionEvent(events.SessionEvent{
			Kind: events.EventJobFinished, SessionID: child.ID(), Data: events.JobFinishedData{},
		})
	}
	settled := func(wantQueued int) {
		t.Helper()
		jm.mu.Lock()
		inFlight := jm.noticesInFlight
		jm.mu.Unlock()
		if inFlight != 0 {
			t.Fatal("handed-off event watch must leave no notice emission in flight")
		}
		if observed != wantQueued || root.peekNotifications() != wantQueued || !root.hasWakeableWork() {
			t.Fatalf("handoff = observed:%d queued:%d wakeable:%t, want %d queued notifications", observed, root.peekNotifications(), root.hasWakeableWork(), wantQueued)
		}
	}
	if root.hasWorkingSubagent() || child.autonomyInFlight() {
		t.Fatal("child must be idle")
	}
	fire()
	settled(1)
	fire()
	settled(2)
}

func TestSessionHasWakeableWorkJobFinalizationHandoff(t *testing.T) {
	t.Parallel()
	s := newTestSessionForState(t)
	t.Cleanup(s.Close)
	jm := s.jobManager
	rec, err := jm.createShell(createShellOpts{Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	pendingObserved := false
	jm.testOnlyAfterNotifyPendingAppend = func(jobID string) {
		pendingObserved = true
		if !jm.hasLiveRuns() {
			t.Error("finalizing run must stay live at the notification-pending seam")
		}
		if !jm.hasNoticeEmissionInFlight() {
			t.Error("job emission must already be in flight at the notification-pending seam")
		}
		if jobID != rec.JobID || len(sessionRunningJobIDs(s)) != 0 || s.peekNotifications() != 0 {
			t.Error("terminal job must no longer be journaled running, with notification not yet queued")
		}
		if !s.hasWakeableWork() {
			t.Error("finalizing live run must remain wakeable")
		}
	}
	enqueue := jm.enqueue
	enqueueObserved := false
	jm.enqueue = func(n delivery.JobNotification) {
		enqueueObserved = true
		if !jm.hasNoticeEmissionInFlight() {
			t.Error("job emission must remain in flight during enqueue")
		}
		if jm.hasLiveRuns() || s.peekNotifications() != 0 {
			t.Error("run must be removed before its notification reaches the queue")
		}
		if !s.hasWakeableWork() {
			t.Error("removed run must remain wakeable until enqueue")
		}
		enqueue(n)
	}
	if err := jm.finalizeWithRun(rec.JobID, func(*job.Run) (jobstore.Status, string, *int, error) {
		return jobstore.StatusCompleted, "", nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	inFlight := jm.noticesInFlight
	jm.mu.Unlock()
	if inFlight != 0 || jm.hasLiveRuns() {
		t.Fatal("finalized job must have no remaining producer signal")
	}
	if !pendingObserved || !enqueueObserved || s.peekNotifications() != 1 || !s.hasWakeableWork() {
		t.Fatal("job finalization must hand off to one queued notification")
	}
}

func TestCommunicateQuietYieldRefusalKeepsTheSessionAlive(t *testing.T) {
	t.Parallel()
	s, adapter := newExecutionSession(t)
	adapter.Script(
		respond(quietYieldResponse("comm-1", `{"content":"waiting on nothing","next":"log_quietly_and_end_turn"}`)),
		respond(agenttest.ToolCallResponse(communicateCallArgs("comm-2", map[string]any{"content": "done", "next": "send_and_end_turn"}))),
	)
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	communicates := entriesOfKind(transcriptTurnsOf(t, s), schema.TurnCommunicate)
	if len(communicates) != 1 || communicates[0].Communicate.CallID != "comm-2" {
		t.Fatalf("communicates = %+v; want exactly the done call from the correction round", communicates)
	}
}

// A root that waits must be woken by the work it waits on and order what it
// runs next. A root that yields with communicate({}) while a delegate still
// runs sleeps idle with the delegate blocked, and the delegate's report wakes
// it into a turn that presents the report to the model. A person's message goes
// ahead of everything the session would do next on its own once the turn that
// runs has ended, steering left behind rides in that start's turn, cancelling a
// queued message ahead of a start wakes the start, and a session with no serve
// loop keeps a dead daemon's start accepted without holding anything else up.

const waitingStartObjective = "objective-of-the-active-goal"

// recordTurns scripts a model that ends every turn at once. It records what
// opened each one -- the message, "notice" or "goal" -- and then calls during,
// if set, with that name while the turn runs.
func recordTurns(sess **Session, opened *[]string, during func(turn string)) []func(llm.Request) llm.Response {
	return slices.Repeat([]func(llm.Request) llm.Response{func(req llm.Request) llm.Response {
		turn := lastTextMessage(req)
		switch {
		case lastMessageIsNotification(req):
			turn = "notice"
		case strings.Contains(turn, waitingStartObjective):
			turn = "goal"
			_ = (*sess).ClearGoal() // One continuation is enough.
		}
		*opened = append(*opened, turn)
		if during != nil {
			during(turn)
		}
		return agenttest.FinalResponse("done")
	}}, 8)
}

// A root that yields with communicate({}) while a delegate still runs sleeps idle with
// the delegate blocked, and the delegate's report wakes it into a turn that
// presents the report to the model. This is the contract the prompt's wait
// line promises: ending the turn on a running delegate loses nothing, because
// the report comes back.
//
// The child is held on reportGate until the root is provably idle, so the
// wake the test observes can only come from a report that arrived AFTER the
// wait; a child that answered during the first turn would prove nothing.
func TestWaitingRootIsWokenByItsDelegateReport(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("WAITED-CHILD")
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponse("del_wait", "WAITED-CHILD: report the answer.")
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("wait-for-child", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "CHILD-ANSWER") {
				return communicateWithDefaultOutput("woke without the child's report")
			}
			return communicateWithDefaultOutput("got the answer")
		},
	)
	reportGate := make(chan struct{})
	releaseReport := sync.OnceFunc(func() { close(reportGate) })
	t.Cleanup(releaseReport)
	adapter.script("WAITED-CHILD", func(llm.Request) llm.Response {
		<-reportGate
		return communicateWithDefaultOutput("CHILD-ANSWER")
	})
	root := newMessagingRoot(t, adapter, func(cfg *SessionConfig) { cfg.NonInteractive = false })
	wakes := make(chan struct{}, 8)
	root.SetNotifyFunc(func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), stallHandshakeTimeout)
	defer cancel()
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requireQuietToolResult(t, root, "wait-for-child")

	// The root accepted the waiting turn end and rested: it is idle, it asks
	// nobody for attention, and the child has not answered yet.
	if got := root.State(); got != SessionIdle {
		t.Fatalf("root state after a waiting turn end = %q, want %q: a wait asks nobody for attention", got, SessionIdle)
	}
	if len(rootPendingAttention(root)) != 0 {
		t.Fatal("the child's report reached the root before the wait settled: the wake would not prove causality")
	}
	// Delegate creation launches the child in its own goroutine, so the root
	// finishing its turn says nothing about the child having reached the
	// provider yet. Wait for that request, then assert it is still the only
	// one: the child is parked on reportGate, not answering.
	if got := len(adapter.waitForRequests(t, "WAITED-CHILD", 1)); got != 1 {
		t.Fatalf("child requests = %d, want the single blocked request only", got)
	}

	// Release the child. Its report raises the wake a served root listens on.
	releaseReport()
	select {
	case <-wakes:
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("the child's report did not wake the waiting root: a wait would have stranded the result")
	}
	testwait.Until(t, "the child's report attention to arm", func() bool {
		return len(rootAttentionFold(t, root).PendingIDs()) > 0
	})

	// The wake starts the root's turn, which presents the report to the model.
	if _, err := root.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("root notification turn: %v", err)
	}
	requests := adapter.requestsFor("root")
	if len(requests) == 0 {
		t.Fatal("the root made no model request")
	}
	if !requestContainsText(requests[len(requests)-1], "CHILD-ANSWER") {
		t.Fatal("the root's notification turn did not present the child's report")
	}

	// The reported answer, not the wait line, is the root's latest turn end.
	reply, reported := root.communicatedReply()
	if !reported {
		t.Fatal("the root accepted no turn-ending communicate")
	}
	var envelope struct{ Message string }
	if err := json.Unmarshal([]byte(reply), &envelope); err != nil {
		t.Fatalf("root's reply is not the canonical output envelope (%v): %q", err, reply)
	}
	if got := strings.TrimSpace(envelope.Message); got != "got the answer" {
		t.Fatalf("root's last report = %q, want the answer its wake produced", got)
	}
}

// A person's message goes ahead of everything the session would do next on its
// own once the turn that runs has ended.
func TestAWaitingStartRunsBeforeTheSessionsOwnWork(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		goal   bool
		during func(t *testing.T, sess *Session, turn string)
		want   []string
	}{
		"a job notice": {
			during: func(t *testing.T, sess *Session, turn string) {
				if turn == "running" {
					enqueueCompletedJobNotification(t, sess, "finished-job")
					startMutation(t, sess, "start")
				}
			},
			want: []string{"running", "start", "notice"},
		},
		"a goal continuation put off for a job notice": {
			goal: true,
			during: func(t *testing.T, sess *Session, turn string) {
				switch turn {
				case "running":
					enqueueCompletedJobNotification(t, sess, "finished-job")
				case "notice":
					startMutation(t, sess, "start")
				}
			},
			want: []string{"running", "notice", "start", "goal"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var sess *Session
			var opened []string
			sess = newSession(t, withConfig(SessionConfig{}), withSteps(recordTurns(&sess, &opened, func(turn string) { tc.during(t, sess, turn) })...))
			sess.SetClientMutationStartWakeFunc(func() {})
			if tc.goal {
				sess.getOrCreateGoalStore().Set(waitingStartObjective, time.Now())
			}
			startMutation(t, sess, "running")

			runServeProbes(t, sess)
			if !slices.Equal(opened, tc.want) {
				t.Fatalf("turns ran as %q, want %q", opened, tc.want)
			}
		})
	}
}

// Steering a turn left behind rides in the turn of a start accepted before it.
func TestSteeringLeftBehindAWaitingStartRidesInItsTurn(t *testing.T) {
	t.Parallel()
	var sess *Session
	sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
		startMutation(t, sess, "start")
		steerMutation(t, sess, "steer")
		return agenttest.FinalResponse("done")
	})
	startMutation(t, sess, "running")

	runServeProbes(t, sess)
	turnOf := map[string]string{}
	for _, entry := range transcriptTurnsOf(t, sess) {
		if entry.Kind == schema.TurnUserInput || entry.Kind == schema.TurnSteering && entry.ClientMutationID != "" {
			turnOf[entry.Message.Text()] = entry.TurnID
		}
	}
	if turnOf["steer"] == "" || turnOf["steer"] != turnOf["start"] {
		t.Fatalf("messages ran in the turns %q, want the steer in the start's", turnOf)
	}
}

// The serve loop asks for a start and then for queued input. A message that is
// cancelled between the two leaves both empty-handed, so the cancel sends the
// loop round again.
func TestCancellingTheMessageAheadOfAStartWakesTheStart(t *testing.T) {
	t.Parallel()
	sess := newOrderTestSession(t, t.TempDir(), nil)
	queueOneMutation(t, sess, "cm-ahead", "ahead")
	startMutation(t, sess, "start")
	wakes := 0
	sess.SetClientMutationStartWakeFunc(func() { wakes++ })
	if wakes != 0 {
		t.Fatalf("a start behind a queued message woke the loop %d times", wakes)
	}
	if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "cancel"}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if wakes != 1 {
		t.Fatalf("the cancel woke the start %d times, want once", wakes)
	}
}

// A session no serve loop drives runs no start. One that a dead daemon left
// waits for the next daemon and keeps nothing else from running.
func TestAStartHoldsNothingUpWithoutAServeLoop(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		goal   bool
		queued bool
		during func(t *testing.T, sess *Session, turn string)
		want   []string
	}{
		"a goal":           {goal: true, want: []string{"go", "goal"}},
		"a queued message": {queued: true, want: []string{"go", "behind"}},
		"a steer the turn did not take": {
			queued: true,
			during: func(t *testing.T, sess *Session, turn string) {
				if turn == "behind" {
					steerMutation(t, sess, "steer")
				}
			},
			want: []string{"go", "behind", "steer"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			crashed := newOrderTestSession(t, dir, nil)
			startMutation(t, crashed, "left")
			if tc.queued {
				queueOneMutation(t, crashed, "cm-behind", "behind")
			}
			crashed.Close()

			meta, err := schema.LoadSessionMeta(dir, crashed.ID())
			if err != nil {
				t.Fatalf("load the session: %v", err)
			}
			var restored *Session
			var opened []string
			client := llm.NewClient()
			client.Register(newFakeAdapter("openai", recordTurns(&restored, &opened, func(turn string) {
				if tc.during != nil {
					tc.during(t, restored, turn)
				}
			})...))
			restored, err = RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta,
				RestoreSessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
			if err != nil {
				t.Fatalf("restore the session: %v", err)
			}
			t.Cleanup(restored.Close)
			if tc.goal {
				restored.getOrCreateGoalStore().Set(waitingStartObjective, time.Now())
			}

			if _, err := restored.ProcessInput(tripwireCtx(t), "go", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if !slices.Equal(opened, tc.want) {
				t.Fatalf("turns ran as %q, want %q", opened, tc.want)
			}
			if left := restored.clientMutations.Snapshot().PendingExecutions["cm-left"]; left.ExecutionState != "accepted" {
				t.Fatalf("the start is %q, want it still accepted", left.ExecutionState)
			}
		})
	}
}
