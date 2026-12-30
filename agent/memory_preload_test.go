package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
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
			if _, inDeferred := sess.deferredToolDefinitionLocked(name); inDeferred {
				sess.mu.Unlock()
				sess.Close()
				t.Fatalf("%s remained a deferred tool", name)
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

// The bundled gardening-memory skill corrects pages with the memory save tools.
// A save-capable root session loads it, checks a page and edits it; a
// memory-disabled session, which cannot save memory either, must not receive it
// at all and gains no memory tools by trying.
func TestMemoryGardeningSkill(t *testing.T) {
	t.Parallel()
	t.Run("enabled", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		index := memorySeedPage(t, root, "memory", "fact.md", "opaque-garden-index-71")
		path := filepath.Join(filepath.Dir(index), "topic.txt")
		if err := os.WriteFile(path, []byte("opaque-before-72\nopaque-keep-73\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		steps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(useSkillCall("garden-1", "gardening-memory"))
			},
			func(req llm.Request) llm.Response {
				envelopes := requestSkillEnvelopes(t, req)
				if len(envelopes) != 1 || envelopes[0].Doc.Name != "gardening-memory" {
					t.Fatalf("skill delivery=%+v", envelopes)
				}
				return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": "topic.txt"})
			},
			func(req llm.Request) llm.Response {
				memoryRequireResult(t, req, "memory_read", "opaque-before-72")
				return memoryCallResponse("memory_edit", map[string]any{"scope": "personal", "file_path": "topic.txt", "edits": []any{map[string]any{"old_string": "opaque-before-72", "new_string": "opaque-after-74"}}})
			},
			func(req llm.Request) llm.Response {
				memoryRequireResult(t, req, "memory_edit", "")
				return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": "topic.txt"})
			},
			func(req llm.Request) llm.Response {
				memoryRequireResult(t, req, "memory_read", "opaque-after-74")
				return agenttest.FinalResponse("correction complete")
			},
		}
		s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root}), withSteps(steps...))
		evs, stop := captureEvents(s)
		if _, err := s.ProcessInput(context.Background(), "opaque-garden-input-75", nil); err != nil {
			t.Fatal(err)
		}
		stop()
		if names := skillActivatedEventNames(*evs); !slices.Equal(names, []string{"gardening-memory"}) {
			t.Fatalf("activations=%v", names)
		}
		entry := lifecycleInventory(s)["gardening-memory"]
		if entry.Ordinary == nil || entry.Ordinary.Route != "model_tool" || entry.Ordinary.InvocationID == "" {
			t.Fatalf("activation=%+v", entry)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != "opaque-after-74\nopaque-keep-73\n" {
			t.Fatalf("topic=%q err=%v", got, err)
		}
	})
	t.Run("memory-disabled", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		index := memorySeedPage(t, root, "memory", "fact.md", "opaque-garden-index-71")
		path := filepath.Join(filepath.Dir(index), "topic.txt")
		if err := os.WriteFile(path, []byte("opaque-before-72\nopaque-keep-73\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		steps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(useSkillCall("garden-1", "gardening-memory"))
			},
			func(req llm.Request) llm.Response {
				// The disabled session cannot follow the skill, so its body is
				// never delivered and no memory tool appears to act with.
				if envelopes := requestSkillEnvelopes(t, req); len(envelopes) != 0 {
					t.Fatalf("disabled session received %d skill envelopes", len(envelopes))
				}
				for _, def := range req.Tools {
					if strings.HasPrefix(def.Name, "memory_") {
						t.Fatalf("disabled skill gained %s", def.Name)
					}
				}
				return agenttest.FinalResponse("ordinary skill refused")
			},
		}
		s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, DisableMemory: true}), withSteps(steps...))
		evs, stop := captureEvents(s)
		if _, err := s.ProcessInput(context.Background(), "opaque-garden-input-75", nil); err != nil {
			t.Fatal(err)
		}
		stop()
		if names := skillActivatedEventNames(*evs); len(names) != 0 {
			t.Fatalf("disabled session activated %v", names)
		}
		if got := lifecycleInventory(s); len(got) != 0 {
			t.Fatalf("disabled session recorded inventory: %+v", got)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != "opaque-before-72\nopaque-keep-73\n" {
			t.Fatalf("topic=%q err=%v", got, err)
		}
	})
}

// The gardening-memory skill corrects pages with the memory save tools, so a
// session that cannot save memory (a delegate, a memory-disabled session, or a
// profile that denies a save tool) must neither see it in the model catalog nor
// activate it through use_skill. A save-capable root session keeps both.
func TestMemoryGardeningSkillGatedBySaveCapability(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		cfg                SessionConfig
		revoke             string
		loadable           bool // use_skill activates it; the catalog lists it exactly when true
		initialUnavailable bool // the construction-time autosave already has the fixed verdict
	}{
		{"enabled", SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}, "", true, false},
		{"write-revoked", SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}, "memory_write", false, false},
		{"memory-disabled", SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project", DisableMemory: true}, "", false, true},
		{"unbound", SessionConfig{StateDir: t.TempDir(), MemoryProjectID: "fixture-project"}, "", false, true},
		{"delegate", SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project", spawn: spawnConfig{parentSessionID: "parent-session", depth: 1}}, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var catalogListed, bodyDelivered bool
			steps := []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					for _, msg := range req.Messages {
						if msg.Role == llm.RoleSystem && strings.Contains(msg.Text(), "- gardening-memory: ") {
							catalogListed = true
						}
					}
					return agenttest.ToolCallResponse(useSkillCall("garden-1", "gardening-memory"))
				},
				func(req llm.Request) llm.Response {
					envelopes := requestSkillEnvelopes(t, req)
					bodyDelivered = len(envelopes) == 1 && envelopes[0].Doc.Name == "gardening-memory"
					return agenttest.FinalResponse("done")
				},
			}
			s := newSession(t, withConfig(tc.cfg), withSteps(steps...))
			// The construction-time autosave must already carry the verdict the
			// hub reads before the session's first turn.
			initial, err := schema.LoadSessionMeta(s.stateDir, s.id)
			if err != nil {
				t.Fatalf("LoadSessionMeta(initial): %v", err)
			}
			if initial.MemorySaveUnavailable != tc.initialUnavailable {
				t.Errorf("initial MemorySaveUnavailable = %t, want %t", initial.MemorySaveUnavailable, tc.initialUnavailable)
			}
			if tc.revoke != "" {
				s.reg.Remove(tc.revoke)
				refreshModelFacingCaches(s)
			}
			// The hub reads the persisted verdict, not the live predicate.
			// Save after the post-construction revocation and reload the meta
			// the hub would see.
			if err := s.saveMeta(); err != nil {
				t.Fatalf("saveMeta: %v", err)
			}
			saved, err := schema.LoadSessionMeta(s.stateDir, s.id)
			if err != nil {
				t.Fatalf("LoadSessionMeta: %v", err)
			}
			if saved.MemorySaveUnavailable != !tc.loadable {
				t.Errorf("saved MemorySaveUnavailable = %t, want %t", saved.MemorySaveUnavailable, !tc.loadable)
			}
			if got := s.Meta().MemorySaveUnavailable; got != !tc.loadable {
				t.Errorf("Meta().MemorySaveUnavailable = %t, want %t", got, !tc.loadable)
			}
			if got := s.skillAvailableToSession(gardeningMemorySkillName); got != tc.loadable {
				t.Errorf("skillAvailableToSession(%s) = %t, want %t", gardeningMemorySkillName, got, tc.loadable)
			}
			evs, stop := captureEvents(s)
			if _, err := s.ProcessInput(context.Background(), "garden", nil); err != nil {
				t.Fatal(err)
			}
			stop()
			if block := lastTurnOfKind(t, s, schema.TurnEnvironment).Message.Text(); catalogListed != !tc.initialUnavailable {
				t.Errorf("model catalog lists %s = %t, want %t", gardeningMemorySkillName, catalogListed, !tc.initialUnavailable)
			} else if tc.revoke != "" && !strings.Contains(block, "removed tools: "+tc.revoke) {
				t.Errorf("the environment diff does not report the revoked %s:\n%s", tc.revoke, block)
			}
			if bodyDelivered != tc.loadable {
				t.Errorf("use_skill delivered the body = %t, want %t", bodyDelivered, tc.loadable)
			}
			if activated := len(skillActivatedEventNames(*evs)) > 0; activated != tc.loadable {
				t.Errorf("skill activation event = %t, want %t", activated, tc.loadable)
			}
			denied := false
			for _, state := range skillTurnStates(s) {
				for _, outcome := range state.Outcomes {
					if outcome.ToolCallID == "garden-1" && outcome.Status == "failed" && outcome.ErrorCode == "policy_denied" {
						denied = true
					}
				}
			}
			if denied != !tc.loadable {
				t.Errorf("typed policy_denied outcome = %t, want %t", denied, !tc.loadable)
			}
		})
	}
}

// A user slash naming the gardening skill is refused the same way when the
// session has no save tools: the known skill route fails visibly, dispatching
// nothing.
func TestMemoryGardeningSkillSlashRefusedWithoutSaveTools(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}))
	s.reg.Remove("memory_write")
	refreshModelFacingCaches(s)
	res := s.expandSlashCommand(context.Background(), "/gardening-memory")
	if !res.Handled || res.Activations != nil {
		t.Fatalf("slash result = %+v, want handled with no activation", res)
	}
	requireActivationError(t, res.Err, "policy_denied")
}

func TestMemoryContextGuidanceCapability(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"enabled-empty", "disabled", "unbound", "read-revoked"} {
		cfg := SessionConfig{}
		if mode != "unbound" {
			cfg.MemoryStateRoot = t.TempDir()
		}
		cfg.DisableMemory = mode == "disabled"
		s := newSession(t, withConfig(cfg))
		if mode == "read-revoked" {
			s.reg.Remove("memory_read")
		}
		if got := s.memoryContextEnabled(); got != (mode == "enabled-empty") {
			t.Fatalf("%s guidance capability=%t", mode, got)
		}
	}
}

func TestMemorySchemaAndOutputAliases(t *testing.T) {
	t.Parallel()
	pairs := map[string]string{"memory_read": "read_file", "memory_write": "write_file", "memory_edit": "edit_file", "memory_search": "grep", "memory_delete": "write_file"}
	checkRequired := func(t *testing.T, def llm.ToolDefinition) {
		t.Helper()
		required, _ := def.Parameters["required"].([]string)
		for _, field := range []string{"scope", "intent"} {
			if !slices.Contains(required, field) {
				t.Fatalf("advertised %s does not require %s: %v", def.Name, field, required)
			}
		}
	}
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}), withSteps(func(req llm.Request) llm.Response {
		if !hasToolDef(req.Tools, "memory_read") || !hasToolDef(req.Tools, "tool_search") {
			t.Fatal("request missing preloaded memory_read or tool_search")
		}
		byName := make(map[string]llm.ToolDefinition, len(req.Tools))
		for _, td := range req.Tools {
			byName[td.Name] = td
		}
		seen := 0
		for name := range pairs {
			def, ok := byName[name]
			if !ok {
				continue
			}
			seen++
			checkRequired(t, def)
		}
		if seen != len(pairs) {
			t.Fatalf("preloaded memory tools=%d want=%d", seen, len(pairs))
		}
		return agenttest.FinalResponse("schemas checked")
	}))
	nonInteractive := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir(), NonInteractive: true}))
	nonInteractive.mu.Lock()
	for name := range pairs {
		def, ok := nonInteractive.deferredToolDefinitionLocked(name)
		if !ok {
			nonInteractive.mu.Unlock()
			t.Fatalf("non-interactive session missing deferred %s", name)
		}
		checkRequired(t, def)
	}
	nonInteractive.mu.Unlock()
	for name, base := range pairs {
		memory, ordinary := s.reg.Get(name), s.reg.Get(base)
		if memory == nil || ordinary == nil || memory.Limit != ordinary.Limit {
			t.Fatalf("%s missing underlying limits", name)
		}
		if required := memory.Definition.Parameters["required"].([]string); !slices.Contains(required, "scope") {
			t.Fatalf("registered %s does not require scope: %v", name, required)
		}
		props := memory.Definition.Parameters["properties"].(map[string]any)
		if intent := props["intent"].(map[string]any); intent["type"] != "string" {
			t.Fatalf("registered %s intent=%v", name, intent)
		}
		scope := props["scope"].(map[string]any)
		if fmt.Sprint(scope["enum"]) != "[personal project]" {
			t.Fatalf("scope=%v", scope)
		}
		if _, exists := ordinary.Definition.Parameters["properties"].(map[string]any)["scope"]; exists {
			t.Fatal("schema clone modified ordinary tool")
		}
	}
	if _, err := s.ProcessInput(context.Background(), "inspect schemas", nil); err != nil {
		t.Fatal(err)
	}
}

// memoryGuidanceHeading identifies the memory guidance section, which the
// system template renders last.
const memoryGuidanceHeading = "\n\n## Memory\n\n"

// refreshModelFacingCaches rebuilds the tool definitions and the system
// prompt after a test changes the registry or memory binding mid-session, as
// production paths that change the registry (registerTool, SetModel) do.
func refreshModelFacingCaches(s *Session) {
	s.mu.Lock()
	s.rebuildToolDefsCache()
	warning, _ := s.refreshSystemPromptCache(s.env)
	s.mu.Unlock()
	s.reportPromptRenderFailure(warning)
}

// Memory guidance follows what the session can do: read guidance (with the
// trust guard) whenever memory is readable, save instructions only when the
// save tools are callable (never in a delegate, which reports findings to its
// parent instead), and project-scope wording only when project memory is
// bound.
func TestMemoryGuidanceFollowsCapabilities(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		cfg                 SessionConfig
		revoke              string
		read, save, project bool
	}{
		{"enabled", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}, "", true, true, true},
		{"personal-only", SessionConfig{MemoryStateRoot: t.TempDir()}, "", true, true, false},
		{"write-revoked", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}, "memory_write", true, false, true},
		{"search-revoked", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}, "memory_search", true, true, true},
		{"delegate", SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project", spawn: spawnConfig{parentSessionID: "parent-session", depth: 1}}, "", true, false, true},
		{"disabled", SessionConfig{MemoryStateRoot: t.TempDir(), DisableMemory: true}, "", false, false, false},
		{"unbound", SessionConfig{}, "", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var system strings.Builder
			s := newSession(t, withConfig(tc.cfg), withSteps(func(req llm.Request) llm.Response {
				for _, msg := range req.Messages {
					if msg.Role == llm.RoleSystem {
						system.WriteString(msg.Text())
					}
				}
				return agenttest.FinalResponse("done")
			}))
			if tc.revoke != "" {
				s.reg.Remove(tc.revoke)
				refreshModelFacingCaches(s)
			}
			launchPrompt := s.cachedSystemPrompt
			if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
				t.Fatal(err)
			}
			if system.String() != launchPrompt {
				t.Fatal("the system prompt is not the launch prompt")
			}
			fresh, _, _ := s.renderSystemPrompt(s.currentEnv())
			_, section, read := strings.Cut(fresh, memoryGuidanceHeading)
			data, _ := s.buildPromptData(s.currentEnv())
			if read != tc.read || data.MemoryRead != tc.read || data.MemorySaves != tc.save {
				t.Fatalf("section=%v MemoryRead=%v MemorySaves=%v, want read=%v save=%v", read, data.MemoryRead, data.MemorySaves, tc.read, tc.save)
			}
			if data.ProjectMemory != (tc.read && tc.project) {
				t.Fatalf("ProjectMemory=%v, want %v", data.ProjectMemory, tc.read && tc.project)
			}
			if data.MemorySearch != (tc.read && tc.revoke != "memory_search") {
				t.Fatalf("MemorySearch=%v", data.MemorySearch)
			}
			for _, name := range nativeMemoryToolNames {
				if strings.Contains(section, name) && !s.canInstructTool(name) {
					t.Fatalf("memory section names %s, which this session cannot call", name)
				}
			}
			if !tc.project && strings.Contains(strings.ToLower(section), "project memory") {
				t.Fatalf("memory section mentions project memory, but no project scope is bound")
			}
		})
	}
}
