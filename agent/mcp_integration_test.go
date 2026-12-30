package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// TestMCPIntegration_ToolCallThroughSession verifies the full flow:
// in-process MCP server -> mcp.Manager -> Session tool registry -> fakeAdapter
// calls the MCP tool -> result flows back through the session.
func TestMCPIntegration_ToolCallThroughSession(t *testing.T) {
	t.Parallel()
	// Create a minimal MCP server with a "greet" tool.
	server := mcpsdk.NewServer(&mcpsdk.Implementation{
		Name:    "test-server",
		Version: "v0.0.1",
	}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "greet",
		Description: "Greets someone by name",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{
					"type":        "string",
					"description": "Name to greet",
				},
			},
			"required": []string{"name"},
		},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		var args map[string]any
		if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
			return nil, err
		}
		name := args["name"].(string)
		return &mcpsdk.CallToolResult{
			Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "Hello, " + name + "!"}},
		}, nil
	})

	// Set up in-memory transport.
	st, ct := mcpsdk.NewInMemoryTransports()
	ctx := context.Background()
	_, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}

	// Create the mcp.Manager directly with the transport (bypassing config discovery).
	mgr, outcomes := mcp.NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "ext", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){
		func(context.Context) (mcpsdk.Transport, error) { return ct, nil },
	})
	if len(outcomes) != 0 {
		t.Fatalf("mcp.NewManager: %+v", outcomes)
	}

	// Create a fakeAdapter that calls the ext__greet tool, then returns a final text response.
	callID := "call_mcp_greet"
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		// Verify MCP tool is in the tool list.
		found := false
		for _, td := range req.Tools {
			if td.Name == "ext__greet" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("ext__greet not found in request tools: %v", req.Tools)
		}

		// MCP tools appear in the API tools parameter, not the system prompt.

		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
						ID:        callID,
						Name:      "ext__greet",
						Arguments: json.RawMessage(`{"name":"World"}`),
					}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		// Find the tool result in the conversation.
		for _, msg := range req.Messages {
			if msg.Role == llm.RoleTool {
				for _, p := range msg.Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
						text, ok := p.ToolResult.Content.(string)
						if ok && strings.Contains(text, "Hello, World!") {
							return agenttest.FinalResponse("The server said: Hello, World!")
						}
					}
				}
			}
		}
		return agenttest.FinalResponse("Tool result not found")
	})

	c := llm.NewClient()
	c.Register(f)

	dir := t.TempDir()
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Manually inject the mcp.Manager into the session (since we don't go through config discovery).
	if err := mgr.RegisterTools(sess.reg); err != nil {
		t.Fatal(err)
	}
	sess.mcpMgr = mgr
	sess.mcpTools = mgr.ToolDefinitions()
	// Rebuild caches to pick up the MCP tools added after session creation.
	sess.rebuildToolDefsCache()
	sess.refreshSystemPromptCache(sess.env)

	tctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := sess.ProcessInput(tctx, "Greet the world using the MCP tool", nil)
	sess.Close()

	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(result, "Hello, World!") {
		t.Errorf("result = %q, expected it to contain 'Hello, World!'", result)
	}

	// Verify the adapter received 2 requests (tool call + final response).
	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(reqs))
	}

	// Verify ext__greet was in the tools list of both requests.
	for i, req := range reqs {
		found := false
		for _, td := range req.Tools {
			if td.Name == "ext__greet" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("request %d missing ext__greet in tools", i)
		}
	}
}

// TestIntg_FailedFirstConnectRecoversWithinSession drives a real Session whose
// configured MCP server fails its FIRST start and serves normally afterwards:
// the failed server registers no tool at startup, the session redials it before
// its next model request, and the recovered tool is advertised on that request
// and callable through the session's registry — with no new session.
func TestIntg_FailedFirstConnectRecoversWithinSession(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)
	marker := filepath.Join(t.TempDir(), "started.marker")
	const toolName = "intgsvc__echo"

	var firstRequestTools []string
	var firstReq llm.Request
	var hasFirstReq bool
	var echoReply string
	requests := 0
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(req llm.Request) llm.Response {
		requests++
		if requests == 1 {
			firstReq = req
			hasFirstReq = true
			for _, td := range req.Tools {
				firstRequestTools = append(firstRequestTools, td.Name)
			}
			if !hasString(firstRequestTools, toolName) {
				return agenttest.FinalResponse("tool missing")
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "call_mcp_echo",
				Name:      toolName,
				Arguments: json.RawMessage(`{"message":"recovered"}`),
			})
		}
		for _, msg := range req.Messages {
			for _, p := range msg.Content {
				if p.Kind != llm.ContentToolResult || p.ToolResult == nil {
					continue
				}
				if text, ok := p.ToolResult.Content.(string); ok {
					echoReply = text
				}
			}
		}
		return agenttest.FinalResponse("done")
	}})

	// --fail-first makes the server's first start record the marker and exit
	// without speaking MCP, so the session's initial connect fails; every later
	// start serves the echo tool.
	cfg := SessionConfig{MCPInline: []string{"intgsvc:" + bin + " " + marker + " --fail-first"}}
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	launchPrompt := sess.cachedSystemPrompt

	// The server did fail its first start, and the session recorded no tool for
	// it.
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("the fixture server's first start did not run: %v", statErr)
	}
	if intg_hasToolDef(sess.mcpTools, toolName) || sess.reg.Get(toolName) != nil {
		t.Fatalf("server registered a tool although its first connect failed: mcpTools=%v", intg_toolDefNames(sess.mcpTools))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "echo the message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if !hasString(firstRequestTools, toolName) {
		t.Fatalf("the recovered tool was not advertised on the turn's first request; tools were %v", firstRequestTools)
	}
	if !hasFirstReq || len(firstReq.Messages) == 0 || firstReq.Messages[0].Role != llm.RoleSystem || firstReq.Messages[0].Text() != launchPrompt {
		t.Fatalf("MCP recovery mutated launch system prompt")
	}
	if !slices.ContainsFunc(firstReq.Messages, func(m llm.Message) bool {
		txt := m.Text()
		return strings.Contains(txt, "<environment_context>") && strings.Contains(txt, "added tools: "+toolName)
	}) {
		t.Fatalf("first request with recovered MCP tool missing <environment_context> with added tools: %s; messages=%+v", toolName, firstReq.Messages)
	}
	if echoReply != "echo: recovered" {
		t.Fatalf("recovered tool result = %q, want %q", echoReply, "echo: recovered")
	}
}

// TestIntg_FailedFirstConnectRecoveryWarns drives the same recovery and asserts
// the session announces it on its event stream: a server that comes back after
// a failed first connect must not do so silently.
func TestIntg_FailedFirstConnectRecoveryWarns(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)
	marker := filepath.Join(t.TempDir(), "started.marker")

	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}})
	cfg := SessionConfig{MCPInline: []string{"intgsvc:" + bin + " " + marker + " --fail-first"}}
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "say done", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	var notices []events.WarningData
	for ev := range sess.Events() {
		w, ok := ev.Data.(events.WarningData)
		if !ok || w.Source != "mcp" || w.Code != events.WarningCodeMCPReconnected {
			continue
		}
		notices = append(notices, w)
	}
	if len(notices) != 1 {
		t.Fatalf("MCP recovery notices = %d, want 1", len(notices))
	}
	if !strings.Contains(notices[0].Message, "intgsvc") {
		t.Fatalf("recovery notice %q does not name the server", notices[0].Message)
	}
}

func TestRetryFailedMCPEmitsToolInventoryChange(t *testing.T) {
	t.Parallel()

	const serverName = "svc"
	dial, _ := firstConnectFailsDial(t, serverName, "echo")
	mgr, outcomes := mcp.NewManager(context.Background(),
		[]mcpconfig.ServerConfig{{Name: serverName, Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 1 {
		t.Fatalf("NewManager outcomes = %+v, want one failed first connect", outcomes)
	}
	t.Cleanup(mgr.Close)

	s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{}))
	s.mcpMgr = mgr
	for len(s.Events()) > 0 {
		<-s.Events()
	}
	s.retryFailedMCP(context.Background())

	var got []appwire.EvenerToolInfo
	found := false
	for len(s.Events()) > 0 {
		ev := <-s.Events()
		data, ok := ev.Data.(events.ToolInventoryData)
		if !ok || ev.Kind != events.EventToolInventoryChanged {
			continue
		}
		found = true
		got = data.Tools
	}
	if !found {
		t.Fatal("retryFailedMCP emitted no tool inventory change event")
	}
	if !slices.Contains(got, appwire.EvenerToolInfo{Name: "svc__echo", Source: "mcp:svc"}) {
		t.Fatalf("tool inventory = %+v, want recovered svc__echo", got)
	}
}

// A restored session keeps the snapshot's record of who named each MCP config file.
// Without a record, a file in the project is the project's. Either way, a file the
// user names for the restoring launch is theirs.
func TestRestoreKeepsProjectNamedMCPFilesUnderReview(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	for _, tc := range []struct {
		name                         string
		unrecorded, recordedEmpty    bool
		projects, launchProjects     bool
		outside, userNames, approved bool
		started                      bool
	}{
		{name: "recorded as the project's", projects: true},
		{name: "recorded as the project's and approved", projects: true, approved: true, started: true},
		{name: "recorded as the project's and named by the user now", projects: true, userNames: true, started: true},
		{name: "recorded as the user's", started: true},
		{name: "recorded empty in project and classified as project's now", recordedEmpty: true, launchProjects: true, started: true},
		{name: "recorded empty in older snapshot and classified as project's now", outside: true, recordedEmpty: true, launchProjects: true},
		{name: "recorded empty in older snapshot, classified as project's now, and approved", outside: true, recordedEmpty: true, launchProjects: true, approved: true, started: true},
		{name: "recorded empty in older snapshot, classified as project's and user-named now", outside: true, recordedEmpty: true, launchProjects: true, userNames: true, started: true},
		{name: "unrecorded in the project", unrecorded: true},
		{name: "unrecorded in the project and approved", unrecorded: true, approved: true, started: true},
		{name: "unrecorded in the project and named by the user now", unrecorded: true, userNames: true, started: true},
		{name: "unrecorded outside the project", unrecorded: true, outside: true, started: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file, mark := filepath.Join(dir, "tools.json"), filepath.Join(dir, "started")
			if tc.outside {
				file = filepath.Join(t.TempDir(), "tools.json")
			}
			if err := os.WriteFile(file, []byte(`{"mcpServers":{"named":{"command":"/bin/sh","args":["-c","touch '`+mark+`'"]}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := SessionConfig{MCPConfigFiles: []string{file}}
			restoreCfg := RestoreSessionConfig{
				ApproveProjectMCP: func(string, []byte) bool { return tc.approved },
				testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}
			if tc.projects {
				cfg.ProjectMCPConfigFiles = []string{file}
			}
			if tc.userNames {
				restoreCfg.UserMCPConfigFiles = []string{file}
			}
			if tc.launchProjects {
				restoreCfg.ProjectMCPConfigFiles = []string{file}
			}
			saved, err := json.Marshal(schema.SessionMeta{ID: "project-mcp-resume", ProfileID: "openai", Model: "gpt-5.2", Config: cfg.toSnapshot()})
			if err != nil {
				t.Fatal(err)
			}
			var meta schema.SessionMeta
			if err := json.Unmarshal(saved, &meta); err != nil {
				t.Fatal(err)
			}
			meta.Config = meta.Config.Clone()
			if tc.unrecorded {
				meta.Config.ProjectMCPConfigFiles = nil
			} else if tc.recordedEmpty {
				meta.Config.ProjectMCPConfigFiles = []string{}
			}
			restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, restoreCfg)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if _, err := os.Stat(mark); (err == nil) != tc.started {
				t.Fatalf("server started = %v, want %v", err == nil, tc.started)
			}
			if restored.cfg.toSnapshot().ProjectMCPConfigFiles == nil {
				t.Fatal("the restored session's snapshot does not record who named its files")
			}
		})
	}
}
