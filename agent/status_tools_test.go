package agent

import (
	"context"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpconfig"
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

func TestS3Cov_ToolDefinitions(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	defs := s.ToolDefinitions()
	if len(defs) == 0 {
		t.Fatal("expected some advertised tool definitions")
	}
	// The returned slice must be a copy — mutating it must not affect the cache.
	defs[0] = llm.ToolDefinition{Name: "clobbered"}
	again := s.ToolDefinitions()
	if again[0].Name == "clobbered" {
		t.Fatal("ToolDefinitions must return a defensive copy")
	}
}

// TestS3Cov_DetailedStatus_MCPBranch drives DetailedStatus with a real in-memory
// MCP manager attached, so the tool-categorization arm that labels a tool
// "mcp:<server>" (and populates ds.MCP) is exercised.
func TestS3Cov_DetailedStatus_MCPBranch(t *testing.T) {
	t.Parallel()

	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "ext", Version: "1.0.0"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "greet",
		Description: "greets",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "hi"}}}, nil
	})

	st, ct := mcpsdk.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	mgr, err := mcp.NewManager(ctx, []mcpconfig.ServerConfig{{Name: "ext", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){
			func(context.Context) (mcpsdk.Transport, error) { return ct, nil },
		})
	if err != nil {
		t.Fatalf("mcp.NewManager: %v", err)
	}

	sess := newSession(t)
	if err := mgr.RegisterTools(sess.reg); err != nil {
		t.Fatalf("RegisterTools: %v", err)
	}
	sess.mcpMgr = mgr
	sess.mu.Lock()
	sess.rebuildToolDefsCache()
	sess.mu.Unlock()

	ds := sess.DetailedStatus()
	if len(ds.MCP) == 0 {
		t.Fatal("expected MCP servers in DetailedStatus")
	}
	var found bool
	for _, ti := range ds.Tools {
		if ti.Name == "ext__greet" {
			found = true
			if ti.Source != "mcp:ext" {
				t.Fatalf("ext__greet source = %q, want mcp:ext", ti.Source)
			}
		}
	}
	if !found {
		t.Fatalf("ext__greet tool not categorized in DetailedStatus: %+v", ds.Tools)
	}
}

func TestS5Cov_ToolDefinitionHelpers(t *testing.T) {
	t.Parallel()
	defs := []llm.ToolDefinition{
		{Name: "a", Description: "does a"},
		{Name: "b"}, // no description
		{Name: "a"}, // duplicate
		{Name: ""},  // empty
	}
	names := toolNamesFromDefinitions(defs)
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Errorf("toolNamesFromDefinitions = %v, want [a b] (deduped, empty dropped)", names)
	}
	set := toolNameSetFromDefinitions(defs)
	if !set["a"] || !set["b"] || set[""] {
		t.Errorf("toolNameSetFromDefinitions = %v", set)
	}
}
