package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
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

// TestDelegateAllowanceParamElidedWhenNoOp pins that delegation_allowance is
// hidden from the delegate schema when this session can only grant 0 (own
// allowance 1) — a single legal value is a no-op knob. With allowance >= 2 the
// param is offered.
func TestDelegateAllowanceParamElidedWhenNoOp(t *testing.T) {
	t.Parallel()
	delegateProps := func(t *testing.T, depth int) map[string]any {
		t.Helper()
		c := llm.NewClient()
		sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"),
			execenv.NewLocalExecutionEnvironment(t.TempDir()),
			SessionConfig{MaxSubagentDepth: depth})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)
		for _, td := range sess.ToolDefinitions() {
			props, ok := td.Parameters["properties"].(map[string]any)
			if !ok {
				continue
			}
			// Identify delegate by its signature params.
			if _, hasPrompt := props["prompt"]; hasPrompt {
				if _, hasAgentType := props["agent_type"]; hasAgentType {
					return props
				}
			}
		}
		t.Fatal("delegate tool def not found in session")
		return nil
	}

	// Allowance 1 (depth 1): only legal grant is 0 → param elided.
	if _, ok := delegateProps(t, 1)["delegation_allowance"]; ok {
		t.Error("depth 1 (allowance 1): delegation_allowance should be elided (no-op)")
	}
	// Allowance 2 (depth 2): grants 0 or 1 are meaningful → param present.
	if _, ok := delegateProps(t, 2)["delegation_allowance"]; !ok {
		t.Error("depth 2 (allowance 2): delegation_allowance should be present")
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

	// delegate_send stays an empty deferred stub across all captured provider requests.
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

// issue6298Schema is the result_schema quoted in evener issue #6298: a valid
// draft 2020-12 schema whose rows property is an array of objects, including
// required, enum and integer properties inside items.
var issue6298Schema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"counts":    map[string]any{"type": "object"},
		"notes":     map[string]any{"type": "string"},
		"rows":      map[string]any{"type": "array", "items": map[string]any{"type": "object", "required": []any{"number", "verdict", "evidence"}, "properties": map[string]any{"canonical": map[string]any{"type": "integer"}, "evidence": map[string]any{"type": "string"}, "number": map[string]any{"type": "integer"}, "verdict": map[string]any{"enum": []any{"FIXED-ON-MAIN", "DUPLICATE", "OBSOLETE", "HELD-TOOL", "DESIGN", "FEATURE-DEFERRED", "ACTIONABLE", "AMBIGUOUS"}, "type": "string"}}}},
		"surprises": map[string]any{"type": "string"},
	},
}

// launchSchemaDelegate drives root through a real delegate tool call whose
// result_schema is schema, and returns the requests the root and its child
// each made at the LLM boundary. expectChild selects the synchronization: a
// valid schema launches a child whose first model request races the root's
// final request, so it is waited for before the snapshot; an invalid schema
// must launch no child, and waiting on one would hang the tripwire.
func launchSchemaDelegate(t *testing.T, schema map[string]any, expectChild bool) (rootRequests, childRequests []llm.Request) {
	t.Helper()
	adapter := newMessagingAdapter("SCHEMA-CHILD")
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponseWithResultSchema("create-schema", "SCHEMA-CHILD: say whether the build passes.", schema)
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("root done") },
	)
	adapter.script("SCHEMA-CHILD", func(llm.Request) llm.Response { return agenttest.FinalResponse("pass") })
	root := newMessagingRoot(t, adapter, nil)
	if _, err := root.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if expectChild {
		adapter.waitForRequests(t, "SCHEMA-CHILD", 1)
	}
	return adapter.waitForRequests(t, "root", 2), adapter.requestsFor("SCHEMA-CHILD")
}

// delegateCallResult returns whether the root's follow-up request carries an
// error tool result for the delegate tool call.
func delegateCallResult(t *testing.T, reqs []llm.Request) (isError bool, found bool) {
	t.Helper()
	for _, req := range reqs[1:] {
		for _, msg := range req.Messages {
			for _, part := range msg.Content {
				if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == "create-schema" {
					return part.ToolResult.IsError, true
				}
			}
		}
	}
	return false, false
}

// TestDelegateLaunchRejectsInvalidResultSchema is red-first for issue #6298.
// A delegate launched with a result_schema that is not a valid JSON Schema
// has that schema spliced verbatim into its communicate tool's output
// parameter; every provider that validates tool parameters (lunaroute's
// draft-2020-12 check among them) then rejects the child's first model call
// and the delegate dies before doing any work. The delegate tool call must
// reject the invalid schema instead, so no child session is ever created.
func TestDelegateLaunchRejectsInvalidResultSchema(t *testing.T) {
	t.Parallel()
	secret := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(secret, []byte(`{"type":"string"}`), 0o600); err != nil {
		t.Fatalf("write temp schema: %v", err)
	}
	deepSchema := map[string]any{"type": "string"}
	for range llm.MaxUntrustedSchemaDepth + 2 {
		deepSchema = map[string]any{"not": deepSchema}
	}
	for name, schema := range map[string]map[string]any{
		// The exact rejected shape from the lunaroute 400: a properties value
		// that is a bare type string where a schema belongs.
		"property value is a bare type string": {
			"type":       "object",
			"properties": map[string]any{"rows": "array"},
		},
		// Draft-07 tuple items: an array where a single schema belongs.
		"items is a tuple array": {
			"type": "object",
			"properties": map[string]any{
				"rows": map[string]any{"type": "array", "items": []any{map[string]any{"type": "integer"}}},
			},
		},
		// required must be an array of strings, never a bare string.
		"required is a bare string": {
			"type":       "object",
			"required":   "rows",
			"properties": map[string]any{"rows": map[string]any{"type": "array"}},
		},
		// Admission must reject schemas over the untrusted byte limit before creating a child.
		"schema exceeds untrusted byte cap": {
			"type":        "object",
			"description": strings.Repeat("x", llm.MaxUntrustedSchemaBytes),
		},
		// Admission must reject schemas deeper than the untrusted depth cap before creating a child.
		"schema exceeds untrusted depth cap": deepSchema,
		// Admission must reject external file:// refs before creating a child.
		"schema contains external file ref": {
			"type": "object",
			"properties": map[string]any{
				"secret": map[string]any{"$ref": "file://" + secret},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rootRequests, childRequests := launchSchemaDelegate(t, schema, false)
			isError, found := delegateCallResult(t, rootRequests)
			if !found {
				t.Fatal("the root's follow-up request carries no tool result for the delegate call")
			}
			if !isError {
				t.Fatal("delegate launch with an invalid result_schema succeeded; the child would carry the invalid tool schema into its first model call")
			}
			if len(childRequests) != 0 {
				t.Fatalf("a child session ran %d model call(s) with the invalid spliced tool schema", len(childRequests))
			}
		})
	}
}

// TestDelegateResultSchemaSplicePreservesSchemaOnValidTool pins the
// result_schema contract for valid schemas (issue #6298): the schema a caller
// binds is spliced into the child's communicate tool as the output parameter
// verbatim, output is required, and the resulting tool parameters stay valid
// under the draft 2020-12 meta-schema — the check a provider that validates
// tool parameters applies to every tool schema it receives.
func TestDelegateResultSchemaSplicePreservesSchemaOnValidTool(t *testing.T) {
	t.Parallel()
	_, childRequests := launchSchemaDelegate(t, issue6298Schema, true)
	if len(childRequests) == 0 {
		t.Fatal("the schema delegate made no model call")
	}
	var communicate *llm.ToolDefinition
	for i := range childRequests[0].Tools {
		if childRequests[0].Tools[i].Name == "communicate" {
			communicate = &childRequests[0].Tools[i]
		}
	}
	if communicate == nil {
		t.Fatal("the child's first request offers no communicate tool")
	}
	if err := llm.ValidateSchemaDocument(communicate.Parameters); err != nil {
		t.Fatalf("the spliced communicate tool fails a draft 2020-12 meta-schema check (a provider that validates tool parameters would reject the request): %v", err)
	}
	props, _ := communicate.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	want, err := json.Marshal(issue6298Schema)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the spliced output parameter drifted from the caller's result_schema:\n got %s\nwant %s", got, want)
	}
	if req := toStringSlice(communicate.Parameters["required"]); slices.Contains(req, "output") {
		t.Fatalf("communicate parameters required = %v, want output optional", req)
	}
}

// TestDescribeRejectsInvalidResultSchemaBeforeProfileResolution pins that
// describe validates result_schema before reading profile, environment, or
// provenance state from the parent.
func TestDescribeRejectsInvalidResultSchemaBeforeProfileResolution(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	_, _, err := (delegateRuntime{owner: root}).describe(
		tripwireCtx(t),
		delegateArgs{Task: "invalid schema", ResultSchema: map[string]any{"$ref": "file:///etc/passwd"}},
		"invalid schema",
		"",
		nil,
		subagentModelSelection{},
		nil,
	)
	if !errors.Is(err, llm.ErrExternalSchemaRef) {
		t.Fatalf("describe error = %v, want errors.Is(_, llm.ErrExternalSchemaRef)", err)
	}
}
