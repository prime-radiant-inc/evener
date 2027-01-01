package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/llm"
)

func TestDelegatePermanentStartFailure(t *testing.T) {
	t.Parallel()
	// With an error, the packet message is the error text.
	finish := delegatePermanentStartFailure(errors.New("boom"), "construction_failed")
	if finish.outcome != delegatestore.OutcomeFailed || finish.disposition != delegatestore.DispositionTerminalError || finish.reason != "construction_failed" {
		t.Fatalf("finish = %+v", finish)
	}
	if finish.packet == nil || finish.packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("packet = %+v", finish.packet)
	}
	var msg string
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if msg != "boom" {
		t.Fatalf("packet message = %q, want boom", msg)
	}
	// Nil error uses default message.
	finish = delegatePermanentStartFailure(nil, "construction_failed")
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if msg != "delegate start failed" {
		t.Fatalf("packet message = %q, want default", msg)
	}
	// Long error is truncated to 512 bytes.
	longErr := errors.New(strings.Repeat("x", 600))
	finish = delegatePermanentStartFailure(longErr, "construction_failed")
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if len(msg) > 512 {
		t.Fatalf("message len = %d, want <= 512", len(msg))
	}
	// A multibyte error crossing the byte cap keeps whole runes and its
	// retained prefix through the persisted JSON round-trip.
	prefix := strings.Repeat("a", 511)
	finish = delegatePermanentStartFailure(errors.New(prefix+"é"), "construction_failed")
	if !utf8.Valid(finish.packet.Message) {
		t.Fatalf("packet message JSON is not valid UTF-8: %q", finish.packet.Message)
	}
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(msg) || msg != prefix {
		t.Fatalf("packet message len = %d, valid = %v, want retained prefix len = %d", len(msg), utf8.ValidString(msg), len(prefix))
	}
	// An exactly 512-byte message is kept whole without truncation.
	exact := strings.Repeat("a", 509) + "世"
	finish = delegatePermanentStartFailure(errors.New(exact), "construction_failed")
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatal(err)
	}
	if msg != exact {
		t.Fatalf("exact-fit packet message = %d bytes, want %d bytes unchanged", len(msg), len(exact))
	}
}

// TestCovDelegatePermanentStartFailurePacket pins the direct packet-construction
// contract used by committed delegate start failure paths.
func TestCovDelegatePermanentStartFailurePacket(t *testing.T) {
	t.Parallel()
	finish := delegatePermanentStartFailure(nil, "test_reason")
	if finish.outcome != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v, want %v", finish.outcome, delegatestore.OutcomeFailed)
	}
	if finish.reason != "test_reason" {
		t.Fatalf("reason = %q, want test_reason", finish.reason)
	}
	if finish.packet == nil || finish.packet.Kind != delegatestore.PacketTerminalError {
		t.Fatal("packet should be TerminalError")
	}

	// With error.
	finish = delegatePermanentStartFailure(errors.New("boom"), "construction_failed")
	if finish.reason != "construction_failed" {
		t.Fatalf("reason = %q", finish.reason)
	}
	// Verify message is the error text.
	var msg string
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal message: %v", err)
	}
	if msg != "boom" {
		t.Fatalf("message = %q, want boom", msg)
	}

	// Long error gets truncated.
	longErr := strings.Repeat("x", 600)
	finish = delegatePermanentStartFailure(errors.New(longErr), "too_long")
	if err := json.Unmarshal(finish.packet.Message, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg != strings.Repeat("x", 512) {
		t.Fatalf("truncated message = %q, want exactly 512 x characters", msg)
	}
}

func TestDelegateResult(t *testing.T) {
	t.Parallel()
	descriptor := delegatestore.Descriptor{
		ChildSessionID:    "child",
		TranscriptRef:     "local:child",
		ResolvedModel:     "gpt-5.2",
		ResolvedProfileID: "openai",
	}
	committed := delegateUpdatePlan{rows: []delegateSnapshot{
		{id: "dlg_1", lifecycle: delegateLifecycleIdle, resumable: true},
	}}
	result := startedDelegateResult(descriptor, "dlg_1", committed, delegateMutationPlans{}, nil)
	if result.DelegateID != "dlg_1" || result.ChildSessionID != "child" || result.Type != jobstore.DelegateResourceType {
		t.Fatalf("result = %+v", result)
	}
	if result.Status != "idle" {
		t.Errorf("status = %q, want idle for idle lifecycle", result.Status)
	}
	if result.Resumable == nil || !*result.Resumable {
		t.Errorf("resumable = %v, want true", result.Resumable)
	}
	if result.Model != "openai/gpt-5.2" {
		t.Errorf("model = %q", result.Model)
	}
	if result.TranscriptRef != "local:child" {
		t.Errorf("transcriptRef = %q", result.TranscriptRef)
	}
	// With a last outcome, Reason is populated.
	outcome := &delegatestore.Outcome{Status: delegatestore.OutcomeFailed, Reason: "timeout"}
	committedWithOutcome := delegateUpdatePlan{rows: []delegateSnapshot{
		{id: "dlg_1", lifecycle: delegateLifecycleIdle, lastOutcome: outcome},
	}}
	result2 := startedDelegateResult(descriptor, "dlg_1", committedWithOutcome, delegateMutationPlans{}, errors.New("err"))
	if result2.Reason != "timeout" {
		t.Errorf("reason = %q, want timeout", result2.Reason)
	}
	if result2.Err == nil {
		t.Error("err should be propagated")
	}
	// Sandbox descriptor produces a sandbox report.
	network := false
	descriptorWithSandbox := descriptor
	descriptorWithSandbox.Sandbox = &delegatestore.SandboxSnapshot{Mode: "off", Network: &network}
	result3 := startedDelegateResult(descriptorWithSandbox, "dlg_1", committed, delegateMutationPlans{}, nil)
	if result3.Sandbox == nil || result3.Sandbox.Mode != "off" || result3.Sandbox.Network {
		t.Fatalf("sandbox = %+v", result3.Sandbox)
	}
	// Sandbox with nil network defaults to true.
	descriptorWithSandbox2 := descriptor
	descriptorWithSandbox2.Sandbox = &delegatestore.SandboxSnapshot{Mode: "workspace-write"}
	result4 := startedDelegateResult(descriptorWithSandbox2, "dlg_1", committed, delegateMutationPlans{}, nil)
	if result4.Sandbox == nil || !result4.Sandbox.Network {
		t.Fatalf("sandbox = %+v, want network=true default", result4.Sandbox)
	}
	// Empty lifecycle maps to StatusRunning.
	emptyCommitted := delegateUpdatePlan{}
	result5 := startedDelegateResult(descriptor, "dlg_1", emptyCommitted, delegateMutationPlans{}, nil)
	if result5.Status != jobstore.StatusRunning {
		t.Errorf("status = %q, want running for empty snapshot", result5.Status)
	}
	// Plan updates override committed rows when the result is built.
	committedRunning := delegateUpdatePlan{rows: []delegateSnapshot{
		{id: "dlg_1", lifecycle: delegateLifecycleRunning, resumable: false},
	}}
	plans := delegateMutationPlans{updates: []delegateUpdatePlan{{rows: []delegateSnapshot{{
		id:          "dlg_1",
		lifecycle:   delegateLifecycleIdle,
		resumable:   true,
		lastOutcome: &delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, Reason: "reported_result"},
	}}}}}
	fromPlans := startedDelegateResult(descriptor, "dlg_1", committedRunning, plans, nil)
	if fromPlans.Status != jobstore.Status(delegateLifecycleIdle) ||
		fromPlans.Resumable == nil || !*fromPlans.Resumable ||
		fromPlans.Reason != "reported_result" ||
		!fromPlans.RunningInBackground ||
		fromPlans.Sandbox != nil {
		t.Errorf("result from plan update = %+v", fromPlans)
	}
	// The error is returned as the exact object passed in.
	wantErr := errors.New("fail")
	if got := startedDelegateResult(descriptor, "dlg_1", committed, delegateMutationPlans{}, wantErr); !reflect.ValueOf(got.Err).Equal(reflect.ValueOf(wantErr)) {
		t.Errorf("err = %v, want the exact input object %v", got.Err, wantErr)
	}
}

func TestLatestDelegateMutationSnapshot(t *testing.T) {
	t.Parallel()
	// Finds the matching delegate ID in committed rows.
	committed := delegateUpdatePlan{rows: []delegateSnapshot{
		{id: "dlg_other"},
		{id: "dlg_1", lifecycle: delegateLifecycleRunning},
	}}
	got := latestDelegateMutationSnapshot("dlg_1", committed, delegateMutationPlans{})
	if got.id != "dlg_1" || got.lifecycle != delegateLifecycleRunning {
		t.Fatalf("snapshot = %+v", got)
	}
	// Falls back to last committed row when ID not found.
	got = latestDelegateMutationSnapshot("dlg_missing", committed, delegateMutationPlans{})
	if got.id != "dlg_1" {
		t.Fatalf("fallback snapshot = %+v, want last row", got)
	}
	// Plans updates override committed.
	plans := delegateMutationPlans{
		updates: []delegateUpdatePlan{{rows: []delegateSnapshot{{id: "dlg_1", lifecycle: delegateLifecycleIdle}}}},
	}
	got = latestDelegateMutationSnapshot("dlg_1", committed, plans)
	if got.lifecycle != delegateLifecycleIdle {
		t.Fatalf("snapshot from plans = %+v, want idle", got)
	}
	// Empty everything returns zero.
	got = latestDelegateMutationSnapshot("dlg_1", delegateUpdatePlan{}, delegateMutationPlans{})
	if got.id != "" {
		t.Fatalf("snapshot = %+v, want zero", got)
	}
}

func TestDelegateInputWasPreseeded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// No preseeded input in context.
	if delegateInputWasPreseeded(ctx, "s1", "hello") {
		t.Error("empty context should not have preseeded input")
	}
	// With preseeded input matching.
	ctxWithInput := context.WithValue(ctx, delegatePreseededInputContextKey{}, delegatePreseededInput{sessionID: "s1", input: "hello"})
	if !delegateInputWasPreseeded(ctxWithInput, "s1", "hello") {
		t.Error("matching preseeded input should return true")
	}
	// Non-matching session.
	if delegateInputWasPreseeded(ctxWithInput, "s2", "hello") {
		t.Error("non-matching session should return false")
	}
	// Non-matching input.
	if delegateInputWasPreseeded(ctxWithInput, "s1", "world") {
		t.Error("non-matching input should return false")
	}
}

func TestDelegateRole(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "", 1)
	// Custom agent with system prompt takes priority.
	agent := &plugin.Agent{Name: "custom", SystemPrompt: "custom instructions"}
	selection := subagentModelSelection{agent: agent}
	name, prompt := delegateRole(selection, false, s)
	if name != "custom" || prompt != "custom instructions" {
		t.Fatalf("name=%q prompt=%q, want custom agent", name, prompt)
	}
	// No agent but child can delegate -> delegating instructions.
	name, prompt = delegateRole(subagentModelSelection{}, true, s)
	if name != "subagent" || prompt != defaultDelegatingSubagentInstructions {
		t.Fatalf("name=%q prompt=%q, want delegating subagent", name, prompt)
	}
	// No agent, no delegation, with pluginAgents["subagent"] entry -> plugin's
	// system prompt (the test session registers a "subagent" plugin agent).
	name, prompt = delegateRole(subagentModelSelection{}, false, s)
	if name != "subagent" {
		t.Fatalf("name=%q, want subagent", name)
	}
	if prompt == defaultSubagentInstructions {
		t.Error("prompt should be the plugin agent's instructions, not the default")
	}
	if prompt == "" {
		t.Error("prompt should not be empty")
	}
	// Agent with empty system prompt falls through.
	emptyAgent := &plugin.Agent{Name: "empty", SystemPrompt: "  "}
	selection = subagentModelSelection{agent: emptyAgent}
	name, _ = delegateRole(selection, false, s)
	if name == "empty" {
		t.Fatalf("name=%q, should fall through empty-prompt agent", name)
	}
}

// TestRolePreload_OperationIdentitySaveFailureFailsSpawn pins the fail-soft
// boundary for role preloads. A real skill-RESOLUTION failure stays fail-soft —
// the delegate runs without that preload — but a failure to PERSIST the
// operation identity must fail the spawn: continuing there starts the delegate
// silently without the preloads its role configured, which is a different fact
// from "that skill is not available".
func TestRolePreload_OperationIdentitySaveFailureFailsSpawn(t *testing.T) {
	root := t.TempDir()
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\nBODY_role_preload")
	stateDir := t.TempDir()
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))
	repair := breakSessionMetaPath(t, s)
	defer repair()

	selection := subagentModelSelection{agent: &plugin.Agent{Name: "probe", Skills: []string{"opaque"}}}
	_, err := s.prepareSubagentRunFromSelection(
		context.Background(), "preload task", root, 0, "probe", "", nil, nil, selection, nil, nil,
	)
	if err == nil {
		t.Fatal("a failed skill operation identity save must fail the spawn, not start a delegate without its configured preloads")
	}
	if !strings.Contains(err.Error(), "skill operation identity") {
		t.Fatalf("error = %v, want the operation-identity persistence failure", err)
	}
}

// TestRolePreload_OperationIdentitySaveFailureFailsDescribe pins the same
// boundary on the committed-descriptor path.
func TestRolePreload_OperationIdentitySaveFailureFailsDescribe(t *testing.T) {
	root := t.TempDir()
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\nBODY_role_describe")
	stateDir := t.TempDir()
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))
	repair := breakSessionMetaPath(t, s)
	defer repair()

	runtime := delegateRuntime{owner: s}
	selection := subagentModelSelection{agent: &plugin.Agent{Name: "probe", Skills: []string{"opaque"}}}
	_, _, err := runtime.describe(context.Background(), delegateArgs{}, "preload brief", "", nil, selection, nil)
	if err == nil {
		t.Fatal("a failed skill operation identity save must fail the descriptor, not commit one without its configured preloads")
	}
	if !strings.Contains(err.Error(), "skill operation identity") {
		t.Fatalf("error = %v, want the operation-identity persistence failure", err)
	}
}

// TestW3Init_DelegateCreate_ChildSessionError covers the arm where building
// the child Session fails: the injected child-client factory yields a nil client,
// so NewSession rejects it.
func TestW3Init_DelegateCreate_ChildSessionError(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         t.TempDir(),
		testOnly:         testConfig{childClientFactory: func() *llm.Client { return nil }},
	}
	s := newSession(t, withConfig(cfg))

	result := s.createDelegate(context.Background(), delegateArgs{Task: "task", DelegationAllowance: new(0)})
	if result.Err == nil {
		t.Fatalf("createDelegate succeeded with a nil child client: %+v", result)
	}
}

// TestW3Init_DelegateCreate_SkillResolveSkipped covers the arm where a named
// agent references a skill that cannot be resolved: the unresolved skill is
// skipped and the spawn still prepares.
func TestW3Init_DelegateCreate_SkillResolveSkipped(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.pluginAgents["w3agent"] = plugin.Agent{
		Name:         "w3agent",
		PluginName:   "test",
		SystemPrompt: "you are a w3 test agent",
		Skills:       []string{"w3-nonexistent-skill"},
	}

	prepared := prepareStableChild(t, s, delegateArgs{Task: "task", AgentType: "w3agent"})
	if prepared == nil || prepared.sub == nil || prepared.sub.sess == nil {
		t.Fatal("expected a prepared subagent run")
	}
	if len(prepared.frozenSkillNames) != 0 {
		t.Fatalf("frozenSkillNames = %v, want none (unresolved skill skipped)", prepared.frozenSkillNames)
	}
	prepared.sub.sess.Close()
}

// TestCovDecodeDelegateArgs covers decodeDelegateArgs error paths.
func TestCovDecodeDelegateArgs(t *testing.T) {
	t.Parallel()
	// sandbox_net non-bool.
	_, err := decodeDelegateArgs(map[string]any{"prompt": "p", "sandbox_net": "yes"})
	if err == nil || !strings.Contains(err.Error(), "sandbox_net must be a JSON boolean") {
		t.Fatalf("expected sandbox_net error, got %v", err)
	}

	// Negative delegation_allowance.
	_, err = decodeDelegateArgs(map[string]any{"prompt": "p", "delegation_allowance": -1})
	if err == nil || !strings.Contains(err.Error(), "delegation_allowance must be non-negative") {
		t.Fatalf("expected delegation_allowance error, got %v", err)
	}

	// Valid args.
	args, err := decodeDelegateArgs(map[string]any{
		"prompt":               "do stuff",
		"agent_type":           "coder",
		"model":                "gpt-5",
		"reasoning_effort":     "high",
		"watch_parent":         true,
		"isolation":            "worktree",
		"sandbox":              "off",
		"sandbox_net":          true,
		"delegation_allowance": 3,
		"result_schema":        map[string]any{"type": "object"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if args.Task != "do stuff" || args.AgentType != "coder" || args.Model != "gpt-5" ||
		args.ReasoningEffort != "high" || !args.WatchParent || args.Isolation != "worktree" ||
		args.Sandbox != "off" || args.SandboxNet == nil || !*args.SandboxNet ||
		args.DelegationAllowance == nil || *args.DelegationAllowance != 3 || args.ResultSchema == nil {
		t.Fatalf("args = %+v", args)
	}

	// sandbox_net = false explicitly.
	args, err = decodeDelegateArgs(map[string]any{"prompt": "p", "sandbox_net": false})
	if err != nil || args.SandboxNet == nil || *args.SandboxNet {
		t.Fatalf("sandbox_net=false: args=%+v, err=%v", args, err)
	}

	// sandbox_net omitted → nil (inherit).
	args, err = decodeDelegateArgs(map[string]any{"prompt": "p"})
	if err != nil || args.SandboxNet != nil {
		t.Fatalf("sandbox_net omitted: args=%+v, err=%v", args, err)
	}

	// delegation_allowance = 0 → an explicit leaf, distinct from absent.
	args, err = decodeDelegateArgs(map[string]any{"prompt": "p", "delegation_allowance": 0})
	if err != nil || args.DelegationAllowance == nil || *args.DelegationAllowance != 0 {
		t.Fatalf("delegation_allowance=0: args=%+v, err=%v", args, err)
	}
}
