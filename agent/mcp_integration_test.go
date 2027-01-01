package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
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

// newFailedFirstConnectMCPSession starts a session whose inline MCP server
// records marker and exits without speaking MCP on its first start, so the
// session's initial connect fails; every later start serves the echo tool.
func newFailedFirstConnectMCPSession(t *testing.T, client *llm.Client) (*Session, string) {
	t.Helper()
	bin := intg_buildMCPServer(t)
	marker := filepath.Join(t.TempDir(), "started.marker")
	cfg := SessionConfig{MCPInline: []string{"intgsvc:" + bin + " " + marker + " --fail-first"}}
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess, marker
}

// TestIntg_FailedFirstConnectRecoversWithinSession drives a real Session whose
// configured MCP server fails its FIRST start and serves normally afterwards:
// the failed server registers no tool at startup, the session redials it before
// its next model request, and the recovered tool is advertised on that request
// and callable through the session's registry — with no new session.
func TestIntg_FailedFirstConnectRecoversWithinSession(t *testing.T) {
	t.Parallel()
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

	sess, marker := newFailedFirstConnectMCPSession(t, client)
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

	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}})
	sess, _ := newFailedFirstConnectMCPSession(t, client)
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

// mcpWarningFlushTruePath resolves the `true` binary used to build a dead
// inline MCP server spec ("deadsvc:<path>"): `true` exits immediately without
// speaking MCP, so its stdout closes before the initialize handshake
// completes and mcp.NewManager's Connect fails. This is the exact dead-server
// construction TestIntg_InitMCP_ConnectError uses (cov_intg_mcp_test.go).
func mcpWarningFlushTruePath(t *testing.T) string {
	t.Helper()
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Skipf("`true` not found: %v", err)
	}
	return truePath
}

// mcpWarningFlushAssert asserts that evs contains a WARNING event whose
// Message names the dead server "deadsvc" and contains "failed to", arriving
// strictly after SESSION_START. This keys on Message, not Source: enrichment
// rewrites an unrecognized "mcp" Source until Task 10 lands, but never
// touches Message. It also asserts no Notification hook fired — this session
// has no plugin dirs, so it has no hookRunner to fire in the first place, and
// no HOOK_START/HOOK_END should appear on the stream (mirrors the
// no-panic/no-extra-emission assertion style of the recursion tests in
// hook_notification_recursion_test.go).
func mcpWarningFlushAssert(t *testing.T, evs []events.SessionEvent) {
	t.Helper()
	sessionStartIdx := -1
	warningIdx := -1
	for i, ev := range evs {
		switch ev.Kind {
		case events.EventSessionStart:
			if sessionStartIdx == -1 {
				sessionStartIdx = i
			}
		case events.EventWarning:
			if w, ok := ev.Data.(events.WarningData); ok &&
				strings.Contains(w.Message, "deadsvc") && strings.Contains(w.Message, "failed to") &&
				warningIdx == -1 {
				warningIdx = i
			}
		case events.EventHookStart, events.EventHookEnd:
			t.Fatalf("Notification hook fired (%s event present) but the session has no hookRunner", ev.Kind)
		}
	}
	if sessionStartIdx == -1 {
		t.Fatalf("no SESSION_START event found; got %d events", len(evs))
	}
	if warningIdx == -1 {
		t.Fatalf(`no WARNING event naming the dead server "deadsvc" with "failed to" found; got %+v`, evs)
	}
	if warningIdx <= sessionStartIdx {
		t.Fatalf("MCP WARNING event (index %d) did not arrive after SESSION_START (index %d)", warningIdx, sessionStartIdx)
	}
}

// newDeadMCPSession starts a session whose inline MCP server exits before
// speaking MCP. Callers drain and close it in the order their case needs.
func newDeadMCPSession(t *testing.T) (*Session, error) {
	t.Helper()
	truePath := mcpWarningFlushTruePath(t)
	return NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		MCPInline: []string{"deadsvc:" + truePath},
	})
}

// TestMCPWarningFlush_NewSession asserts that NewSession with a dead inline
// MCP server flushes the collected pendingMCPWarnings onto the event stream
// after SESSION_START, instead of silently accumulating them forever. Task 4
// populates pendingMCPWarnings in initMCP, but nothing drained it onto the
// stream until this task's flush loop in emitSessionStartEnvelope.
func TestMCPWarningFlush_NewSession(t *testing.T) {
	t.Parallel()
	sess, err := newDeadMCPSession(t)
	if err != nil {
		t.Fatalf("NewSession must survive a dead MCP server, got: %v", err)
	}

	collect := drainEvents(sess)
	sess.Close()
	mcpWarningFlushAssert(t, collect())
}

// TestMCPWarningFlush_Restore is the restore-path counterpart:
// emitSessionStartEnvelope is called by both NewSession and
// RestoreSessionFromMetaWithConfig, and restored sessions deliberately
// re-emit their MCP warnings (see the emitSessionStartEnvelope doc comment in
// session_events.go) since the dead server fails to connect again on every
// restore.
func TestMCPWarningFlush_Restore(t *testing.T) {
	t.Parallel()
	truePath := mcpWarningFlushTruePath(t)

	snap := SessionConfig{MCPInline: []string{"deadsvc:" + truePath}}.toSnapshot()
	meta := schema.SessionMeta{ID: "01MCPWARNFLUSHRESTORE0001", ProfileID: "openai", Model: "gpt-5.2", Config: snap}

	sess, err := RestoreSessionFromMetaWithConfig(
		w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta,
		RestoreSessionConfig{StateDir: t.TempDir()},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig must survive a dead MCP server, got: %v", err)
	}

	collect := drainEvents(sess)
	sess.Close()
	mcpWarningFlushAssert(t, collect())
}

func TestMCPReconnectNoticeIsInformational(t *testing.T) {
	t.Parallel()
	sess, err := newDeadMCPSession(t)
	if err != nil {
		t.Fatal(err)
	}
	sess.mcpMgr.OnReconnect("deadsvc")
	var recoveryCount, failureCount int
	collect := drainEvents(sess)
	sess.Close()
	for _, ev := range collect() {
		warning, ok := ev.Data.(events.WarningData)
		if !ok || warning.Source != "mcp" {
			continue
		}
		if warning.Code == events.WarningCodeMCPReconnected {
			recoveryCount++
		} else {
			failureCount++
		}
	}
	if recoveryCount != 1 || failureCount != 1 {
		t.Fatalf("MCP notices: recovery=%d failure=%d, want one informational recovery and one actionable startup failure", recoveryCount, failureCount)
	}
}

// TestSessionStartEnvelope_FlushesPendingDiagnosticsOnce pins that the
// diagnostics collected during construction (plugin loads, hook warnings, MCP
// warnings) ride the stream once: a second envelope does not replay them.
func TestSessionStartEnvelope_FlushesPendingDiagnosticsOnce(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.pendingPluginEvents = []events.PluginLoadedData{{Name: "pending-plugin"}}
	s.pendingHookWarnings = []events.WarningData{{Message: "pending-hook-warning"}}
	s.pendingMCPWarnings = []events.WarningData{{Message: "pending-mcp-warning"}}

	s.emitSessionStartEnvelope(events.SessionStartData{}, nil)
	s.emitSessionStartEnvelope(events.SessionStartData{}, nil)

	flushed := map[string]int{}
	collect := drainEvents(s)
	s.Close()
	for _, ev := range collect() {
		switch data := ev.Data.(type) {
		case events.PluginLoadedData:
			flushed[data.Name]++
		case events.WarningData:
			flushed[data.Message]++
		}
	}
	for _, key := range []string{"pending-plugin", "pending-hook-warning", "pending-mcp-warning"} {
		if flushed[key] != 1 {
			t.Errorf("%s emitted %d times, want once", key, flushed[key])
		}
	}
}
