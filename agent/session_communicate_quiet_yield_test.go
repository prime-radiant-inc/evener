package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

func quietYieldResponse(id, args string) llm.Response {
	return agenttest.ToolCallResponse(rawCommunicateCall(id, args))
}

func releaseHeldJobs(t *testing.T, env *heldJobEnvironment, s *Session) {
	t.Helper()
	env.releaseJob()
	waitForAllJobsSettled(t, s.jobManager)
}

func rawCommunicateCall(id, args string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: "communicate", Arguments: json.RawMessage(args), Type: "function"}
}

func communicateToolResult(t *testing.T, s *Session, id string) *llm.ToolResultData {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if result, ok := findToolResultInHistory(s.history, id); ok {
		return result
	}
	t.Fatalf("no tool result for %q", id)
	return nil
}

func requireQuietToolResult(t *testing.T, s *Session, id string) {
	t.Helper()
	res := communicateToolResult(t, s, id)
	var state struct {
		Accepted  bool   `json:"communicate_accepted"`
		EndTurn   bool   `json:"communicate_end_turn"`
		Quiet     bool   `json:"communicate_quiet"`
		QuietNote string `json:"communicate_quiet_note"`
	}
	if err := json.Unmarshal(res.ToolState, &state); err != nil || res.IsError || !state.Accepted || !state.EndTurn || !state.Quiet || state.QuietNote == "" {
		t.Fatalf("quiet tool result: IsError=%v, state=%+v, decode=%v", res.IsError, state, err)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(fmt.Sprint(res.Content)), &out); err != nil || out["next"] != tool.CommunicateNextLogQuietlyAndEndTurn || out["quiet"] != true {
		t.Fatalf("quiet tool output = %v, decode=%v, want next=%q quiet=true", res.Content, err, tool.CommunicateNextLogQuietlyAndEndTurn)
	}
}

func TestCommunicateQuietYieldRoot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		args      string
		kind      EntryKind
		job       bool
		watch     bool
		oneShot   bool
		wantQuiet bool
		wantError bool
	}{
		{name: "final reply defaults to ending", args: `{"content":"done"}`, kind: EntryUserInput},
		{name: "empty object rejected", args: `{}`, kind: EntryUserInput, job: true, wantError: true},
		{name: "quiet empty message rejected", args: `{"content":"   ","next":"log_quietly_and_end_turn"}`, kind: EntryUserInput, job: true, wantError: true},
		{name: "quiet with output rejected", args: `{"content":"waiting on job","next":"log_quietly_and_end_turn","output":{"data":{"answer":1}}}`, kind: EntryUserInput, job: true, wantError: true},
		{name: "unknown next rejected", args: `{"content":"done","next":"unknown_mode"}`, kind: EntryUserInput, wantError: true},
		{name: "no wake source", args: `{"content":"waiting on nothing","next":"log_quietly_and_end_turn"}`, kind: EntryUserInput, wantError: true},
		{name: "self timer", args: `{"content":"waiting on timer","next":"log_quietly_and_end_turn"}`, kind: EntryUserInput, watch: true, wantQuiet: true},
		{name: "one-shot self timer refused", args: `{"content":"waiting on timer","next":"log_quietly_and_end_turn"}`, kind: EntryUserInput, watch: true, oneShot: true, wantError: true},
		{name: "managed shell", args: `{"content":"waiting on go test","next":"log_quietly_and_end_turn"}`, kind: EntryUserInput, job: true, wantQuiet: true},
		{name: "one-shot managed shell accepted", args: `{"content":"waiting on go test","next":"log_quietly_and_end_turn"}`, kind: EntryUserInput, job: true, oneShot: true, wantQuiet: true},
		{name: "last notification", args: `{"content":"no action needed","next":"log_quietly_and_end_turn"}`, kind: EntryNotification, wantQuiet: true},
		{name: "message required for updates", args: `{"content":"   ","next":"send_and_continue"}`, kind: EntryUserInput, wantError: true},
		{name: "message required for structured reply", args: `{"output":{"data":{"answer":1}}}`, kind: EntryUserInput, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			env := newHeldJobEnvironment(dir)
			steps := []func(llm.Request) llm.Response{}
			if tc.job {
				steps = append(steps, func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				})
			}
			steps = append(steps, func(llm.Request) llm.Response { return quietYieldResponse("probe", tc.args) }, func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") })
			adapter := newFakeAdapter("openai", steps...)
			s := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()), withConfig(SessionConfig{TurnEndsProcess: tc.oneShot}))
			t.Cleanup(func() { releaseHeldJobs(t, env, s) })
			var stops atomic.Int32
			installCommunicateStopHook(s, func() string { stops.Add(1); return `{}` })
			if tc.watch {
				if _, err := s.jobManager.configureWatch(watch.Request{Target: watch.Caller, Source: "self", AfterSeconds: 3600}); err != nil {
					t.Fatal(err)
				}
			}
			evs, mu, done := collectEvents(s)
			input := "start"
			if tc.kind == EntryNotification {
				input = ""
				enqueueCompletedJobNotification(t, s, "last-job")
			}
			ctx := tripwireCtx(t)
			if _, err := s.ProcessInputKind(ctx, input, nil, tc.kind); err != nil {
				t.Fatal(err)
			}
			res := communicateToolResult(t, s, "probe")
			if res.IsError != tc.wantError {
				t.Errorf("probe IsError=%v, want %v", res.IsError, tc.wantError)
			}
			if tc.wantQuiet {
				requireQuietToolResult(t, s, "probe")
				if s.communicated() || !s.quietlyYielded() {
					t.Fatal("quiet turn captured a report or failed to mark the quiet boundary")
				}
			}
			if tc.wantError {
				if s.quietlyYielded() {
					t.Fatal("refused quiet yield marked the turn quiet")
				}
			}
			if got := s.State(); got != SessionIdle {
				t.Errorf("state=%s, want idle", got)
			}
			wantRequests, wantReports := 1, 1
			if tc.job {
				wantRequests++
			}
			if tc.wantError {
				wantRequests++
			}
			if tc.wantQuiet {
				wantReports = 0
			}
			if got := int(stops.Load()); got != wantReports {
				t.Errorf("Stop hook calls=%d, want %d", got, wantReports)
			}
			if got := len(adapter.Requests()); got != wantRequests {
				t.Errorf("provider requests=%d, want %d", got, wantRequests)
			}
			releaseHeldJobs(t, env, s)
			s.Close()
			turns := len(entriesOfKind(transcriptTurnsOf(t, s), schema.TurnCommunicate))
			<-done
			mu.Lock()
			defer mu.Unlock()
			count := 0
			for _, ev := range *evs {
				if ev.Kind == events.EventCommunicate {
					count++
				}
			}
			if count != wantReports || turns != wantReports {
				t.Errorf("EventCommunicate=%d, TurnCommunicate=%d, want %d of each", count, turns, wantReports)
			}
		})
	}
}

func TestCommunicateQuietYieldOneShotAcceptsConfiguredResultToolFinalReport(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "quiet", Name: "submit_report", Arguments: json.RawMessage(`{"content":"waiting on nothing","next":"log_quietly_and_end_turn"}`)})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "final", Name: "submit_report", Arguments: json.RawMessage(`{"content":"done","next":"send_and_end_turn"}`)})
		},
	)
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()), withConfig(SessionConfig{TurnEndsProcess: true, ResultToolName: "submit_report"}))
	reply, err := s.ProcessInput(tripwireCtx(t), "start", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	refused := communicateToolResult(t, s, "quiet")
	if !refused.IsError {
		t.Fatalf("quiet yield accepted: %+v", refused)
	}
	if s.quietlyYielded() {
		t.Fatal("refused quiet yield marked the turn quiet")
	}
	final := communicateToolResult(t, s, "final")
	if final.IsError || !s.communicated() {
		t.Fatalf("prescribed final report not accepted: result=%+v communicated=%v", final, s.communicated())
	}
	if reply != "done" {
		t.Fatalf("reply = %q, want done", reply)
	}
}

func TestCommunicateQuietYieldOneShotBoundOutputSchemaFinalReport(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		resultTool string
		delegate   bool
	}{
		{name: "root", resultTool: "communicate"},
		{name: "one-shot delegate", resultTool: "submit_report", delegate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			profile := WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), map[string]any{"type": "string"})
			call := func(id, args string) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: tc.resultTool, Arguments: json.RawMessage(args)})
			}
			adapter := newFakeAdapter("openai",
				func(llm.Request) llm.Response {
					return call("quiet", `{"content":"waiting on nothing","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return call("missing-output", `{"content":"done","next":"send_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return call("final", `{"content":"done","output":"done","next":"send_and_end_turn"}`)
				},
			)
			cfg := SessionConfig{TurnEndsProcess: true}
			if tc.delegate {
				cfg = minimalTestSessionConfig(t)
				cfg.spawn.parentSessionID = "parent-session"
				cfg.TurnEndsProcess = true
				cfg.ResultToolName = tc.resultTool
			}
			s := newSession(t, withAdapter(adapter), withProfile(profile), withStateDir(t.TempDir()), withConfig(cfg))
			sleep := callTool(s, "shell", map[string]any{"command": "sleep 30"})
			if !isWaitRefused(sleep) {
				t.Fatalf("sleep-only shell was not refused: %+v", sleep)
			}
			reply, err := s.ProcessInput(tripwireCtx(t), "start", nil)
			if err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			refused := communicateToolResult(t, s, "quiet")
			if !refused.IsError || s.quietlyYielded() {
				t.Fatalf("quiet yield refusal = %+v, quietlyYielded=%v", refused, s.quietlyYielded())
			}
			missing := communicateToolResult(t, s, "missing-output")
			if !missing.IsError {
				t.Fatalf("bound-schema final report without output = %+v, want error", missing)
			}
			final := communicateToolResult(t, s, "final")
			if final.IsError || !s.communicated() {
				t.Fatalf("bound-schema final report with output = %+v, communicated=%v", final, s.communicated())
			}
			if reply != "done" {
				t.Fatalf("reply = %q, want done", reply)
			}
			if got, err := json.Marshal(s.communicateStructured()); err != nil || string(got) != `"done"` {
				t.Fatalf("captured structured output = %s, err=%v, want \"done\"", got, err)
			}
		})
	}
}

func TestCommunicateQuietYieldKeepsPendingQuestionAndGatesNotifications(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask", agenttest.AskUserArgsValid()), rawCommunicateCall("quiet", `{"content":"waiting for user answer","next":"log_quietly_and_end_turn"}`))
	}, func(llm.Request) llm.Response {
		return agenttest.FinalResponse("unexpected extra request")
	})
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	var stops atomic.Int32
	installCommunicateStopHook(s, func() string {
		stops.Add(1)
		return `{}`
	})
	ctx := tripwireCtx(t)
	if _, err := s.ProcessInput(ctx, "ask me", nil); err != nil {
		t.Fatal(err)
	}
	if s.State() != SessionAwaiting || !s.HasPendingAsk() {
		t.Fatal("fixture has no pending question")
	}
	// A pending ask gates this wake before sampling; it must not call Stop or
	// displace the existing awaiting state.
	enqueueCompletedJobNotification(t, s, "ask-job")
	if _, err := s.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	requireQuietToolResult(t, s, "quiet")
	if s.State() != SessionAwaiting || !s.HasPendingAsk() || stops.Load() != 0 || len(adapter.Requests()) != 1 {
		t.Fatalf("state=%s, has ask=%v, Stop calls=%d, provider requests=%d; want awaiting, pending ask, no Stop calls, one request", s.State(), s.HasPendingAsk(), stops.Load(), len(adapter.Requests()))
	}
}

func installCommunicateStopHook(s *Session, response func() string) {
	hookClient := llm.NewClient()
	hookClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(response())}
	}})
	runner := hooks.NewRunner(hookClient, "gpt-5.2")
	runner.Add(plugin.HookStop, plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "Check the reply"})
	s.hookRunner = runner
}

func TestCommunicateQuietYieldPreservesInFlightClientSteering(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := newHeldJobEnvironment(dir)
	var s *Session
	steered := false
	steerDelivered := make(chan struct{})
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
	}, func(llm.Request) llm.Response {
		if !steered {
			steered = true
			if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
				ClientMutationID: "steer-during-quiet",
				Input:            []appwire.InputItem{{Type: "text", Text: "STEER_DURING_QUIET_SENTINEL"}},
			}); err != nil {
				t.Errorf("AcceptClientMutationSteer: %v", err)
			}
		}
		return quietYieldResponse("quiet-yield", `{"content":"waiting on shell","next":"log_quietly_and_end_turn"}`)
	}, func(req llm.Request) llm.Response {
		if requestContainsText(req, "STEER_DURING_QUIET_SENTINEL") {
			close(steerDelivered)
		}
		return agenttest.FinalResponse("STEER_ACTED_ON")
	})
	s = newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
	t.Cleanup(func() { releaseHeldJobs(t, env, s) })
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatal(err)
	}

	ctx := tripwireCtx(t)
	if _, err := s.ProcessInput(ctx, "launch work", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-steerDelivered:
	case <-ctx.Done():
		t.Fatal("in-flight client steer during quiet yield did not trigger a carrier model turn while background job remained held")
	}
}

func TestCommunicateQuietYieldAfterBlockedStopHookDoesNotAcceptBlockedReply(t *testing.T) {
	t.Parallel()
	t.Run("quiet_yield_with_live_work_leaves_blocked_reply_unaccepted", func(t *testing.T) {
		t.Parallel()
		env := newHeldJobEnvironment(t.TempDir())
		adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "bg-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
		}, func(llm.Request) llm.Response {
			return quietYieldResponse("early-reply", `{"content":"done too soon"}`)
		}, func(llm.Request) llm.Response {
			return quietYieldResponse("quiet-wait", `{"content":"waiting on running job","next":"log_quietly_and_end_turn"}`)
		})
		s := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()), withConfig(SessionConfig{TurnEndsProcess: true}))
		t.Cleanup(func() { releaseHeldJobs(t, env, s) })

		var stopCalls atomic.Int32
		installCommunicateStopHook(s, func() string {
			if stopCalls.Add(1) == 1 {
				return `{"decision":"block","reason":"wait for running job"}`
			}
			return `{}`
		})

		ctx := tripwireCtx(t)
		reply, err := s.ProcessInput(ctx, "run and report", nil)
		if err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		requireQuietToolResult(t, s, "quiet-wait")
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("Stop hook calls = %d, want 1 (quiet yield must not rerun Stop on the blocked reply)", got)
		}
		if reply != "" || !s.quietlyYielded() || s.communicated() || s.hasAcceptedTerminalCommunicate() {
			t.Fatalf("reply=%q quiet=%v communicated=%v terminal=%v, want quiet yield without accepting the blocked reply",
				reply, s.quietlyYielded(), s.communicated(), s.hasAcceptedTerminalCommunicate())
		}
		releaseHeldJobs(t, env, s)
		s.Close()
		for _, turn := range transcriptTurnsOf(t, s) {
			if turn.Completion != nil && turn.Completion.AcceptedCommunicateCallID != "" {
				t.Fatalf("TurnCompletion published AcceptedCommunicateCallID=%q for a Stop-blocked reply", turn.Completion.AcceptedCommunicateCallID)
			}
		}
	})

	t.Run("visible_continuation_preserves_first_winner_and_dead_wait_still_refused", func(t *testing.T) {
		t.Parallel()
		adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
			return quietYieldResponse("first-winner", `{"content":"first reply"}`)
		}, func(llm.Request) llm.Response {
			return quietYieldResponse("dead-quiet", `{"content":"waiting","next":"log_quietly_and_end_turn"}`)
		}, func(llm.Request) llm.Response {
			return quietYieldResponse("second-loser", `{"content":"second reply"}`)
		})
		s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))

		var stopCalls atomic.Int32
		installCommunicateStopHook(s, func() string {
			if stopCalls.Add(1) <= 2 {
				return `{"decision":"block","reason":"finish checking first"}`
			}
			return `{}`
		})

		ctx := tripwireCtx(t)
		reply, err := s.ProcessInput(ctx, "answer", nil)
		if err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		if !communicateToolResult(t, s, "dead-quiet").IsError {
			t.Fatal("communicate({}) without wakeable work succeeded after a Stop-blocked reply")
		}
		if reply != "first reply" {
			t.Fatalf("settled reply = %q, want first-winner %q", reply, "first reply")
		}
		s.Close()
		acceptedID := ""
		for _, turn := range transcriptTurnsOf(t, s) {
			if turn.Completion != nil && turn.Completion.AcceptedCommunicateCallID != "" {
				acceptedID = turn.Completion.AcceptedCommunicateCallID
			}
		}
		if acceptedID != "first-winner" {
			t.Fatalf("AcceptedCommunicateCallID = %q, want %q", acceptedID, "first-winner")
		}
	})
}

func TestCommunicateQuietNoteNormalizationPreservesFullMessage(t *testing.T) {
	t.Parallel()
	longBody := strings.Repeat("x", 260) + " final word"
	for _, tc := range []struct {
		name    string
		message string
		want    string
	}{
		{
			name:    "collapses_whitespace_and_newlines",
			message: "  waiting\non\t\tbuild\n  step 2  ",
			want:    "waiting on build step 2",
		},
		{
			name:    "preserves_long_message_without_truncation",
			message: "Waiting on:\n\t  " + longBody,
			want:    "Waiting on: " + longBody,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withStateDir(t.TempDir()))
			enqueueCompletedJobNotification(t, s, "note-job")
			ctx := context.WithValue(t.Context(), communicateEntryKindKey{}, EntryNotification)
			args, _ := json.Marshal(map[string]any{"content": tc.message, "next": tool.CommunicateNextLogQuietlyAndEndTurn})
			res := s.execTool(ctx, rawCommunicateCall("quiet-note", string(args)), "")
			if res.IsError {
				t.Fatalf("execTool quiet note failed: %s", res.FullOutput)
			}
			got := schema.QuietCommunicateNote(res.ToolState)
			if got != tc.want {
				t.Fatalf("QuietCommunicateNote = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCommunicateQuietYieldHubClientMutations(t *testing.T) {
	t.Parallel()

	t.Run("turn_start_without_other_work_rejects_quiet_yield", func(t *testing.T) {
		t.Parallel()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet-start", `{"content":"waiting","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response { return quietYieldResponse("reply-start", `{"content":"addressed"}`) },
		)
		s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
		if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: "cm-quiet-start",
			Input:            []appwire.InputItem{{Type: "text", Text: "yeah. looks reasonable"}},
		}); err != nil {
			t.Fatalf("AcceptClientMutationStart: %v", err)
		}
		reply, ran, err := s.ProcessClientMutationStart(tripwireCtx(t), nil)
		if err != nil || !ran {
			t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
		}
		if res := communicateToolResult(t, s, "quiet-start"); !res.IsError {
			t.Fatalf("communicate({}) on turn/start without other work succeeded: state=%s", res.ToolState)
		}
		if s.quietlyYielded() || !s.communicated() || reply != "addressed" {
			t.Fatalf("quiet=%v communicated=%v reply=%q; want refused quiet yield and reply=addressed",
				s.quietlyYielded(), s.communicated(), reply)
		}
		if got := len(adapter.Requests()); got != 2 {
			t.Fatalf("provider requests=%d, want 2 (rejected quiet yield + reply)", got)
		}
	})

	t.Run("turn_queue_without_other_work_rejects_quiet_yield", func(t *testing.T) {
		t.Parallel()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet-queue", `{"content":"waiting","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response { return quietYieldResponse("reply-queue", `{"content":"addressed"}`) },
		)
		s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
		if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "cm-quiet-queue",
			Input:            []appwire.InputItem{{Type: "text", Text: "queued message"}},
		}); err != nil {
			t.Fatalf("AcceptClientMutationQueue: %v", err)
		}
		reply, ran, err := s.ProcessPendingUserInput(tripwireCtx(t), nil)
		if err != nil || !ran {
			t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
		}
		if res := communicateToolResult(t, s, "quiet-queue"); !res.IsError {
			t.Fatalf("communicate({}) on turn/queue without other work succeeded: state=%s", res.ToolState)
		}
		if s.quietlyYielded() || !s.communicated() || reply != "addressed" {
			t.Fatalf("quiet=%v communicated=%v reply=%q; want refused quiet yield and reply=addressed",
				s.quietlyYielded(), s.communicated(), reply)
		}
		if got := len(adapter.Requests()); got != 2 {
			t.Fatalf("provider requests=%d, want 2 (rejected quiet yield + reply)", got)
		}
	})

	t.Run("turn_start_with_pending_queued_input_allows_quiet_yield", func(t *testing.T) {
		t.Parallel()
		var s *Session
		queued := false
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				if !queued {
					queued = true
					if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
						ClientMutationID: "cm-queued-followup",
						Input:            []appwire.InputItem{{Type: "text", Text: "QUEUED_FOLLOWUP_SENTINEL"}},
					}); err != nil {
						t.Errorf("AcceptClientMutationQueue: %v", err)
					}
				}
				return quietYieldResponse("quiet-start-with-queue", `{"content":"handling queued follow-up","next":"log_quietly_and_end_turn"}`)
			},
			func(req llm.Request) llm.Response {
				if !requestContainsText(req, "QUEUED_FOLLOWUP_SENTINEL") {
					t.Errorf("second turn did not receive queued followup")
				}
				return quietYieldResponse("reply-queued-followup", `{"content":"handled queued"}`)
			},
		)
		s = newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
		if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: "cm-start-with-queue",
			Input:            []appwire.InputItem{{Type: "text", Text: "first turn"}},
		}); err != nil {
			t.Fatalf("AcceptClientMutationStart: %v", err)
		}
		reply, ran, err := s.ProcessClientMutationStart(tripwireCtx(t), nil)
		if err != nil || !ran {
			t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
		}
		requireQuietToolResult(t, s, "quiet-start-with-queue")
		if reply != "handled queued" || len(adapter.Requests()) != 2 {
			t.Fatalf("reply=%q requests=%d, want handled queued in 2 requests", reply, len(adapter.Requests()))
		}
	})

	t.Run("turn_queue_with_pending_queued_input_allows_quiet_yield", func(t *testing.T) {
		t.Parallel()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet-queue-with-second", `{"content":"handling second queued","next":"log_quietly_and_end_turn"}`)
			},
			func(req llm.Request) llm.Response {
				if !requestContainsText(req, "SECOND_QUEUED_SENTINEL") {
					t.Errorf("second queued turn did not receive expected text")
				}
				return quietYieldResponse("reply-second-queued", `{"content":"handled second queued"}`)
			},
		)
		s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
		if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "cm-queue-first",
			Input:            []appwire.InputItem{{Type: "text", Text: "first queued"}},
		}); err != nil {
			t.Fatalf("AcceptClientMutationQueue first: %v", err)
		}
		if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "cm-queue-second",
			Input:            []appwire.InputItem{{Type: "text", Text: "SECOND_QUEUED_SENTINEL"}},
		}); err != nil {
			t.Fatalf("AcceptClientMutationQueue second: %v", err)
		}
		reply, ran, err := s.ProcessPendingUserInput(tripwireCtx(t), nil)
		if err != nil || !ran {
			t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
		}
		requireQuietToolResult(t, s, "quiet-queue-with-second")
		if reply != "handled second queued" || len(adapter.Requests()) != 2 {
			t.Fatalf("reply=%q requests=%d, want handled second queued in 2 requests", reply, len(adapter.Requests()))
		}
	})

	t.Run("turn_start_with_live_background_job_allows_quiet_yield", func(t *testing.T) {
		t.Parallel()
		env := newHeldJobEnvironment(t.TempDir())
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "bg-shell", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet-start-with-job", `{"content":"waiting on go test","next":"log_quietly_and_end_turn"}`)
			},
		)
		s := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
		t.Cleanup(func() { releaseHeldJobs(t, env, s) })
		if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: "cm-start-with-job",
			Input:            []appwire.InputItem{{Type: "text", Text: "run in background"}},
		}); err != nil {
			t.Fatalf("AcceptClientMutationStart: %v", err)
		}
		if _, ran, err := s.ProcessClientMutationStart(tripwireCtx(t), nil); err != nil || !ran {
			t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
		}
		requireQuietToolResult(t, s, "quiet-start-with-job")
		if !s.quietlyYielded() || len(adapter.Requests()) != 2 {
			t.Fatalf("quiet=%v requests=%d, want true and 2", s.quietlyYielded(), len(adapter.Requests()))
		}
	})

	t.Run("recovered_incorporated_turn_start_self_excluded_unless_second_start_pending", func(t *testing.T) {
		t.Parallel()
		for _, withFollowUp := range []bool{false, true} {
			name := "without_followup"
			if withFollowUp {
				name = "with_second_turn_start_pending"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				crashed := newSession(t, withDir(dir), withStateDir(dir))
				id := crashed.ID()
				if _, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
					ClientMutationID: "cm-dead-turn",
					Input:            []appwire.InputItem{{Type: "text", Text: "recovered prompt"}},
				}); err != nil {
					t.Fatalf("AcceptClientMutationStart: %v", err)
				}
				if _, err := crashed.SimulateCrashMidExecutionForTest(); err != nil {
					t.Fatalf("SimulateCrashMidExecutionForTest: %v", err)
				}
				crashed.Close()

				var restored *Session
				followUpAccepted := false
				steps := []func(llm.Request) llm.Response{
					func(llm.Request) llm.Response {
						if withFollowUp && !followUpAccepted {
							followUpAccepted = true
							if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
								ClientMutationID: "cm-second-start",
								Input:            []appwire.InputItem{{Type: "text", Text: "second turn start"}},
							}); err != nil {
								t.Errorf("AcceptClientMutationStart follow-up: %v", err)
							}
						}
						return quietYieldResponse("quiet-recovered", `{"content":"waiting on follow-up","next":"log_quietly_and_end_turn"}`)
					},
					func(llm.Request) llm.Response {
						return quietYieldResponse("reply-recovered", `{"content":"recovered reply"}`)
					},
				}
				adapter := newFakeAdapter("openai", steps...)
				c := registryClient(t, nil, adapter)
				meta, err := schema.LoadSessionMeta(dir, id)
				if err != nil {
					t.Fatalf("LoadSessionMeta: %v", err)
				}
				restored, err = RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
					StateDir: dir,
					testOnly: sharingHostProbe(testConfig{}),
				})
				if err != nil {
					t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
				}
				t.Cleanup(restored.Close)

				if !restored.hasRunnableClientMutationStart() || restored.WireState() != string(SessionProcessing) {
					t.Fatalf("before reclaim: runnable=%v wireState=%q, want true and %q",
						restored.hasRunnableClientMutationStart(), restored.WireState(), SessionProcessing)
				}
				reply, ran, err := restored.ProcessClientMutationStart(tripwireCtx(t), nil)
				if err != nil || !ran {
					t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
				}
				if withFollowUp {
					requireQuietToolResult(t, restored, "quiet-recovered")
					if !restored.quietlyYielded() || len(adapter.Requests()) != 1 {
						t.Fatalf("with second start: quiet=%v requests=%d, want true and 1",
							restored.quietlyYielded(), len(adapter.Requests()))
					}
					reply2, ran2, err2 := restored.ProcessClientMutationStart(tripwireCtx(t), nil)
					if err2 != nil || !ran2 || reply2 != "recovered reply" {
						t.Fatalf("second start run: ran=%v reply=%q err=%v", ran2, reply2, err2)
					}
				} else {
					if res := communicateToolResult(t, restored, "quiet-recovered"); !res.IsError {
						t.Fatalf("communicate({}) on recovered turn without follow-up succeeded: state=%s", res.ToolState)
					}
					if restored.quietlyYielded() || !restored.communicated() || reply != "recovered reply" || len(adapter.Requests()) != 2 {
						t.Fatalf("without follow-up: quiet=%v communicated=%v reply=%q requests=%d",
							restored.quietlyYielded(), restored.communicated(), reply, len(adapter.Requests()))
					}
				}
			})
		}
	})
}

func newAttentionDelegateTestSession(t *testing.T, dir string, adapter llm.ProviderAdapter) (*Session, *delegateTreeController, delegateLease) {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	const delegateID = "dlg_attention_target"
	seedDelegateControllerIdle(t, c, delegateID, "")
	cfg := SessionConfig{MaxSubagentDepth: 2}
	cfg.AgentsDocPath = filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
	cfg.spawn.depth = 1
	cfg.spawn.parentSessionID = "parent-session"
	s := newSession(t, withDir(dir), withAdapter(adapter), withStateDir(t.TempDir()), withConfig(cfg))
	ownController := s.delegateController
	ownDelegateID := s.owningDelegateID
	s.mu.Lock()
	s.delegateController = c
	s.owningDelegateID = delegateID
	s.mu.Unlock()
	t.Cleanup(func() {
		s.mu.Lock()
		s.delegateController = ownController
		s.owningDelegateID = ownDelegateID
		s.mu.Unlock()
	})
	return s, c, startDelegateAttentionEvidenceGenerationFor(t, c, delegateID, s)
}

func TestQuietYieldAttentionNoActionNotLatchedWhenRoundStoppedByHook(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		event   plugin.HookEvent
		matcher string
	}{
		{name: "PostToolBatch", event: plugin.HookPostToolBatch, matcher: "*"},
		{name: "PostToolUse_on_sibling", event: plugin.HookPostToolUse, matcher: "Read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			probePath := filepath.Join(dir, "check.txt")
			if err := os.WriteFile(probePath, []byte("ok\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					rawCommunicateCall("quiet-0", `{"content":"no action needed","next":"log_quietly_and_end_turn"}`),
					llm.ToolCallData{
						ID:        "read-0",
						Name:      "read_file",
						Arguments: json.RawMessage(`{"file_path":` + mustJSONString(probePath) + `}`),
						Type:      "function",
					},
				)
			})
			s, c, lease := newAttentionDelegateTestSession(t, dir, adapter)
			var hookCalls atomic.Int32
			hookClient := llm.NewClient()
			hookClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
				hookCalls.Add(1)
				return llm.Response{Message: llm.Assistant(`{"continue":false,"stopReason":"hook stopped"}`)}
			}})
			runner := hooks.NewRunner(hookClient, "gpt-5.2")
			runner.Add(tc.event, plugin.RegisteredHook{Matcher: tc.matcher, Type: "prompt", Prompt: "Check round"})
			s.hookRunner = runner

			ctx := context.WithValue(tripwireCtx(t), delegateRunLeaseContextKey{}, lease)
			if _, _, err := s.processOneInput(ctx, "inspect", nil, EntryDelegateAttention, nil); err != nil {
				t.Fatalf("processOneInput: %v", err)
			}
			if got := hookCalls.Load(); got != 1 {
				t.Fatalf("%s hook calls = %d, want 1", tc.event, got)
			}
			requireQuietToolResult(t, s, "quiet-0")
			if s.quietlyYielded() {
				t.Fatalf("quietlyYielded() = true after %s stopped the round", tc.event)
			}
			decision, err := c.completionDecision(lease)
			if err != nil {
				t.Fatalf("completionDecision: %v", err)
			}
			if decision == children.FinishNoAction {
				t.Fatalf("completionDecision = %v, want not children.FinishNoAction after %s stop", decision, tc.event)
			}
			snap, err := c.completionSnapshot(lease)
			if err != nil {
				t.Fatalf("completionSnapshot: %v", err)
			}
			if snap.outcome != children.NoOutcome {
				t.Fatalf("evidence.outcome = %v, want children.NoOutcome", snap.outcome)
			}
		})
	}
}

func TestQuietYieldAttentionNoActionNotLatchedAlongsideVisibleCommunicate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		quietFirst bool
	}{
		{name: "quiet_before_visible", quietFirst: true},
		{name: "visible_before_quiet", quietFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			probePath := filepath.Join(dir, "check.txt")
			if err := os.WriteFile(probePath, []byte("ok\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			var s *Session
			var c *delegateTreeController
			var lease delegateLease
			var secondRoundSnap delegateCompletionSnapshot
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
				quietCall := rawCommunicateCall("quiet-0", `{"content":"no action needed","next":"log_quietly_and_end_turn"}`)
				visibleCall := rawCommunicateCall("visible-0", `{"content":"real reply"}`)
				if tc.quietFirst {
					return agenttest.ToolCallResponse(quietCall, visibleCall)
				}
				return agenttest.ToolCallResponse(visibleCall, quietCall)
			}, func(llm.Request) llm.Response {
				var err error
				secondRoundSnap, err = c.completionSnapshot(lease)
				if err != nil {
					t.Errorf("round 2 completionSnapshot: %v", err)
				}
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "read-0",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"file_path":` + mustJSONString(probePath) + `}`),
					Type:      "function",
				})
			})
			s, c, lease = newAttentionDelegateTestSession(t, dir, adapter)
			var stopCalls atomic.Int32
			var stopHookSnap delegateCompletionSnapshot
			installCommunicateStopHook(s, func() string {
				if stopCalls.Add(1) == 1 {
					var err error
					stopHookSnap, err = c.completionSnapshot(lease)
					if err != nil {
						t.Errorf("Stop hook completionSnapshot: %v", err)
					}
					return `{"decision":"block","reason":"verify first"}`
				}
				return `{}`
			})

			ctx := context.WithValue(tripwireCtx(t), delegateRunLeaseContextKey{}, lease)
			reply, _, err := s.processOneInput(ctx, "inspect", nil, EntryDelegateAttention, nil)
			if err != nil {
				t.Fatalf("processOneInput: %v", err)
			}
			if reply != "real reply" {
				t.Fatalf("reply = %q, want %q", reply, "real reply")
			}
			if stopHookSnap.outcome != children.NoOutcome {
				t.Fatalf("during Stop hook: evidence.outcome = %v, want children.NoOutcome", stopHookSnap.outcome)
			}
			if secondRoundSnap.outcome != children.NoOutcome {
				t.Fatalf("between Stop block and settlement: evidence.outcome = %v, want children.NoOutcome", secondRoundSnap.outcome)
			}
			finalSnap, err := c.completionSnapshot(lease)
			if err != nil {
				t.Fatalf("final completionSnapshot: %v", err)
			}
			if finalSnap.outcome != children.NoOutcome || !finalSnap.terminalSeen {
				t.Fatalf("final evidence = %+v, want outcome=None and terminalSeen=true", finalSnap)
			}
			decision, err := c.completionDecision(lease)
			if err != nil {
				t.Fatalf("completionDecision: %v", err)
			}
			if decision != children.UseExistingTerminal {
				t.Fatalf("completionDecision = %v, want children.UseExistingTerminal", decision)
			}
		})
	}
}

func companionQuietResponse(id, text, args string) llm.Response {
	call := rawCommunicateCall(id, args)
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: text},
		{Kind: llm.ContentToolCall, ToolCall: &call},
	}}}
}

func assistantTurnWithText(t *testing.T, turns []schema.Turn, want string) schema.Turn {
	t.Helper()
	for _, turn := range entriesOfKind(turns, schema.TurnAssistant) {
		for _, part := range turn.Message.Content {
			if part.Kind == llm.ContentText && part.Text == want {
				return turn
			}
		}
	}
	t.Fatalf("no assistant turn carried text %q", want)
	return schema.Turn{}
}

func assistantTurnWithToolCall(t *testing.T, turns []schema.Turn, callID string) schema.Turn {
	t.Helper()
	for _, turn := range entriesOfKind(turns, schema.TurnAssistant) {
		for _, part := range turn.Message.Content {
			if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.ID == callID {
				return turn
			}
		}
	}
	t.Fatalf("no assistant turn carried tool call %q", callID)
	return schema.Turn{}
}

func TestQuietCompanionStampedAtProducer(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, args string) []schema.Turn {
		t.Helper()
		env := newHeldJobEnvironment(t.TempDir())
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
			},
			func(llm.Request) llm.Response { return companionQuietResponse("probe", "Running the suite.", args) },
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") },
		)
		s := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
		t.Cleanup(func() { releaseHeldJobs(t, env, s) })
		installCommunicateStopHook(s, func() string { return `{}` })
		if _, err := s.ProcessInputKind(tripwireCtx(t), "start", nil, EntryUserInput); err != nil {
			t.Fatal(err)
		}
		releaseHeldJobs(t, env, s)
		return transcriptTurnsOf(t, s)
	}

	t.Run("quiet call stamps companion", func(t *testing.T) {
		t.Parallel()
		env := newHeldJobEnvironment(t.TempDir())
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
			},
			func(llm.Request) llm.Response {
				return companionQuietResponse("probe", "  Running the suite.  ", `{"content":"waiting on go test","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") },
		)
		s := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
		t.Cleanup(func() { releaseHeldJobs(t, env, s) })
		installCommunicateStopHook(s, func() string { return `{}` })
		if _, err := s.ProcessInputKind(tripwireCtx(t), "start", nil, EntryUserInput); err != nil {
			t.Fatal(err)
		}
		res := communicateToolResult(t, s, "probe")
		state, ok := schema.DecodeCommunicateToolState(res.ToolState)
		if !ok || !state.IsQuiet() {
			t.Fatalf("probe tool state = %+v, decode ok=%v", state, ok)
		}
		if state.QuietCommentary != "Running the suite." {
			t.Fatalf("QuietCommentary = %q, want trimmed companion prose", state.QuietCommentary)
		}
		if state.QuietNote == "" {
			t.Fatal("QuietNote is empty, want the quiet message summary")
		}
		releaseHeldJobs(t, env, s)
		turns := transcriptTurnsOf(t, s)
		turn := assistantTurnWithText(t, turns, "  Running the suite.  ")
		if !turn.QuietCompanion {
			t.Fatalf("assistant turn QuietCompanion = false, want true")
		}
		if turn.QuietYield {
			t.Fatalf("assistant turn QuietYield = true, want false")
		}
	})

	t.Run("loud call keeps companion visible", func(t *testing.T) {
		t.Parallel()
		turns := run(t, `{"content":"done","next":"send_and_end_turn"}`)
		turn := assistantTurnWithText(t, turns, "Running the suite.")
		if turn.QuietCompanion {
			t.Fatalf("assistant turn QuietCompanion = true, want false for a loud call")
		}
	})

	t.Run("content part run boundaries", func(t *testing.T) {
		t.Parallel()
		quietCall := llm.ContentPart{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID: "probe", Name: "communicate",
				Arguments: json.RawMessage(`{"content":"waiting on go test","next":"log_quietly_and_end_turn"}`),
				Type:      "function",
			},
		}
		jobListCall := func(id string) llm.ContentPart {
			return llm.ContentPart{
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: id, Name: "job_list", Arguments: json.RawMessage(`{}`), Type: "function"},
			}
		}
		cases := []struct {
			name               string
			parts              []llm.ContentPart
			wantCommentary     string
			wantQuietCompanion bool
		}{
			{
				name: "split across tool call joins trimmed runs with blank line",
				parts: []llm.ContentPart{
					{Kind: llm.ContentText, Text: "  alpha-run"},
					jobListCall("jobs-1"),
					{Kind: llm.ContentText, Text: "beta-run  "},
					quietCall,
				},
				wantCommentary:     "alpha-run\n\nbeta-run",
				wantQuietCompanion: true,
			},
			{
				name: "adjacent text parts stay in one run",
				parts: []llm.ContentPart{
					{Kind: llm.ContentText, Text: "  alpha-"},
					{Kind: llm.ContentText, Text: "run  "},
					quietCall,
				},
				wantCommentary:     "alpha-run",
				wantQuietCompanion: true,
			},
			{
				name: "whitespace-only runs omitted across tool calls",
				parts: []llm.ContentPart{
					{Kind: llm.ContentText, Text: " \n\t "},
					jobListCall("jobs-1"),
					{Kind: llm.ContentText, Text: "  alpha-run  "},
					jobListCall("jobs-2"),
					{Kind: llm.ContentText, Text: "  \n  "},
					jobListCall("jobs-3"),
					{Kind: llm.ContentText, Text: "  beta-run  "},
					jobListCall("jobs-4"),
					{Kind: llm.ContentText, Text: "\t "},
					quietCall,
				},
				wantCommentary:     "alpha-run\n\nbeta-run",
				wantQuietCompanion: true,
			},
			{
				name: "all-whitespace text across tool calls stamps no companion",
				parts: []llm.ContentPart{
					{Kind: llm.ContentText, Text: "  \n "},
					jobListCall("jobs-1"),
					{Kind: llm.ContentText, Text: "\t "},
					quietCall,
				},
				wantCommentary:     "",
				wantQuietCompanion: false,
			},
			{
				name: "metadata-only reasoning keeps text in one run",
				parts: []llm.ContentPart{
					{Kind: llm.ContentText, Text: "alpha-"},
					{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{GoogleInteraction: true, Signature: "sig_1"}},
					{Kind: llm.ContentText, Text: "run"},
					quietCall,
				},
				wantCommentary:     "alpha-run",
				wantQuietCompanion: true,
			},
			{
				name: "visible thinking separates text runs",
				parts: []llm.ContentPart{
					{Kind: llm.ContentText, Text: "alpha-run"},
					{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "thought-sentinel"}},
					{Kind: llm.ContentText, Text: "beta-run"},
					quietCall,
				},
				wantCommentary:     "alpha-run\n\nbeta-run",
				wantQuietCompanion: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				env := newHeldJobEnvironment(t.TempDir())
				adapter := newFakeAdapter("openai",
					func(llm.Request) llm.Response {
						return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
					},
					func(llm.Request) llm.Response {
						return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: tc.parts}}
					},
					func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") },
				)
				s := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
				t.Cleanup(func() { releaseHeldJobs(t, env, s) })
				installCommunicateStopHook(s, func() string { return `{}` })
				if _, err := s.ProcessInputKind(tripwireCtx(t), "start", nil, EntryUserInput); err != nil {
					t.Fatal(err)
				}
				res := communicateToolResult(t, s, "probe")
				state, ok := schema.DecodeCommunicateToolState(res.ToolState)
				if !ok || !state.IsQuiet() {
					t.Fatalf("probe tool state = %+v, decode ok=%v", state, ok)
				}
				if state.QuietCommentary != tc.wantCommentary {
					t.Fatalf("QuietCommentary = %q, want %q", state.QuietCommentary, tc.wantCommentary)
				}
				releaseHeldJobs(t, env, s)
				turns := transcriptTurnsOf(t, s)
				turn := assistantTurnWithToolCall(t, turns, "probe")
				if turn.QuietCompanion != tc.wantQuietCompanion {
					t.Fatalf("assistant turn QuietCompanion = %v, want %v", turn.QuietCompanion, tc.wantQuietCompanion)
				}
				reg := apptranscript.NewToolCallRegistry()
				appProj, err := apptranscript.ItemTurnProjectionFromFile(s.TranscriptPath(), transcript.DefaultMaxLineBytes, func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
					items, _ := apptranscript.ProjectEntryParts(turnID, turnIndex, turn, reg, nil, nil)
					return items
				})
				if err != nil {
					t.Fatalf("apptranscript projection: %v", err)
				}
				appTurns := appProj.Turns
				var gotCommentary string
				foundQuiet := false
				for _, appTurn := range appTurns {
					for _, item := range appTurn.Items {
						if item.EventKind == appwire.ThreadItemEventKindQuietYield && item.CallID == "probe" {
							foundQuiet = true
							if len(item.Raw) > 0 {
								var raw struct {
									Commentary string `json:"commentary"`
								}
								if err := json.Unmarshal(item.Raw, &raw); err != nil {
									t.Fatalf("decode quiet_yield raw %s: %v", item.Raw, err)
								}
								gotCommentary = raw.Commentary
							}
						}
					}
				}
				if !foundQuiet {
					t.Fatal("projected transcript missing quiet_yield item for probe")
				}
				if gotCommentary != tc.wantCommentary {
					t.Fatalf("projected quiet_yield commentary = %q, want %q", gotCommentary, tc.wantCommentary)
				}
			})
		}
	})
}

// A real dead-wait rejection exercises the whole contract: the producer stamps
// the companion prose and the runtime error, both readers hide the prose and
// the error item, and the next round's reply renders normally on both.
func TestQuietCompanionRuntimeRejectionStaysOutOfHistory(t *testing.T) {
	t.Parallel()
	const (
		companionSentinel = "CHECKING BEFORE THE QUIET YIELD"
		replySentinel     = "FINAL ANSWER SENTINEL"
	)
	roundOne := llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: companionSentinel},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
				ID: "quiet-dead", Name: "communicate", Arguments: json.RawMessage(`{"content":"Waiting","next":"log_quietly_and_end_turn"}`), Type: "function",
			}},
		}},
		Finish: llm.FinishReason{Reason: llm.FinishReasonStop},
	}
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response { return roundOne },
		func(llm.Request) llm.Response {
			return quietYieldResponse("final", `{"content":"`+replySentinel+`","next":"send_and_end_turn"}`)
		},
	)
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	reply, err := s.ProcessInput(tripwireCtx(t), "start", nil)
	if err != nil || reply != replySentinel {
		t.Fatalf("reply=%q err=%v, want the round 2 reply", reply, err)
	}
	path := s.TranscriptPath()
	defer s.Close()

	companionStamped := false
	var rejection *llm.ToolResultData
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnAssistant && turn.QuietCompanion && turn.Message.Text() != "" {
			companionStamped = true
		}
		if turn.Kind != schema.TurnToolResults {
			continue
		}
		for _, part := range turn.Message.Content {
			if part.ToolResult != nil && part.ToolResult.ToolCallID == "quiet-dead" {
				rejection = part.ToolResult
			}
		}
	}
	if !companionStamped {
		t.Fatal("no TurnAssistant carried QuietCompanion")
	}
	if rejection == nil || !rejection.IsError || rejection.PrevalOnly {
		t.Fatalf("quiet-dead result=%+v, want IsError=true PrevalOnly=false", rejection)
	}

	reg := apptranscript.NewToolCallRegistry()
	project := func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectEntryParts(turnID, turnIndex, turn, reg, nil, nil)
		return items
	}
	appProj, err := apptranscript.ItemTurnProjectionFromFile(path, transcript.DefaultMaxLineBytes, project)
	if err != nil {
		t.Fatalf("apptranscript projection: %v", err)
	}
	var projected []appwire.ThreadItem
	for _, turn := range appProj.Turns {
		projected = append(projected, turn.Items...)
	}
	idx, err := transcriptindex.Open(path, t.TempDir())
	if err != nil {
		t.Fatalf("transcriptindex.Open: %v", err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	}()
	window, err := idx.Latest(40)
	if err != nil {
		t.Fatalf("transcriptindex Latest: %v", err)
	}
	var indexed []appwire.ThreadItem
	for _, candidate := range window.Candidates {
		indexed = append(indexed, candidate.Item)
	}

	fingerprint := func(items []appwire.ThreadItem) []string {
		out := make([]string, 0, len(items))
		for _, item := range items {
			out = append(out, item.Type+"|"+item.CallID+"|"+item.Text)
		}
		return out
	}
	if got, want := fingerprint(indexed), fingerprint(projected); !reflect.DeepEqual(got, want) {
		t.Fatalf("apptranscript and transcriptindex diverge:\nprojected: %q\nindexed:   %q", want, got)
	}
	for _, items := range [][]appwire.ThreadItem{projected, indexed} {
		replies := 0
		for _, item := range items {
			if item.Type == "commandExecution" {
				t.Errorf("tool item=%+v, want the runtime rejection kept out of history", item)
			}
			if strings.Contains(item.Text, companionSentinel) {
				t.Errorf("item text=%q, want companion prose suppressed", item.Text)
			}
			if item.Type == "agentMessage" && strings.Contains(item.Text, replySentinel) {
				replies++
			}
		}
		if replies != 1 {
			t.Errorf("agentMessages carrying the reply=%d, want 1 in %+v", replies, items)
		}
	}
}

func drainMutation(t *testing.T, sess *Session, revision uint64, text string) appwire.MutationReceipt {
	t.Helper()
	params := appwire.TurnDrainAsSteerParams{ClientMutationID: "cm-drain", ExpectedQueueRevision: revision}
	if text != "" {
		params.Input = []appwire.InputItem{{Type: "text", Text: text}}
	}
	drained, err := sess.AcceptClientMutationDrainAsSteer(params)
	if err != nil {
		t.Errorf("drain the queue: %v", err)
	}
	return drained.Receipt
}

func promoteMutation(t *testing.T, sess *Session, id string, index int, entryID string) appwire.MutationReceipt {
	t.Helper()
	promoted, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: id, Index: index, ExpectedEntryID: entryID,
	})
	if err != nil {
		t.Errorf("promote %s: %v", entryID, err)
	}
	return promoted.Receipt
}

// A start can meet a turn that began as the person sent it. The message waits
// for that turn and runs once, in the place it was accepted in.
func TestAStartThatMeetsATurnRunsBehindIt(t *testing.T) {
	t.Parallel()

	t.Run("a turn another client started", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-before", "before")
			startMutation(t, sess, "start")
			// Its answer was lost, so the client sends it again.
			startMutation(t, sess, "start")
			queueOneMutation(t, sess, "cm-after", "after")
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "running", "before", "start", "after")
	})

	t.Run("a turn the daemon began on its own", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			startMutation(t, sess, "start")
			return agenttest.FinalResponse("done")
		})
		enqueueCompletedJobNotification(t, sess, "finished-job")

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("run the notification: %v", err)
		}
		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "start")
	})

	t.Run("a turn whose message is accepted and not yet taken", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		startMutation(t, sess, "first")
		first := sess.clientMutations.Snapshot().ActiveTurnID
		startMutation(t, sess, "second")
		if got := sess.clientMutations.Snapshot().ActiveTurnID; got == "" || got != first {
			t.Fatalf("ActiveTurnID = %q, want the first message's turn %q", got, first)
		}

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "first", "second")
	})

	t.Run("a turn of the same person's that a Stop ends", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		running := runningStartTurn(t, sess, "cm-running", "running")
		startMutation(t, sess, "start")
		stopped, err := sess.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {
			if _, err := sess.completeClientMutationTurnWithState("cm-running", "interrupted"); err != nil {
				t.Errorf("end the stopped turn: %v", err)
			}
		})
		if err != nil || stopped.Receipt.TurnID != running {
			t.Fatalf("stop ended turn %q: %v, want the running turn %q", stopped.Receipt.TurnID, err, running)
		}

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "running", "start")
	})

	t.Run("after a crash", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		startMutation(t, crashed, "running")
		if _, err := crashed.SimulateCrashMidExecutionForTest(); err != nil {
			t.Fatalf("leave the turn running: %v", err)
		}
		startMutation(t, crashed, "start")
		queueOneMutation(t, crashed, "cm-after", "after")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(*Session) {})
		startMutation(t, restored, "start")
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "running", "start", "after")
	})
}

// What only a turn of its own at that moment can give is still refused.
func TestAStartThatCannotWaitIsRefused(t *testing.T) {
	t.Parallel()
	composed := func(choice string) []appwire.InputItem {
		return []appwire.InputItem{{Type: "text", Text: "[answers]\n1. [Deploy] → \"" + choice + "\""}}
	}
	notAccepted := func(t *testing.T, sess *Session, params appwire.TurnStartParams) appwire.WireError {
		t.Helper()
		before := sess.clientMutations.Snapshot()
		_, err := sess.AcceptClientMutationStart(params)
		wire, ok := errors.AsType[appwire.WireError](err)
		if data, _ := wire.Data.(appwire.ErrorData); !ok || data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
			t.Fatalf("turn/start = %v, want a refusal that says it was not accepted", err)
		}
		after := sess.clientMutations.Snapshot()
		if after.ActiveTurnID != before.ActiveTurnID || len(after.PendingExecutions) != len(before.PendingExecutions) {
			t.Fatalf("the refused start left work behind: %+v", after.PendingExecutions)
		}
		return wire
	}

	t.Run("a run that needs a session at rest", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		runningStartTurn(t, sess, "cm-running", "running")
		wire := notAccepted(t, sess, appwire.TurnStartParams{
			ClientMutationID: "cm-scheduled",
			RequireIdle:      true,
			Input:            []appwire.InputItem{{Type: "text", Text: "scheduled"}},
		})
		if data := wire.Data.(appwire.ErrorData); data.EvenerErrorInfo != appwire.ErrorTargetBusy {
			t.Fatalf("refusal = %+v, want a busy target", data)
		}
	})

	t.Run("a reply to a question whose answer already runs", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		asked := false
		steps := answers(func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
		})
		steps[1] = func(llm.Request) llm.Response {
			notAccepted(t, sess, appwire.TurnStartParams{ClientMutationID: "cm-late", Input: composed("wait")})
			// A message about something else is no reply.
			startMutation(t, sess, "follow-up")
			return agenttest.FinalResponse("done")
		}
		sess = newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{}), withSteps(steps...))
		sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
			if asked {
				return
			}
			asked = true
			if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "cm-first", Input: composed("now")}); err != nil {
				t.Errorf("answer the question: %v", err)
			}
			notAccepted(t, s, appwire.TurnStartParams{ClientMutationID: "cm-second", Input: composed("wait")})
		}
		startMutation(t, sess, "asks")

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "asks", composed("now")[0].Text, "follow-up")
	})

	t.Run("a reply that names the question another message is about to answer", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		sess.mu.Lock()
		sess.questions.Replace([]admission.AskQuestion{{TurnID: "turn_old", CallID: "ask-old", Question: "Old question?"}})
		sess.syncIdleBlockedLocked()
		sess.mu.Unlock()
		_, state := sess.PendingAskSnapshot()
		startMutation(t, sess, "answer")
		notAccepted(t, sess, appwire.TurnStartParams{
			ClientMutationID:          "cm-second",
			ExpectedAskRevision:       &state.Revision,
			ExpectedAskBootGeneration: state.BootGeneration,
			Input:                     []appwire.InputItem{{Type: "text", Text: "no"}},
		})
	})
}

// A question still open while the daemon runs a turn of its own takes the reply.
func TestAReplyWaitsForATurnThatDoesNotAnswerIt(t *testing.T) {
	t.Parallel()
	sess := newOrderTestSession(t, t.TempDir(), nil)
	serveSession(t, sess)
	name, refusal := sess.mintRunningTurnID()
	if refusal != turnNameMinted {
		t.Fatalf("name the daemon's own turn: %v", refusal)
	}
	sess.mu.Lock()
	sess.questions.Replace([]admission.AskQuestion{{TurnID: "turn_old", CallID: "ask-old", Question: "Old question?"}})
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-reply",
		Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. [Old] → \"yes\""}},
	}); err != nil {
		t.Fatalf("answer the open question: %v", err)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != name {
		t.Fatalf("ActiveTurnID = %q, want the daemon's turn %q", got, name)
	}
}

// A drain requires the queue revision the client saw so a stale client never
// steers messages queued since its snapshot. Once refreshed to the current
// revision, the drain takes what waits.
func TestADrainRejectsAStaleQueueRevisionAndAcceptsTheCurrentOne(t *testing.T) {
	t.Parallel()

	t.Run("after a turn took the head and another message arrived", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		seen := uint64(0)
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-unseen", "unseen")
			if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
				ClientMutationID:      "cm-stale-drain",
				ExpectedQueueRevision: seen,
				Input:                 []appwire.InputItem{{Type: "text", Text: "draft"}},
			}); !isClientMutationConflict(err) {
				t.Errorf("stale drain = %v, want conflict", err)
			}
			current := sess.clientMutations.Snapshot().QueueRevision
			receipt := drainMutation(t, sess, current, "draft")
			if !slices.Equal(receipt.ConsumedClientMutationIDs, []string{"cm-waits", "cm-unseen"}) {
				t.Errorf("the drain took %q, want the messages that still waited", receipt.ConsumedClientMutationIDs)
			}
			return agenttest.FinalResponse("done")
		})
		queueOneMutation(t, sess, "cm-runs", "runs")
		queueOneMutation(t, sess, "cm-waits", "waits")
		seen = sess.clientMutations.Snapshot().QueueRevision

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"runs"}, []string{"waits\n\nunseen\n\ndraft"})
	})

	t.Run("when nothing is left", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		seen := uint64(0)
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
				ClientMutationID:      "cm-stale-empty",
				ExpectedQueueRevision: seen,
			}); !isClientMutationConflict(err) {
				t.Errorf("stale drain = %v, want conflict", err)
			}
			return agenttest.FinalResponse("done")
		})
		queueOneMutation(t, sess, "cm-runs", "runs")
		seen = sess.clientMutations.Snapshot().QueueRevision

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"runs"})
	})

	t.Run("when nothing is left of what a Stop held", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		steerMutation(t, sess, "steer")
		queueOneMutation(t, sess, "cm-cancelled", "cancelled")
		seen := sess.clientMutations.Snapshot().QueueRevision
		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
			t.Fatalf("stop: %v", err)
		}
		if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "cancel"}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
			ClientMutationID:      "cm-stale-held",
			ExpectedQueueRevision: seen,
		}); !isClientMutationConflict(err) {
			t.Fatalf("stale drain = %v, want conflict", err)
		}
		if !sess.clientMutations.Committed().SteeringHeld {
			t.Fatal("a refused stale drain released the steer the Stop parked")
		}
	})
}

// A promote names one message, wherever it stands now.
func TestAPromoteFollowsItsMessage(t *testing.T) {
	t.Parallel()
	var sess *Session
	var entries []string
	sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
		if receipt := promoteMutation(t, sess, "cm-taken", 0, entries[0]); receipt.ProjectionState != appwire.MutationProjectionRemoved || receipt.TurnID != "" || len(receipt.ConsumedClientMutationIDs) != 0 {
			t.Errorf("receipt = %+v, want one that promises no turn", receipt)
		}
		if got := sess.QueueIDs(); !slices.Equal(got, entries[1:]) {
			t.Errorf("queue = %q, want %q: another message went in place of the one that runs", got, entries[1:])
		}
		if receipt := promoteMutation(t, sess, "cm-moved", 2, entries[2]); !slices.Equal(receipt.ConsumedClientMutationIDs, []string{"cm-moved-up"}) {
			t.Errorf("the promote took %q, want the message it names", receipt.ConsumedClientMutationIDs)
		}
		return agenttest.FinalResponse("done")
	})
	queueOneMutation(t, sess, "cm-runs", "runs")
	queueOneMutation(t, sess, "cm-waits", "waits")
	queueOneMutation(t, sess, "cm-moved-up", "moved up")
	entries = sess.QueueIDs()

	runServeProbes(t, sess)
	assertTurnsSaid(t, sess, []string{"runs"}, []string{"waits", "moved up"})
}

// A cancel names one message, wherever it stands now, and takes no other one
// in the place of a message that has started.
func TestACancelFollowsItsMessage(t *testing.T) {
	t.Parallel()
	var sess *Session
	var entries []string
	cancelAt := func(id string, index int, entryID string) (appwire.TurnCancelQueuedResponse, error) {
		return sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: id, Index: index, ExpectedEntryID: entryID})
	}
	sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
		if _, err := cancelAt("cm-started", 0, entries[0]); !isClientMutationConflict(err) {
			t.Errorf("cancel of the message that runs = %v, want a conflict", err)
		}
		if got := sess.QueueIDs(); !slices.Equal(got, entries[1:]) {
			t.Errorf("queue = %q, want %q: another message went in place of the one that runs", got, entries[1:])
		}
		if response, err := cancelAt("cm-moved", 2, entries[2]); err != nil || response.RemovedText != "moved up" {
			t.Errorf("the cancel took %q (%v), want the message it names", response.RemovedText, err)
		}
		if _, err := cancelAt("cm-again", 1, entries[2]); !isClientMutationConflict(err) {
			t.Errorf("cancel of a removed message = %v, want a conflict", err)
		}
		if response, err := cancelAt("cm-moved", 0, entries[2]); err != nil || response.RemovedText != "moved up" {
			t.Errorf("the repeated cancel got %q (%v), want its first answer", response.RemovedText, err)
		}
		if response, err := cancelAt("cm-moved", 0, entries[1]); err == nil {
			t.Errorf("a cancel of another message got %q, the answer of the first", response.RemovedText)
		}
		return agenttest.FinalResponse("done")
	})
	queueOneMutation(t, sess, "cm-runs", "runs")
	queueOneMutation(t, sess, "cm-waits", "waits")
	queueOneMutation(t, sess, "cm-moved-up", "moved up")
	entries = sess.QueueIDs()

	runServeProbes(t, sess)
	assertTurnsSaid(t, sess, []string{"runs"}, []string{"waits"})
}

func TestHeadlessInputThatMeetsATurnIsAccepted(t *testing.T) {
	t.Parallel()
	actor := schema.SessionActor{Kind: "human"}
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	queue := func(text string) {
		t.Helper()
		if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{ClientMutationID: text, Input: headlessTextInput(text)}, actor); err != nil {
			t.Fatalf("queue %q: %v", text, err)
		}
	}
	claim := func(want string) HeadlessInputClaim {
		t.Helper()
		claimed, ok, err := store.ClaimNextTurn(false)
		if err != nil || !ok || claimed.ClientMutationID != want {
			t.Fatalf("claim = %+v ok=%t err=%v, want %q", claimed, ok, err, want)
		}
		if err := store.IncorporateClaim(claimed); err != nil {
			t.Fatal(err)
		}
		return claimed
	}
	complete := func(claimed HeadlessInputClaim) {
		t.Helper()
		if err := store.CompleteTurn(claimed, "terminal"); err != nil {
			t.Fatal(err)
		}
	}

	acceptHeadlessStart(t, store, "running", "running", false)
	running := claim("running")
	queue("before")
	acceptHeadlessStart(t, store, "start", "start", false)
	if _, err := store.AcceptTurnStart(appwire.TurnStartParams{ClientMutationID: "reply", Input: headlessTextInput("[answers]\n1. [Old] → \"yes\"")}, actor, false); !isClientMutationConflict(err) {
		t.Fatalf("a reply beside a running turn = %v, want a conflict", err)
	}
	queue("after")
	queue("last")
	seen, _ := store.QueueProjection()
	if claimed, ok, err := store.ClaimNextTurn(false); ok || err != nil {
		t.Fatalf("claim beside the running turn = %+v %v, want none", claimed, err)
	}
	complete(running)
	// The slot is free for a moment, and this start names it.
	acceptHeadlessStart(t, store, "newest", "newest", false)
	complete(claim("before"))
	complete(claim("start"))

	promoted, err := store.AcceptTurnPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "gone", ExpectedEntryID: seen.IDs[0]}, actor)
	if err != nil || promoted.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("promote of the message that ran = %+v %v, want nothing to do", promoted.Receipt, err)
	}
	if _, err := store.AcceptTurnDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "stale-drain", ExpectedQueueRevision: seen.Revision}, actor); !isClientMutationConflict(err) {
		t.Fatalf("stale drain = %v, want a conflict", err)
	}
	current, _ := store.QueueProjection()
	drained, err := store.AcceptTurnDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "drain", ExpectedQueueRevision: current.Revision}, actor)
	if err != nil || !slices.Equal(drained.Receipt.ConsumedClientMutationIDs, []string{"after", "last", "newest"}) {
		t.Fatalf("drain = %+v %v, want the three messages that still waited", drained.Receipt, err)
	}
	steered := claim("drain")
	if steered.Kind != HeadlessInputSteering || steered.Text != "after\n\nlast\n\nnewest" {
		t.Fatalf("claim = %+v, want the drained messages in the order they were accepted", steered)
	}
	complete(steered)
	if claimed, ok, err := store.ClaimNextTurn(false); ok || err != nil {
		t.Fatalf("claim after the drained messages = %+v %v, want none", claimed, err)
	}
}

func TestManagerRequestAllBranches(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, manager, ordinary string
	}{
		{"job_list", `{"hub":{"mode":"discovery"}}`, `{}`},
		{"job_status", `{"hub":{"ref":"local:worker"}}`, `{"job_id":"job_worker"}`},
		{"read_transcript", `{"hub":{"ref":"local:worker"}}`, `{"transcript_ref":"job:job_worker"}`},
		{"model_list", `{"hub":{"host":"local"}}`, `{}`},
		{"job_watch", `{"operation":"create","hub":{"ref":"local:worker","completion":true}}`, `{"operation":"create","source":"self","after_seconds":60}`},
		{"delegate_send", `{"to":"local:worker","input_mode":"start","content":"sentinel","client_mutation_id":"m1","expected_instance_id":"i1"}`, `{"to":"dlg_worker","content":"sentinel"}`},
		{"delegate", `{"prompt":"sentinel","hub":{"cwd":"/workspace","model":"fake/model","watch":{"events":[],"completion":true}}}`, `{"prompt":"sentinel"}`},
		{"job_stop", `{"hub":{"mode":"shutdown","arguments":{"ref":"local:worker"}}}`, `{"job_id":"job_worker"}`},
		{"session_control", `{"action":"rename","arguments":{"ref":"local:worker","name":"sentinel"}}`, ""},
		{"schedule", `{"action":"list"}`, ""},
	}
	for _, mode := range []string{"all", "project", "read-only", "control-only", "none", "denied", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			allowed := []string(nil)
			switch mode {
			case "read-only":
				allowed = []string{"communicate", "job_list", "job_status", "read_transcript"}
			case "control-only":
				allowed = []string{"communicate", "session_control"}
			case "none":
				allowed = []string{"communicate"}
			}
			adapter := newMessagingAdapter()
			adapter.script("root", func(llm.Request) llm.Response { return agenttest.FinalResponse("capture") })
			root := newManagerPromptRoot(t, adapter, func(cfg *SessionConfig) {
				cfg.Manager = mode != "ordinary"
				cfg.ProjectManager = mode == "project"
				cfg.spawn.allowedToolNames = allowed
				if mode == "denied" {
					for _, tc := range cases {
						cfg.spawn.deniedToolNames = append(cfg.spawn.deniedToolNames, tc.name)
					}
				}
			})
			data, _ := root.buildPromptData(root.env)
			checkPromptInput(t, "ProjectManager", data.ProjectManager, mode == "project")
			if _, err := root.ProcessInput(t.Context(), "capture", nil); err != nil {
				t.Fatal(err)
			}
			req := adapter.waitForRequests(t, "root", 1)[0]
			if mode == "all" || mode == "ordinary" {
				if !slices.ContainsFunc(req.Tools, func(td llm.ToolDefinition) bool { return td.Name == "exec_command" }) || slices.ContainsFunc(req.Tools, func(td llm.ToolDefinition) bool { return td.Name == "shell" }) {
					t.Fatal("provider tool renaming changed")
				}
			}
			promptBody := stripToolInventory(root.cachedSystemPrompt)
			if strings.Contains(promptBody, "<agent-peer-message>") != (mode != "ordinary") {
				t.Fatalf("mode %s: <agent-peer-message> frame tag presence = %t, want %t", mode, strings.Contains(promptBody, "<agent-peer-message>"), mode != "ordinary")
			}
			knownManagerTools := map[string]bool{}
			for _, tc := range cases {
				knownManagerTools[tc.name] = true
			}
			surface := root.reg.RegisteredNames()
			for _, visible := range root.providerVisibleToolNames(root.reg.Names()) {
				surface[visible] = true
			}
			for name, count := range toolMentionCounts(promptBody, knownManagerTools) {
				if !surface[name] && count > mentionCapWithoutTheTool[name] {
					t.Errorf("mode %s: prompt mentions unavailable tool %s (%d times)", mode, name, count)
				}
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					index := slices.IndexFunc(req.Tools, func(td llm.ToolDefinition) bool { return td.Name == tc.name })
					want := mode != "denied" && (allowed == nil || slices.Contains(allowed, tc.name)) && (mode != "ordinary" || tc.ordinary != "")
					registered := root.reg.Get(tc.name) != nil
					if (index >= 0) != want || registered != want {
						t.Fatalf("advertised=%t, registered=%t, want %t", index >= 0, registered, want)
					}
					var params map[string]any
					if index >= 0 && !root.isDeferredTool(tc.name) {
						params = req.Tools[index].Parameters
					} else if mode == "ordinary" && tc.ordinary != "" {
						root.mu.Lock()
						def, ok := root.deferredToolDefinitionLocked(tc.name)
						root.mu.Unlock()
						if !ok {
							t.Fatalf("ordinary deferred schema missing for %s", tc.name)
						}
						params = def.Parameters
					} else {
						return
					}
					compiled := compileToolParameters(t, params)
					validate := func(raw string) error {
						var args map[string]any
						if err := json.Unmarshal([]byte(raw), &args); err != nil {
							t.Fatal(err)
						}
						args["intent"] = "sentinel"
						return compiled.Validate(args)
					}
					manager := mode != "ordinary" && (mode != "project" || tc.name != "delegate")
					if err := validate(tc.manager); (err == nil) != manager {
						t.Errorf("Manager branch accepted=%t, want %t: %v", err == nil, manager, err)
					}
					if tc.ordinary != "" {
						// These directly registered reads are absent from the provider
						// profile, so Manager composition offers only their hub branch.
						ordinary := mode == "ordinary" || tc.name != "read_transcript" && tc.name != "model_list"
						if err := validate(tc.ordinary); (err == nil) != ordinary {
							t.Errorf("ordinary branch lost: %v", err)
						}
					}
				})
			}
		})
	}
}

// newManagerPromptRoot fixes host-derived prompt inputs while retaining the real
// Manager session lifecycle and request composition.
func newManagerPromptRoot(t *testing.T, adapter *messagingAdapter, configure func(*SessionConfig)) *Session {
	t.Helper()
	return newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.testOnly.environmentInfo = func(execenv.ExecutionEnvironment, clock.Clock) schema.EnvironmentInfo {
			return schema.EnvironmentInfo{}
		}
		cfg.testOnly.sandboxProber = bwrapCapableProber(t.TempDir())
		if configure != nil {
			configure(cfg)
		}
	})
}

// An assistant response's agent message is its last text part: the transcript
// shows each text part as its own agent message, the last one last. Reasoning,
// redacted reasoning and tool call arguments are never part of it.
func TestLastAgentText_IsTheLastTextPart(t *testing.T) {
	t.Parallel()
	message := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "private reasoning"}},
		{Kind: llm.ContentText, Text: "Looking at the tests."},
		{Kind: llm.ContentRedThinking, Thinking: &llm.ThinkingData{Redacted: true}},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell", Arguments: []byte(`{"command":"cat secrets.env"}`)}},
		{Kind: llm.ContentText, Text: "Three layouts are ready."},
		{Kind: llm.ContentText, Text: "  \n "},
	}}
	if got := lastAgentText(message); got != "Three layouts are ready." {
		t.Fatalf("lastAgentText = %q, want the last text part", got)
	}
	thinking := llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "only reasoning"}}}}
	if got := lastAgentText(thinking); got != "" {
		t.Fatalf("a response with no text reports %q", got)
	}
}

// A message with no text to report leaves the session's last agent message
// standing: noteAgentMessageLocked only overwrites it when the new text has
// something to say, so a reasoning-only response or a blank communicate never
// erases what the session finished with (S1d).
func TestNoteAgentMessageLocked_BlankTextLeavesThePreviousMessageStanding(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	sess.mu.Lock()
	sess.noteAgentMessageLocked("Three layouts are ready for review.")
	sess.noteAgentMessageLocked("   \n\t ")
	got := sess.lastMessage
	sess.mu.Unlock()
	if got != "Three layouts are ready for review." {
		t.Fatalf("lastMessage = %q, want the earlier message left standing", got)
	}
}

// A turn's last agent message leaves its opening on the session as one line cut
// to the wire's bound, and the turn's end persists it in the meta, so an ended
// session and a restarted daemon still have it (S1d). The response's own text
// before the delivered message, and its reasoning, are not what it ended with.
func TestLastMessage_RecordsTheOpeningOfTheLastAgentMessage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	report := "Three layouts are ready for review.\n\nI recommend B: " + strings.Repeat("it keeps the project first. ", 20)
	sess := newSession(t, withConfig(SessionConfig{StateDir: dir}), withSteps(
		func(llm.Request) llm.Response {
			response := agenttest.CommunicateResponse(true, report)
			response.Message.Content = append([]llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "private reasoning"}},
				{Kind: llm.ContentText, Text: "Writing the report now."},
			}, response.Message.Content...)
			return response
		},
	))
	if got := sess.Meta().LastMessage; got != "" {
		t.Fatalf("a session that has written nothing reports %q", got)
	}
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "mock up three layouts", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	want := appwire.Excerpt(report, appwire.MaxMessageExcerptRunes)
	if !strings.HasPrefix(want, "Three layouts are ready for review. I recommend B:") || utf8.RuneCountInString(want) > appwire.MaxMessageExcerptRunes {
		t.Fatalf("the fixture's excerpt %q is not one bounded line", want)
	}
	if got := sess.Meta().LastMessage; got != want {
		t.Fatalf("LastMessage = %q, want %q", got, want)
	}
	saved, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil || saved.LastMessage != want {
		t.Fatalf("saved LastMessage = %q (%v), want %q", saved.LastMessage, err, want)
	}
}

// A restored session keeps the opening of its last agent message, so its
// Finished row still says what it finished with after a daemon restart (S1d).
func TestLastMessage_SurvivesRestore(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	meta := schema.SessionMeta{
		ID:          "01RESTORELASTMESSAGE0001",
		ProfileID:   "openai",
		Model:       "gpt-5.2",
		CreatedAt:   time.Date(2026, 9, 27, 11, 0, 0, 0, time.UTC),
		LastMessage: "Three layouts are ready for review.",
	}
	sess, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, "")
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()
	if got := sess.Meta().LastMessage; got != meta.LastMessage {
		t.Fatalf("restored LastMessage = %q, want %q", got, meta.LastMessage)
	}
}

func warningEvents(capturedEvents []events.SessionEvent) []events.WarningData {
	var warnings []events.WarningData
	for _, event := range capturedEvents {
		if event.Kind != events.EventWarning {
			continue
		}
		warning, ok := event.Data.(events.WarningData)
		if ok {
			warnings = append(warnings, warning)
		}
	}
	return warnings
}

// standingRequestTokens measures one input's standing request -- the system
// prompt, the tool schemas, and that input -- by running it through a throwaway
// session whose context window is wide enough that no warning or compaction
// interferes, then estimating the captured request's input tokens. Warning tests size their window or their history
// from this measurement, so a prompt rewrite cannot move the request across a
// threshold a hardcoded constant pinned. cfg is the measured session's
// configuration, since settings such as StateDir add prompt sections. The probe
// client also answers the test session namer, so a profile built with
// withTestSessionNamer does not spend the probe's single scripted step.
func standingRequestTokens(t *testing.T, dir string, profile *provider.Profile, cfg SessionConfig, input string) int {
	t.Helper()
	adapter := newFakeAdapter(profile.ID(), func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	client := llm.NewClient()
	client.Register(adapter)
	registerTestSessionNamer(client)
	sess, err := NewSession(client, withContextWindow(profile, 8_000_000), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("probe NewSession: %v", err)
	}
	muteNoteElicitation(sess)
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
		t.Fatalf("probe ProcessInput: %v", err)
	}
	sess.Close()
	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("probe captured no model request")
	}
	return llm.EstimateInputTokensForResolved(profile.Resolved(), reqs[0]).Tokens
}

func assertWarningPrecedesCompaction(t *testing.T, captured []events.SessionEvent) {
	t.Helper()
	warningIndex, compactionIndex := -1, -1
	for i, event := range captured {
		if event.Kind == events.EventWarning && warningIndex < 0 {
			warningIndex = i
		}
		if event.Kind == events.EventContextCompaction && compactionIndex < 0 {
			compactionIndex = i
		}
	}
	if warningIndex < 0 || compactionIndex < 0 || warningIndex >= compactionIndex {
		t.Fatalf("warning/compaction order = %d/%d, want warning before compaction", warningIndex, compactionIndex)
	}
}

func TestSessionTokenBudgetOutputReductionEmitsOneWarning(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeAdapter("budget-warning", func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") }))
	profile := testOpenAICompatProfile("budget-warning", "warning-model", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(524_288)
	resolved.Caps.MaxOutputTokens = new(131_072)
	profile = profile.WithResolved(resolved)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	sess.history = []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("task"))}
	sess.contextMgr.RecordInputTokens(500_000, len(sess.history), "")
	prepared, err := sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if req.MaxTokens == nil || *req.MaxTokens >= 131_072 {
		t.Fatalf("prepared MaxTokens = %v, want a reduced positive allocation", req.MaxTokens)
	}
	sess.Close()
	warnings := warningEvents(collect())
	t.Logf("warning events (%d): %+v", len(warnings), warnings)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %d, want exactly one: %+v", len(warnings), warnings)
	}
	message := warnings[0].Message
	for _, want := range []string{"Output allocation reduced", "budget-warning", "warning-model", "requested=131072", "admitted="} {
		if !strings.Contains(message, want) {
			t.Fatalf("warning message %q missing %q", message, want)
		}
	}
	// A routine output clamp is budget arithmetic, not a failure: the title and
	// hint must not classify it as an error the way an unexpected failure would
	// (diagnostic.FromError's evenerFailure), or the Web UI renders it as an
	// "Evener error" chip telling the reader to check the session log.
	if warnings[0].Title == "Evener error" || strings.Contains(strings.ToLower(warnings[0].Hint), "session log") {
		t.Fatalf("output-reduction warning classified as an error: title=%q hint=%q", warnings[0].Title, warnings[0].Hint)
	}
	// The quiet-notice contract: this warning is informational budget
	// arithmetic, and clients demote and verbosity-gate it by its stable code,
	// never by matching its prose (the projector shows a coded warning only
	// at Full; the Web UI renders it as a quiet one-liner there).
	if warnings[0].Code != events.WarningCodeContextBudget {
		t.Fatalf("output-reduction warning code = %q, want %q", warnings[0].Code, events.WarningCodeContextBudget)
	}
}

// A clamp that holds round after round is one fact, not one per round: a
// long conversation clamps every round, and a notice each time floods the
// transcript. Once input fills the window the admitted allocation is what the
// window leaves, so it shrinks every round; the clamp is still the same one.
// The session warns when a clamp first applies, again when the model or the
// requested allocation changes, and again when a clamp returns after an
// unclamped round.
func TestSessionOutputReductionWarnsOnlyWhenTheClampChanges(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	profile := testOpenAICompatProfile("budget-warning", "warning-model", 0)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	clamp := func(requested, admitted int) llm.TokenBudget {
		return llm.TokenBudget{LimitedOutput: true, RequestedOutput: requested, AdmittedOutput: admitted}
	}
	for admitted := 20_000; admitted > 10_000; admitted -= 1_000 {
		sess.warnOutputReduction(profile, clamp(131_072, admitted))
	}
	sess.warnOutputReduction(profile, clamp(65_536, 9_000))
	sess.warnOutputReduction(profile, clamp(65_536, 8_000))
	sess.warnOutputReduction(profile, llm.TokenBudget{})
	sess.warnOutputReduction(profile, clamp(65_536, 7_000))
	sess.Close()
	warnings := warningEvents(collect())
	var allocations []string
	for _, warning := range warnings {
		_, allocation, found := strings.Cut(warning.Message, "requested=")
		if !found {
			t.Fatalf("output-reduction warning %q names no requested allocation", warning.Message)
		}
		allocations = append(allocations, "requested="+allocation)
	}
	want := []string{"requested=131072 admitted=20000", "requested=65536 admitted=9000", "requested=65536 admitted=7000"}
	if !slices.Equal(allocations, want) {
		t.Fatalf("warned %v, want %v: once per clamp, again when its request changes or it returns", allocations, want)
	}
}

func TestSessionContinuationOutputReductionsEmitOneFinalWarning(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			return phase4DIContinuationPlan(req), nil
		},
	})
	profile := NewOpenAIProfile("gpt-5.4")
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(524_288)
	resolved.Caps.MaxOutputTokens = new(131_072)
	profile = withTestSessionNamer(client, profile.WithResolved(resolved))
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		OpenAIResponsesContinuation: "auto",
		testOnly: testConfig{
			responsesContinuationSupportRegistry: map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{
				llm.ResponsesEndpointFamilyOpenAIPublic: phase4DIEnabledSupport(),
			},
			responsesContinuationShadowEstimateFunc: func(llm.Request) (int, bool) {
				return 500_000, true
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	sess.history = append(sess.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("prior user marker")),
		phase9MatchingAnchor("resp_warning_shadow"),
		schema.NewTurn(schema.TurnUserInput, llm.User("current user marker")),
	)
	sess.contextMgr.RecordInputTokens(400_000, len(sess.history), "")
	prepared, err := sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if req.MaxTokens == nil || *req.MaxTokens >= 100_000 {
		t.Fatalf("continuation MaxTokens = %v, want the shadow to force a second reduction", req.MaxTokens)
	}
	sess.Close()
	warnings := warningEvents(collect())
	if len(warnings) != 1 {
		t.Fatalf("warnings = %d, want one final reduction warning: %+v", len(warnings), warnings)
	}
	message := warnings[0].Message
	for _, want := range []string{"requested=131072", "admitted="} {
		if !strings.Contains(message, want) {
			t.Fatalf("warning message %q missing %q", message, want)
		}
	}
}

func TestSessionFallbackTokenBudgetReductionEmitsOneWarning(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("warning-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("warning-primary", 403, "primary rejected", nil, nil)
		},
	}))
	fallbackAdapter := newFakeAdapter("warning-fallback", func(req llm.Request) llm.Response {
		if req.MaxTokens == nil || *req.MaxTokens != 976 {
			return agenttest.FinalResponse("bad allocation")
		}
		return agenttest.FinalResponse("fallback")
	})
	client.Register(fallbackAdapter)
	primary := testOpenAICompatProfile("warning-primary", "primary-model", 0)
	fallback := testOpenAICompatProfile("warning-fallback", "fallback-model", 0)
	fallbackResolved := fallback.Resolved()
	fallbackResolved.Caps.ContextWindow = new(5_000)
	fallbackResolved.Caps.MaxOutputTokens = new(1_000)
	fallback = fallback.WithResolved(fallbackResolved)
	sess, err := NewSession(client, primary, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"warning-fallback/fallback-model"}
	sess.resolveProfile = func(string) (*provider.Profile, error) { return fallback, nil }
	// Model fallback intentionally clears the primary allocation, making the
	// fallback's 1,000-token cap the requested output. This history estimates to
	// 3,000 tokens; with the 1,024-token safety reserve, only 976 fit.
	history := []llm.Message{llm.User(strings.Repeat("x", 12_000))}
	if got := llm.EstimateInputTokens(llm.Request{Messages: history}).Tokens; got != 3_000 {
		t.Fatalf("history token estimate = %d, want fixture-pinned 3000", got)
	}
	req := llm.Request{Provider: primary.ID(), Model: primary.Model(), Messages: []llm.Message{llm.User("task")}, MaxTokens: new(1_000)}
	if _, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, primary, req, history, "")); err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	sess.Close()
	warnings := warningEvents(collect())
	t.Logf("warning events (%d): %+v", len(warnings), warnings)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %d, want exactly one: %+v", len(warnings), warnings)
	}
	message := warnings[0].Message
	for _, want := range []string{"Output allocation reduced", "warning-fallback", "fallback-model", "requested=1000", "admitted=976"} {
		if !strings.Contains(message, want) {
			t.Fatalf("warning message %q missing %q", message, want)
		}
	}
}

func TestSessionLocalAdmissionCompactionEmitsOneWarningBeforeCompaction(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	profile := testOpenAICompatProfile("local-warning", "local-model", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(100)
	resolved.Caps.MaxOutputTokens = new(8)
	profile = profile.WithResolved(resolved)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded despite unrecoverable local budget")
	}
	sess.Close()
	captured := collect()
	warnings := warningEvents(captured)
	t.Logf("warning events (%d): %+v", len(warnings), warnings)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %d, want exactly one: %+v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0].Message, "context_window") {
		t.Fatalf("local warning = %q, want local context_window reason", warnings[0].Message)
	}
	assertWarningPrecedesCompaction(t, captured)
}

func TestSessionLocalAdmissionWithoutContextManagerEmitsNoRecoveryWarning(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	profile := testOpenAICompatProfile("local-no-manager", "local-model", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(100)
	resolved.Caps.MaxOutputTokens = new(8)
	profile = profile.WithResolved(resolved)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	sess.contextMgr = nil
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded despite unrecoverable local budget")
	}
	sess.Close()
	captured := collect()
	if warnings := warningEvents(captured); len(warnings) != 0 {
		t.Fatalf("warnings = %d, want none when no recovery can run: %+v", len(warnings), warnings)
	}
	for _, event := range captured {
		if event.Kind == events.EventContextCompaction {
			t.Fatal("local admission without a context manager emitted a compaction event")
		}
	}
}

func TestSessionPostDispatchLocalBudgetWithoutContextManagerDoesNotRetry(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeErrAdapter("local-post-dispatch", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, &llm.ContextBudgetError{Provider: "local-post-dispatch", Model: "local-model", Limit: "context_window", InputTokens: 101, Maximum: 100}
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, &llm.ContextBudgetError{Provider: "local-post-dispatch", Model: "local-model", Limit: "context_window", InputTokens: 101, Maximum: 100}
		},
	})
	client.Register(adapter)
	profile := testOpenAICompatProfile("local-post-dispatch", "local-model", 0)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	sess.contextMgr = nil
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded despite post-dispatch local budget error")
	}
	sess.Close()
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider requests = %d, want one without a no-op recovery retry", got)
	}
	if warnings := warningEvents(collect()); len(warnings) != 0 {
		t.Fatalf("warnings = %d, want none when no local recovery can run: %+v", len(warnings), warnings)
	}
}

func TestSessionProviderContextWithoutContextManagerDoesNotRetry(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeErrAdapter("provider-no-manager", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("provider-no-manager", 413, "context length exceeded", nil, nil)
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("provider-no-manager", 413, "context length exceeded", nil, nil)
		},
	})
	client.Register(adapter)
	profile := testOpenAICompatProfile("provider-no-manager", "provider-model", 0)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	sess.contextMgr = nil
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded despite provider context error")
	}
	sess.Close()
	captured := collect()
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider requests = %d, want one without a no-op recovery retry", got)
	}
	for _, event := range captured {
		if event.Kind == events.EventContextCompaction {
			t.Fatal("provider context error without a context manager emitted a compaction event")
		}
	}
}

func TestSessionProviderContextRecoveryEmitsOneWarningBeforeCompaction(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	// The provider's body echoes the user's request, as real ones can.
	const body = "context length exceeded: messages[1].content began \"user-private-prompt\""
	adapter := newFakeErrAdapter("provider-warning", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("provider-warning", 413, body, nil, nil)
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("provider-warning", 413, body, nil, nil)
		},
	})
	client.Register(adapter)
	profile := testOpenAICompatProfile("provider-warning", "provider-model", 0)
	resolved := profile.Resolved()
	resolved.Caps.ContextWindow = new(524_288)
	resolved.Caps.MaxOutputTokens = new(8_192)
	profile = profile.WithResolved(resolved)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded after second provider context error")
	}
	sess.Close()
	captured := collect()
	warnings := warningEvents(captured)
	t.Logf("warning events (%d): %+v", len(warnings), warnings)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %d, want exactly one: %+v", len(warnings), warnings)
	}
	message := warnings[0].Message
	for _, want := range []string{"Provider context disagreement", "provider-warning", "provider-model"} {
		if !strings.Contains(message, want) {
			t.Fatalf("provider warning message %q missing %q", message, want)
		}
	}
	// The warning reaches Notification hooks, so the provider's body stays
	// out of it (#3386).
	if strings.Contains(message, "user-private-prompt") {
		t.Fatalf("provider warning message %q carries the provider's body", message)
	}
	assertWarningPrecedesCompaction(t, captured)
}

func TestSessionOutputOnlyBudgetErrorDoesNotCompact(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	adapter := newFakeErrAdapter("output-budget", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, &llm.ContextBudgetError{
				Provider:     "output-budget",
				Model:        "output-model",
				Limit:        "max_output_tokens",
				OutputTokens: 2_000,
				Maximum:      1_000,
			}
		},
	})
	client.Register(adapter)
	profile := testOpenAICompatProfile("output-budget", "output-model", 0)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded despite output-only budget error")
	}
	sess.Close()
	captured := collect()
	for _, event := range captured {
		if event.Kind == events.EventContextCompaction {
			t.Fatal("output-only budget error triggered context compaction")
		}
	}
}

func TestSessionFallbackBudgetAfterLocalRecoveryEmitsOneWarning(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("local-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("local-primary", 403, "rejected", nil, nil)
		},
	}))
	primary := testOpenAICompatProfile("local-primary", "primary-model", 0)
	primaryResolved := primary.Resolved()
	primaryResolved.Caps.ContextWindow = new(524_288)
	primaryResolved.Caps.MaxOutputTokens = new(8_192)
	primary = primary.WithResolved(primaryResolved)
	fallback := testOpenAICompatProfile("local-fallback", "fallback-model", 0)
	fallbackResolved := fallback.Resolved()
	fallbackResolved.Caps.MaxInputTokens = new(1)
	fallback = fallback.WithResolved(fallbackResolved)
	sess, err := NewSession(client, primary, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"local-fallback/fallback-model"}
	sess.resolveProfile = func(string) (*provider.Profile, error) { return fallback, nil }
	sess.contextMgr.RecordInputTokens(524_000, 0, "")
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded despite fallback input budget error")
	}
	sess.Close()
	captured := collect()
	warnings := warningEvents(captured)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %d, want exactly one: %+v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0].Message, "Local context admission failed") {
		t.Fatalf("warning = %q, want local admission recovery warning", warnings[0].Message)
	}
	assertWarningPrecedesCompaction(t, captured)
}

func TestSessionFallbackProviderContextWarningUsesFallbackIdentity(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("identity-primary", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("identity-primary", 403, "rejected", nil, nil)
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("identity-primary", 403, "rejected", nil, nil)
		},
	}))
	fallbackAdapter := newFakeErrAdapter("identity-fallback", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("identity-fallback", 413, "context length exceeded", nil, nil)
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("identity-fallback", 413, "context length exceeded", nil, nil)
		},
	})
	client.Register(fallbackAdapter)
	primary := testOpenAICompatProfile("identity-primary", "primary-model", 0)
	fallback := testOpenAICompatProfile("identity-fallback", "fallback-model", 0)
	sess, err := NewSession(client, primary, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	sess.cfg.ModelFallbacks = []string{"identity-fallback/fallback-model"}
	sess.resolveProfile = func(string) (*provider.Profile, error) { return fallback, nil }
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded after repeated fallback context errors")
	}
	sess.Close()
	warnings := warningEvents(collect())
	if len(warnings) != 1 {
		t.Fatalf("warnings = %d, want exactly one: %+v", len(warnings), warnings)
	}
	message := warnings[0].Message
	if !strings.Contains(message, "identity-fallback/fallback-model") || strings.Contains(message, "identity-primary/primary-model") {
		t.Fatalf("provider context warning uses wrong identity: %q", message)
	}
	if got := len(fallbackAdapter.Requests()); got != 2 {
		t.Fatalf("fallback provider calls = %d, want 2", got)
	}
}

func TestSessionUnrelatedErrorEmitsNoTokenBudgetRecoveryWarning(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("unrelated-warning", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("unrelated-warning", 401, "unauthorized", nil, nil)
		},
	}))
	profile := testOpenAICompatProfile("unrelated-warning", "unrelated-model", 0)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)
	sess.strategy = nil
	if _, err := sess.ProcessInput(context.Background(), "task", nil); err == nil {
		t.Fatal("ProcessInput succeeded despite authentication error")
	}
	sess.Close()
	for _, warning := range warningEvents(collect()) {
		if strings.Contains(warning.Message, "Output allocation reduced") ||
			strings.Contains(warning.Message, "context admission") ||
			strings.Contains(warning.Message, "Provider context disagreement") {
			t.Fatalf("unrelated error emitted token-budget recovery warning: %+v", warning)
		}
	}
}

func TestTaskReminderFull(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "test")
	if _, err := store.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "A", Prompt: "a"},
		{Type: taskpkg.TaskTypeResearch, Description: "B", Prompt: "b", DependsOn: []int{1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskDone}}); err != nil {
		t.Fatal(err)
	}

	msg := taskReminderFull(store)
	if msg == "" {
		t.Fatal("expected non-empty full reminder")
	}
	if !strings.HasPrefix(msg, "<SYSTEM-REMINDER>") {
		t.Fatalf("full reminder should start with <SYSTEM-REMINDER>: %s", msg)
	}
	if !strings.HasSuffix(strings.TrimRight(msg, "\n"), "</SYSTEM-REMINDER>") {
		t.Fatalf("full reminder should end with </SYSTEM-REMINDER>: %s", msg)
	}
	if !strings.Contains(msg, "done") || !strings.Contains(msg, "open") {
		t.Fatalf("full reminder should list all statuses: %s", msg)
	}
	if !strings.Contains(msg, "depends_on: [1]") {
		t.Fatalf("full reminder should show dependencies: %s", msg)
	}
}

func TestTaskReminderFull_Empty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "test")
	msg := taskReminderFull(store)
	if msg != "" {
		t.Fatalf("expected empty reminder for empty store, got: %s", msg)
	}
}

func TestTaskReminderForInactivity_InProgressReFiresCurrentTaskSteering(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "test")
	if _, err := store.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Task A", Prompt: "Prompt for A"},
		{Type: taskpkg.TaskTypeResearch, Description: "Task B", Prompt: "Prompt for B"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 2, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatal(err)
	}

	msg := taskReminderForInactivity(store, true)
	if msg == "" {
		t.Fatal("expected non-empty reminder when a task is in_progress")
	}
	// The inactivity reminder must be the same content as sysmsg.FormatCurrentTaskSteering
	// for the currently in_progress task, so nothing new gets fabricated.
	current, ok := store.CurrentInProgress()
	if !ok {
		t.Fatal("expected an in_progress task in the fixture")
	}
	want := sysmsg.FormatCurrentTaskSteering(current, true)
	if msg != want {
		t.Fatalf("inactivity reminder should equal sysmsg.FormatCurrentTaskSteering(current, true)\nwant:\n%s\ngot:\n%s", want, msg)
	}
}

func TestTaskReminderForInactivity_NoInProgressReturnsEmpty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "test")
	if _, err := store.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Task A", Prompt: "a"},
	}); err != nil {
		t.Fatal(err)
	}
	// No task set to in_progress — reminder skipped.
	msg := taskReminderForInactivity(store, true)
	if msg != "" {
		t.Fatalf("expected empty reminder when no task is in_progress, got: %s", msg)
	}
}

func TestTaskReminderForInactivity_Empty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "test")
	msg := taskReminderForInactivity(store, true)
	if msg != "" {
		t.Fatalf("expected empty reminder for empty store, got: %s", msg)
	}
}

func TestTaskReminderAllDone(t *testing.T) {
	t.Parallel()
	msg := taskReminderAllDone("communicate")
	if !strings.HasPrefix(msg, "<SYSTEM-REMINDER>") {
		t.Fatalf("should start with <SYSTEM-REMINDER>: %s", msg)
	}
	if !strings.HasSuffix(strings.TrimRight(msg, "\n"), "</SYSTEM-REMINDER>") {
		t.Fatalf("should end with </SYSTEM-REMINDER>: %s", msg)
	}
	done := taskReminderTerminalWhileDelegatesRun("communicate", nil, true)
	cancelled := taskReminderTerminalWhileDelegatesRun("communicate", nil, false)
	if !strings.HasPrefix(done, msg) || strings.HasPrefix(cancelled, msg) {
		t.Fatalf("all-done reminder must be specific to a completed list: done=%q cancelled=%q", done, cancelled)
	}
	if !strings.Contains(msg, "communicate") {
		t.Fatalf("should mention communicate tool: %s", msg)
	}
}

func newReminderSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withProfile(NewOpenAIProfile("test")), withDir(t.TempDir()), withConfig(SessionConfig{}))
}

func executeTaskList(t *testing.T, sess *Session, id, args string) tool.ExecResult {
	t.Helper()
	res := sess.reg.ExecuteCall(t.Context(), sess.env, llm.ToolCallData{
		ID: id, Name: "task_list", Arguments: json.RawMessage(args),
	})
	if res.IsError {
		t.Fatalf("task_list(%s): %s", args, res.Output)
	}
	return res
}

func decodeTaskToolStarted(t *testing.T, res tool.ExecResult, id int) *bool {
	t.Helper()
	var state []TaskToolState
	if err := json.Unmarshal(res.ToolState, &state); err != nil {
		t.Fatalf("decode task tool state: %v; raw=%s", err, res.ToolState)
	}
	for _, entry := range state {
		if entry.ID == id {
			return entry.Started
		}
	}
	t.Fatalf("task state has no task %d: %+v", id, state)
	return nil
}

func assertTaskBSteering(t *testing.T, sess *Session, res tool.ExecResult) {
	t.Helper()
	started := decodeTaskToolStarted(t, res, 2)
	if started == nil || !*started {
		t.Fatalf("missing start marker for task 2: %s", res.ToolState)
	}
	if strings.Contains(res.Output, "Task B") {
		t.Fatalf("tool response leaked task description: %s", res.Output)
	}
	sess.mu.Lock()
	queue := sess.inbox.SteeringSnapshot()
	sess.mu.Unlock()
	if len(queue) != 1 {
		t.Fatalf("want one steering message for task 2, got %v", queue)
	}
	for _, field := range []string{"<SYSTEM-REMINDER>", `<CURRENT-TASK id="2">`, "Task B"} {
		if !strings.Contains(queue[0].Text, field) {
			t.Fatalf("steering missing %q: %s", field, queue[0].Text)
		}
	}
}

func TestTaskListTool_UpdateAutoAdvanceFiresSteeringNotOutput(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)
	executeTaskList(t, sess, "c1", `{"add":[
		{"type":"research","description":"Task A","prompt":"Do A"},
		{"type":"research","description":"Task B","prompt":"Do B","depends_on":[1]}
	]}`)
	sess.mu.Lock()
	sess.inbox.ReplaceSteering(nil)
	sess.mu.Unlock()

	res := executeTaskList(t, sess, "c2", `{"update":[{"id":1,"status":"done"}]}`)
	assertTaskBSteering(t, sess, res)
	// Only the update ID and progress counts belong in the acknowledgment.
	numbers := regexp.MustCompile(`\d+`).FindAllString(res.Output, -1)
	if strings.Contains(res.Output, "\n") || !slices.Equal(numbers, []string{"1", "1", "0", "1", "2"}) {
		t.Fatalf("unexpected auto-advance output: %s", res.Output)
	}
}

func TestTaskListTool_ManualInProgressFiresSteering(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)
	executeTaskList(t, sess, "c1", `{"add":[
		{"type":"research","description":"Task A","prompt":"Do A"},
		{"type":"research","description":"Task B","prompt":"Do B"}
	]}`)
	sess.mu.Lock()
	sess.inbox.ReplaceSteering(nil)
	sess.mu.Unlock()

	res := executeTaskList(t, sess, "c2", `{"update":[{"id":2,"status":"in_progress"}]}`)
	assertTaskBSteering(t, sess, res)
	res = executeTaskList(t, sess, "c3", `{"update":[{"id":2,"status":"in_progress","notes":"still working"}]}`)
	if started := decodeTaskToolStarted(t, res, 2); started == nil || *started {
		t.Fatalf("reasserting the current task should set started=false: %s", res.ToolState)
	}
}

// A session that never used task_list gets no reminder to start one, however
// long it runs; the system prompt already offers the task list.
func TestMaybeInjectTaskReminder_NoNudgeForASessionWithoutTasks(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)

	for _, rounds := range []int{9, 10, 15, 100} {
		sess.totalRounds = rounds
		if msg, kind := sess.maybeInjectTaskReminder(); msg != "" || kind != "" {
			t.Fatalf("at %d rounds without tasks: reminder kind=%q msg=%q, want none", rounds, kind, msg)
		}
	}
}

func TestMaybeInjectTaskReminder_InactivityAfter25Rounds(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)
	executeTaskList(t, sess, "add", `{"add":[{"type":"research","description":"A","prompt":"a"}]}`)
	executeTaskList(t, sess, "start", `{"update":[{"id":1,"status":"in_progress"}]}`)

	// At 24 rounds — no reminder.
	sess.totalRounds = 24
	if msg, _ := sess.maybeInjectTaskReminder(); msg != "" {
		t.Fatalf("expected no reminder at 24 rounds, got: %s", msg)
	}

	// At 25 rounds — reminder fires.
	sess.totalRounds = 25
	msg, kind := sess.maybeInjectTaskReminder()
	if msg == "" {
		t.Fatal("expected inactivity reminder at 25 rounds")
	}
	if kind != events.SteeringKindTaskInactive {
		t.Errorf("kind = %q, want %q", kind, events.SteeringKindTaskInactive)
	}
}

func TestMaybeInjectTaskReminder_NoNudgeIfEverUsed(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)
	executeTaskList(t, sess, "view", `{}`)
	sess.totalRounds = 15

	// No tasks exist, tool was used before — no nudge, no inactivity reminder.
	if msg, _ := sess.maybeInjectTaskReminder(); msg != "" {
		t.Fatalf("expected no reminder when tool was used but no tasks: %s", msg)
	}
}

func TestS5Cov_TaskReminderFull(t *testing.T) {
	t.Parallel()
	store := taskpkg.NewTaskStore(t.TempDir(), "s")
	// Empty store yields no reminder.
	if got := taskReminderFull(store); got != "" {
		t.Errorf("empty store should yield no reminder, got %q", got)
	}
	added, err := store.Append([]taskpkg.TaskInput{
		{Description: "first", Prompt: "do first", ReasoningEffort: "high"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append([]taskpkg.TaskInput{
		{Description: "second", Prompt: "do second", DependsOn: []int{added[0].ID}},
	}); err != nil {
		t.Fatal(err)
	}
	// Add a progress note to the first task.
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: added[0].ID, Status: taskpkg.TaskOpen, Notes: "started it"}}); err != nil {
		t.Fatal(err)
	}

	out := taskReminderFull(store)
	for _, want := range []string{"Task list:", "first", "[high]", "depends_on", "note: started it"} {
		if !strings.Contains(out, want) {
			t.Errorf("reminder missing %q:\n%s", want, out)
		}
	}
}

func TestS5Cov_FormatCurrentTaskSteering(t *testing.T) {
	t.Parallel()
	out := sysmsg.FormatCurrentTaskSteering(taskpkg.Task{ID: 7, Description: "title", Prompt: "  instructions  "}, true)
	for _, want := range []string{`id="7"`, "<TITLE>title</TITLE>", "<INSTRUCTIONS>", "instructions"} {
		if !strings.Contains(out, want) {
			t.Errorf("steering missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "task_list") {
		t.Errorf("steering should not instruct a task_list update:\n%s", out)
	}
}

func TestSummarizeTaskPromptKeepsRunesWhole(t *testing.T) {
	t.Parallel()
	got := summarizeTaskPrompt("a" + strings.Repeat("世", 100))
	if !utf8.ValidString(got) {
		t.Fatalf("summarizeTaskPrompt split a rune: %q", got)
	}
}

func TestTaskWorkflow_AgentDefinitionWithTasks(t *testing.T) {
	t.Parallel()
	// Parse a coordinator-like agent definition.
	input := []byte("---\nname: test-coord\ndescription: \"Test coordinator\"\nmodel: inherit\ntools: [read_file, delegate]\ntasks:\n  - title: Inventory\n    prompt: \"List files\"\n    reasoning_effort: low\n  - title: Plan\n    prompt: \"Analyze task\"\n    reasoning_effort: xhigh\n  - title: Delegate\n    prompt: \"Delegate work\"\n    reasoning_effort: low\n---\n\nYou coordinate.\n")

	agent, err := plugin.ParseAgent(input, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(agent.Tasks) != 3 {
		t.Fatalf("expected 3 tasks, got %d", len(agent.Tasks))
	}

	// Populate a store from the parsed tasks.
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "agent-def-test")
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}

	if err := store.PopulateFromTemplates(agent.Tasks, nil); err != nil {
		t.Fatal(err)
	}
	current, ok := store.CurrentInProgress()
	if !ok {
		t.Fatal("expected in_progress task")
	}
	if current.Description != "Inventory" || current.ReasoningEffort != "low" {
		t.Errorf("unexpected current: %+v", current)
	}
}

func TestTaskWorkflow_ImplementerGetsOwnTasks(t *testing.T) {
	t.Parallel()
	// When a coordinator spawns an implementer, the implementer must get
	// its own task list, not the coordinator's.
	agents := coordinatorWorkflowPublicAgentsForTest(t)

	implAgent := agents["implementer"]
	coordAgent := agents["coordinator"]

	// Both agents should have tasks defined
	if len(implAgent.Tasks) == 0 {
		t.Fatal("implementer agent has no default tasks")
	}
	if len(coordAgent.Tasks) == 0 {
		t.Fatal("coordinator agent has no default tasks")
	}

	// Implementer should have "insert: parent_tasks" placeholder
	hasInsert := false
	for _, tt := range implAgent.Tasks {
		if tt.Insert == "parent_tasks" {
			hasInsert = true
			break
		}
	}
	if !hasInsert {
		t.Fatal("implementer tasks should have an 'insert: parent_tasks' placeholder")
	}

	// Populate a store with implementer tasks
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "impl-tasks-test")
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if err := store.PopulateFromTemplates(implAgent.Tasks, nil); err != nil {
		t.Fatal(err)
	}
	checkTasksMatchTemplates(t, store.View(), implAgent.Tasks)
}

// checkTasksMatchTemplates fails unless tasks are exactly the role's own task
// templates, in order.
func checkTasksMatchTemplates(t *testing.T, tasks []taskpkg.Task, templates []taskpkg.TaskTemplate) {
	t.Helper()
	if len(tasks) != len(templates) {
		t.Fatalf("got %d tasks, want the role's %d", len(tasks), len(templates))
	}
	for i, tt := range templates {
		if tasks[i].Description != tt.Title || tasks[i].Prompt != tt.Prompt {
			t.Errorf("task %d = %q, want the role's own %q", i, tasks[i].Description, tt.Title)
		}
	}
}

// Every role that takes a caller's task list keeps at least one step of its own
// after the caller's tasks replace the placeholder, so a detailed brief never
// removes the role's closing check.
func TestTaskWorkflow_CallerTasksKeepRoleClosingStep(t *testing.T) {
	t.Parallel()
	caller := []taskpkg.TaskTemplate{{Title: "caller-task", Prompt: "caller-prompt"}}
	for name, agent := range coordinatorWorkflowPublicAgentsForTest(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			takesCallerTasks := slices.ContainsFunc(agent.Tasks, func(tt taskpkg.TaskTemplate) bool { return tt.Insert == "parent_tasks" })
			got := taskpkg.ExpandParentTasks(agent.Tasks, caller)
			if takesCallerTasks && got[len(got)-1] == caller[0] {
				t.Error("caller's task list replaced the role's closing step")
			}
		})
	}
}

func TestTaskWorkflow_ParentTasksNotClobberedByNewSession(t *testing.T) {
	t.Parallel()
	// The child must wait for spawn to supply parent tasks before expanding its role.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName:      "implementer",
		NonInteractive: true,
		StateDir:       dir,
		spawn:          spawnConfig{parentSessionID: "parent-coord-123"}, // marks this as a subagent
	})))

	store := sess.getOrCreateTaskStore()
	tasks := store.View()

	// Subagent session should NOT have tasks pre-populated.
	// spawnAgent will populate them with parentTasks.
	if len(tasks) > 0 {
		var names []string
		for _, task := range tasks {
			names = append(names, task.Description)
		}
		t.Errorf("subagent session should not have pre-populated tasks (spawnAgent does this), got: %v", names)
	}
}

func TestTaskWorkflow_RootSessionPopulatesTasks(t *testing.T) {
	t.Parallel()
	// Root sessions (no parent) should still get tasks from NewSession.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName:      "coordinator",
		NonInteractive: true,
		StateDir:       dir,
	})))

	store := sess.getOrCreateTaskStore()
	tasks := store.View()

	if len(tasks) == 0 {
		t.Fatal("root session should have tasks populated")
	}
	checkTasksMatchTemplates(t, tasks, coordinatorWorkflowAgentForTest(t, "coordinator").Tasks)
}

func TestTaskWorkflow_OneShotRunWithAskResponderPopulatesTasks(t *testing.T) {
	t.Parallel()
	// `evener run --ask-responder` attaches a responder (ask_user is
	// registered) but is still a one-shot, non-interactive session, so the
	// agent's default tasks must be populated exactly as they are for the
	// same run without a responder.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName:            "coordinator",
		NonInteractive:       true,
		AskResponderAttached: true,
		TurnEndsProcess:      true,
		StateDir:             dir,
	})))

	tasks := sess.getOrCreateTaskStore().View()
	if len(tasks) == 0 {
		t.Fatal("one-shot run with an ask responder should have tasks populated")
	}
	checkTasksMatchTemplates(t, tasks, coordinatorWorkflowAgentForTest(t, "coordinator").Tasks)
}

func TestTaskWorkflow_DefaultRootSessionDoesNotPopulateTasks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{
		AgentName:      "default",
		NonInteractive: true,
		StateDir:       dir,
	}))

	if tasks := sess.getOrCreateTaskStore().View(); len(tasks) != 0 {
		t.Fatalf("default root session should not auto-populate tasks, got %#v", tasks)
	}
}

func TestTaskWorkflow_NewSessionPopulatesCorrectTasks(t *testing.T) {
	t.Parallel()
	// Simulates what happens when spawnAgent creates a subagent with
	// AgentName="implementer" and NonInteractive=true. The task store
	// should get implementer tasks, not coordinator tasks.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName:      "implementer",
		NonInteractive: true,
		StateDir:       dir,
	})))

	store := sess.getOrCreateTaskStore()
	tasks := store.View()

	if len(tasks) == 0 {
		t.Fatal("no tasks populated for implementer session")
	}

	checkTasksMatchTemplates(t, tasks, coordinatorWorkflowAgentForTest(t, "implementer").Tasks)
}

func TestSharedTaskStore_ChildUsesParentStore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, _ := agenttest.OpenAIClient()

	// Create parent session and populate its task store.
	parentSess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))

	parentStore := parentSess.getOrCreateTaskStore()
	if _, err := parentStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Shared task", Prompt: "Do shared work"},
	}); err != nil {
		t.Fatal(err)
	}

	// Create child session with a shared task store pointing to parent's store.
	childSess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{
		spawn: spawnConfig{sharedTaskStore: parentStore},
	}))

	childStore := childSess.getOrCreateTaskStore()

	// Child should see parent's tasks.
	childTasks := childStore.View()
	if len(childTasks) != 1 {
		t.Fatalf("child expected 1 task from parent, got %d", len(childTasks))
	}
	if childTasks[0].Description != "Shared task" {
		t.Fatalf("child task description: got %q, want %q", childTasks[0].Description, "Shared task")
	}

	// Child adds a task — parent should see it too.
	if _, err := childStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Child task", Prompt: "Child work"},
	}); err != nil {
		t.Fatal(err)
	}

	parentTasks := parentStore.View()
	if len(parentTasks) != 2 {
		t.Fatalf("parent expected 2 tasks after child append, got %d", len(parentTasks))
	}
}

func TestSharedTaskStore_ShareTasksWithChildrenConfig(t *testing.T) {
	t.Parallel()
	parentSess := newSession(t, withProfile(NewOpenAIProfile("test")), withDir(t.TempDir()), withConfig(SessionConfig{
		ShareTasksWithChildren: true,
	}))

	// Populate parent task store.
	parentStore := parentSess.getOrCreateTaskStore()
	if _, err := parentStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Shared via config", Prompt: "Work"},
	}); err != nil {
		t.Fatal(err)
	}

	// Exercise the actual propagation path of the stable create. A
	// re-implementation of the if-statement here would not catch a condition
	// inversion in the SUT.
	prepared := prepareStableChild(t, parentSess, delegateArgs{Task: "child task"})

	// The child's spawn config must carry the parent's store — not a copy, not nil.
	// This assertion fails if the sharing condition is ever inverted.
	if got := prepared.sub.sess.cfg.spawn.sharedTaskStore; got != parentStore {
		t.Fatalf("child cfg.spawn.sharedTaskStore = %v, want parent's store (%v)", got, parentStore)
	}

	// Cross-check via behaviour: the child's task-store view must contain the shared task.
	childTasks := prepared.sub.sess.getOrCreateTaskStore().View()
	if len(childTasks) != 1 || childTasks[0].Description != "Shared via config" {
		t.Fatalf("child should see parent task via ShareTasksWithChildren, got: %v", childTasks)
	}
}

func TestSharedTaskStore_IsolatedByDefault(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, _ := agenttest.OpenAIClient()

	// Parent with tasks.
	parentSess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))

	parentStore := parentSess.getOrCreateTaskStore()
	if _, err := parentStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Parent task", Prompt: "Parent work"},
	}); err != nil {
		t.Fatal(err)
	}

	// Child WITHOUT SharedTaskStore — should have its own empty store.
	childSess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))

	childStore := childSess.getOrCreateTaskStore()
	childTasks := childStore.View()
	if len(childTasks) != 0 {
		t.Fatalf("child expected 0 tasks (isolated), got %d", len(childTasks))
	}
}
