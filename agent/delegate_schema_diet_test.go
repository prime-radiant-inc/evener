package agent

import (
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
	childClient := llm.NewClient()
	childClient.Register(newFakeAdapter("openai", repeatFinalResponse(8, "child done")...))
	registerTestSessionNamer(childClient)

	delArgs := json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`)
	bgShellArgs := json.RawMessage(`{"command":"echo bg-job-one","mode":"background","intent":"Testing background shell disclosure"}`)
	c := llm.NewClient()
	var sess *Session
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh1", Name: "exec_command", Arguments: bgShellArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d1", Name: "delegate", Arguments: delArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			// Simulate compaction clearing disclosedToolSchemas before another delegate starts.
			sess.mu.Lock()
			sess.disclosedToolSchemas = nil
			sess.mu.Unlock()
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d2", Name: "delegate", Arguments: delArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "done"))
		},
	)
	c.Register(adapter)

	var err error
	sess, err = NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		testOnly:         testConfig{childClientFactory: func() *llm.Client { return childClient }},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "run shell then two delegates", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 4 {
		t.Fatalf("requests = %d, want at least 4", len(reqs))
	}

	// delegate_send stays an empty deferred stub across all captured provider requests.
	for roundIdx, req := range reqs[:4] {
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

	countDisclosures := func(msgs []llm.Message, needle string) int {
		n := 0
		for _, m := range msgs {
			if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") && strings.Contains(m.Text(), needle) {
				n++
			}
		}
		return n
	}

	// After background shell (reqs[1]): job controls disclosed, delegate_send NOT disclosed.
	if got := countDisclosures(reqs[1].Messages, `"name":"job_watch"`); got != 1 {
		t.Errorf("after background shell: job_watch disclosures = %d, want 1", got)
	}
	if got := countDisclosures(reqs[1].Messages, `"name":"delegate_send"`); got != 0 {
		t.Errorf("after background shell: delegate_send disclosures = %d, want 0", got)
	}

	// After first real delegate launch (reqs[2]): full delegate_send schema
	// (including max_wait_ms) reaches the next captured provider request even
	// though job_watch was already disclosed.
	countDelegateSendSchema := func(msgs []llm.Message) int {
		n := 0
		for _, m := range msgs {
			txt := m.Text()
			if m.Role == llm.RoleUser && strings.Contains(txt, "<system-notification>") &&
				strings.Contains(txt, `"name":"delegate_send"`) && strings.Contains(txt, `"max_wait_ms"`) {
				n++
			}
		}
		return n
	}
	if got := countDelegateSendSchema(reqs[2].Messages); got != 1 {
		t.Errorf("after first delegate: full delegate_send schema disclosures = %d, want 1", got)
	}

	// After compaction clears disclosedToolSchemas and a second real delegate launches
	// (reqs[3]): full delegate_send schema is re-disclosed in the next captured request.
	if got := countDelegateSendSchema(reqs[3].Messages); got != 2 {
		t.Errorf("after post-compaction delegate: full delegate_send schema disclosures = %d, want 2", got)
	}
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
