package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// The MCP integration tests drive Session.initMCP against a REAL stdio MCP
// server subprocess (agent/testdata/intgmcpserver), compiled in-test. They
// exercise the initMCP arms that only run when a server is actually configured:
// connect via mcp.NewManager, register the discovered tools into the session
// registry, and merge plugin-provided MCP configs. The server exits on stdin
// EOF, so the session's Close tears it down deterministically without a
// terminate timeout.

var (
	intgMCPServerOnce sync.Once
	intgMCPServerPath string
	errIntgMCPServer  error
)

// intg_buildMCPServer compiles the testdata stdio MCP server once per package
// run and returns the binary path. The path has no spaces so it survives the
// whitespace-split of an inline MCP spec.
func intg_buildMCPServer(t *testing.T) string {
	t.Helper()
	intgMCPServerOnce.Do(func() {
		// The same placement rule as the worktree base repo: a package
		// fixture must outlive the test that first builds it, so it never
		// lands inside an isolated test's own t.TempDir.
		intgMCPServerDir = packageFixtureTempDir(t, "evener-intgmcpserver-*")
		intgMCPServerPath = filepath.Join(intgMCPServerDir, "intgmcpserver")
		cmd := exec.Command("go", "build", "-o", intgMCPServerPath, "./testdata/intgmcpserver")
		out, err := cmd.CombinedOutput()
		if err != nil {
			errIntgMCPServer = fmt.Errorf("building test MCP server: %w\n%s", err, out)
		}
	})
	if errIntgMCPServer != nil {
		t.Fatal(errIntgMCPServer)
	}
	return intgMCPServerPath
}

// intg_mcpEcho drives the named registered tool with a message and returns its
// output, failing the test on any error.
func intg_mcpEcho(t *testing.T, sess *Session, toolName, message string) string {
	t.Helper()
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "call_mcp",
		Name:      toolName,
		Arguments: json.RawMessage(`{"message":"` + message + `"}`),
	})
	if res.IsError {
		t.Fatalf("MCP tool %q errored: %s", toolName, res.Output)
	}
	return res.Output
}

// newMCPSession constructs a default OpenAI-profile session with a fresh local
// client and workspace. Callers own closing the returned session.
func newMCPSession(t *testing.T, cfg SessionConfig) (*Session, error) {
	t.Helper()
	return NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
}

// writePluginMCPConfig writes the plugin's .mcp.json with the given MCP servers.
func writePluginMCPConfig(t *testing.T, dir string, servers map[string]any) {
	t.Helper()
	mcpJSON, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		t.Fatalf("marshal .mcp.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".mcp.json"), mcpJSON, 0o644); err != nil {
		t.Fatalf("write .mcp.json: %v", err)
	}
}

func intg_toolDefNames(defs []llm.ToolDefinition) []string {
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

// sessionWarnedWith closes sess and reports whether its warning stream carried
// a message naming needle.
func sessionWarnedWith(t *testing.T, sess *Session, needle string) bool {
	t.Helper()
	for _, w := range drainWarnings(t, sess) {
		if strings.Contains(w.Message, needle) {
			return true
		}
	}
	return false
}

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

func TestIntg_InitMCP_InlineServer(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)

	cfg := SessionConfig{MCPInline: []string{"intgsvc:" + bin}}
	sess, err := newMCPSession(t, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.mcpMgr == nil {
		t.Fatal("mcpMgr is nil after initMCP with a configured server")
	}
	// The discovered tool must appear both in the MCP tool-definition list and
	// the executable registry, namespaced by server name.
	const want = "intgsvc__echo"
	if !hasToolDef(sess.mcpTools, want) {
		t.Errorf("mcpTools missing %q; got %v", want, intg_toolDefNames(sess.mcpTools))
	}
	if sess.reg.Get(want) == nil {
		t.Fatalf("registry missing MCP tool %q", want)
	}
	if out := intg_mcpEcho(t, sess, want, "inline-hello"); out != "echo: inline-hello" {
		t.Errorf("tool output = %q, want %q", out, "echo: inline-hello")
	}
}

func TestIntg_InitMCP_PluginProvidedServerMerges(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)

	// A plugin whose .mcp.json contributes an MCP server exercises the
	// plugin-config merge layer of initMCP (pluginMCPConfigs merged under the
	// discovered configs) in addition to the connect+register path.
	dir := makePluginDir(t, "mcpplug")
	writePluginMCPConfig(t, dir, map[string]any{
		"svc": map[string]any{"command": bin},
	})

	cfg := SessionConfig{PluginDirs: []string{dir}}
	sess, err := newMCPSession(t, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Plugin MCP servers are namespaced "plugin_<plugin>_<server>".
	const want = "plugin_mcpplug_svc__echo"
	if sess.mcpMgr == nil {
		t.Fatal("mcpMgr is nil after initMCP with a plugin-provided server")
	}
	if sess.reg.Get(want) == nil {
		t.Fatalf("registry missing plugin MCP tool %q; have MCP tools %v", want, intg_toolDefNames(sess.mcpTools))
	}
	if out := intg_mcpEcho(t, sess, want, "plugin-hello"); out != "echo: plugin-hello" {
		t.Errorf("tool output = %q, want %q", out, "echo: plugin-hello")
	}
}

func TestIntg_PluginAgentRetainsAndExecutesMappedMCPToolAtSpawn(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)

	dir := makePluginDir(t, "mcp-plug")
	pluginBin := filepath.Join(dir, "intgmcpserver")
	if err := os.Symlink(bin, pluginBin); err != nil {
		t.Fatalf("symlink plugin mcp server binary: %v", err)
	}
	writePluginMCPConfig(t, dir, map[string]any{
		"svc": map[string]any{"command": "${CLAUDE_PLUGIN_ROOT}/intgmcpserver"},
	})
	agentsDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir agents: %v", err)
	}
	agentMD := `---
name: worker
description: Uses plugin MCP server
tools: Read, Skill, mcp__plugin_mcp-plug_svc__echo, mcp__offline-svc__missing
---
Use the echo tool.
`
	if err := os.WriteFile(filepath.Join(agentsDir, "worker.md"), []byte(agentMD), 0o644); err != nil {
		t.Fatalf("write worker.md: %v", err)
	}

	const wantMCP = "plugin_mcp_plug_svc__echo"
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("done")}
	}))

	workDir := t.TempDir()
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		PluginDirs:       []string{dir},
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		testOnly: testConfig{
			sandboxProber: sandboxtest.FakeProber{Facts: sandbox.HostFacts{OS: "linux", Home: workDir, BwrapPath: "/nonexistent/bwrap", BwrapCapable: false}},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	toolNames := sess.defaultToolNamesForAgent(sess.pluginAgents["mcp-plug:worker"])
	if !slices.Contains(toolNames, wantMCP) || !slices.Contains(toolNames, "use_skill") {
		t.Fatalf("parent tool names = %v, want %s and use_skill", toolNames, wantMCP)
	}
	if slices.Contains(toolNames, "offline_svc__missing") {
		t.Fatalf("parent tool names = %v, unexpectedly included unconnected MCP tool", toolNames)
	}

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "echo", AgentType: "mcp-plug:worker"})
	waitForRuntimeSubagent(t, sess, agentID)

	sub := sess.getSub(agentID)
	if sub == nil {
		t.Fatal("subagent not found")
	}
	if sub.sess.reg.Get(wantMCP) == nil {
		t.Fatalf("spawned plugin subagent missing mapped MCP tool %q; got %v", wantMCP, sub.sess.reg.Names())
	}
	if sub.sess.reg.Get("use_skill") == nil {
		t.Fatalf("spawned plugin subagent missing use_skill; got %v", sub.sess.reg.Names())
	}
	if out := intg_mcpEcho(t, sub.sess, wantMCP, "child-hello"); out != "echo: child-hello" {
		t.Errorf("child MCP echo = %q, want %q", out, "echo: child-hello")
	}
}

// TestIntg_InitMCP_PluginBadInlineMCPServersSurvives covers Task 12: a plugin
// whose inline mcpServers map has an entry that fails mcpconfig.ParseServerMap
// (here, an empty server name) used to abort plugin.Load entirely,
// taking the whole session down with it. It must now degrade to a
// plugin-level warning: NewSession succeeds, the bad plugin contributes no
// MCP server, and a WARNING event names the plugin.
func TestIntg_InitMCP_PluginBadInlineMCPServersSurvives(t *testing.T) {
	t.Parallel()
	dir := makePluginDir(t, "badmcpplug")
	metaDir := filepath.Join(dir, ".claude-plugin")
	manifest := `{"name": "badmcpplug", "mcpServers": {"": {"command": "somecmd"}}}`
	if err := os.WriteFile(filepath.Join(metaDir, "plugin.json"), []byte(manifest), 0644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	cfg := SessionConfig{PluginDirs: []string{dir}}
	sess, err := newMCPSession(t, cfg)
	if err != nil {
		t.Fatalf("NewSession must survive a plugin with a bad inline mcpServers entry, got: %v", err)
	}

	if !sessionWarnedWith(t, sess, "badmcpplug") {
		t.Fatal("expected a WARNING event naming the plugin with the bad inline mcpServers entry")
	}
}

func TestIntg_InitMCP_RegisterToolsError(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)

	// A 60-char server name pushes the namespaced tool name ("<name>__echo")
	// past the 64-char provider limit, so RegisterTools fails validation after a
	// successful connect+discover. The server is demoted to failed and its tool
	// dropped, but NewSession now survives instead of reporting the error.
	longName := strings.Repeat("a", 60)
	cfg := SessionConfig{MCPInline: []string{longName + ":" + bin}}
	sess, err := newMCPSession(t, cfg)
	if err != nil {
		t.Fatalf("NewSession must survive an MCP tool name exceeding the length limit, got: %v", err)
	}
	// Registration failure demotes the connection but leaves its live
	// ClientSession owned by the Manager; take ownership before any assertion so
	// fatal paths close the Manager, ClientSession, and subprocess too.
	t.Cleanup(sess.Close)
	if want := longName + "__echo"; sess.reg.Get(want) != nil {
		t.Error("a failed server must contribute no callable tool")
	}
	// The pending warning is flushed onto the event stream at SESSION_START
	// (session_events.go's emitSessionStartEnvelope flushes pendingMCPWarnings
	// and resets it to nil), so it no longer sits on the field by the time
	// NewSession returns: check the stream instead.
	if !sessionWarnedWith(t, sess, longName) {
		t.Fatal("expected a WARNING event for the register failure")
	}
}

func TestIntg_InitMCP_ConnectError(t *testing.T) {
	t.Parallel()
	// `true` exits immediately without speaking MCP, so its stdout closes before
	// the initialize handshake completes: mcp.NewManager's Connect fails. initMCP
	// now folds that failure into a pending warning instead of aborting the
	// session, so NewSession succeeds with the dead server's tool absent.
	sess, err := newDeadMCPSession(t)
	if err != nil {
		t.Fatalf("NewSession must survive a dead MCP server, got: %v", err)
	}
	if sess.reg.Get("deadsvc__echo") != nil {
		t.Error("a failed server must contribute no callable tool")
	}
	// The pending warning is flushed onto the event stream at SESSION_START
	// (session_events.go's emitSessionStartEnvelope flushes pendingMCPWarnings
	// and resets it to nil), so it no longer sits on the field by the time
	// NewSession returns: check the stream instead.
	if !sessionWarnedWith(t, sess, "deadsvc") {
		t.Fatal("expected a WARNING event for the dead server")
	}
}

func TestIntg_InitMCP_DiscoverError(t *testing.T) {
	t.Parallel()
	// A malformed inline spec (no colon) fails mcpconfig.Discover, so initMCP
	// returns before spawning anything and NewSession reports the error.
	cfg := SessionConfig{MCPInline: []string{"missing-colon-spec"}}
	_, err := newMCPSession(t, cfg)
	if err == nil {
		t.Fatal("expected NewSession to fail on a malformed inline MCP spec")
	}
	if !strings.Contains(err.Error(), "MCP") {
		t.Errorf("error %q does not mention MCP", err.Error())
	}
}

// TestIntg_InitMCP_GlobalConfigParseErrorSurvives is the non-fatal counterpart
// to TestIntg_InitMCP_DiscoverError: a malformed *global* mcp.json (layer 1,
// not CLI-supplied) must not abort session construction. mcpconfig.Discover
// folds that layer's parse failure into a warning instead of an error, and
// initMCP folds the warning into pendingMCPWarnings, so NewSession succeeds
// with zero MCP servers.
//
// This test cannot run in parallel with its siblings: it points
// XDG_CONFIG_HOME at a temp dir via t.Setenv, and every other test in this
// file that constructs a Session calls t.Parallel(). Go's test driver runs
// all non-parallel top-level tests to completion (Setenv's restore included)
// before any parallel test body executes, so omitting t.Parallel() here is
// what keeps this safe rather than racy.
func TestIntg_InitMCP_GlobalConfigParseErrorSurvives(t *testing.T) {
	globalDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", globalDir)
	evenerDir := filepath.Join(globalDir, "evener")
	if err := os.MkdirAll(evenerDir, 0755); err != nil {
		t.Fatal(err)
	}
	mcpPath := filepath.Join(evenerDir, "mcp.json")
	if err := os.WriteFile(mcpPath, []byte(`{invalid`), 0644); err != nil {
		t.Fatal(err)
	}

	sess, err := newMCPSession(t, SessionConfig{testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatalf("NewSession must survive a malformed global MCP config, got: %v", err)
	}

	if !sessionWarnedWith(t, sess, mcpPath) {
		t.Fatal("expected a WARNING event naming the malformed global MCP config path")
	}
}

// TestIntg_NewSession_LateErrorClosesMCPManager covers the Task-4b fix: when
// NewSession runs initSessionState through to a successful initMCP (mcpMgr is
// set, backed by a genuinely connected server) but then fails later — here on
// an unrecognized ContextStrategy, in selectStrategy — the MCP manager must
// still be closed before the error is returned. Otherwise the connected
// server's subprocess is orphaned: NewSession returns (nil, err), so the
// caller never gets a handle to close it.
//
// Detecting the close requires a real subprocess (agent-level tests cannot
// inject an mcpsdk.Transport spy into NewSession's real initMCP path), so this
// relies on the intgmcpserver exit marker: Manager.Close's session.Close call
// blocks on the child's Cmd.Wait, so by the time NewSession has returned, a
// server that was actually closed has already written its marker file.
func TestIntg_NewSession_LateErrorClosesMCPManager(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)
	marker := filepath.Join(t.TempDir(), "exited.marker")

	cfg := SessionConfig{
		MCPInline:       []string{"intgsvc:" + bin + " " + marker},
		ContextStrategy: "bogus-nonexistent-strategy",
	}
	sess, err := newMCPSession(t, cfg)
	if err == nil {
		sess.Close()
		t.Fatal("expected NewSession to fail on an unknown context strategy")
	}
	if !strings.Contains(err.Error(), "unknown context strategy") {
		t.Fatalf("err = %v, want unknown context strategy error", err)
	}
	if sess != nil {
		t.Fatal("expected a nil session on error")
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("MCP server exit marker %s missing after synchronous cleanup: %v", marker, statErr)
	}
}

// TestIntg_RestoreSession_LateErrorClosesMCPManager is the restore-path
// counterpart of TestIntg_NewSession_LateErrorClosesMCPManager: the same
// unknown-context-strategy failure, reached via RestoreSessionFromMetaWithConfig
// after a successful initMCP, must also close the connected MCP manager
// instead of orphaning its subprocess.
func TestIntg_RestoreSession_LateErrorClosesMCPManager(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)
	marker := filepath.Join(t.TempDir(), "exited.marker")
	stateDir := t.TempDir()

	snap := SessionConfig{
		MCPInline:       []string{"intgsvc:" + bin + " " + marker},
		ContextStrategy: "bogus-nonexistent-strategy",
	}.toSnapshot()
	meta := schema.SessionMeta{ID: "01TASK4BRESTOREMCPCLOSE01", ProfileID: "openai", Model: "gpt-5.2", Config: snap}

	sess, err := RestoreSessionFromMetaWithConfig(
		w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err == nil {
		sess.Close()
		t.Fatal("expected RestoreSessionFromMetaWithConfig to fail on an unknown context strategy")
	}
	if !strings.Contains(err.Error(), "unknown context strategy") {
		t.Fatalf("err = %v, want unknown context strategy error", err)
	}
	if sess != nil {
		t.Fatal("expected a nil session on error")
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("MCP server exit marker %s missing after synchronous cleanup: %v", marker, statErr)
	}
}

// TestIntg_DelegateIdleReleasesStdioMCPServer pins the idle runtime release
// contract: a stable delegate whose generation finalized must release its
// resident runtime — which kills its stdio MCP server subprocess — while it
// sits idle, and must stay resumable via the cold restore path.
//
// Before the fix, a finalized delegate was retained as a live session (a
// terminal record kept warm for resume), so its plugin-provided stdio MCP
// server process stayed alive as long as its daemon did — effectively forever
// for a hub-spawned per-thread daemon (fleet evidence: 715 leaked chrome MCP
// server processes across 55 daemons at diagnosis time). The exit marker
// proves the child's server actually exited: the parent session's own server
// (same plugin config, so the same marker path) stays connected for the whole
// test, so a marker can only have been written by the released child's
// server.
func TestIntg_DelegateIdleReleasesStdioMCPServer(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)
	marker := filepath.Join(t.TempDir(), "released.marker")

	dir := makePluginDir(t, "mcpplug")
	writePluginMCPConfig(t, dir, map[string]any{
		"svc": map[string]any{"command": bin, "args": []string{marker}},
	})

	parentClient := llm.NewClient()
	parentClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("parent")
	}})

	var factoryCalls atomic.Int64
	factory := func() *llm.Client {
		factoryCalls.Add(1)
		c := llm.NewClient()
		c.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
			return agenttest.FinalResponse("delegate done")
		}})
		registerTestSessionNamer(c)
		return c
	}

	cfg := SessionConfig{
		StateDir:         t.TempDir(),
		PluginDirs:       []string{dir},
		MaxSubagentDepth: 1,
	}
	cfg.testOnly.childClientFactory = factory
	// Shrink the follow-up grace so the scheduled release fires within the
	// poll window below; production keeps the default grace.
	shortGrace := 100 * time.Millisecond
	cfg.testOnly.delegateIdleReleaseDelay = &shortGrace

	sess, err := NewSession(parentClient, withTestSessionNamer(parentClient, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainDone := make(chan struct{})
	go func() {
		for range sess.Events() {
		}
		close(drainDone)
	}()
	defer func() {
		sess.Close()
		<-drainDone
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res := sess.createDelegate(ctx, delegateArgs{Task: "run once", DelegationAllowance: new(0)})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", res.Err, res.Status, res.Reason)
	}
	delegateID := res.DelegateID
	childID := res.ChildSessionID
	if delegateID == "" || childID == "" {
		t.Fatalf("createDelegate returned empty ids: %+v", res)
	}
	child := sess.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("delegate run did not finish: %v", ctx.Err())
	}

	// Bracket continuity, part one: the parent's own server shares the
	// child's plugin config and therefore its marker path, so the marker
	// alone proves only that SOME server exited. A parent echo alive on both
	// sides of the wait attributes the exit to the child; the parent has no
	// shutdown path in this test, and its echo after the wait closes the
	// bracket.
	if out := intg_mcpEcho(t, sess, "plugin_mcpplug_svc__echo", "parent-alive-before"); out != "echo: parent-alive-before" {
		t.Fatalf("parent MCP echo before the release wait = %q, want %q", out, "echo: parent-alive-before")
	}

	// The release runs on a timer after the (here tiny) follow-up grace, so
	// poll for the child's MCP server to exit rather than assuming ordering.
	testwait.Until(t, "idle release of delegate "+delegateID+" to stop its stdio MCP server (marker "+marker+")", func() bool {
		_, statErr := os.Stat(marker)
		return statErr == nil
	})

	// Scope: the parent's own plugin MCP server stays connected and callable.
	if out := intg_mcpEcho(t, sess, "plugin_mcpplug_svc__echo", "parent-alive"); out != "echo: parent-alive" {
		t.Errorf("parent MCP echo = %q, want %q", out, "echo: parent-alive")
	}

	restoreCtx, restoreCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer restoreCancel()
	send := (delegateRuntime{owner: sess}).send(restoreCtx, delegateID, "run again", 0).result
	if send.Err != nil {
		t.Fatalf("delegate_send after idle release: %+v", send)
	}
	var restored *subagent
	testwait.Until(t, "cold-restored record for delegate "+delegateID, func() bool {
		restored = sess.subagents.get(childID)
		return restored != nil && restored != child
	})
	restored.mu.Lock()
	rdone := restored.done
	restored.mu.Unlock()
	select {
	case <-rdone:
	case <-restoreCtx.Done():
		t.Fatalf("restored run did not finish: %v", restoreCtx.Err())
	}
	// The cold restore reuses the restoring parent's client — the same
	// binding a post-restart restore gets — so the spawn factory must have
	// been called exactly once; the new record for the same child session ID
	// completing a run is the cold-path proof.
	if got := factoryCalls.Load(); got != 1 {
		t.Errorf("childClientFactory calls = %d, want 1 (cold restore reuses the parent client)", got)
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
	if hasToolDef(sess.mcpTools, toolName) || sess.reg.Get(toolName) != nil {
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
// construction TestIntg_InitMCP_ConnectError uses.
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
	return newMCPSession(t, SessionConfig{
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

func TestReconnectRecoveryWarningKeepsRecoveryHint(t *testing.T) {
	t.Parallel()
	in := reconnectRecoveryWarning("linear")
	out := delivery.EnrichDiagnosticData(in).(events.WarningData)
	if strings.Contains(strings.ToLower(out.Hint), "failed to connect") {
		t.Fatalf("recovery warning inherited the MCP-failure hint: %q", out.Hint)
	}
	if strings.TrimSpace(out.Hint) == "" {
		t.Fatalf("recovery warning must carry its own non-empty hint")
	}
	if !strings.Contains(out.Message, "linear") {
		t.Fatalf("recovery message should name the server: %q", out.Message)
	}
}
