package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/toolname"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// --- builtinAgents() ---

func TestBuiltinAgents_LoadsCoreRoles(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	want := []string{"default", "explorer", "subagent"}
	for _, name := range want {
		agent, ok := agents[name]
		if !ok {
			t.Errorf("missing built-in agent %q", name)
			continue
		}
		if name != defaultAgentName && agent.SystemPrompt == "" {
			t.Errorf("agent %q has empty system prompt", name)
		}
		if agent.Description == "" {
			t.Errorf("agent %q has empty description", name)
		}
	}
}

func TestBuiltinAgents_LoadsDoctor(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	doc, ok := agents["doctor"]
	if !ok {
		t.Fatal("expected built-in 'doctor' agent")
	}
	if doc.PluginName != "builtin" {
		t.Errorf("doctor PluginName = %q, want builtin", doc.PluginName)
	}
	if doc.Description == "" || doc.SystemPrompt == "" {
		t.Error("doctor should have a non-empty description and system prompt")
	}
	hasSkill := false
	for _, s := range doc.Skills {
		if s == "doctoring-evener" {
			hasSkill = true
		}
	}
	if !hasSkill {
		t.Errorf("doctor should auto-inject the doctoring-evener skill, got skills: %v", doc.Skills)
	}
	// The doctor inspects through the in-process doctor_evener tool (its
	// data plane — replacing the shell-out to the CLI, which failed when the
	// binary wasn't on PATH), carries edit tools for the gated Heal/Extend
	// tiers, and retains shell for the repair-guardrails validation gate
	// (go build / go test on a core-tool repair proposal).
	hasTool := map[string]bool{}
	for _, tool := range doc.Tools {
		hasTool[tool] = true
	}
	for _, want := range []string{"doctor_evener", "read_file", "glob", "grep", "write_file", "apply_patch", "shell", "task_list"} {
		if !hasTool[want] {
			t.Errorf("doctor should carry the %q tool, got: %v", want, doc.Tools)
		}
	}
	if len(doc.Tools) != 8 {
		t.Errorf("doctor tool list = %v (%d), want exactly the 8 intended tools — an addition here needs a deliberate decision", doc.Tools, len(doc.Tools))
	}
}

func TestWorkflowPlugin_LoadWorkflowRoles(t *testing.T) {
	t.Parallel()
	agents := coordinatorWorkflowPublicAgentsForTest(t)
	want := []string{"coordinator", "planner", "implementer", "reviewer", "verifier", "worker", "test-engineer"}
	for _, name := range want {
		agent, ok := agents[name]
		if !ok {
			t.Errorf("missing coordinator workflow agent %q", name)
			continue
		}
		if agent.PluginName != coordinatorWorkflowPluginName {
			t.Errorf("agent %q PluginName = %q, want %q", name, agent.PluginName, coordinatorWorkflowPluginName)
		}
		if agent.SystemPrompt == "" {
			t.Errorf("agent %q has empty system prompt", name)
		}
	}
}

func TestBuiltinAgents_DefaultUsesAllToolsShorthand(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	def, ok := agents["default"]
	if !ok {
		t.Fatal("expected built-in 'default' agent")
	}
	if !def.AllTools {
		t.Fatal("default agent should opt into explicit all-tools mode")
	}
	if len(def.Tools) != 0 {
		t.Fatalf("default agent should not need an explicit tool list, got %v", def.Tools)
	}
}

func TestBuiltinAgents_DefaultHasNoTaskWorkflow(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	def, ok := agents["default"]
	if !ok {
		t.Fatal("expected built-in 'default' agent")
	}
	if len(def.Tasks) != 0 {
		t.Fatalf("default agent should not define task templates, got %#v", def.Tasks)
	}
}

func TestSession_DefaultFallbackUsesDefaultAgentPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	foundDefaultRoleSource := false
	for _, src := range sess.promptSourceLog {
		if src.Label == "agent:"+defaultAgentName {
			foundDefaultRoleSource = true
			break
		}
	}
	if !foundDefaultRoleSource {
		t.Fatalf("default session prompt should resolve the default agent role, sources=%v", sess.promptSourceLog)
	}
	if role := strings.TrimSpace(coordinatorWorkflowAgentForTest(t, "coordinator").SystemPrompt); strings.Contains(sess.cachedSystemPrompt, role) {
		t.Fatal("default session prompt carries the coordinator role")
	}
}

func TestBuiltinAgents_LoadsExplorer(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	explorer, ok := agents["explorer"]
	if !ok {
		t.Fatal("expected built-in 'explorer' agent")
	}
	if explorer.Name != "explorer" {
		t.Errorf("Name = %q, want %q", explorer.Name, "explorer")
	}
	if explorer.Model != "inherit" {
		t.Errorf("Model = %q, want %q", explorer.Model, "inherit")
	}
	if explorer.PluginName != "builtin" {
		t.Errorf("PluginName = %q, want %q", explorer.PluginName, "builtin")
	}
	if explorer.Description == "" {
		t.Error("expected non-empty description")
	}
	if explorer.SystemPrompt == "" {
		t.Error("expected non-empty system prompt body")
	}
}

func TestBuiltinAgents_ExplorerTools(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	explorer := agents["explorer"]

	// Explorer tools should be evener canonical names only.
	// The frontmatter uses evener names which pass through toolname.ClaudeToEvener unchanged.
	wantTools := map[string]bool{
		"glob":      true,
		"grep":      true,
		"read_file": true,
		"shell":     true,
		"run_code":  true,
	}
	if len(explorer.Tools) != len(wantTools) {
		t.Fatalf("Tools = %v, want exactly %v", explorer.Tools, wantTools)
	}
	for _, tool := range explorer.Tools {
		if !wantTools[tool] {
			t.Errorf("unexpected tool %q in explorer", tool)
		}
	}
	// Explorer must NOT have write_file (read-only agent).
	for _, tool := range explorer.Tools {
		if tool == "write_file" {
			t.Error("explorer should not have write_file (read-only)")
		}
	}
}

func TestBuiltinAgents_ExplorerIsReadOnly(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	explorer := agents["explorer"]
	prompt := strings.ToLower(explorer.SystemPrompt)
	if !strings.Contains(prompt, "read-only") {
		t.Error("explorer system prompt should mention read-only constraint")
	}
}

func TestBuiltinAgents_ExplorerScanWorkspaceTaskType(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	explorer := agents["explorer"]
	if len(explorer.Tasks) == 0 {
		t.Fatal("expected explorer to have seeded tasks")
	}
	if got := explorer.Tasks[0].Type; got != "research" {
		t.Errorf("explorer task[0].Type = %q, want %q", got, "research")
	}

	store := taskpkg.NewTaskStore(t.TempDir(), "explorer-test")
	if err := store.Load(); err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if err := store.PopulateFromTemplates(explorer.Tasks, nil); err != nil {
		t.Fatalf("PopulateFromTemplates: %v", err)
	}
	current, ok := store.CurrentInProgress()
	if !ok || current.Type != taskpkg.TaskTypeResearch {
		t.Fatalf("seeded task type = %q (found=%v), want %q", current.Type, ok, taskpkg.TaskTypeResearch)
	}
}

func TestBuiltinAgents_ToolNamesAreCanonical(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	for name, agent := range agents {
		for _, tool := range agent.Tools {
			// If a tool name maps to something different, it was a Claude Code name.
			mapped := toolname.ClaudeToEvener(tool)
			if mapped != tool {
				t.Errorf("agent %q tool %q is a Claude Code name (maps to %q), should use evener canonical name", name, tool, mapped)
			}
		}
	}
}

// --- builtinAgents in session ---

func TestSession_HasBuiltinExplorerAgent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	explorer, ok := sess.pluginAgents["explorer"]
	if !ok {
		t.Fatal("session should have built-in 'explorer' agent")
	}
	if explorer.PluginName != "builtin" {
		t.Errorf("explorer PluginName = %q, want %q", explorer.PluginName, "builtin")
	}
}

func TestSession_DoesNotLoadWorkflowPluginByDefault(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	if _, ok := sess.pluginAgents["reviewer"]; ok {
		t.Fatal("vanilla session should not load the coordinator workflow reviewer agent")
	}
}

func TestSession_LoadsWorkflowReviewerAgentFromConfiguredPlugin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"), execenv.NewLocalExecutionEnvironment(dir), coordinatorWorkflowSessionConfig(t, SessionConfig{}))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	reviewer, ok := sess.pluginAgents["reviewer"]
	if !ok {
		t.Fatal("session should expose the configured coordinator workflow reviewer agent")
	}
	if reviewer.PluginName != coordinatorWorkflowPluginName {
		t.Errorf("reviewer PluginName = %q, want %q", reviewer.PluginName, coordinatorWorkflowPluginName)
	}
}

func TestSession_PluginAgentOverridesBuiltin(t *testing.T) {
	t.Parallel()

	// Create a temporary plugin named "coordinator-workflow": this is the only plugin
	// flavor whose agents are exposed under their unqualified name (via
	// exposedAgentCatalogKey), so they can shadow same-named builtins in pluginAgents.
	pluginDir := makePluginDir(t, "coordinator-workflow")
	agentsDir := filepath.Join(pluginDir, "agents")
	if err := os.MkdirAll(agentsDir, 0755); err != nil {
		t.Fatalf("mkdir agents: %v", err)
	}
	explorerMD := "---\nname: explorer\ndescription: Custom explorer from plugin\nmodel: inherit\n---\nCustom prompt.\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "explorer.md"), []byte(explorerMD), 0644); err != nil {
		t.Fatalf("write explorer.md: %v", err)
	}

	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		PluginDirs: []string{pluginDir},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	explorer, ok := sess.pluginAgents["explorer"]
	if !ok {
		t.Fatal("expected explorer agent in session")
	}
	if explorer.PluginName != "coordinator-workflow" {
		t.Errorf("plugin agent should override built-in: PluginName = %q, want %q", explorer.PluginName, "coordinator-workflow")
	}
}

func TestSpawnAgent_NonBlockingSubagentSurvivesParentContextCancellation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	// Every call waits for release; only its own context ends it early, so
	// a run cancelled with its parent's context fails instead of finishing.
	started, release := make(chan struct{}), make(chan struct{})
	var startedOnce sync.Once
	adapter := newSessionScriptAdapter("openai")
	adapter.otherwise = func(ctx context.Context, _ llm.Request) (llm.Response, error) {
		startedOnce.Do(func() { close(started) })
		select {
		case <-release:
			return agenttest.FinalResponse("child done"), nil
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
	}
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	ctx, cancel := context.WithCancel(context.Background())
	created := sess.createDelegate(ctx, delegateArgs{Task: "test task"})
	if created.Err != nil {
		t.Fatalf("createDelegate: %v", created.Err)
	}
	agentID := created.ChildSessionID

	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("subagent did not start")
	}

	cancel()
	close(release)

	runResult := waitForRuntimeSubagent(t, sess, agentID)
	if !runResult.Success {
		t.Fatalf("expected success=true, got false (out=%q)", runResult.Output)
	}
	if runResult.Output != "child done" {
		t.Fatalf("expected output=%q, got %q", "child done", runResult.Output)
	}
}

func TestSpawnAgent_BlockingWithExplorerAgent(t *testing.T) {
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
		return agenttest.FinalResponse("exploration complete")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly:         testConfig{sandboxProber: bwrapCapableProber(dir)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "survey the project", AgentType: "explorer"})
	waitForRuntimeSubagent(t, sess, agentID)

	// Should have used the explorer's system prompt.
	if !strings.Contains(subagentSystemPrompt, "workspace scout") {
		t.Errorf("subagent should use explorer prompt, got:\n%.200s...", subagentSystemPrompt)
	}
}

func TestSpawnAgent_DefaultSubagentGetsComposedPrompt(t *testing.T) {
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
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "do something"})
	waitForRuntimeSubagent(t, sess, agentID)

	// Default subagent should get the subagent persona.
	if !strings.Contains(subagentSystemPrompt, "one delegated unit of work") {
		t.Error("default subagent prompt should contain subagent persona instructions")
	}
}

func TestSpawnAgent_SystemPromptFileDoesNotOverrideSubagentPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	promptFile := filepath.Join(dir, "root-system-prompt.md")
	if err := os.WriteFile(promptFile, []byte("ROOT ONLY CUSTOM PROMPT"), 0644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()

	var subagentSystemPrompt string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, m := range req.Messages {
			if m.Role == llm.RoleSystem {
				subagentSystemPrompt = m.Text()
			}
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		SystemPromptFile: promptFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	if !strings.Contains(sess.cachedSystemPrompt, "ROOT ONLY CUSTOM PROMPT") {
		t.Fatal("root cached system prompt should include the custom top-level prompt")
	}

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "do something"})
	waitForRuntimeSubagent(t, sess, agentID)

	if strings.Contains(subagentSystemPrompt, "ROOT ONLY CUSTOM PROMPT") {
		t.Fatalf("subagent prompt should not inherit the root-only system prompt override:\n%s", subagentSystemPrompt)
	}
}

// A bare resume of a delegate restores with no spawn carrier, so depth is zero;
// the persisted subagent flag still keeps the root-only prompt override out.
func TestRestoredDelegate_SystemPromptFileDoesNotOverrideSubagentPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	promptFile := filepath.Join(dir, "root-system-prompt.md")
	if err := os.WriteFile(promptFile, []byte("ROOT ONLY CUSTOM PROMPT"), 0644); err != nil {
		t.Fatal(err)
	}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	meta := schema.SessionMeta{
		// Unpersisted sessions of one process share a state root, and each
		// removes its own work dir when it closes.
		ID:         identifier.MustNewSessionID(),
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		IsSubagent: true,
		Config:     (SessionConfig{SystemPromptFile: promptFile}).toSnapshot(),
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if restored.systemPromptOverride != "" {
		t.Fatalf("restored delegate loaded the root-only prompt override %q", restored.systemPromptOverride)
	}
}

func TestSpawnAgent_ReasoningEffortApplied(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentReasoningEffort *string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		subagentReasoningEffort = req.ReasoningEffort
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "hard problem", ReasoningEffort: "xhigh"})
	waitForRuntimeSubagent(t, sess, agentID)
	if subagentReasoningEffort == nil || *subagentReasoningEffort != "xhigh" {
		got := "<nil>"
		if subagentReasoningEffort != nil {
			got = *subagentReasoningEffort
		}
		t.Errorf("subagent reasoning_effort = %s, want xhigh", got)
	}
}

// --- reviewer agent is read-only ---

func TestWorkflowPlugin_ReviewerIsReadOnly(t *testing.T) {
	t.Parallel()
	agents := coordinatorWorkflowPublicAgentsForTest(t)
	reviewer := agents["reviewer"]
	// Write tools must be absent.
	for _, tool := range reviewer.Tools {
		if tool == "write_file" || tool == "edit_file" || tool == "apply_patch" {
			t.Errorf("reviewer should not have write tool %q", tool)
		}
	}
	// Read tools must be present — reviewer.md declares [glob, grep, read_file, shell].
	wantReadTools := map[string]bool{
		"glob":      false,
		"grep":      false,
		"read_file": false,
	}
	for _, tool := range reviewer.Tools {
		if _, ok := wantReadTools[tool]; ok {
			wantReadTools[tool] = true
		}
	}
	for tool, found := range wantReadTools {
		if !found {
			t.Errorf("reviewer should have read tool %q, got tools: %v", tool, reviewer.Tools)
		}
	}
}

// --- task_list preserved for all subagents ---

func TestSpawnAgent_TaskListPreservedForNamedAgent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentTools []string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, td := range req.Tools {
			subagentTools = append(subagentTools, td.Name)
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly:         testConfig{sandboxProber: bwrapCapableProber(dir)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Spawn an explorer (named agent with explicit tool list that doesn't include task_list).
	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "explore the code", AgentType: "explorer"})
	waitForRuntimeSubagent(t, sess, agentID)

	// task_list should be in the subagent's tools even though explorer.md doesn't list it.
	hasTaskList := slices.Contains(subagentTools, "task_list")
	if !hasTaskList {
		t.Errorf("named subagent should have task_list, got tools: %v", subagentTools)
	}
}

func TestSpawnAgent_BuiltinSubagentKeepsDelegateSendTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentTools []string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, td := range req.Tools {
			subagentTools = append(subagentTools, td.Name)
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "observe and call back", AgentType: "subagent"})
	waitForRuntimeSubagent(t, sess, agentID)

	toolSet := map[string]bool{}
	for _, name := range subagentTools {
		toolSet[name] = true
	}
	if !toolSet["delegate_send"] {
		t.Fatalf("built-in subagent tools = %v, want delegate_send for child delegate follow-up", subagentTools)
	}
	if !toolSet["job_watch"] {
		t.Fatalf("built-in subagent tools = %v, want job_watch so a leaf that runs jobs can await its own promoted job (#2645)", subagentTools)
	}
	if toolSet["delegate"] {
		t.Fatalf("built-in subagent tools = %v, must keep leaf role without delegate", subagentTools)
	}
}

func TestSpawnAgent_AllToolsAgentStripsAgentManagementTools(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentTools []string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, td := range req.Tools {
			subagentTools = append(subagentTools, td.Name)
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "help with the task", AgentType: "default", DelegationAllowance: new(0)})
	waitForRuntimeSubagent(t, sess, agentID)

	for _, want := range []string{"task_list"} {
		found := slices.Contains(subagentTools, want)
		if !found {
			t.Errorf("all-tools agent should retain %q, got tools: %v", want, subagentTools)
		}
	}
	for _, forbidden := range rootOnlySubagentTools() {
		for _, name := range subagentTools {
			if name == forbidden {
				t.Errorf("all-tools subagent should not receive root-only tool %q, got tools: %v", forbidden, subagentTools)
			}
		}
	}
}

func TestSpawnAgent_DirectNestedCallRejected(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") }))

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "help with a task", DelegationAllowance: new(0)})
	sub := sess.getSub(agentID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("subagent %q not found", agentID)
	}

	if nested := sub.sess.createDelegate(context.Background(), delegateArgs{Task: "nested"}); nested.Err == nil {
		t.Fatal("expected delegation rejection for child with allowance 0")
	}
}

// --- subagent.md leaf callback tools ---

func TestBuiltinAgents_SubagentHasLeafCallbackTools(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	sub := agents["subagent"]
	want := map[string]bool{
		"task_list":     false,
		"delegate_send": false,
	}
	for _, tool := range sub.Tools {
		if _, ok := want[tool]; ok {
			want[tool] = true
		}
	}
	for tool, found := range want {
		if !found {
			t.Errorf("subagent should have %s in tools, got: %v", tool, sub.Tools)
		}
	}
}

// TestCovBuiltinAgents covers builtinAgents and cloneBuiltinAgents.
func TestCovBuiltinAgents(t *testing.T) {
	t.Parallel()
	// This exercises the cached path (sync.Once already fired by prior tests
	// or by this call).
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents() error: %v", err)
	}
	if len(agents) == 0 {
		t.Fatal("expected at least one builtin agent")
	}
	doctor, ok := agents["doctor"]
	if !ok || len(doctor.Tools) == 0 || len(doctor.Skills) == 0 {
		t.Fatalf("builtin doctor lacks mutable tools/skills fixture: %+v", doctor)
	}
	explorer, ok := agents["explorer"]
	if !ok || len(explorer.Tasks) == 0 {
		t.Fatalf("builtin explorer lacks mutable tasks fixture: %+v", explorer)
	}
	wantDoctorTool := doctor.Tools[0]
	wantDoctorSkill := doctor.Skills[0]
	wantExplorerTask := explorer.Tasks[0]
	doctor.Tools[0] = "mutated-api-tool"
	doctor.Skills[0] = "mutated-api-skill"
	explorer.Tasks[0].Title = "mutated-api-task"
	agents["doctor"] = doctor
	agents["explorer"] = explorer

	// Mutating the returned map and nested slices must not change the cached
	// values returned by the API on its next call.
	var cachedName string
	for name := range agents {
		cachedName = name
		break
	}
	delete(agents, cachedName)
	agents2, err := builtinAgents()
	if err != nil {
		t.Fatalf("second builtinAgents() error: %v", err)
	}
	if _, ok := agents2[cachedName]; !ok {
		t.Fatalf("deleting %q from one result mutated the builtin cache", cachedName)
	}
	doctor2 := agents2["doctor"]
	explorer2 := agents2["explorer"]
	if doctor2.Tools[0] != wantDoctorTool || doctor2.Skills[0] != wantDoctorSkill || explorer2.Tasks[0] != wantExplorerTask {
		t.Fatalf("builtinAgents returned cache-aliased nested values: doctor=%+v explorer task=%+v", doctor2, explorer2.Tasks[0])
	}

	// cloneBuiltinAgents must also copy every mutable slice in an Agent value.
	source := map[string]plugin.Agent{
		"worker": {
			Name:   "worker",
			Tools:  []string{"read_file", "exec_command"},
			Skills: []string{"review", "testing"},
			Tasks:  []task.TaskTemplate{{Title: "inspect", Prompt: "inspect code"}, {Title: "verify", Prompt: "run tests"}},
		},
	}
	cloned := cloneBuiltinAgents(source)
	worker := cloned["worker"]
	worker.Tools[0] = "mutated-tool"
	worker.Skills[0] = "mutated-skill"
	worker.Tasks[0].Title = "mutated-task"
	cloned["worker"] = worker
	delete(cloned, "worker")
	original := source["worker"]
	if original.Tools[0] != "read_file" || original.Skills[0] != "review" || original.Tasks[0].Title != "inspect" {
		t.Fatalf("clone shares mutable agent storage with source: source=%+v", original)
	}
	if _, ok := source["worker"]; !ok {
		t.Fatal("deleting from clone changed source map")
	}
}
