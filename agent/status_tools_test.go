package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func TestDetailedStatusIncludesProviderNativeWebSearch(t *testing.T) {
	profile := newAnthropicProfile("claude-sonnet-4-6")
	if !profile.SupportsWebSearch() {
		t.Fatal("pre-condition: Anthropic profile must support provider-native web search")
	}
	session := newSession(t, withAdapter(&fakeAdapter{name: "anthropic"}), withProfile(profile), withConfig(SessionConfig{StateDir: t.TempDir()}))
	count := 0
	for _, ti := range session.DetailedStatus().Tools {
		if ti.Name == "web_search" {
			count++
			if ti.Source != "provider" {
				t.Fatalf("web_search source = %q, want provider", ti.Source)
			}
		}
	}
	if count != 1 {
		t.Fatalf("web_search entries = %d, want 1 in %+v", count, session.DetailedStatus().Tools)
	}
}

func TestDetailedStatusOmitsProviderNativeWebSearchInCodeModeOnly(t *testing.T) {
	profile := newAnthropicProfile("claude-sonnet-4-6")
	session := newSession(t, withAdapter(&fakeAdapter{name: "anthropic"}), withProfile(profile), withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	for _, ti := range session.DetailedStatus().Tools {
		if ti.Name == "web_search" {
			t.Fatalf("code_mode_only inventory listed provider-native web_search: %+v", session.DetailedStatus().Tools)
		}
	}
}

func TestDetailedStatusToolsOnlyListCallableTools(t *testing.T) {
	toolNames := func(ds DetailedStatus) map[string]bool {
		out := make(map[string]bool, len(ds.Tools))
		for _, ti := range ds.Tools {
			out[ti.Name] = true
		}
		return out
	}

	codeMode := newSession(t, withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	got := toolNames(codeMode.DetailedStatus())
	if got["update_goal"] {
		t.Fatal("code_mode_only session without a goal listed update_goal in its tool inventory")
	}
	if !got["read_file"] {
		t.Fatal("code_mode_only session tool inventory missing read_file reachable through run_code")
	}

	codeMode.registerTool("custom_tool", "fixture", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		return nil, nil
	})
	if !toolNames(codeMode.DetailedStatus())["custom_tool"] {
		t.Fatal("code_mode_only session tool inventory missing custom tool reachable through run_code")
	}

	if _, err := codeMode.SetGoal(context.Background(), "test goal"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if !toolNames(codeMode.DetailedStatus())["update_goal"] {
		t.Fatal("code_mode_only session with a goal did not list update_goal")
	}
	if err := codeMode.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
	if toolNames(codeMode.DetailedStatus())["update_goal"] {
		t.Fatal("code_mode_only session after ClearGoal listed update_goal")
	}

	hybrid := newSession(t, withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	mcpDef := llm.ToolDefinition{
		Name:        "demo__search",
		Description: "synthetic MCP tool",
		Parameters:  map[string]any{"type": "object"},
	}
	hybrid.mu.Lock()
	if err := hybrid.reg.Register(tool.RegisteredTool{
		Definition: mcpDef,
		ReadOnly:   true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		},
	}); err != nil {
		hybrid.mu.Unlock()
		t.Fatalf("register MCP tool: %v", err)
	}
	hybrid.mcpTools = append(hybrid.mcpTools, mcpDef)
	hybrid.rebuildToolDefsCache()
	hybrid.mu.Unlock()
	if !toolNames(hybrid.DetailedStatus())["demo__search"] {
		t.Fatal("hybrid session tool inventory dropped MCP tool callable through run_code")
	}
}
