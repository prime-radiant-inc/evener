package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/sandbox"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

func registerRepairTool(t *testing.T, def llm.ToolDefinition) *tool.RegisteredTool {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(regTool(def)); err != nil {
		t.Fatal(err)
	}
	return reg.Get(def.Name)
}

func prepareToolArgs(registered *tool.RegisteredTool, callID, args string) toolexec.PrepareResult {
	return prepareNamedCall(llm.ToolCallData{ID: callID, Name: registered.Definition.Name, Arguments: json.RawMessage(args)}, registered)
}

// Models sometimes send the intuitive argument name in place of the
// schema's spelling, with a plain string value. Each case below must fail
// raw validation (unknown property) and pass after the alias rename, so
// toolexec.PrepareToolCall heals the call instead of refusing it.
func TestPrepareToolCall_RenamesIntuitiveArgNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		def        llm.ToolDefinition
		args       string
		canonical  string
		wantDetail string
	}{
		{
			name:       "memory_search query to pattern",
			def:        tool.MemoryDefinition(tool.DefGrep(), "memory_search"),
			args:       `{"scope":"personal","query":"^x$"}`,
			canonical:  "pattern",
			wantDetail: "query→pattern",
		},
		{
			name:       "job_watch job_id to source",
			def:        tool.DefJobWatchNamed([]string{"job.notification"}, "communicate"),
			args:       `{"operation":"create","job_id":"job_1","note":"n"}`,
			canonical:  "source",
			wantDetail: "job_id→source",
		},
		{
			name:       "job_watch target to source",
			def:        tool.DefJobWatchNamed([]string{"job.notification"}, "communicate"),
			args:       `{"operation":"create","target":"job_1"}`,
			canonical:  "source",
			wantDetail: "target→source",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := prepareToolArgs(registerRepairTool(t, tc.def), "alias-"+tc.name, tc.args)
			if res.PrevalErr != "" {
				t.Fatalf("alias call still refused: %s", res.PrevalErr)
			}
			var got map[string]any
			if err := json.Unmarshal(res.Call.Arguments, &got); err != nil {
				t.Fatalf("unmarshal healed args: %v", err)
			}
			if _, ok := got[tc.canonical]; !ok {
				t.Fatalf("healed args missing %q: %v", tc.canonical, got)
			}
			found := false
			for _, c := range res.Changes {
				if c.Kind == repair.ChangeAlias && c.Field == tc.canonical && c.Detail == tc.wantDetail {
					found = true
				}
			}
			if !found {
				t.Fatalf("no ChangeAlias %q (%q) in %+v", tc.canonical, tc.wantDetail, res.Changes)
			}
		})
	}
}

// job_watch declares `source`, and the job_id/target aliases must heal to it
// without overwriting a canonical value the caller already sent: the safe-apply
// rule skips the rename when source is present, and the unknown job_id key
// drops with an unknown-property change instead.
func TestPrepareToolCall_JobWatchCanonicalSourceWins(t *testing.T) {
	t.Parallel()
	def := tool.DefJobWatchNamed([]string{"job.notification"}, "communicate")
	res := prepareToolArgs(registerRepairTool(t, def), "alias-jw-canonical", `{"operation":"create","source":"job_1","job_id":"job_2"}`)
	if res.PrevalErr != "" {
		t.Fatalf("call refused: %s", res.PrevalErr)
	}
	var got map[string]any
	if err := json.Unmarshal(res.Call.Arguments, &got); err != nil {
		t.Fatalf("unmarshal healed args: %v", err)
	}
	if got["source"] != "job_1" {
		t.Fatalf("canonical source overwritten: %v", got)
	}
	if _, ok := got["job_id"]; ok {
		t.Fatalf("unknown job_id key survived: %v", got)
	}
	for _, c := range res.Changes {
		if c.Kind == repair.ChangeAlias && c.Field == "source" {
			t.Fatalf("canonical source renamed anyway: %+v", res.Changes)
		}
	}
}

// job_watch refuses send and the receiver_* keys loudly at the handler —
// they name a receiver the watch derives itself. That refusal must fire
// BEFORE generic repair drops the keys: healing target→source would otherwise
// turn the refused call into a watch that silently delivers to the caller
// instead of the intended observer (the documented sidecar shape).
func TestPrepareToolCall_JobWatchRefusedKeysSurviveHealing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{
			name: "target plus send",
			args: `{"operation":"create","target":"job_1","send":{"to":"dlg_obs"}}`,
			want: "send is not a public argument",
		},
		{
			name: "job_id plus receiver_session_id",
			args: `{"operation":"create","job_id":"job_1","receiver_session_id":"s_1"}`,
			want: "derives its receiver from the watcher session",
		},
		{
			name: "source plus receiver_delegate_id",
			args: `{"operation":"create","source":"job_1","receiver_delegate_id":"dlg_obs"}`,
			want: "derives its receiver from the watcher session",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := tool.DefJobWatchNamed([]string{"job.notification"}, "communicate")
			res := prepareToolArgs(registerRepairTool(t, def), "refused-"+tc.name, tc.args)
			if res.PrevalErr == "" {
				t.Fatalf("call healed into a watch instead of being refused: %+v", res.Changes)
			}
			if !strings.Contains(res.PrevalErr, tc.want) {
				t.Fatalf("refusal does not teach %q: %s", tc.want, res.PrevalErr)
			}
		})
	}
}

// A neutral receiver value is treated as omitted, matching the hub handler's
// reading of send:null and blank receiver_* — the pre-repair refusal must not
// turn those into failures a manager watch create used to accept.
func TestPrepareToolCall_JobWatchNeutralReceiverValuesPass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "null send", args: `{"operation":"create","hub":{"ref":"local:worker","events":["communicate"]},"send":null}`},
		{name: "blank receiver session", args: `{"operation":"create","hub":{"ref":"local:worker","events":["communicate"]},"receiver_session_id":""}`},
		{name: "null receiver delegate", args: `{"operation":"create","hub":{"ref":"local:worker","events":["communicate"]},"receiver_delegate_id":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := hubtool.WatchDefinition(tool.DefJobWatchNamed([]string{"job.notification"}, "communicate"))
			res := prepareToolArgs(registerRepairTool(t, def), "neutral-"+tc.name, tc.args)
			if res.PrevalErr != "" {
				t.Fatalf("neutral receiver value refused: %s", res.PrevalErr)
			}
		})
	}
}

// The job tools name their identifier job_id — the spelling the rest of the
// harness already uses for the concept (transcript refs, watch frames,
// jobstore wire JSON). The old target spelling is a clean break: refused as
// an unknown property with no reverse alias, per the unification ruling.
func TestPrepareToolCall_JobToolsJobIdIsCanonical(t *testing.T) {
	t.Parallel()
	for _, def := range []llm.ToolDefinition{tool.DefJobStatus(), tool.DefJobStop()} {
		registered := registerRepairTool(t, def)
		res := prepareToolArgs(registered, "jid-"+def.Name, `{"job_id":"job_1"}`)
		if res.PrevalErr != "" {
			t.Fatalf("%s: canonical job_id refused: %s", def.Name, res.PrevalErr)
		}
		for _, c := range res.Changes {
			if c.Kind == repair.ChangeAlias {
				t.Fatalf("%s: canonical job_id renamed: %+v", def.Name, res.Changes)
			}
		}
		res2 := prepareToolArgs(registered, "old-"+def.Name, `{"target":"job_1"}`)
		if res2.PrevalErr == "" {
			t.Fatalf("%s: old target spelling must be a clean break, not healed: %+v", def.Name, res2.Changes)
		}
	}
}

// The retired target spelling is refused during preparation for both job
// tools, before generic repair can drop it: a call carrying both target and
// job_id would otherwise run the job_id while the transcript still names the
// old target — a mismatch between what was asked and what ran.
func TestPrepareToolCall_JobToolsRefuseRetiredTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		def  llm.ToolDefinition
		args string
	}{
		{name: "job_status target beside job_id", def: tool.DefJobStatus(), args: `{"target":"job_a","job_id":"job_b"}`},
		{name: "job_stop target alone", def: tool.DefJobStop(), args: `{"target":"job_a"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := prepareToolArgs(registerRepairTool(t, tc.def), "retired-"+tc.name, tc.args)
			if res.PrevalErr == "" {
				t.Fatalf("retired target ran instead of refusing: %+v", res.Changes)
			}
			if !strings.Contains(res.PrevalErr, "uses job_id, not target") {
				t.Fatalf("refusal does not teach the new name: %s", res.PrevalErr)
			}
		})
	}
}

// The content family names its text payload content across tools —
// memory_write's body, notes_agent_set's note, delegate_send's and
// communicate's message all become content. The old spellings are a clean
// break: refused as unknown properties, with no reverse alias.
func TestPrepareToolCall_ContentFamilyCanonical(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		def   llm.ToolDefinition
		valid string
		old   string
	}{
		{
			name:  "memory_write",
			def:   tool.DefMemoryWrite(),
			valid: `{"scope":"personal","file_path":"go.md","when":"w","content":"# Fact"}`,
			old:   `{"scope":"personal","file_path":"go.md","when":"w","body":"# Fact"}`,
		},
		{
			name:  "notes_agent_set",
			def:   tool.DefNotesAgentSet(),
			valid: `{"content":"the note"}`,
			old:   `{"note":"the note"}`,
		},
		{
			name:  "delegate_send",
			def:   tool.DefDelegateSend(),
			valid: `{"to":"dlg_x","content":"hello"}`,
			old:   `{"to":"dlg_x","message":"hello"}`,
		},
		{
			name:  "communicate",
			def:   tool.DefCommunicate(),
			valid: `{"content":"hello"}`,
			old:   `{"message":"hello"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registered := registerRepairTool(t, tc.def)
			res := prepareToolArgs(registered, "cf-"+tc.name, tc.valid)
			if res.PrevalErr != "" {
				t.Fatalf("%s: canonical content refused: %s", tc.name, res.PrevalErr)
			}
			for _, c := range res.Changes {
				if c.Kind == repair.ChangeAlias {
					t.Fatalf("%s: canonical content renamed: %+v", tc.name, res.Changes)
				}
			}
			res2 := prepareToolArgs(registered, "old-"+tc.name, tc.old)
			if res2.PrevalErr == "" {
				t.Fatalf("%s: old spelling must be a clean break, not healed: %+v", tc.name, res2.Changes)
			}
		})
	}
}

// Array-valued arguments can never be healed by a key rename — the renamed
// value still fails the string schema — so the alias table deliberately has
// no entries for the plural names below. Those calls must stay refused with
// the plain missing-required error that names the real field; pin that so
// the entries cannot silently come back as an unhealing "repair" that emits a
// rename notice on a call that still fails.
func TestPrepareToolCall_ArrayValuedPluralArgsAreNotRenamed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		def           llm.ToolDefinition
		args          string
		requiredInErr string
	}{
		{
			name:          "urls_remove ids stays unknown",
			def:           tool.DefUrlsRemove(),
			args:          `{"ids":["u_1","u_2"]}`,
			requiredInErr: "Required arguments: id (string)",
		},
		{
			name:          "grep patterns stays unknown",
			def:           tool.DefGrep(),
			args:          `{"patterns":["^a$","^b$"]}`,
			requiredInErr: "pattern (string)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := prepareToolArgs(registerRepairTool(t, tc.def), "noalias-"+tc.name, tc.args)
			if res.PrevalErr == "" {
				t.Fatalf("array-valued call unexpectedly healed: %+v", res.Changes)
			}
			if !strings.Contains(res.PrevalErr, tc.requiredInErr) {
				t.Fatalf("refusal does not name the required field, alias may have fired: %s", res.PrevalErr)
			}
			for _, c := range res.Changes {
				if c.Kind == repair.ChangeAlias {
					t.Fatalf("array-valued arg renamed: %+v", res.Changes)
				}
			}
		})
	}
}

// tool_search declares `query` as a real parameter, so the query→pattern
// alias must never fire there even though the same key gets renamed on
// memory_search. The trailing `path` forces a repair pass (unknown
// property) so this exercises the skip inside applyAliases, not just the
// happy path where repair never runs.
func TestPrepareToolCall_KeepsRealQueryParamOnToolSearch(t *testing.T) {
	t.Parallel()
	res := prepareToolArgs(registerRepairTool(t, tool.DefToolSearch()), "ts", `{"intent":"Finding job tools","query":"job","path":"x"}`)
	if res.PrevalErr != "" {
		t.Fatalf("tool_search call refused: %s", res.PrevalErr)
	}
	var got map[string]any
	if err := json.Unmarshal(res.Call.Arguments, &got); err != nil {
		t.Fatal(err)
	}
	if got["query"] != "job" {
		t.Fatalf("real query param mangled: %v", got)
	}
	for _, c := range res.Changes {
		if c.Kind == repair.ChangeAlias && c.Field == "pattern" {
			t.Fatalf("query wrongly renamed on tool_search: %+v", res.Changes)
		}
	}
}

func delegateSandboxDefinition() llm.ToolDefinition {
	return tool.DefDelegateWithSandbox([]string{"subagent"}, tool.DelegateSandboxSchema{
		Available:   true,
		Modes:       []string{"off", "read-only", "workspace-write", "restricted"},
		SandboxEnum: []string{"off", "read-only", "read-only+nonet", "workspace-write", "workspace-write+nonet", "restricted", "restricted+nonet", "nonet"},
	})
}

// The delegate sandbox schema now uses a single `sandbox` enum encoding both
// mode and network (e.g. "read-only+nonet") instead of separate `sandbox` +
// `sandbox_net` fields with a oneOf constraint. These tests verify that a
// legacy `sandbox_net` field is refused before validation (it is no longer in
// the schema), and the handler rejects invalid combos like
// "off+nonet" (off applies no network confinement) with a clear error naming
// the `sandbox` field.

// Test: a delegate call with a legacy `sandbox_net` field must NOT be silently
// repaired away — the field no longer exists on the schema, and dropping it
// would launch the delegate with the caller's network request ignored. The
// prevalidation layer refuses it with guidance to use the sandbox enum.
func TestPrepareToolCall_DelegateLegacySandboxNetRefused(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		ID:   "legacy-net",
		Name: "delegate",
		Arguments: json.RawMessage(`{"prompt":"ping","agent_type":"subagent","isolation":"worktree",` +
			`"sandbox":"off","sandbox_net":true,"reasoning_effort":"low","delegation_allowance":0}`),
	}
	res := prepareNamedCall(call, registerRepairTool(t, delegateSandboxDefinition()))
	// sandbox_net is not a parameter on this surface: it must be refused with
	// enum guidance, not silently dropped by repair.
	if res.PrevalErr == "" {
		t.Fatal("expected sandbox_net to be refused at prevalidation, got none")
	}
	for _, want := range []string{"sandbox_net is not a parameter", "sandbox=\"read-only+nonet\""} {
		if !strings.Contains(res.PrevalErr, want) {
			t.Fatalf("refusal must mention %q, got: %q", want, res.PrevalErr)
		}
	}
}

// Test: the schema has no oneOf constraint — sandbox_net is not a property.
func TestDelegateSandboxSchemaNoOneOfOrSandboxNet(t *testing.T) {
	t.Parallel()
	def := delegateSandboxDefinition()
	params := def.Parameters
	if _, hasOneOf := params["oneOf"]; hasOneOf {
		t.Fatal("schema still has a oneOf constraint")
	}
	props := params["properties"].(map[string]any)
	if _, hasNet := props["sandbox_net"]; hasNet {
		t.Fatal("schema still has sandbox_net property")
	}
	sandboxProp, ok := props["sandbox"].(map[string]any)
	if !ok {
		t.Fatal("schema missing sandbox property")
	}
	enum, ok := sandboxProp["enum"].([]string)
	if !ok {
		t.Fatal("sandbox property missing enum")
	}
	// Verify combined enum values are present.
	for _, want := range []string{"off", "read-only", "read-only+nonet", "nonet"} {
		if !slices.Contains(enum, want) {
			t.Fatalf("sandbox enum missing %q: %v", want, enum)
		}
	}
}

func TestExecTool_DelegateRejectsUnsupportedWaitWithoutStarting(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.stateDir = t.TempDir()

	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "max_wait_ms", args: `{"prompt":"must not start","max_wait_ms":1000}`},
		{name: "block", args: `{"prompt":"must not start","block":true}`},
		{name: "block_timeout_ms", args: `{"prompt":"must not start","block_timeout_ms":1000}`},
		{name: "background", args: `{"prompt":"must not start","background":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(s.delegateController.Snapshot().rows)
			res := s.execTool(context.Background(), llm.ToolCallData{
				ID:        "delegate-unsupported-" + tc.name,
				Name:      "delegate",
				Arguments: json.RawMessage(tc.args),
			}, "")
			if !res.IsError {
				t.Fatalf("delegate with unsupported %s succeeded: %s", tc.name, res.FullOutput)
			}
			if !strings.Contains(res.FullOutput, tc.name) {
				t.Fatalf("delegate error omitted unsupported parameter %s: %s", tc.name, res.FullOutput)
			}
			if got := len(s.delegateController.Snapshot().rows); got != before {
				t.Fatalf("invalid delegate call started %d delegate(s), want none", got-before)
			}
		})
	}
}

// Test: the handler rejects sandbox="off+nonet" (off has no network
// confinement) with a clear error naming the sandbox field.
func TestExecTool_DelegateOffPlusNonetRejectedByHandler(t *testing.T) {
	t.Parallel()
	s := sbxDelegateSession(t, sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true})
	if err := registerDelegateTool(s.reg, s); err != nil {
		t.Fatalf("register delegate tool: %v", err)
	}
	res := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "off-nonet",
		Name:      "delegate",
		Arguments: json.RawMessage(`{"prompt":"ping","sandbox":"off+nonet"}`),
	}, "")
	if !res.IsError {
		t.Fatalf("expected error for off+nonet (off has no network confinement), got: %s", res.FullOutput)
	}
	if strings.Contains(res.FullOutput, "Required arguments: task") {
		t.Fatalf("error misattributes failure to missing 'task': %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "sandbox") {
		t.Fatalf("error does not name the sandbox field: %s", res.FullOutput)
	}
}

func prepareTaskListCall(t *testing.T, call llm.ToolCallData) toolexec.PrepareResult {
	t.Helper()
	return prepareNamedCall(call, registerRepairTool(t, tool.DefTaskList(nil)))
}

func newTaskListSession(t *testing.T, storeName string) *Session {
	t.Helper()
	s := newSession(t)
	s.stateDir = t.TempDir()
	registerTaskTools(s.reg, &toolDeps{
		emit:           func(events.EventData) {},
		steer:          func(string, string) error { return nil },
		resultToolName: func() string { return "communicate" },
		taskGuard: taskGuard{
			getOrCreateTaskStore: func() *taskpkg.TaskStore {
				return taskpkg.NewTaskStore(t.TempDir(), storeName)
			},
			markUsed: func() {},
		},
	})
	return s
}

// The issue #626 failure family (update entries sent under the append
// branch's "tasks" array, observed 17 times in a live session) is now
// structurally unrepresentable: task_list has no action enum and no
// tasks/updates arrays, so the old malformed shape cannot be formed. These
// tests replace the #626 regression tests: they pin that the REMAINING
// wrong-shape failure modes — old action-shaped calls and update entries in
// the add array — fail with errors the repair layer can explain against the
// new schema, through the real prevalidation seam.
func TestPrepareToolCall_OldTaskListActionShapeRejected(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		ID:   "old-shape",
		Name: "task_list",
		// The retired action key, exactly as an old session (or a model that
		// learned the pre-rework contract) would send it.
		Arguments: json.RawMessage(`{"action":"update","updates":[{"id":1,"status":"done"}]}`),
	}
	res := prepareTaskListCall(t, call)
	if res.PrevalErr == "" {
		t.Fatalf("expected prevalidation failure for action-shaped call, got none (changes: %v)", res.Changes)
	}
	if !strings.Contains(res.PrevalErr, "action") {
		t.Fatalf("error must name the retired action argument: %q", res.PrevalErr)
	}
}

// An update entry misfiled into the add array must fail validation with an
// error that names the add item's requirements — the same explainability the
// #626 fix established, carried to the new schema.
func TestPrepareToolCall_UpdateEntryInAddArrayExplains(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		ID:   "misfiled",
		Name: "task_list",
		// An update-shaped entry (id + status) inside add, where the schema
		// demands type/description/prompt.
		Arguments: json.RawMessage(`{"add":[{"id":1,"status":"in_progress"}]}`),
	}
	res := prepareTaskListCall(t, call)
	if res.PrevalErr == "" {
		t.Fatalf("expected prevalidation failure for update entry in add, got none (changes: %v)", res.Changes)
	}
	if !strings.Contains(res.PrevalErr, "add") || !strings.Contains(res.PrevalErr, "description") {
		t.Fatalf("error must name the add item requirements: %q", res.PrevalErr)
	}
}

// The same misfiled-entry call through execTool must surface the targeted
// task-list diagnostic before generic schema repair can discard its fields.
func TestExecTool_TaskListMisfiledEntrySurfacesTargetedPrevalidation(t *testing.T) {
	t.Parallel()
	s := newTaskListSession(t, "misfiled")
	res := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "misfiled-exec",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"add":[{"id":1,"status":"in_progress"}]}`),
	}, "")
	if !res.IsError {
		t.Fatalf("expected error for update-shaped entry in add, got: %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "add entry 0") || !strings.Contains(res.FullOutput, "id") || !strings.Contains(res.FullOutput, "status") {
		t.Fatalf("model-visible error must name the misfiled add fields: %s", res.FullOutput)
	}
}

func TestExecTool_TaskListBriefSurfacesTargetedPrevalidation(t *testing.T) {
	t.Parallel()
	s := newTaskListSession(t, "brief-prevalidation")
	res := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "brief-exec",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"add":[{"type":"implement","description":"write test","prompt":"write test","brief":"wrong field"}]}`),
	}, "")
	if !res.IsError {
		t.Fatalf("expected targeted brief validation error, got: %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "brief") || !strings.Contains(res.FullOutput, "required field named") || !strings.Contains(res.FullOutput, "description") {
		t.Fatalf("model-visible error = %q, want targeted brief guidance", res.FullOutput)
	}
}
