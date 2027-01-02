package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/workspace"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func renderPromptForTest(t *testing.T, p *provider.Profile, data promptData) string {
	t.Helper()
	if data.Surface == "" {
		data.Surface = p.Surface()
	}
	if data.Model == "" {
		data.Model = p.Model()
	}
	if data.ResultToolName == "" {
		data.ResultToolName = "communicate"
	}
	result, err := executeSystemPromptTemplate(data)
	if err != nil {
		t.Fatalf("render system prompt: %v", err)
	}
	return result
}

// requiredListsIntent reports whether a tool schema's required list carries
// the shared intent argument, preserving the element type it was built with
// ([]string from the builtin builders, []any from JSON-assembled schemas).
func requiredListsIntent(params map[string]any) bool {
	switch required := params["required"].(type) {
	case []string:
		return slices.Contains(required, "intent")
	case []any:
		for _, value := range required {
			if s, ok := value.(string); ok && s == "intent" {
				return true
			}
		}
	}
	return false
}

func TestProviderProfiles_AddIntentToWorkToolSchemas(t *testing.T) {
	t.Parallel()
	profiles := []*provider.Profile{
		NewOpenAIProfile("gpt-5.2"),
		newAnthropicProfile("claude-test"),
		newGeminiProfile("gemini-test"),
		newOpenAICompatProfile("openrouter", "openai/gpt-test", 0),
	}
	for _, p := range profiles {
		nameMap := p.ToolNameMap()
		for _, td := range p.ToolDefinitions() {
			canonicalName := td.Name
			td = toolcatalog.WireToolDef(td, nameMap, "communicate")
			props, _ := td.Parameters["properties"].(map[string]any)
			if props == nil {
				t.Fatalf("%s/%s has no properties schema", p.ID(), td.Name)
			}
			_, hasIntent := props["intent"]
			if canonicalName == "communicate" {
				if hasIntent {
					t.Fatalf("%s/%s should not advertise intent", p.ID(), td.Name)
				}
				if requiredListsIntent(td.Parameters) {
					t.Fatalf("%s/%s should not require intent", p.ID(), td.Name)
				}
				continue
			}
			if !hasIntent {
				t.Fatalf("%s/%s missing intent parameter", p.ID(), td.Name)
			}
			// The wire contract: work tools advertise intent as REQUIRED
			// (WithIntentParameterRequired), while the registry's validation
			// schema keeps it optional — see TestWithIntentParameter_LeavesRequiredUntouched.
			if !requiredListsIntent(td.Parameters) {
				t.Fatalf("%s/%s missing intent in required", p.ID(), td.Name)
			}
		}
	}
}

func TestSystemPrompt_DefaultAgentDoesNotUseCoordinatorRole(t *testing.T) {
	t.Parallel()
	prompt := renderPromptForTest(t, NewOpenAIProfile("gpt-5.4"), promptData{})
	if role := strings.TrimSpace(coordinatorWorkflowAgentForTest(t, "coordinator").SystemPrompt); strings.Contains(prompt, role) {
		t.Fatal("default prompt carries the coordinator role")
	}
}

func TestSystemPrompt_RendersForModelSwitchedProfile(t *testing.T) {
	t.Parallel()
	cloned := NewOpenAIProfile("gpt-5.2").WithModel("gpt-4.1-mini")
	if renderPromptForTest(t, cloned, promptData{WorkingDir: "/tmp", Platform: "linux"}) == "" {
		t.Fatalf("cloned profile has empty system prompt")
	}
}

// WS3: Tool name mapping
// wiredToolNames returns the set of tool names the profile advertises to the
// model — the agent wire form (provider-specific renaming applied).
func wiredToolNames(p *provider.Profile) map[string]bool {
	nameMap := p.ToolNameMap()
	names := map[string]bool{}
	for _, td := range p.ToolDefinitions() {
		names[toolcatalog.WireToolDef(td, nameMap, "communicate").Name] = true
	}
	return names
}

func TestToolNameMapping_OpenAI(t *testing.T) {
	t.Parallel()
	toolNames := wiredToolNames(NewOpenAIProfile("gpt-5.2"))
	// OpenAI advertises provider-specific names to the model.
	if !toolNames["exec_command"] {
		t.Fatal("OpenAI wire defs should contain exec_command (mapped from shell)")
	}
	if !toolNames["grep_files"] {
		t.Fatal("OpenAI wire defs should contain grep_files (mapped from grep)")
	}
	if !toolNames["find_files"] {
		t.Fatal("OpenAI wire defs should contain find_files (mapped from glob)")
	}
	// Should NOT contain canonical names for mapped tools.
	if toolNames["shell"] {
		t.Fatal("OpenAI wire defs should not contain canonical 'shell'")
	}
	if toolNames["grep"] {
		t.Fatal("OpenAI wire defs should not contain canonical 'grep'")
	}
	if toolNames["glob"] {
		t.Fatal("OpenAI wire defs should not contain canonical 'glob'")
	}
}

// TestToolNameMapping_NoWireNameCollisions asserts no two canonical tools
// map to the same wire name within any profile's toolNameMap. A collision
// means one of the two tools would be shadowed at the session wire edge
// (see rebuildToolDefsCache in session_tools.go).
func TestToolNameMapping_NoWireNameCollisions(t *testing.T) {
	t.Parallel()
	profiles := []*provider.Profile{
		NewOpenAIProfile("gpt-5.2"),
		newAnthropicProfile("claude-test"),
		newGeminiProfile("gemini-test"),
		newMiniMaxProfile("MiniMax-M2.7"),
		newOpenRouterAnthropicProfile("anthropic/claude-test"),
		newOpenAICompatProfile("openrouter", "openai/gpt-test", 0),
		newOpenAICompatProfile("kimi", "kimi-test", 0),
		newOpenAICompatProfile("glm", "glm-test", 0),
		newOpenAICompatProfile("ollama", "llama3", 0),
	}
	for _, p := range profiles {
		t.Run(p.ID(), func(t *testing.T) {
			nameMap := p.ToolNameMap()
			if len(nameMap) == 0 {
				return
			}
			// Every canonical tool name not explicitly remapped keeps its own
			// name on the wire. A collision occurs when a mapped wire name equals
			// another canonical tool's effective wire name (itself unmapped, or
			// mapped to the same target).
			wireToCanonical := map[string]string{}
			for _, td := range p.ToolDefinitions() {
				wire := td.Name
				if mapped, ok := nameMap[td.Name]; ok {
					wire = mapped
				}
				if prevCanonical, exists := wireToCanonical[wire]; exists {
					t.Fatalf("wire name %q claimed by both canonical %q and %q", wire, prevCanonical, td.Name)
				}
				wireToCanonical[wire] = td.Name
			}
		})
	}
}

// TestToolNameMapping_OpenAI_ListDirNotShadowed exercises the full session
// wire-tool assembly (profile tools + registry tools), where the real
// list_dir directory-listing tool is registered separately from the
// profile's glob tool. Before the fix, OpenAI mapped glob->list_dir, and
// rebuildToolDefsCache's shadowing workaround silently dropped the real
// list_dir tool from the wire. After the fix, glob maps to find_files and
// list_dir keeps its own name unshadowed.
func TestToolNameMapping_OpenAI_ListDirNotShadowed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	names := map[string]bool{}
	for _, td := range sess.ToolDefinitions() {
		names[td.Name] = true
	}
	if !names["find_files"] {
		t.Fatal("OpenAI session tools should contain find_files (mapped from glob)")
	}
	if !names["list_dir"] {
		t.Fatal("OpenAI session tools should contain list_dir (the real directory-listing tool) unshadowed")
	}
	if !names["grep_files"] {
		t.Fatal("OpenAI session tools should contain grep_files (mapped from grep)")
	}
}

func TestToolNameMapping_Gemini(t *testing.T) {
	t.Parallel()
	toolNames := wiredToolNames(newGeminiProfile("gemini-test"))
	if !toolNames["run_shell_command"] {
		t.Fatal("Gemini wire defs should contain run_shell_command (mapped from shell)")
	}
	if !toolNames["grep_search"] {
		t.Fatal("Gemini wire defs should contain grep_search (mapped from grep)")
	}
	if !toolNames["list_directory"] {
		t.Fatal("Gemini wire defs should contain list_directory (mapped from list_dir)")
	}
}

func TestToolNameMapping_Anthropic_NoMapping(t *testing.T) {
	t.Parallel()
	p := newAnthropicProfile("claude-test")
	toolNames := map[string]bool{}
	for _, td := range p.ToolDefinitions() {
		toolNames[td.Name] = true
	}
	// Anthropic uses canonical names.
	if !toolNames["shell"] {
		t.Fatal("Anthropic ToolDefinitions should contain canonical 'shell'")
	}
	if !toolNames["grep"] {
		t.Fatal("Anthropic ToolDefinitions should contain canonical 'grep'")
	}
	if !toolNames["glob"] {
		t.Fatal("Anthropic ToolDefinitions should contain canonical 'glob'")
	}
}

func TestApplyPatch_DescriptionIncludesCapabilities(t *testing.T) {
	t.Parallel()
	d := tool.DefApplyPatch()
	if !strings.Contains(d.Description, "creating") || !strings.Contains(d.Description, "deleting") || !strings.Contains(d.Description, "modifying") {
		t.Fatalf("apply_patch description missing capability summary: %q", d.Description)
	}
}

func TestProviderProfile_NewToolRegistry_ContainsProfileTools(t *testing.T) {
	t.Parallel()
	profiles := []*provider.Profile{
		NewOpenAIProfile("gpt-5.2"),
		newAnthropicProfile("claude-test"),
		newGeminiProfile("gemini-test"),
	}
	for _, p := range profiles {
		t.Run(p.ID(), func(t *testing.T) {
			reg, err := toolcatalog.NewProfileToolRegistry(p)
			if err != nil {
				t.Fatal(err)
			}
			if reg == nil {
				t.Fatal("tool.NewRegistry() returned nil")
			}

			// Build the set of canonical names from p.toolDefs (the internal
			// field). We can derive them by reverse-mapping ToolDefinitions()
			// through ToolNameMap().
			reverseMap := map[string]string{} // provider-name → canonical
			if nm := p.ToolNameMap(); nm != nil {
				for canon, prov := range nm {
					reverseMap[prov] = canon
				}
			}

			for _, td := range p.ToolDefinitions() {
				canonical := td.Name
				if c, ok := reverseMap[td.Name]; ok {
					canonical = c
				}
				tool := reg.Get(canonical)
				if tool == nil {
					t.Errorf("tool %q (canonical) should be in registry", canonical)
					continue
				}
				if tool.Exec == nil {
					t.Errorf("tool %q should have a non-nil placeholder Exec", canonical)
				}
			}

			// Registry should contain exactly the profile's tools, no more.
			names := reg.Names()
			if len(names) != len(p.ToolDefinitions()) {
				t.Errorf("registry has %d tools, profile defines %d: got %v",
					len(names), len(p.ToolDefinitions()), names)
			}
		})
	}
}

func TestProviderProfile_NewToolRegistry_PlaceholderExecReturnsError(t *testing.T) {
	t.Parallel()
	p := newAnthropicProfile("claude-test")
	reg, err := toolcatalog.NewProfileToolRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	tool := reg.Get("read_file")
	if tool == nil {
		t.Fatal("read_file not found")
	}
	_, err = tool.Exec(nil, nil, map[string]any{})
	if err == nil {
		t.Fatal("placeholder Exec should return an error")
	}
	if !strings.Contains(err.Error(), "not wired") {
		t.Fatalf("expected 'not wired' error, got: %v", err)
	}
}

func TestProviderProfile_NewToolRegistry_CacheReturnsIndependentRegistry(t *testing.T) {
	t.Parallel()
	p := newAnthropicProfile("claude-test")
	first, err := toolcatalog.NewProfileToolRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	first.Remove("read_file")
	if first.Get("read_file") != nil {
		t.Fatal("read_file survived removal from first registry")
	}

	second, err := toolcatalog.NewProfileToolRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	if second.Get("read_file") == nil {
		t.Fatal("cached profile registry shared mutable tool map with caller")
	}
}

func TestBuildSystemPrompt_WorkspaceSection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create a realistic workspace.
	for _, f := range []struct{ path, content string }{
		{"main.py", "print('hello')\n"},
		{"utils.py", "def helper(): pass\n"},
		{"src/core.py", "class Core: pass\n"},
		{"tests/test_main.py", "def test_main(): pass\n"},
		{"test.sh", "#!/bin/bash\nexit 0\n"},
		{"Makefile", "all:\n\techo ok\ntest:\n\t./test.sh\nclean:\n\trm -f *.o\n"},
	} {
		p := filepath.Join(dir, f.path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f.content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	env := schema.EnvironmentInfo{
		WorkingDir: dir,
		Platform:   "linux",
		Today:      "2026-03-01",
		Workspace:  workspace.Scan(dir),
	}

	p := NewOpenAIProfile("gpt-5.3-codex")
	prompt := renderPromptForTest(t, p, promptData{
		WorkingDir:    env.WorkingDir,
		Platform:      env.Platform,
		Today:         env.Today,
		WorkspaceTree: env.Workspace.Tree,
		BuildInfo:     env.Workspace.BuildInfo,
	})

	// Should contain the directory tree.
	if !strings.Contains(prompt, "main.py") {
		t.Error("workspace section missing main.py in tree")
	}
	if !strings.Contains(prompt, "src/") {
		t.Error("workspace section missing src/ directory")
	}

	// Should highlight test files.
	if !strings.Contains(prompt, "test.sh") || !strings.Contains(prompt, "test_main.py") {
		t.Error("workspace section missing test file callout")
	}

	// Should show build system info.
	if !strings.Contains(prompt, "Makefile") {
		t.Error("workspace section missing Makefile info")
	}
}

func TestDefCommunicate_DefaultSchema_NoDecisionField(t *testing.T) {
	t.Parallel()
	// Default communicate schema should NOT include the decision field.
	// Decision is only needed for orchestration (toil) and gives the model
	// an escape hatch to rationalize giving up in standalone mode.
	td := tool.DefCommunicate()
	props, _ := td.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	outProps, _ := output["properties"].(map[string]any)

	if _, exists := outProps["decision"]; exists {
		t.Fatal("default communicate schema should not have decision field")
	}

	// output.required should not include "decision"
	required, _ := output["required"].([]string)
	for _, r := range required {
		if r == "decision" {
			t.Fatal("default communicate output.required should not include decision")
		}
	}
}

func TestWithAllowedDecisions_RegistryPreservesDecisionSchema(t *testing.T) {
	t.Parallel()
	// Regression: registerCommunicateTool must pick up the profile's
	// communicate definition (with the decision field injected by
	// WithAllowedDecisions) via its reg.Get guard, rather than overwriting it
	// with the plain DefCommunicateNamed base definition.
	p := WithAllowedDecisions(NewOpenAIProfile("gpt-5.2"), []string{"approved", "rejected"})
	reg, err := toolcatalog.NewProfileToolRegistry(p)
	if err != nil {
		t.Fatal(err)
	}

	// Call the real production function. If its reg.Get guard is removed, it
	// will overwrite the profile's decision-bearing definition with the plain
	// base, and the assertion below will fail.
	deps := &toolDeps{
		emit:                   func(events.EventData) {},
		deliverCommunicate:     func(events.CommunicateData) error { return nil },
		abort:                  func(context.Context) error { return nil },
		drainSteering:          func() []steeringMessage { return nil },
		prependSteering:        func([]steeringMessage) {},
		resultToolName:         func() string { return "communicate" },
		setCommunicateTerminal: func(context.Context, string, string, string, any) bool { return true },
	}
	_ = registerCommunicateTool(reg, deps)

	final := reg.Get("communicate")
	if final == nil {
		t.Fatal("communicate not found in registry after registerCommunicateTool")
	}
	props, _ := final.Definition.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	outProps, _ := output["properties"].(map[string]any)
	if _, exists := outProps["decision"]; !exists {
		t.Fatal("decision field lost by registerCommunicateTool — guard (reg.Get check) missing from production code")
	}
}
