package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/anthropic"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/google"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

func findToolDef(defs []llm.ToolDefinition, name string) (llm.ToolDefinition, bool) {
	for _, d := range defs {
		if d.Name == name {
			return d, true
		}
	}
	return llm.ToolDefinition{}, false
}

func toolProp(td llm.ToolDefinition, prop string) (map[string]any, bool) {
	if td.Parameters == nil {
		return nil, false
	}
	props, ok := td.Parameters["properties"].(map[string]any)
	if !ok {
		return nil, false
	}
	p, ok := props[prop].(map[string]any)
	return p, ok
}

// Regime 1: Anthropic Claude sees both image/png and application/pdf natively inline.
// vision_prompt is omitted from advertised properties.
func TestSessionReadFileSchema_Regime1_AnthropicClaude(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("anthropic", nil))
	prof, err := provider.Resolve(provider.EmbeddedRegistry(), "anthropic/claude-opus-4-5")
	if err != nil {
		t.Fatalf("resolve claude: %v", err)
	}
	sess := newSession(t, withClient(client), withProfile(prof),
		withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))

	defs := sess.ToolDefinitions()
	rf, ok := findToolDef(defs, "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); hasVisionPrompt {
		t.Fatalf("read_file advertised vision_prompt in Regime 1; def: %+v", rf)
	}

	var mr llm.ToolDefinition
	if sess.isDeferredTool("memory_read") {
		sess.mu.Lock()
		mr, ok = sess.deferredToolDefinitionLocked("memory_read")
		sess.mu.Unlock()
	} else {
		mr, ok = findToolDef(defs, "memory_read")
	}
	if !ok {
		t.Fatal("memory_read missing from both advertised and deferred definitions")
	}
	if _, hasVisionPrompt := toolProp(mr, "vision_prompt"); hasVisionPrompt {
		t.Fatalf("memory_read advertised vision_prompt in Regime 1; def: %+v", mr)
	}
}

// Regime 1: Explorer agents do not run vision side-channel calls.
func TestSessionReadFileSchema_Regime1_Explorer(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("openai", nil))
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{AgentName: "explorer"}))

	defs := sess.ToolDefinitions()
	rf, ok := findToolDef(defs, "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); hasVisionPrompt {
		t.Fatalf("explorer read_file advertised vision_prompt; def: %+v", rf)
	}
}

// Regime 1: VisionModel set to off, none, or disabled disables the side-channel.
func TestSessionReadFileSchema_Regime1_VisionOff(t *testing.T) {
	t.Parallel()
	for _, setting := range []string{"off", "none", "disabled"} {
		t.Run(setting, func(t *testing.T) {
			client := llm.NewClient()
			client.Register(newFakeErrAdapter("openai", nil))
			sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2")),
				withConfig(SessionConfig{VisionModel: setting}))

			defs := sess.ToolDefinitions()
			rf, ok := findToolDef(defs, "read_file")
			if !ok {
				t.Fatal("read_file not advertised")
			}
			if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); hasVisionPrompt {
				t.Fatalf("read_file advertised vision_prompt when VisionModel=%q", setting)
			}
		})
	}
}

// Regime 2: OpenAI gpt-5.2 sees images natively inline, but PDFs use the side-channel.
// vision_prompt is kept in advertised properties.
func TestSessionReadFileSchema_Regime2_OpenAIGpt52(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("openai", nil))
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))

	defs := sess.ToolDefinitions()
	rf, ok := findToolDef(defs, "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); !hasVisionPrompt {
		t.Fatalf("read_file omitted vision_prompt in Regime 2; def: %+v", rf)
	}

	var mr llm.ToolDefinition
	if sess.isDeferredTool("memory_read") {
		sess.mu.Lock()
		mr, ok = sess.deferredToolDefinitionLocked("memory_read")
		sess.mu.Unlock()
	} else {
		mr, ok = findToolDef(defs, "memory_read")
	}
	if !ok {
		t.Fatal("memory_read missing from both advertised and deferred definitions")
	}
	if _, hasVPMR := toolProp(mr, "vision_prompt"); !hasVPMR {
		t.Fatalf("memory_read omitted vision_prompt in Regime 2; def: %+v", mr)
	}
}

// Regime 3: Text-only model keeps vision_prompt in advertised properties.
func TestSessionReadFileSchema_Regime3_TextOnlyPrimary(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("openai", nil))
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2-codex")),
		withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))

	defs := sess.ToolDefinitions()
	rf, ok := findToolDef(defs, "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); !hasVisionPrompt {
		t.Fatalf("read_file omitted vision_prompt in Regime 3; def: %+v", rf)
	}
}

// Regime 3: Explicitly configured VisionModel keeps vision_prompt in advertised properties.
func TestSessionReadFileSchema_Regime3_ExplicitVisionModel(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("openai", nil))
	client.Register(newFakeErrAdapter("anthropic", nil))
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{VisionModel: "anthropic/claude-x"}))

	defs := sess.ToolDefinitions()
	rf, ok := findToolDef(defs, "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); !hasVisionPrompt {
		t.Fatalf("read_file omitted vision_prompt in Regime 3 explicit; def: %+v", rf)
	}
}

// SetModel dynamically switches regimes and updates ToolDefinitions properties.
func TestSessionReadFileSchema_SetModelDynamicSwitching(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("openai", nil))
	client.Register(newFakeErrAdapter("anthropic", nil))
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(provider.EmbeddedRegistry(), ref)
			},
		}))

	// Starts in Regime 2 (vision_prompt present)
	defs := sess.ToolDefinitions()
	rf, _ := findToolDef(defs, "read_file")
	if _, hasVP := toolProp(rf, "vision_prompt"); !hasVP {
		t.Fatalf("expected Regime 2 at start; def: %+v", rf)
	}

	// Switch to Claude -> Regime 1 (vision_prompt omitted)
	if err := sess.SetModel("", "anthropic/claude-opus-4-5"); err != nil {
		t.Fatalf("SetModel claude: %v", err)
	}
	defs = sess.ToolDefinitions()
	rf, _ = findToolDef(defs, "read_file")
	if _, hasVP := toolProp(rf, "vision_prompt"); hasVP {
		t.Fatalf("expected Regime 1 after switch to claude; def: %+v", rf)
	}

	// Switch to text-only codex -> Regime 3 (vision_prompt present)
	if err := sess.SetModel("", "openai/gpt-5.2-codex"); err != nil {
		t.Fatalf("SetModel codex: %v", err)
	}
	defs = sess.ToolDefinitions()
	rf, _ = findToolDef(defs, "read_file")
	if _, hasVP := toolProp(rf, "vision_prompt"); !hasVP {
		t.Fatalf("expected Regime 3 after switch to codex; def: %+v", rf)
	}

	// SetVisionModel off -> Regime 1 (vision_prompt omitted)
	if err := sess.SetVisionModel("off"); err != nil {
		t.Fatalf("SetVisionModel off: %v", err)
	}
	defs = sess.ToolDefinitions()
	rf, _ = findToolDef(defs, "read_file")
	if _, hasVP := toolProp(rf, "vision_prompt"); hasVP {
		t.Fatalf("expected Regime 1 after SetVisionModel off; def: %+v", rf)
	}
}

// Critical requirement: s.reg's underlying validation schema accepts vision_prompt
// in all regimes so callers that pass it never error with additionalProperties: false.
func TestSessionReadFileSchema_RegistryValidationAcceptsVisionPromptInAllRegimes(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("anthropic", nil))
	prof, err := provider.Resolve(provider.EmbeddedRegistry(), "anthropic/claude-opus-4-5")
	if err != nil {
		t.Fatalf("resolve claude: %v", err)
	}
	memDir := t.TempDir()
	sess := newSession(t, withClient(client), withProfile(prof), withDir(t.TempDir()),
		withConfig(SessionConfig{MemoryStateRoot: memDir}))

	// Verify we are in Regime 1 (vision_prompt omitted from wire)
	rf, _ := findToolDef(sess.ToolDefinitions(), "read_file")
	if _, hasVP := toolProp(rf, "vision_prompt"); hasVP {
		t.Fatal("read_file should omit vision_prompt on the wire in Regime 1")
	}

	// Create test file
	tmpFile := filepath.Join(sess.env.WorkingDirectory(), "test.txt")
	if err := os.WriteFile(tmpFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Call read_file with vision_prompt via registry
	regTool := sess.reg.Get("read_file")
	if regTool == nil {
		t.Fatal("read_file not registered in s.reg")
	}
	args := map[string]any{
		"file_path":     "test.txt",
		"vision_prompt": "describe it please",
		"intent":        "Reading file for test",
	}
	if err := regTool.Schema.Validate(args); err != nil {
		t.Fatalf("s.reg schema rejected vision_prompt in Regime 1: %v", err)
	}
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "call_rf", Name: "read_file",
		Arguments: []byte(`{"file_path":"test.txt","vision_prompt":"describe it please","intent":"Reading file for test"}`),
	})
	if res.IsError {
		t.Fatalf("ExecuteCall read_file with vision_prompt failed in Regime 1: %v", res.Output)
	}

	// Call memory_read with vision_prompt via registry
	memTool := sess.reg.Get("memory_read")
	if memTool == nil {
		t.Fatal("memory_read not registered in s.reg")
	}
	memArgs := map[string]any{
		"file_path":     "MEMORY.md",
		"scope":         "personal",
		"vision_prompt": "describe it please",
		"intent":        "Reading memory for test",
	}
	if err := memTool.Schema.Validate(memArgs); err != nil {
		t.Fatalf("s.reg schema rejected memory_read vision_prompt in Regime 1: %v", err)
	}
}

func TestDefEditFile_ProviderSchemaEmission(t *testing.T) {
	t.Parallel()
	defs := []llm.ToolDefinition{tool.DefEditFile()}

	t.Run("anthropic", func(t *testing.T) {
		emitted := defs
		if sent, changed := (&anthropic.Protocol{}).EmitToolSchemas(defs, registry.Resolved{Protocol: registry.ProtocolAnthropic}); changed {
			emitted = sent
		}
		if len(emitted) != 1 || emitted[0].Name != "edit_file" {
			t.Fatalf("anthropic emitted = %+v", emitted)
		}
		props := emitted[0].Parameters["properties"].(map[string]any)
		if _, ok := props["edits"]; !ok {
			t.Fatalf("anthropic emitted missing edits: %+v", props)
		}
	})

	t.Run("google", func(t *testing.T) {
		emitted := defs
		if sent, changed := (&google.Protocol{}).EmitToolSchemas(defs, registry.Resolved{Protocol: registry.ProtocolGoogle}); changed {
			emitted = sent
		}
		if len(emitted) != 1 || emitted[0].Name != "edit_file" {
			t.Fatalf("google emitted = %+v", emitted)
		}
		props := emitted[0].Parameters["properties"].(map[string]any)
		if _, ok := props["edits"]; !ok {
			t.Fatalf("google emitted missing edits: %+v", props)
		}
	})

	t.Run("openai chatcompletions", func(t *testing.T) {
		for _, strict := range []bool{false, true} {
			row := registry.Resolved{Protocol: registry.ProtocolOpenAIChat}
			row.Caps.StrictTools = new(strict)
			emitted := defs
			if sent, changed := (&chatcompletions.Protocol{}).EmitToolSchemas(defs, row); changed {
				emitted = sent
			}
			if len(emitted) != 1 || emitted[0].Name != "edit_file" {
				t.Fatalf("chatcompletions strict=%v emitted = %+v", strict, emitted)
			}
			props := emitted[0].Parameters["properties"].(map[string]any)
			if _, ok := props["edits"]; !ok {
				t.Fatalf("chatcompletions strict=%v missing edits: %+v", strict, props)
			}
		}
	})

	t.Run("openai responses", func(t *testing.T) {
		for _, strict := range []bool{false, true} {
			row := registry.Resolved{Protocol: registry.ProtocolOpenAIResponses}
			row.Caps.StrictTools = new(strict)
			emitted := defs
			if sent, changed := (&responses.Protocol{}).EmitToolSchemas(defs, row); changed {
				emitted = sent
			}
			if len(emitted) != 1 || emitted[0].Name != "edit_file" {
				t.Fatalf("responses strict=%v emitted = %+v", strict, emitted)
			}
			props := emitted[0].Parameters["properties"].(map[string]any)
			if _, ok := props["edits"]; !ok {
				t.Fatalf("responses strict=%v missing edits: %+v", strict, props)
			}
		}
	})
}
