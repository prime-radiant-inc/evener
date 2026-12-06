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

func TestDelegateSendDeferredUntilDelegateStarts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	var turn1Req llm.Request
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		turn1Req = req
		return agenttest.FinalResponse("ok")
	}))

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

	if _, err := sess.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	byName := make(map[string]llm.ToolDefinition, len(turn1Req.Tools))
	for _, td := range turn1Req.Tools {
		byName[td.Name] = td
	}
	ds, ok := byName["delegate_send"]
	if !ok {
		t.Fatal("Turn 1 req.Tools missing delegate_send stub")
	}
	assertDeferredStubDef(t, ds, "")

	// Background shell job must NOT disclose delegate_send.
	shellRound := sess.classifyToolRoundDisclosures(
		[]llm.ToolCallData{{Name: "shell"}},
		[]tool.ExecResult{{ToolState: json.RawMessage(`{"mode":"background","job_id":"job_1"}`)}},
	)
	sess.steerToolRoundSchemaDisclosures(shellRound)
	shellSteer := sess.drainSteeringForCommunicate()
	for _, msg := range shellSteer {
		if strings.Contains(msg.Text, `"name":"delegate_send"`) {
			t.Errorf("background shell job unexpectedly disclosed delegate_send:\n%s", msg.Text)
		}
	}

	// Starting a delegate AFTER a prior background shell job must still
	// disclose delegate_send even though job_watch/status/stop/list were
	// already disclosed.
	delRound := sess.classifyToolRoundDisclosures(
		[]llm.ToolCallData{{Name: "delegate"}},
		[]tool.ExecResult{{Output: `{"delegate_id":"dlg_test_1","status":"running"}`}},
	)
	sess.steerToolRoundSchemaDisclosures(delRound)
	delSteer := sess.drainSteeringForCommunicate()
	foundDelegateSend := false
	for _, msg := range delSteer {
		if strings.Contains(msg.Text, `"name":"delegate_send"`) && strings.Contains(msg.Text, `"max_wait_ms"`) {
			foundDelegateSend = true
		}
	}
	if !foundDelegateSend {
		t.Fatalf("starting a delegate did not disclose delegate_send schema; steering=%+v", delSteer)
	}

	// After compaction clears disclosedToolSchemas, a subsequent delegate start
	// re-discloses delegate_send.
	sess.mu.Lock()
	sess.disclosedToolSchemas = nil
	sess.mu.Unlock()
	sess.steerToolRoundSchemaDisclosures(delRound)
	postCompactSteer := sess.drainSteeringForCommunicate()
	reDisclosed := false
	for _, msg := range postCompactSteer {
		if strings.Contains(msg.Text, `"name":"delegate_send"`) {
			reDisclosed = true
		}
	}
	if !reDisclosed {
		t.Fatalf("delegate start after compaction did not re-disclose delegate_send; steering=%+v", postCompactSteer)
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
