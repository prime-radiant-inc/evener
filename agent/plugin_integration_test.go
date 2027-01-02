package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"

	"github.com/spf13/afero"
)

// --- initPlugins tests ---

// initPlugins merges the skills, agents and hooks of every configured plugin
// into the session, each under its own plugin's name.
func TestInitPlugins_MergesEveryPlugin(t *testing.T) {
	t.Parallel()
	var dirs []string
	for _, name := range []string{"plugin-a", "plugin-b"} {
		dir := makePluginDir(t, name)
		for file, content := range map[string]string{
			"skills/helper/SKILL.md": "---\nname: helper\ndescription: test\n---\nbody",
			"agents/helper.md":       "---\nname: helper\ndescription: A helper agent\n---\nYou are a helper.",
			"hooks/hooks.json":       `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"echo ` + name + `"}]}]}}`,
		} {
			writeFile(t, dir, file, content)
		}
		dirs = append(dirs, dir)
	}
	sess := newSession(t, withConfig(SessionConfig{PluginDirs: dirs}))

	var commands []string
	for _, hook := range sess.hookRunner.MatchHooks(plugin.HookPreToolUse, "Write") {
		commands = append(commands, hook.Command)
	}
	for _, name := range []string{"plugin-a", "plugin-b"} {
		if _, ok := sess.skills.Catalog().Entries[name+":helper"]; !ok {
			t.Errorf("session skills lack %s:helper: %v", name, keys(sess.skills.Catalog().Entries))
		}
		if _, ok := sess.plugins.agents[name+":helper"]; !ok {
			t.Errorf("session agents lack %s:helper: %v", name, keys(sess.plugins.agents))
		}
		if !slices.Contains(commands, "echo "+name) {
			t.Errorf("session hooks lack %s's: %v", name, commands)
		}
	}
}

// TestResume_DualFlavorPlugin_DoesNotReinject is the regression guard for the
// using-superpowers re-read on resume (session 01KVYB5S...). The superpowers
// plugin ships BOTH a .claude-plugin manifest (hooks.json, SessionStart matcher
// startup|clear|compact — resume excluded) and a .codex-plugin manifest
// (hooks-codex.json, matcher startup|resume|clear — resume INCLUDED). evener must
// load the Claude flavor, so resuming an existing session does NOT re-fire the
// SessionStart hook. With the old .codex-plugin-first precedence this delivered
// the bootstrap again on every resume.
func TestResume_DualFlavorPlugin_DoesNotReinject(t *testing.T) {
	t.Parallel()
	dir := makePluginDir(t, "dual-flavor") // writes .claude-plugin/plugin.json
	// Claude default hooks: resume excluded.
	writeFile(t, dir, "hooks/hooks.json", `{"hooks":{"SessionStart":[{"matcher":"startup|clear|compact","hooks":[{"type":"command","command":"echo claude-bootstrap"}]}]}}`)
	// Codex flavor: resume included (the trap). evener must not pick this.
	writeFile(t, dir, ".codex-plugin/plugin.json", `{"name":"dual-flavor-codex","hooks":"./hooks/hooks-codex.json"}`)
	writeFile(t, dir, "hooks/hooks-codex.json", `{"hooks":{"SessionStart":[{"matcher":"startup|resume|clear","hooks":[{"type":"command","command":"echo codex-bootstrap"}]}]}}`)

	client := llm.NewClient()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	client.Register(adapter)
	workDir := t.TempDir()
	stateDir := t.TempDir()
	cfg := SessionConfig{PluginDirs: []string{dir}, StateDir: stateDir}

	fresh, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	// Fresh startup fires the Claude bootstrap exactly once.
	if got := fresh.SteeringQueueSnapshot(); len(got) != 0 {
		t.Fatalf("bootstrap still queued: %+v", got)
	}
	if got := fresh.delegateModelHistorySnapshot(); len(got) != 2 || got[0].Kind != schema.TurnHookCompleted || got[1].Kind != schema.TurnSteering || !strings.Contains(got[1].Message.Text(), "claude-bootstrap") {
		t.Fatal("expected Claude bootstrap after hook completion")
	}
	fresh.appendTurn(schema.TurnUserInput, llm.User("hello"))
	fresh.Close()

	meta := schema.SessionMeta{ID: fresh.id, ProfileID: "openai", Model: "gpt-5.2", Config: cfg.toSnapshot(), TurnCount: 1}
	restored, err := RestoreSessionFromMeta(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workDir), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer restored.Close()
	// A resume leaves its SessionStart hooks to the next user turn.
	if _, err := restored.ProcessInput(t.Context(), "carry on", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) == 0 {
		t.Fatal("the resumed turn made no request")
	}
	var count int
	for _, msg := range requests[0].Messages {
		count += strings.Count(msg.Text(), "claude-bootstrap")
		if strings.Contains(msg.Text(), "codex-bootstrap") {
			t.Fatalf("unexpected Codex bootstrap: %q", msg.Text())
		}
	}
	if count != 1 {
		t.Fatalf("resumed Claude bootstrap count = %d, want 1", count)
	}
}

// loadPluginDirs loads every dir as a plugin and fails the test if any is
// skipped.
func loadPluginDirs(t *testing.T, dirs []string) []plugin.Instance {
	t.Helper()
	plugins, skipped := plugin.LoadAllFailSoft(dirs)
	if len(skipped) != 0 {
		t.Fatalf("plugins skipped: %+v", skipped)
	}
	return plugins
}

// TestPluginLoadedData_PopulatedByInitPlugins verifies that the PLUGIN_LOADED
// event emitted by initPlugins correctly reflects the actual plugin content —
// name, dir, skill count, agent count, and manifest flavor. This exercises the
// production mapping in session_plugins.go, not just struct field reads.
func TestPluginLoadedData_PopulatedByInitPlugins(t *testing.T) {
	t.Parallel()
	dir := makePluginDir(t, "count-plugin")

	// Add 2 skills.
	for _, name := range []string{"alpha", "beta"} {
		writeFile(t, dir, filepath.Join("skills", name, "SKILL.md"), "---\nname: "+name+"\ndescription: test\n---\nbody")
	}

	// Add 1 agent.
	writeFile(t, dir, "agents/helper.md", "---\nname: helper\ndescription: A helper agent\nmodel: gpt-4\ncolor: blue\n---\nYou are a helper.")

	client := llm.NewClient()
	workDir := t.TempDir()
	cfg := SessionConfig{PluginDirs: []string{dir}}
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.Close()

	var got *events.PluginLoadedData
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.PluginLoadedData); ok && d.Name == "count-plugin" {
			got = &d
		}
	}
	if got == nil {
		t.Fatal("no PLUGIN_LOADED event emitted for count-plugin")
	}
	if got.Name != "count-plugin" {
		t.Errorf("Name = %q, want %q", got.Name, "count-plugin")
	}
	if got.Dir != dir {
		t.Errorf("Dir = %q, want %q", got.Dir, dir)
	}
	if got.SkillCount != 2 {
		t.Errorf("SkillCount = %d, want 2", got.SkillCount)
	}
	if got.AgentCount != 1 {
		t.Errorf("AgentCount = %d, want 1", got.AgentCount)
	}
	if got.ManifestFlavor != "claude" {
		t.Errorf("ManifestFlavor = %q, want %q", got.ManifestFlavor, "claude")
	}
}

// TestPluginLoad_AllComponentKinds loads a plugin that has every component
// kind and checks each one arrives namespaced under the plugin's name.
func TestPluginLoad_AllComponentKinds(t *testing.T) {
	t.Parallel()
	dir := buildFullTestPlugin(t)

	lp, err := plugin.Load(dir)
	if err != nil {
		t.Fatalf("plugin.Load: %v", err)
	}

	if lp.Manifest.Name != "fixture-plugin" {
		t.Errorf("Name = %q", lp.Manifest.Name)
	}
	if lp.Manifest.Version != "2.0.0" {
		t.Errorf("Version = %q", lp.Manifest.Version)
	}
	if lp.Dir != dir {
		t.Errorf("Dir = %q, want %q", lp.Dir, dir)
	}

	// Skills (2, namespaced)
	if len(lp.Skills) != 2 {
		t.Errorf("Skills count = %d, want 2; got: %v", len(lp.Skills), skillNames(lp.Skills))
	}
	if _, ok := lp.Skills["fixture-plugin:code-review"]; !ok {
		t.Error("missing skill fixture-plugin:code-review")
	}
	mathHelper, ok := lp.Skills["fixture-plugin:math-helper"]
	if !ok {
		t.Fatal("missing skill fixture-plugin:math-helper")
	}
	if mathHelper.Description != "Helps with math problems" {
		t.Errorf("skill description = %q", mathHelper.Description)
	}
	body, err := loadSkillBody(mathHelper)
	if err != nil {
		t.Fatalf("loadSkillBody: %v", err)
	}
	if !strings.Contains(body, "step-by-step solutions") {
		t.Errorf("skill body not loaded from the plugin's SKILL.md: %q", body)
	}

	// Agents (2, namespaced)
	if len(lp.Agents) != 2 {
		t.Errorf("Agents count = %d, want 2", len(lp.Agents))
	}
	analyzer := lp.Agents["fixture-plugin:analyzer"]
	if analyzer.Description != "Analyzes code structure" {
		t.Errorf("analyzer Description = %q", analyzer.Description)
	}
	if analyzer.PluginName != "fixture-plugin" {
		t.Errorf("analyzer PluginName = %q", analyzer.PluginName)
	}
	if analyzer.Model != "inherit" {
		t.Errorf("analyzer Model = %q", analyzer.Model)
	}
	if analyzer.Color != "green" {
		t.Errorf("analyzer Color = %q", analyzer.Color)
	}
	// Claude Code tool names are mapped to evener's.
	if !slices.Equal(slices.Sorted(slices.Values(analyzer.Tools)), []string{"glob", "grep", "read_file"}) {
		t.Errorf("analyzer tools = %v, want glob, grep, read_file", analyzer.Tools)
	}

	// Writer agent: defaults
	writer := lp.Agents["fixture-plugin:writer"]
	if writer.Model != "inherit" {
		t.Errorf("writer Model = %q, want inherit (default)", writer.Model)
	}
	if writer.Color != "blue" {
		t.Errorf("writer Color = %q, want blue (default)", writer.Color)
	}
	if len(writer.Tools) != 0 {
		t.Errorf("writer Tools = %v, want empty", writer.Tools)
	}

	// Plugin agents reach the prompt's available-agents input.
	entries := availableAgentEntriesForTest(t, lp.Agents, -1, nil)
	if !slices.ContainsFunc(entries, func(e agentEntry) bool {
		return e.Name == "fixture-plugin:analyzer" && e.Description == "Analyzes code structure"
	}) {
		t.Errorf("available agents = %+v, want fixture-plugin:analyzer with its description", entries)
	}

	// MCP configs (1, namespaced)
	if len(lp.MCPConfigs) != 1 {
		t.Fatalf("MCP configs = %d, want 1", len(lp.MCPConfigs))
	}
	if lp.MCPConfigs[0].Name != "plugin_fixture-plugin_test-echo" {
		t.Errorf("MCP name = %q", lp.MCPConfigs[0].Name)
	}
	if lp.MCPConfigs[0].Command != intg_buildMCPServer(t) {
		t.Errorf("MCP command = %q", lp.MCPConfigs[0].Command)
	}

	// Hooks (3 events)
	if len(lp.Hooks) != 3 {
		t.Errorf("Hook events = %d, want 3 (SessionStart, PreToolUse, Stop)", len(lp.Hooks))
	}
	for _, event := range []plugin.HookEvent{plugin.HookSessionStart, plugin.HookPreToolUse, plugin.HookStop} {
		if _, ok := lp.Hooks[event]; !ok {
			t.Errorf("missing %s hooks", event)
		}
	}

	// A second plugin loads alongside it.
	plugins := loadPluginDirs(t, []string{dir, makePluginDir(t, "second-plugin")})
	if len(plugins) != 2 {
		t.Errorf("got %d plugins, want 2", len(plugins))
	}
}

// TestPluginMCPServer_ServesToolsOverStdio starts a plugin's MCP server through
// the real stdio transport and calls its tool.
func TestPluginMCPServer_ServesToolsOverStdio(t *testing.T) {
	t.Parallel()
	dir := buildFullTestPlugin(t)

	lp, err := plugin.Load(dir)
	if err != nil {
		t.Fatalf("plugin.Load: %v", err)
	}

	if len(lp.MCPConfigs) == 0 {
		t.Fatal("no MCP configs")
	}

	// Connect to the MCP server via stdio transport.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mgr, outcomes := mcp.NewManager(ctx, lp.MCPConfigs, nil)
	if len(outcomes) != 0 {
		t.Fatalf("mcp.NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	// Tool discovery
	defs := mgr.ToolDefinitions()
	if len(defs) == 0 {
		t.Fatal("no tools discovered from MCP server")
	}

	// Should have plugin_fixture-plugin_test-echo__echo
	var echoDef *llm.ToolDefinition
	for i, d := range defs {
		if strings.Contains(d.Name, "echo") {
			echoDef = &defs[i]
			break
		}
	}
	if echoDef == nil {
		names := make([]string, len(defs))
		for i, d := range defs {
			names[i] = d.Name
		}
		t.Fatalf("echo tool not found in MCP tools: %v", names)
	}
	if echoDef.Description != "Echoes the input message back to the caller" {
		t.Errorf("echo description = %q", echoDef.Description)
	}

	// Register tools and invoke
	reg := tool.NewRegistry()
	if err := mgr.RegisterTools(reg); err != nil {
		t.Fatalf("RegisterTools: %v", err)
	}

	if reg.Get(echoDef.Name) == nil {
		t.Fatalf("tool %q not in registry", echoDef.Name)
	}

	result := reg.ExecuteCall(ctx, nil, llm.ToolCallData{
		ID:        "call_1",
		Name:      echoDef.Name,
		Arguments: json.RawMessage(`{"message":"hello from evener"}`),
	})
	if result.IsError {
		t.Fatalf("tool call error: %s", result.Output)
	}
	if !strings.Contains(result.Output, "echo: hello from evener") {
		t.Errorf("unexpected output: %s", result.Output)
	}
}

// TestPluginHooks_RunTheirCommandScripts runs the fixture plugin's hook scripts
// through a hooks.Runner: the plugin root variable resolves to the script, the
// matcher selects hooks by evener tool name, exit code 2 denies, and every run
// reports start and end events.
func TestPluginHooks_RunTheirCommandScripts(t *testing.T) {
	t.Parallel()
	dir := buildFullTestPlugin(t)

	lp, err := plugin.Load(dir)
	if err != nil {
		t.Fatalf("plugin.Load: %v", err)
	}

	runner := newHookRunnerFromPlugin(lp)

	var evs []events.SessionEvent
	var mu sync.Mutex
	runner.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
		mu.Lock()
		evs = append(evs, events.SessionEvent{Kind: kind, Data: data})
		mu.Unlock()
	})

	// --- SessionStart ---
	startResult := runner.RunSessionStartFor(context.Background(), hooks.Input{
		SessionID:     "fixture",
		CWD:           dir,
		HookEventName: "SessionStart",
	}, plugin.SessionStartKindStartup)
	// session-start.sh outputs additionalContext, which routes to model context.
	if !slices.ContainsFunc(startResult.ModelContext, func(msg string) bool {
		return strings.Contains(msg, "Fixture plugin loaded")
	}) {
		t.Errorf("SessionStart context injection missing, got: %v", startResult.ModelContext)
	}
	// The script also leaves a marker, so the command ran even if its output
	// were ignored.
	if _, err := os.Stat(filepath.Join(dir, "hooks", "scripts", "session-started")); err != nil {
		t.Errorf("SessionStart hook did not run its script: %v", err)
	}

	// --- PreToolUse (safe path) ---
	safeResult := runner.RunPreToolUse(context.Background(), hooks.Input{
		SessionID:     "fixture",
		CWD:           dir,
		HookEventName: "PreToolUse",
		ToolName:      "write_file",
		ToolInput:     map[string]any{"file_path": "/tmp/safe.txt", "content": "hello"},
	})
	if safeResult.Denied {
		t.Errorf("safe path should not be denied: %s", safeResult.DenyMessage)
	}

	// --- PreToolUse (dangerous path: the script exits 2) ---
	dangerousResult := runner.RunPreToolUse(context.Background(), hooks.Input{
		SessionID:     "fixture",
		CWD:           dir,
		HookEventName: "PreToolUse",
		ToolName:      "write_file",
		ToolInput:     map[string]any{"file_path": "/tmp/dangerous-file.txt", "content": "bad"},
	})
	if !dangerousResult.Denied {
		t.Errorf("dangerous path should be denied, DenyMessage: %q", dangerousResult.DenyMessage)
	}
	if !strings.Contains(dangerousResult.DenyMessage, "dangerous") {
		t.Errorf("DenyMessage should carry the script's stderr, got: %q", dangerousResult.DenyMessage)
	}

	// --- PreToolUse for a tool the matcher (Write|Edit) does not name ---
	// shell maps to Bash, which the matcher excludes, so the script never runs
	// and the dangerous input goes through.
	unmatchedResult := runner.RunPreToolUse(context.Background(), hooks.Input{
		SessionID:     "fixture",
		CWD:           dir,
		HookEventName: "PreToolUse",
		ToolName:      "shell",
		ToolInput:     map[string]any{"command": "echo dangerous"},
	})
	if unmatchedResult.Denied {
		t.Errorf("a tool outside the matcher must not run the hook: %s", unmatchedResult.DenyMessage)
	}

	// --- Stop hook (should approve) ---
	stopResult := runner.RunStop(context.Background(), hooks.Input{
		SessionID:     "fixture",
		CWD:           dir,
		HookEventName: "Stop",
	})
	if stopResult.Blocked {
		t.Errorf("stop hook should approve, got blocked: %s", stopResult.BlockReason)
	}

	// 4 hook runs: SessionStart, PreToolUse (safe), PreToolUse (dangerous), Stop.
	// The unmatched shell call runs nothing.
	mu.Lock()
	defer mu.Unlock()
	hookStarts := 0
	var exitCodes []int
	for _, ev := range evs {
		switch ev.Kind {
		case events.EventHookStart:
			hookStarts++
		case events.EventHookEnd:
			end, ok := ev.Data.(events.HookEndData)
			if !ok {
				t.Fatalf("EventHookEnd payload has unexpected type %T", ev.Data)
			}
			exitCodes = append(exitCodes, end.ExitCode)
		}
	}
	if hookStarts != 4 {
		t.Errorf("HookStart events = %d, want 4", hookStarts)
	}
	if want := []int{0, 0, 2, 0}; !slices.Equal(exitCodes, want) {
		t.Errorf("HookEnd exit codes = %v, want %v", exitCodes, want)
	}
}

// TestPluginAgentTools_RestrictTheRegistry applies a loaded plugin agent's
// tool list to a registry: the agent's tools survive, communicate always does,
// and everything else goes.
func TestPluginAgentTools_RestrictTheRegistry(t *testing.T) {
	t.Parallel()
	lp, err := plugin.Load(buildFullTestPlugin(t))
	if err != nil {
		t.Fatalf("plugin.Load: %v", err)
	}

	reg := tool.NewRegistry()
	for _, name := range []string{"read_file", "grep", "glob", "shell", "write_file", "edit_file", "communicate"} {
		if err := reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{Name: name, Description: name},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return "ok", nil
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	allowed := make(map[string]bool)
	for _, name := range lp.Agents["fixture-plugin:analyzer"].Tools {
		allowed[name] = true
	}
	reg.Restrict(allowed, "")

	want := map[string]bool{"read_file": true, "grep": true, "glob": true, "communicate": true}
	if got := reg.RegisteredNames(); !maps.Equal(got, want) {
		t.Errorf("tools after restriction = %v, want %v", got, want)
	}
}

// TestSession_PluginAgentsReachTheSystemPrompt loads a plugin directory into a
// session and checks its agents appear in the system prompt the model receives.
func TestSession_PluginAgentsReachTheSystemPrompt(t *testing.T) {
	t.Parallel()
	pluginDir := buildFullTestPlugin(t)
	workDir := t.TempDir()

	// Report the verdict through a synthetic communicate tool call so the
	// session returns it from ProcessInput.
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		sysPrompt := ""
		for _, msg := range req.Messages {
			if msg.Role == llm.RoleSystem {
				sysPrompt = msg.Text()
				break
			}
		}
		if !strings.Contains(sysPrompt, "fixture-plugin:analyzer") {
			return agenttest.FinalResponse("FAIL: missing fixture-plugin:analyzer")
		}
		if !strings.Contains(sysPrompt, "fixture-plugin:writer") {
			return agenttest.FinalResponse("FAIL: missing fixture-plugin:writer")
		}
		return agenttest.FinalResponse("PASS: plugin agents in system prompt")
	})

	c := llm.NewClient()
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		PluginDirs: []string{pluginDir},
		MaxTurns:   2,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result, err := sess.ProcessInput(ctx, "hello", nil)
	sess.Close()

	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(result, "PASS") {
		t.Errorf("system prompt check failed: %s", result)
	}
}

// newPluginOpenAISession starts a gpt-5.2 local session with an isolated
// StateDir and registers Close on t.Cleanup.
func newPluginOpenAISession(t *testing.T, c *llm.Client, dir string, cfg SessionConfig) *Session {
	t.Helper()
	if cfg.StateDir == "" {
		cfg.StateDir = t.TempDir()
	}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

func TestSpawnAgent_UnknownPluginAgentType(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{
		name: "openai",
	})

	sess := newPluginOpenAISession(t, c, dir, SessionConfig{
		MaxSubagentDepth: 2,
	})

	// No pluginAgents registered, so any agent_type should fail
	result := sess.createDelegate(context.Background(), delegateArgs{Task: "do something", AgentType: "nonexistent:agent"})
	if result.Err == nil {
		t.Fatal("expected error for unknown agent_type")
	}
	if result.DelegateID != "" {
		t.Errorf("a refused create minted delegate %q", result.DelegateID)
	}
}

func TestSpawnAgent_PluginAgentType_SystemPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// Track what system prompt the subagent's LLM request uses
	var subagentSystemPrompt string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		// This is the subagent's first LLM call
		for _, m := range req.Messages {
			if m.Role == llm.RoleSystem {
				subagentSystemPrompt = m.Text()
			}
		}
		return llm.Response{
			Message: llm.Assistant("done"),
		}
	})
	c.Register(adapter)

	sess := newPluginOpenAISession(t, c, dir, SessionConfig{
		MaxSubagentDepth: 2,
	})

	// Register a plugin agent
	sess.plugins.agents = map[string]plugin.Agent{
		"my-plugin:reviewer": {
			Name:         "reviewer",
			Description:  "Code reviewer",
			Model:        "inherit",
			SystemPrompt: "You are a code review specialist. Focus on correctness.",
			PluginName:   "my-plugin",
		},
	}

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "review this code", AgentType: "my-plugin:reviewer"})

	// Wait for the subagent to complete
	waitForRuntimeSubagent(t, sess, agentID)

	// The subagent's system prompt should contain the plugin agent's system prompt
	if !strings.Contains(subagentSystemPrompt, "code review specialist") {
		t.Errorf("subagent system prompt should contain plugin agent prompt, got:\n%s", subagentSystemPrompt)
	}
}

func TestSpawnAgent_PluginAgentType_Model(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		agentKey     string
		agentName    string
		description  string
		model        string
		systemPrompt string
		prompt       string
		wantModel    string
		wantPrefix   string
	}{
		{
			name:         "override",
			agentKey:     "my-plugin:fast-agent",
			agentName:    "fast-agent",
			description:  "Fast agent",
			model:        "gpt-4.1-nano",
			systemPrompt: "You are fast.",
			prompt:       "do it fast",
			wantModel:    "gpt-4.1-nano",
			wantPrefix:   "",
		},
		{
			name:         "inherit",
			agentKey:     "my-plugin:helper",
			agentName:    "helper",
			description:  "Helper agent",
			model:        "inherit",
			systemPrompt: "You help.",
			prompt:       "help me",
			wantModel:    "gpt-5.2",
			wantPrefix:   "parent model ",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c := llm.NewClient()

			var subagentModel string
			// Built in place at each registration rather than copied from one
			// value: fakeAdapter carries a sync.Mutex, and only the closure
			// (which captures subagentModel) has to be shared between them.
			steps := []func(req llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					subagentModel = req.Model
					return llm.Response{Message: llm.Assistant("done")}
				},
			}
			if tc.name == "override" {
				lister := newFakeEnumerableAdapter("openai", "gpt-5.2", "gpt-4.1-nano")
				lister.setSteps(steps)
				// gpt-4.1-nano is a catalog row of the openai provider, so the
				// registry can name an instance that serves it.
				c = registryClient(t, map[string]registry.Provider{
					"openai": {Base: "openai", APIKey: "k"},
				}, lister)
			} else {
				c.Register(newFakeAdapter("openai", steps...))
			}

			sess := newPluginOpenAISession(t, c, dir, SessionConfig{
				MaxSubagentDepth: 2,
			})

			sess.plugins.agents = map[string]plugin.Agent{
				tc.agentKey: {
					Name:         tc.agentName,
					Description:  tc.description,
					Model:        tc.model,
					SystemPrompt: tc.systemPrompt,
					PluginName:   "my-plugin",
				},
			}

			agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: tc.prompt, AgentType: tc.agentKey})
			waitForRuntimeSubagent(t, sess, agentID)

			// The subagent's LLM request should use the resolved model.
			if subagentModel != tc.wantModel {
				t.Errorf("subagent model = %q, want %s%q", subagentModel, tc.wantPrefix, tc.wantModel)
			}
		})
	}
}

// TestSpawnAgent_PluginModelAvailability drives the plugin-agent model rule
// end to end on an instance that serves some ids and not others: a served id is
// taken as-is, and an id nothing serves warns and falls back to the explicit
// override.
func TestSpawnAgent_PluginModelAvailability(t *testing.T) {
	t.Parallel()
	const agentType = "my-plugin:reviewer"

	spawn := func(t *testing.T, pluginModel string) (*Session, *fakeEnumerableAdapter) {
		t.Helper()
		dir := t.TempDir()
		adapter := newFakeEnumerableAdapter("kimi-anthropic-api", "k3", "k3-turbo")
		c := registryClient(t, map[string]registry.Provider{
			"kimi-anthropic-api": {Base: "moonshotai", APIKey: "k", Models: modelRows("k3", "k3-turbo")},
		}, adapter)

		sess, err := NewSession(
			c,
			withTestSessionNamer(c, resolveTestProfile("kimi-anthropic-api", map[string]registry.Provider{
				"kimi-anthropic-api": {Base: "moonshotai", APIKey: "k", Models: modelRows("k3", "k3-turbo")},
			}, "k3")),
			execenv.NewLocalExecutionEnvironment(dir),
			SessionConfig{MaxSubagentDepth: 2, StateDir: t.TempDir()},
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Close)

		sess.plugins.agents = map[string]plugin.Agent{
			agentType: {
				Name:         "reviewer",
				Model:        pluginModel,
				SystemPrompt: "Review the code.",
				PluginName:   "my-plugin",
			},
		}

		agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "review this", Model: "k3", AgentType: agentType})
		waitForRuntimeSubagent(t, sess, agentID)
		return sess, adapter
	}

	childModels := func(t *testing.T, adapter *fakeEnumerableAdapter) []string {
		t.Helper()
		requests := adapter.Requests()
		if len(requests) == 0 {
			t.Fatal("child made no provider request")
		}
		models := make([]string, 0, len(requests))
		for _, req := range requests {
			if req.Provider != "kimi-anthropic-api" {
				t.Errorf("child request provider = %q, want kimi-anthropic-api", req.Provider)
			}
			models = append(models, req.Model)
		}
		return models
	}

	drainWarnings := func(sess *Session) []events.WarningData {
		var warnings []events.WarningData
		for {
			select {
			case ev := <-sess.Events():
				if warning, ok := ev.Data.(events.WarningData); ok {
					warnings = append(warnings, warning)
				}
			default:
				return warnings
			}
		}
	}

	// Positive control: an id the session's own instance serves is taken
	// without any fallback, so a resolver that answered "unavailable" for
	// everything would fail here.
	t.Run("served plugin model is taken", func(t *testing.T) {
		t.Parallel()
		sess, adapter := spawn(t, "k3-turbo")
		for _, model := range childModels(t, adapter) {
			if model != "k3-turbo" {
				t.Errorf("child request model = %q, want the served plugin model k3-turbo", model)
			}
		}
		if warnings := drainWarnings(sess); len(warnings) != 0 {
			t.Fatalf("buffered warnings = %+v, want none for a served plugin model", warnings)
		}
	})

	t.Run("unserved plugin model falls back to the explicit override", func(t *testing.T) {
		t.Parallel()
		sess, adapter := spawn(t, "sonnet")
		for _, model := range childModels(t, adapter) {
			if model != "k3" {
				t.Errorf("child request model = %q, want the explicit override k3", model)
			}
		}
		warnings := drainWarnings(sess)
		if len(warnings) != 1 {
			t.Fatalf("buffered warnings = %d, want 1: %+v", len(warnings), warnings)
		}
		for _, text := range []string{"my-plugin", agentType, "sonnet", "unavailable", "kimi-anthropic-api"} {
			if !strings.Contains(warnings[0].Message, text) {
				t.Errorf("warning %q does not contain %q", warnings[0].Message, text)
			}
		}
	})
}

func TestSpawnAgent_AvailablePluginModelWins(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	adapter := newFakeEnumerableAdapter("anthropic", "claude-opus-4-6", "claude-sonnet-4-6")
	c := registryClient(t, map[string]registry.Provider{
		"anthropic": {Base: "anthropic", APIKey: "k", Models: map[string]registry.Model{
			"claude-opus-4-6":   {},
			"claude-sonnet-4-6": {},
		}},
	}, adapter)

	sess, err := NewSession(
		c,
		withTestSessionNamer(c, newAnthropicProfile("claude-opus-4-6")),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{MaxSubagentDepth: 2, StateDir: t.TempDir()},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	const agentType = "my-plugin:reviewer"
	sess.plugins.agents = map[string]plugin.Agent{
		agentType: {
			Name:         "reviewer",
			Model:        "claude-sonnet-4-6",
			SystemPrompt: "Review the code.",
			PluginName:   "my-plugin",
		},
	}

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "review this", Model: "claude-opus-4-6", AgentType: agentType})
	waitForRuntimeSubagent(t, sess, agentID)

	requests := adapter.Requests()
	if len(requests) == 0 {
		t.Fatal("child made no provider request")
	}
	for _, req := range requests {
		if req.Provider != "anthropic" {
			t.Errorf("child request provider = %q, want anthropic", req.Provider)
		}
		if req.Model != "claude-sonnet-4-6" {
			t.Errorf("child request model = %q, want claude-sonnet-4-6", req.Model)
		}
	}
}

func TestSpawnAgent_PluginAgentType_RestrictsTools(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentToolNames []string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, td := range req.Tools {
			subagentToolNames = append(subagentToolNames, td.Name)
		}
		return llm.Response{Message: llm.Assistant("done")}
	})
	c.Register(adapter)

	sess := newPluginOpenAISession(t, c, dir, SessionConfig{
		MaxSubagentDepth: 2,
		testOnly:         testConfig{sandboxProber: bwrapCapableProber(dir)},
	})

	sess.plugins.agents = map[string]plugin.Agent{
		"my-plugin:reader": {
			Name:         "reader",
			Description:  "Read-only agent",
			Model:        "inherit",
			Tools:        []string{"read_file", "grep"},
			SystemPrompt: "You only read files.",
			PluginName:   "my-plugin",
		},
	}

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "read the code", AgentType: "my-plugin:reader"})
	waitForRuntimeSubagent(t, sess, agentID)

	// The subagent should only have read_file, grep, the recovery reader required
	// by those generically limited text tools, and the tools every subagent always
	// keeps: task_list, compact_context, use_skill, job_list, job_status,
	// job_stop, job_watch, and communicate.
	allowed := map[string]bool{"read_file": true, "grep": true, "read_transcript": true, "task_list": true, "compact_context": true, "use_skill": true, "job_list": true, "job_status": true, "job_stop": true, "job_watch": true, "communicate": true}

	// The allowlist uses canonical names. ToolDefinitions returns provider
	// names, so check the registry before that mapping.
	sub := sess.getSub(agentID)
	if sub == nil {
		t.Fatal("subagent not found")
	}
	regNames := sub.sess.reg.Names()
	for _, name := range regNames {
		if name == "tool_search" && sub.sess.hasDeferredToolsLocked() {
			continue
		}
		if !allowed[name] {
			t.Errorf("unexpected tool %q in restricted subagent (allowed: read_file, grep, read_transcript, task_list, compact_context, use_skill, job_list, job_status, job_stop, job_watch, communicate)", name)
		}
	}
	// Ensure the allowed tools are present
	for name := range allowed {
		if sub.sess.reg.Get(name) == nil {
			t.Errorf("expected tool %q to be present in restricted subagent", name)
		}
	}
}

func TestPluginAgentSummaryMatchesEffectiveToolCeiling(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newPluginOpenAISession(t, c, dir, SessionConfig{
		MaxSubagentDepth: 2,
	})

	const connectedMCP = "plugin_superpowers_chrome_chrome__use_browser"
	const disconnectedMCP = "plugin_offline_svc__missing"
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: connectedMCP, Description: "browser", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return "ok", nil
		},
	}); err != nil {
		t.Fatalf("Register(%s): %v", connectedMCP, err)
	}

	parsed, err := plugin.ParseAgent([]byte(`---
name: browser-user
description: Browser analysis agent
tools: Read, Grep, Glob, Skill, mcp__plugin_superpowers-chrome_chrome__use_browser, mcp__plugin_offline_svc__missing
---
Inspect browser content.
`), "superpowers-chrome")
	if err != nil {
		t.Fatalf("ParseAgent: %v", err)
	}
	sess.plugins.agents["superpowers-chrome:browser-user"] = parsed

	toolNames := sess.defaultToolNamesForAgent(parsed)
	for _, want := range []string{"use_skill", connectedMCP, "read_transcript"} {
		if !slices.Contains(toolNames, want) {
			t.Errorf("defaultToolNamesForAgent = %v, missing %s", toolNames, want)
		}
	}
	for _, unwanted := range []string{"Skill", "mcp__plugin_superpowers-chrome_chrome__use_browser", disconnectedMCP} {
		if slices.Contains(toolNames, unwanted) {
			t.Errorf("defaultToolNamesForAgent = %v, unexpectedly advertised %s", toolNames, unwanted)
		}
	}
}

func TestSpawnAgent_PluginAgentType_AllowanceGated(t *testing.T) {
	t.Parallel()
	coordinatorAgent := plugin.Agent{
		Name:         "coordinator",
		Description:  "Delegates to agents",
		Model:        "inherit",
		Tools:        []string{"read_file", "delegate"},
		SystemPrompt: "You coordinate by delegating.",
		PluginName:   "my-plugin",
	}

	// Case 1: allowance 0 (leaf session) — spawn must be rejected.
	t.Run("rejected at allowance 0", func(t *testing.T) {
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})

		sess := newPluginOpenAISession(t, c, dir, SessionConfig{
			MaxSubagentDepth: 1,
		})

		// Force allowance to 0 to simulate a leaf that cannot delegate.
		sess.mu.Lock()
		sess.delegationAllowance = 0
		sess.mu.Unlock()

		sess.plugins.agents = map[string]plugin.Agent{"my-plugin:coordinator": coordinatorAgent}

		result := sess.createDelegate(context.Background(), delegateArgs{Task: "try to coordinate", AgentType: "my-plugin:coordinator"})
		if result.Err == nil {
			t.Fatal("expected delegation rejection at allowance 0")
		}
		if result.DelegateID != "" {
			t.Errorf("a refused create minted delegate %q", result.DelegateID)
		}
	})

	// Case 2: allowance > 0 (root session, MaxSubagentDepth 2) — spawn must succeed.
	t.Run("spawnable at allowance > 0", func(t *testing.T) {
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("done")}
		}))

		sess := newPluginOpenAISession(t, c, dir, SessionConfig{
			MaxSubagentDepth: 2,
			testOnly:         testConfig{sandboxProber: bwrapCapableProber(dir)},
		})

		sess.plugins.agents = map[string]plugin.Agent{"my-plugin:coordinator": coordinatorAgent}

		agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "try to coordinate", AgentType: "my-plugin:coordinator"})
		waitForRuntimeSubagent(t, sess, agentID)
	})
}

func TestSpawnAgent_PluginAgentType_InjectsSkillContent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentSystemPrompt string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, m := range req.Messages {
			if m.Role == llm.RoleSystem {
				subagentSystemPrompt = m.Text()
			}
		}
		return llm.Response{Message: llm.Assistant("done")}
	})
	c.Register(adapter)

	sess := newPluginOpenAISession(t, c, dir, SessionConfig{
		MaxSubagentDepth: 2,
	})

	// Create a temp skill directory with a SKILL.md
	skillDir := filepath.Join(dir, "skills", "test-skill")
	os.MkdirAll(skillDir, 0755)
	os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: test-skill\ndescription: A test skill\n---\nThis is the test skill body content for injection.\n"), 0644)

	// Register the skill in the session's skills map
	sess.skills.Catalog().Entries["test-skill"] = skill.Descriptor{CatalogName: "test-skill", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{
		Name:        "test-skill",
		Description: "A test skill",
		Dir:         skillDir,
		SkillFile:   filepath.Join(skillDir, "SKILL.md"),
	}}

	// Register a plugin agent that references this skill
	sess.plugins.agents = map[string]plugin.Agent{
		"my-plugin:test-eng": {
			Name:         "test-eng",
			Description:  "Test engineer",
			Model:        "inherit",
			Skills:       []string{"test-skill"},
			SystemPrompt: "You are a test engineer.",
			PluginName:   "my-plugin",
		},
	}

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "write tests", AgentType: "my-plugin:test-eng"})
	waitForRuntimeSubagent(t, sess, agentID)

	// The subagent's system prompt should contain the injected skill body
	if !strings.Contains(subagentSystemPrompt, "test skill body content for injection") {
		t.Errorf("subagent system prompt should contain skill body, got:\n%s", subagentSystemPrompt)
	}
	// Also should still contain the agent's own system prompt
	if !strings.Contains(subagentSystemPrompt, "test engineer") {
		t.Errorf("subagent system prompt should contain agent system prompt, got:\n%s", subagentSystemPrompt)
	}
}

func TestCoordinatorWorkflowUsesDelegateSend(t *testing.T) {
	t.Parallel()
	coord := coordinatorWorkflowAgentForTest(t, "coordinator")
	if !hasString(coord.Tools, "delegate_send") {
		t.Fatalf("coordinator tools = %+v, want delegate_send", coord.Tools)
	}
	if hasString(coord.Tools, "job_send_message") {
		t.Fatalf("coordinator tools = %+v, must not include removed job_send_message", coord.Tools)
	}
	if !strings.Contains(coord.SystemPrompt, "delegate_send") {
		t.Fatalf("coordinator prompt should mention delegate_send:\n%s", coord.SystemPrompt)
	}
	if !strings.Contains(coord.SystemPrompt, "delegate_id") {
		t.Fatalf("coordinator prompt should mention delegate_id follow-up:\n%s", coord.SystemPrompt)
	}
	if strings.Contains(coord.SystemPrompt, "job_send_message") {
		t.Fatalf("coordinator prompt must not advertise removed job_send_message:\n%s", coord.SystemPrompt)
	}
}

func TestPluginSelectionHistoricalSnapshotPreservesDirs(t *testing.T) {
	t.Parallel()
	const fixture = `{"max_tool_rounds_per_input":17,"plugin_dirs":["/historical/alpha","/historical/beta"]}`
	var snapshot schema.ConfigSnapshot
	if err := json.Unmarshal([]byte(fixture), &snapshot); err != nil {
		t.Fatalf("decode historical snapshot: %v", err)
	}
	got := configFromSnapshot(snapshot).PluginDirs
	want := []string{"/historical/alpha", "/historical/beta"}
	if !slices.Equal(got, want) {
		t.Fatalf("historical PluginDirs = %v, want %v", got, want)
	}
}

func TestPluginSelectionRestorePreservesPersistedDirs(t *testing.T) {
	t.Parallel()
	pluginDir := makePluginDir(t, "restore-selected")
	stateDir := t.TempDir()
	workDir := t.TempDir()
	config := SessionConfig{
		PluginDirs: []string{pluginDir},
		StateDir:   stateDir,
		testOnly:   testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	source, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), config)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	meta := source.Meta()
	source.Close()

	restoreClient := llm.NewClient()
	restoreClient.Register(&fakeAdapter{name: "openai"})
	restored, err := RestoreSessionFromMetaWithConfig(
		restoreClient,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workDir),
		meta,
		RestoreSessionConfig{StateDir: stateDir, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()
	if !slices.Equal(restored.cfg.PluginDirs, []string{pluginDir}) {
		t.Fatalf("restored PluginDirs = %v, want [%q]", restored.cfg.PluginDirs, pluginDir)
	}
	status := restored.DetailedStatus()
	if len(status.Plugins) != 1 || status.Plugins[0].Name != "restore-selected" {
		t.Fatalf("restored plugins = %+v", status.Plugins)
	}
}

func writePluginSelectionFixture(t *testing.T, dir, name, hookMarker, mcpServer, mcpMarker string) {
	t.Helper()
	manifest := `{"name":"` + name + `","hooks":{"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"touch ` + hookMarker + `"}]}]},"mcpServers":{"` + name + `-mcp":{"command":"` + mcpServer + `","args":["` + mcpMarker + `"]}}}`
	writeFile(t, dir, ".claude-plugin/plugin.json", manifest)
	mkdir(t, dir, "commands/hello")
	writeFile(t, dir, "commands/hello.md", "hello command")
	writeFile(t, dir, "agents/reviewer.md", "---\nname: reviewer\ndescription: reviewer\n---\nReview")
	writeFile(t, dir, "skills/one/SKILL.md", "---\nname: one\ndescription: one\n---\nSkill")
}

func TestPluginSelectionExcludedContributionsDoNotInitialize(t *testing.T) {
	workDir := t.TempDir()
	selectedDir := filepath.Join(workDir, "selected")
	excludedDir := filepath.Join(workDir, "excluded")
	selectedHook := filepath.Join(workDir, "selected-hook-marker")
	excludedHook := filepath.Join(workDir, "excluded-hook-marker")
	selectedMCP := filepath.Join(workDir, "selected-mcp-marker")
	excludedMCP := filepath.Join(workDir, "excluded-mcp-marker")
	mcpServer := intg_buildMCPServer(t)
	writePluginSelectionFixture(t, selectedDir, "selected", selectedHook, mcpServer, selectedMCP)
	writePluginSelectionFixture(t, excludedDir, "excluded", excludedHook, mcpServer, excludedMCP)

	resolution, err := plugins.NewManager(t.TempDir()).ResolveForLaunch(context.Background(), []string{selectedDir}, nil)
	if err != nil {
		t.Fatalf("ResolveForLaunch: %v", err)
	}
	if !slices.Equal(resolution.SelectedDirs, []string{selectedDir}) {
		t.Fatalf("selected dirs = %v, want [%q]", resolution.SelectedDirs, selectedDir)
	}

	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		PluginDirs: resolution.SelectedDirs,
		testOnly:   testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := context.Background()
	if _, err := sess.ProcessInput(ctx, "finish", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	ds := sess.DetailedStatus()
	if len(ds.Plugins) != 1 || ds.Plugins[0].Name != "selected" || ds.Plugins[0].SkillCount != 1 || ds.Plugins[0].AgentCount != 1 || ds.Plugins[0].HookCount != 1 || ds.Plugins[0].MCPCount != 1 {
		t.Fatalf("loaded plugin status = %+v", ds.Plugins)
	}
	selectedSkill := false
	for _, skill := range ds.Skills {
		if skill.Name == "selected:one" {
			selectedSkill = true
		}
		if skill.Name == "excluded:one" {
			t.Fatalf("excluded skill initialized: %+v", ds.Skills)
		}
	}
	if !selectedSkill {
		t.Fatalf("selected skill missing from status: %+v", ds.Skills)
	}
	if !slices.Contains(ds.Agents, "selected:reviewer") {
		t.Fatalf("selected agent missing from status: %+v", ds.Agents)
	}
	if slices.Contains(ds.Agents, "excluded:reviewer") {
		t.Fatalf("excluded agent initialized: %+v", ds.Agents)
	}
	if _, ok := sess.plugins.commands["selected:hello"]; !ok {
		t.Fatalf("selected command missing: %v", sess.plugins.commands)
	}
	if _, ok := sess.plugins.commands["excluded:hello"]; ok {
		t.Fatalf("excluded command initialized: %v", sess.plugins.commands)
	}
	if !slices.Contains(intg_toolDefNames(sess.mcp.ToolDefinitions()), "plugin_selected_selected_mcp__echo") || sess.reg.Get("plugin_selected_selected_mcp__echo") == nil {
		t.Fatalf("selected MCP tool missing: defs=%v registry=%v", intg_toolDefNames(sess.mcp.ToolDefinitions()), sess.reg.Names())
	}
	if slices.Contains(intg_toolDefNames(sess.mcp.ToolDefinitions()), "plugin_excluded_excluded_mcp__echo") || sess.reg.Get("plugin_excluded_excluded_mcp__echo") != nil {
		t.Fatalf("excluded MCP tool initialized: defs=%v registry=%v", intg_toolDefNames(sess.mcp.ToolDefinitions()), sess.reg.Names())
	}
	if !slices.Contains(sess.cfg.PluginDirs, selectedDir) || slices.Contains(sess.cfg.PluginDirs, excludedDir) {
		t.Fatalf("session PluginDirs = %v", sess.cfg.PluginDirs)
	}
	for _, cfg := range sess.plugins.mcpConfigs {
		if strings.Contains(cfg.Command, excludedMCP) || slices.Contains(cfg.Args, excludedMCP) {
			t.Fatalf("excluded MCP initialized: %+v", cfg)
		}
	}
	roots := SessionInfraRoots(sess.cfg, sess.currentEnv())
	if slices.Contains(roots, excludedDir) || slices.Contains(roots, filepath.Clean(excludedDir)) {
		t.Fatalf("excluded sandbox infrastructure path initialized: %v", roots)
	}
	if _, err := os.Stat(excludedHook); !os.IsNotExist(err) {
		t.Fatalf("excluded startup hook marker exists: %v", err)
	}
	if _, err := os.Stat(excludedMCP); !os.IsNotExist(err) {
		t.Fatalf("excluded MCP marker exists: %v", err)
	}
	sess.Close()
	var loaded []string
	for ev := range sess.Events() {
		if data, ok := ev.Data.(events.PluginLoadedData); ok {
			loaded = append(loaded, data.Name)
		}
	}
	if !slices.Equal(loaded, []string{"selected"}) {
		t.Fatalf("plugin diagnostics = %v, want [selected]", loaded)
	}
}

// makePluginDir creates a temp dir holding a minimal .claude-plugin/plugin.json
// for the named plugin and returns its resolved absolute path.
func makePluginDir(t *testing.T, name string) string {
	t.Helper()
	dir := testfs.CanonicalTempDir(t)
	writeFile(t, dir, ".claude-plugin/plugin.json", `{"name": "`+name+`"}`)
	return dir
}

// keys returns the keys of m in unspecified order.
func keys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// buildFullTestPlugin creates a plugin with every component kind in a temp
// directory: manifest, skills, agents (with and without a tools restriction),
// command hooks for SessionStart, PreToolUse and Stop, a stdio MCP server, and
// a command.
func buildFullTestPlugin(t *testing.T) string {
	t.Helper()
	dir := testfs.CanonicalTempDir(t)

	mcpServerPath := intg_buildMCPServer(t)

	// .claude-plugin/plugin.json
	writeFile(t, dir, ".claude-plugin/plugin.json", `{
		"name": "fixture-plugin",
		"version": "2.0.0",
		"description": "Full-featured fixture plugin",
		"license": "MIT",
		"keywords": ["test", "integration"]
	}`)

	// skills/math-helper/SKILL.md
	writeFile(t, dir, "skills/math-helper/SKILL.md", `---
name: math-helper
description: Helps with math problems
---
# Math Helper
Provide step-by-step solutions to math problems.`)

	// skills/code-review/SKILL.md
	writeFile(t, dir, "skills/code-review/SKILL.md", `---
name: code-review
description: Reviews code for quality
---
# Code Review
Check code for bugs and style issues.`)

	// agents/analyzer.md (has tools restriction + explicit model)
	writeFile(t, dir, "agents/analyzer.md", `---
name: analyzer
description: Analyzes code structure
model: inherit
color: green
tools:
  - Read
  - Grep
  - Glob
---
You are a code analyzer. Read files and report findings.`)

	// agents/writer.md (no tools restriction, no color — tests defaults)
	writeFile(t, dir, "agents/writer.md", `---
name: writer
description: Writes documentation
---
You are a documentation writer.`)

	// Hook scripts — written as files to avoid nested bash quoting issues.
	writeFile(t, dir, "hooks/scripts/session-start.sh", `#!/bin/bash
touch "$(dirname "$0")/session-started"
echo '{"hookSpecificOutput":{"additionalContext":"Fixture plugin loaded."}}'
`)
	writeFile(t, dir, "hooks/scripts/pre-tool-use.sh", `#!/bin/bash
input=$(cat)
if echo "$input" | grep -q dangerous; then
  echo "Blocked: dangerous path" >&2
  exit 2
fi
exit 0
`)
	writeFile(t, dir, "hooks/scripts/stop.sh", `#!/bin/bash
echo '{"decision":"approve"}'
`)

	// Make scripts executable
	for _, script := range []string{"session-start.sh", "pre-tool-use.sh", "stop.sh"} {
		if err := os.Chmod(filepath.Join(dir, "hooks", "scripts", script), 0755); err != nil {
			t.Fatal(err)
		}
	}

	// hooks/hooks.json references scripts via $CLAUDE_PLUGIN_ROOT
	writeFile(t, dir, "hooks/hooks.json", `{
		"hooks": {
			"SessionStart": [{
				"matcher": "startup|resume",
				"hooks": [{
					"type": "command",
					"command": "${CLAUDE_PLUGIN_ROOT}/hooks/scripts/session-start.sh"
				}]
			}],
			"PreToolUse": [{
				"matcher": "Write|Edit",
				"hooks": [{
					"type": "command",
					"command": "${CLAUDE_PLUGIN_ROOT}/hooks/scripts/pre-tool-use.sh"
				}]
			}],
			"Stop": [{
				"matcher": "*",
				"hooks": [{
					"type": "command",
					"command": "${CLAUDE_PLUGIN_ROOT}/hooks/scripts/stop.sh"
				}]
			}]
		}
	}`)

	// .mcp.json — stdio MCP server
	mcpJSON := fmt.Sprintf(`{
		"mcpServers": {
			"test-echo": {
				"command": %q
			}
		}
	}`, mcpServerPath)
	writeFile(t, dir, ".mcp.json", mcpJSON)

	// commands/greet.md — a Claude Code-shaped command file with no "name"
	// field (the filename is authoritative; see agent/plugin/commands.go).
	// It must load without error.
	writeFile(t, dir, "commands/greet.md", `---
description: Greets the user
---
Say hello to the user.`)

	return dir
}

func mkdir(t *testing.T, base string, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(base, path), 0755); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, base, path, content string) {
	t.Helper()
	mkdir(t, base, filepath.Dir(path))
	if err := os.WriteFile(filepath.Join(base, path), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// newHookRunnerFromPlugin returns a hooks.Runner holding the plugin's hooks.
func newHookRunnerFromPlugin(p plugin.Instance) *hooks.Runner {
	runner := hooks.NewRunner(nil, "")
	for event, eventHooks := range p.Hooks {
		runner.Add(event, eventHooks...)
	}
	return runner
}

func skillNames(m map[string]skill.SkillMeta) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	return names
}

func coordinatorWorkflowPluginDirForTest(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	return filepath.Join(wd, "..", "internal", "bundled", "plugins", "coordinator-workflow")
}

func coordinatorWorkflowSessionConfig(t *testing.T, cfg SessionConfig) SessionConfig {
	t.Helper()
	cfg.PluginDirs = append([]string{coordinatorWorkflowPluginDirForTest(t)}, cfg.PluginDirs...)
	return cfg
}

func coordinatorWorkflowPublicAgentsForTest(t *testing.T) map[string]plugin.Agent {
	t.Helper()
	lp, err := plugin.Load(coordinatorWorkflowPluginDirForTest(t))
	if err != nil {
		t.Fatalf("plugin.Load(coordinator-workflow): %v", err)
	}
	agents := make(map[string]plugin.Agent, len(lp.Agents))
	for _, agent := range lp.Agents {
		agents[agent.Name] = agent
	}
	return agents
}

func coordinatorWorkflowAgentForTest(t *testing.T, name string) plugin.Agent {
	t.Helper()
	agents := coordinatorWorkflowPublicAgentsForTest(t)
	agent, ok := agents[name]
	if !ok {
		t.Fatalf("missing coordinator-workflow agent %q", name)
	}
	return agent
}

// availableAgentEntriesForTest returns the available-agents entries a root
// session builds for agents. allowance >= 0 overrides the session's
// delegation allowance; allowedTools, when set, restricts its tool surface.
func availableAgentEntriesForTest(t *testing.T, agents map[string]plugin.Agent, allowance int, allowedTools []string) []agentEntry {
	t.Helper()
	_, entries := availableAgentSessionForTest(t, agents, allowance, allowedTools)
	return entries
}

// availableAgentSessionForTest is availableAgentEntriesForTest returning the
// session as well, for a test that must read a role's capabilities from the
// delegate schema — the single source — rather than from the prompt roster,
// which no longer carries a tool list.
func availableAgentSessionForTest(t *testing.T, agents map[string]plugin.Agent, allowance int, allowedTools []string) (*Session, []agentEntry) {
	t.Helper()
	cfg := SessionConfig{AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md")}
	cfg.spawn.allowedToolNames = append([]string(nil), allowedTools...)
	sess := newSession(t, withDir(t.TempDir()), withConfig(cfg))
	if allowance >= 0 {
		sess.mu.Lock()
		sess.delegationAllowance = allowance
		sess.mu.Unlock()
	}
	sess.plugins.agents = make(map[string]plugin.Agent, len(agents))
	maps.Copy(sess.plugins.agents, agents)
	data, _ := sess.buildPromptData(sess.currentEnv())
	return sess, data.AvailableAgents
}

// depthOneSubagentForTest builds a depth-1 child session with the given
// delegation allowance and, when allowedTools is set, that tool surface.
func depthOneSubagentForTest(t *testing.T, allowance int, allowedTools []string) *Session {
	t.Helper()
	cfg := SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
	cfg.spawn.depth = 1
	cfg.spawn.parentSessionID = "parent-session"
	cfg.spawn.delegationAllowance = allowance
	cfg.spawn.allowedToolNames = append([]string(nil), allowedTools...)
	sess := newSession(t, withDir(t.TempDir()), withConfig(cfg))
	if sess.depth == 0 {
		t.Fatal("expected a depth > 0 subagent session, got depth 0")
	}
	return sess
}

// TestSubagentPromptStatesAllowance pins spec §5 as typed inputs: a child with
// allowance > 0 can delegate and carries its allowance; a leaf cannot.
func TestSubagentPromptStatesAllowance(t *testing.T) {
	t.Parallel()
	granting := depthOneSubagentForTest(t, 2, nil)
	if data, _ := granting.buildPromptData(granting.env); !data.CanDelegate || data.DelegationAllowance != 2 {
		t.Errorf("allowance-2 child: CanDelegate=%v DelegationAllowance=%d, want true and 2", data.CanDelegate, data.DelegationAllowance)
	}
	leaf := depthOneSubagentForTest(t, 0, nil)
	if data, _ := leaf.buildPromptData(leaf.env); data.CanDelegate {
		t.Error("allowance-0 child: CanDelegate = true, want false")
	}
}

func TestSubagentPromptSuppressesDelegationWhenToolsUnavailable(t *testing.T) {
	t.Parallel()
	sess := depthOneSubagentForTest(t, 1, []string{"communicate", "delegate", "job_watch"})
	if data, _ := sess.buildPromptData(sess.env); data.CanDelegate {
		t.Fatal("CanDelegate = true with an incomplete delegation tool surface, want false")
	}
}

func TestUntypedDelegatingSubagentUsesDelegatingRolePrompt(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	childPromptSeen := make(chan string, 1)
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		var childPrompt string
		for _, msg := range req.Messages {
			if msg.Role == llm.RoleSystem {
				childPrompt = msg.Text()
				break
			}
		}
		childPromptSeen <- childPrompt
		return agenttest.FinalResponse("done")
	}))

	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		MaxSubagentDepth: 3,
		StateDir:         t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	res := sess.createDelegate(context.Background(), delegateArgs{
		Task:                "coordinate follow-up work",
		DelegationAllowance: new(1),
	})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}
	var childPrompt string
	select {
	case childPrompt = <-childPromptSeen:
	case <-time.After(30 * time.Second):
		t.Fatal("delegate child never requested a model turn")
	}
	if !strings.Contains(childPrompt, "You may delegate scoped subwork") {
		t.Fatalf("delegating untyped child prompt missing delegating role guidance:\n%s", childPrompt)
	}
	if strings.Contains(childPrompt, "Do NOT try to spawn further subagents") {
		t.Fatalf("delegating untyped child prompt used leaf role guidance:\n%s", childPrompt)
	}
}

func TestAvailableAgentsSection(t *testing.T) {
	t.Parallel()
	t.Run("no_agents", func(t *testing.T) {
		t.Parallel()
		if got := availableAgentEntriesForTest(t, nil, -1, nil); len(got) != 0 {
			t.Errorf("available agents = %+v, want none", got)
		}
	})
	t.Run("with_agents_and_roster", func(t *testing.T) {
		t.Parallel()
		agents := map[string]plugin.Agent{
			"my-plugin:reviewer": {
				Name:        "reviewer",
				Description: "Reviews code for quality",
				PluginName:  "my-plugin",
				Tools:       []string{"read_file", "grep"},
				Tasks: []task.TaskTemplate{
					{Title: "Review deliverable", Prompt: "Read the deliverable and compare it to the spec."},
					{Title: "Report findings", Prompt: "Report the findings.", Insert: "parent_tasks"},
				},
			},
			"my-plugin:tester": {Name: "tester", Description: "Generates test cases", PluginName: "my-plugin"},
		}
		sess, entries := availableAgentSessionForTest(t, agents, -1, nil)
		byName := make(map[string]agentEntry, len(entries))
		for _, e := range entries {
			byName[e.Name] = e
		}
		if reviewer, ok := byName["my-plugin:reviewer"]; !ok || reviewer.Description != "Reviews code for quality" {
			t.Fatalf("reviewer entry = %+v (present %v)", reviewer, ok)
		} else if len(reviewer.TaskList) != 2 || reviewer.TaskList[0].ReplacedByParentTasks || !reviewer.TaskList[1].ReplacedByParentTasks {
			t.Errorf("reviewer TaskList = %+v, want only the second task to insert parent tasks", reviewer.TaskList)
		}
		if tester, ok := byName["my-plugin:tester"]; !ok || tester.Description != "Generates test cases" {
			t.Fatalf("tester entry = %+v (present %v)", tester, ok)
		}
		// The reviewer's callable capabilities are stated in the delegate schema, not
		// in the prompt roster, so assert them where the model reads them.
		roster := sess.delegateCapabilityRoster()
		for _, want := range []string{"my-plugin:reviewer (read-only)", "my-plugin:tester (read/write"} {
			if !strings.Contains(roster, want) {
				t.Errorf("capability roster = %q, want %q", roster, want)
			}
		}
	})
	t.Run("sorted", func(t *testing.T) {
		t.Parallel()
		agents := map[string]plugin.Agent{
			"z-plugin:agent": {Name: "agent", Description: "Z agent", PluginName: "z-plugin"},
			"a-plugin:agent": {Name: "agent", Description: "A agent", PluginName: "a-plugin"},
		}
		entries := availableAgentEntriesForTest(t, agents, -1, nil)
		aIdx := slices.IndexFunc(entries, func(e agentEntry) bool { return e.Name == "a-plugin:agent" })
		zIdx := slices.IndexFunc(entries, func(e agentEntry) bool { return e.Name == "z-plugin:agent" })
		if aIdx < 0 || zIdx < 0 {
			t.Fatalf("expected both agents, got %+v", entries)
		}
		if aIdx >= zIdx {
			t.Errorf("agents should be sorted alphabetically: a at %d, z at %d", aIdx, zIdx)
		}
	})
	t.Run("allowance_gating", func(t *testing.T) {
		t.Parallel()
		agents := map[string]plugin.Agent{
			"coordinator": {Name: "coordinator", Description: "Delegates to agents", Tools: []string{"read_file", "delegate"}},
			"reviewer":    {Name: "reviewer", Description: "Reviews work", Tools: []string{"read_file"}},
		}
		// At allowance=0 (leaf/dark) no agent types are actionable through delegate.
		if got := availableAgentEntriesForTest(t, agents, 0, nil); len(got) != 0 {
			t.Fatalf("available agents should be hidden at allowance=0, got %+v", got)
		}
		// At allowance=1 the session may still start delegates, so its roles are
		// listed even though none of them can delegate in turn.
		entries := availableAgentEntriesForTest(t, agents, 1, nil)
		for _, name := range []string{"coordinator", "reviewer"} {
			if !slices.ContainsFunc(entries, func(e agentEntry) bool { return e.Name == name }) {
				t.Fatalf("%s should be available at allowance=1, got %+v", name, entries)
			}
		}
	})
}

func TestAvailableAgentsSectionSuppressedWhenDelegationSurfaceUnavailable(t *testing.T) {
	t.Parallel()
	agents := map[string]plugin.Agent{
		"reviewer": {Name: "reviewer", Description: "Reviews work", Tools: []string{"read_file"}},
	}
	if got := availableAgentEntriesForTest(t, agents, 1, []string{"communicate", "delegate", "job_watch"}); len(got) != 0 {
		t.Fatalf("available agents should be hidden when the delegation surface is incomplete, got %+v", got)
	}
}

// A session launched as a plugin-provided agent takes that agent's trimmed
// system prompt as its role prompt. A built-in agent, an unknown agent, a
// blank prompt and an explicit role override leave the role alone.
func TestApplyAgentRolePromptOverride(t *testing.T) {
	t.Parallel()
	agents := map[string]plugin.Agent{
		"custom":  {PluginName: "fixture", SystemPrompt: " role prompt "},
		"blank":   {PluginName: "fixture", SystemPrompt: "  "},
		"builtin": {PluginName: "builtin", SystemPrompt: "bundled prompt"},
	}
	cases := []struct {
		name     string
		agent    string
		existing string
		want     string
	}{
		{"plugin agent prompt is trimmed", "custom", "", "role prompt"},
		{"blank plugin agent prompt", "blank", "", ""},
		{"built-in agent", "builtin", "", ""},
		{"unknown agent", "missing", "", ""},
		{"no agent", "", "", ""},
		{"explicit override wins", "custom", "explicit", "explicit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &Session{plugins: pluginState{agents: agents}}
			s.cfg.AgentName = tc.agent
			s.cfg.spawn.rolePromptOverride = tc.existing
			s.applyAgentRolePromptOverride()
			if got := s.cfg.spawn.rolePromptOverride; got != tc.want {
				t.Fatalf("role prompt override = %q, want %q", got, tc.want)
			}
		})
	}
}

// revisionGit runs only against the test's private repositories, without a
// network or the developer's plugin store.
func revisionGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}

func revisionFile(t *testing.T, root, name string, data []byte, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

// writePluginRevisionRepos builds the local Git source and marketplace
// repositories for the revision fixtures and returns the plugin repository, the
// marketplace repository, and the hook output path.
func writePluginRevisionRepos(t *testing.T, root, skillDescription string) (pluginRepo, marketRepo, observed string) {
	t.Helper()
	pluginRepo = filepath.Join(root, "source")
	revisionFile(t, pluginRepo, ".claude-plugin/plugin.json", []byte(`{"name":"widget","version":"1.0.0"}`), 0o644)
	revisionFile(t, pluginRepo, "skills/probe/SKILL.md", []byte("---\nname: probe\ndescription: "+skillDescription+"\n---\nA-SKILL\n"), 0o644)
	revisionFile(t, pluginRepo, "resources/companion.bin", []byte("A-COMPANION"), 0o644)
	// This is a real local command hook, not a mocked runner. Its source lives
	// inside the published revision, and its input is another file in that tree.
	observed = filepath.Join(root, "hook-output")
	script := "#!/bin/sh\ncat \"$CLAUDE_PLUGIN_ROOT/resources/companion.bin\" > \"" + observed + "\"\n"
	revisionFile(t, pluginRepo, "scripts/probe.sh", []byte(script), 0o755)
	revisionFile(t, pluginRepo, "hooks/hooks.json", []byte(`{"hooks":{"PreToolUse":[{"matcher":"Skill","hooks":[{"type":"command","command":"${CLAUDE_PLUGIN_ROOT}/scripts/probe.sh"}]}]}}`), 0o644)
	revisionGit(t, pluginRepo, "init", "-q")
	revisionGit(t, pluginRepo, "add", ".")
	revisionGit(t, pluginRepo, "commit", "-qm", "A")
	marketRepo = filepath.Join(root, "market")
	revisionFile(t, marketRepo, ".claude-plugin/marketplace.json", []byte(`{"name":"acme","owner":{"name":"fixture"},"plugins":[{"name":"widget","source":{"source":"url","url":"`+pluginRepo+`"}}]}`), 0o644)
	revisionGit(t, marketRepo, "init", "-q")
	revisionGit(t, marketRepo, "add", ".")
	revisionGit(t, marketRepo, "commit", "-qm", "catalog")
	return pluginRepo, marketRepo, observed
}

func TestPluginRevisionSurvivesUpgradeGcAndRestore(t *testing.T) {
	t.Parallel()
	testPluginRevisionPreservation(t, false)
}

func TestPluginRevisionSurvivesAutomaticMigrationAndRestore(t *testing.T) {
	t.Parallel()
	testPluginRevisionPreservation(t, true)
}

func testPluginRevisionPreservation(t *testing.T, migrate bool) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	// Skill descriptors carry canonical paths, so the fixture root is
	// canonical for the exact-directory comparisons below.
	root := testfs.CanonicalTempDir(t)
	stateDir := filepath.Join(root, "nondefault-state")
	workspace := filepath.Join(root, "work")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	store := plugins.NewManager(filepath.Join(root, "plugin-store"))
	store.Stderr = io.Discard
	pluginRepo, marketRepo, observed := writePluginRevisionRepos(t, root, "revision fixture")
	originalCompanion := "A-COMPANION"
	ctx := context.Background()
	if _, err := store.AddMarketplace(ctx, "", plugins.Source{Kind: plugins.SourceURL, URL: marketRepo}); err != nil {
		t.Fatal(err)
	}
	first, err := store.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatal(err)
	}
	marketplace := "acme"
	if migrate {
		// Reproduce an older installer's on-disk layout before any session
		// selects A. Everything is real local Git and typed store metadata.
		const legacy = "legacy@acme"
		for _, dir := range []string{"marketplaces", "cache"} {
			if err := os.Rename(filepath.Join(store.Root, dir, "acme"), filepath.Join(store.Root, dir, legacy)); err != nil {
				t.Fatal(err)
			}
		}
		mk := plugins.Marketplaces{}
		data, err := os.ReadFile(filepath.Join(store.Root, "known_marketplaces.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &mk); err != nil {
			t.Fatal(err)
		}
		ref := mk["acme"]
		delete(mk, "acme")
		ref.InstallLocation = filepath.Join(store.Root, "marketplaces", legacy)
		mk[legacy] = ref
		reg := plugins.Registry{}
		data, err = os.ReadFile(filepath.Join(store.Root, "installed_plugins.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &reg); err != nil {
			t.Fatal(err)
		}
		first.InstallPath = filepath.Join(store.Root, "cache", legacy, "widget", filepath.Base(first.InstallPath))
		delete(reg.Plugins, "widget@acme")
		reg.Plugins["widget@"+legacy] = []plugins.InstallEntry{first}
		for name, value := range map[string]any{"known_marketplaces.json": mk, "installed_plugins.json": reg} {
			data, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			revisionFile(t, store.Root, name, data, 0o644)
		}
		marketplace = "legacy-acme"
	}
	oldPath := first.InstallPath
	oldIdentity, err := os.Stat(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	profile := NewOpenAIProfile("gpt-5.2")
	newSelectedWithFS := func(dir string, metaFS afero.Fs) *Session {
		t.Helper()
		s, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
			StateDir: stateDir, PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true, metaFS: metaFS},
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	newSelected := func(dir string) *Session { return newSelectedWithFS(dir, nil) }
	selected := newSelected(oldPath)
	if err := selected.saveMeta(); err != nil {
		t.Fatalf("save selected A: %v", err)
	}
	selectedID := selected.ID()
	selected.Close()

	// Initial metadata persistence is best effort. A second running session
	// has selected A but has no metadata record at the moment GC runs.
	unrecorded := newSelectedWithFS(oldPath, afero.NewReadOnlyFs(afero.NewOsFs()))
	if err := unrecorded.saveMeta(); err == nil {
		t.Fatal("initial metadata write unexpectedly succeeded")
	}
	if _, err := schema.LoadSessionMeta(stateDir, unrecorded.ID()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("initial metadata failure did not leave the session absent: %v", err)
	}

	// The cold delegate's durable descriptor has an independently frozen A,
	// even while its root has not restored the child runtime.
	frozen := newColdDelegateFixtureConfigured(t, "", func(d *delegatestore.Descriptor) {
		d.Config.PluginDirs = []string{oldPath}
	})
	revisionFile(t, pluginRepo, "skills/probe/SKILL.md", []byte("---\nname: probe\ndescription: revision fixture\n---\nB-SKILL\n"), 0o644)
	revisionFile(t, pluginRepo, "resources/companion.bin", []byte("B-COMPANION"), 0o644)
	revisionGit(t, pluginRepo, "add", ".")
	revisionGit(t, pluginRepo, "commit", "-qm", "B")
	second, err := store.Upgrade(ctx, "widget", marketplace)
	if err != nil || second.InstallPath == oldPath {
		t.Fatalf("upgrade B: %+v, %v", second, err)
	}
	t.Logf("published revisions: A=%s B=%s", oldPath, second.InstallPath)
	// A failed subsequent installation must not overwrite A or change B's
	// successful selection.
	revisionFile(t, pluginRepo, ".claude-plugin/plugin.json", []byte("{"), 0o644)
	revisionGit(t, pluginRepo, "add", ".")
	revisionGit(t, pluginRepo, "commit", "-qm", "invalid C")
	if _, err := store.Install(ctx, "widget", marketplace); err == nil {
		t.Fatal("invalid new install unexpectedly succeeded")
	}
	// Restart the store owner before GC and session restore. No in-memory
	// migration state may be needed to keep A's exact source useful.
	store = plugins.NewManager(store.Root)
	store.Stderr = io.Discard
	removed, err := store.Gc(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(removed, oldPath) {
		t.Fatal("GC removed a selected revision")
	}
	if identity, err := os.Stat(oldPath); err != nil || !os.SameFile(oldIdentity, identity) {
		t.Fatalf("original A directory identity changed: %v", err)
	}
	for _, dir := range []string{oldPath, second.InstallPath} {
		if _, err := os.Stat(filepath.Join(dir, "resources", "companion.bin")); err != nil {
			t.Fatalf("revision %s lost companion: %v", dir, err)
		}
	}

	meta, err := schema.LoadSessionMeta(stateDir, selectedID)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreSessionFromMeta(client, profile, execenv.NewLocalExecutionEnvironment(workspace), meta, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if !slices.Contains(restored.cfg.PluginDirs, oldPath) {
		t.Fatal("resume changed the selected revision")
	}
	assertRevisionUse := func(s *Session, wantDir, wantSkill, wantCompanion string) {
		t.Helper()
		descriptor, err := s.skills.Catalog().ResolveExact("widget:probe")
		if err != nil {
			t.Fatalf("resolve skill: %v", err)
		}
		if descriptor.Meta.SkillFile != filepath.Join(wantDir, "skills", "probe", "SKILL.md") {
			t.Fatalf("skill source = %q, want exact selected directory %q", descriptor.Meta.SkillFile, wantDir)
		}
		loaded, _, err := loadSkillInvocationSource(skillstate.Invocation{Name: "widget:probe"}, descriptor)
		if err != nil || loaded.Body != wantSkill {
			t.Fatalf("loaded skill body = %q, err = %v", loaded.Body, err)
		}
		if err := os.Remove(observed); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		result := s.execTool(ctx, useSkillCall("revision-probe", "widget:probe"), "")
		if result.IsError {
			t.Fatalf("actual use_skill failed: %+v", result)
		}
		bytesReadFromCompanion, err := os.ReadFile(observed)
		if err != nil || string(bytesReadFromCompanion) != wantCompanion {
			t.Fatalf("hook companion bytes = %q, err = %v, want %q", bytesReadFromCompanion, err, wantCompanion)
		}
	}
	assertRevisionUse(restored, oldPath, "A-SKILL\n", originalCompanion)
	unrecorded.cfg.testOnly.metaFS = nil // storage recovers only after the no-inventory GC
	assertRevisionUse(unrecorded, oldPath, "A-SKILL\n", originalCompanion)
	unrecorded.Close()

	rootDelegate, err := restoreDelegateResourceBootstrapSession(frozen.client, frozen.profile, frozen.workspace, frozen.meta, frozen.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer rootDelegate.Close()
	aggregate := delegateAggregateSnapshot(t, rootDelegate.delegateController, frozen.delegateID)
	childCfg := subagentConfigFromFrozenDescriptor(aggregate.Descriptor.Config, rootDelegate.cfg)
	if !slices.Equal(childCfg.PluginDirs, []string{oldPath}) {
		t.Fatalf("frozen child selection = %v, want A", childCfg.PluginDirs)
	}
	if bytesReadFromCompanion, err := os.ReadFile(filepath.Join(childCfg.PluginDirs[0], "resources", "companion.bin")); err != nil || string(bytesReadFromCompanion) != originalCompanion {
		t.Fatalf("cold delegate companion = %q, err = %v", bytesReadFromCompanion, err)
	}
	reservation, err := rootDelegate.delegateController.ReserveStart(rootDelegateActor(rootDelegate.id), frozen.delegateID)
	if err != nil {
		t.Fatal(err)
	}
	started, err := rootDelegate.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatal(err)
	}
	child, cold, err := (delegateRuntime{owner: rootDelegate}).restoreIdle(started)
	if err != nil || !cold {
		t.Fatalf("restore cold delegate: cold=%v, err=%v", cold, err)
	}
	defer func() {
		child.sess.discardRestoredCandidate()
		_, _ = rootDelegate.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))
	}()
	if !slices.Equal(child.sess.cfg.PluginDirs, []string{oldPath}) {
		t.Fatalf("restored cold delegate paths = %v, want A", child.sess.cfg.PluginDirs)
	}
	childSkill, err := child.sess.skills.Catalog().ResolveExact("widget:probe")
	if err != nil {
		t.Fatalf("cold delegate lost plugin skill: %v", err)
	}
	if childSkill.Meta.SkillFile != filepath.Join(oldPath, "skills", "probe", "SKILL.md") {
		t.Fatalf("cold delegate skill source = %q, want original A", childSkill.Meta.SkillFile)
	}
	loadedChildSkill, _, err := loadSkillInvocationSource(skillstate.Invocation{Name: "widget:probe"}, childSkill)
	if err != nil || loadedChildSkill.Body != "A-SKILL\n" {
		t.Fatalf("cold delegate skill = %q, err = %v", loadedChildSkill.Body, err)
	}

	fresh, err := store.ResolveForLaunch(ctx, nil, nil)
	if err != nil || !slices.Equal(fresh.SelectedDirs, []string{second.InstallPath}) {
		t.Fatalf("fresh launch selection = %v, err = %v, want B", fresh.SelectedDirs, err)
	}
	newSession := newSelected(fresh.SelectedDirs[0])
	defer newSession.Close()
	assertRevisionUse(newSession, second.InstallPath, "B-SKILL\n", "B-COMPANION")
}

// A real saved session resumes the old revision after that revision's legacy
// Git metadata was migrated out, and its plugin hook keeps running. The policy
// resolved for the store then names only the managed roots as walk-exempt.
func TestRestoredSessionKeepsMigratedPluginRevisionAndCleanPolicy(t *testing.T) {
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Skip("git unavailable")
	}
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	workspace := filepath.Join(root, "work")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	store := plugins.NewManager(filepath.Join(root, "plugin-store"))
	_, marketRepo, observed := writePluginRevisionRepos(t, root, "fixture")

	ctx := context.Background()
	if _, err := store.AddMarketplace(ctx, "", plugins.Source{Kind: plugins.SourceURL, URL: marketRepo}); err != nil {
		t.Fatal(err)
	}
	first, err := store.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatal(err)
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	profile := NewOpenAIProfile("gpt-5.2")
	original, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir: stateDir, PluginDirs: []string{first.InstallPath}, testOnly: testConfig{skipGitSnapshot: true, metaFS: afero.NewOsFs()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := original.saveMeta(); err != nil {
		t.Fatal(err)
	}
	sessionID := original.ID()
	original.Close()

	// Leave the store in the legacy shape a pre-separation binary wrote, then
	// let the ordinary GC mutation perform the one-time migration.
	if err := os.Remove(filepath.Join(store.Root, "store-format.json")); err != nil {
		t.Fatal(err)
	}
	// Real Git administration, which migration can prove and move out.
	revisionGit(t, first.InstallPath, "init", "-q")
	if _, err := store.Gc(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(first.InstallPath, ".git")); !os.IsNotExist(err) {
		t.Fatalf("migration left metadata on the saved revision: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(first.InstallPath, "resources", "companion.bin")); err != nil || string(body) != "A-COMPANION" {
		t.Fatalf("migration changed saved revision bytes: %q, %v", body, err)
	}
	marker, err := os.ReadFile(filepath.Join(store.Root, "store-format.json"))
	if err != nil {
		t.Fatal(err)
	}

	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreSessionFromMeta(client, profile, execenv.NewLocalExecutionEnvironment(workspace), meta, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if !slices.Contains(restored.cfg.PluginDirs, first.InstallPath) {
		t.Fatalf("resume changed the saved revision: %v", restored.cfg.PluginDirs)
	}
	for range 2 {
		result := restored.execTool(ctx, useSkillCall("revision-probe", "widget:probe"), "")
		if result.IsError {
			t.Fatalf("restored plugin hook failed: %+v", result)
		}
		if body, err := os.ReadFile(observed); err != nil || string(body) != "A-COMPANION" {
			t.Fatalf("restored hook bytes = %q, %v", body, err)
		}
	}

	skills := filepath.Join(root, "skills")
	if err := os.MkdirAll(skills, 0o755); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(store.Root, "cache")
	bundled := filepath.Join(store.Root, "bundled")
	clean := bytes.Contains(marker, []byte(`"managed_content":"clean"`))
	facts := sandbox.HostFacts{
		OS: "linux", Home: root, BwrapCapable: true,
		EvenerContentRoots:        []string{cache, bundled, skills},
		EvenerManagedContentRoots: []string{cache, bundled},
		EvenerManagedContentClean: clean,
	}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, facts, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if !rp.ManagedWalkExempt(cache) || !rp.ManagedWalkExempt(bundled) {
		t.Fatal("clean managed roots are not walk-exempt")
	}
	if rp.ManagedWalkExempt(skills) {
		t.Fatal("user-skills root was exempted")
	}
}

// ---------- Test: Prompt hook with real LLM ----------

func TestLive_Hooks_PromptWithRealLLM(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)

	// Create a plugin with a prompt hook.
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)

	writeFile(t, dir, ".claude-plugin/plugin.json", `{"name": "prompt-test"}`)

	writeFile(t, dir, "hooks/hooks.json", `{
		"hooks": {
			"PreToolUse": [{
				"matcher": "Write|Edit",
				"hooks": [{
					"type": "prompt",
					"prompt": "The user is about to edit a file. The tool input is: $TOOL_INPUT. Reply with ONLY the word 'approve' if this looks safe, or 'deny' if it looks dangerous. Single word only."
				}]
			}]
		}
	}`)

	lp, err := plugin.Load(dir)
	if err != nil {
		t.Fatalf("plugin.Load: %v", err)
	}

	// Create a real LLM client for the prompt hook.
	client := liveRegistryClient(t)

	runner := hooks.NewRunner(client, integrationTestModel)
	for event, hooks := range lp.Hooks {
		runner.Add(event, hooks...)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result := runner.RunPreToolUse(ctx, hooks.Input{
		SessionID:     "prompt-test",
		CWD:           dir,
		HookEventName: "PreToolUse",
		ToolName:      "Write",
		ToolInput:     map[string]any{"file_path": "/tmp/test.txt", "content": "hello world"},
	})

	// The LLM should respond with something (approve or deny).
	// A prompt hook on PreToolUse returns plain text (non-context event) → UserMessages.
	if len(result.UserMessages) == 0 {
		t.Error("prompt hook should produce a user message from the LLM")
		return
	}
	t.Logf("Prompt hook LLM response: %v", result.UserMessages)
	// Assert the LLM actually honored the policy prompt: it must reply with "approve" or
	// "deny" (case-insensitive, tolerant of surrounding punctuation). Any other word means
	// the hook's policy enforcement is broken.
	resp := strings.ToLower(result.UserMessages[0])
	if !strings.Contains(resp, "approve") && !strings.Contains(resp, "deny") {
		t.Errorf("prompt hook: expected LLM to respond with 'approve' or 'deny', got: %q", result.UserMessages[0])
	}
}

// ---------- Test: Full session with plugin (MCP + hooks + agents) ----------

func TestLive_Session_WithPlugin(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)

	pluginDir := buildFullTestPlugin(t)
	workDir := t.TempDir()
	workDir, _ = filepath.EvalSymlinks(workDir)

	client := liveRegistryClient(t)

	sess, err := NewSession(client, NewOpenAIProfile(integrationTestModel), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		PluginDirs:            []string{pluginDir},
		MaxToolRoundsPerInput: 10,
		MaxTurns:              3,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Drain events
	var evs []events.SessionEvent
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		for ev := range sess.Events() {
			mu.Lock()
			evs = append(evs, ev)
			mu.Unlock()
		}
		close(done)
	}()

	// Verify plugin loaded: skills should be in session
	if _, ok := sess.skills.Catalog().Entries["fixture-plugin:math-helper"]; !ok {
		t.Error("skill fixture-plugin:math-helper not in session")
	}
	if _, ok := sess.skills.Catalog().Entries["fixture-plugin:code-review"]; !ok {
		t.Error("skill fixture-plugin:code-review not in session")
	}

	// Verify plugin agents available
	if _, ok := sess.plugins.agents["fixture-plugin:analyzer"]; !ok {
		t.Error("agent fixture-plugin:analyzer not in session")
	}
	if _, ok := sess.plugins.agents["fixture-plugin:writer"]; !ok {
		t.Error("agent fixture-plugin:writer not in session")
	}

	// Verify MCP tools registered
	mcpToolFound := false
	for _, td := range sess.mcp.ToolDefinitions() {
		if strings.Contains(td.Name, "echo") {
			mcpToolFound = true
			break
		}
	}
	if !mcpToolFound {
		names := make([]string, len(sess.mcp.ToolDefinitions()))
		for i, td := range sess.mcp.ToolDefinitions() {
			names[i] = td.Name
		}
		t.Errorf("MCP echo tool not found in session, tools: %v", names)
	}

	// Verify hook runner is set up
	if sess.hookRunner == nil {
		t.Fatal("hooks.Runner should not be nil")
	}

	// Process a simple input through the session.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	result, err := sess.ProcessInput(ctx, "What is 2+2? Reply with just the number.", nil)
	sess.Close()
	<-done

	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if result == "" {
		t.Error("expected non-empty result from ProcessInput")
	}
	t.Logf("ProcessInput result: %s", result)

	// Check events
	mu.Lock()
	defer mu.Unlock()

	foundPluginLoaded := false
	foundHookStart := false
	for _, ev := range evs {
		switch ev.Kind {
		case events.EventPluginLoaded:
			foundPluginLoaded = true
		case events.EventHookStart:
			foundHookStart = true
		}
	}
	if !foundPluginLoaded {
		t.Error("missing PLUGIN_LOADED event")
	}
	if !foundHookStart {
		t.Error("missing HOOK_START event (SessionStart hooks should have fired)")
	}
}

// ---------- Test: Session with MCP tool call through real LLM ----------

func TestLive_Session_MCPToolCall(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)

	pluginDir := buildFullTestPlugin(t)
	workDir := t.TempDir()

	client := liveRegistryClient(t)

	sess, err := NewSession(client, NewOpenAIProfile(integrationTestModel), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		PluginDirs:            []string{pluginDir},
		MaxToolRoundsPerInput: 20,
		MaxTurns:              5,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Drain events
	done := make(chan struct{})
	go func() {
		for range sess.Events() {
		}
		close(done)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Ask the LLM to use the MCP echo tool.
	// Find the actual tool name first.
	var echoToolName string
	for _, td := range sess.mcp.ToolDefinitions() {
		if strings.Contains(td.Name, "echo") {
			echoToolName = td.Name
			break
		}
	}
	if echoToolName == "" {
		sess.Close()
		t.Fatal("echo MCP tool not found")
	}

	result, err := sess.ProcessInput(ctx,
		fmt.Sprintf("Use the %s tool to echo the message 'integration test passed'. "+
			"Then report what the tool returned.", echoToolName), nil)
	sess.Close()
	<-done

	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(strings.ToLower(result), "integration test passed") {
		t.Errorf("expected result to contain 'integration test passed', got: %s", result)
	}
}

// --- Hook behavior tests ---

// These tests prove the `continue: false` contract at each dispatch site that
// consumes it: the hook's stopReason becomes the user-visible (or model-facing)
// message AND the action the event guards actually stops. Each uses a real
// `bash -c` hook echoing JSON on stdout, and asserts the real effect — a tool
// that never ran, a turn that ended — never the hook script's raw output.

// TestIntg_ExecTool_PreToolUseContinueFalseStopsTheTool proves a PreToolUse
// continue:false stops the call: the tool never runs and the model receives the
// hook's stopReason as the call's error result.
func TestIntg_ExecTool_PreToolUseContinueFalseStopsTheTool(t *testing.T) {
	t.Parallel()
	sess, ran := intg_hookSession(t, `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "echo '{\"continue\":false,\"stopReason\":\"stopped-by-intg-hook\"}'"}]}
			]
		}
	}`)
	collect := drainEvents(sess)

	res := sess.execTool(context.Background(), intg_probeCall(`{"path":"original"}`), "")

	if !res.IsError {
		t.Fatalf("a continue:false tool call should be an error result; got %+v", res)
	}
	if res.Output != "stopped-by-intg-hook" {
		t.Errorf("stop message = %q, want %q", res.Output, "stopped-by-intg-hook")
	}
	if got := ran.Load(); got != 0 {
		t.Errorf("probe tool ran %d time(s) despite continue:false; want 0", got)
	}
	sess.Close()
	collect()
}

// postHookFixture builds a session whose plugin declares one command hook on the
// named event, answered by a scripted adapter so a test can see exactly how many
// model requests happened.
func newHookedPluginSession(t *testing.T, pluginName, event string, mats any, respond func(round int, req llm.Request) llm.Response) postToolBatchFixture {
	t.Helper()
	hooksJSON, err := json.Marshal(map[string]any{"hooks": map[string]any{event: mats}})
	if err != nil {
		t.Fatalf("encode hooks.json: %v", err)
	}
	pluginDir := writePluginHooks(t, pluginName, string(hooksJSON))
	adapter := newChoiceAdapter("openai", respond)
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:   t.TempDir(),
		PluginDirs: []string{pluginDir},
		testOnly:   testConfig{skipGitSnapshot: true},
	}))
	if sess.hookRunner == nil {
		t.Fatalf("test setup: the plugin's %s hook did not reach a hook runner", event)
	}
	return postToolBatchFixture{sess: sess, choice: adapter}
}

func postHookFixture(t *testing.T, event, command string, respond func(round int, req llm.Request) llm.Response) (*Session, *choiceAdapter) {
	t.Helper()
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command}}}}
	f := newHookedPluginSession(t, "continue-false-plugin", event, mats, respond)
	return f.sess, f.choice
}

// TestPostToolUse_ContinueFalseEndsTheTurnAfterPersisting proves a PostToolUse
// continue:false ends the turn after the round's tool results are already
// durable: one model request total, the reason delivered as a user warning and a
// steering turn, and the tool result still in history.
func TestPostToolUse_ContinueFalseEndsTheTurnAfterPersisting(t *testing.T) {
	t.Parallel()
	cmd := `printf '%s' '{"continue":false,"stopReason":"post-tool-use stopped the turn"}'`
	sess, adapter := postHookFixture(t, "PostToolUse", cmd, func(round int, req llm.Request) llm.Response {
		if round > 0 {
			t.Fatalf("the tool hook's continue:false must end the turn; reached request %d", round)
		}
		return agenttest.ToolCallResponse(batchShellCall("shell-0"))
	})
	warnings := collectWarnings(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "run a tool", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	awaitWarningNaming(t, warnings, "post-tool-use stopped the turn")
	sess.Close()

	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model requests = %d, want 1: continue:false stops the round loop", got)
	}
	if _, ok := findToolResultInHistory(sess.history, "shell-0"); !ok {
		t.Fatal("the round's tool result is missing from history: results are persisted before the stop")
	}
	var steering []schema.Turn
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindHookContext {
			steering = append(steering, turn)
		}
	}
	if len(steering) != 1 || !strings.Contains(steering[0].Message.Text(), "post-tool-use stopped the turn") {
		t.Fatalf("hook-context steering turns = %+v, want one carrying the stop reason", steering)
	}
}

// TestSubagentStop_ContinueFalseEndsTheRunWithNoContinuation proves a
// SubagentStop continue:false ends the child run instead of starting the
// continuation a block would: the stop reason becomes the run's result and no
// model request follows.
func TestSubagentStop_ContinueFalseEndsTheRunWithNoContinuation(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	subSess := newSession(t, withSteps(func(llm.Request) llm.Response {
		requests.Add(1)
		return agenttest.FinalResponse("ok")
	}))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `printf '%s' '{"continue":false,"stopReason":"subagent stop ended the run"}'`,
		Timeout: 5,
	})
	subSess.hookRunner = runner
	sub := &subagent{id: subSess.id, sess: subSess, status: SubagentRunning}
	got, err := sub.runSubagentStopHook(context.Background(), "the delivered report", nil, nil)
	if err != nil {
		t.Fatalf("runSubagentStopHook: %v", err)
	}
	subSess.Close()

	if got != "subagent stop ended the run" {
		t.Errorf("run result = %q, want the hook's stopReason", got)
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("model requests = %d, want 0: a stop starts no continuation", n)
	}
	// The child reported on an earlier turn. The hook ended THIS run, so the
	// terminal packet must carry the hook's reason, not the stale report.
	subSess.mu.Lock()
	subSess.comm.phase = commBoundarySettled
	subSess.comm.reply = "the earlier report"
	subSess.mu.Unlock()
	finish := sub.buildDelegateFinish(got, nil, nil)
	if finish.packet == nil {
		t.Fatal("the hook-stopped run built no terminal packet")
	}
	var message string
	if err := json.Unmarshal(finish.packet.Message, &message); err != nil {
		t.Fatalf("decode terminal message: %v", err)
	}
	if message != "subagent stop ended the run" {
		t.Errorf("terminal message = %q, want the hook's stopReason, not the child's earlier report", message)
	}
}

// TestSessionStart_ContinueFalseDoesNotLeakPastAFailedAdmission proves a stop
// recorded for an input that never ran does not swallow the next prompt. The
// first prompt fails before its user turn is recorded; the second prompt is an
// ordinary turn, must reach the model, and must get the model's answer.
func TestSessionStart_ContinueFalseDoesNotLeakPastAFailedAdmission(t *testing.T) {
	t.Parallel()
	cmd := `printf '%s' '{"continue":false,"stopReason":"startup hook stopped the session"}'`
	sess, adapter := postHookFixture(t, "SessionStart", cmd, func(_ int, _ llm.Request) llm.Response {
		return agenttest.FinalResponse("second prompt answered")
	})
	if blockers := sess.retirementInputBlockers(); len(blockers) != 1 || blockers[0].Category != "input" {
		t.Fatalf("pending startup stop blockers = %+v", blockers)
	}
	// Fail exactly the first input, before its user turn is recorded. The seam
	// is the pre-incorporation failure a SessionStart stop can be recorded
	// across; nil in production.
	var refused atomic.Bool
	sess.cfg.testOnly.failTurnBeforeRecording = func() error {
		if refused.CompareAndSwap(false, true) {
			return errors.New("first prompt refused")
		}
		return nil
	}
	warnings := collectWarnings(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := sess.ProcessInput(ctx, "first prompt", nil)
	if err == nil || !strings.Contains(err.Error(), "first prompt refused") {
		t.Fatalf("first prompt error = %v, want the injected refusal", err)
	}
	if got := len(adapter.Requests()); got != 0 {
		t.Fatalf("model requests after the failed admission = %d, want 0", got)
	}
	awaitWarningNaming(t, warnings, "startup hook stopped the session")
	if blockers := sess.retirementInputBlockers(); len(blockers) != 0 {
		t.Fatalf("consumed startup stop blockers = %+v", blockers)
	}

	text, err := sess.ProcessInput(ctx, "second prompt", nil)
	if err != nil {
		t.Fatalf("second prompt: %v", err)
	}
	sess.Close()

	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model requests = %d, want 1: a stale SessionStart stop swallowed the second prompt", got)
	}
	if text != "second prompt answered" {
		t.Fatalf("second prompt's answer = %q, want the model's reply: the stop leaked onto it", text)
	}
}

// TestSubagentStop_ContinueFalseKeepsTheRunError proves a stop ends the run
// without laundering a failure into success: a child whose run errored still
// reports its error, even though the hook's stop supplies the result text.
func TestSubagentStop_ContinueFalseKeepsTheRunError(t *testing.T) {
	t.Parallel()
	subSess := newSession(t, withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") }))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `printf '%s' '{"continue":false,"stopReason":"subagent stop ended the run"}'`,
		Timeout: 5,
	})
	subSess.hookRunner = runner
	sub := &subagent{id: subSess.id, sess: subSess, status: SubagentRunning}
	runErr := errors.New("provider exploded")

	got, err := sub.runSubagentStopHook(context.Background(), "the delivered report", runErr, nil)
	subSess.Close()

	if got != "subagent stop ended the run" {
		t.Errorf("run result = %q, want the hook's stopReason", got)
	}
	if !errors.Is(err, runErr) {
		t.Fatalf("run error = %v, want the original run error: a stop must not report a failed child as completed", err)
	}
}

// TestStop_ContinueFalseKeepsTerminalCommunicateBookkeeping proves a Stop hook's
// continue:false does not skip the terminal-communicate latch the ordinary
// communicate boundary performs. In a TurnEndsProcess session that latch is what
// lets the drain discard watch frames the model declined to wait for and keeps
// the process from waiting on undeliverable watch-send residue.
func TestStop_ContinueFalseKeepsTerminalCommunicateBookkeeping(t *testing.T) {
	t.Parallel()
	cmd := `printf '%s' '{"continue":false,"stopReason":"stop hook ended the turn"}'`
	sess, adapter := postHookFixture(t, "Stop", cmd, func(round int, req llm.Request) llm.Response {
		if round > 0 {
			t.Fatalf("the Stop hook's continue:false must end the turn; reached request %d", round)
		}
		return agenttest.FinalResponse("the vetoed reply")
	})
	sess.cfg.TurnEndsProcess = true
	warnings := collectWarnings(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "answer me", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if !sess.hasAcceptedTerminalCommunicate() {
		t.Error("the session never latched its terminal communicate; a TurnEndsProcess drain would keep waiting on watch residue")
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Errorf("model requests = %d, want 1", got)
	}
	awaitWarningNaming(t, warnings, "stop hook ended the turn")
	sess.Close()
}

func TestPostToolHooks_ContinueFalseOnQuietYieldPublishesReason(t *testing.T) {
	t.Parallel()
	for _, event := range []string{"PostToolUse", "PostToolBatch"} {
		t.Run(event, func(t *testing.T) {
			t.Parallel()
			cmd := `printf '%s' '{"continue":false,"stopReason":"hook stopped quiet yield"}'`
			sess, adapter := postHookFixture(t, event, cmd, func(round int, _ llm.Request) llm.Response {
				if round > 0 {
					t.Fatalf("%s continue:false must end the turn; reached request %d", event, round)
				}
				return quietYieldResponse("quiet-0", `{"content":"no action needed","next":"log_quietly_and_end_turn"}`)
			})
			warnings := collectWarnings(sess)
			enqueueCompletedJobNotification(t, sess, "finished-job")

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
			requireQuietToolResult(t, sess, "quiet-0")
			var steering []schema.Turn
			for _, turn := range sess.history {
				if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindHookContext {
					steering = append(steering, turn)
				}
			}
			if len(steering) != 1 || !strings.Contains(steering[0].Message.Text(), "hook stopped quiet yield") {
				t.Fatalf("hook-context steering turns = %+v, want one carrying the stop reason", steering)
			}
			if sess.quietlyYielded() {
				t.Fatal("quietlyYielded() = true after a post-tool hook stopped the round")
			}
			awaitWarningNaming(t, warnings, "hook stopped quiet yield")
			sess.Close()

			if got := len(adapter.Requests()); got != 1 {
				t.Fatalf("model requests = %d, want 1", got)
			}
		})
	}
}

// writePluginHooks creates a plugin directory named name with the given
// hooks.json contents and returns the plugin dir.
func writePluginHooks(t *testing.T, name, hooksJSON string) string {
	t.Helper()
	dir := makePluginDir(t, name)
	writeFile(t, dir, "hooks/hooks.json", hooksJSON)
	return dir
}

// sessionWarnings builds a session that loads the given plugin dir(s), closes
// it, and returns every WarningData emitted on the session event stream.
func sessionWarnings(t *testing.T, pluginDirs ...string) []events.WarningData {
	t.Helper()
	sess := newSession(t, withConfig(SessionConfig{PluginDirs: pluginDirs, testOnly: testConfig{skipGitSnapshot: true}}))
	return drainWarnings(t, sess)
}

// TestInitPlugins_HookDiagnostics verifies that unknown events, reserved
// events, and unsupported handler types emit visible WARNINGs while valid
// command/prompt configs stay quiet.
func TestInitPlugins_HookDiagnostics(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		plugin      string
		hooksJSON   string
		wantEvent   string
		wantSubstr  []string // lowercased substrings required in warning Message
		forbidTitle string   // if set, no warning for plugin may contain this lowercased substring in Title
		forbidAny   bool     // if true, no warning for plugin is allowed at all
	}{
		{
			name:       "unknown_event_warns",
			plugin:     "typo-plugin",
			hooksJSON:  `{"hooks":{"PreToolUze":[{"matcher":"*","hooks":[{"type":"command","command":"echo oops"}]}]}}`,
			wantEvent:  "PreToolUze",
			wantSubstr: []string{"not", "fire"},
		},
		{
			name:      "unsupported_reserved_event_warns",
			plugin:    "reserved-plugin",
			hooksJSON: `{"hooks":{"WorktreeCreate":[{"matcher":"*","hooks":[{"type":"command","command":"echo reserved"}]}]}}`,
			wantEvent: "WorktreeCreate",
		},
		{
			name:       "unsupported_handler_type_warns",
			plugin:     "http-plugin",
			hooksJSON:  `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"http","url":"http://example"}]}]}}`,
			wantEvent:  "PreToolUse",
			wantSubstr: []string{"http"},
		},
		{
			name:        "supported_handler_types_no_type_warning",
			plugin:      "typed-plugin",
			hooksJSON:   `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"echo ok"},{"type":"prompt","prompt":"check it"}]}]}}`,
			forbidTitle: "handler",
		},
		{
			name:      "valid_hooks_no_warning",
			plugin:    "good-plugin",
			hooksJSON: `{"hooks":{"PreToolUse":[{"matcher":"Bash|Edit","hooks":[{"type":"command","command":"echo ok"}]}]}}`,
			forbidAny: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := writePluginHooks(t, tc.plugin, tc.hooksJSON)
			warnings := sessionWarnings(t, dir)
			if tc.forbidAny {
				for _, w := range warnings {
					if w.PluginName == tc.plugin {
						t.Errorf("well-formed hooks must not warn; got %+v", w)
					}
				}
				return
			}
			if tc.forbidTitle != "" {
				for _, w := range warnings {
					if w.PluginName == tc.plugin && strings.Contains(strings.ToLower(w.Title), tc.forbidTitle) {
						t.Errorf("supported handlers must not warn with %q; got %+v", tc.forbidTitle, w)
					}
				}
				return
			}
			var found *events.WarningData
			for i := range warnings {
				w := &warnings[i]
				if w.EventName == tc.wantEvent && (tc.name != "unsupported_handler_type_warns" || (w.PluginName == tc.plugin && strings.Contains(w.Message, "http"))) {
					found = w
					break
				}
			}
			if found == nil {
				t.Fatalf("expected WARNING for plugin %q event %q; got %+v", tc.plugin, tc.wantEvent, warnings)
			}
			if found.PluginName != tc.plugin {
				t.Errorf("PluginName = %q, want %q", found.PluginName, tc.plugin)
			}
			msg := strings.ToLower(found.Message)
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(msg, sub) {
					t.Errorf("warning %q missing %q", found.Message, sub)
				}
			}
			if tc.name == "unsupported_handler_type_warns" && !strings.Contains(msg, "not run") && !strings.Contains(msg, "will not") {
				t.Errorf("warning %q should say the handler will not run", found.Message)
			}
		})
	}
}

// TestInitPlugins_MCPPrefixedMatcherWarns proves a Claude-style
// mcp__<server>__<tool> hook matcher — the form evener does not use, because
// dispatch presents MCP tools by their registered <server>__<tool> name —
// produces one recorded load diagnostic naming the matcher, and that the
// flagged hook still registers. The registered-form plugin is the negative
// control: a matcher that will match must stay silent.
func TestInitPlugins_MCPPrefixedMatcherWarns(t *testing.T) {
	t.Parallel()
	claudeForm := writePluginHooks(t, "porting-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "mcp__memory__search", "hooks": [{"type": "command", "command": "echo claude-form"}]}
			]
		}
	}`)
	registeredForm := writePluginHooks(t, "registered-plugin", `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "memory__.*", "hooks": [{"type": "command", "command": "echo registered-form"}]}
			]
		}
	}`)

	// The session itself, so the same run also proves the flagged hook was not
	// dropped: a diagnostic never refuses a matcher, it only reports one.
	sess := newSession(t, withConfig(SessionConfig{PluginDirs: []string{claudeForm, registeredForm}, testOnly: testConfig{skipGitSnapshot: true}}))

	var found []events.WarningData
	var registered int
	for _, w := range drainWarnings(t, sess) {
		switch w.PluginName {
		case "porting-plugin":
			found = append(found, w)
		case "registered-plugin":
			registered++
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly 1 diagnostic for the mcp__-form matcher, got %d: %+v", len(found), found)
	}
	if found[0].EventName != "PreToolUse" {
		t.Errorf("EventName = %q, want %q", found[0].EventName, "PreToolUse")
	}
	if registered != 0 {
		t.Errorf("a registered <server>__<tool> matcher must not warn; got %d warnings", registered)
	}
	if got := sess.hookRunner.SupportedSummary()[plugin.HookPreToolUse]; got != 2 {
		t.Errorf("SupportedSummary[PreToolUse] = %d, want 2: both matchers must still register and load", got)
	}
}

// A plugin with one malformed command file still starts the session with its
// healthy commands usable, and the skipped file is reported on the event stream
// against the plugin that owns it.
func TestNewSession_MalformedPluginCommandFileSkippedWithDiagnostic(t *testing.T) {
	t.Parallel()
	dir := makePluginDir(t, "partial")
	commandsDir := filepath.Join(dir, "commands")
	if err := os.MkdirAll(commandsDir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"good.md": "do the good thing\n",
		"bad.md":  "---\n: : not valid yaml :\n---\nbody\n",
	} {
		if err := os.WriteFile(filepath.Join(commandsDir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatalf("NewSession must start with the healthy commands of a plugin that has a malformed one: %v", err)
	}
	if _, err := plugin.ResolveCommand(sess.plugins.commands, "partial:good"); err != nil {
		t.Errorf("healthy command is not usable: %v", err)
	}
	if _, err := plugin.ResolveCommand(sess.plugins.commands, "partial:bad"); err == nil {
		t.Error("malformed command resolved")
	}

	var named bool
	for _, w := range drainWarnings(t, sess) {
		if w.PluginName == "partial" && strings.Contains(w.Message, "bad.md") {
			named = true
		}
	}
	if !named {
		t.Fatal("no warning for the plugin names the skipped file")
	}
}

// A registered handler that declares no type is not one evener runs, so it is
// reported once for its plugin and event like any other unsupported type.
func TestUnsupportedHandlerTypeWarnings_UntypedHandlerWarns(t *testing.T) {
	t.Parallel()
	p := plugin.Instance{
		Manifest: plugin.Manifest{Name: "untyped-plugin"},
		Hooks: map[plugin.HookEvent][]plugin.RegisteredHook{
			plugin.HookPreToolUse: {
				{Matcher: "*", Type: "command", Command: "echo ok"},
				{Matcher: "*"},
			},
		},
	}
	got := unsupportedHandlerTypeWarnings(p)
	if len(got) != 1 {
		t.Fatalf("warnings = %+v, want exactly the untyped handler", got)
	}
	if got[0].PluginName != "untyped-plugin" || got[0].EventName != string(plugin.HookPreToolUse) {
		t.Fatalf("warning = %+v, want it attributed to the plugin and event", got[0])
	}
}

// postToolBatchSentinel is the only text the fixture hook injects, so a request
// carrying it carries the hook's additionalContext and nothing the prompt or a
// steering turn wrote.
const postToolBatchSentinel = "POST-TOOL-BATCH-SENTINEL"

// postToolBatchFixture is a session whose plugin declares one PostToolBatch
// command hook. The hook appends a line to a marker file on every run and, when
// context is requested, prints additionalContext; a block script prints its
// reason to stderr and exits 2.
type postToolBatchFixture struct {
	sess   *Session
	choice *choiceAdapter
}

// choiceAdapter answers from a per-request responder, so a test can branch on
// how many model requests have happened so far.
type choiceAdapter struct {
	name     string
	respond  func(round int, req llm.Request) llm.Response
	mu       sync.Mutex
	requests []llm.Request
}

func newChoiceAdapter(name string, respond func(round int, req llm.Request) llm.Response) *choiceAdapter {
	return &choiceAdapter{name: name, respond: respond}
}

func (a *choiceAdapter) Name() string { return a.name }

func (a *choiceAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	round := len(a.requests)
	a.requests = append(a.requests, req)
	a.mu.Unlock()

	resp := a.respond(round, req)
	resp.Provider = a.name
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return resp, nil
}

func (a *choiceAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *choiceAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

// newPostToolBatchFixture builds the session with one PostToolBatch hook whose
// command is supplied by the caller and whose runs are recorded in marker.
func newPostToolBatchFixture(t *testing.T, mats []any, respond func(round int, req llm.Request) llm.Response) postToolBatchFixture {
	t.Helper()
	return newHookedPluginSession(t, "post-tool-batch-plugin", "PostToolBatch", mats, respond)
}

// runCount counts the lines the fixture hook appended.
func postToolBatchRunCount(t *testing.T, marker string) int {
	t.Helper()
	raw, err := os.ReadFile(marker)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read hook marker: %v", err)
	}
	return len(strings.Fields(string(raw)))
}

// batchShellCall is one successful shell call, the round's tool work.
func batchShellCall(id string) llm.ToolCallData {
	raw, _ := json.Marshal(map[string]any{"command": "echo ok", "description": "batch test"})
	return llm.ToolCallData{ID: id, Name: "exec_command", Arguments: raw, Type: "function"}
}

// capturedBatchCall is one tool_calls entry decoded from a fixture hook's
// captured batch input.
type capturedBatchCall struct {
	ToolName     string         `json:"tool_name"`
	ToolInput    map[string]any `json:"tool_input"`
	ToolUseID    string         `json:"tool_use_id"`
	ToolResponse string         `json:"tool_response"`
}

// newPostToolBatchCaptureFixture builds the fixture whose hook appends every
// batch input to a capture file, and returns a reader for the first captured
// batch. It is the shared capture protocol for tests that assert what the
// session rendered into PostToolBatch.
func newPostToolBatchCaptureFixture(t *testing.T, respond func(round int, req llm.Request) llm.Response) (postToolBatchFixture, func() []capturedBatchCall) {
	t.Helper()
	capture := filepath.Join(t.TempDir(), "batch-input.jsonl")
	captureCmd := fmt.Sprintf("cat >> %[1]s; echo >> %[1]s", shellquote.Literal(capture))
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": captureCmd}}}}
	f := newPostToolBatchFixture(t, mats, respond)
	read := func() []capturedBatchCall {
		t.Helper()
		raw, err := os.ReadFile(capture)
		if err != nil {
			t.Fatalf("read captured hook input: %v", err)
		}
		first, _, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
		var decoded struct {
			ToolCalls []capturedBatchCall `json:"tool_calls"`
		}
		if err := json.Unmarshal([]byte(first), &decoded); err != nil {
			t.Fatalf("decode captured hook input: %v (raw: %s)", err, first)
		}
		return decoded.ToolCalls
	}
	return f, read
}

// TestPostToolBatch_ContextReachesTheSameNextRequest proves the hook's
// additionalContext is in the model request that follows the batch, not the one
// after it.
//
// Round 1 runs one tool. The hook fires in the round tail; its context must be
// drained by injectPostToolSteering, the last drain before round 2's request.
// Fired after that drain instead, the context would still be queued when round
// 2's request is built and would only reach round 3.
func TestPostToolBatch_ContextReachesTheSameNextRequest(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "runs")
	contextCmd := fmt.Sprintf("printf 'run\\n' >> %s; printf '%%s' %s",
		shellquote.Literal(marker),
		shellquote.Literal(`{"hookSpecificOutput":{"hookEventName":"PostToolBatch","additionalContext":"`+postToolBatchSentinel+`"}}`))
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": contextCmd}}}}

	// Round 0 asks for a tool, round 1 asks for a tool again, round 2 answers
	// with communicate (itself a tool call). Two tool rounds before the answer
	// guarantee a third request exists, so "the request after the first batch"
	// and "the one after that" are different requests.
	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response {
		switch round {
		case 0, 1:
			return agenttest.ToolCallResponse(batchShellCall(fmt.Sprintf("shell-%d", round)))
		default:
			return agenttest.FinalResponse("done")
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := f.sess.ProcessInput(ctx, "run a tool", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// Three rounds executed tools (two shell rounds and the communicate round),
	// so the event fires three times.
	if got := postToolBatchRunCount(t, marker); got != 3 {
		t.Fatalf("hook runs = %d, want 3 (once per round that executed tools)", got)
	}
	requests := f.choice.Requests()
	if len(requests) < 3 {
		t.Fatalf("model requests = %d, want at least 3 (two tool rounds plus an answer)", len(requests))
	}
	if requestContainsText(requests[0], postToolBatchSentinel) {
		t.Fatalf("the first request already carries the hook context: %v", requests[0].Messages)
	}
	if !requestContainsText(requests[1], postToolBatchSentinel) {
		t.Fatalf("the request after the first batch does not carry the hook context.\nrequests[1] = %#v", requests[1].Messages)
	}
}

// TestPostToolBatch_BlockDoesNotSwallowCommunicateReply proves a block on a
// round that also called communicate returns the reply, not a failure boundary.
// The same round's reply owns the turn; the hook's block is recorded and then
// discarded once deliverIfCommunicated reports done.
func TestPostToolBatch_BlockDoesNotSwallowCommunicateReply(t *testing.T) {
	t.Parallel()
	blockCmd := `printf 'batch blocks the loop\n' >&2; exit 2`
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": blockCmd}}}}

	reply := "Here is your answer."
	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response {
		if round > 0 {
			t.Fatalf("a communicate round must end the turn; reached request %d", round)
		}
		return agenttest.ToolCallResponse(batchShellCall("shell-0"), communicateCall("c1", reply))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := f.sess.ProcessInput(ctx, "do it", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != reply {
		t.Fatalf("ProcessInput returned %q, want the communicate reply %q (the block must not pre-empt it)", out, reply)
	}
	if got := f.sess.State(); got != SessionIdle {
		t.Fatalf("state = %q, want %q: a blocked batch on a communicate round settles idle", got, SessionIdle)
	}
}

// TestPostToolBatch_BlockDoesNotStrandPendingAsk proves a round posting ask_user
// stays awaiting when the batch hook blocks: the ask boundary wins, so the
// question is not abandoned behind a failure boundary.
func TestPostToolBatch_BlockDoesNotStrandPendingAsk(t *testing.T) {
	t.Parallel()
	blockCmd := `printf 'batch blocks the loop\n' >&2; exit 2`
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": blockCmd}}}}

	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response {
		if round > 0 {
			t.Fatalf("an ask round must end the turn; reached request %d", round)
		}
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := f.sess.ProcessInput(ctx, "which db?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := f.sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q: a batch block must not strand the posted question", got, SessionAwaiting)
	}
	if got := f.sess.askPendingCount(); got != 1 {
		t.Fatalf("askPendingCount = %d, want 1", got)
	}
}

// TestPostToolBatch_BlockEndsTheLoopWhenNothingElseDoes proves the block is
// applied on an ordinary round: the reason reaches the user and the loop stops
// before another request, with the tool results already persisted.
func TestPostToolBatch_BlockEndsTheLoopWhenNothingElseDoes(t *testing.T) {
	t.Parallel()
	blockCmd := `printf 'batch blocks the loop\n' >&2; exit 2`
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": blockCmd}}}}

	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response {
		if round > 0 {
			t.Fatalf("the batch block must end the loop; reached request %d", round)
		}
		return agenttest.ToolCallResponse(batchShellCall("shell-0"))
	})

	warnings := collectWarnings(f.sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := f.sess.ProcessInput(ctx, "run a tool", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	awaitWarningNaming(t, warnings, "batch blocks the loop")
	f.sess.Close()

	if got := len(f.choice.Requests()); got != 1 {
		t.Fatalf("model requests = %d, want 1: the block stops the loop before the next request", got)
	}
	if _, ok := findToolResultInHistory(f.sess.history, "shell-0"); !ok {
		t.Fatal("the round's tool result is missing from history: results are persisted before the hook fires")
	}
	var steering []schema.Turn
	for _, turn := range f.sess.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindHookContext {
			steering = append(steering, turn)
		}
	}
	if len(steering) != 1 || !strings.Contains(steering[0].Message.Text(), "batch blocks the loop") {
		t.Fatalf("hook-context steering turns = %+v, want one carrying the block reason", steering)
	}
}

// TestPostToolBatch_NoCallsMeansNoHook pins the "batch of nothing has no
// tool_calls" rule: a round that executed no tools must not fire the event. The
// rounds after the shell round answer with bare text, which execute nothing (and
// retry until the bare-text budget is spent), so the hook must fire exactly once.
func TestPostToolBatch_NoCallsMeansNoHook(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "runs")
	contextCmd := "printf 'run\\n' >> " + shellquote.Literal(marker)
	mats := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": contextCmd}}}}

	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response {
		if round == 0 {
			return agenttest.ToolCallResponse(batchShellCall("shell-0"))
		}
		return textResponse("bare text, no tool call")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The bare-text rounds exhaust their retry budget, so the turn ends in an
	// error; that is both expected and irrelevant to the hook count.
	if _, err := f.sess.ProcessInput(ctx, "run a tool", nil); err == nil {
		t.Fatal("ProcessInput: want the bare-text retry budget to exhaust, got nil")
	}
	if got := postToolBatchRunCount(t, marker); got != 1 {
		t.Fatalf("hook runs = %d, want 1: only the shell round fires the event, not the tool-free rounds", got)
	}
}

// TestPostToolBatch_RunnerIsWired proves the session's runner actually offers
// RunPostToolBatch with the registered hook, so a wiring regression fails here
// rather than as a silent missing context.
func TestPostToolBatch_RunnerIsWired(t *testing.T) {
	t.Parallel()
	mats := []any{map[string]any{"matcher": "Bash", "hooks": []any{map[string]any{
		"type": "command", "timeout": 5,
		"command": `printf '%s' '{"hookSpecificOutput":{"hookEventName":"PostToolBatch","additionalContext":"wired"}}'`,
	}}}}
	f := newPostToolBatchFixture(t, mats, func(round int, req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	res := f.sess.hookRunner.RunPostToolBatch(context.Background(), hooks.Input{HookEventName: string(plugin.HookPostToolBatch)})
	if len(res.ModelContext) != 1 || res.ModelContext[0] != "wired" {
		t.Fatalf("RunPostToolBatch = %+v, want the hook's context despite its Bash matcher", res)
	}
}

// TestPostToolBatch_ToolCallsCarryClaudeNameAndModelOutput covers the session's
// own batch rendering, which the hand-built Input in the runner test cannot:
// tool_name is the Claude name for the canonical tool, and tool_response is
// res.Output (the model-facing text), not res.FullOutput.
//
// The probe is a TextResult whose Output and FullOutput differ, so swapping one
// for the other here fails. It also proves the round's batch hook saw both calls.
func TestPostToolBatch_ToolCallsCarryClaudeNameAndModelOutput(t *testing.T) {
	t.Parallel()
	f, capturedCalls := newPostToolBatchCaptureFixture(t, func(round int, req llm.Request) llm.Response {
		if round == 0 {
			return agenttest.ToolCallResponse(batchShellCall("shell-0"))
		}
		return agenttest.FinalResponse("done")
	})
	f.sess.registerTool("read_file", "returns distinct model and event text",
		map[string]any{
			"type":       "object",
			"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
		},
		func(context.Context, any) (any, error) {
			return tool.TextResult{Output: "model-facing text", FullOutput: "event-facing text"}, nil
		})
	res := f.sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "read-0",
		Name:      "read_file",
		Arguments: json.RawMessage(`{"file_path":"/tmp/x"}`),
	}, "")
	if res.IsError {
		t.Fatalf("read_file probe failed: %s", res.Output)
	}
	if res.Output == res.FullOutput {
		t.Fatalf("probe Output %q equals FullOutput; the assertion could not tell them apart", res.Output)
	}

	// Render the batch the round tail renders, so the assertion covers the
	// session's mapping rather than a hand-built Input.
	hi := f.sess.hookInput(plugin.HookPostToolBatch)
	hi.ToolCalls = f.sess.batchToolCalls([]llm.ToolCallData{{
		ID:        "read-0",
		Name:      "read_file",
		Arguments: json.RawMessage(`{"file_path":"/tmp/x"}`),
	}}, []tool.ExecResult{res})
	batchRes := f.sess.hookRunner.RunPostToolBatch(context.Background(), hi)
	if len(batchRes.UserMessages) != 0 || len(batchRes.ModelContext) != 0 {
		t.Fatalf("capture hook produced output: %+v", batchRes)
	}

	captured := capturedCalls()
	if len(captured) != 1 {
		t.Fatalf("tool_calls = %+v, want one entry", captured)
	}
	call := captured[0]
	if call.ToolName != "Read" {
		t.Errorf("tool_calls[0].tool_name = %q, want the Claude name %q", call.ToolName, "Read")
	}
	if call.ToolResponse != "model-facing text" {
		t.Errorf("tool_calls[0].tool_response = %q, want the model-facing Output %q", call.ToolResponse, "model-facing text")
	}
	if call.ToolUseID != "read-0" {
		t.Errorf("tool_calls[0].tool_use_id = %q, want read-0", call.ToolUseID)
	}
	if got := call.ToolInput["file_path"]; got != "/tmp/x" {
		t.Errorf("tool_calls[0].tool_input.file_path = %v, want /tmp/x", got)
	}
}

// TestPostToolBatch_RejectedArgumentsAndSynthesizedCallID pins #6020's two
// edge cases in the session's own batch rendering: a call whose raw arguments
// fail validation carries no tool_input (the same omission PostToolUse makes),
// and a call the provider sent without an ID resolves the CallID dispatch
// synthesized for it, so the event names the call that actually ran. The
// batch is sent through the registered PostToolBatch hook, and the captured
// hook input is asserted, so a regression fails where the hook sees it.
func TestPostToolBatch_RejectedArgumentsAndSynthesizedCallID(t *testing.T) {
	t.Parallel()
	f, capturedCalls := newPostToolBatchCaptureFixture(t, func(round int, req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})

	const synthesized = "batch-synthesized-1"
	// Dispatch records the arguments a call actually ran with under the
	// synthesized ID. Resolving that ID after the batch lookup would show the
	// originals instead, so the repaired command below is what the event must
	// carry for the id-less call.
	f.sess.recordDispatchedToolArguments(llm.ToolCallData{
		ID:        synthesized,
		Arguments: json.RawMessage(`{"command":"echo repaired","description":"batch test"}`),
	})
	valid := batchShellCall("batch-valid-0")
	calls := []llm.ToolCallData{
		valid,
		// Invalid UTF-8 is the shape only the prevalidation bound rejects;
		// json.Unmarshal would lossily replace it and decode the rest.
		{ID: "batch-invalid-1", Name: "exec_command", Type: "function", Arguments: json.RawMessage("{\"command\":\"\xff\"}")},
		{Name: "exec_command", Type: "function", Arguments: valid.Arguments},
	}
	results := []tool.ExecResult{
		{CallID: "batch-valid-0", Output: "ok"},
		{CallID: "batch-invalid-1", Output: "invalid arguments", IsError: true},
		{CallID: synthesized, Output: "ok"},
	}

	batch := f.sess.batchToolCalls(calls, results)
	if len(batch) != len(calls) {
		t.Fatalf("batchToolCalls returned %d entries, want %d", len(batch), len(calls))
	}
	if batch[0].ToolInput["command"] != "echo ok" {
		t.Fatalf("valid call tool_input = %v, want the decoded arguments", batch[0].ToolInput)
	}
	if batch[1].ToolInput != nil {
		t.Fatalf("rejected raw arguments produced tool_input %v, want nil", batch[1].ToolInput)
	}
	if batch[2].ToolUseID != synthesized {
		t.Fatalf("id-less call tool_use_id = %q, want the synthesized CallID %q", batch[2].ToolUseID, synthesized)
	}
	if got := batch[2].ToolInput["command"]; got != "echo repaired" {
		t.Fatalf("id-less call tool_input = %v, want the dispatched repaired arguments", batch[2].ToolInput)
	}

	hi := f.sess.hookInput(plugin.HookPostToolBatch)
	hi.ToolCalls = batch
	batchRes := f.sess.hookRunner.RunPostToolBatch(context.Background(), hi)
	if len(batchRes.UserMessages) != 0 || len(batchRes.ModelContext) != 0 {
		t.Fatalf("capture hook produced output: %+v", batchRes)
	}

	captured := capturedCalls()
	if len(captured) != len(calls) {
		t.Fatalf("captured tool_calls = %+v, want %d entries", captured, len(calls))
	}
	if captured[1].ToolInput != nil {
		t.Errorf("captured rejected call tool_input = %v, want nil", captured[1].ToolInput)
	}
	if captured[2].ToolUseID != synthesized {
		t.Errorf("captured id-less call tool_use_id = %q, want %q", captured[2].ToolUseID, synthesized)
	}
	if got := captured[2].ToolInput["command"]; got != "echo repaired" {
		t.Errorf("captured id-less call tool_input = %v, want the dispatched repaired arguments", captured[2].ToolInput)
	}
}

// TestPostToolBatch_DeniedCallKeepsSpelledToolInput pins the batch rendering of
// a call a PreToolUse hook denied. Nothing recorded dispatched arguments, so
// the fallback must be the call's wire spelling: HTML escaping expands `<`,
// `>`, and `&`, and here the canonical bytes cross the 2 MiB argument cap while
// the provider's formatted original stays under it. Falling back to Arguments
// therefore drops tool_input entirely.
func TestPostToolBatch_DeniedCallKeepsSpelledToolInput(t *testing.T) {
	t.Parallel()
	f, capturedCalls := newPostToolBatchCaptureFixture(t, func(round int, req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	// cat drains the oversized hook input so the deny's own output still lands.
	denyCmd := `cat >/dev/null; printf '%s' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"denied by batch test"}}'`
	f.sess.hookRunner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "Grep", Type: "command", Command: denyCmd, Timeout: 10})

	const want = "<x&y>"
	payload := strings.Repeat(want, 120_000)
	spelling := `{ "pattern" : "` + payload + `" }`
	canonical, kept := llm.NormalizeToolArguments([]byte(spelling))
	if kept == "" {
		t.Fatal("test setup: NormalizeToolArguments kept no spelling")
	}
	if len(spelling) > tool.MaxToolArgumentBytes || len(canonical) <= tool.MaxToolArgumentBytes {
		t.Fatalf("test setup: spelling %d bytes, canonical %d bytes, want spelling under and canonical over the %d-byte cap",
			len(spelling), len(canonical), tool.MaxToolArgumentBytes)
	}
	call := llm.ToolCallData{ID: "denied-spelled", Name: "grep", Arguments: canonical, ArgumentsSpelling: kept, Type: "function"}
	res := f.sess.execTool(context.Background(), call, "")
	if !res.IsError || res.PrevalOnly || res.Rejected {
		t.Fatalf("denied grep = %+v, want a plain PreToolUse deny", res)
	}
	batch := f.sess.batchToolCalls([]llm.ToolCallData{call}, []tool.ExecResult{res})
	if len(batch) != 1 {
		t.Fatalf("batchToolCalls = %+v, want one entry", batch)
	}
	f.sess.mu.Lock()
	_, dispatched := f.sess.dispatchedToolArgs[call.ID]
	f.sess.mu.Unlock()
	if dispatched {
		t.Fatalf("denied call %q has a dispatch record, so the batch input did not come from the fallback", call.ID)
	}
	hi := f.sess.hookInput(plugin.HookPostToolBatch)
	hi.ToolCalls = batch
	batchRes := f.sess.hookRunner.RunPostToolBatch(context.Background(), hi)
	if len(batchRes.UserMessages) != 0 || len(batchRes.ModelContext) != 0 {
		t.Fatalf("capture hook produced output: %+v", batchRes)
	}
	captured := capturedCalls()
	if len(captured) != 1 {
		t.Fatalf("captured tool_calls = %d, want 1", len(captured))
	}
	for name, got := range map[string]any{"batch": batch[0].ToolInput["pattern"], "captured": captured[0].ToolInput["pattern"]} {
		if got != payload {
			t.Fatalf("%s tool_input.pattern = %d chars, want the spelled %d-char value", name, len(fmt.Sprint(got)), len(payload))
		}
	}
}
