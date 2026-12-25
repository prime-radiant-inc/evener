package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
)

// ---------- Test: Prompt hook with real LLM ----------

func TestLive_Hooks_PromptWithRealLLM(t *testing.T) {
	t.Parallel()
	skipWithoutAPIKey(t)

	// Create a plugin with a prompt hook.
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)

	mkdir(t, dir, ".claude-plugin")
	writeFile(t, dir, ".claude-plugin/plugin.json", `{"name": "prompt-test"}`)

	mkdir(t, dir, "hooks")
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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: real LLM API round trip; only fires on a genuine hang.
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
	if _, ok := sess.skills.Entries["fixture-plugin:math-helper"]; !ok {
		t.Error("skill fixture-plugin:math-helper not in session")
	}
	if _, ok := sess.skills.Entries["fixture-plugin:code-review"]; !ok {
		t.Error("skill fixture-plugin:code-review not in session")
	}

	// Verify plugin agents available
	if _, ok := sess.pluginAgents["fixture-plugin:analyzer"]; !ok {
		t.Error("agent fixture-plugin:analyzer not in session")
	}
	if _, ok := sess.pluginAgents["fixture-plugin:writer"]; !ok {
		t.Error("agent fixture-plugin:writer not in session")
	}

	// Verify MCP tools registered
	mcpToolFound := false
	for _, td := range sess.mcpTools {
		if strings.Contains(td.Name, "echo") {
			mcpToolFound = true
			break
		}
	}
	if !mcpToolFound {
		names := make([]string, len(sess.mcpTools))
		for i, td := range sess.mcpTools {
			names[i] = td.Name
		}
		t.Errorf("MCP echo tool not found in session, tools: %v", names)
	}

	// Verify hook runner is set up
	if sess.hookRunner == nil {
		t.Fatal("hooks.Runner should not be nil")
	}

	// Process a simple input through the session.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // TRIPWIRE: real LLM session turn over MCP+hooks; only fires on a genuine hang.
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

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // TRIPWIRE: real LLM tool-call round trip over MCP; only fires on a genuine hang.
	defer cancel()

	// Ask the LLM to use the MCP echo tool.
	// Find the actual tool name first.
	var echoToolName string
	for _, td := range sess.mcpTools {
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

// ---------- Test: Real superpowers plugin through Session ----------

func TestLive_Session_RealSuperpowersPlugin(t *testing.T) {
	t.Parallel()
	superpowersDir := filepath.Join(pluginCacheDir(), "superpowers", "4.3.0")
	if _, err := os.Stat(superpowersDir); err != nil {
		t.Skip("superpowers plugin not installed")
	}

	// Use fakeAdapter to inspect what the session does with the plugin.
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		sysPrompt := ""
		for _, msg := range req.Messages {
			if msg.Role == llm.RoleSystem {
				sysPrompt = msg.Text()
				break
			}
		}
		if !strings.Contains(sysPrompt, "superpowers:code-reviewer") {
			return llm.Response{Message: llm.Assistant("FAIL: superpowers agent not in prompt")}
		}
		return llm.Response{Message: llm.Assistant("PASS: superpowers loaded")}
	})

	c := llm.NewClient()
	c.Register(f)

	workDir := t.TempDir()
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		PluginDirs: []string{superpowersDir},
		MaxTurns:   2,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Drain events
	drainSessionEvents(sess)

	// Verify skills were loaded
	tddKey := "superpowers:test-driven-development"
	if _, ok := sess.skills.Entries[tddKey]; !ok {
		sess.Close()
		t.Fatalf("TDD skill not loaded into session")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // TRIPWIRE: real LLM session turn with a real skill loaded; only fires on a genuine hang.
	defer cancel()

	result, err := sess.ProcessInput(ctx, "hi", nil)
	sess.Close()

	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(result, "PASS") {
		t.Errorf("superpowers session check failed: %s", result)
	}
}
