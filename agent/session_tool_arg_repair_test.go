package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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

func prepareRepairCall(t *testing.T, def llm.ToolDefinition, callID, args string) toolexec.PrepareResult {
	t.Helper()
	return prepareToolArgs(registerRepairTool(t, def), callID, args)
}

func jobWatchDefinition() llm.ToolDefinition {
	return tool.DefJobWatchNamed([]string{"job.notification"}, "communicate")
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
			def:        jobWatchDefinition(),
			args:       `{"operation":"create","job_id":"job_1","note":"n"}`,
			canonical:  "source",
			wantDetail: "job_id→source",
		},
		{
			name:       "job_watch target to source",
			def:        jobWatchDefinition(),
			args:       `{"operation":"create","target":"job_1"}`,
			canonical:  "source",
			wantDetail: "target→source",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := prepareRepairCall(t, tc.def, "alias-"+tc.name, tc.args)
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
	def := jobWatchDefinition()
	res := prepareRepairCall(t, def, "alias-jw-canonical", `{"operation":"create","source":"job_1","job_id":"job_2"}`)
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
			def := jobWatchDefinition()
			res := prepareRepairCall(t, def, "refused-"+tc.name, tc.args)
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
			def := hubtool.WatchDefinition(jobWatchDefinition())
			res := prepareRepairCall(t, def, "neutral-"+tc.name, tc.args)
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
			res := prepareRepairCall(t, tc.def, "retired-"+tc.name, tc.args)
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
			res := prepareRepairCall(t, tc.def, "noalias-"+tc.name, tc.args)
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
	res := prepareRepairCall(t, tool.DefToolSearch(), "ts", `{"intent":"Finding job tools","query":"job","path":"x"}`)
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
	const args = `{"prompt":"ping","agent_type":"subagent","isolation":"worktree",` +
		`"sandbox":"off","sandbox_net":true,"reasoning_effort":"low","delegation_allowance":0}`
	res := prepareRepairCall(t, delegateSandboxDefinition(), "legacy-net", args)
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

// widgetSchema is a custom tool schema with additionalProperties:false so a
// model call using the "path" alias (instead of the declared "file_path")
// fails schema validation and must go through repair before it can execute.
func widgetSchema() map[string]any {
	return widgetCallSchema(map[string]any{
		"file_path": map[string]any{"type": "string"},
	}, "file_path")
}

func widgetCallSchema(properties map[string]any, required ...string) map[string]any {
	req := make([]any, len(required))
	for i, field := range required {
		req[i] = field
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           properties,
		"required":             req,
	}
}

func widgetCall(id, args string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: "widget", Arguments: json.RawMessage(args)}
}

// drainRepairedEvents collects EventToolCallRepaired payloads from a session's
// event stream until it closes (i.e. after sess.Close()).
func drainRepairedEvents(sess *Session) <-chan []events.ToolCallRepairedData {
	out := make(chan []events.ToolCallRepairedData, 1)
	go func() {
		var repaired []events.ToolCallRepairedData
		for ev := range sess.Events() {
			if d, ok := ev.Data.(events.ToolCallRepairedData); ok {
				repaired = append(repaired, d)
			}
		}
		out <- repaired
	}()
	return out
}

// execWidgetCallForEvents registers a widget tool with params, runs call while
// draining the session's event stream, and returns the result and ToolCallStart
// payloads emitted before Close.
func execWidgetCallForEvents(t *testing.T, params map[string]any, call llm.ToolCallData) (tool.ExecResult, []events.ToolCallStartData) {
	t.Helper()
	s := newSession(t)
	s.stateDir = t.TempDir()
	s.registerTool("widget", "does a thing", params, func(ctx context.Context, args any) (any, error) {
		return "ok", nil
	})
	collect := drainEvents(s)
	res := s.execTool(context.Background(), call, "")
	s.Close()
	var starts []events.ToolCallStartData
	for _, ev := range collect() {
		if d, ok := ev.Data.(events.ToolCallStartData); ok {
			starts = append(starts, d)
		}
	}
	return res, starts
}

// TestExecTool_RepairableMalformedArgsPreserveOriginalInEvents proves that when
// toolexec.PrepareToolCall repairs malformed (but repairable) tool arguments, the live
// tool-call events carry the model's ORIGINAL argument bytes, not the repaired
// form -- so live display matches reload (SentArguments). The Description (intent)
// must also be empty for invalid-JSON originals, matching reload which skips
// intent extraction when RawArguments is set.
func TestExecTool_RepairableMalformedArgsPreserveOriginalInEvents(t *testing.T) {
	t.Parallel()
	const originalArgs = `{file_path: "/x", intent: "editing"}` // bare keys -- repairable
	res, starts := execWidgetCallForEvents(t, widgetCallSchema(map[string]any{
		"file_path": map[string]any{"type": "string"},
		"intent":    map[string]any{"type": "string"},
	}, "file_path"), widgetCall("call_repairable", originalArgs))
	if res.IsError {
		t.Fatalf("execTool failed: %s", res.FullOutput)
	}
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	if starts[0].ArgumentsJSON != originalArgs {
		t.Fatalf("ArgumentsJSON = %q, want original %q (live must match reload SentArguments)", starts[0].ArgumentsJSON, originalArgs)
	}
	if starts[0].Description != "" {
		t.Fatalf("Description = %q, want empty for invalid-JSON-original call (reload skips intent when RawArguments is set)", starts[0].Description)
	}
}

// TestExecTool_InvalidJSONWithValidLeadingMemberHidesIntent is a regression
// guard for finding A direction 1: invalid JSON with a valid leading member (a
// missing comma after "intent"). Go's json.Unmarshal discards the map on any
// syntax error (no partial population), so live does NOT show intent today --
// which already agrees with reload (RawArguments is set, intent skipped). The
// json.Valid gate the fix adds preserves this: it skips the unmarshal of
// known-invalid bytes entirely, keeping the two paths semantically identical.
func TestExecTool_InvalidJSONWithValidLeadingMemberHidesIntent(t *testing.T) {
	// Missing comma between members: {"intent":"foo" "bar":"baz"}.
	// json.Unmarshal stores "intent" then errors at the missing separator.
	const originalArgs = `{"intent":"foo" "bar":"baz"}`
	_, starts := execWidgetCallForEvents(t, widgetCallSchema(map[string]any{
		"intent": map[string]any{"type": "string"},
		"bar":    map[string]any{"type": "string"},
	}, "intent"), widgetCall("call_invalid_leading", originalArgs))
	// The call is correctly rejected (invalid JSON is not repairable), but
	// execTool still emits a ToolCallStart event before the PrevalErr dispatch.
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	// Reload keys intent off RawArguments != "" (set only when !json.Valid).
	// These bytes are not valid JSON, so RawArguments is set on the durable
	// record and reload shows NO intent. The live path must agree: a partial
	// unmarshal that happens to populate "intent" before the syntax error
	// must NOT surface it.
	if starts[0].Description != "" {
		t.Fatalf("Description = %q, want empty: invalid-JSON original must not show intent (reload shows none when RawArguments is set)", starts[0].Description)
	}
}

// TestExecTool_OversizedValidJSONSuppressesIntent proves finding 4: oversized
// VALID JSON is rejected by ValidateRawArguments (byte length), so the live path
// suppresses intent (Description=""). The reload side now applies the same
// size gate via tool.ValidateRawArguments in the projection (see
// TestProjectTurn_OversizedValidJSONSuppressesIntent) and in the markdown
// rendering (see TestRenderMarkdown_OversizedValidJSONSuppressesIntent), so
// both paths suppress intent consistently. This test pins the live safety
// suppression (no intent) that the fix preserves.
func TestExecTool_OversizedValidJSONSuppressesIntent(t *testing.T) {
	t.Parallel()
	// Valid JSON object but over the 2 MiB MaxToolArgumentBytes limit.
	large := strings.Repeat("x", 2*1024*1024+10)
	originalArgs := `{"intent":"a","bar":"` + large + `"}`
	res, starts := execWidgetCallForEvents(t, widgetCallSchema(map[string]any{
		"intent": map[string]any{"type": "string"},
		"bar":    map[string]any{"type": "string"},
	}, "intent"), widgetCall("call_oversized", originalArgs))
	// Oversized bytes are rejected pre-validation; execTool returns an error result.
	if !res.IsError {
		t.Fatalf("expected oversized args to be rejected, got success: %s", res.FullOutput)
	}
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	// Live suppresses intent for rejected bytes (RawArgumentsRejected). The
	// finding notes reload diverges (RawArguments == "" for oversized valid
	// JSON, so reload shows intent). This assertion pins the live suppression
	// the fix must preserve.
	if starts[0].Description != "" {
		t.Fatalf("Description = %q, want empty: RawArgumentsRejected must suppress intent", starts[0].Description)
	}
}

// TestExecTool_ValidNoncanonicalArgsCanonicalizeLikeTranscript proves finding B:
// VALID but noncanonical arguments (extra whitespace, HTML-sensitive chars in a
// string value) must render the same live as reload. The transcript persistence
// path compacts and HTML-escapes valid JSON (json.Marshal of json.RawMessage),
// so the live ArgumentsJSON must too -- emitting raw original bytes diverges.
func TestExecTool_ValidNoncanonicalArgsCanonicalizeLikeTranscript(t *testing.T) {
	t.Parallel()
	// Valid JSON with extra whitespace and HTML-sensitive chars: < > &.
	const originalArgs = `{  "intent" : "b<c & d" , "x" : 1  }`
	// The canonical form is compact + HTML-escaped. Hard-coded (not computed
	// via json.Marshal) so the test is independent of the same function the
	// production code uses — a no-op json.Marshal would not hide behind the
	// expected value matching itself.
	const wantCanonical = `{"intent":"b\u003cc \u0026 d","x":1}`
	if wantCanonical == originalArgs {
		t.Fatalf("fixture is already canonical; test cannot prove non-trivial canonicalization")
	}
	res, starts := execWidgetCallForEvents(t, widgetCallSchema(map[string]any{
		"intent": map[string]any{"type": "string"},
		"x":      map[string]any{"type": "number"},
	}, "intent"), widgetCall("call_noncanonical", originalArgs))
	if res.IsError {
		t.Fatalf("execTool failed: %s", res.FullOutput)
	}
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	if starts[0].ArgumentsJSON != wantCanonical {
		t.Fatalf("ArgumentsJSON = %q\nwant canonical (matches reload transcript): %q", starts[0].ArgumentsJSON, wantCanonical)
	}
}

// aliasedWidgetRepairTurn runs one ProcessInput round whose fake model calls a
// custom widget with the aliased "path" argument and then communicates; it
// returns the repaired-event payloads emitted before Close.
func aliasedWidgetRepairTurn(t *testing.T, configure func(*Session), onCall func(any)) []events.ToolCallRepairedData {
	t.Helper()
	aliasedCall := widgetCall("call1", `{"path":"/x"}`)
	comm := communicateCall("c1", "done")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(aliasedCall) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(comm) })
	sess := newSession(t, withAdapter(f))

	sess.registerTool("widget", "does a thing", widgetSchema(), func(ctx context.Context, args any) (any, error) {
		if onCall != nil {
			onCall(args)
		}
		return "done", nil
	})
	if configure != nil {
		configure(sess)
	}

	repairedCh := drainRepairedEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "call widget", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	return <-repairedCh
}

// TestSession_RepairsAliasedArgAndEmitsEvent drives a full ProcessInput round
// where the fake model calls a custom tool using an off-distribution alias
// ("path" instead of the declared "file_path"). execTool must heal the args
// before dispatch (so the executor sees "file_path", not "path") and must
// emit EventToolCallRepaired recording the change.
func TestSession_RepairsAliasedArgAndEmitsEvent(t *testing.T) {
	var gotArgs map[string]any
	repaired := aliasedWidgetRepairTurn(t, nil, func(args any) {
		gotArgs, _ = args.(map[string]any)
	})

	if gotArgs == nil {
		t.Fatal("tool executor never ran")
	}
	if gotArgs["file_path"] != "/x" {
		t.Fatalf("tool did not receive healed file_path: %v", gotArgs)
	}
	if _, ok := gotArgs["path"]; ok {
		t.Fatalf("unhealed 'path' key reached the tool: %v", gotArgs)
	}
	if len(repaired) == 0 || repaired[0].ToolName != "widget" {
		t.Fatalf("EventToolCallRepaired not emitted: %+v", repaired)
	}
	if len(repaired[0].Changes) == 0 {
		t.Fatalf("expected repair changes recorded: %+v", repaired[0])
	}
}

// TestSession_RepairedThenDeniedCallStillEmitsRepairedEvent covers the
// telemetry guard: EventToolCallRepaired must fire even when a PreToolUse hook
// denies the (already-healed) call, since repair happens before the hook
// block runs.
func TestSession_RepairedThenDeniedCallStillEmitsRepairedEvent(t *testing.T) {
	t.Parallel()
	var toolRan bool
	repaired := aliasedWidgetRepairTurn(t, func(sess *Session) {
		runner := hooks.NewRunner(nil, "")
		runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
			Matcher: "widget",
			Type:    "command",
			Command: `printf '%s' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"denied for test"}}'`,
			Timeout: 5,
		})
		sess.hookRunner = runner
	}, func(any) {
		toolRan = true
	})

	if toolRan {
		t.Fatal("denied tool call must not execute")
	}
	if len(repaired) == 0 || repaired[0].ToolName != "widget" {
		t.Fatalf("EventToolCallRepaired not emitted for repaired-then-denied call: %+v", repaired)
	}
}

// TestExecTool_RejectedCommunicateLiveVsReload drives a REAL ProcessInput session
// through a REJECTED communicate call (malformed args that RepairJSON cannot heal →
// PrevalOnly rejection) and pins BOTH sides of the contract:
//
//	(a) LIVE: execTool rejects the call before dispatch (PrevalErr), so the
//	    communicate Exec function never runs and the session emits NO
//	    EventCommunicate for the rejected call (live suppression). A second,
//	    valid communicate call in the same turn DOES emit EventCommunicate,
//	    proving the suppression is call-specific, not a blanket block.
//
//	(b) RELOAD: the persisted transcript, projected through ProjectTurn (the
//	    hub's reload/projection path), renders the rejected communicate as a
//	    commandExecution tool/error item — NOT an agentMessage — with the raw
//	    bytes surfaced in ArgumentsJSON per the IsError && PrevalOnly gate at
//	    apptranscript.go:670. This fails if the projection regresses to the old
//	    agentMessage behavior or the gate widens back to IsError alone.
//
// No fabricated live side, no mocks beyond the scripted in-process adapter, no
// synthetic ProjectTurn construction: the transcript is written by the real
// session and read back from disk.
func TestExecTool_RejectedCommunicateLiveVsReload(t *testing.T) {
	t.Parallel()
	// Trailing comma is unrepairable by RepairJSON (it deliberately does not fix
	// trailing commas), so toolexec.PrepareToolCall sets PrevalErr → execTool returns a
	// PrevalOnly error result without calling the communicate Exec function.
	const malformedArgs = `{"content":"hi","next":"send_and_end_turn",}`
	rejectedCall := llm.ToolCallData{
		ID:        "call_rej_comm",
		Name:      "communicate",
		Arguments: json.RawMessage(malformedArgs),
		Type:      "function",
	}
	// Sanity: confirm RepairJSON cannot heal these bytes, so the test exercises
	// a genuine PrevalOnly rejection (not a healed call).
	if repaired, changes := repair.RepairJSON([]byte(malformedArgs)); len(changes) != 0 || json.Valid(repaired) {
		t.Fatalf("test seed %q must be unrepairable (RepairJSON changes=%d valid=%v)", malformedArgs, len(changes), json.Valid(repaired))
	}

	// Step 0: the model emits the malformed communicate call (rejected).
	// Step 1: the model emits a valid communicate (end_turn=true) so the turn
	// ends cleanly and the live side emits exactly one EventCommunicate — for
	// the recovered call, NOT the rejected one.
	recoveredCall := communicateCall("call_ok_comm", "recovered")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(rejectedCall) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(recoveredCall) })
	sess := newSession(t, withAdapter(f), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         t.TempDir(), // enables transcript persistence for reload
	}))

	collect := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "call communicate", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	var commEvents []events.CommunicateData
	for _, ev := range collect() {
		if ev.Kind == events.EventCommunicate {
			if d, ok := ev.Data.(events.CommunicateData); ok {
				commEvents = append(commEvents, d)
			}
		}
	}

	// (a) LIVE: no EventCommunicate for the rejected call. The recovered call
	// (end_turn=true) DID deliver, so exactly one EventCommunicate is expected.
	for _, d := range commEvents {
		if d.CallID == "call_rej_comm" {
			t.Fatalf("live emitted EventCommunicate for rejected call (must be suppressed): %+v", d)
		}
	}
	if len(commEvents) != 1 {
		t.Fatalf("want exactly 1 EventCommunicate (for the recovered call), got %d: %+v", len(commEvents), commEvents)
	}
	if commEvents[0].CallID != "call_ok_comm" {
		t.Fatalf("EventCommunicate CallID = %q, want call_ok_comm (the recovered call)", commEvents[0].CallID)
	}

	// (b) RELOAD: read the persisted transcript from disk and project it through
	// ProjectTurn — the hub's reload/projection path. The rejected communicate
	// must render as a commandExecution tool/error item, NOT an agentMessage.
	transcriptPath := sess.TranscriptPath()
	if transcriptPath == "" {
		t.Fatal("session has no transcript path; StateDir was not set")
	}
	// The registry must be shared across all turns: the assistant turn seeds
	// CommRawArgs (the raw malformed bytes) and the tool-results turn reads
	// them to render the rejected communicate. A per-turn registry would lose
	// that cross-turn linkage.
	reg := apptranscript.NewToolCallRegistry()
	proj, err := apptranscript.ItemTurnProjectionFromFile(transcriptPath, 128<<20, func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectTurnParts(turnID, turnIndex, turn, reg, nil, apptranscript.ToolResultOutputImages)
		return items
	})
	if err != nil {
		t.Fatalf("ItemTurnProjectionFromFile: %v", err)
	}
	turns := proj.Turns

	// Find the rejected communicate item across all projected turns. It must
	// be a commandExecution (tool/error), not an agentMessage.
	var rejItem *appwire.ThreadItem
	for i := range turns {
		for j := range turns[i].Items {
			item := &turns[i].Items[j]
			if item.CallID == "call_rej_comm" {
				rejItem = item
			}
		}
	}
	if rejItem == nil {
		t.Fatalf("rejected communicate (call_rej_comm) not found in projected turns; turns=%+v", turns)
	}
	if rejItem.Type != "commandExecution" {
		t.Fatalf("rejected communicate Type = %q, want commandExecution (not agentMessage) — the IsError && PrevalOnly gate must render it as a tool/error item", rejItem.Type)
	}
	if rejItem.Status != appwire.TurnStatusFailed {
		t.Errorf("rejected communicate Status = %q, want %q", rejItem.Status, appwire.TurnStatusFailed)
	}
	if !rejItem.PrevalOnly {
		t.Error("rejected communicate PrevalOnly = false, want true (the gate is IsError && PrevalOnly)")
	}
	// The raw malformed bytes must surface in ArgumentsJSON — that is the
	// "raw bytes surfaced per the IsError && PrevalOnly gate" contract.
	if rejItem.ArgumentsJSON != malformedArgs {
		t.Errorf("rejected communicate ArgumentsJSON = %q, want raw malformed bytes %q", rejItem.ArgumentsJSON, malformedArgs)
	}
	if rejItem.ToolName != "communicate" {
		t.Errorf("rejected communicate ToolName = %q, want communicate", rejItem.ToolName)
	}
	// F5 (Low): rejected communicate items must carry a rejection diagnostic
	// in Error and a CompletedAt stamp, matching ordinary tool-result items.
	if rejItem.Error == "" {
		t.Error("rejected communicate Error = empty, want a non-empty rejection diagnostic")
	}
	if rejItem.CompletedAt == nil {
		t.Error("rejected communicate CompletedAt = nil, want a non-nil timestamp stamp")
	}

	// The recovered (healed) communicate must render as an agentMessage — the
	// same message live delivered — proving the gate distinguishes rejected
	// from healed, not a blanket tool-error render. A healed communicate
	// renders as agentMessage (not commandExecution), so it carries Text, not
	// CallID — match on the delivered message text instead.
	var recoveredAgentMsg bool
	for i := range turns {
		for j := range turns[i].Items {
			item := &turns[i].Items[j]
			if item.Type == "agentMessage" && item.Text == "recovered" {
				recoveredAgentMsg = true
			}
		}
	}
	if !recoveredAgentMsg {
		t.Errorf("recovered communicate did not render as agentMessage{Text: %q}; the healed call should deliver the same message live delivered", "recovered")
	}
}

// A Chat Completions tool call may execute a repaired form of its arguments
// while the model's original argument bytes must still be what the next
// request replays. Here the model sends valid, non-canonical JSON whose offset
// is a string, so the schema rejects it and toolexec.PrepareToolCall coerces the offset
// for local execution. The replay must not adopt that execution
// representation.

// argumentReplayDial is pxDial without the discarded event stream: a session
// event channel has exactly one consumer, so this test hands it to the
// repaired-call collector instead.
func argumentReplayDial(t *testing.T, instance, ref string, instances map[string]registry.Provider, opts ...sessionOpt) (*Session, <-chan []events.ToolCallRepairedData) {
	t.Helper()
	stateDir := t.TempDir()
	client := registryClientAt(t, stateDir, instances, []string{instance})
	profile := withTestSessionNamer(client, resolveClientProfile(t, client, ref))
	sess := newSession(t, append([]sessionOpt{withClient(client), withProfile(profile), withStateDir(stateDir)}, opts...)...)
	return sess, drainRepairedEvents(sess)
}

func TestChatWarmToolLoopReplaysOriginalArgumentsAfterRepair(t *testing.T) {
	t.Parallel()

	const firstLine = "replay guard first line"
	const secondLine = "replay guard second line"
	work := t.TempDir()
	file := filepath.Join(work, "argument_replay.txt")
	pxMust(t, os.WriteFile(file, []byte(firstLine+"\n"+secondLine+"\n"), 0o644))

	// The model's own argument bytes: valid JSON, spaced so canonical encoding
	// differs, with the path JSON-escaped and offset sent as a string.
	quotedPath, err := json.Marshal(file)
	pxMust(t, err)
	originalArgs := fmt.Sprintf(`{ "file_path" : %s, "offset" : "0" }`, quotedPath)

	readCall, err := json.Marshal(map[string]any{
		"role": "assistant",
		"tool_calls": []any{map[string]any{
			"index": 0,
			"id":    "call_1",
			"type":  "function",
			"function": map[string]any{
				"name":      "read_file",
				"arguments": originalArgs,
			},
		}},
	})
	pxMust(t, err)

	w := pxServe(t, func(n int, rw http.ResponseWriter) {
		if n == 1 {
			pxSSE(rw, pxChatFrame, "resp_1", readCall)
			return
		}
		pxSSE(rw, pxChatFrame, fmt.Sprintf("resp_%d", n), pxDone(n, true))
	})
	instances := map[string]registry.Provider{"tooldial": {
		Base: "openai-compatible", APIKey: "test", DefaultModel: "dial-model", InheritModels: new(false),
		Transport: registry.Transport{BaseURL: w.url},
		Models:    map[string]registry.Model{"dial-model": {}},
	}}
	sess, repairedCh := argumentReplayDial(t, "tooldial", "tooldial/dial-model", instances, withDir(work))

	pxTurn(t, sess, "read the guard file")

	bodies := w.reqs(t, 2) // a retry must not be able to mask a rejected call
	repaired := closeAndDrainRepairedEvents(sess, repairedCh)
	replay := pxDecode(t, bodies[1])

	// One pass over the warm request recovers the executed result and the
	// replayed call.
	var toolOutput, replayedArgs string
	var sawToolResult, sawReplayedCall bool
	for _, raw := range replay.Messages {
		var msg struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			Content    string `json:"content"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg.Role == "tool" && msg.ToolCallID == "call_1" {
			toolOutput, sawToolResult = msg.Content, true
		}
		for _, call := range msg.ToolCalls {
			if call.ID == "call_1" {
				replayedArgs, sawReplayedCall = call.Function.Arguments, true
			}
		}
	}

	// (a) The repaired call really executed: the tool result carries the file.
	if !sawToolResult {
		t.Fatalf("request 2 has no tool result for call_1:\n%s", bodies[1])
	}
	if !strings.Contains(toolOutput, firstLine) || !strings.Contains(toolOutput, secondLine) {
		t.Fatalf("tool result for call_1 = %q, want the file contents", toolOutput)
	}

	// (b) The invalid input is diagnosed: a coerce_type repair on offset.
	wantChange := string(repair.ChangeCoerceType) + ":offset:"
	var sawRepair bool
	for _, event := range repaired {
		if event.ToolName != "read_file" || event.CallID != "call_1" {
			continue
		}
		for _, change := range event.Changes {
			if strings.HasPrefix(change, wantChange) {
				sawRepair = true
			}
		}
	}
	if !sawRepair {
		t.Fatalf("no %q repair for call_1, got %+v", wantChange, repaired)
	}

	// (c) The exact model bytes replay on the assistant tool call.
	if !sawReplayedCall {
		t.Fatalf("request 2 has no assistant tool call with id call_1:\n%s", bodies[1])
	}
	if replayedArgs != originalArgs {
		t.Fatalf("replayed arguments = %q, want the model's original bytes %q", replayedArgs, originalArgs)
	}
}

func TestSession_ProcessInputRepairsOrphanedAssistantToolCallsBeforeModelRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var validationErr error
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		validationErr = validateRecoveredToolCallHistory(req.Messages)
		return agenttest.FinalResponse("recovered")
	})
	c := llm.NewClient()
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var dangerousRuns atomic.Int32
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "dangerous",
			Description: "side-effecting test tool that must not be replayed during history repair",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			dangerousRuns.Add(1)
			return "ran", nil
		},
	}); err != nil {
		t.Fatalf("register dangerous tool: %v", err)
	}

	sess.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("start")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_ok", Name: "shell", Arguments: json.RawMessage(`{"command":"true"}`), Type: "function"}},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_missing", Name: "dangerous", Arguments: json.RawMessage(`{}`), Type: "function"}},
			},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call_ok", "shell", "already done", false)),
	}

	out, err := sess.ProcessInput(context.Background(), "please continue", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "recovered" {
		t.Fatalf("ProcessInput output = %q, want recovered", out)
	}
	if validationErr != nil {
		t.Fatal(validationErr)
	}
	if got := dangerousRuns.Load(); got != 0 {
		t.Fatalf("orphan repair re-ran dangerous tool %d time(s); missing tool calls must be repaired, not replayed", got)
	}

	missing, ok := findToolResultInHistory(sess.history, "call_missing")
	if !ok {
		t.Fatalf("session history did not persist synthetic result for call_missing: %s", turnKinds(sess.history))
	}
	if missing.Name != "dangerous" {
		t.Fatalf("synthetic result name = %q, want dangerous", missing.Name)
	}
	if !missing.IsError {
		t.Fatalf("synthetic result IsError = false, want true")
	}
	text := fmt.Sprint(missing.Content)
	for _, want := range []string{"unavailable", "interrupted", "not rerun"} {
		if !strings.Contains(strings.ToLower(text), want) {
			t.Fatalf("synthetic result content %q does not explain %q", text, want)
		}
	}

	userIdx := lastTurnIndex(sess.history, schema.TurnUserInput)
	repairIdx := turnIndexWithToolResult(sess.history, "call_missing")
	if repairIdx < 0 || userIdx < 0 || repairIdx >= userIdx {
		t.Fatalf("repair turn must be persisted before the new user input; repairIdx=%d userIdx=%d history=%s", repairIdx, userIdx, turnKinds(sess.history))
	}
}

func TestResumeHistoryRepairsOrphanedAssistantToolCallsBeforeLaterUserInput(t *testing.T) {
	t.Parallel()
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.NewTurn(schema.TurnUserInput, llm.User("start"))},
		{Kind: "entry", Seq: 1, Turn: schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_done", Name: "shell", Arguments: json.RawMessage(`{"command":"true"}`), Type: "function"}},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_lost", Name: "apply_patch", Arguments: json.RawMessage(`{"patch":"*** Begin Patch\n*** End Patch"}`), Type: "function"}},
			},
		})},
		{Kind: "entry", Seq: 2, Turn: schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call_done", "shell", "ok", false))},
		{Kind: "entry", Seq: 3, Turn: schema.NewTurn(schema.TurnUserInput, llm.User("commit it"))},
	}

	history := ResumeHistory(entries)
	if got, want := len(history), 5; got != want {
		t.Fatalf("len(history) = %d, want %d; history=%s", got, want, turnKinds(history))
	}
	if history[3].Kind != schema.TurnToolResults {
		t.Fatalf("history[3].Kind = %s, want TOOL_RESULTS before later user input; history=%s", history[3].Kind, turnKinds(history))
	}
	if history[4].Kind != schema.TurnUserInput || history[4].Message.Text() != "commit it" {
		t.Fatalf("history[4] = %+v, want original later user input preserved after repair", history[4])
	}
	lost, ok := findToolResultInHistory(history, "call_lost")
	if !ok {
		t.Fatalf("missing synthetic result for call_lost; history=%s", turnKinds(history))
	}
	if lost.Name != "apply_patch" || !lost.IsError {
		t.Fatalf("synthetic lost result = %+v, want apply_patch error result", lost)
	}
	if doneCount := countToolResultsInHistory(history, "call_done"); doneCount != 1 {
		t.Fatalf("call_done result count = %d, want existing result preserved exactly once", doneCount)
	}
}

func TestExpandHistoryProjectsToolResultBeforeInterleavedSteering(t *testing.T) {
	t.Parallel()
	const callID = "call_with_steering"
	history := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind: llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{
					ID:        callID,
					Name:      "communicate",
					Type:      "function",
					Arguments: json.RawMessage(`{"content":"done","end_turn":true}`),
				},
			}},
		}),
		schema.NewTurn(schema.TurnSteering, llm.User("commit them")),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "communicate", `{"accepted":true,"end_turn":true}`, false)),
	}

	messages := replay.Expand(history, replay.Scope{})
	if len(messages) != 3 {
		t.Fatalf("projected messages = %d, want 3: %+v", len(messages), messages)
	}
	if messages[0].Role != llm.RoleAssistant || messages[1].Role != llm.RoleTool || messages[2].Role != llm.RoleUser {
		t.Fatalf("projected roles = %s,%s,%s, want assistant,tool,user", messages[0].Role, messages[1].Role, messages[2].Role)
	}
	if messages[1].ToolCallID != callID {
		t.Fatalf("projected tool result call ID = %q, want %q", messages[1].ToolCallID, callID)
	}
	if messages[2].Text() != "commit them" {
		t.Fatalf("projected steering = %q, want commit them", messages[2].Text())
	}
}

// Repairing an orphaned tool call retries a pending caller watch send: the
// restored frame reaches its receiver once, and repairing again later does not
// deliver it again.
func TestRepairOrphanedToolResultsRetriesPendingCallerWatchSend(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	jm := s.jobManager
	const watchedJobID = "job_caller_watch"
	appendForwardedChildCallerWatchSend(t, jm, s.ID(), watchedJobID)
	if err := jm.TestRestoreWatchSendPending(); err != nil {
		t.Fatalf("restore pending watch send: %v", err)
	}
	seedOrphanedToolCallHistory(t, s)

	if repaired := s.repairOrphanedToolResults(context.Background(), "test"); repaired != 1 {
		t.Fatalf("repairs = %d, want 1 for the seeded orphaned tool call", repaired)
	}
	var delivered []ExternalNotification
	drainDelivered := func() {
		t.Helper()
		s.DrainExternalNotifications(func(n ExternalNotification) error {
			delivered = append(delivered, n)
			return nil
		})
	}
	drainDelivered()
	if len(delivered) != 1 {
		t.Fatalf("delivered notifications = %d, want the one pending caller watch send", len(delivered))
	}
	if delivered[0].Kind != events.SteeringKindNotification || delivered[0].JobID != watchedJobID || !strings.Contains(delivered[0].Text, "delivery_restore_pending") {
		t.Fatalf("delivered = %+v, want the restored caller watch frame for %q", delivered[0], watchedJobID)
	}
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
		t.Fatalf("pending watch sends after delivery = %+v, want none", pending)
	}

	seedOrphanedToolCallHistory(t, s)
	if repaired := s.repairOrphanedToolResults(context.Background(), "test"); repaired != 1 {
		t.Fatalf("repeated repairs = %d, want 1", repaired)
	}
	drainDelivered()
	if len(delivered) != 1 {
		t.Fatalf("delivered notifications after repeated repair = %d, want no duplicate", len(delivered))
	}
}

func validateRecoveredToolCallHistory(messages []llm.Message) error {
	pending := map[string]string{}
	results := map[string]int{}

	for i, msg := range messages {
		if len(pending) > 0 && msg.Role != llm.RoleTool {
			return fmt.Errorf("message %d role %s arrived while assistant tool calls were unanswered: %v", i, msg.Role, pending)
		}
		switch msg.Role {
		case llm.RoleAssistant:
			for _, part := range msg.Content {
				if part.Kind == llm.ContentToolCall && part.ToolCall != nil {
					pending[part.ToolCall.ID] = part.ToolCall.Name
				}
			}
		case llm.RoleTool:
			for _, part := range msg.Content {
				if part.Kind != llm.ContentToolResult || part.ToolResult == nil {
					continue
				}
				id := part.ToolResult.ToolCallID
				results[id]++
				delete(pending, id)
			}
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("request ended with unanswered assistant tool calls: %v", pending)
	}
	if results["call_ok"] != 1 {
		return fmt.Errorf("call_ok result count = %d, want 1", results["call_ok"])
	}
	if results["call_missing"] != 1 {
		return fmt.Errorf("call_missing synthetic result count = %d, want 1", results["call_missing"])
	}
	return nil
}

func countToolResultsInHistory(history []schema.Turn, callID string) int {
	var count int
	for _, turn := range history {
		for _, part := range turn.Message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				count++
			}
		}
	}
	return count
}

func findToolResultInHistory(history []schema.Turn, callID string) (*llm.ToolResultData, bool) {
	for i := range history {
		for j := range history[i].Message.Content {
			part := history[i].Message.Content[j]
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return part.ToolResult, true
			}
		}
	}
	return nil, false
}

func turnIndexWithToolResult(history []schema.Turn, callID string) int {
	for i := range history {
		for _, part := range history[i].Message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return i
			}
		}
	}
	return -1
}

func lastTurnIndex(history []schema.Turn, kind schema.TurnKind) int {
	for i := range slices.Backward(history) {
		if history[i].Kind == kind {
			return i
		}
	}
	return -1
}

func turnKinds(history []schema.Turn) string {
	kinds := make([]string, len(history))
	for i, turn := range history {
		kinds[i] = string(turn.Kind)
	}
	return strings.Join(kinds, ",")
}
