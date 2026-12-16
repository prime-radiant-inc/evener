package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func assertToolRequiresFields(t *testing.T, td llm.ToolDefinition, wantRequired ...string) {
	t.Helper()
	assertPreloadedToolDef(t, td)
	assertParamsRequireIntent(t, "preloaded "+td.Name, td.Parameters)
	props, ok := td.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("preloaded %s missing properties: %#v", td.Name, td.Parameters)
	}
	for _, field := range wantRequired {
		if _, ok := props[field]; !ok {
			t.Fatalf("preloaded %s missing property %q: %#v", td.Name, field, props)
		}
		switch req := td.Parameters["required"].(type) {
		case []string:
			if !slices.Contains(req, field) {
				t.Fatalf("preloaded %s required %v missing %q", td.Name, req, field)
			}
		case []any:
			if !slices.ContainsFunc(req, func(v any) bool { s, ok := v.(string); return ok && s == field }) {
				t.Fatalf("preloaded %s required %v missing %q", td.Name, req, field)
			}
		default:
			t.Fatalf("preloaded %s missing required list containing %q: %#v", td.Name, field, td.Parameters["required"])
		}
	}
}

func assertMemoryToolPreloadedWithScope(t *testing.T, td llm.ToolDefinition) {
	t.Helper()
	assertToolRequiresFields(t, td, "scope")
	props := td.Parameters["properties"].(map[string]any)
	scopeProp, ok := props["scope"].(map[string]any)
	if !ok {
		t.Fatalf("preloaded %s missing scope property: %#v", td.Name, props)
	}
	if got := scopeProp["enum"]; !reflect.DeepEqual(got, []any{"personal", "project"}) {
		t.Fatalf("preloaded %s scope enum = %#v, want [personal project]", td.Name, got)
	}
}

func TestInteractiveRootPreloadsMemoryAndURLToolsByDefault(t *testing.T) {
	t.Parallel()

	allMemoryAndURL := append(slices.Clone(nativeMemoryToolNames), "urls_add", "urls_remove")

	cases := []struct {
		name          string
		configure     func(t *testing.T) SessionConfig
		wantPreloaded []string
		wantDeferred  []string
		wantAbsent    []string
	}{
		{
			name: "interactive_root_memory_enabled",
			configure: func(t *testing.T) SessionConfig {
				return SessionConfig{
					StateDir:        t.TempDir(),
					MemoryStateRoot: t.TempDir(),
					MemoryProjectID: "fixture-project",
					AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
				}
			},
			wantPreloaded: allMemoryAndURL,
		},
		{
			name: "interactive_root_memory_disabled_keeps_url_tools_preloaded",
			configure: func(t *testing.T) SessionConfig {
				return SessionConfig{
					StateDir:        t.TempDir(),
					MemoryStateRoot: t.TempDir(),
					DisableMemory:   true,
					AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
				}
			},
			wantPreloaded: []string{"urls_add", "urls_remove"},
			wantAbsent:    slices.Clone(nativeMemoryToolNames),
		},
		{
			name: "interactive_root_memory_unbound_keeps_url_tools_preloaded",
			configure: func(t *testing.T) SessionConfig {
				return SessionConfig{
					StateDir:      t.TempDir(),
					AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
				}
			},
			wantPreloaded: []string{"urls_add", "urls_remove"},
			wantAbsent:    slices.Clone(nativeMemoryToolNames),
		},
		{
			name: "interactive_root_respects_denied_tool_ceiling",
			configure: func(t *testing.T) SessionConfig {
				cfg := SessionConfig{
					StateDir:        t.TempDir(),
					MemoryStateRoot: t.TempDir(),
					AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
				}
				cfg.spawn.deniedToolNames = []string{"memory_delete", "urls_remove"}
				return cfg
			},
			wantPreloaded: []string{"memory_read", "memory_write", "memory_edit", "memory_search", "urls_add"},
			wantAbsent:    []string{"memory_delete", "urls_remove"},
		},
		{
			name: "interactive_oneshot_omits_url_tools_and_keeps_memory_preloaded",
			configure: func(t *testing.T) SessionConfig {
				return SessionConfig{
					StateDir:        t.TempDir(),
					MemoryStateRoot: t.TempDir(),
					TurnEndsProcess: true,
					AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
				}
			},
			wantPreloaded: slices.Clone(nativeMemoryToolNames),
			wantAbsent:    []string{"urls_add", "urls_remove"},
		},
		{
			name: "non_interactive_root_keeps_memory_and_url_tools_deferred",
			configure: func(t *testing.T) SessionConfig {
				return SessionConfig{
					StateDir:        t.TempDir(),
					MemoryStateRoot: t.TempDir(),
					NonInteractive:  true,
					AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
				}
			},
			wantDeferred: allMemoryAndURL,
		},
		{
			name: "delegate_keeps_memory_read_and_search_deferred_without_saves_or_urls",
			configure: func(t *testing.T) SessionConfig {
				cfg := SessionConfig{
					StateDir:        t.TempDir(),
					MemoryStateRoot: t.TempDir(),
					AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
				}
				cfg.spawn.parentSessionID = "parent-session"
				cfg.spawn.depth = 1
				return cfg
			},
			wantDeferred: []string{"memory_read", "memory_search"},
			wantAbsent:   []string{"memory_write", "memory_edit", "memory_delete", "urls_add", "urls_remove"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var captured llm.Request
			c := llm.NewClient()
			c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
				captured = req
				return agenttest.FinalResponse("ok")
			}))

			cfg := tc.configure(t)
			cfg.testOnly = testConfig{skipGitSnapshot: true, noSyncJobStore: true}
			sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			defer sess.Close()

			if _, err := sess.ProcessInput(tripwireCtx(t), "check memory and url tools", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}

			byName := make(map[string]llm.ToolDefinition, len(captured.Tools))
			for _, td := range captured.Tools {
				byName[td.Name] = td
			}
			for _, name := range tc.wantPreloaded {
				td, ok := byName[name]
				if !ok {
					t.Fatalf("Turn 1 req.Tools missing preloaded tool %q", name)
				}
				switch name {
				case "urls_add":
					assertToolRequiresFields(t, td, "url")
				case "urls_remove":
					assertToolRequiresFields(t, td, "id")
				default:
					assertMemoryToolPreloadedWithScope(t, td)
				}
				if sess.isDeferredTool(name) {
					t.Errorf("isDeferredTool(%q) = true, want false", name)
				}
			}
			for _, name := range tc.wantDeferred {
				td, ok := byName[name]
				if !ok {
					t.Fatalf("Turn 1 req.Tools missing deferred tool %q", name)
				}
				assertDeferredStubDef(t, td, "")
				if !sess.isDeferredTool(name) {
					t.Errorf("isDeferredTool(%q) = false, want true", name)
				}
			}
			for _, name := range tc.wantAbsent {
				if _, ok := byName[name]; ok {
					t.Errorf("Turn 1 req.Tools unexpectedly advertised %q", name)
				}
				if sess.reg.Get(name) != nil {
					t.Errorf("registry unexpectedly registered %q", name)
				}
			}
		})
	}

	t.Run("turn1_direct_memory_read_and_urls_add_and_tool_search_and_restore", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		stateDir := t.TempDir()
		memoryRoot := t.TempDir()
		noAgents := filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
		memorySeedPage(t, memoryRoot, "memory", "fact.md", "opaque-preloaded-memory-91")

		c := llm.NewClient()
		adapter := newFakeAdapter("openai",
			func(req llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{
						ID:        "mr-1",
						Name:      "memory_read",
						Type:      "function",
						Arguments: json.RawMessage(`{"scope":"personal","file_path":"fact.md","intent":"Reading seeded personal memory"}`),
					},
					llm.ToolCallData{
						ID:        "ua-1",
						Name:      "urls_add",
						Type:      "function",
						Arguments: json.RawMessage(`{"url":"https://example.invalid/doc","label":"Doc","intent":"Adding session URL"}`),
					},
				)
			},
			func(req llm.Request) llm.Response {
				var gotMemory, gotURL bool
				for _, msg := range req.Messages {
					for _, part := range msg.Content {
						if part.ToolResult == nil || part.ToolResult.IsError {
							continue
						}
						if part.ToolResult.Name == "memory_read" && strings.Contains(part.ToolResult.Content.(string), "opaque-preloaded-memory-91") {
							gotMemory = true
						}
						if part.ToolResult.Name == "urls_add" && strings.Contains(part.ToolResult.Content.(string), "https://example.invalid/doc") {
							gotURL = true
						}
					}
				}
				if !gotMemory || !gotURL {
					t.Fatalf("expected successful Turn 1 memory_read (%v) and urls_add (%v)", gotMemory, gotURL)
				}
				return agenttest.FinalResponse("read and url ok")
			},
		)
		c.Register(adapter)

		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:        stateDir,
			MemoryStateRoot: memoryRoot,
			AgentsDocPath:   noAgents,
			testOnly:        testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if _, err := sess.ProcessInput(tripwireCtx(t), "read memory and add url directly", nil); err != nil {
			sess.Close()
			t.Fatalf("ProcessInput: %v", err)
		}

		reqs := adapter.Requests()
		if len(reqs) != 2 {
			sess.Close()
			t.Fatalf("requests = %d, want 2 (no tool_search or retry round)", len(reqs))
		}
		if !reflect.DeepEqual(reqs[0].Tools, reqs[1].Tools) {
			sess.Close()
			t.Fatal("req.Tools changed across turns")
		}
		// tool_search(names=[memory_read, urls_add]) succeeds cleanly without treating either as deferred.
		tsRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
			ID:        "ts-mem-url",
			Name:      "tool_search",
			Type:      "function",
			Arguments: json.RawMessage(`{"names":["memory_read","urls_add"],"intent":"Checking preloaded memory and url tools"}`),
		}, "")
		if tsRes.IsError {
			sess.Close()
			t.Fatalf("tool_search(names=[memory_read, urls_add]) returned error: %s", tsRes.Output)
		}
		sess.mu.Lock()
		for _, name := range allMemoryAndURL {
			if _, inDeferred := sess.cachedDeferredFullDefs[name]; inDeferred {
				sess.mu.Unlock()
				sess.Close()
				t.Fatalf("%s remained in cachedDeferredFullDefs", name)
			}
		}
		sess.mu.Unlock()
		// tool_search(query="all") omits preloaded memory and URL tools.
		tsAll := sess.execTool(tripwireCtx(t), llm.ToolCallData{
			ID:        "ts-all",
			Name:      "tool_search",
			Type:      "function",
			Arguments: json.RawMessage(`{"query":"all","intent":"Listing deferred tools"}`),
		}, "")
		if tsAll.IsError {
			sess.Close()
			t.Fatalf("tool_search(query=all) returned error: %s", tsAll.Output)
		}
		for _, name := range allMemoryAndURL {
			if strings.Contains(tsAll.Output, name) {
				sess.Close()
				t.Errorf("tool_search(query=all) listed preloaded %q as deferred:\n%s", name, tsAll.Output)
			}
		}

		sessionID := sess.ID()
		sess.Close()

		// Persisted PreloadTools stays empty (defaulting is role/mode-driven, not persisted config mutation).
		meta, err := schema.LoadSessionMeta(stateDir, sessionID)
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		if len(meta.Config.PreloadTools) != 0 {
			t.Fatalf("saved meta.Config.PreloadTools = %v, want empty", meta.Config.PreloadTools)
		}

		// Restoring an interactive memory-enabled session preserves preloaded memory and URL tools.
		var restoredReq llm.Request
		rc := llm.NewClient()
		rc.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
			restoredReq = req
			return agenttest.FinalResponse("resumed ok")
		}))
		restored, err := RestoreSessionFromMetaWithConfig(rc, withTestSessionNamer(rc, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
			StateDir:        stateDir,
			MemoryStateRoot: memoryRoot,
			AgentsDocPath:   noAgents,
			testOnly:        testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer restored.Close()
		if _, err := restored.ProcessInput(context.Background(), "turn2", nil); err != nil {
			t.Fatalf("restored ProcessInput: %v", err)
		}
		restoredByName := make(map[string]llm.ToolDefinition, len(restoredReq.Tools))
		for _, td := range restoredReq.Tools {
			restoredByName[td.Name] = td
		}
		for _, name := range allMemoryAndURL {
			td, ok := restoredByName[name]
			if !ok {
				t.Fatalf("restored req.Tools missing %q", name)
			}
			switch name {
			case "urls_add":
				assertToolRequiresFields(t, td, "url")
			case "urls_remove":
				assertToolRequiresFields(t, td, "id")
			default:
				assertMemoryToolPreloadedWithScope(t, td)
			}
		}
	})
}
