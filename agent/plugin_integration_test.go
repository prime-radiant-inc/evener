package agent

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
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
			path := filepath.Join(dir, file)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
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
		if _, ok := sess.pluginAgents[name+":helper"]; !ok {
			t.Errorf("session agents lack %s:helper: %v", name, keys(sess.pluginAgents))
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
	hooksDir := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"),
		[]byte(`{"hooks":{"SessionStart":[{"matcher":"startup|clear|compact","hooks":[{"type":"command","command":"echo claude-bootstrap"}]}]}}`), 0644); err != nil {
		t.Fatal(err)
	}
	// Codex flavor: resume included (the trap). evener must not pick this.
	codexDir := filepath.Join(dir, ".codex-plugin")
	if err := os.MkdirAll(codexDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "plugin.json"),
		[]byte(`{"name":"dual-flavor-codex","hooks":"./hooks/hooks-codex.json"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks-codex.json"),
		[]byte(`{"hooks":{"SessionStart":[{"matcher":"startup|resume|clear","hooks":[{"type":"command","command":"echo codex-bootstrap"}]}]}}`), 0644); err != nil {
		t.Fatal(err)
	}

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
		sd := filepath.Join(dir, "skills", name)
		if err := os.MkdirAll(sd, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sd, "SKILL.md"),
			[]byte("---\nname: "+name+"\ndescription: test\n---\nbody"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Add 1 agent.
	agentsDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "helper.md"),
		[]byte("---\nname: helper\ndescription: A helper agent\nmodel: gpt-4\ncolor: blue\n---\nYou are a helper."), 0644); err != nil {
		t.Fatal(err)
	}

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
