package hooks_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestMain(m *testing.M) {
	sessiontest.Main(m)
}

type hookSession struct {
	*agent.Session
	model   *agenttest.FakeAdapter
	warning <-chan string
}

func newHookSession(t *testing.T, event, command string, steps ...func(llm.Request) llm.Response) hookSession {
	t.Helper()
	pluginDir := testfs.CanonicalTempDir(t)
	testfs.WriteFile(t, filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), `{"name":"hook-turn-plugin","version":"1.0.0"}`)
	hooks := fmt.Sprintf(`{"hooks":{%q:[{"matcher":"*","hooks":[{"type":"command","command":%q}]}]}}`, event, command)
	testfs.WriteFile(t, filepath.Join(pluginDir, "hooks", "hooks.json"), hooks)

	dir := t.TempDir()
	client, model := agenttest.OpenAIClient(steps...)
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), agenttest.RegisterSessionNamer(client))
	s, err := agent.NewSession(client, profile, execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{
		StateDir:   dir,
		PluginDirs: []string{pluginDir},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Each session runs one command hook. Keep draining through shutdown even
	// when the test only needs its first warning or its persisted turn.
	warning := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for event := range s.Events() {
			data, ok := event.Data.(events.WarningData)
			if event.Kind == events.EventWarning && ok && data.Source == string(diagnostic.SourceHook) {
				warning <- data.Message
				break
			}
		}
		for range s.Events() {
		}
	}()
	t.Cleanup(func() {
		s.Close()
		testwait.Receive(t, "session event drain", done)
	})
	return hookSession{Session: s, model: model, warning: warning}
}

func turnContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func (s hookSession) prompt(t *testing.T, input string) string {
	t.Helper()
	text, err := s.ProcessInput(turnContext(t), input, nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	return text
}

func (s hookSession) requireWarning(t *testing.T, reason string) {
	t.Helper()
	got := testwait.Receive(t, "hook warning", s.warning)
	if got == "" || !strings.Contains(got, reason) {
		t.Fatalf("hook warning = %q, want nonempty warning containing %q", got, reason)
	}
}

func (s hookSession) closeAndCheckRequests(t *testing.T, want int) {
	t.Helper()
	s.Close()
	if got := len(s.model.Requests()); got != want {
		t.Fatalf("model requests = %d, want %d", got, want)
	}
}

func (s hookSession) completedTurn(t *testing.T) schema.Turn {
	t.Helper()
	path := s.TranscriptPath()
	s.Close()
	data, err := transcriptview.ReadTranscriptFull(t.Context(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	var hooks []schema.Turn
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnHookCompleted {
			hooks = append(hooks, entry.Turn)
		}
	}
	if len(hooks) != 1 {
		t.Fatalf("HOOK_COMPLETED entries: got %d, want 1", len(hooks))
	}
	if hooks[0].Hook == nil {
		t.Fatal("HOOK_COMPLETED entry carries no Hook detail")
	}
	return hooks[0]
}

// Startup completions are buffered during construction and must survive reload.
func TestHookEndPersistsHookCompletedTurn(t *testing.T) {
	t.Parallel()
	s := newHookSession(t, "SessionStart", "exit 0")
	got := s.completedTurn(t)
	if got.Hook.ExitCode != 0 || got.Hook.Event != "SessionStart" || got.Hook.PluginName != "hook-turn-plugin" {
		t.Errorf("unexpected startup hook detail: %+v", got.Hook)
	}
	// Renderers that only read turn text still need the announcement.
	if got.Message.Text() == "" {
		t.Error("HOOK_COMPLETED turn has empty text")
	}
}

func TestNonZeroHookExitIsPersistedVerbatim(t *testing.T) {
	t.Parallel()
	s := newHookSession(t, "SessionStart", "exit 3")
	if got := s.completedTurn(t).Hook; got.ExitCode != 3 {
		t.Fatalf("Hook = %+v, want ExitCode 3", got)
	}
}

func TestSessionStart_ContinueFalseSkipsTheFirstTurn(t *testing.T) {
	t.Parallel()
	s := newHookSession(t, "SessionStart", `printf '%s' '{"continue":false,"stopReason":"startup-stop"}'`)
	s.prompt(t, "first prompt")
	s.requireWarning(t, "startup-stop")
	s.closeAndCheckRequests(t, 0)
}

// A notification must drain real hook context without consuming the stop
// reserved for the first user turn.
func TestSessionStart_ContinueFalseSurvivesANotificationTurn(t *testing.T) {
	t.Parallel()
	cmd := `printf '%s' '{"continue":false,"stopReason":"startup-stop","hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"notification-marker"}}'`
	s := newHookSession(t, "SessionStart", cmd, func(llm.Request) llm.Response {
		return agenttest.FinalResponse("notification turn answered")
	})
	ctx := turnContext(t)
	s.requireWarning(t, "startup-stop")
	if _, err := s.ProcessInputKind(ctx, "", nil, agent.EntryNotification); err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	requests := s.model.Requests()
	if len(requests) != 1 || !agenttest.RequestContainsUserMarker(requests[0], "notification-marker") {
		t.Fatalf("want one notification request containing hook context, got %d requests", len(requests))
	}
	text, err := s.ProcessInput(ctx, "first prompt", nil)
	if err != nil {
		t.Fatalf("user turn: %v", err)
	}
	if text != "" {
		t.Fatalf("user turn delivered %q, want nothing", text)
	}
	s.closeAndCheckRequests(t, 1)
}

// Mid-session completions write directly to the open transcript.
func TestMidSessionHookPersistsHookCompletedTurn(t *testing.T) {
	t.Parallel()
	s := newHookSession(t, "UserPromptSubmit", "exit 5", func(llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	s.prompt(t, "hi")
	if got := s.completedTurn(t).Hook; got.ExitCode != 5 || got.Event != "UserPromptSubmit" {
		t.Fatalf("Hook = %+v, want UserPromptSubmit with ExitCode 5", got)
	}
}

func TestUserPromptSubmit_ContinueFalseSkipsTheModelCall(t *testing.T) {
	t.Parallel()
	s := newHookSession(t, "UserPromptSubmit", `printf '%s' '{"continue":false,"stopReason":"prompt-stop"}'`)
	s.prompt(t, "a prompt the hook refuses")
	s.requireWarning(t, "prompt-stop")
	s.closeAndCheckRequests(t, 0)
}

// Goal continuations bypass UserPromptSubmit, so the veto must end the input.
func TestUserPromptSubmit_ContinueFalseEndsTheInputUnderAnActiveGoal(t *testing.T) {
	t.Parallel()
	cmd := `printf '%s' '{"continue":false,"stopReason":"prompt-stop"}'`
	s := newHookSession(t, "UserPromptSubmit", cmd, func(llm.Request) llm.Response {
		return agenttest.FinalResponse("a goal continuation reached the model")
	})
	if _, err := s.SetGoal(t.Context(), "ship the goal"); err != nil {
		t.Fatal(err)
	}
	if status, _, ok := s.GoalStatus(); !ok || status != "active" {
		t.Fatalf("goal status = %q, present = %v", status, ok)
	}
	s.prompt(t, "the stopped prompt")
	s.requireWarning(t, "prompt-stop")
	s.closeAndCheckRequests(t, 0)
}

func TestPostToolUseFailure_ContinueFalseEndsTheTurn(t *testing.T) {
	t.Parallel()
	cmd := `printf '%s' '{"continue":false,"stopReason":"failure-stop"}'`
	s := newHookSession(t, "PostToolUseFailure", cmd, func(llm.Request) llm.Response {
		// A missing file fails during execution. An unknown tool would be
		// rejected before either tool hook runs.
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "fail-0",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"path":"/nonexistent/continue-false-probe"}`),
			Type:      "function",
		})
	})
	s.prompt(t, "run a failing tool")
	s.requireWarning(t, "failure-stop")
	s.closeAndCheckRequests(t, 1)
}

func TestPostToolUse_ContinueFalseWithNoReasonStillEndsTheTurn(t *testing.T) {
	t.Parallel()
	s := newHookSession(t, "PostToolUse", `printf '%s' '{"continue":false}'`, func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "shell-0",
			Name:      "exec_command",
			Arguments: json.RawMessage(`{"command":"echo ok","description":"batch test"}`),
			Type:      "function",
		})
	})
	s.prompt(t, "run a tool")
	s.requireWarning(t, "")
	s.closeAndCheckRequests(t, 1)
}

func TestStop_ContinueFalseEndsTheTurnWithItsReason(t *testing.T) {
	t.Parallel()
	cmd := `printf '%s' '{"continue":false,"stopReason":"reply-veto"}'`
	s := newHookSession(t, "Stop", cmd, func(llm.Request) llm.Response {
		return agenttest.CommunicateResponse(true, "the hook will veto this reply")
	})
	text := s.prompt(t, "answer me")
	s.requireWarning(t, "reply-veto")
	s.closeAndCheckRequests(t, 1)
	if text != "reply-veto" {
		t.Errorf("delivered text = %q, want the hook's stopReason", text)
	}
}
