package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestDelegateCapabilityRosterDistinguishingSummary(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 2,
		NonInteractive:   true,
		TurnEndsProcess:  true,
	}))

	// Add a plugin MCP tool and two plugin roles: one adding a specialist tool
	// and one read-only core role.
	sess.registerTool("plugin_auditor_sec__security_scan_db", "Scan a SQLite DB.", map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}, func(context.Context, any) (any, error) { return "ok", nil })
	sess.mu.Lock()
	sess.pluginAgents["auditor:sec"] = plugin.Agent{
		Name:       "sec",
		PluginName: "auditor",
		Tools:      []string{"read_file", "grep", "glob", "task_list", "use_skill", "communicate", "compact_context", "job_list", "job_status", "job_stop", "job_watch", "read_transcript", "plugin_auditor_sec__security_scan_db"},
	}
	sess.pluginAgents["minimal:core"] = plugin.Agent{
		Name:       "core",
		PluginName: "minimal",
		Tools:      []string{"read_file", "grep", "glob", "task_list", "use_skill", "communicate", "compact_context", "job_list", "job_status", "job_stop", "job_watch", "read_transcript"},
	}
	roster := sess.delegateCapabilityRoster()

	// Dropping parent delegation_allowance to 1 makes children leaves so
	// "delegate" must disappear from every role's live capability summary.
	sess.delegationAllowance = 1
	leafRoster := sess.delegateCapabilityRoster()
	sess.mu.Unlock()

	if strings.Contains(roster, "`") {
		t.Errorf("roster still wraps tool names in backticks: %s", roster)
	}
	// Shared boilerplate tools must not drown out role-distinguishing signals.
	for _, noise := range []string{"communicate", "compact_context", "job_list", "job_watch", "task_list", "use_skill"} {
		if strings.Contains(roster, noise) {
			t.Errorf("distinguishing roster still includes universal boilerplate tool %q: %s", noise, roster)
		}
	}
	// Every role must be classified accurately from live registry capabilities.
	for _, want := range []string{
		"auditor:sec (read-only, plugin_auditor_sec__security_scan_db)",
		"explorer (read-only)",
		"minimal:core (read-only)",
		"doctor (read/write, doctor_evener)",
		"subagent (read/write, delegate, web_fetch)",
	} {
		if !strings.Contains(roster, want) {
			t.Errorf("roster missing %q:\n%s", want, roster)
		}
	}
	if !strings.Contains(roster, "default (read/write, delegate, doctor_evener") {
		t.Errorf("default role summary missing live capabilities:\n%s", roster)
	}
	if strings.Contains(leafRoster, "delegate") {
		t.Errorf("leaf-allowance roster still advertises delegate capability:\n%s", leafRoster)
	}
}

func TestDelegateCapabilityRosterHonorsReadOnlyParentSandbox(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode:         sandbox.ModeReadOnly,
		WriteBlocked: true,
	}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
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

	sess.mu.Lock()
	roster := sess.delegateCapabilityRoster()
	sess.mu.Unlock()
	if strings.Contains(roster, "read/write") {
		t.Fatalf("read-only sandboxed parent advertised read/write roles: %s", roster)
	}
	for _, want := range []string{"default (read-only", "subagent (read-only", "doctor (read-only", "explorer (read-only)"} {
		if !strings.Contains(roster, want) {
			t.Errorf("read-only parent roster missing %q:\n%s", want, roster)
		}
	}
}

func TestDelegateSendDeferredUntilDelegateStarts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	childClient := func() *llm.Client {
		c := llm.NewClient()
		c.Register(&blockingAdapter{name: "openai", blocked: make(chan struct{})})
		registerTestSessionNamer(c)
		return c
	}

	delArgs := json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`)
	bgShellArgs := idleShellJSON(`,"mode":"background","intent":"Testing background shell disclosure"`)
	c := llm.NewClient()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh1", Name: "exec_command", Arguments: bgShellArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d1", Name: "delegate", Arguments: delArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "done"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d2", Name: "delegate", Arguments: delArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c2", "done"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d3", Name: "delegate", Arguments: delArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c3", "done"))
		},
	)
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		testOnly:         testConfig{childClientFactory: childClient},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	sess.contextMgr.PreserveRecentTurns = 24
	seedNumberedSessionHistory(t, sess, 48)
	if _, err := sess.ProcessInput(ctx, "run shell then delegate", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if err := sess.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(sess.delegateModelHistorySnapshot(), func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnSummary || turn.Kind == schema.TurnCheckpoint
	}) {
		t.Fatal("fixture did not fold")
	}
	if _, err := sess.ProcessInput(ctx, "launch another delegate", nil); err != nil {
		t.Fatal(err)
	}
	seedNumberedSessionHistory(t, sess, 48)
	if err := sess.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.ProcessInput(ctx, "launch a third delegate", nil); err != nil {
		t.Fatal(err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 7 {
		t.Fatalf("requests = %d, want 7", len(reqs))
	}

	// delegate_send stays a minimal deferred stub across all captured provider requests.
	initialTools, err := json.Marshal(reqs[0].Tools)
	if err != nil {
		t.Fatal(err)
	}
	for roundIdx, req := range reqs {
		wireTools, err := json.Marshal(req.Tools)
		if err != nil || !bytes.Equal(wireTools, initialTools) {
			t.Fatalf("req[%d].Tools changed after delivery: %v", roundIdx, err)
		}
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

	if got := len(requestNoticeSchemas(reqs[1], "job_watch")); got != 1 {
		t.Errorf("after background shell: job_watch disclosures = %d, want 1", got)
	}
	if got := len(requestNoticeSchemas(reqs[1], "delegate_send")); got != 0 {
		t.Errorf("after background shell: delegate_send disclosures = %d, want 0", got)
	}
	before := requestNoticeSchemas(reqs[2], "delegate_send")
	if len(before) != 1 || !bytes.Contains(before[0], []byte(`"max_wait_ms"`)) {
		t.Fatalf("after first launch: expected one complete delegate_send definition, got %v", before)
	}
	retained := requestNoticeSchemas(reqs[3], "delegate_send")
	if len(retained) != 1 || !bytes.Equal(retained[0], before[0]) {
		t.Fatalf("fold failed to retain the first definition: %v", retained)
	}
	after := requestNoticeSchemas(reqs[4], "delegate_send")
	if len(after) != 1 || !bytes.Equal(after[0], before[0]) {
		t.Errorf("second launch with the first definition still visible: got %d copies, want 1", len(after))
	}
	if got := requestNoticeSchemas(reqs[5], "delegate_send"); len(got) != 1 || !bytes.Equal(got[0], before[0]) {
		t.Fatalf("second fold lost the recorded delegate_send definition: got %d copies, want 1", len(got))
	}
	restored := requestNoticeSchemas(reqs[6], "delegate_send")
	if len(restored) != 1 || !bytes.Equal(restored[0], before[0]) {
		t.Errorf("third launch duplicated the retained definition: got %d copies, want 1", len(restored))
	}
}

func requestNoticeSchemas(req llm.Request, name string) []json.RawMessage {
	var found []json.RawMessage
	for _, m := range req.Messages {
		if m.Role != llm.RoleUser || !strings.Contains(m.Text(), llm.SystemNotificationOpenTag) {
			continue
		}
		found = append(found, schemaItemsInText(m.Text(), name)...)
	}
	return found
}

func schemaItemsInText(text, name string) []json.RawMessage {
	var found []json.RawMessage
	for line := range strings.SplitSeq(text, "\n") {
		var items []json.RawMessage
		if json.Unmarshal([]byte(strings.TrimSuffix(line, llm.SystemNotificationCloseTag)), &items) != nil {
			continue
		}
		for _, item := range items {
			var def liveToolSchema
			if json.Unmarshal(item, &def) == nil && def.Name == name {
				found = append(found, item)
			}
		}
	}
	return found
}

func TestDelegateSandboxSchemaOmitsRedundantModeProse(t *testing.T) {
	t.Parallel()
	modes := []string{sandbox.ModeWorkspaceWrite.String(), sandbox.ModeReadOnly.String(), sandbox.ModeRestricted.String()}
	enumVals := tool.DelegateSandboxEnumFromModes(modes, true, false)
	def := tool.DefDelegateWithSandbox([]string{"default", "explorer", "subagent"}, tool.DelegateSandboxSchema{
		Available:   true,
		Modes:       modes,
		SandboxEnum: enumVals,
	})
	props := def.Parameters["properties"].(map[string]any)
	sbx := props["sandbox"].(map[string]any)
	gotEnum := sbx["enum"].([]string)
	if !slices.Equal(gotEnum, enumVals) {
		t.Fatalf("sandbox enum = %v, want %v", gotEnum, enumVals)
	}
	desc := sbx["description"].(string)
	if strings.Contains(desc, "parent floor permits") {
		t.Errorf("sandbox description still appends redundant parent-floor list: %s", desc)
	}
}
