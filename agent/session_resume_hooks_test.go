package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestUnstartedSessionRetiresAndRestoresStartupContext(t *testing.T) {
	for _, mode := range []string{"resident", "restart"} {
		t.Run(mode, func(t *testing.T) {
			pluginDir, stateDir, workDir := makePluginDir(t, "bootstrap"), t.TempDir(), t.TempDir()
			writeFile(t, pluginDir, ".claude-plugin/plugin.json", `{
				"name":"bootstrap",
				"hooks":{"SessionStart":[{"matcher":"startup|clear|compact","hooks":[
					{"type":"command","command":"echo BOOT_A"},
					{"type":"command","command":"echo BOOT_B"}
				]},{"matcher":"startup|resume","hooks":[{"type":"command","command":"echo BOTH_EVENTS"}]}]}
			}`)
			client := llm.NewClient()
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
				return agenttest.FinalResponse("done")
			})
			client.Register(adapter)
			profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
			s, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{StateDir: stateDir, PluginDirs: []string{pluginDir}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			collect := drainEvents(s)
			if s.State() != SessionIdle || s.queueDepth() != 0 || adapter.cursor() != 0 {
				t.Fatal("startup context started work before a prompt")
			}
			clk := agenttest.NewFakeClockAt(time.Unix(12345, 0))
			c, err := NewRetirementController(time.Hour, clk)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.AttachRoot(s); err != nil {
				t.Fatal(err)
			}
			settleRetirement(c)
			clk.Advance(2 * time.Hour)
			claim, snap, err := c.TryClaim(false)
			if err != nil || claim == nil {
				t.Errorf("idle retirement: %v %+v", err, snap)
			} else if err := c.Abort(claim, ""); err != nil {
				t.Fatal(err)
			}
			want := []string{"BOOT_A", "BOOT_B", "BOTH_EVENTS"}
			bothCount := 1
			if mode == "restart" {
				if n := closeAndCountSessionStartHooks(t, s, collect); n != 3 {
					t.Fatalf("startup hooks=%d", n)
				}
				meta, err := schema.LoadSessionMeta(stateDir, s.ID())
				if err != nil || meta.TurnCount != 0 {
					t.Fatalf("zero-turn metadata: turns=%d err=%v", meta.TurnCount, err)
				}
				s, err = RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(workDir), meta, RestoreSessionConfig{StateDir: stateDir})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(s.Close)
				collect = drainEvents(s)
				want = append(want, "BOTH_EVENTS")
				bothCount++
			}
			if turns, responses := s.conversationSignals(); turns != 0 || responses != 0 || s.Meta().TurnCount != 0 || len(adapter.Requests()) != 0 {
				t.Fatalf("before first prompt: history=%d responses=%d metadata=%d requests=%d", turns, responses, s.Meta().TurnCount, len(adapter.Requests()))
			}
			if _, err := s.ProcessInput(t.Context(), "FIRST_PROMPT", nil); err != nil {
				t.Fatal(err)
			}
			requests := adapter.Requests()
			if len(requests) != 1 {
				t.Fatalf("model requests=%d", len(requests))
			}
			text := requestText(requests[0])
			for marker, count := range map[string]int{"BOOT_A": 1, "BOOT_B": 1, "BOTH_EVENTS": bothCount} {
				if n := strings.Count(text, marker); n != count {
					t.Fatalf("first request has %d copies of %s", n, marker)
				}
			}
			requireRequestContainsInOrder(t, requests[0], append(want, "FIRST_PROMPT")...)
			if mode == "restart" && closeAndCountSessionStartHooks(t, s, collect) != 1 {
				t.Fatal("expected one resume hook dispatch")
			}
		})
	}
}

func TestStartupContextWaitsForInputWithoutWritableTranscript(t *testing.T) {
	pluginDir := writePluginHooks(t, "startup-context", `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo BOOT_MARKER"}]}]}}`)
	s := newSession(t, withConfig(SessionConfig{PluginDirs: []string{pluginDir}}))
	drainEvents(s)
	if queued := s.SteeringQueueSnapshot(); len(queued) != 1 || !strings.Contains(queued[0].Text, "BOOT_MARKER") {
		t.Fatalf("startup without writer: %+v", queued)
	}
	if err := s.Steer("REAL_INPUT"); err != nil {
		t.Fatal(err)
	}
	failSessionTranscript(t, s)
	s.persistStartupHookContext()
	if len(s.pendingTranscriptWarnings) == 0 {
		t.Fatal("missing startup write failure diagnostic")
	}
	if queued := s.SteeringQueueSnapshot(); len(queued) != 2 || !strings.Contains(queued[0].Text, "BOOT_MARKER") || queued[1].Text != "REAL_INPUT" {
		t.Fatalf("queued after failed write: %+v", queued)
	}
	for _, turn := range s.delegateModelHistorySnapshot() {
		if turn.SteeringKind == events.SteeringKindHookContext {
			t.Fatal("unrecorded startup context entered model history")
		}
	}
	if blockers := s.retirementInputBlockers(); len(blockers) != 1 || blockers[0].Category != "input" {
		t.Fatalf("failed write blockers = %+v", blockers)
	}
}

func newResumeHookPluginDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "resume-hook-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir plugin dir: %v", err)
	}
	manifest := `{
  "name": "resume-hook-plugin",
  "version": "0.0.1",
  "hooks": {
    "SessionStart": [
      {
        "matcher": "resume",
        "hooks": [
          {
            "type": "command",
            "command": "printf '{\"systemMessage\":\"RESUME_HOOK_USER_MESSAGE\",\"hookSpecificOutput\":{\"additionalContext\":\"RESUME_HOOK_CONTEXT\"}}\\n'",
            "timeout": 5
          }
        ]
      }
    ]
  }
}`
	metaDir := filepath.Join(pluginDir, ".claude-plugin")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir plugin metadata dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write plugin manifest: %v", err)
	}
	return pluginDir
}

func restoredSessionWithResumeHook(t *testing.T, adapter *fakeAdapter) *Session {
	t.Helper()
	stateDir := t.TempDir()
	meta := schema.SessionMeta{
		ID:        "01KRESUMEHOOKTEST0000000000",
		ProfileID: "test",
		Model:     "gpt-5.2",
		Config: schema.ConfigSnapshot{
			PluginDirs: []string{newResumeHookPluginDir(t)},
		},
		TurnCount: 1,
	}
	transcripttest.SeedTranscript(t, stateDir, meta,
		schema.NewTurn(schema.TurnUserInput, llm.User("prior user task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("prior assistant answer")),
	)
	client := llm.NewClient()
	client.Register(adapter)
	return restoreSession(
		t,
		stateDir,
		meta,
		withRestoreClient(client),
		withRestoreProfile(withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))),
		withRestoreEnv(execenv.NewLocalExecutionEnvironment(t.TempDir())),
	)
}

func closeAndCountSessionStartHooks(t *testing.T, sess *Session, collect func() []events.SessionEvent) int {
	t.Helper()
	sess.Close()
	return countHookStarts(collect(), plugin.HookSessionStart)
}

func TestRestoreSessionDefersResumeSessionStartHooksUntilUserInput(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		requireRequestContainsInOrder(t, req,
			"prior user task",
			"prior assistant answer",
			"RESUME_HOOK_CONTEXT",
			"current user task",
		)
		return agenttest.FinalResponse("done")
	})
	sess := restoredSessionWithResumeHook(t, adapter)
	collect := drainEvents(sess)

	preHistory := sessionHistoryText(sess)
	if strings.Contains(preHistory, "RESUME_HOOK_CONTEXT") || strings.Contains(preHistory, "RESUME_HOOK_USER_MESSAGE") {
		t.Fatalf("resume hook output was injected during restore; history:\n%s", preHistory)
	}

	// These tests assert resume-hook drain ordering, not ProcessInput latency. A
	// fixed wall-clock deadline here flaked under concurrent test-suite load,
	// where scheduling delays (not a hang) could exceed a few seconds. t.Context()
	// is the real deadline, so a genuine hang still fails the run.
	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "current user task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("adapter requests = %d, want 1", got)
	}
	if got := closeAndCountSessionStartHooks(t, sess, collect); got != 1 {
		t.Fatalf("SessionStart hook starts after first user input = %d, want 1", got)
	}
}

func TestRestoreSessionNotificationDoesNotDrainResumeSessionStartHooks(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		text := requestText(req)
		if strings.Contains(text, "RESUME_HOOK_CONTEXT") || strings.Contains(text, "RESUME_HOOK_USER_MESSAGE") {
			t.Fatalf("notification request drained resume hooks; text:\n%s", text)
		}
		if !strings.Contains(text, "notification steering without resume hooks") {
			t.Fatalf("notification request missing steering text; text:\n%s", text)
		}
		return agenttest.FinalResponse("notification done")
	}, func(req llm.Request) llm.Response {
		requireRequestContainsInOrder(t, req, "RESUME_HOOK_CONTEXT", "first real user")
		return agenttest.FinalResponse("user done")
	})
	sess := restoredSessionWithResumeHook(t, adapter)
	collect := drainEvents(sess)
	sess.Steer("notification steering without resume hooks")

	// These tests assert resume-hook drain ordering, not ProcessInput latency. A
	// fixed wall-clock deadline here flaked under concurrent test-suite load,
	// where scheduling delays (not a hang) could exceed a few seconds. t.Context()
	// is the real deadline, so a genuine hang still fails the run.
	ctx := t.Context()
	if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("adapter requests after notification = %d, want 1", got)
	}
	if _, err := sess.ProcessInput(ctx, "first real user", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("adapter requests after user = %d, want 2", got)
	}
	if got := closeAndCountSessionStartHooks(t, sess, collect); got != 1 {
		t.Fatalf("SessionStart hook starts after notification plus user input = %d, want 1", got)
	}
}

func TestRestoreSessionStartHooksDrainOnlyOnce(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		requireRequestContainsInOrder(t, req, "RESUME_HOOK_CONTEXT", "first user")
		return agenttest.FinalResponse("first done")
	}, func(req llm.Request) llm.Response {
		text := requestText(req)
		if strings.Count(text, "RESUME_HOOK_CONTEXT") != 1 {
			t.Fatalf("resume hook context count across second request = %d, want 1; text:\n%s", strings.Count(text, "RESUME_HOOK_CONTEXT"), text)
		}
		if !strings.Contains(text, "second user") {
			t.Fatalf("second request missing second user prompt; text:\n%s", text)
		}
		return agenttest.FinalResponse("second done")
	})
	sess := restoredSessionWithResumeHook(t, adapter)
	collect := drainEvents(sess)

	// These tests assert resume-hook drain ordering, not ProcessInput latency. A
	// fixed wall-clock deadline here flaked under concurrent test-suite load,
	// where scheduling delays (not a hang) could exceed a few seconds. t.Context()
	// is the real deadline, so a genuine hang still fails the run.
	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "first user", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	if _, err := sess.ProcessInput(ctx, "second user", nil); err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}
	if got := closeAndCountSessionStartHooks(t, sess, collect); got != 1 {
		t.Fatalf("SessionStart hook starts across two user inputs = %d, want 1", got)
	}
}

func TestRestoreSessionMaxTurnsRejectedUserInputKeepsPendingResumeHooks(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		text := requestText(req)
		if strings.Contains(text, "rejected by max turns") {
			t.Fatalf("MaxTurns-rejected prompt leaked into accepted request; text:\n%s", text)
		}
		requireRequestContainsInOrder(t, req,
			"prior user task",
			"prior assistant answer",
			"RESUME_HOOK_CONTEXT",
			"accepted after max turns",
		)
		return agenttest.FinalResponse("done")
	})
	sess := restoredSessionWithResumeHook(t, adapter)
	collect := drainEvents(sess)

	sess.mu.Lock()
	sess.cfg.MaxTurns = 1
	sess.turns = 1
	sess.mu.Unlock()

	// These tests assert resume-hook drain ordering, not ProcessInput latency. A
	// fixed wall-clock deadline here flaked under concurrent test-suite load,
	// where scheduling delays (not a hang) could exceed a few seconds. t.Context()
	// is the real deadline, so a genuine hang still fails the run.
	ctx := t.Context()
	_, err := sess.ProcessInput(ctx, "rejected by max turns", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 1, false)
	if got := len(adapter.Requests()); got != 0 {
		t.Fatalf("adapter requests after MaxTurns rejection = %d, want 0", got)
	}
	rejectedHistory := sessionHistoryText(sess)
	if strings.Contains(rejectedHistory, "RESUME_HOOK_CONTEXT") || strings.Contains(rejectedHistory, "rejected by max turns") {
		t.Fatalf("MaxTurns-rejected input consumed resume hooks or appended prompt; history:\n%s", rejectedHistory)
	}

	sess.mu.Lock()
	sess.cfg.MaxTurns = 0
	sess.mu.Unlock()

	if _, err := sess.ProcessInput(ctx, "accepted after max turns", nil); err != nil {
		t.Fatalf("accepted ProcessInput: %v", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("adapter requests after accepted input = %d, want 1", got)
	}
	if got := closeAndCountSessionStartHooks(t, sess, collect); got != 1 {
		t.Fatalf("SessionStart hook starts after MaxTurns rejection plus accepted input = %d, want 1", got)
	}
}

func TestRestoreSessionRejectedUserInputKeepsPendingResumeHooks(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		requireRequestContainsInOrder(t, req, "RESUME_HOOK_CONTEXT", "accepted user")
		return agenttest.FinalResponse("done")
	})
	sess := restoredSessionWithResumeHook(t, adapter)
	collect := drainEvents(sess)

	if err := sess.Enqueue(context.Background(), ""); err == nil {
		t.Fatal("empty enqueue succeeded, want rejection")
	}
	// These tests assert resume-hook drain ordering, not ProcessInput latency. A
	// fixed wall-clock deadline here flaked under concurrent test-suite load,
	// where scheduling delays (not a hang) could exceed a few seconds. t.Context()
	// is the real deadline, so a genuine hang still fails the run.
	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "accepted user", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("adapter requests = %d, want 1", got)
	}
	if got := closeAndCountSessionStartHooks(t, sess, collect); got != 1 {
		t.Fatalf("SessionStart hook starts after rejected enqueue plus accepted input = %d, want 1", got)
	}
}
