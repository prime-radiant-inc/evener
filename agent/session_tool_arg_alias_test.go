package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/llm"
)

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
			reg := tool.NewRegistry()
			if err := reg.Register(regTool(tc.def)); err != nil {
				t.Fatal(err)
			}
			call := llm.ToolCallData{ID: "alias-" + tc.name, Name: tc.def.Name, Arguments: json.RawMessage(tc.args)}
			res := toolexec.PrepareToolCall(call, reg.Get(tc.def.Name), []string{tc.def.Name}, tc.def.Name, "communicate", "")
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
	reg := tool.NewRegistry()
	if err := reg.Register(regTool(def)); err != nil {
		t.Fatal(err)
	}
	call := llm.ToolCallData{ID: "alias-jw-canonical", Name: def.Name, Arguments: json.RawMessage(`{"operation":"create","source":"job_1","job_id":"job_2"}`)}
	res := toolexec.PrepareToolCall(call, reg.Get(def.Name), []string{def.Name}, def.Name, "communicate", "")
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
			reg := tool.NewRegistry()
			if err := reg.Register(regTool(def)); err != nil {
				t.Fatal(err)
			}
			call := llm.ToolCallData{ID: "refused-" + tc.name, Name: def.Name, Arguments: json.RawMessage(tc.args)}
			res := toolexec.PrepareToolCall(call, reg.Get(def.Name), []string{def.Name}, def.Name, "communicate", "")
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
			reg := tool.NewRegistry()
			if err := reg.Register(regTool(def)); err != nil {
				t.Fatal(err)
			}
			call := llm.ToolCallData{ID: "neutral-" + tc.name, Name: def.Name, Arguments: json.RawMessage(tc.args)}
			res := toolexec.PrepareToolCall(call, reg.Get(def.Name), []string{def.Name}, def.Name, "communicate", "")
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
		reg := tool.NewRegistry()
		if err := reg.Register(regTool(def)); err != nil {
			t.Fatal(err)
		}
		call := llm.ToolCallData{ID: "jid-" + def.Name, Name: def.Name, Arguments: json.RawMessage(`{"job_id":"job_1"}`)}
		res := toolexec.PrepareToolCall(call, reg.Get(def.Name), []string{def.Name}, def.Name, "communicate", "")
		if res.PrevalErr != "" {
			t.Fatalf("%s: canonical job_id refused: %s", def.Name, res.PrevalErr)
		}
		for _, c := range res.Changes {
			if c.Kind == repair.ChangeAlias {
				t.Fatalf("%s: canonical job_id renamed: %+v", def.Name, res.Changes)
			}
		}
		old := llm.ToolCallData{ID: "old-" + def.Name, Name: def.Name, Arguments: json.RawMessage(`{"target":"job_1"}`)}
		res2 := toolexec.PrepareToolCall(old, reg.Get(def.Name), []string{def.Name}, def.Name, "communicate", "")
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
			reg := tool.NewRegistry()
			if err := reg.Register(regTool(tc.def)); err != nil {
				t.Fatal(err)
			}
			call := llm.ToolCallData{ID: "retired-" + tc.name, Name: tc.def.Name, Arguments: json.RawMessage(tc.args)}
			res := toolexec.PrepareToolCall(call, reg.Get(tc.def.Name), []string{tc.def.Name}, tc.def.Name, "communicate", "")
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
			reg := tool.NewRegistry()
			if err := reg.Register(regTool(tc.def)); err != nil {
				t.Fatal(err)
			}
			call := llm.ToolCallData{ID: "cf-" + tc.name, Name: tc.def.Name, Arguments: json.RawMessage(tc.valid)}
			res := toolexec.PrepareToolCall(call, reg.Get(tc.def.Name), []string{tc.def.Name}, tc.def.Name, "communicate", "")
			if res.PrevalErr != "" {
				t.Fatalf("%s: canonical content refused: %s", tc.name, res.PrevalErr)
			}
			for _, c := range res.Changes {
				if c.Kind == repair.ChangeAlias {
					t.Fatalf("%s: canonical content renamed: %+v", tc.name, res.Changes)
				}
			}
			old := llm.ToolCallData{ID: "old-" + tc.name, Name: tc.def.Name, Arguments: json.RawMessage(tc.old)}
			res2 := toolexec.PrepareToolCall(old, reg.Get(tc.def.Name), []string{tc.def.Name}, tc.def.Name, "communicate", "")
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
			reg := tool.NewRegistry()
			if err := reg.Register(regTool(tc.def)); err != nil {
				t.Fatal(err)
			}
			call := llm.ToolCallData{ID: "noalias-" + tc.name, Name: tc.def.Name, Arguments: json.RawMessage(tc.args)}
			res := toolexec.PrepareToolCall(call, reg.Get(tc.def.Name), []string{tc.def.Name}, tc.def.Name, "communicate", "")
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
	reg := tool.NewRegistry()
	if err := reg.Register(regTool(tool.DefToolSearch())); err != nil {
		t.Fatal(err)
	}
	call := llm.ToolCallData{ID: "ts", Name: "tool_search", Arguments: json.RawMessage(`{"intent":"Finding job tools","query":"job","path":"x"}`)}
	res := toolexec.PrepareToolCall(call, reg.Get("tool_search"), []string{"tool_search"}, "tool_search", "communicate", "")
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
