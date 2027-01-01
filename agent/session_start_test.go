package agent

import (
	"context"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func queuedSessionStart(t *testing.T, session *Session) events.SessionStartData {
	t.Helper()
	var event events.SessionEvent
	select {
	case event = <-session.Events():
	default:
		t.Fatal("missing session start")
	}
	if event.Kind != events.EventSessionStart {
		t.Fatalf("first queued event = %s, want %s", event.Kind, events.EventSessionStart)
	}
	data, ok := event.Data.(events.SessionStartData)
	if !ok {
		t.Fatalf("SessionStart payload type = %T", event.Data)
	}
	return data
}

// The caller owns Close so it can control the order of fresh and restored sessions.
func restoreForSessionStart(t *testing.T, dir string, meta schema.SessionMeta, cfg RestoreSessionConfig) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	restored, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, cfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	return restored
}

// SessionStart names the sandbox request the session started under, so a
// subagent's thread can report its own access (S15).
func TestSessionStartNamesTheSandboxRequest(t *testing.T) {
	networkOff := false
	dir := t.TempDir()
	session := newSession(t, withDir(dir), withConfig(SessionConfig{
		NonInteractive: true,
		StateDir:       dir,
		Sandbox:        "read-only",
		SandboxNet:     &networkOff,
		testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	start := queuedSessionStart(t, session)
	if start.Sandbox != "read-only" || start.SandboxNet == nil || *start.SandboxNet {
		t.Fatalf("SessionStart sandbox = %q network %v, want read-only with the network off", start.Sandbox, start.SandboxNet)
	}
}

func TestSessionStartCarriesInstalledEnvironment(t *testing.T) {
	sess := newSession(t, withStateDir(t.TempDir()))
	assertStart := func(s *Session, restored bool) {
		t.Helper()
		start := queuedSessionStart(t, s)
		if start.WorkingDir != s.currentEnv().WorkingDirectory() || start.WorkingDir == "" || start.Restored != restored {
			t.Fatalf("start %+v differs from installed environment %q", start, s.currentEnv().WorkingDirectory())
		}
	}
	assertStart(sess, false)
	meta := sess.Meta()
	stateDir := sess.StateDir()
	sess.Close()
	// Restore into a different actual environment. Persisted launch metadata
	// must not supply the seed, even when the identity belongs to a child.
	meta.IsSubagent = true
	installed := t.TempDir()
	restored := restoreForSessionStart(t, installed, meta,
		RestoreSessionConfig{StateDir: stateDir, testOnly: testConfig{skipGitSnapshot: true}})
	defer restored.Close()
	if restored.currentEnv().WorkingDirectory() != installed || installed == meta.EnvInfo.WorkingDir {
		t.Fatal("restore fixture did not install a different actual environment")
	}
	assertStart(restored, true)
}

func TestSubagentSessionStartCarriesAvailableTools(t *testing.T) {
	session := newSession(t, withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-AGENTS.md"),
		spawn:            spawnConfig{parentSessionID: "parent-session"},
	}))
	start := queuedSessionStart(t, session)

	want := session.DetailedStatus().Tools
	got := make(map[string]string, len(start.Tools))
	for _, tool := range start.Tools {
		if tool.Name == "" || tool.Source == "" {
			t.Fatalf("session start tool = %+v, want name and source", tool)
		}
		if _, dup := got[tool.Name]; dup {
			t.Fatalf("session start tool %q listed twice: %+v", tool.Name, start.Tools)
		}
		got[tool.Name] = tool.Source
		if session.coreToolNames[tool.Name] && tool.Source != "core" {
			t.Fatalf("core tool %q source = %q, want core", tool.Name, tool.Source)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("session start tools = %d, want %d: %+v", len(got), len(want), start.Tools)
	}
	for _, tool := range want {
		if got[tool.Name] != tool.Source {
			t.Fatalf("session start tool %q source = %q, want %q", tool.Name, got[tool.Name], tool.Source)
		}
	}
	if _, ok := got["update_goal"]; ok {
		t.Fatal("session start listed update_goal without a configured goal")
	}
	if _, ok := got["read_file"]; !ok {
		t.Fatal("session start missing read_file")
	}
}

func TestRestoredSubagentSessionStartCarriesRegisteredTools(t *testing.T) {
	dir := t.TempDir()
	meta := schema.SessionMeta{
		ID: "02wMz5Txv1C3Hut0M8GCeB", ProfileID: "openai", Model: "gpt-5.2",
		IsSubagent: true,
		Config:     (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
	}
	restored := restoreForSessionStart(t, dir, meta, RestoreSessionConfig{})
	t.Cleanup(restored.Close)
	start := queuedSessionStart(t, restored)
	if len(start.Tools) == 0 {
		t.Fatalf("restored subagent session start tools = %+v, want its inventory", start.Tools)
	}
}

func TestRootSessionStartOmitsToolInventory(t *testing.T) {
	session := newSession(t)
	start := queuedSessionStart(t, session)
	if start.Tools != nil {
		t.Fatalf("root session start tools = %+v, want nil; roots read the envelope", start.Tools)
	}
}

func TestRootSessionStartSeedsPostTemplateCurrentTask(t *testing.T) {
	dir := t.TempDir()
	session := newSession(t,
		withDir(dir),
		withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
			AgentName:      "coordinator",
			NonInteractive: true,
			StateDir:       dir,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		})),
	)

	start := queuedSessionStart(t, session)
	if start.CurrentWork == nil || start.CurrentWork.Tasks == nil || start.CurrentWork.Tasks.Current == nil {
		t.Fatalf("SessionStart CurrentWork = %+v, want populated current task", start.CurrentWork)
	}
	want := coordinatorWorkflowAgentForTest(t, "coordinator").Tasks[0].Title
	if got := start.CurrentWork.Tasks.Current.Description; got != want {
		t.Fatalf("SessionStart current task = %q, want the role's first task %q", got, want)
	}
	if start.TaskStoreOwnerSessionID != session.id {
		t.Fatalf("SessionStart owner = %q, want root %q", start.TaskStoreOwnerSessionID, session.id)
	}
	if start.TaskPublicationRevision == 0 {
		t.Fatal("SessionStart publication revision = 0, want new-producer revision")
	}
	if start.TaskPublicationEpoch == 0 {
		t.Fatal("SessionStart publication epoch = 0, want TaskStore incarnation")
	}
}

func TestSessionStartGoalSeedUsesStructuredMetaAndExplicitClear(t *testing.T) {
	t.Parallel()
	meta := schema.SessionMeta{
		ID:        identifier.MustNewSessionID(),
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
		Goal: &schema.GoalSnapshot{
			Objective:  "Ship structured focus state",
			Status:     "active",
			Iterations: 3,
		},
	}
	restored := restoreForSessionStart(t, t.TempDir(), meta, RestoreSessionConfig{
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	defer restored.Close()
	restoredStart := queuedSessionStart(t, restored)
	if restoredStart.CurrentWork == nil || restoredStart.CurrentWork.Goal == nil {
		t.Fatalf("restored CurrentWork = %+v, want structured goal", restoredStart.CurrentWork)
	}
	goal := restoredStart.CurrentWork.Goal
	if goal.Objective != meta.Goal.Objective || goal.Status != meta.Goal.Status || goal.Iterations != meta.Goal.Iterations {
		t.Fatalf("goal seed = %+v, want %+v", goal, meta.Goal)
	}

	fresh := newTestSession(t)
	freshStart := queuedSessionStart(t, fresh)
	if freshStart.CurrentWork == nil || freshStart.CurrentWork.Goal != nil {
		t.Fatalf("fresh CurrentWork = %+v, want present seed with explicit nil goal", freshStart.CurrentWork)
	}
}

// TestSessionEnd_EmitsOncePerInputOnEveryPath pins the emit-once rule for the
// end-of-input announcement: across every path an input can leave through, the
// stream carries exactly the expected SESSION_END reasons, and a Close after the
// input announced its end adds none.
func TestSessionEnd_EmitsOncePerInputOnEveryPath(t *testing.T) {
	t.Parallel()
	final := func(text string) func(llm.Request) llm.Response {
		return func(llm.Request) llm.Response { return agenttest.FinalResponse(text) }
	}
	blocked := make(chan struct{}) // closed by the blocking adapter when its call starts
	cases := []struct {
		name  string
		setup func(c *llm.Client) SessionConfig
		drive func(t *testing.T, s *Session)
		want  []string
	}{
		{
			name: "clean settle",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(newFakeAdapter("openai", final("done")))
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				if _, err := s.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"input_complete"},
		},
		{
			name: "two sequential inputs",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(newFakeAdapter("openai", final("one"), final("two")))
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				for _, in := range []string{"first", "second"} {
					if _, err := s.ProcessInput(tripwireCtx(t), in, nil); err != nil {
						t.Fatal(err)
					}
				}
			},
			want: []string{"input_complete", "input_complete"},
		},
		{
			name: "queued follow-up drained by the same call",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(newFakeAdapter("openai", final("one"), final("two")))
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				if err := s.Enqueue(context.Background(), "queued"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.ProcessInput(tripwireCtx(t), "first", nil); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"input_complete"},
		},
		{
			name: "empty notification is a no-op",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(&fakeAdapter{name: "openai"})
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				if _, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
					t.Fatal(err)
				}
			},
			want: nil,
		},
		{
			name: "empty notification then a queued user turn",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(newFakeAdapter("openai", final("queued reply")))
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				if err := s.Enqueue(context.Background(), "queued"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"input_complete"},
		},
		{
			name: "provider failure",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(&streamingAdapter{name: "openai", streamErr: llm.ErrorFromHTTPStatus("openai", 429, "rate limited", nil, nil)})
				policy := llm.RetryPolicy{MaxRetries: 0}
				return SessionConfig{LLMRetryPolicy: &policy}
			},
			drive: func(t *testing.T, s *Session) {
				if _, err := s.ProcessInput(tripwireCtx(t), "hi", nil); err == nil {
					t.Fatal("expected provider failure")
				}
			},
			want: []string{"turn_failed"},
		},
		{
			name: "interrupted turn",
			setup: func(c *llm.Client) SessionConfig {
				c.Register(&blockingAdapter{name: "openai", blocked: blocked})
				return SessionConfig{}
			},
			drive: func(t *testing.T, s *Session) {
				turnCtx, cancelTurn := context.WithCancel(tripwireCtx(t))
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = s.ProcessInput(turnCtx, "hello", nil)
				}()
				<-blocked
				cancelTurn()
				<-done
			},
			want: []string{"interrupted"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := llm.NewClient()
			cfg := tc.setup(c)
			s, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
			if err != nil {
				t.Fatal(err)
			}
			collect := drainEvents(s)
			tc.drive(t, s)
			s.Close()
			var got []string
			for _, ev := range collect() {
				if d, ok := ev.Data.(events.SessionEndData); ok && ev.Kind == events.EventSessionEnd {
					got = append(got, d.Reason)
				}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("session end reasons = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("session end reasons = %v, want %v", got, tc.want)
				}
			}
		})
	}
}
