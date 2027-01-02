package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func assertDeferredStubDef(t *testing.T, td llm.ToolDefinition, wantDesc string) {
	t.Helper()
	if td.Description != wantDesc {
		t.Errorf("stub %q Description = %q, want %q", td.Name, td.Description, wantDesc)
	}
	if td.Strict == nil || *td.Strict {
		t.Errorf("stub %q Strict = %v, want pointer to false", td.Name, td.Strict)
	}
	if typ, _ := td.Parameters["type"].(string); typ != "object" {
		t.Errorf("stub %q parameters.type = %#v, want \"object\"", td.Name, td.Parameters["type"])
	}
	if ap, ok := td.Parameters["additionalProperties"].(bool); !ok || !ap {
		t.Errorf("stub %q parameters.additionalProperties = %#v, want true", td.Name, td.Parameters["additionalProperties"])
	}
	props, ok := td.Parameters["properties"].(map[string]any)
	if !ok || len(props) != 0 {
		t.Errorf("stub %q parameters.properties = %#v, want empty map (no intent)", td.Name, td.Parameters["properties"])
	}
	if req, hasReq := td.Parameters["required"]; hasReq && req != nil {
		t.Errorf("stub %q parameters.required = %#v, want absent", td.Name, req)
	}
}

// liveToolSchema is the shape a disclosed or searched tool schema is
// decoded into when a test inspects what the model received.
type liveToolSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

func assertPreloadedToolDef(t *testing.T, td llm.ToolDefinition) {
	t.Helper()
	if strings.TrimSpace(td.Description) == "" {
		t.Errorf("preloaded tool %q has empty Description", td.Name)
	}
	props, ok := td.Parameters["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		t.Errorf("preloaded tool %q has empty properties: %#v", td.Name, td.Parameters)
	}
}

func assertParamsRequireIntent(t *testing.T, label string, params map[string]any) {
	t.Helper()
	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatalf("%s: missing properties map: %#v", label, params)
	}
	if _, hasIntent := props["intent"]; !hasIntent {
		t.Fatalf("%s: properties missing intent: %#v", label, props)
	}
	switch req := params["required"].(type) {
	case []string:
		if !slices.Contains(req, "intent") {
			t.Fatalf("%s: required %v missing intent", label, req)
		}
	case []any:
		if !slices.ContainsFunc(req, func(v any) bool { s, ok := v.(string); return ok && s == "intent" }) {
			t.Fatalf("%s: required %v missing intent", label, req)
		}
	default:
		t.Fatalf("%s: missing required list containing intent: %#v", label, params["required"])
	}
}

func assertReactiveDisclosureRequiresIntent(t *testing.T, label, text, wantTool string) {
	t.Helper()
	const marker = "Deferred tool schemas (call these tools directly by name):\n"
	_, rest, ok := strings.Cut(text, marker)
	if !ok {
		t.Fatalf("%s: missing deferred schema disclosure header:\n%s", label, text)
	}
	jsonLine, _, _ := strings.Cut(rest, "</system-notification>")
	jsonLine = strings.TrimSpace(jsonLine)
	var items []struct {
		Name       string `json:"name"`
		Parameters struct {
			Required   []string       `json:"required"`
			Properties map[string]any `json:"properties"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal([]byte(jsonLine), &items); err != nil {
		t.Fatalf("%s: invalid reactive disclosure JSON (%v):\n%s", label, err, jsonLine)
	}
	for _, item := range items {
		if item.Name != wantTool {
			continue
		}
		if _, hasIntent := item.Parameters.Properties["intent"]; !hasIntent {
			t.Fatalf("%s: reactive schema for %q missing intent property: %#v", label, wantTool, item.Parameters.Properties)
		}
		if !slices.Contains(item.Parameters.Required, "intent") {
			t.Fatalf("%s: reactive schema for %q missing intent in required %v", label, wantTool, item.Parameters.Required)
		}
		return
	}
	t.Fatalf("%s: reactive disclosure did not contain %q:\n%s", label, wantTool, jsonLine)
}

// execToolRoundForTest executes one tool call and runs the post-tool-round
// disclosure seam that persistToolResults invokes after every tool batch.
func execToolRoundForTest(t *testing.T, s *Session, call llm.ToolCallData) tool.ExecResult {
	t.Helper()
	ctx := tripwireCtx(t)
	res := s.execTool(ctx, call, "")
	if err := s.maybeDiscloseGuidesForToolRound(ctx, []llm.ToolCallData{call}, []tool.ExecResult{res}); err != nil {
		t.Fatalf("maybeDiscloseGuidesForToolRound(%s): %v", call.Name, err)
	}
	return res
}

// recordDrainedSteering puts inspected daemon steering into model history so
// later automatic triggers see the definitions it delivered.
func recordDrainedSteering(t *testing.T, s *Session, msgs []steeringMessage) {
	t.Helper()
	for _, msg := range msgs {
		if got := s.consumeSteeringMessage(msg); got != steeringDelivered {
			t.Fatalf("consumeSteeringMessage = %v, want steeringDelivered", got)
		}
	}
}

func TestDeferredToolsTurn1ToolsAndPromptAvailability(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	var captured llm.Request
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		captured = req
		return agenttest.FinalResponse("ok")
	}))

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		TurnEndsProcess:  true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	wireNames := toolNameSetFromDefinitions(captured.Tools)
	if wireNames["call_tool"] || sess.reg.Get("call_tool") != nil {
		t.Fatalf("call_tool must not be registered or advertised: wire=%v", toolNamesFromDefinitions(captured.Tools))
	}
	byName := make(map[string]llm.ToolDefinition, len(captured.Tools))
	for _, td := range captured.Tools {
		byName[td.Name] = td
	}
	// Default preloaded tools include web_fetch, task_list, delegate, and tool_search upfront with full schemas (delegate_send is deferred until delegate runs).
	for _, preloaded := range []string{"communicate", "exec_command", "read_file", "apply_patch", "write_file", "grep_files", "find_files", "use_skill", "web_fetch", "tool_search", "delegate", "task_list"} {
		td, ok := byName[preloaded]
		if !ok {
			t.Errorf("Turn 1 req.Tools missing preloaded tool %q", preloaded)
			continue
		}
		assertPreloadedToolDef(t, td)
	}
	if sess.isDeferredTool("web_fetch") {
		t.Errorf("isDeferredTool(\"web_fetch\") = true, want false (preloaded upfront)")
	}
	if rt := sess.reg.Get("tool_search"); rt == nil || !rt.ReadOnly {
		t.Fatalf("tool_search must be registered as ReadOnly=true, got %+v", rt)
	}

	stubCount := 0
	for _, td := range captured.Tools {
		canonical := toolcatalog.CanonicalName(td.Name, sess.toolNameMap())
		if !sess.isDeferredTool(canonical) {
			continue
		}
		assertDeferredStubDef(t, td, "")
		stubCount++
	}
	if stubCount == 0 {
		t.Fatal("expected at least one deferred stub on Turn 1")
	}

	data, _ := sess.buildPromptData(sess.currentEnv())
	for _, deferred := range []string{"job_watch", "manage_worktree", "read_transcript", "compact_context", "model_list", "doctor_evener"} {
		if slices.Contains(data.UnavailableProfileToolNames, deferred) {
			t.Errorf("UnavailableProfileToolNames must not list deferred tool %q: %v", deferred, data.UnavailableProfileToolNames)
		}
		if !data.HasTool(deferred) {
			t.Errorf("promptData.HasTool(%q) = false for advertised deferred stub, want true", deferred)
		}
	}
	for _, preloaded := range []string{"web_fetch", "tool_search", "delegate", "task_list"} {
		if !data.HasTool(preloaded) {
			t.Errorf("promptData.HasTool(%q) = false, want true for preloaded tool", preloaded)
		}
	}
	if !slices.Contains(data.CallableToolNames, "job_watch") {
		t.Errorf("promptData.CallableToolNames missing deferred job_watch: %v", data.CallableToolNames)
	}
	for _, skillName := range []string{"running-jobs", "using-worktrees", "reading-transcripts"} {
		if !sess.skillAvailableToSession(skillName) {
			t.Errorf("skillAvailableToSession(%q) = false, want true while deferred tools are registered", skillName)
		}
	}
	// Turn-1 system prompt renders delegate guidance when delegate is preloaded without mentioning tool_search indirection.
	promptBody := basePromptInstructions(t, sess.cachedSystemPrompt)
	if strings.Contains(promptBody, "`tool_search`") {
		t.Errorf("Turn 1 prompt body must not tell the model to load preloaded delegate via tool_search:\n%s", promptBody)
	}
	if !data.CanDelegate || !strings.Contains(promptBody, "delegate") {
		t.Errorf("Turn 1 prompt missing delegation guidance (CanDelegate=%v):\n%s", data.CanDelegate, promptBody)
	}
	if !strings.Contains(sess.cachedSystemPrompt, "<available_agents>") || !strings.Contains(sess.cachedSystemPrompt, "</available_agents>") {
		t.Errorf("Turn 1 system prompt missing compact <available_agents> when delegate is registered")
	}
	// <available_agents> must not carry per-role tool lists (authoritative tool lists live in delegate's agent_type schema).
	if idx := strings.Index(sess.cachedSystemPrompt, "<available_agents>"); idx >= 0 {
		end := strings.Index(sess.cachedSystemPrompt[idx:], "</available_agents>")
		block := sess.cachedSystemPrompt[idx : idx+end]
		if strings.Contains(block, "Default tools:") {
			t.Errorf("<available_agents> must not carry per-role tool lists:\n%s", block)
		}
	}

	// Headless OpenAI session keeps 13 preloaded tools upfront (including web_fetch, task_list, delegate, tool_search) plus minimal stubs (including delegate_send).
	var headlessReq llm.Request
	hc := llm.NewClient()
	hc.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		headlessReq = req
		return agenttest.FinalResponse("ok")
	}))
	headless, err := NewSession(hc, withTestSessionNamer(hc, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		NonInteractive:   true,
		TurnEndsProcess:  true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession(headless): %v", err)
	}
	defer headless.Close()
	if _, err := headless.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
		t.Fatalf("headless ProcessInput: %v", err)
	}
	headlessWire := toolNameSetFromDefinitions(headlessReq.Tools)
	if headlessWire["call_tool"] {
		t.Fatalf("headless Turn 1 req.Tools unexpectedly includes call_tool")
	}
	headlessByName := make(map[string]llm.ToolDefinition, len(headlessReq.Tools))
	for _, td := range headlessReq.Tools {
		headlessByName[td.Name] = td
	}
	for _, preloaded := range []string{"communicate", "exec_command", "read_file", "apply_patch", "write_file", "grep_files", "find_files", "list_dir", "use_skill", "web_fetch", "tool_search", "delegate", "task_list"} {
		td, ok := headlessByName[preloaded]
		if !ok {
			t.Errorf("headless Turn 1 req.Tools missing preloaded tool %q", preloaded)
			continue
		}
		assertPreloadedToolDef(t, td)
	}
	headlessStubs := 0
	for _, td := range headlessReq.Tools {
		if headless.isDeferredTool(td.Name) {
			assertDeferredStubDef(t, td, "")
			headlessStubs++
		}
	}
	if got, want := len(headlessReq.Tools), 13+headlessStubs; got != want {
		t.Errorf("headless Turn 1 req.Tools count = %d (%v), want %d (13 preloaded + %d stubs)",
			got, toolNamesFromDefinitions(headlessReq.Tools), want, headlessStubs)
	}
	t.Logf("openai headless Turn 1: tools=%d (preloaded=13 stubs=%d) tools_B=%d sys_B=%d tot_B=%d names=%v",
		len(headlessReq.Tools), headlessStubs, llm.ToolsJSONBytes(headlessReq.Tools), len(headless.cachedSystemPrompt),
		llm.ToolsJSONBytes(headlessReq.Tools)+len(headless.cachedSystemPrompt), toolNamesFromDefinitions(headlessReq.Tools))

	// DeepSeek / openai-compatible headless Turn 1.
	var dsReq llm.Request
	dc := llm.NewClient()
	dc.Register(newFakeAdapter("deepseek", func(req llm.Request) llm.Response {
		dsReq = req
		return agenttest.FinalResponse("ok")
	}))
	dsSess, err := NewSession(dc, withTestSessionNamer(dc, newOpenAICompatProfile("deepseek", "deepseek-chat", 128000)), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		NonInteractive:   true,
		TurnEndsProcess:  true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession(deepseek headless): %v", err)
	}
	defer dsSess.Close()
	if _, err := dsSess.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
		t.Fatalf("deepseek headless ProcessInput: %v", err)
	}
	dsStubs := 0
	for _, td := range dsReq.Tools {
		if dsSess.isDeferredTool(td.Name) {
			dsStubs++
		}
	}
	if got, want := len(dsReq.Tools), 13+dsStubs; got != want {
		t.Errorf("deepseek headless Turn 1 req.Tools count = %d (%v), want %d (13 preloaded + %d stubs)",
			got, toolNamesFromDefinitions(dsReq.Tools), want, dsStubs)
	}
	t.Logf("deepseek headless Turn 1: tools=%d (preloaded=13 stubs=%d) tools_B=%d sys_B=%d tot_B=%d names=%v",
		len(dsReq.Tools), dsStubs, llm.ToolsJSONBytes(dsReq.Tools), len(dsSess.cachedSystemPrompt),
		llm.ToolsJSONBytes(dsReq.Tools)+len(dsSess.cachedSystemPrompt), toolNamesFromDefinitions(dsReq.Tools))

	// Anthropic headless Turn 1.
	var antReq llm.Request
	ac := llm.NewClient()
	ac.Register(newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		antReq = req
		return agenttest.FinalResponse("ok")
	}))
	antSess, err := NewSession(ac, withTestSessionNamer(ac, newAnthropicProfile("claude-sonnet-4-6")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		NonInteractive:   true,
		TurnEndsProcess:  true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession(anthropic headless): %v", err)
	}
	defer antSess.Close()
	if _, err := antSess.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
		t.Fatalf("anthropic headless ProcessInput: %v", err)
	}
	antStubs := 0
	for _, td := range antReq.Tools {
		if antSess.isDeferredTool(td.Name) {
			antStubs++
		}
	}
	if got, want := len(antReq.Tools), 13+antStubs; got != want {
		t.Errorf("anthropic headless Turn 1 req.Tools count = %d (%v), want %d (13 preloaded + %d stubs)",
			got, toolNamesFromDefinitions(antReq.Tools), want, antStubs)
	}
	t.Logf("anthropic headless Turn 1: tools=%d (preloaded=%d stubs=%d) tools_B=%d sys_B=%d tot_B=%d names=%v",
		len(antReq.Tools), len(antReq.Tools)-antStubs, antStubs, llm.ToolsJSONBytes(antReq.Tools), len(antSess.cachedSystemPrompt),
		llm.ToolsJSONBytes(antReq.Tools)+len(antSess.cachedSystemPrompt), toolNamesFromDefinitions(antReq.Tools))

	t.Run("exact_default_preloaded_and_deferred_builtin_split", func(t *testing.T) {
		t.Parallel()
		models := make([]registry.Model, modelavailability.DefaultInlineMaxCount)
		for i := range models {
			models[i].ID = fmt.Sprintf("model-%03d-%s", i, strings.Repeat("x", 12))
		}
		fullAdapter := &modelAvailabilityAdapter{models: models}
		fullAdapter.name = "openai"
		fc := llm.NewClient()
		fc.Register(fullAdapter)
		fullSess, err := NewSession(fc, withTestSessionNamer(fc, NewOpenAIProfile(models[0].ID)), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MemoryStateRoot:  t.TempDir(),
			MaxSubagentDepth: 2,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession(full capabilities): %v", err)
		}
		defer fullSess.Close()
		if _, err := fullSess.SetGoal(tripwireCtx(t), "verify default preload vs deferred split"); err != nil {
			t.Fatalf("SetGoal: %v", err)
		}
		fullSess.registerTool("custom_probe", "custom caller tool", map[string]any{
			"type":       "object",
			"properties": map[string]any{"arg": map[string]any{"type": "string"}},
		}, func(context.Context, any) (any, error) { return "ok", nil })
		fullSess.registerTool("plugin_demo_svc__echo", "plugin MCP tool", map[string]any{
			"type":       "object",
			"properties": map[string]any{"text": map[string]any{"type": "string"}},
		}, func(context.Context, any) (any, error) { return "ok", nil })

		var gotDeferred, gotPreloaded []string
		nameMap := fullSess.toolNameMap()
		for _, td := range fullSess.ToolDefinitions() {
			canonical := toolcatalog.CanonicalName(td.Name, nameMap)
			if fullSess.isDeferredTool(canonical) {
				assertDeferredStubDef(t, td, "")
				gotDeferred = append(gotDeferred, canonical)
			} else {
				assertPreloadedToolDef(t, td)
				gotPreloaded = append(gotPreloaded, canonical)
			}
		}
		slices.Sort(gotDeferred)
		slices.Sort(gotPreloaded)

		wantDeferred := []string{
			"compact_context",
			"delegate_send",
			"doctor_evener",
			"find_session_transcripts",
			"job_list",
			"job_status",
			"job_stop",
			"job_watch",
			"manage_worktree",
			"model_list",
			"notes_agent_set",
			"notes_read",
			"read_transcript",
		}
		if !slices.Equal(gotDeferred, wantDeferred) {
			t.Fatalf("default deferred tools (%d) = %v\nwant (%d) = %v", len(gotDeferred), gotDeferred, len(wantDeferred), wantDeferred)
		}
		wantPreloaded := []string{
			"apply_patch",
			"ask_user",
			"communicate",
			"custom_probe",
			"delegate",
			"glob",
			"grep",
			"list_dir",
			"memory_delete",
			"memory_edit",
			"memory_read",
			"memory_search",
			"memory_write",
			"plugin_demo_svc__echo",
			"read_file",
			"shell",
			"task_list",
			"tool_search",
			"update_goal",
			"urls_add",
			"urls_remove",
			"use_skill",
			"web_fetch",
			"write_file",
		}
		if !slices.Equal(gotPreloaded, wantPreloaded) {
			t.Fatalf("default preloaded tools (%d) = %v\nwant (%d) = %v", len(gotPreloaded), gotPreloaded, len(wantPreloaded), wantPreloaded)
		}
	})
}

func TestToolSearchSchemasStaticToolsAndOmission(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)

	// 1. Multi-round flow: tool_search loads exact schemas while req.Tools stays 100% static across turns.
	c := llm.NewClient()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "ts-1",
				Name:      "tool_search",
				Type:      "function",
				Arguments: json.RawMessage(`{"names":["job_watch","manage_worktree"],"intent":"Loading deferred tool schemas"}`),
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "mw-1",
				Name:      "manage_worktree",
				Type:      "function",
				Arguments: json.RawMessage(`{"operation":"list"}`),
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("ok")
		},
	)
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		NonInteractive:   true,
		TurnEndsProcess:  true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "inspect worktrees", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}
	if !reflect.DeepEqual(reqs[0].Tools, reqs[1].Tools) || !reflect.DeepEqual(reqs[1].Tools, reqs[2].Tools) {
		t.Fatalf("req.Tools mutated across tool_search turns (breaks KV cache prefix)")
	}
	// Verify tool_search returned valid JSON array of live {name, description, parameters} schemas.
	var tsOut string
	for _, msg := range reqs[1].Messages {
		if msg.Role != llm.RoleTool {
			continue
		}
		for _, part := range msg.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == "ts-1" {
				tsOut, _ = part.ToolResult.Content.(string)
			}
		}
	}
	var decoded []liveToolSchema
	if err := json.Unmarshal([]byte(tsOut), &decoded); err != nil {
		t.Fatalf("tool_search output not valid schema JSON (%v):\n%s", err, tsOut)
	}
	if len(decoded) != 2 || decoded[0].Name != "job_watch" || decoded[1].Name != "manage_worktree" {
		t.Fatalf("decoded schemas = %+v, want [job_watch, manage_worktree]", decoded)
	}
	for _, item := range decoded {
		if item.Description == "" || item.Parameters == nil || item.Parameters["properties"] == nil {
			t.Errorf("tool_search schema for %q incomplete: %+v", item.Name, item)
		}
		assertParamsRequireIntent(t, "tool_search "+item.Name, item.Parameters)
	}

	// 2. Query modes: keyword query, "all", omitted, already-preloaded, and unknown names.
	qRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
		ID:        "ts-query",
		Name:      "tool_search",
		Type:      "function",
		Arguments: json.RawMessage(`{"query":"worktree","intent":"Searching worktree tools"}`),
	}, "")
	if qRes.IsError {
		t.Fatalf("tool_search(query=worktree) failed: %s", qRes.Output)
	}
	var qSchemas []liveToolSchema
	if err := json.Unmarshal([]byte(qRes.Output), &qSchemas); err != nil || len(qSchemas) == 0 || qSchemas[0].Name != "manage_worktree" {
		t.Fatalf("tool_search(query=worktree) = %q (err=%v), want manage_worktree schema", qRes.Output, err)
	}

	for _, args := range []string{`{"intent":"Listing all deferred"}`, `{"query":"all","intent":"Listing all deferred"}`} {
		listRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
			ID:        "ts-all",
			Name:      "tool_search",
			Type:      "function",
			Arguments: json.RawMessage(args),
		}, "")
		if listRes.IsError {
			t.Fatalf("tool_search(%s) failed: %s", args, listRes.Output)
		}
		for _, want := range []string{"job_watch", "manage_worktree", "read_transcript", "model_list"} {
			if !strings.Contains(listRes.Output, want) {
				t.Errorf("tool_search(%s) missing %q:\n%s", args, want, listRes.Output)
			}
		}
		for _, upfront := range []string{"read_file", "web_fetch", "delegate", "task_list"} {
			if strings.Contains(listRes.Output, "- "+upfront+":") {
				t.Errorf("tool_search(%s) listed preloaded %q as deferred:\n%s", args, upfront, listRes.Output)
			}
		}
	}

	mlRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
		ID:        "ts-ml",
		Name:      "tool_search",
		Type:      "function",
		Arguments: json.RawMessage(`{"names":["model_list"],"intent":"Loading model_list schema"}`),
	}, "")
	if mlRes.IsError {
		t.Fatalf("tool_search(names=[model_list]) failed: %s", mlRes.Output)
	}
	var mlSchemas []liveToolSchema
	if err := json.Unmarshal([]byte(mlRes.Output), &mlSchemas); err != nil || len(mlSchemas) != 1 || mlSchemas[0].Name != "model_list" {
		t.Fatalf("tool_search(names=[model_list]) = %q (err=%v), want model_list schema", mlRes.Output, err)
	}
	assertParamsRequireIntent(t, "tool_search model_list", mlSchemas[0].Parameters)

	preloadedRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
		ID:        "ts-preloaded",
		Name:      "tool_search",
		Type:      "function",
		Arguments: json.RawMessage(`{"names":["read_file","web_fetch","delegate","task_list"],"intent":"Checking preloaded tools"}`),
	}, "")
	for _, upfront := range []string{"read_file", "web_fetch", "delegate", "task_list"} {
		if preloadedRes.IsError || !strings.Contains(preloadedRes.Output, upfront) {
			t.Fatalf("tool_search(names=[preloaded]) = isErr:%v out:%q, want non-error naming %s", preloadedRes.IsError, preloadedRes.Output, upfront)
		}
	}

	unkRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
		ID:        "ts-unk",
		Name:      "tool_search",
		Type:      "function",
		Arguments: json.RawMessage(`{"names":["no_such_tool"],"intent":"Testing unknown"}`),
	}, "")
	if !unkRes.IsError || !strings.Contains(unkRes.Output, "no_such_tool") {
		t.Fatalf("tool_search(names=[no_such_tool]) = isErr:%v out:%q, want error naming no_such_tool", unkRes.IsError, unkRes.Output)
	}

	// Hidden registry tools (OpenAI's suppressed edit_file when apply_patch is active,
	// and update_goal when no goal is configured) must be reported as unknown, never as
	// already loaded upfront in full.
	for _, hidden := range []string{"edit_file", "update_goal"} {
		hidRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
			ID:        "ts-hidden-" + hidden,
			Name:      "tool_search",
			Type:      "function",
			Arguments: json.RawMessage(fmt.Sprintf(`{"names":[%q],"intent":"Checking hidden tool"}`, hidden)),
		}, "")
		if !hidRes.IsError || !strings.Contains(hidRes.Output, hidden) {
			t.Fatalf("tool_search(names=[%s]) = isErr:%v out:%q, want unknown-tool error (not already loaded)", hidden, hidRes.IsError, hidRes.Output)
		}
	}
	apRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
		ID:        "ts-apply-patch",
		Name:      "tool_search",
		Type:      "function",
		Arguments: json.RawMessage(`{"names":["apply_patch"],"intent":"Checking active OpenAI editor"}`),
	}, "")
	if apRes.IsError || !strings.Contains(apRes.Output, "apply_patch") {
		t.Fatalf("tool_search(names=[apply_patch]) = isErr:%v out:%q, want already-loaded result", apRes.IsError, apRes.Output)
	}
	if _, err := sess.SetGoal(tripwireCtx(t), "verify update_goal visibility"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	ugRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
		ID:        "ts-update-goal-on",
		Name:      "tool_search",
		Type:      "function",
		Arguments: json.RawMessage(`{"names":["update_goal"],"intent":"Checking advertised update_goal"}`),
	}, "")
	if ugRes.IsError || !strings.Contains(ugRes.Output, "update_goal") {
		t.Fatalf("tool_search(names=[update_goal]) with goal = isErr:%v out:%q, want already-loaded result", ugRes.IsError, ugRes.Output)
	}
	if err := sess.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
	ugOffRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
		ID:        "ts-update-goal-off",
		Name:      "tool_search",
		Type:      "function",
		Arguments: json.RawMessage(`{"names":["update_goal"],"intent":"Checking cleared update_goal"}`),
	}, "")
	if !ugOffRes.IsError || !strings.Contains(ugOffRes.Output, "update_goal") {
		t.Fatalf("tool_search(names=[update_goal]) after ClearGoal = isErr:%v out:%q, want unknown-tool error", ugOffRes.IsError, ugOffRes.Output)
	}

	// 3. Session with ZERO deferred tools omits tool_search completely from registry, req.Tools, and prompt.
	noDefCfg := SessionConfig{
		StateDir:         t.TempDir(),
		DisableSubagents: true,
		NonInteractive:   true,
		TurnEndsProcess:  true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
	noDefCfg.spawn.allowedToolNames = []string{"read_file", "write_file", "communicate"}
	noDefCfg.spawn.deniedToolNames = []string{"read_transcript"}
	noDefClient := llm.NewClient()
	noDefClient.Register(&fakeAdapter{name: "openai"})
	noDefSess, err := NewSession(noDefClient, withTestSessionNamer(noDefClient, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), noDefCfg)
	if err != nil {
		t.Fatalf("NewSession(no deferred): %v", err)
	}
	defer noDefSess.Close()
	if noDefSess.reg.Get("tool_search") != nil {
		t.Fatalf("tool_search registered when session has zero deferred tools: %v", noDefSess.reg.Names())
	}
	if hasToolDef(noDefSess.ToolDefinitions(), "tool_search") {
		t.Fatalf("tool_search advertised when session has zero deferred tools: %v", toolNamesFromDefinitions(noDefSess.ToolDefinitions()))
	}
	if strings.Contains(noDefSess.cachedSystemPrompt, "tool_search") {
		t.Errorf("system prompt mentions unavailable tool_search:\n%s", noDefSess.cachedSystemPrompt)
	}
	if noDefData, _ := noDefSess.buildPromptData(noDefSess.currentEnv()); slices.Contains(noDefData.CallableToolNames, "job_watch") {
		t.Errorf("promptData.CallableToolNames contains unregistered job_watch: %v", noDefData.CallableToolNames)
	}
	noDefBody, _, _ := strings.Cut(basePromptInstructions(t, noDefSess.cachedSystemPrompt), "\nCurrent role/session:\n")
	if strings.Contains(noDefBody, "job_watch") {
		t.Errorf("operational prompt mentions unavailable job_watch:\n%s", noDefSess.cachedSystemPrompt)
	}

	// 4. When tool_search is explicitly denied, delegate definition and prompt never mention tool_search.
	deniedTSCfg := SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		NonInteractive:   true,
		TurnEndsProcess:  true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
	deniedTSCfg.spawn.deniedToolNames = []string{"tool_search"}
	deniedTSSess, err := NewSession(noDefClient, withTestSessionNamer(noDefClient, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), deniedTSCfg)
	if err != nil {
		t.Fatalf("NewSession(denied tool_search): %v", err)
	}
	defer deniedTSSess.Close()
	if deniedTSSess.reg.Get("tool_search") != nil || hasToolDef(deniedTSSess.ToolDefinitions(), "tool_search") {
		t.Fatal("denied tool_search must not be registered or advertised")
	}
	if strings.Contains(deniedTSSess.cachedSystemPrompt, "tool_search") {
		t.Errorf("prompt mentions denied tool_search:\n%s", deniedTSSess.cachedSystemPrompt)
	}
	for _, td := range deniedTSSess.ToolDefinitions() {
		if td.Name == "delegate" && strings.Contains(td.Description, "tool_search") {
			t.Errorf("delegate definition mentions denied tool_search: %q", td.Description)
		}
	}

	t.Run("result_tool_name_tool_search_takes_precedence", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		rc := llm.NewClient()
		rc.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "res-1",
				Name:      "tool_search",
				Type:      "function",
				Arguments: json.RawMessage(`{"content":"ok"}`),
			})
		}))
		cfg := SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 2,
			NonInteractive:   true,
			ResultToolName:   "tool_search",
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		}
		rsess, err := NewSession(rc, withTestSessionNamer(rc, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
		if err != nil {
			t.Fatalf("NewSession(ResultToolName=tool_search): %v", err)
		}
		checkFullSurface := func(label string, s *Session) {
			t.Helper()
			requireResultToolShape(t, s, "tool_search")
			if s.reg.Get("communicate") != nil {
				t.Fatalf("%s: canonical communicate remained registered", label)
			}
			if s.hasDeferredToolsLocked() {
				t.Fatalf("%s: expected zero deferred tools when result tool owns tool_search", label)
			}
			defs := s.ToolDefinitions()
			byName := make(map[string]llm.ToolDefinition, len(defs))
			for _, td := range defs {
				byName[td.Name] = td
			}
			rtDef, ok := byName["tool_search"]
			if !ok {
				t.Fatalf("%s: tool_search result tool missing from ToolDefinitions()", label)
			}
			props, _ := rtDef.Parameters["properties"].(map[string]any)
			if _, hasMsg := props["content"]; !hasMsg {
				t.Fatalf("%s: advertised tool_search lacks communicate message property: %v", label, props)
			}
			for _, name := range []string{"job_watch", "manage_worktree", "read_transcript", "model_list", "web_fetch"} {
				td, exists := byName[name]
				if !exists {
					t.Fatalf("%s: expected %q in ToolDefinitions()", label, name)
				}
				tdProps, _ := td.Parameters["properties"].(map[string]any)
				if td.Description == "" || len(tdProps) == 0 {
					t.Fatalf("%s: tool %q was deferred instead of full schema: %+v", label, name, td)
				}
			}
			grant := newSubagentToolGrant(&plugin.Agent{AllTools: true}, true, "", s.reg.RegisteredNames(), s.reg, s.resultToolName())
			ceiling := grant.ceiling(nil, nil)
			if !slices.Contains(ceiling, "tool_search") {
				t.Fatalf("%s: delegate ceiling dropped result alias tool_search: %v", label, ceiling)
			}
		}
		checkFullSurface("new", rsess)
		rsess.mu.Lock()
		rsess.rebuildToolDefsCache()
		rsess.mu.Unlock()
		checkFullSurface("rebuild", rsess)

		if _, err := rsess.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
			rsess.Close()
			t.Fatalf("ProcessInput: %v", err)
		}
		id := rsess.ID()
		rsess.Close()

		meta, err := schema.LoadSessionMeta(stateDir, id)
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		rc2 := llm.NewClient()
		rc2.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "res-2",
				Name:      "tool_search",
				Type:      "function",
				Arguments: json.RawMessage(`{"content":"restored-ok"}`),
			})
		}))
		restored, err := RestoreSessionFromMetaWithConfig(rc2, withTestSessionNamer(rc2, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig(ResultToolName=tool_search): %v", err)
		}
		defer restored.Close()
		checkFullSurface("restore", restored)
		if out, err := restored.ProcessInput(tripwireCtx(t), "resume", nil); err != nil || out != "restored-ok" {
			t.Fatalf("restored ProcessInput = (%q, %v), want (\"restored-ok\", nil)", out, err)
		}
	})

	t.Run("result_tool_name_model_list_not_deferred_while_ordinary_model_list_stays_deferred", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		outputSchema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"verdict": map[string]any{"type": "string"},
			},
			"required": []string{"verdict"},
		}
		var aliasReq llm.Request
		rc := llm.NewClient()
		rc.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
			aliasReq = req
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "res-ml-1",
				Name:      "model_list",
				Type:      "function",
				Arguments: json.RawMessage(`{"content":"alias-ok","output":{"verdict":"pass"}}`),
			})
		}))
		boundProfile, err := provider.WithCommunicateOutputSchema(withTestSessionNamer(rc, NewOpenAIProfile("gpt-5.2")), outputSchema)
		if err != nil {
			t.Fatalf("WithCommunicateOutputSchema: %v", err)
		}
		aliasSess, err := NewSession(rc, boundProfile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         stateDir,
			DisableSubagents: true,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			ResultToolName:   "model_list",
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession(ResultToolName=model_list): %v", err)
		}
		out, err := aliasSess.ProcessInput(tripwireCtx(t), "reply via alias", nil)
		if err != nil || out != "alias-ok" {
			aliasSess.Close()
			t.Fatalf("ProcessInput = (%q, %v), want (\"alias-ok\", nil)", out, err)
		}
		checkAliasRequest := func(label string, req llm.Request) {
			t.Helper()
			byName := make(map[string]llm.ToolDefinition, len(req.Tools))
			for _, td := range req.Tools {
				byName[td.Name] = td
			}
			td, ok := byName["model_list"]
			if !ok {
				t.Fatalf("%s: provider request missing model_list result tool", label)
			}
			assertPreloadedToolDef(t, td)
			props, _ := td.Parameters["properties"].(map[string]any)
			for _, want := range []string{"content", "next", "output"} {
				if _, present := props[want]; !present {
					t.Fatalf("%s: advertised model_list missing result property %q: %v", label, want, props)
				}
			}
			if _, hasIntent := props["intent"]; hasIntent {
				t.Fatalf("%s: advertised result alias model_list must omit intent: %v", label, props)
			}
			outProp, _ := props["output"].(map[string]any)
			outProps, _ := outProp["properties"].(map[string]any)
			if _, hasVerdict := outProps["verdict"]; !hasVerdict {
				t.Fatalf("%s: advertised model_list lost bound output schema: %#v", label, outProp)
			}
			if cc, ok := byName["compact_context"]; !ok {
				t.Fatalf("%s: expected compact_context stub alongside result alias", label)
			} else {
				assertDeferredStubDef(t, cc, "")
			}
		}
		checkAliasRequest("new", aliasReq)
		if aliasSess.isDeferredTool("model_list") {
			aliasSess.Close()
			t.Fatal("result-tool alias model_list must not be classified as deferred")
		}
		tsAll := aliasSess.execTool(tripwireCtx(t), llm.ToolCallData{
			ID:        "ts-ml-all",
			Name:      "tool_search",
			Type:      "function",
			Arguments: json.RawMessage(`{"query":"all","intent":"Checking deferred tools"}`),
		}, "")
		if tsAll.IsError || strings.Contains(tsAll.Output, "- model_list:") {
			aliasSess.Close()
			t.Fatalf("tool_search(all) must not list result alias model_list as deferred: isErr=%v out=%s", tsAll.IsError, tsAll.Output)
		}
		aliasSess.Close()

		// Ordinary model_list (non-Manager, delegation enabled, non-inline snapshot) remains eligible for deferral.
		models := make([]registry.Model, modelavailability.DefaultInlineMaxCount)
		for i := range models {
			models[i].ID = fmt.Sprintf("model-%03d-%s", i, strings.Repeat("x", 12))
		}
		var ordReq llm.Request
		ordAdapter := &modelAvailabilityAdapter{models: models}
		ordAdapter.name = "openai"
		ordAdapter.setSteps([]func(req llm.Request) llm.Response{
			func(req llm.Request) llm.Response {
				ordReq = req
				return agenttest.FinalResponse("ok")
			},
		})
		oc := llm.NewClient()
		oc.Register(ordAdapter)
		ordSess, err := NewSession(oc, withTestSessionNamer(oc, NewOpenAIProfile(models[0].ID)), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession(ordinary model_list): %v", err)
		}
		defer ordSess.Close()
		if ordSess.reg.Get("model_list") == nil {
			t.Fatal("fixture precondition: expected ordinary model_list to be registered")
		}
		if !ordSess.isDeferredTool("model_list") {
			t.Fatal("ordinary model_list must remain deferred in non-Manager sessions")
		}
		if _, err := ordSess.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
			t.Fatalf("ordinary ProcessInput: %v", err)
		}
		var ordML llm.ToolDefinition
		var foundML bool
		for _, td := range ordReq.Tools {
			if td.Name == "model_list" {
				ordML = td
				foundML = true
				break
			}
		}
		if !foundML {
			t.Fatal("ordinary provider request missing deferred model_list stub")
		}
		assertDeferredStubDef(t, ordML, "")
	})

	t.Run("output_limit_caps_whole_schemas_before_marking_disclosed", func(t *testing.T) {
		t.Parallel()
		const capChars = 4096
		bgArgs := idleShellJSON(`,"mode":"background"`)
		lc := llm.NewClient()
		la := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "ts-cap",
					Name:      "tool_search",
					Type:      "function",
					Arguments: json.RawMessage(`{"names":["job_watch","job_status","job_stop","job_list"],"intent":"Loading job control schemas"}`),
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "sh-bg",
					Name:      "shell",
					Type:      "function",
					Arguments: bgArgs,
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.FinalResponse("ok")
			},
		)
		lc.Register(la)
		lsess, err := NewSession(lc, withTestSessionNamer(lc, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:        t.TempDir(),
			NonInteractive:  true,
			TurnEndsProcess: true,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"tool_search": {MaxChars: capChars, Strategy: schema.TruncHeadTail},
			},
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession(capped tool_search): %v", err)
		}
		defer lsess.Close()

		if _, err := lsess.ProcessInput(tripwireCtx(t), "look up job tools then start background shell", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		lreqs := la.Requests()
		if len(lreqs) < 3 {
			t.Fatalf("requests = %d, want at least 3", len(lreqs))
		}
		tsOut := toolResultTextForCall(lreqs[1], "ts-cap")
		if utf8.RuneCountInString(tsOut) > capChars {
			t.Fatalf("tool_search output length = %d runes, exceeds cap %d", utf8.RuneCountInString(tsOut), capChars)
		}
		if tool.IsTruncatedOutput(tsOut) {
			t.Fatalf("tool_search output was sliced by registry truncation instead of returning whole schemas:\n%s", tsOut)
		}
		jsonLine, trailing, hasTrailing := strings.Cut(tsOut, "\n")
		var included []liveToolSchema
		if err := json.Unmarshal([]byte(jsonLine), &included); err != nil {
			t.Fatalf("tool_search returned invalid JSON line (%v):\n%s", err, tsOut)
		}
		if len(included) == 0 || len(included) == 4 {
			t.Fatalf("expected partial fit under %d-char cap, got %d of 4 schemas", capChars, len(included))
		}
		includedSet := make(map[string]bool, len(included))
		for _, item := range included {
			includedSet[item.Name] = true
		}
		var omitted []string
		for _, name := range []string{"job_watch", "job_status", "job_stop", "job_list"} {
			if !includedSet[name] {
				omitted = append(omitted, name)
			}
		}
		if !hasTrailing {
			t.Fatalf("expected trailing omitted-tool line for %v, got:\n%s", omitted, tsOut)
		}
		for _, name := range omitted {
			if !strings.Contains(trailing, name) {
				t.Fatalf("trailing line %q did not name omitted tool %q", trailing, name)
			}
		}
		// Omitted schemas must stay eligible for automatic reactive disclosure after the background shell.
		var reactiveText strings.Builder
		for _, msg := range lreqs[2].Messages[len(lreqs[1].Messages):] {
			reactiveText.WriteString(msg.Text())
			reactiveText.WriteByte('\n')
		}
		for _, name := range omitted {
			if !strings.Contains(reactiveText.String(), `"`+name+`"`) {
				t.Fatalf("omitted schema %q was not reactively disclosed after background shell:\n%s", name, reactiveText.String())
			}
		}
		for name := range includedSet {
			if strings.Contains(reactiveText.String(), `"`+name+`"`) {
				t.Fatalf("already-returned schema %q was duplicated in reactive disclosure:\n%s", name, reactiveText.String())
			}
		}

		// Follow-up smaller lookup for the omitted names returns them cleanly under the same cap.
		fc := llm.NewClient()
		fc.Register(&fakeAdapter{name: "openai"})
		fsess, err := NewSession(fc, withTestSessionNamer(fc, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:        t.TempDir(),
			NonInteractive:  true,
			TurnEndsProcess: true,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"tool_search": {MaxChars: capChars, Strategy: schema.TruncHeadTail},
			},
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession(follow-up): %v", err)
		}
		defer fsess.Close()
		followArgs, _ := json.Marshal(map[string]any{"names": omitted, "intent": "Follow-up lookup of omitted job tools"})
		followRes := fsess.execTool(tripwireCtx(t), llm.ToolCallData{
			ID: "ts-follow", Name: "tool_search", Type: "function", Arguments: followArgs,
		}, "")
		if followRes.IsError || followRes.Truncated || !strings.Contains(followRes.Output, `"`+omitted[0]+`"`) {
			t.Fatalf("follow-up tool_search(%v) = err:%v trunc:%v out:%q", omitted, followRes.IsError, followRes.Truncated, followRes.Output)
		}

		// Single-oversize cap: leaves tool undisclosed and does not slice JSON.
		tinyClient := llm.NewClient()
		tinyClient.Register(&fakeAdapter{name: "openai"})
		tinySess, err := NewSession(tinyClient, withTestSessionNamer(tinyClient, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:        t.TempDir(),
			NonInteractive:  true,
			TurnEndsProcess: true,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"tool_search": {MaxChars: 120, Strategy: schema.TruncHeadTail},
			},
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession(tiny tool_search): %v", err)
		}
		defer tinySess.Close()
		tinyRes := tinySess.execTool(tripwireCtx(t), llm.ToolCallData{
			ID:        "ts-tiny",
			Name:      "tool_search",
			Type:      "function",
			Arguments: json.RawMessage(`{"names":["job_watch"],"intent":"Testing single-oversize cap"}`),
		}, "")
		if tinyRes.Truncated || !strings.Contains(tinyRes.Output, "job_watch") {
			t.Fatalf("tiny cap result = truncated:%v out:%q, want non-truncated omitted message naming job_watch", tinyRes.Truncated, tinyRes.Output)
		}
		tinySess.mu.Lock()
		tinyKeys := tinySess.toolAdvert.SearchDisclosureKeys(tinyRes.Output, tinySess.toolNameMap())
		tinySess.mu.Unlock()
		if len(tinyKeys) != 0 {
			t.Fatalf("oversize single schema job_watch produced %d disclosure keys, want 0", len(tinyKeys))
		}
	})

	t.Run("max_lines_limit_preserves_schemas_and_accurate_disclosure", func(t *testing.T) {
		t.Parallel()
		// 1. RoboRev scenario: MaxLines=1 with one deferred + one preloaded name must
		// drop the ancillary 2nd line instead of letting the registry drop line 1.
		c1 := llm.NewClient()
		c1.Register(&fakeAdapter{name: "openai"})
		s1, err := NewSession(c1, withTestSessionNamer(c1, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:        t.TempDir(),
			NonInteractive:  true,
			TurnEndsProcess: true,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"tool_search": {MaxLines: 1},
			},
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession(MaxLines=1): %v", err)
		}
		defer s1.Close()
		res1 := s1.execTool(tripwireCtx(t), llm.ToolCallData{
			ID:        "ts-maxlines-1",
			Name:      "tool_search",
			Type:      "function",
			Arguments: json.RawMessage(`{"names":["job_watch","read_file"],"intent":"Checking MaxLines=1 schema preservation"}`),
		}, "")
		if res1.IsError || res1.Truncated || tool.IsTruncatedOutput(res1.Output) {
			t.Fatalf("MaxLines=1 tool_search unexpectedly truncated or errored: err=%v trunc=%v out=%q", res1.IsError, res1.Truncated, res1.Output)
		}
		if lines := strings.Count(res1.Output, "\n") + 1; lines != 1 {
			t.Fatalf("MaxLines=1 tool_search output lines = %d, want 1:\n%s", lines, res1.Output)
		}
		var got1 []liveToolSchema
		if err := json.Unmarshal([]byte(res1.Output), &got1); err != nil || len(got1) != 1 || got1[0].Name != "job_watch" {
			t.Fatalf("MaxLines=1 tool_search output = %q (err=%v), want complete [job_watch] JSON", res1.Output, err)
		}
		assertParamsRequireIntent(t, "MaxLines=1 job_watch", got1[0].Parameters)
		s1.mu.Lock()
		deliveredKeys := s1.toolAdvert.SearchDisclosureKeys(res1.Output, s1.toolNameMap())
		_, wantKey := s1.missingDeferredSchemaLocked("job_watch")
		s1.mu.Unlock()
		if wantKey == "" || len(deliveredKeys) != 1 || deliveredKeys[0] != wantKey {
			t.Fatalf("delivered job_watch schema under MaxLines=1 was not recorded: %v", deliveredKeys)
		}

		// 2. MaxLines=1 combined with partial MaxChars: keeps 1-line JSON of fitting
		// schemas and leaves omitted deferred schemas undisclosed for a later background shell.
		const capChars = 4096
		bgArgs := idleShellJSON(`,"mode":"background"`)
		c2 := llm.NewClient()
		a2 := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "ts-ml-cap",
					Name:      "tool_search",
					Type:      "function",
					Arguments: json.RawMessage(`{"names":["job_watch","job_status","job_stop","job_list","read_file"],"intent":"Loading job schemas under MaxLines=1 and MaxChars=4096"}`),
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "sh-bg-ml",
					Name:      "shell",
					Type:      "function",
					Arguments: bgArgs,
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.FinalResponse("ok")
			},
		)
		c2.Register(a2)
		s2, err := NewSession(c2, withTestSessionNamer(c2, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:        t.TempDir(),
			NonInteractive:  true,
			TurnEndsProcess: true,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"tool_search": {MaxChars: capChars, MaxLines: 1, Strategy: schema.TruncHeadTail},
			},
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession(MaxLines=1 + MaxChars=4096): %v", err)
		}
		defer s2.Close()
		if _, err := s2.ProcessInput(tripwireCtx(t), "look up job schemas under line and char limits then run background shell", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs2 := a2.Requests()
		if len(reqs2) < 3 {
			t.Fatalf("requests = %d, want at least 3", len(reqs2))
		}
		tsOut := toolResultTextForCall(reqs2[1], "ts-ml-cap")
		if tool.IsTruncatedOutput(tsOut) || utf8.RuneCountInString(tsOut) > capChars || strings.Count(tsOut, "\n")+1 != 1 {
			t.Fatalf("MaxLines=1 + MaxChars=%d output violated limits or truncated: runes=%d lines=%d out=%q", capChars, utf8.RuneCountInString(tsOut), strings.Count(tsOut, "\n")+1, tsOut)
		}
		var included []liveToolSchema
		if err := json.Unmarshal([]byte(tsOut), &included); err != nil {
			t.Fatalf("MaxLines=1 + MaxChars=%d output not valid single-line JSON (%v): %q", capChars, err, tsOut)
		}
		if len(included) == 0 || len(included) == 4 {
			t.Fatalf("expected partial fit under MaxChars=%d + MaxLines=1, got %d of 4 schemas", capChars, len(included))
		}
		includedSet := make(map[string]bool, len(included))
		for _, item := range included {
			includedSet[item.Name] = true
		}
		var omitted []string
		for _, name := range []string{"job_watch", "job_status", "job_stop", "job_list"} {
			if !includedSet[name] {
				omitted = append(omitted, name)
			}
		}
		var reactiveText strings.Builder
		for _, msg := range reqs2[2].Messages[len(reqs2[1].Messages):] {
			reactiveText.WriteString(msg.Text())
			reactiveText.WriteByte('\n')
		}
		for _, name := range omitted {
			if !strings.Contains(reactiveText.String(), `"`+name+`"`) {
				t.Fatalf("omitted schema %q was not reactively disclosed after background shell:\n%s", name, reactiveText.String())
			}
		}
		for name := range includedSet {
			if strings.Contains(reactiveText.String(), `"`+name+`"`) {
				t.Fatalf("already-delivered schema %q was duplicated in reactive disclosure:\n%s", name, reactiveText.String())
			}
		}
	})

	t.Run("tool_search_registered_once_from_final_definitions", func(t *testing.T) {
		t.Parallel()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})

		// Delegate-shaped ceiling omits tool_search while keeping a deferred tool:
		// discovery must be registered once in rebuildToolDefsCache with configured limits.
		var delegateRegCount int
		delCfg := SessionConfig{
			StateDir:        t.TempDir(),
			NonInteractive:  true,
			TurnEndsProcess: true,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"tool_search": {MaxChars: 4096, Strategy: schema.TruncHeadTail},
			},
		}
		delCfg.spawn.toolNameCeiling = []string{"read_file", "compact_context", "communicate"}
		delCfg.testOnly.registerTool = func(reg *tool.Registry, rt tool.RegisteredTool) error {
			if rt.Definition.Name == "tool_search" {
				delegateRegCount++
			}
			return reg.Register(rt)
		}
		delSess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), delCfg)
		if err != nil {
			t.Fatalf("NewSession(delegate ceiling): %v", err)
		}
		defer delSess.Close()
		if delegateRegCount != 1 {
			t.Fatalf("tool_search registration count for delegate with deferred tool = %d, want 1", delegateRegCount)
		}
		if rt := delSess.reg.Get("tool_search"); rt == nil || rt.Limit.MaxChars != 4096 {
			t.Fatalf("tool_search Limit.MaxChars = %+v, want 4096", rt)
		}
		var foundCore bool
		for _, ti := range delSess.DetailedStatus().Tools {
			if ti.Name == "tool_search" {
				foundCore = ti.Source == "core"
				if ti.Source != "core" {
					t.Fatalf("DetailedStatus tool_search source = %q, want core", ti.Source)
				}
			}
		}
		if !foundCore {
			t.Fatal("DetailedStatus missing core tool_search entry")
		}
		upfrontRes := delSess.execTool(tripwireCtx(t), llm.ToolCallData{
			ID:        "ts-upfront",
			Name:      "tool_search",
			Type:      "function",
			Arguments: json.RawMessage(`{"names":["read_file"],"intent":"Checking upfront tool lookup"}`),
		}, "")
		if upfrontRes.IsError || !strings.Contains(upfrontRes.Output, "read_file") {
			t.Fatalf("tool_search(names=[read_file]) = isErr:%v out:%q, want upfront result", upfrontRes.IsError, upfrontRes.Output)
		}

		// Zero deferred tools: tool_search must never be registered at all.
		var zeroRegCount int
		zeroCfg := SessionConfig{
			StateDir:         t.TempDir(),
			DisableSubagents: true,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		}
		zeroCfg.spawn.allowedToolNames = []string{"read_file", "communicate"}
		zeroCfg.spawn.deniedToolNames = []string{"read_transcript"}
		zeroCfg.testOnly.registerTool = func(reg *tool.Registry, rt tool.RegisteredTool) error {
			if rt.Definition.Name == "tool_search" {
				zeroRegCount++
			}
			return reg.Register(rt)
		}
		zeroSess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), zeroCfg)
		if err != nil {
			t.Fatalf("NewSession(zero deferred): %v", err)
		}
		defer zeroSess.Close()
		if zeroRegCount != 0 {
			t.Fatalf("tool_search registration count with zero deferred tools = %d, want 0", zeroRegCount)
		}

		// Explicitly denied tool_search: must never be registered.
		var deniedRegCount int
		denCfg := SessionConfig{
			StateDir:        t.TempDir(),
			NonInteractive:  true,
			TurnEndsProcess: true,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		}
		denCfg.spawn.deniedToolNames = []string{"tool_search"}
		denCfg.testOnly.registerTool = func(reg *tool.Registry, rt tool.RegisteredTool) error {
			if rt.Definition.Name == "tool_search" {
				deniedRegCount++
			}
			return reg.Register(rt)
		}
		denSess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), denCfg)
		if err != nil {
			t.Fatalf("NewSession(denied tool_search): %v", err)
		}
		defer denSess.Close()
		if deniedRegCount != 0 {
			t.Fatalf("tool_search registration count when denied = %d, want 0", deniedRegCount)
		}
	})
}

func TestDelegationCueAbsentWhenDelegateUnregistered(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	// DisableSubagents=true (allowance 0) removes delegate completely: no stub, no delegate cue, no <available_agents>.
	noDel, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		DisableSubagents: true,
		NonInteractive:   true,
		TurnEndsProcess:  true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession(DisableSubagents): %v", err)
	}
	defer noDel.Close()
	if noDel.reg.Get("delegate") != nil || hasToolDef(noDel.ToolDefinitions(), "delegate") {
		t.Fatal("delegate must not be registered or advertised when DisableSubagents=true")
	}
	noDelBody, _, _ := strings.Cut(basePromptInstructions(t, noDel.cachedSystemPrompt), "\nCurrent role/session:\n")
	if strings.Contains(noDelBody, "## Delegating") || strings.Contains(noDelBody, "`delegate`") {
		t.Errorf("prompt body named `delegate` when delegate is unregistered:\n%s", noDelBody)
	}
	if strings.Contains(noDel.cachedSystemPrompt, "<available_agents>") {
		t.Error("prompt rendered <available_agents> when delegate is unregistered")
	}

	// Leaf subagent (depth=1, allowance=0) also emits neither delegate cue nor <available_agents>.
	leafCfg := SessionConfig{
		StateDir:        t.TempDir(),
		NonInteractive:  true,
		TurnEndsProcess: true,
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
	leafCfg.spawn.depth = 1
	leafCfg.spawn.parentSessionID = "parent"
	leafCfg.spawn.delegationAllowance = 0
	leaf, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), leafCfg)
	if err != nil {
		t.Fatalf("NewSession(leaf): %v", err)
	}
	defer leaf.Close()
	if leaf.reg.Get("delegate") != nil || hasToolDef(leaf.ToolDefinitions(), "delegate") {
		t.Fatal("leaf subagent must not have delegate registered or advertised")
	}
	leafBody, _, _ := strings.Cut(basePromptInstructions(t, leaf.cachedSystemPrompt), "\nCurrent role/session:\n")
	if strings.Contains(leafBody, "## Delegating") || strings.Contains(leafBody, "`delegate`") {
		t.Errorf("leaf subagent prompt body named `delegate`:\n%s", leafBody)
	}
	if strings.Contains(leaf.cachedSystemPrompt, "<available_agents>") {
		t.Error("leaf subagent prompt rendered <available_agents>")
	}
}

func TestPreloadToolsConfigRespectsCeilings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	cfg := SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		NonInteractive:   true,
		TurnEndsProcess:  true,
		PreloadTools:     []string{"manage_worktree", "read_transcript", "compact_context", "notes_agent_set", "delegate"},
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
	cfg.spawn.deniedToolNames = []string{"delegate"}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	byName := make(map[string]llm.ToolDefinition)
	for _, td := range sess.ToolDefinitions() {
		byName[td.Name] = td
	}

	// Configured preloaded registered tools receive full schemas upfront.
	for _, preloaded := range []string{"manage_worktree", "read_transcript", "compact_context"} {
		td, ok := byName[preloaded]
		if !ok {
			t.Fatalf("preloaded tool %q missing from ToolDefinitions", preloaded)
		}
		assertPreloadedToolDef(t, td)
		if sess.isDeferredTool(preloaded) {
			t.Errorf("isDeferredTool(%q) = true, want false after PreloadTools configuration", preloaded)
		}
	}
	// Unconfigured deferred tools remain empty stubs.
	assertDeferredStubDef(t, byName["job_watch"], "")

	// Denied or one-shot-omitted tools MUST NEVER be revealed by PreloadTools!
	for _, forbidden := range []string{"delegate", "notes_agent_set"} {
		if _, ok := byName[forbidden]; ok {
			t.Errorf("PreloadTools revealed unavailable/denied tool %q", forbidden)
		}
		if sess.reg.Get(forbidden) != nil {
			t.Errorf("PreloadTools registered unavailable/denied tool %q", forbidden)
		}
	}

	// Preloading ALL registered deferred tools omits tool_search completely.
	allSecondaryBuiltins := []string{
		"delegate_send", "job_list", "job_status", "job_stop", "job_watch",
		"manage_worktree", "read_transcript", "find_session_transcripts",
		"doctor_evener", "compact_context", "model_list",
		"notes_agent_set", "notes_read", "urls_add", "urls_remove",
		"memory_read", "memory_write", "memory_edit", "memory_delete", "memory_search",
	}
	fullSess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		NonInteractive:   true,
		TurnEndsProcess:  true,
		PreloadTools:     allSecondaryBuiltins,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession(all preloaded): %v", err)
	}
	defer fullSess.Close()
	if fullSess.reg.Get("tool_search") != nil || hasToolDef(fullSess.ToolDefinitions(), "tool_search") {
		t.Fatal("tool_search must be omitted when PreloadTools preloads every registered deferred tool")
	}

	// Provider-visible alias lookup: passing a provider-visible name in PreloadTools resolves via ToolNameMap.
	if got := toolcatalog.CanonicalName("exec_command", NewOpenAIProfile("gpt-5.2").ToolNameMap()); got != "shell" {
		t.Fatalf("toolcatalog.CanonicalName(exec_command) = %q, want shell", got)
	}
	wired := toolcatalog.WireDeferredToolDef(llm.ToolDefinition{
		Name:        "shell",
		Description: "run shell",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
	}, NewOpenAIProfile("gpt-5.2").ToolNameMap())
	if wired.Name != "exec_command" {
		t.Fatalf("wireDeferredToolDef Name = %q, want exec_command", wired.Name)
	}
	assertParamsRequireIntent(t, "wireDeferredToolDef exec_command", wired.Parameters)

	t.Run("restore merges explicit PreloadTools with saved preloads and preserves saved when omitted", func(t *testing.T) {
		t.Parallel()
		rdir := t.TempDir()
		initGitRepo(t, rdir)
		stateDir := t.TempDir()
		noAgents := filepath.Join(t.TempDir(), "no-personal-AGENTS.md")

		c0 := llm.NewClient()
		c0.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
			return agenttest.FinalResponse("ok")
		}))
		orig, err := NewSession(c0, withTestSessionNamer(c0, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(rdir), SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 2,
			PreloadTools:     []string{"compact_context"},
			AgentsDocPath:    noAgents,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		sessionID := orig.ID()
		if _, err := orig.ProcessInput(tripwireCtx(t), "seed", nil); err != nil {
			orig.Close()
			t.Fatalf("seed ProcessInput: %v", err)
		}
		orig.Close()

		meta, err := schema.LoadSessionMeta(stateDir, sessionID)
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}

		// Omitting PreloadTools on restore preserves saved compact_context and keeps manage_worktree deferred.
		var reqOmitted llm.Request
		c1 := llm.NewClient()
		c1.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
			reqOmitted = req
			return agenttest.FinalResponse("ok")
		}))
		restoredOmitted, err := RestoreSessionFromMetaWithConfig(c1, withTestSessionNamer(c1, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(rdir), meta, RestoreSessionConfig{
			StateDir:      stateDir,
			AgentsDocPath: noAgents,
		})
		if err != nil {
			t.Fatalf("RestoreSession (omitted): %v", err)
		}
		if _, err := restoredOmitted.ProcessInput(tripwireCtx(t), "turn2", nil); err != nil {
			restoredOmitted.Close()
			t.Fatalf("restoredOmitted ProcessInput: %v", err)
		}
		restoredOmitted.Close()
		omittedByName := make(map[string]llm.ToolDefinition, len(reqOmitted.Tools))
		for _, td := range reqOmitted.Tools {
			omittedByName[td.Name] = td
		}
		assertPreloadedToolDef(t, omittedByName["compact_context"])
		assertDeferredStubDef(t, omittedByName["manage_worktree"], "")

		// Passing manage_worktree on restore preloads manage_worktree while preserving saved compact_context.
		var reqMerged llm.Request
		c2 := llm.NewClient()
		c2.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
			reqMerged = req
			return agenttest.FinalResponse("ok")
		}))
		restoredMerged, err := RestoreSessionFromMetaWithConfig(c2, withTestSessionNamer(c2, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(rdir), meta, RestoreSessionConfig{
			StateDir:      stateDir,
			AgentsDocPath: noAgents,
			PreloadTools:  []string{"manage_worktree"},
		})
		if err != nil {
			t.Fatalf("RestoreSession (merged): %v", err)
		}
		if _, err := restoredMerged.ProcessInput(tripwireCtx(t), "turn3", nil); err != nil {
			restoredMerged.Close()
			t.Fatalf("restoredMerged ProcessInput: %v", err)
		}
		restoredMerged.Close()
		mergedByName := make(map[string]llm.ToolDefinition, len(reqMerged.Tools))
		for _, td := range reqMerged.Tools {
			mergedByName[td.Name] = td
		}
		assertPreloadedToolDef(t, mergedByName["compact_context"])
		assertPreloadedToolDef(t, mergedByName["manage_worktree"])
	})
}

func TestDeferredStubDirectDispatchHooksAndSchemaDisclosure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	var hookMu sync.Mutex
	var hookEvents []string
	hookClient := llm.NewClient()
	hookStep := func(req llm.Request) llm.Response {
		hookMu.Lock()
		hookEvents = append(hookEvents, req.Messages[len(req.Messages)-1].Text())
		hookMu.Unlock()
		return agenttest.FinalResponse(`{"ok":true}`)
	}
	hookSteps := []func(req llm.Request) llm.Response{hookStep, hookStep}
	hookClient.Register(newFakeAdapter("openai", hookSteps...))
	runner := hooks.NewRunner(hookClient, "gpt-5.2")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "^job_list$",
		Type:    "prompt",
		Prompt:  "pre hook",
		Timeout: 5,
	})
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{
		Matcher: "^job_list$",
		Type:    "prompt",
		Prompt:  "post hook",
		Timeout: 5,
	})
	sess.hookRunner = runner

	runTool := func(call llm.ToolCallData) tool.ExecResult {
		t.Helper()
		sess.beginToolRound()
		results := []tool.ExecResult{sess.execTool(tripwireCtx(t), call, "")}
		if err := sess.persistToolResults(tripwireCtx(t), []llm.ToolCallData{call}, results); err != nil {
			t.Fatalf("persistToolResults(%s): %v", call.Name, err)
		}
		return results[0]
	}

	// Direct native invocation of a deferred stub dispatches through toolexec.PrepareToolCall + hooks + ExecutePreparedCall (no intent required at validation).
	okCall := llm.ToolCallData{
		ID:        "stub-1",
		Name:      "job_list",
		Type:      "function",
		Arguments: json.RawMessage(`{}`),
	}
	res := sess.execTool(tripwireCtx(t), okCall, "")
	if res.IsError {
		t.Fatalf("direct job_list({}) failed: %s", res.Output)
	}
	hookMu.Lock()
	gotHooks := len(hookEvents)
	hookMu.Unlock()
	if gotHooks != 2 {
		t.Fatalf("direct pre+post hook dispatches = %d, want 2 (%v)", gotHooks, hookEvents)
	}

	// Unknown parameter on a succeeded deferred JSON tool preserves valid JSON output
	// and discloses its schema once via steering.
	rtBad := runTool(llm.ToolCallData{
		ID:        "stub-rt-bad",
		Name:      "read_transcript",
		Type:      "function",
		Arguments: json.RawMessage(`{"bogus_param":true}`),
	})
	if rtBad.IsError || !json.Valid([]byte(rtBad.Output)) {
		t.Fatalf("succeeded read_transcript output must stay valid JSON, got isErr=%v out=%s", rtBad.IsError, rtBad.Output)
	}
	rtMsgs := sess.drainSteeringForCommunicate()
	if len(rtMsgs) != 1 || !strings.Contains(rtMsgs[0].Text, "<system-notification>") || !strings.Contains(rtMsgs[0].Text, `"name":"read_transcript"`) {
		t.Fatalf("succeeded read_transcript with unknown param should disclose schema via steering once, got: %+v", rtMsgs)
	}
	recordDrainedSteering(t, sess, rtMsgs)
	rtBad2 := runTool(llm.ToolCallData{
		ID:        "stub-rt-bad-2",
		Name:      "read_transcript",
		Type:      "function",
		Arguments: json.RawMessage(`{"bogus_param":true}`),
	})
	if rtMsgs2 := sess.drainSteeringForCommunicate(); len(rtMsgs2) != 0 || strings.Contains(rtBad2.Output, `"name":"read_transcript"`) {
		t.Fatalf("repeat read_transcript with unknown param re-disclosed schema: steer=%+v out=%s", rtMsgs2, rtBad2.Output)
	}

	// Invalid args on an undisclosed deferred tool disclose its compact schema once and succeed on retry.
	badRes := runTool(llm.ToolCallData{
		ID:        "stub-2",
		Name:      "manage_worktree",
		Type:      "function",
		Arguments: json.RawMessage(`{"operation":"bogus"}`),
	})
	if !badRes.IsError {
		t.Fatalf("invalid manage_worktree unexpectedly succeeded: %s", badRes.Output)
	}
	for _, want := range []string{"<system-notification>", `"name":"manage_worktree"`, "call these tools directly by name"} {
		if !strings.Contains(badRes.Output, want) {
			t.Fatalf("invalid manage_worktree Output missing %q, got: %s", want, badRes.Output)
		}
		if !strings.Contains(badRes.FullOutput, want) {
			t.Fatalf("invalid manage_worktree FullOutput missing %q, got: %s", want, badRes.FullOutput)
		}
	}
	assertReactiveDisclosureRequiresIntent(t, "invalid manage_worktree", badRes.Output, "manage_worktree")
	if strings.Contains(badRes.Output, "call_tool") {
		t.Fatalf("deferred schema disclosure must not mention call_tool: %s", badRes.Output)
	}
	retryRes := runTool(llm.ToolCallData{
		ID:        "stub-2-retry",
		Name:      "manage_worktree",
		Type:      "function",
		Arguments: json.RawMessage(`{"operation":"list"}`),
	})
	if retryRes.IsError {
		t.Fatalf("manage_worktree retry with valid args failed: %s", retryRes.Output)
	}

	// Calling deferred job_status with empty args fails validation and discloses its schema cleanly.
	inspectRes := runTool(llm.ToolCallData{
		ID:        "stub-inspect-jobstatus",
		Name:      "job_status",
		Type:      "function",
		Arguments: json.RawMessage(`{}`),
	})
	if !inspectRes.IsError {
		t.Fatalf("job_status({}) unexpectedly succeeded: %s", inspectRes.Output)
	}
	if !strings.Contains(inspectRes.Output, "<system-notification>") || !strings.Contains(inspectRes.Output, `"name":"job_status"`) || !strings.Contains(inspectRes.Output, `"job_id"`) {
		t.Fatalf("job_status({}) should disclose schema cleanly, got:\n%s", inspectRes.Output)
	}

	// call_tool is unregistered and fails as an unknown tool.
	unknownRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
		ID:        "stub-call-tool",
		Name:      "call_tool",
		Type:      "function",
		Arguments: json.RawMessage(`{"name":"job_list"}`),
	}, "")
	if !unknownRes.IsError {
		t.Fatalf("call_tool unexpectedly succeeded: %s", unknownRes.Output)
	}
}

func TestUseSkillDisclosesDeferredSchemasOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	for skillName, toolNames := range skillDeferredToolGroups {
		for _, name := range toolNames {
			if (toolcatalog.PreloadRules{CoreToolNames: map[string]bool{name: true}}).Preloads(name, nil) {
				t.Errorf("skillDeferredToolGroups[%q] includes default-preloaded tool %q", skillName, name)
			}
		}
	}

	// First use_skill("using-worktrees") returns clean skill content and steers manage_worktree schema once.
	res1 := execToolRoundForTest(t, sess, useSkillCall("s1", "using-worktrees"))
	if res1.IsError {
		t.Fatalf("use_skill(using-worktrees) failed: %s", res1.Output)
	}
	if strings.Contains(res1.Output, `"name":"manage_worktree"`) {
		t.Fatalf("first use_skill(using-worktrees) embedded schema into tool result: %s", res1.Output)
	}
	msgs1 := sess.drainSteeringForCommunicate()
	if len(msgs1) != 1 {
		t.Fatalf("steering messages after first use_skill(using-worktrees) = %d, want 1 (%+v)", len(msgs1), msgs1)
	}
	if !strings.Contains(msgs1[0].Text, "<system-notification>") || !strings.Contains(msgs1[0].Text, `"name":"manage_worktree"`) {
		t.Fatalf("first use_skill(using-worktrees) steering missing manage_worktree schema: %s", msgs1[0].Text)
	}
	assertReactiveDisclosureRequiresIntent(t, "use_skill using-worktrees", msgs1[0].Text, "manage_worktree")
	if strings.Contains(msgs1[0].Text, "call_tool") || !strings.Contains(msgs1[0].Text, "call these tools directly by name") {
		t.Fatalf("use_skill disclosure should direct native calls without call_tool: %s", msgs1[0].Text)
	}
	recordDrainedSteering(t, sess, msgs1)
	// Second invocation is idempotent: schema is not injected again.
	res2 := execToolRoundForTest(t, sess, useSkillCall("s2", "using-worktrees"))
	if res2.IsError {
		t.Fatalf("second use_skill(using-worktrees) failed: %s", res2.Output)
	}
	if strings.Contains(res2.Output, `"name":"manage_worktree"`) {
		t.Fatalf("second use_skill(using-worktrees) re-injected schema: %s", res2.Output)
	}
	if msgs2 := sess.drainSteeringForCommunicate(); len(msgs2) != 0 {
		t.Fatalf("second use_skill(using-worktrees) re-steered schema: %+v", msgs2)
	}

	// use_skill("running-jobs") discloses deferred job tools without re-disclosing preloaded delegate or <available_agents>.
	jobsRes := execToolRoundForTest(t, sess, useSkillCall("s3", "running-jobs"))
	if jobsRes.IsError {
		t.Fatalf("use_skill(running-jobs) failed: %s", jobsRes.Output)
	}
	if strings.Contains(jobsRes.Output, `"name":"job_watch"`) {
		t.Fatalf("use_skill(running-jobs) embedded schema into tool result: %s", jobsRes.Output)
	}
	jobMsgs := sess.drainSteeringForCommunicate()
	if len(jobMsgs) != 1 {
		t.Fatalf("steering messages after use_skill(running-jobs) = %d, want 1 (%+v)", len(jobMsgs), jobMsgs)
	}
	for _, want := range []string{`"name":"job_watch"`, `"name":"job_status"`, `"name":"job_stop"`, `"name":"job_list"`} {
		if !strings.Contains(jobMsgs[0].Text, want) {
			t.Errorf("use_skill(running-jobs) steering missing %q:\n%s", want, jobMsgs[0].Text)
		}
	}
	for _, alreadyUpfront := range []string{`"name":"delegate"`, `"name":"delegate_send"`, "<available_agents>"} {
		if strings.Contains(jobMsgs[0].Text, alreadyUpfront) {
			t.Errorf("use_skill(running-jobs) steering re-disclosed upfront %q:\n%s", alreadyUpfront, jobMsgs[0].Text)
		}
	}

	t.Run("4096_char_use_skill_limit_delivers_running_jobs_and_steers_schemas", func(t *testing.T) {
		t.Parallel()
		ldir := t.TempDir()
		initGitRepo(t, ldir)
		lc := llm.NewClient()
		f := newFakeAdapter("openai",
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(useSkillCall("u1", "running-jobs")) },
			func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
		)
		lc.Register(f)
		lsess, err := NewSession(lc, withTestSessionNamer(lc, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(ldir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"use_skill": {MaxChars: 4096, Strategy: schema.TruncHeadTail},
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer lsess.Close()
		if _, err := lsess.ProcessInput(tripwireCtx(t), "load running-jobs", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := f.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		var toolResult string
		var toolIsErr bool
		var steeringBuf strings.Builder
		for _, m := range reqs[1].Messages {
			if m.Role == llm.RoleTool {
				for _, p := range m.Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
						toolResult, _ = p.ToolResult.Content.(string)
						toolIsErr = p.ToolResult.IsError
					}
				}
			}
			if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") {
				steeringBuf.WriteString(m.Text())
				steeringBuf.WriteByte('\n')
			}
		}
		steeringText := steeringBuf.String()
		if toolIsErr {
			t.Fatalf("use_skill(running-jobs) under 4096-char limit failed: %s", toolResult)
		}
		if strings.Contains(toolResult, `"name":"job_watch"`) {
			t.Fatalf("use_skill(running-jobs) embedded deferred schema into tool result:\n%s", toolResult)
		}
		for _, want := range []string{`"name":"job_watch"`, `"name":"job_status"`, `"name":"job_stop"`, `"name":"job_list"`} {
			if !strings.Contains(steeringText, want) {
				t.Errorf("next request steering missing %q:\n%s", want, steeringText)
			}
		}
	})

	t.Run("rejected_use_skill_does_not_mark_schemas_disclosed", func(t *testing.T) {
		t.Parallel()
		ldir := t.TempDir()
		initGitRepo(t, ldir)
		lc := llm.NewClient()
		lc.Register(&fakeAdapter{name: "openai"})
		lsess, err := NewSession(lc, withTestSessionNamer(lc, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(ldir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"use_skill": {MaxChars: 64, Strategy: schema.TruncHeadTail},
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer lsess.Close()
		res := execToolRoundForTest(t, lsess, useSkillCall("u-fail", "running-jobs"))
		if !res.IsError || !errors.Is(res.Err, tool.ErrCompleteOutputExceedsLimit) {
			t.Fatalf("expected ErrCompleteOutputExceedsLimit, got IsError=%v Err=%v Output=%q", res.IsError, res.Err, res.Output)
		}
		if msgs := lsess.drainSteeringForCommunicate(); len(msgs) != 0 {
			t.Fatalf("rejected use_skill queued steering: %+v", msgs)
		}
		defs, _ := lsess.automaticDeferredSchemaDisclosures([]string{"job_watch"}, map[string]bool{})
		if len(defs) != 1 {
			t.Fatal("rejected use_skill suppressed job_watch disclosure")
		}
	})
}

func TestReactiveDisclosuresOnBackgroundShellTruncationAndCompactNudge(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:                t.TempDir(),
		DefaultCommandTimeoutMS: 200,
		AgentsDocPath:           filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Background shell command queues job_watch/job_status/job_stop/job_list via steering once without mutating tool_result.
	bg1 := execToolRoundForTest(t, sess, llm.ToolCallData{
		ID:        "sh-1",
		Name:      "shell",
		Type:      "function",
		Arguments: json.RawMessage(`{"command":"echo bg-job-one","mode":"background","intent":"Testing background shell disclosure"}`),
	})
	if bg1.IsError {
		t.Fatalf("background shell failed: %s", bg1.Output)
	}
	if strings.Contains(bg1.Output, `"name":"job_watch"`) {
		t.Fatalf("background shell mutated tool_result output with schema:\n%s", bg1.Output)
	}
	msgs := sess.drainSteeringForCommunicate()
	if len(msgs) != 1 {
		t.Fatalf("steering messages after first background shell = %d, want 1 (%+v)", len(msgs), msgs)
	}
	for _, want := range []string{"<system-notification>", "Manage or inspect jobs directly:", `"name":"job_watch"`, `"name":"job_status"`, `"name":"job_stop"`, `"name":"job_list"`} {
		if !strings.Contains(msgs[0].Text, want) {
			t.Errorf("first background shell steering missing %q:\n%s", want, msgs[0].Text)
		}
	}
	if strings.Contains(msgs[0].Text, "call_tool") {
		t.Errorf("background shell steering must not mention call_tool:\n%s", msgs[0].Text)
	}
	recordDrainedSteering(t, sess, msgs)

	bg2 := execToolRoundForTest(t, sess, llm.ToolCallData{
		ID:        "sh-2",
		Name:      "shell",
		Type:      "function",
		Arguments: json.RawMessage(`{"command":"echo bg-job-two","mode":"background","intent":"Testing second background shell"}`),
	})
	if bg2.IsError {
		t.Fatalf("second background shell failed: %s", bg2.Output)
	}
	if msgs := sess.drainSteeringForCommunicate(); len(msgs) != 0 {
		t.Errorf("second background shell should not queue repeat disclosure, got %+v", msgs)
	}

	// Windowed/truncated shell result queues read_transcript via steering once without expanding tool_result.
	big := execToolRoundForTest(t, sess, llm.ToolCallData{
		ID:        "sh-3",
		Name:      "shell",
		Type:      "function",
		Arguments: json.RawMessage(`{"command":"seq 1 3000","intent":"Testing job ref read_transcript disclosure"}`),
	})
	if strings.Contains(big.Output, `"name":"read_transcript"`) {
		t.Fatalf("windowed shell output mutated tool_result with schema:\n%s", big.Output)
	}
	msgs = sess.drainSteeringForCommunicate()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, `"name":"read_transcript"`) {
		t.Fatalf("windowed shell steering missing read_transcript schema: %+v", msgs)
	}

	// Artifact truncation on a fresh session queues read_transcript via steering once without mutating tool_result.
	sessArt, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession(artifact): %v", err)
	}
	defer sessArt.Close()
	sessArt.registerTool("huge_probe", "test-only huge output", map[string]any{"type": "object", "properties": map[string]any{}}, func(context.Context, any) (any, error) {
		return strings.Repeat("x", 25_000), nil
	})
	artRes := execToolRoundForTest(t, sessArt, llm.ToolCallData{ID: "art-1", Name: "huge_probe", Type: "function", Arguments: json.RawMessage(`{"intent":"Testing artifact disclosure"}`)})
	if !strings.Contains(artRes.Output, "artifact:") {
		t.Fatalf("truncated artifact result missing artifact ref:\n%s", artRes.Output)
	}
	if strings.Contains(artRes.Output, `"name":"read_transcript"`) {
		t.Fatalf("truncated artifact result mutated tool_result with schema:\n%s", artRes.Output)
	}
	artMsgs := sessArt.drainSteeringForCommunicate()
	if len(artMsgs) != 1 || !strings.Contains(artMsgs[0].Text, `"name":"read_transcript"`) {
		t.Fatalf("truncated artifact steering missing read_transcript schema: %+v", artMsgs)
	}

	// Low-context warning discloses compact_context inside the steering nudge.
	p := sess.currentProfile()
	win := p.ContextWindowSize()
	if win <= 0 {
		win = 128_000
	}
	sess.contextMgr.RecordInputTokens(int(float64(win)*0.85), len(sess.history), "")
	if !sess.maybeNudgeSelfCompact(len(sess.cachedSystemPrompt)) {
		t.Fatal("maybeNudgeSelfCompact returned false under high pressure")
	}
	msgs = sess.drainSteeringForCommunicate()
	if len(msgs) == 0 || !strings.Contains(msgs[len(msgs)-1].Text, `"name":"compact_context"`) {
		t.Fatalf("compact nudge missing compact_context schema: %+v", msgs)
	}
}

func TestReactiveDisclosureArrivesInNextRequestSteeringWhileToolResultStaysBounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	call := llm.ToolCallData{
		ID:        "sh-bound",
		Name:      "shell",
		Type:      "function",
		Arguments: json.RawMessage(`{"command":"printf 'l0\\nl1\\nl2\\nl3\\nl4\\nl5\\nl6\\nl7\\nl8\\nl9\\n'","intent":"Testing bounded shell result"}`),
	}
	f := newFakeAdapter("openai",
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(call) },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
	)
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"shell": {MaxChars: 100_000, MaxLines: 4, Strategy: schema.TruncHeadTail},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "run bounded shell", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	var toolResult string
	var steeringText string
	for _, m := range reqs[1].Messages {
		if m.Role == llm.RoleTool {
			for _, p := range m.Content {
				if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
					toolResult, _ = p.ToolResult.Content.(string)
				}
			}
		}
		if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") {
			steeringText = m.Text()
		}
	}
	if strings.Contains(toolResult, `"name":"read_transcript"`) || strings.Count(toolResult, "\n") > 8 {
		t.Fatalf("tool_result exceeded bounds or embedded schema:\n%s", toolResult)
	}
	if !strings.Contains(steeringText, `"name":"read_transcript"`) {
		t.Fatalf("next request missing read_transcript schema in steering turn; messages=%+v", reqs[1].Messages)
	}
}

func TestManagerAndWatchParentKeepJobsUpfront(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	mgr, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		Manager:       true,
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession(Manager): %v", err)
	}
	defer mgr.Close()
	mgrTools := toolNameSetFromDefinitions(mgr.ToolDefinitions())
	mgrByName := make(map[string]llm.ToolDefinition, len(mgr.ToolDefinitions()))
	for _, td := range mgr.ToolDefinitions() {
		mgrByName[td.Name] = td
	}
	for _, want := range []string{"job_list", "job_status", "job_watch", "job_stop", "delegate", "delegate_send", "task_list", "read_transcript", "model_list", "session_control"} {
		if !mgrTools[want] {
			t.Errorf("Manager session missing upfront tool %q", want)
			continue
		}
		assertPreloadedToolDef(t, mgrByName[want])
	}
	assertPreloadedToolDef(t, mgrByName["web_fetch"])
	assertDeferredStubDef(t, mgrByName["compact_context"], "")

	obsCfg := SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
	obsCfg.spawn.parentSessionID = "parent"
	obsCfg.spawn.depth = 1
	obsCfg.spawn.parentWatchGranted = true
	var obsFirstReq llm.Request
	obsClient := llm.NewClient()
	obsClient.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		obsFirstReq = req
		return agenttest.FinalResponse("ready")
	}))
	obs, err := NewSession(obsClient, withTestSessionNamer(obsClient, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), obsCfg)
	if err != nil {
		t.Fatalf("NewSession(observer): %v", err)
	}
	defer obs.Close()
	if _, err := obs.ProcessInput(tripwireCtx(t), "watch parent", nil); err != nil {
		t.Fatalf("observer ProcessInput: %v", err)
	}
	obsTools := toolNameSetFromDefinitions(obs.ToolDefinitions())
	obsByName := make(map[string]llm.ToolDefinition, len(obs.ToolDefinitions()))
	for _, td := range obs.ToolDefinitions() {
		obsByName[td.Name] = td
	}
	obsReqByName := make(map[string]llm.ToolDefinition, len(obsFirstReq.Tools))
	for _, td := range obsFirstReq.Tools {
		obsReqByName[td.Name] = td
	}
	for _, want := range []string{"job_list", "job_status", "job_watch", "job_stop", "task_list", "read_transcript"} {
		if !obsTools[want] {
			t.Errorf("watch_parent observer missing upfront tool %q", want)
			continue
		}
		assertPreloadedToolDef(t, obsByName[want])
		reqTD, ok := obsReqByName[want]
		if !ok {
			t.Errorf("watch_parent observer first request missing %q", want)
			continue
		}
		assertPreloadedToolDef(t, reqTD)
	}
	assertPreloadedToolDef(t, obsByName["web_fetch"])
	assertDeferredStubDef(t, obsByName["compact_context"], "")

	// When read_transcript is denied/unregistered, observer must not advertise it.
	deniedObsCfg := SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
	deniedObsCfg.spawn.parentSessionID = "parent"
	deniedObsCfg.spawn.depth = 1
	deniedObsCfg.spawn.parentWatchGranted = true
	deniedObsCfg.spawn.deniedToolNames = []string{"read_transcript"}
	deniedObs, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), deniedObsCfg)
	if err != nil {
		t.Fatalf("NewSession(denied observer): %v", err)
	}
	defer deniedObs.Close()
	if hasToolDef(deniedObs.ToolDefinitions(), "read_transcript") {
		t.Fatal("observer with denied read_transcript must not advertise it")
	}
}

func TestReactiveDisclosuresOnDelegateAndTimedOutShell(t *testing.T) {
	t.Parallel()
	wantJobAndTranscript := []string{
		"<system-notification>",
		`"name":"job_watch"`,
		`"name":"job_status"`,
		`"name":"job_stop"`,
		`"name":"job_list"`,
		`"name":"read_transcript"`,
	}

	t.Run("successful_delegate_discloses_once_in_steering", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		childClient := llm.NewClient()
		childClient.Register(newFakeAdapter("openai", repeatFinalResponse(8, "child done")...))
		registerTestSessionNamer(childClient)

		delArgs := json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`)
		c := llm.NewClient()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d1", Name: "delegate", Arguments: delArgs, Type: "function"})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d2", Name: "delegate", Arguments: delArgs, Type: "function"})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c1", "done"))
			},
		)
		c.Register(adapter)

		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{childClientFactory: func() *llm.Client { return childClient }},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()

		if _, err := sess.ProcessInput(tripwireCtx(t), "run two delegates", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := adapter.Requests()
		if len(reqs) < 3 {
			t.Fatalf("requests = %d, want at least 3", len(reqs))
		}
		if !reflect.DeepEqual(reqs[0].Tools, reqs[1].Tools) || !reflect.DeepEqual(reqs[1].Tools, reqs[2].Tools) {
			t.Fatal("req.Tools mutated across delegate rounds")
		}
		for roundIdx, req := range reqs[:3] {
			var foundDS *llm.ToolDefinition
			for i := range req.Tools {
				if req.Tools[i].Name == "delegate_send" {
					foundDS = &req.Tools[i]
					break
				}
			}
			if foundDS == nil {
				t.Fatalf("req[%d].Tools missing delegate_send stub", roundIdx)
			}
			assertDeferredStubDef(t, *foundDS, "")
		}
		d1Out := toolResultTextForCall(reqs[1], "d1")
		if !json.Valid([]byte(d1Out)) || strings.Contains(d1Out, `"name":"job_status"`) || strings.Contains(d1Out, `"name":"delegate_send"`) {
			t.Fatalf("delegate tool_result must remain clean JSON without embedded schema: %s", d1Out)
		}

		countMatches := func(msgs []llm.Message, needle string) int {
			n := 0
			for _, m := range msgs {
				if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") && strings.Contains(m.Text(), needle) {
					n++
				}
			}
			return n
		}
		wantDelegateDisclosed := append(slices.Clone(wantJobAndTranscript), `"name":"delegate_send"`, `"max_wait_ms"`)
		for _, want := range wantDelegateDisclosed {
			if got := countMatches(reqs[1].Messages, want); got != 1 {
				t.Errorf("after first delegate: steering messages matching %q = %d, want 1", want, got)
			}
			if got := countMatches(reqs[2].Messages, want); got != 1 {
				t.Errorf("after second delegate: steering messages matching %q = %d, want 1 (must not re-emit)", want, got)
			}
		}
	})

	t.Run("failed_delegate_does_not_disclose", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		childClient := llm.NewClient()
		childClient.Register(newFakeAdapter("openai", repeatFinalResponse(4, "child done")...))
		registerTestSessionNamer(childClient)

		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{childClientFactory: func() *llm.Client { return childClient }},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()

		badRes := execToolRoundForTest(t, sess, llm.ToolCallData{
			ID:        "d-bad",
			Name:      "delegate",
			Type:      "function",
			Arguments: json.RawMessage(`{"prompt":""}`),
		})
		if !badRes.IsError {
			t.Fatalf("invalid delegate unexpectedly succeeded: %s", badRes.Output)
		}
		if msgs := sess.drainSteeringForCommunicate(); len(msgs) != 0 {
			t.Fatalf("failed delegate queued unexpected steering disclosure: %+v", msgs)
		}

		okRes := execToolRoundForTest(t, sess, llm.ToolCallData{
			ID:        "d-ok",
			Name:      "delegate",
			Type:      "function",
			Arguments: json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`),
		})
		if okRes.IsError {
			t.Fatalf("valid delegate failed: %s", okRes.Output)
		}
		msgs := sess.drainSteeringForCommunicate()
		if len(msgs) != 1 {
			t.Fatalf("steering messages after valid delegate = %d, want 1 (%+v)", len(msgs), msgs)
		}
		for _, want := range append(slices.Clone(wantJobAndTranscript), `"name":"delegate_send"`, `"max_wait_ms"`) {
			if !strings.Contains(msgs[0].Text, want) {
				t.Errorf("valid delegate steering missing %q:\n%s", want, msgs[0].Text)
			}
		}
	})

	t.Run("auto_backgrounded_and_timed_out_shell_discloses_job_controls", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:                t.TempDir(),
			DefaultCommandTimeoutMS: 100,
			MaxCommandTimeoutMS:     100,
			AgentsDocPath:           filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		clk := agenttest.NewFakeClock()
		sess.jobManager.clock = clk

		ctx := tripwireCtx(t)
		autoBGCall := llm.ToolCallData{
			ID:        "sh-auto-bg",
			Name:      "shell",
			Type:      "function",
			Arguments: idleShellJSON(`,"intent":"Testing auto-backgrounded shell disclosure"`),
		}
		resCh := make(chan tool.ExecResult, 1)
		go func() {
			resCh <- sess.execTool(ctx, autoBGCall, "")
		}()
		timerReady := make(chan struct{})
		go func() {
			clk.BlockUntil(1)
			close(timerReady)
		}()
		var res tool.ExecResult
		var gotEarly bool
		select {
		case <-timerReady:
			clk.Advance(time.Second)
		case res = <-resCh:
			gotEarly = true
		case <-ctx.Done():
			t.Fatal("shell tool neither armed block timer nor returned")
		}
		if !gotEarly {
			select {
			case res = <-resCh:
			case <-ctx.Done():
				t.Fatal("shell tool did not return after foreground timeout")
			}
		}
		if res.IsError {
			t.Fatalf("auto-backgrounded shell failed: %s", res.Output)
		}
		var st struct {
			JobID    string `json:"job_id"`
			TimedOut bool   `json:"timed_out"`
		}
		if err := json.Unmarshal(res.ToolState, &st); err != nil || st.JobID == "" || !st.TimedOut {
			t.Fatalf("auto-backgrounded ToolState = %s (err=%v), want job_id and timed_out=true", string(res.ToolState), err)
		}
		defer func() {
			_, _ = sess.jobManager.stop(st.JobID)
			waitForShellDone(t, sess.jobManager, st.JobID)
		}()
		if err := sess.maybeDiscloseGuidesForToolRound(ctx, []llm.ToolCallData{autoBGCall}, []tool.ExecResult{res}); err != nil {
			t.Fatalf("maybeDiscloseGuidesForToolRound(auto-bg): %v", err)
		}

		msgs := sess.drainSteeringForCommunicate()
		if len(msgs) != 1 {
			t.Fatalf("steering messages after auto-backgrounded shell = %d, want 1 (%+v)", len(msgs), msgs)
		}
		for _, want := range wantJobAndTranscript {
			if !strings.Contains(msgs[0].Text, want) {
				t.Errorf("auto-backgrounded shell steering missing %q:\n%s", want, msgs[0].Text)
			}
		}

		// TimedOut=true with JobID!="" must also disclose job control schemas even when mode is foreground.
		sessFG, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:      t.TempDir(),
			AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		})
		if err != nil {
			t.Fatalf("NewSession(timed out fg): %v", err)
		}
		defer sessFG.Close()
		fgCall := llm.ToolCallData{ID: "sh-fg-to", Name: "shell", Type: "function"}
		fgRes := tool.ExecResult{
			CallID:    "sh-fg-to",
			ToolName:  "shell",
			ToolState: json.RawMessage(`{"job_id":"job_timedout_fg","mode":"foreground","timed_out":true}`),
		}
		if err := sessFG.maybeDiscloseGuidesForToolRound(ctx, []llm.ToolCallData{fgCall}, []tool.ExecResult{fgRes}); err != nil {
			t.Fatalf("maybeDiscloseGuidesForToolRound(fg timeout): %v", err)
		}
		fgMsgs := sessFG.drainSteeringForCommunicate()
		if len(fgMsgs) != 1 {
			t.Fatalf("steering messages after timed-out foreground shell = %d, want 1 (%+v)", len(fgMsgs), fgMsgs)
		}
		for _, want := range wantJobAndTranscript {
			if !strings.Contains(fgMsgs[0].Text, want) {
				t.Errorf("timed-out foreground shell steering missing %q:\n%s", want, fgMsgs[0].Text)
			}
		}
	})
}

func TestDeferredToolSchemasRediscloseAfterCompaction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("summary of earlier turns")
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	))

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	seedNumberedSessionHistory(t, sess, 12)

	// Drive each call through result assembly so complete schema items are
	// recorded on their tool-result turns exactly as in a live round: the
	// assistant's call turn is recorded before dispatch, the way the lifecycle
	// emits it, so the history a fold sees is shaped like production's.
	runTool := func(call llm.ToolCallData) tool.ExecResult {
		t.Helper()
		assistant := schema.NewTurn(schema.TurnAssistant, agenttest.ToolCallResponse(call).Message)
		sess.recordTurn(assistant, assistant)
		sess.beginToolRound()
		results := []tool.ExecResult{sess.execTool(ctx, call, "")}
		if err := sess.persistToolResults(ctx, []llm.ToolCallData{call}, results); err != nil {
			t.Fatalf("persistToolResults(%s): %v", call.Name, err)
		}
		return results[0]
	}
	recordSteering := func() []steeringMessage {
		t.Helper()
		msgs := sess.drainSteeringForCommunicate()
		for _, msg := range msgs {
			if got := sess.consumeSteeringMessage(msg); got != steeringDelivered {
				t.Fatalf("consumeSteeringMessage = %v, want steeringDelivered", got)
			}
		}
		return msgs
	}

	badWorktree := llm.ToolCallData{ID: "mw-bad-1", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	firstBad := runTool(badWorktree)
	if !firstBad.IsError || !strings.Contains(firstBad.Output, `"name":"manage_worktree"`) {
		t.Fatalf("first invalid manage_worktree missing schema disclosure: isErr=%v out=%q", firstBad.IsError, firstBad.Output)
	}
	secondBad := runTool(badWorktree)
	if strings.Contains(secondBad.Output, `"name":"manage_worktree"`) {
		t.Fatalf("pre-compaction repeat invalid manage_worktree unexpectedly re-disclosed schema: %q", secondBad.Output)
	}

	startBG := func(id string) {
		t.Helper()
		res := runTool(llm.ToolCallData{
			ID:        id,
			Name:      "shell",
			Type:      "function",
			Arguments: idleShellJSON(`,"mode":"background"`),
		})
		if res.IsError {
			t.Fatalf("background shell %s failed: %s", id, res.Output)
		}
		var st struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(res.ToolState, &st); err != nil || st.JobID == "" {
			t.Fatalf("background shell %s ToolState = %s (err=%v)", id, string(res.ToolState), err)
		}
		_, _ = sess.jobManager.stop(st.JobID)
		waitForShellDone(t, sess.jobManager, st.JobID)
	}

	startBG("sh-pre-1")
	if msgs := recordSteering(); len(msgs) != 1 || !strings.Contains(msgs[0].Text, `"name":"job_watch"`) {
		t.Fatalf("first background shell steering = %+v, want job_watch disclosure", msgs)
	}
	startBG("sh-pre-2")
	if msgs := recordSteering(); len(msgs) != 0 {
		t.Fatalf("pre-compaction repeat background shell emitted steering = %+v, want none", msgs)
	}

	// Push the disclosure turns out of the retained tail so the fold drops
	// them. The fold supplies both the called manage_worktree schema and the
	// keyed job_watch disclosure proactively.
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(ctx); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	// Drain compaction's own steering reminders before measuring post-compaction
	// disclosures.
	_ = sess.drainSteeringForCommunicate()

	// The fold proactively appends the called deferred tool's schema to
	// resident history, so the model's next call is saved before it fails.
	if notices := redisclosureTurns(sess, "manage_worktree"); len(notices) != 1 {
		t.Fatalf("post-compaction history carries %d manage_worktree redisclosure turns, want 1", len(notices))
	}
	if notices := redisclosureTurns(sess, "job_watch"); len(notices) != 1 {
		t.Fatalf("post-compaction history carries %d job_watch redisclosure turns, want 1", len(notices))
	}
	// The proactive turn already carries the schema, so the reactive refusal
	// must not attach it again.
	postBad := runTool(badWorktree)
	if !postBad.IsError {
		t.Fatalf("post-compaction invalid manage_worktree did not fail: %q", postBad.Output)
	}
	if strings.Contains(postBad.Output, `"name":"manage_worktree"`) {
		t.Fatalf("post-compaction invalid manage_worktree re-attached the schema the proactive turn already carries: %q", postBad.Output)
	}
	if repeat := runTool(badWorktree); strings.Contains(repeat.Output, `"name":"manage_worktree"`) {
		t.Fatalf("post-compaction repeat invalid manage_worktree unexpectedly re-disclosed schema: %q", repeat.Output)
	}
	startBG("sh-post-1")
	if msgs := recordSteering(); len(msgs) != 0 {
		t.Fatalf("post-compaction background shell steering = %+v, want none because job_watch schema is already visible", msgs)
	}
	startBG("sh-post-2")
	if msgs := recordSteering(); len(msgs) != 0 {
		t.Fatalf("post-compaction repeat background shell emitted steering = %+v, want none", msgs)
	}

	// An ordinary non-compacting ProcessInput turn runs request-time ManageContext
	// with actualCompaction=false and must preserve the recorded keys.
	if _, err := sess.ProcessInput(ctx, "quick follow-up", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	repeatPostBad := runTool(badWorktree)
	if strings.Contains(repeatPostBad.Output, `"name":"manage_worktree"`) {
		t.Fatalf("non-compacting turn unexpectedly cleared recorded schema keys: %q", repeatPostBad.Output)
	}
}

func TestToolRoundDisclosuresShareClassificationAcrossGuidesAndSchemas(t *testing.T) {
	t.Parallel()
	wantJobAndTranscript := []string{
		`"name":"job_watch"`,
		`"name":"job_status"`,
		`"name":"job_stop"`,
		`"name":"job_list"`,
		`"name":"read_transcript"`,
	}

	t.Run("foreground_timeout_triggers_both_guide_and_schemas_at_tool_round_seam", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:      t.TempDir(),
			AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()

		call := llm.ToolCallData{ID: "sh-to", Name: "shell", Type: "function", Arguments: json.RawMessage(`{"command":"sleep 10"}`)}
		res := tool.ExecResult{
			CallID:    "sh-to",
			ToolName:  "shell",
			ToolState: json.RawMessage(`{"job_id":"job_timedout_fg","mode":"foreground","timed_out":true}`),
		}
		if err := sess.maybeDiscloseGuidesForToolRound(tripwireCtx(t), []llm.ToolCallData{call}, []tool.ExecResult{res}); err != nil {
			t.Fatalf("maybeDiscloseGuidesForToolRound: %v", err)
		}
		// Guide activation and deferred schema disclosure must both fire from the same round classification.
		sess.mu.Lock()
		hasRunningJobsGuide := slices.ContainsFunc(sess.skills.Lifecycle().Obligations, func(o schema.SkillDeliveryObligation) bool {
			return o.Identity.Name == "running-jobs"
		})
		sess.mu.Unlock()
		if !hasRunningJobsGuide {
			t.Fatal("foreground timeout did not activate running-jobs guide at post-tool-round seam")
		}
		msgs := sess.drainSteeringForCommunicate()
		if len(msgs) != 1 {
			t.Fatalf("steering messages after foreground timeout = %d, want 1 (%+v)", len(msgs), msgs)
		}
		for _, want := range wantJobAndTranscript {
			if !strings.Contains(msgs[0].Text, want) {
				t.Errorf("foreground timeout steering missing %q:\n%s", want, msgs[0].Text)
			}
		}
	})

	t.Run("failed_shell_and_non_creating_delegate_trigger_neither_guide_nor_schemas", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()

		calls := []llm.ToolCallData{
			{ID: "sh-err", Name: "shell", Type: "function", Arguments: json.RawMessage(`{"command":"bad","mode":"background"}`)},
			{ID: "d-empty", Name: "delegate", Type: "function", Arguments: json.RawMessage(`{"prompt":"x"}`)},
		}
		results := []tool.ExecResult{
			{CallID: "sh-err", ToolName: "shell", IsError: true, ToolState: json.RawMessage(`{"job_id":"job_err","mode":"background"}`)},
			{CallID: "d-empty", ToolName: "delegate", Output: `{"status":"noop"}`, FullOutput: `{"status":"noop"}`},
		}
		if err := sess.maybeDiscloseGuidesForToolRound(tripwireCtx(t), calls, results); err != nil {
			t.Fatalf("maybeDiscloseGuidesForToolRound: %v", err)
		}
		sess.mu.Lock()
		obligations := len(sess.skills.Lifecycle().Obligations)
		sess.mu.Unlock()
		defs, _ := sess.automaticDeferredSchemaDisclosures([]string{"job_watch"}, map[string]bool{})
		if obligations != 0 || len(defs) != 1 {
			t.Fatalf("failed shell / non-creating delegate triggered obligations=%d job_watch disclosures=%d, want 0/1", obligations, len(defs))
		}
		if msgs := sess.drainSteeringForCommunicate(); len(msgs) != 0 {
			t.Fatalf("failed shell / non-creating delegate queued steering: %+v", msgs)
		}
	})

	t.Run("disabled_guides_still_deliver_deferred_schemas_for_delegate_and_truncated_output", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		childClient := llm.NewClient()
		childClient.Register(newFakeAdapter("openai", repeatFinalResponse(4, "child done")...))
		registerTestSessionNamer(childClient)

		delArgs := json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`)
		c := llm.NewClient()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{ID: "d1", Name: "delegate", Type: "function", Arguments: delArgs},
					llm.ToolCallData{ID: "art1", Name: "huge_probe", Type: "function", Arguments: json.RawMessage(`{"intent":"Trigger artifact retention"}`)},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{ID: "d2", Name: "delegate", Type: "function", Arguments: delArgs},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c1", "done"))
			},
		)
		c.Register(adapter)

		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{childClientFactory: func() *llm.Client { return childClient }},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		// Disable all bundled guides while leaving deferred tool schemas active.
		sess.mu.Lock()
		for name, entry := range sess.skills.Catalog().Entries {
			entry.Controls.DisableModelInvocation = true
			sess.skills.Catalog().Entries[name] = entry
		}
		sess.mu.Unlock()
		sess.registerTool("huge_probe", "test huge output", map[string]any{"type": "object", "properties": map[string]any{}}, func(context.Context, any) (any, error) {
			return strings.Repeat("y", 25_000), nil
		})

		if _, err := sess.ProcessInput(tripwireCtx(t), "launch delegate and read huge output with guides disabled", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := adapter.Requests()
		if len(reqs) < 3 {
			t.Fatalf("requests = %d, want at least 3", len(reqs))
		}
		if got := countSkillContextEnvelopes(t, reqs[1], "running-jobs"); got != 0 {
			t.Fatalf("disabled running-jobs guide emitted %d envelopes, want 0", got)
		}
		if got := countSkillContextEnvelopes(t, reqs[1], "reading-transcripts"); got != 0 {
			t.Fatalf("disabled reading-transcripts guide emitted %d envelopes, want 0", got)
		}
		countSchemaMsgs := func(msgs []llm.Message, needle string) int {
			n := 0
			for _, m := range msgs {
				if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") && strings.Contains(m.Text(), needle) {
					n++
				}
			}
			return n
		}
		for _, want := range wantJobAndTranscript {
			if got := countSchemaMsgs(reqs[1].Messages, want); got != 1 {
				t.Errorf("round 1 with disabled guides: schema messages matching %q = %d, want 1", want, got)
			}
			if got := countSchemaMsgs(reqs[2].Messages, want); got != 1 {
				t.Errorf("round 2 with disabled guides: schema messages matching %q = %d, want 1 (idempotent)", want, got)
			}
		}
	})

	t.Run("enabled_guides_and_schemas_agree_on_delegate_and_truncated_output", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		childClient := llm.NewClient()
		childClient.Register(newFakeAdapter("openai", repeatFinalResponse(4, "child done")...))
		registerTestSessionNamer(childClient)

		delArgs := json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`)
		c := llm.NewClient()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{ID: "d1", Name: "delegate", Type: "function", Arguments: delArgs},
					llm.ToolCallData{ID: "art1", Name: "huge_probe", Type: "function", Arguments: json.RawMessage(`{"intent":"Trigger artifact retention"}`)},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{ID: "d2", Name: "delegate", Type: "function", Arguments: delArgs},
					llm.ToolCallData{ID: "art2", Name: "huge_probe", Type: "function", Arguments: json.RawMessage(`{"intent":"Repeat artifact retention"}`)},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c1", "done"))
			},
		)
		c.Register(adapter)

		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{childClientFactory: func() *llm.Client { return childClient }},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		sess.registerTool("huge_probe", "test huge output", map[string]any{"type": "object", "properties": map[string]any{}}, func(context.Context, any) (any, error) {
			return strings.Repeat("z", 25_000), nil
		})

		if _, err := sess.ProcessInput(tripwireCtx(t), "launch delegate and read huge output", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := adapter.Requests()
		if len(reqs) < 3 {
			t.Fatalf("requests = %d, want at least 3", len(reqs))
		}
		if !reflect.DeepEqual(reqs[0].Tools, reqs[1].Tools) || !reflect.DeepEqual(reqs[1].Tools, reqs[2].Tools) {
			t.Fatal("req.Tools mutated across rounds")
		}
		for _, guide := range []string{"running-jobs", "reading-transcripts"} {
			if got := countSkillContextEnvelopes(t, reqs[1], guide); got != 1 {
				t.Errorf("round 1 guide %q envelopes = %d, want 1", guide, got)
			}
			if got := countSkillContextEnvelopes(t, reqs[2], guide); got != 1 {
				t.Errorf("round 2 guide %q envelopes = %d, want 1 (idempotent)", guide, got)
			}
		}
		countSchemaMsgs := func(msgs []llm.Message, needle string) int {
			n := 0
			for _, m := range msgs {
				if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") && strings.Contains(m.Text(), needle) {
					n++
				}
			}
			return n
		}
		for _, want := range wantJobAndTranscript {
			if got := countSchemaMsgs(reqs[1].Messages, want); got != 1 {
				t.Errorf("round 1 schema messages matching %q = %d, want 1", want, got)
			}
			if got := countSchemaMsgs(reqs[2].Messages, want); got != 1 {
				t.Errorf("round 2 schema messages matching %q = %d, want 1 (idempotent)", want, got)
			}
		}
	})
}

func newSchemaVisibilitySession(t *testing.T, steps ...func(llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("openai", steps...)
	return newSession(t, withAdapter(adapter), withStateDir(t.TempDir())), adapter
}

func TestDeferredSchemaLookupSuppliesLaterSkill(t *testing.T) {
	t.Parallel()
	const name = "doctor_evener"
	sess, adapter := newSchemaVisibilitySession(t,
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "lookup", Name: "tool_search", Arguments: json.RawMessage(`{"names":["doctor_evener"],"intent":"Inspecting the doctor tool"}`)})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(useSkillCall("skill", "doctoring-evener"))
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	)
	if _, err := sess.ProcessInput(tripwireCtx(t), "inspect then load", nil); err != nil {
		t.Fatal(err)
	}
	reqs := threeSchemaRequests(t, adapter)
	if result, ok := liveDelegateToolResult(reqs[2], "skill"); !ok || result.IsError {
		t.Fatalf("skill load failed: present=%v result=%+v", ok, result)
	}
	want := toolcatalog.EncodeLiveToolSchema(toolcatalog.WireDeferredToolDef(sess.reg.Get(name).Definition, sess.toolNameMap()))
	for _, req := range reqs[1:] {
		if items := schemaItemsInText(requestToolResult(req, "lookup"), name); len(items) != 1 || string(items[0]) != want {
			t.Fatal("request lost the complete explicit definition")
		}
		if got := len(requestNoticeSchemas(req, name)); got != 0 {
			t.Fatalf("got %d automatic definitions alongside the retained lookup, want 0", got)
		}
	}
}

func TestDeferredSchemaTracksLatestVisibleVersion(t *testing.T) {
	t.Parallel()
	const name = "read_transcript"
	sess, adapter := newSchemaVisibilitySession(t)
	ctx := tripwireCtx(t)
	loadAndLookUp := func(label string, wantNew int) json.RawMessage {
		t.Helper()
		id := "lookup-" + label
		adapter.appendSteps(func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(useSkillCall("skill-"+label, "reading-transcripts"))
		})
		adapter.appendSteps(func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: "tool_search", Arguments: json.RawMessage(`{"names":["read_transcript"],"intent":"Inspecting the reader"}`)})
		})
		adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
		start := len(adapter.Requests())
		if _, err := sess.ProcessInput(ctx, label, nil); err != nil {
			t.Fatal(err)
		}
		reqs := adapter.Requests()[start:]
		if len(reqs) != 3 {
			t.Fatalf("%s: got %d requests, want 3", label, len(reqs))
		}
		before := requestNoticeSchemas(reqs[0], name)
		after := requestNoticeSchemas(reqs[1], name)
		var lookup []json.RawMessage
		if err := json.NewDecoder(strings.NewReader(requestToolResult(reqs[2], id))).Decode(&lookup); err != nil || len(lookup) != 1 {
			t.Fatalf("%s: explicit lookup returned %d items: %v", label, len(lookup), err)
		}
		if added := len(after) - len(before); added != wantNew {
			t.Errorf("%s: got %d new automatic definitions, want %d", label, added, wantNew)
		} else if added == 1 && !bytes.Equal(after[len(before)], lookup[0]) {
			t.Errorf("%s: automatic and explicit definitions differ", label)
		}
		return lookup[0]
	}
	replace := func(def llm.ToolDefinition) {
		t.Helper()
		rt := sess.reg.Get(def.Name)
		rt.Definition, rt.Schema = def, nil
		if err := sess.reg.Register(*rt); err != nil {
			t.Fatal(err)
		}
		sess.mu.Lock()
		sess.rebuildToolDefsCache()
		sess.mu.Unlock()
	}

	original := sess.reg.Get(name).Definition
	a := loadAndLookUp("first", 1)
	unrelated := sess.reg.Get("job_stop").Definition
	unrelated.Description += " (updated)"
	replace(unrelated)
	loadAndLookUp("unrelated", 0)
	b := original
	b.Parameters = maps.Clone(original.Parameters)
	b.Parameters["minProperties"] = 1
	replace(b)
	if bytes.Equal(loadAndLookUp("constraint", 1), a) {
		t.Fatal("fixture failed to change the wired parameters")
	}
	replace(original)
	if !bytes.Equal(loadAndLookUp("rollback", 1), a) {
		t.Fatal("fixture failed to restore the original wired definition")
	}
	loadAndLookUp("repeat", 0)
	c := original
	c.Description += " (updated)"
	replace(c)
	if bytes.Equal(loadAndLookUp("description", 1), a) {
		t.Fatal("fixture failed to change the wired description")
	}
}

func TestDeferredSchemaDiskBackedNoticeStillVisible(t *testing.T) {
	t.Parallel()
	const name = "read_transcript"
	sess, adapter := newSchemaVisibilitySession(t)
	sess.contextMgr.PreserveRecentTurns = 2
	ctx := tripwireCtx(t)
	for _, input := range []string{"first", "unrelated", "another", "repeat"} {
		if input == "repeat" {
			diskBacked := false
			for _, turn := range residentHistoryCopy(sess) {
				if turn.BodyStub == nil {
					continue
				}
				hydrated, err := sess.hydration.HydrateTurn(ctx, sess.TranscriptPath(), sess.stateDir, turn, true)
				if err != nil {
					t.Fatal(err)
				}
				if len(schemaItemsInText(hydrated.Message.Text(), name)) == 1 {
					diskBacked = true
					break
				}
			}
			if !diskBacked {
				t.Fatal("fixture did not leave the original notice disk-backed between inputs")
			}
		}
		if input == "first" || input == "repeat" {
			adapter.appendSteps(func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(useSkillCall(input, "reading-transcripts"))
			})
		}
		adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 6 {
		t.Fatalf("got %d requests, want 6", len(reqs))
	}
	first := requestNoticeSchemas(reqs[1], name)
	before := requestNoticeSchemas(reqs[4], name)
	if len(first) != 1 || len(before) != 1 || !bytes.Equal(first[0], before[0]) {
		t.Fatal("the complete original definition must still be in the request before reloading the skill")
	}
	after := requestNoticeSchemas(reqs[5], name)
	if len(after) != 1 || !bytes.Equal(after[0], before[0]) {
		t.Errorf("after reloading the skill with its definition still visible: got %d copies, want 1 unchanged", len(after))
	}
}

// Queue the entries during the first model call so communicate drains them
// before the next input loads the skill.
func newSchemaInboxSession(t *testing.T, id string, queueEntries func()) (*Session, *fakeAdapter) {
	t.Helper()
	return newSchemaVisibilitySession(t,
		func(llm.Request) llm.Response {
			queueEntries()
			return agenttest.ToolCallResponse(communicateCall(id, "ok"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(useSkillCall("skill", "reading-transcripts"))
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	)
}

func threeSchemaRequests(t *testing.T, adapter *fakeAdapter) []llm.Request {
	t.Helper()
	reqs := adapter.Requests()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	return reqs
}

func TestDeferredSchemaClippedCommunicateInbox(t *testing.T) {
	t.Run("tail", func(t *testing.T) { testClippedSchemaInbox(t, schema.TruncTail, false) })
	t.Run("tail_with_quoted_notice", func(t *testing.T) { testClippedSchemaInbox(t, schema.TruncTail, true) })
	t.Run("head", func(t *testing.T) { testClippedSchemaInbox(t, schema.TruncHead, false) })
}

func testClippedSchemaInbox(t *testing.T, strategy schema.TruncationStrategy, withQuote bool) {
	t.Parallel()
	const reader, finder = "read_transcript", "find_session_transcripts"
	var sess *Session
	var first, last, quote string
	sess, adapter := newSchemaInboxSession(t, "terminal", func() {
		sess.steerToolRoundSchemaDisclosures(toolRoundDisclosures{skillNames: []string{"reading-transcripts"}})
		notices := sess.SteeringQueueSnapshot()
		if len(notices) != 1 {
			t.Fatalf("queued %d notices, want 1", len(notices))
		}
		escapedItem := func(name string) string {
			t.Helper()
			items := schemaItemsInText(notices[0].Text, name)
			if len(items) != 1 {
				t.Fatalf("queued %d items for %s, want 1", len(items), name)
			}
			quoted, err := json.Marshal(string(items[0]))
			if err != nil {
				t.Fatal(err)
			}
			return string(quoted[1 : len(quoted)-1])
		}
		first, last = escapedItem(reader), escapedItem(finder)
		limit := utf8.RuneCountInString(last) + 128
		if strategy == schema.TruncHead {
			limit = utf8.RuneCountInString(first) + 256
		}
		if withQuote {
			// The ordinary entry quotes even the original notice's framing.
			if err := sess.Steer(notices[0].Text); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(notices[0].Text)
			if err != nil {
				t.Fatal(err)
			}
			quote = string(encoded[1 : len(encoded)-1])
			limit += utf8.RuneCountInString(quote) + 3 // "," between inbox entries
		}
		sess.reg.OverrideLimits(map[string]schema.ToolOutputLimit{
			"communicate": {MaxChars: limit, Strategy: strategy},
		})
	})
	ctx := tripwireCtx(t)
	for _, input := range []string{"end with a pending notice", "load the skill"} {
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := threeSchemaRequests(t, adapter)
	inbox := requestToolResult(reqs[1], "terminal")
	notice := inbox
	if withQuote {
		var ok bool
		notice, _, ok = strings.Cut(inbox, `","`+quote+`"`)
		if !ok {
			t.Fatal("fixture lost the separately quoted inbox entry")
		}
	}
	keepsReader := strategy == schema.TruncHead
	if json.Valid([]byte(inbox)) || strings.Contains(notice, first) != keepsReader || strings.Contains(notice, last) == keepsReader || !strings.Contains(inbox, "artifact:") {
		t.Fatal("fixture must retain the selected complete item in a clipped result with an artifact pointer")
	}
	wantReader, wantFinder := 1, 0
	if keepsReader {
		wantReader, wantFinder = 0, 1
	}
	// The artifact pointer is already a real reader trigger before the next
	// skill call. A clipped reader is due there; a retained one stays silent.
	if got := len(requestNoticeSchemas(reqs[1], reader)); got != wantReader {
		t.Errorf("automatic reader definitions at the artifact pointer: got %d, want %d", got, wantReader)
	}
	for name, want := range map[string]int{reader: wantReader, finder: wantFinder} {
		if got := len(requestNoticeSchemas(reqs[2], name)) - len(requestNoticeSchemas(reqs[0], name)); got != want {
			t.Errorf("new %s definitions after inbox clipping: got %d, want %d", name, got, want)
		}
	}
}

func TestDeferredSchemaPartialInboxQuoteCannotStandInForLostNotice(t *testing.T) {
	t.Parallel()
	const name = "read_transcript"
	const begin, quote = "ordinary-entry-start:", "ordinary-quotation:"
	var sess *Session
	var encodedItem string
	sess, adapter := newSchemaInboxSession(t, "inbox", func() {
		sess.steerToolRoundSchemaDisclosures(toolRoundDisclosures{needReadTranscript: true})
		pending := sess.SteeringQueueSnapshot()
		if len(pending) != 1 {
			t.Fatalf("queued %d notices, want 1", len(pending))
		}
		items := schemaItemsInText(pending[0].Text, name)
		if len(items) != 1 {
			t.Fatalf("queued %d definitions, want 1", len(items))
		}
		encoded, err := json.Marshal(string(items[0]))
		if err != nil {
			t.Fatal(err)
		}
		encodedItem = string(encoded[1 : len(encoded)-1])
		ordinary := begin + strings.Repeat("x", len(encoded)+1024) + quote + string(items[0])
		if err := sess.Steer(ordinary); err != nil {
			t.Fatal(err)
		}
		sess.reg.OverrideLimits(map[string]schema.ToolOutputLimit{
			"communicate": {MaxChars: utf8.RuneCountInString(encodedItem) + 256, Strategy: schema.TruncTail},
		})
	})
	for _, input := range []string{"end turn", "load skill"} {
		if _, err := sess.ProcessInput(tripwireCtx(t), input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := threeSchemaRequests(t, adapter)
	inbox := requestToolResult(reqs[1], "inbox")
	if json.Valid([]byte(inbox)) || strings.Contains(inbox, begin) || strings.Count(inbox, encodedItem) != 1 || !strings.Contains(inbox, quote+encodedItem) {
		t.Fatal("fixture must drop the genuine notice and retain the complete item only in the tail of the ordinary quote")
	}
	if got := len(requestNoticeSchemas(reqs[2], name)) - len(requestNoticeSchemas(reqs[0], name)); got != 1 {
		t.Fatalf("automatic definitions after only an ordinary quotation remained: got %d, want 1", got)
	}
}

func TestDeferredSchemaOrdinaryInboxQuoteDoesNotReplaceFirstNotice(t *testing.T) {
	t.Parallel()
	source := newSession(t)
	source.steerToolRoundSchemaDisclosures(toolRoundDisclosures{needReadTranscript: true})
	notice, ok := source.popSteeringHead()
	if !ok {
		t.Fatal("source session did not produce the definition")
	}
	var sess *Session
	sess, adapter := newSchemaInboxSession(t, "inbox", func() {
		if err := sess.Steer(notice.Text); err != nil {
			t.Fatal(err)
		}
	})
	ctx := tripwireCtx(t)
	for _, input := range []string{"end turn", "load skill"} {
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := threeSchemaRequests(t, adapter)
	var body struct{ Inbox []string }
	if err := json.Unmarshal([]byte(requestToolResult(reqs[1], "inbox")), &body); err != nil || len(body.Inbox) != 1 || body.Inbox[0] != notice.Text {
		t.Fatalf("expected the complete ordinary quote in the inbox: entries=%d err=%v", len(body.Inbox), err)
	}
	if got := len(requestNoticeSchemas(reqs[2], "read_transcript")) - len(requestNoticeSchemas(reqs[1], "read_transcript")); got != 1 {
		t.Fatalf("new automatic definitions after ordinary quote: got %d, want 1", got)
	}
}

func TestDeferredSchemaRecoverySharesBatchWithSiblings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		label, name, args string
		lookup            bool
		wantAuto          int
	}{
		{"parallel failures", "job_status", `{}`, false, 1},
		{"parallel lookup", "job_status", `{}`, true, 0},
		{"lookup after serial failure", "manage_worktree", `{"operation":"bogus"}`, true, 0},
	} {
		t.Run(tc.label, func(t *testing.T) {
			dir := t.TempDir()
			initGitRepo(t, dir)
			calls := []llm.ToolCallData{
				{ID: "invalid-1", Name: tc.name, Arguments: json.RawMessage(tc.args)},
				{ID: "invalid-2", Name: tc.name, Arguments: json.RawMessage(tc.args)},
			}
			if tc.lookup {
				args, err := json.Marshal(map[string]any{"names": []string{tc.name}, "intent": "Checking the schema"})
				if err != nil {
					t.Fatal(err)
				}
				calls = append(calls, llm.ToolCallData{ID: "lookup", Name: "tool_search", Arguments: args})
			}
			adapter := newFakeAdapter("openai",
				func(llm.Request) llm.Response { return agenttest.ToolCallResponse(calls...) },
				func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
			)
			sess := newSession(t, withDir(dir), withAdapter(adapter), withStateDir(t.TempDir()), withEnvironmentSnapshot())
			if _, err := sess.ProcessInput(tripwireCtx(t), "try the batch", nil); err != nil {
				t.Fatal(err)
			}
			reqs := adapter.Requests()
			if len(reqs) != 2 {
				t.Fatalf("got %d requests, want 2", len(reqs))
			}
			req := reqs[1]
			auto := len(requestNoticeSchemas(req, tc.name))
			for _, call := range calls {
				result, ok := liveDelegateToolResult(req, call.ID)
				if !ok || result.IsError != (call.ID != "lookup") {
					t.Fatalf("fixture: %s present=%t IsError=%t", call.ID, ok, result.IsError)
				}
				text, _ := result.Content.(string)
				n := len(schemaItemsInText(text, tc.name))
				if call.ID == "lookup" {
					if n != 1 {
						t.Fatalf("explicit lookup returned %d items, want 1", n)
					}
				} else {
					auto += n
				}
			}
			if auto != tc.wantAuto {
				t.Errorf("got %d automatic definitions in the batch, want %d", auto, tc.wantAuto)
			}
		})
	}
}

func TestDeferredSchemaPendingNoticeSurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	trigger := toolRoundDisclosures{needReadTranscript: true}
	sess.steerToolRoundSchemaDisclosures(trigger)
	pending := sess.SteeringQueueSnapshot()
	id := sess.ID()
	sess.Close()
	if len(pending) != 1 {
		t.Fatalf("queued %d notices, want 1", len(pending))
	}
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	if items := restored.SteeringQueueSnapshot(); len(items) != 1 || items[0].Text != pending[0].Text {
		t.Fatalf("restored %d notices, want the original notice before any new disclosure", len(items))
	}
	restored.steerToolRoundSchemaDisclosures(trigger)
	items := restored.SteeringQueueSnapshot()
	if len(items) != 1 || items[0].Text != pending[0].Text {
		t.Errorf("repeat trigger on restore left %d queued notices, want only the original", len(items))
	}
}

func TestDeferredSchemaAbandonedNoticeAndUserEchoDoNotSuppressDelivery(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withStateDir(t.TempDir()))
	trigger := toolRoundDisclosures{needReadTranscript: true}
	sess.steerToolRoundSchemaDisclosures(trigger)
	first, ok := sess.popSteeringHead()
	if !ok {
		t.Fatal("fixture did not enqueue a notice")
	}
	// The original was removed without delivery. A user quotes its exact bytes.
	echo := schema.NewTurn(schema.TurnUserInput, llm.User(first.Text))
	sess.recordTurn(echo, echo)
	sess.steerToolRoundSchemaDisclosures(trigger)
	second := sess.SteeringQueueSnapshot()
	if len(second) != 1 || second[0].Text != first.Text {
		t.Errorf("trigger after abandoned delivery left %d notices, want one fresh copy", len(second))
	}
}
