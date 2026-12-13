package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/llm"
)

// The 72h fleet audit (~/tool-failure-audit) showed models sending intuitive
// argument names that only differ from the real schema by spelling, with
// string values (verified by sampling the transcripts). Each case below must
// fail raw validation (unknown property) and pass after the alias rename, so
// prepareToolCall heals the call instead of refusing it.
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
			name:       "memory_write content to body",
			def:        tool.DefMemoryWrite(),
			args:       `{"scope":"personal","file_path":"go.md","when":"w","content":"# Fact"}`,
			canonical:  "body",
			wantDetail: "content→body",
		},
		{
			name:       "job_status job_id to target",
			def:        tool.DefJobStatus(),
			args:       `{"job_id":"job_1"}`,
			canonical:  "target",
			wantDetail: "job_id→target",
		},
		{
			name:       "job_stop job_id to target",
			def:        tool.DefJobStop(),
			args:       `{"job_id":"job_1"}`,
			canonical:  "target",
			wantDetail: "job_id→target",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := tool.NewRegistry()
			if err := reg.Register(regTool(tc.def)); err != nil {
				t.Fatal(err)
			}
			call := llm.ToolCallData{ID: "alias-" + tc.name, Name: tc.def.Name, Arguments: json.RawMessage(tc.args)}
			res := prepareToolCall(call, reg.Get(tc.def.Name), []string{tc.def.Name}, tc.def.Name, "communicate", "")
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

// The 72h fleet audit found every observed `ids` value on urls_remove (46
// calls) and every `patterns` value on grep (2 calls) was an ARRAY of
// strings, never a bare string, so a key rename can never heal these calls:
// the renamed value would still fail the string schema. The alias table
// deliberately has no entries for them; the calls must stay refused with the
// plain missing-required error that names the real field. Pin that so the
// entries cannot silently come back as an unhealing "repair" that emits a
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
			res := prepareToolCall(call, reg.Get(tc.def.Name), []string{tc.def.Name}, tc.def.Name, "communicate", "")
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
	res := prepareToolCall(call, reg.Get("tool_search"), []string{"tool_search"}, "tool_search", "communicate", "")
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
