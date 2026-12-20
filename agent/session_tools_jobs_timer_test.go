package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func TestFormatJobWatch_TimerCreateTextShowsIntervalAndNote(t *testing.T) {
	t.Parallel()
	repeat := formatJobWatch(jobWatchToolResult{WatchID: "w1", Source: "self", Watching: true, RepeatSeconds: 300, Note: "PR #123"})
	if !strings.Contains(repeat, "every 300s") || !strings.Contains(repeat, "note: PR #123") || strings.Contains(repeat, "ms") {
		t.Fatalf("repeat create text = %q", repeat)
	}
	one := formatJobWatch(jobWatchToolResult{WatchID: "w2", Source: "self", Watching: true, AfterSeconds: 600})
	if !strings.Contains(one, "after 600s") {
		t.Fatalf("one-shot create text = %q", one)
	}
	progress := formatJobWatch(jobWatchToolResult{WatchID: "w3", Source: "job_1", Watching: true, ProgressIntervalMS: 300000})
	if !strings.Contains(progress, "progress_interval_ms 300000ms") {
		t.Fatalf("job progress text must be distinguishable: %q", progress)
	}
}

func TestWatchConditionSummary_Timers(t *testing.T) {
	t.Parallel()
	repeat := watchConditionSummary(&watchConfig{timer: true, timerSeconds: 300, progressIntervalMS: 300000, note: "PR #123 <x>"})
	if repeat != "repeat_seconds: 300; note: PR #123 <x>" {
		t.Fatalf("repeat summary = %q", repeat)
	}
	one := watchConditionSummary(&watchConfig{timer: true, oneShot: true, timerSeconds: 600, progressIntervalMS: 600000})
	if one != "after_seconds: 600" {
		t.Fatalf("one-shot summary = %q", one)
	}
	if got := watchConditionSummary(&watchConfig{progressIntervalMS: 1000}); got != "progress_interval_ms: 1000" {
		t.Fatalf("job progress summary changed: %q", got)
	}
	// The note is bounded where it is stored (watchMessageMaxChars), not at the
	// tighter output_match bound, so job_list agrees with formatJobWatch and with
	// the tool description's verbatim claim.
	long := strings.Repeat("n", watchMessageMaxChars-8)
	if got := watchConditionSummary(&watchConfig{timer: true, timerSeconds: 300, note: long}); got != "repeat_seconds: 300; note: "+long {
		t.Fatalf("a %d-char note was truncated in the summary: len=%d", len(long), len(got))
	}
}

// TestMarshalWatchResult_TimerFieldsSurviveConfigToToolResult crosses both hops a
// timer takes on its way to the model: watchResultFromConfig reads the config's
// seconds and drops the derived progressIntervalMS, and marshalWatchResult routes
// those seconds into after_seconds or repeat_seconds by oneShot.
func TestMarshalWatchResult_TimerFieldsSurviveConfigToToolResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		cfg                *watchConfig
		afterSeconds       int
		repeatSeconds      int
		note               string
		progressIntervalMS int
	}{
		{
			name:          "repeat timer",
			cfg:           &watchConfig{timer: true, timerSeconds: 300, progressIntervalMS: 300000, note: "n"},
			repeatSeconds: 300,
			note:          "n",
		},
		{
			name:         "one-shot timer",
			cfg:          &watchConfig{timer: true, oneShot: true, timerSeconds: 600, progressIntervalMS: 600000},
			afterSeconds: 600,
		},
		{
			name:               "job progress watch",
			cfg:                &watchConfig{progressIntervalMS: 1000},
			progressIntervalMS: 1000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			value, err := marshalWatchResult(watchResultFromConfig(tc.cfg, false), 0)
			if err != nil {
				t.Fatalf("marshalWatchResult: %v", err)
			}
			state, ok := value.(tool.StateResult)
			if !ok {
				t.Fatalf("value = %T, want tool.StateResult", value)
			}
			out, ok := state.State.(jobWatchToolResult)
			if !ok {
				t.Fatalf("state = %T, want jobWatchToolResult", state.State)
			}
			if out.AfterSeconds != tc.afterSeconds {
				t.Errorf("after_seconds = %d, want %d", out.AfterSeconds, tc.afterSeconds)
			}
			if out.RepeatSeconds != tc.repeatSeconds {
				t.Errorf("repeat_seconds = %d, want %d", out.RepeatSeconds, tc.repeatSeconds)
			}
			if out.Note != tc.note {
				t.Errorf("note = %q, want %q", out.Note, tc.note)
			}
			if out.ProgressIntervalMS != tc.progressIntervalMS {
				t.Errorf("progress_interval_ms = %d, want %d", out.ProgressIntervalMS, tc.progressIntervalMS)
			}
		})
	}
}

func TestMarshalWatchResult_EventEverySurvivesConfigToToolResult(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		watchID:      "watch_every",
		sourcePublic: "self",
		events:       []string{"communicate"},
		triggerEvery: 2,
	}
	value, err := marshalWatchResult(watchResultFromConfig(cfg, false), 0)
	if err != nil {
		t.Fatalf("marshalWatchResult: %v", err)
	}
	out, ok := value.(tool.StateResult).State.(jobWatchToolResult)
	if !ok {
		t.Fatalf("state = %T, want jobWatchToolResult", value)
	}
	if out.Every != 2 {
		t.Fatalf("every = %d, want 2", out.Every)
	}
	if got := formatJobWatch(out); !strings.Contains(got, "events: communicate every 2") {
		t.Fatalf("create text = %q, want the every echo", got)
	}
}

func TestJobWatchTool_TimerRefusedWhenTurnEndsProcess(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.cfg.TurnEndsProcess = true
	for _, tc := range []struct {
		name string
		args string
	}{
		{"after_seconds", `{"operation":"create","after_seconds":300}`},
		{"repeat_seconds", `{"operation":"create","repeat_seconds":300}`},
	} {
		res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID: "refused-" + tc.name, Name: "job_watch", Arguments: json.RawMessage(tc.args),
		})
		if !res.IsError {
			t.Fatalf("%s run-mode timer create succeeded: %+v", tc.name, res)
		}
	}
	if got := s.jobManager.watchCount(); got != 0 {
		t.Fatalf("refused timer installed %d watch(es)", got)
	}
	s.cfg.TurnEndsProcess = false
	for _, tc := range []struct {
		name       string
		args       string
		wantAfter  int
		wantRepeat int
	}{
		{"after_seconds", `{"operation":"create","after_seconds":300,"note":"x"}`, 300, 0},
		{"repeat_seconds", `{"operation":"create","repeat_seconds":300,"note":"x"}`, 0, 300},
	} {
		served := newTestSession(t)
		ok := served.reg.ExecuteCall(context.Background(), served.env, llm.ToolCallData{
			ID: "served-" + tc.name, Name: "job_watch", Arguments: json.RawMessage(tc.args),
		})
		if ok.IsError {
			t.Fatalf("served %s timer create: %+v", tc.name, ok)
		}
		state := decodeJobWatchToolState(t, ok)
		if !state.Watching || state.AfterSeconds != tc.wantAfter || state.RepeatSeconds != tc.wantRepeat {
			t.Fatalf("served %s timer state = %+v, want after=%d repeat=%d", tc.name, state, tc.wantAfter, tc.wantRepeat)
		}
	}
}

func TestJobWatchTool_OneShotDelegateTimerRefused(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.cfg.TurnEndsProcess = true
	s.cfg.spawn.parentSessionID = "parent-session"
	s.cfg.spawn.depth = 1
	if !s.reportsToParent() {
		t.Fatal("fixture is not a delegate session")
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID: "delegate-timer", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","repeat_seconds":300}`),
	})
	if !res.IsError {
		t.Fatalf("one-shot delegate timer create succeeded: %+v", res)
	}
	if got := s.jobManager.watchCount(); got != 0 {
		t.Fatalf("refused delegate timer installed %d watch(es)", got)
	}
}

func TestJobWatchTool_OneShotDelegateTimerRefusalNamesBoundSchemaHandoff(t *testing.T) {
	t.Parallel()
	profile := WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), map[string]any{"type": "string"})
	call := func(id, name, args string) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: name, Arguments: json.RawMessage(args)})
	}
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return call("timer", "job_watch", `{"operation":"create","repeat_seconds":300}`)
		},
		func(llm.Request) llm.Response {
			return call("missing-output", "submit_report", `{"content":"Check back in five minutes.","next":"send_and_end_turn"}`)
		},
		func(llm.Request) llm.Response {
			return call("final", "submit_report", `{"content":"Check back in five minutes.","next":"send_and_end_turn","output":"Check back in five minutes."}`)
		},
	)
	cfg := minimalTestSessionConfig(t)
	cfg.spawn.parentSessionID = "parent-session"
	cfg.TurnEndsProcess = true
	cfg.ResultToolName = "submit_report"
	s := newSession(t, withAdapter(adapter), withProfile(profile), withStateDir(t.TempDir()), withConfig(cfg))
	reply, err := s.ProcessInput(tripwireCtx(t), "start", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	timer := communicateToolResult(t, s, "timer")
	if !timer.IsError {
		t.Fatalf("one-shot delegate timer create succeeded: %+v", timer)
	}
	refusal := fmt.Sprint(timer.Content)
	if !strings.Contains(refusal, cfg.ResultToolName) ||
		!strings.Contains(refusal, tool.CommunicateNextSendAndEndTurn) ||
		!hasAPIToken(refusal, "content") || !hasAPIToken(refusal, "output") {
		t.Fatalf("timer refusal = %q, want configured result tool %q, next=%q, content, and output", refusal, cfg.ResultToolName, tool.CommunicateNextSendAndEndTurn)
	}
	if got := s.jobManager.watchCount(); got != 0 {
		t.Fatalf("refused timer installed %d watch(es)", got)
	}
	missing := communicateToolResult(t, s, "missing-output")
	if !missing.IsError {
		t.Fatalf("bound-schema handoff without output = %+v, want error", missing)
	}
	final := communicateToolResult(t, s, "final")
	if final.IsError || !s.communicated() {
		t.Fatalf("bound-schema handoff with output = %+v, communicated=%v", final, s.communicated())
	}
	if reply != "Check back in five minutes." {
		t.Fatalf("reply = %q, want the handed-off timing and purpose", reply)
	}
}

func TestJobWatchTool_OneShotAcceptsProgressWatch(t *testing.T) {
	t.Parallel()
	env := newHeldJobEnvironment(t.TempDir())
	s := newSession(t, withEnv(env), withStateDir(t.TempDir()), withConfig(SessionConfig{TurnEndsProcess: true}))
	t.Cleanup(env.releaseJob)
	jobID := startBackgroundShellJob(t, s, idleShellCommand)
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID: "one-shot-progress", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"` + jobID + `","progress_interval_ms":180000}`),
	})
	if res.IsError {
		t.Fatalf("one-shot progress source watch failed: %+v", res)
	}
	state := decodeJobWatchToolState(t, res)
	if !state.Watching || state.Source != jobID || state.ProgressIntervalMS != 180000 {
		t.Fatalf("one-shot progress watch state = %+v, want source=%s interval=180000", state, jobID)
	}
}

func decodeJobWatchToolState(t *testing.T, res tool.ExecResult) jobWatchToolResult {
	t.Helper()
	if len(res.ToolState) == 0 {
		t.Fatalf("job_watch result has no ToolState: %+v", res)
	}
	var state jobWatchToolResult
	if err := json.Unmarshal(res.ToolState, &state); err != nil {
		t.Fatalf("decode job_watch ToolState: %v", err)
	}
	return state
}

// TestJobWatchTool_NegativeTimerReportsTheBoundsError pins which error a
// negative time field earns. A present nonzero value is a timer create however
// far out of range it is, so the source defaults to self and the request reaches
// the bounds check; reading only positive values as timers reported the missing
// source instead, pointing the model at a field it did not get wrong.
func TestJobWatchTool_NegativeTimerReportsTheBoundsError(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{"after_seconds", `{"operation":"create","after_seconds":-5}`, "after_seconds must be between 60 and 86400"},
		{"repeat_seconds", `{"operation":"create","repeat_seconds":-1}`, "repeat_seconds must be between 60 and 3600"},
	} {
		res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID: "c_" + tc.name, Name: "job_watch", Arguments: json.RawMessage(tc.args),
		})
		if !res.IsError || !strings.Contains(res.Output, tc.want) {
			t.Errorf("%s: result = %+v, want the error %q", tc.name, res, tc.want)
		}
	}
}

// TestWatchInspectResultsCarryNote pins the structured-note contract: note
// text is free prose that may itself contain delimiter-looking text like
// "; events: [...]", which the flattened Condition grammar cannot carry
// unambiguously (RoboRev PR #954) — so list/inspect rows carry the note in
// its own field, verbatim, alongside the Condition string. Both the live
// config path and the ended-history path must carry it.
func TestWatchInspectResultsCarryNote(t *testing.T) {
	t.Parallel()
	const note = "check; events: [communicate]"
	cfg := &watchConfig{
		watchID:      "watch_a1",
		sourcePublic: "self",
		outputMatch:  "ready",
		events:       []string{"assistant.tool"},
		note:         note,
		createdAt:    time.Now(),
	}
	fromCfg := inspectResultFromWatchConfig(cfg)
	if fromCfg.Note != note {
		t.Fatalf("config inspect note = %q, want %q", fromCfg.Note, note)
	}
	fromHistory := inspectResultFromWatchHistory(watchHistoryEntry{
		id:        "watch_a1",
		source:    "self",
		condition: watchConditionSummary(cfg),
		note:      note,
		endReason: "fired",
		endedAt:   time.Now(),
	})
	if fromHistory.Note != note {
		t.Fatalf("history inspect note = %q, want %q", fromHistory.Note, note)
	}
}
