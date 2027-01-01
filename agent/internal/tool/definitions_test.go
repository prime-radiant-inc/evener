package tool

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func required(t *testing.T, def llm.ToolDefinition, name string, want []string) {
	t.Helper()
	raw, ok := def.Parameters["required"].([]string)
	if !ok {
		t.Fatalf("%s required = %T, want []string", name, def.Parameters["required"])
	}
	props, ok := def.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("%s properties = %T, want map[string]any", name, def.Parameters["properties"])
	}
	for _, param := range want {
		if !containsString(raw, param) {
			t.Fatalf("%s required = %v, want %q", name, raw, param)
		}
		if _, ok := props[param]; !ok {
			t.Fatalf("%s missing required property %q", name, param)
		}
	}
}

// descriptionMentions asserts desc carries n at a word boundary, so a longer
// number containing the same digits (1000 vs 100) cannot satisfy the pin.
func descriptionMentions(desc string, n int) bool {
	return regexp.MustCompile(`\b` + strconv.Itoa(n) + `\b`).MatchString(desc)
}

func containsString(values []string, want string) bool {
	return slices.Contains(values, want)
}

// TestWithCommunicateDelegateUpdatesClonesWithoutMutatingBase verifies that
// delegate adaptation clones the schema maps without mutating the caller's
// definition and preserves the next enum/default and output schema.
func TestWithCommunicateDelegateUpdatesClonesWithoutMutatingBase(t *testing.T) {
	base := DefCommunicate()
	origBaseDesc := base.Description
	origBaseNextDesc := base.Parameters["properties"].(map[string]any)["next"].(map[string]any)["description"].(string)
	origBaseMsgDesc := base.Parameters["properties"].(map[string]any)["content"].(map[string]any)["description"].(string)

	dlg := WithCommunicateDelegateUpdates(base)

	if base.Description != origBaseDesc {
		t.Fatalf("WithCommunicateDelegateUpdates mutated caller description")
	}
	baseProps := base.Parameters["properties"].(map[string]any)
	if got := baseProps["next"].(map[string]any)["description"].(string); got != origBaseNextDesc {
		t.Fatalf("WithCommunicateDelegateUpdates mutated caller next.description")
	}
	if got := baseProps["content"].(map[string]any)["description"].(string); got != origBaseMsgDesc {
		t.Fatalf("WithCommunicateDelegateUpdates mutated caller content.description")
	}
	if dlg.Description == "" || dlg.Description == base.Description {
		t.Fatalf("WithCommunicateDelegateUpdates did not adapt tool description: %q", dlg.Description)
	}
	for _, def := range []llm.ToolDefinition{base, dlg} {
		if !strings.Contains(def.Description, "`output`") || !strings.Contains(def.Description, "`send_and_end_turn`") {
			t.Errorf("%s description must preserve conditional output rule across result-schema replacement: %q", def.Name, def.Description)
		}
	}
	dlgProps := dlg.Parameters["properties"].(map[string]any)
	dlgNext := dlgProps["next"].(map[string]any)
	if dlgNext["default"] != CommunicateNextSendAndEndTurn {
		t.Errorf("delegate next.default = %v, want %q", dlgNext["default"], CommunicateNextSendAndEndTurn)
	}
	if nextEnum, _ := dlgNext["enum"].([]string); !slices.Equal(nextEnum, schema.CommunicateNextValues) {
		t.Errorf("delegate next.enum = %v, want %v", nextEnum, schema.CommunicateNextValues)
	}
	if !reflect.DeepEqual(dlgProps["output"], baseProps["output"]) {
		t.Errorf("delegate output schema drifted from base")
	}
}

// schemaRequiredNames reads a schema's required list as []string, treating a
// missing or null entry as none. Schemas built in Go hold []string while a
// JSON round-tripped one holds []any.
func schemaRequiredNames(schema map[string]any) []string {
	raw, ok := schema["required"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return []string{fmt.Sprintf("%v", v)}
	}
}

// TestDefReadFileVariantsExposeSharedParameters pins the one shared schema
// contract across all three vision regimes and memory_read: every variant
// carries file_path, offset, limit, and pages with a non-empty description, so
// a session can pass a PDF page selector no matter which regime it selected.
// vision_prompt presence follows the regime, and memory_read keeps scope.
func TestDefReadFileVariantsExposeSharedParameters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		def        llm.ToolDefinition
		wantVision bool
	}{
		{"read_file", DefReadFile(), true},
		{"read_file-native-vision", DefReadFileNativeVision(), false},
		{"read_file-pdf-vision-only", DefReadFilePDFVisionOnly(), true},
		{"memory_read", DefMemoryRead(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.def.Parameters["additionalProperties"] != false {
				t.Fatalf("%s additionalProperties = %v, want false", tc.name, tc.def.Parameters["additionalProperties"])
			}
			required(t, tc.def, tc.name, []string{"file_path"})
			props, ok := tc.def.Parameters["properties"].(map[string]any)
			if !ok {
				t.Fatalf("%s properties = %T, want map[string]any", tc.name, tc.def.Parameters["properties"])
			}
			for _, paramName := range []string{"file_path", "offset", "limit", "pages"} {
				param, ok := props[paramName].(map[string]any)
				if !ok {
					t.Fatalf("%s missing the %q property", tc.name, paramName)
				}
				desc, _ := param["description"].(string)
				if strings.TrimSpace(desc) == "" {
					t.Errorf("%s %q carries no description", tc.name, paramName)
				}
			}
			if _, hasVision := props["vision_prompt"]; hasVision != tc.wantVision {
				t.Errorf("%s vision_prompt present = %v, want %v", tc.name, hasVision, tc.wantVision)
			}
			if tc.name == "memory_read" {
				required(t, tc.def, tc.name, []string{"scope"})
			}
		})
	}
}

// TestAllBuiltinParametersCarryDescriptions is the description audit as a
// permanent gate: every property the model sees, nested object and array-item
// properties included, must document itself. A bare parameter name banks on
// the model's training prior naming it the way we do, and the harvested
// FuzzToolArgsValidate corpus records where that fails (a real grep call
// shaped like Claude Code's schema: -i, head_limit). The walk reads the raw
// Def* schemas: the one property WithIntentParameter adds, intent, is
// injected from the constant toolIntentDescription and pinned by the
// read_file intent test, so it cannot lack a description.
func TestAllBuiltinParametersCarryDescriptions(t *testing.T) {
	defs := []llm.ToolDefinition{
		DefReadFile(), DefWriteFile(), DefListDir(), DefEditFile(), DefShell(),
		DefDelegate(), DefDelegateWithSandbox(nil, DelegateSandboxSchema{}),
		DefDelegateSend(), DefModelList(), DefJobWatch(nil),
		DefJobStatus(), DefJobList(), DefJobStop(), DefGrep(), DefGlob(),
		DefApplyPatch(), DefWebFetch(), DefCommunicate(),
		DefTaskList(nil), DefUseSkill(), DefFindSessionTranscripts(), DefMemoryEdit(),
		DefDoctorEvener(), DefManageWorktree(), DefManageWorktreeDisposeOnly(),
		DefReadTranscript(), DefAskUser(), DefUpdateGoal(), DefNotesAgentSet(),
		DefUrlsAdd(), DefUrlsRemove(), DefNotesRead(),
	}
	for _, def := range defs {
		if missing := UndocumentedProperties(def); len(missing) > 0 {
			t.Errorf("%s parameters carry no description: %s", def.Name, strings.Join(missing, ", "))
		}
	}
}

func schemaPropAt(t *testing.T, def llm.ToolDefinition, path ...string) map[string]any {
	t.Helper()
	cur := def.Parameters
	for _, seg := range path {
		if seg == "[]" {
			next, ok := cur["items"].(map[string]any)
			if !ok {
				t.Fatalf("%s missing items along %v", def.Name, path)
			}
			cur = next
			continue
		}
		props, ok := cur["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s missing properties along %v", def.Name, path)
		}
		next, ok := props[seg].(map[string]any)
		if !ok {
			t.Fatalf("%s missing property %q along %v", def.Name, seg, path)
		}
		cur = next
	}
	return cur
}

func TestBuiltinStaticDefaultsDeclaredInSchema(t *testing.T) {
	t.Parallel()
	prop := func(def llm.ToolDefinition, path ...string) map[string]any {
		t.Helper()
		return schemaPropAt(t, def, path...)
	}
	checks := []struct {
		name string
		got  any
		want any
	}{
		{"list_dir.depth", prop(DefListDir(), "depth")["default"], 1},
		{"list_dir.offset", prop(DefListDir(), "offset")["default"], 0},
		{"list_dir.limit", prop(DefListDir(), "limit")["default"], 1000},
		{"edit_file.edits[].replace_all", prop(DefEditFile(), "edits", "[]", "replace_all")["default"], false},
		{"shell.mode", prop(DefShell(), "mode")["default"], "foreground"},
		{"delegate.fork_context", prop(DefDelegate(), "fork_context")["default"], false},
		{"delegate.task_list[].reasoning_effort", prop(DefDelegate(), "task_list", "[]", "reasoning_effort")["default"], "inherit"},
		{"delegate.task_list[].type", prop(DefDelegate(), "task_list", "[]", "type")["default"], "implement"},
		{"job_list.include_nested", prop(DefJobList(), "include_nested")["default"], false},
		{"job_list.include_descendants", prop(DefJobList(), "include_descendants")["default"], false},
		{"job_list.limit", prop(DefJobList(), "limit")["default"], 50},
		{"job_list.offset", prop(DefJobList(), "offset")["default"], 0},
		{"job_stop.include_children", prop(DefJobStop(), "include_children")["default"], false},
		{"grep.max_results", prop(DefGrep(), "max_results")["default"], 100},
		{"grep.context_lines", prop(DefGrep(), "context_lines")["default"], 0},
		{"grep.output_mode", prop(DefGrep(), "output_mode")["default"], "content"},
		{"glob.include_ignored", prop(DefGlob(), "include_ignored")["default"], false},
		{"task_list.add[].type", prop(DefTaskList(nil), "add", "[]", "type")["default"], "implement"},
		{"find_session_transcripts.scope", prop(DefFindSessionTranscripts(), "scope")["default"], "current_project"},
		{"find_session_transcripts.limit", prop(DefFindSessionTranscripts(), "limit")["default"], 10},
		{"manage_worktree.limit", prop(DefManageWorktree(), "limit")["default"], 15},
		{"manage_worktree.offset", prop(DefManageWorktree(), "offset")["default"], 0},
		{"communicate.next", prop(DefCommunicate(), "next")["default"], CommunicateNextSendAndEndTurn},
		{"ask_user.questions[].multi_select", prop(DefAskUser(), "questions", "[]", "multi_select")["default"], false},
	}
	for _, tc := range checks {
		if tc.got != tc.want {
			t.Errorf("%s default = %#v, want %#v", tc.name, tc.got, tc.want)
		}
	}
}

// TestContextDependentParamsOmitSchemaDefault verifies that parameters whose
// explicit default behaves differently from omission across supported call
// shapes (negative offsets, artifact refs, multi-op tools, or Manager hub
// branches) intentionally do not declare a JSON Schema "default".
func TestContextDependentParamsOmitSchemaDefault(t *testing.T) {
	t.Parallel()
	checks := []struct {
		name string
		prop map[string]any
	}{
		{"read_file.offset", schemaPropAt(t, DefReadFile(), "offset")},
		{"read_file.limit", schemaPropAt(t, DefReadFile(), "limit")},
		{"memory_read.offset", schemaPropAt(t, DefMemoryRead(), "offset")},
		{"memory_read.limit", schemaPropAt(t, DefMemoryRead(), "limit")},
		{"delegate_send.max_wait_ms", schemaPropAt(t, DefDelegateSend(), "max_wait_ms")},
		{"model_list.max_count", schemaPropAt(t, DefModelList(), "max_count")},
		{"model_list.max_bytes", schemaPropAt(t, DefModelList(), "max_bytes")},
		{"job_watch.source", schemaPropAt(t, DefJobWatch(nil), "source")},
		{"job_watch.every", schemaPropAt(t, DefJobWatch(nil), "every")},
		{"job_stop.max_wait_ms", schemaPropAt(t, DefJobStop(), "max_wait_ms")},
		{"manage_worktree.base_ref", schemaPropAt(t, DefManageWorktree(), "base_ref")},
		{"manage_worktree.orphaned_delegate_days", schemaPropAt(t, DefManageWorktree(), "orphaned_delegate_days")},
		{"read_transcript.format", schemaPropAt(t, DefReadTranscript(), "format")},
		{"read_transcript.context_lines", schemaPropAt(t, DefReadTranscript(), "context_lines")},
	}
	for _, tc := range checks {
		if v, has := tc.prop["default"]; has {
			t.Errorf("%s must omit schema default, got %#v", tc.name, v)
		}
	}
}

// TestWithCommunicateAwaitAnswerExposesFourthNextValue verifies the
// human-partner adaptation adds send_and_await_answer to the next enum while
// leaving the caller's definition (and every other next value) untouched.
func TestWithCommunicateAwaitAnswerExposesFourthNextValue(t *testing.T) {
	base := DefCommunicateNamed("communicate")
	origDesc := base.Description
	origEnum := slices.Clone(base.Parameters["properties"].(map[string]any)["next"].(map[string]any)["enum"].([]string))

	adapted := WithCommunicateAwaitAnswer(base)

	if base.Description != origDesc {
		t.Fatalf("WithCommunicateAwaitAnswer mutated caller description")
	}
	baseNext := base.Parameters["properties"].(map[string]any)["next"].(map[string]any)
	if got := baseNext["enum"].([]string); !slices.Equal(got, origEnum) {
		t.Fatalf("WithCommunicateAwaitAnswer mutated caller enum: %v", got)
	}
	if slices.Contains(baseNext["enum"].([]string), CommunicateNextSendAndAwaitAnswer) {
		t.Fatalf("base definition already exposes %q", CommunicateNextSendAndAwaitAnswer)
	}

	adaptedNext := adapted.Parameters["properties"].(map[string]any)["next"].(map[string]any)
	if got := adaptedNext["enum"].([]string); !slices.Equal(got, schema.CommunicateNextValuesWithAwaitAnswer) {
		t.Errorf("adapted enum = %v, want %v", got, schema.CommunicateNextValuesWithAwaitAnswer)
	}
	if !slices.Contains(adaptedNext["enum"].([]string), CommunicateNextSendAndAwaitAnswer) {
		t.Errorf("adapted enum missing %q", CommunicateNextSendAndAwaitAnswer)
	}
	if adaptedNext["default"] != CommunicateNextSendAndEndTurn {
		t.Errorf("adapted next.default = %v, want %q", adaptedNext["default"], CommunicateNextSendAndEndTurn)
	}
	if adapted.Description == origDesc {
		t.Errorf("adapted description did not change")
	}
	if got := adapted.Parameters["additionalProperties"]; got != false {
		t.Errorf("adapted parameters additionalProperties = %v, want false", got)
	}
	if !reflect.DeepEqual(adapted.Parameters["properties"].(map[string]any)["output"], base.Parameters["properties"].(map[string]any)["output"]) {
		t.Errorf("adapted output schema drifted from base")
	}

	delegate := WithCommunicateDelegateUpdates(base)
	if slices.Contains(delegate.Parameters["properties"].(map[string]any)["next"].(map[string]any)["enum"].([]string), CommunicateNextSendAndAwaitAnswer) {
		t.Errorf("delegate definition exposes %q", CommunicateNextSendAndAwaitAnswer)
	}

	// JSON round-trip turns enum from []string into []any (as profile overrides
	// do); re-applying WithCommunicateAwaitAnswer must still be idempotent.
	rawParams, err := json.Marshal(adapted.Parameters)
	if err != nil {
		t.Fatalf("marshal adapted parameters: %v", err)
	}
	var roundTripped map[string]any
	if err := json.Unmarshal(rawParams, &roundTripped); err != nil {
		t.Fatalf("unmarshal adapted parameters: %v", err)
	}
	reloaded := adapted
	reloaded.Parameters = roundTripped
	again := WithCommunicateAwaitAnswer(reloaded)
	if again.Description != adapted.Description {
		t.Errorf("WithCommunicateAwaitAnswer duplicated description after JSON round-trip:\n got: %q\nwant: %q", again.Description, adapted.Description)
	}
}

// grep and memory_search take regex patterns, not keyword queries (tool_search's
// query is the keyword form), and plain words match literally in both. Each
// description names the regex dialect its own backend runs.
func TestPatternDescriptionsNameTheirRegexDialect(t *testing.T) {
	t.Parallel()
	patternDescription := func(def llm.ToolDefinition) string {
		props, _ := def.Parameters["properties"].(map[string]any)
		pattern, _ := props["pattern"].(map[string]any)
		desc, _ := pattern["description"].(string)
		return desc
	}
	grep := patternDescription(DefGrep())
	if !strings.Contains(grep, "Regex") || !strings.Contains(grep, "plain words match literally") ||
		!strings.Contains(grep, "Sandboxed searches use Go RE2") || !strings.Contains(grep, "unconfined searches use ripgrep") {
		t.Errorf("grep pattern description = %q, want regex, literal-match guidance, and backend-qualified dialect", grep)
	}
	memory := patternDescription(MemoryDefinition(DefGrep(), "memory_search"))
	if !strings.Contains(memory, "RE2 regex") || !strings.Contains(memory, "plain words match literally") {
		t.Errorf("memory_search pattern description = %q, want RE2 regex and literal-match guidance", memory)
	}
	if grep == memory {
		t.Errorf("grep and memory_search pattern descriptions are identical (%q), want each to name its own backend dialect", grep)
	}
}

type definitionSchemaCase struct {
	name                      string
	def                       llm.ToolDefinition
	strictFalse               bool
	additionalPropertiesFalse bool
	requiredExactly           []string
	requiredContains          []string
	exactProperties           []string
	presentProperties         []string
	bannedProperties          []string
	propertyTypes             map[string]string
	nullableProperties        []string
	strictZeroProperties      []string
	descriptionContains       []string
	descriptionBanned         []string
	check                     func(t *testing.T, def llm.ToolDefinition)
}

// TestDefinitionSchemaShapes checks the shared shape contract for built-in
// definitions in one table and keeps each tool's specialized assertions in its
// row.
func TestDefinitionSchemaShapes(t *testing.T) {
	agentTypes := []string{"explorer", "implementer"}
	communicateSchemaCheck := func(t *testing.T, def llm.ToolDefinition) {
		t.Helper()
		if got := def.Parameters["type"]; got != "object" {
			t.Fatalf("parameters.type = %v, want object", got)
		}
		props, ok := def.Parameters["properties"].(map[string]any)
		if !ok {
			t.Fatalf("parameters.properties = %T, want map[string]any", def.Parameters["properties"])
		}
		nextProp, _ := props["next"].(map[string]any)
		if nextProp["type"] != "string" {
			t.Errorf("next.type = %v, want string", nextProp["type"])
		}
		if nextProp["default"] != CommunicateNextSendAndEndTurn {
			t.Errorf("next.default = %v, want %q", nextProp["default"], CommunicateNextSendAndEndTurn)
		}
		wantNextEnum := []string{CommunicateNextSendAndEndTurn, CommunicateNextSendAndContinue, CommunicateNextLogQuietlyAndEndTurn}
		if nextEnum, _ := nextProp["enum"].([]string); !slices.Equal(nextEnum, wantNextEnum) {
			t.Errorf("next.enum = %v, want %v", nextEnum, wantNextEnum)
		}
		output, _ := props["output"].(map[string]any)
		if output["type"] != "object" {
			t.Errorf("output.type = %v, want object", output["type"])
		}
		if output["additionalProperties"] != false {
			t.Errorf("output.additionalProperties = %v, want false", output["additionalProperties"])
		}
		outProps, _ := output["properties"].(map[string]any)
		if got, want := slices.Sorted(maps.Keys(outProps)), []string{"artifacts", "data", "message"}; !slices.Equal(got, want) {
			t.Errorf("output.properties = %v, want %v", got, want)
		}
		if req := schemaRequiredNames(output); len(req) > 0 {
			t.Errorf("output.required = %v, want none so an empty output envelope validates", req)
		}
		compiled, err := compileSchema(def.Parameters)
		if err != nil {
			t.Fatalf("compile parameters: %v", err)
		}
		for _, args := range []map[string]any{
			{"content": "hi"},
			{"content": "hi", "next": CommunicateNextSendAndContinue},
			{"content": "hi", "next": CommunicateNextSendAndEndTurn},
			{"content": "waiting on go test", "next": CommunicateNextLogQuietlyAndEndTurn},
			{"content": "hi", "output": map[string]any{"data": map[string]any{"k": 1}}},
			{"content": "hi", "output": map[string]any{"message": "", "data": map[string]any{}, "artifacts": []any{}}},
		} {
			if err := compiled.Validate(args); err != nil {
				t.Errorf("valid call %v rejected: %v", args, err)
			}
		}
		for _, args := range []map[string]any{
			{},
			{"output": map[string]any{}},
			{"content": "hi", "end_turn": true},
			{"content": "hi", "end_reason": "done"},
			{"content": "hi", "next": "invalid"},
			{"content": 3},
			{"content": "hi", "next": true},
			{"output": "nope"},
			{"output": map[string]any{"artifacts": []any{1}}},
		} {
			if err := compiled.Validate(args); err == nil {
				t.Errorf("invalid call %v accepted", args)
			}
		}
	}
	editFileSchemaCheck := func(hasScope bool) func(t *testing.T, def llm.ToolDefinition) {
		return func(t *testing.T, def llm.ToolDefinition) {
			t.Helper()
			props := def.Parameters["properties"].(map[string]any)
			if _, has := props["old_string"]; has {
				t.Fatalf("%s must not expose top-level old_string", def.Name)
			}
			if _, has := props["new_string"]; has {
				t.Fatalf("%s must not expose top-level new_string", def.Name)
			}
			if _, has := props["scope"]; has != hasScope {
				t.Fatalf("%s scope present=%v, want %v", def.Name, has, hasScope)
			}
			edits, ok := props["edits"].(map[string]any)
			if !ok || edits["type"] != "array" || edits["minItems"] != 1 {
				t.Fatalf("%s edits schema = %#v", def.Name, props["edits"])
			}
			items := edits["items"].(map[string]any)
			if items["additionalProperties"] != false {
				t.Fatalf("%s edits.items additionalProperties = %v, want false", def.Name, items["additionalProperties"])
			}
			itemProps := items["properties"].(map[string]any)
			for _, k := range []string{"old_string", "new_string", "replace_all"} {
				if _, ok := itemProps[k]; !ok {
					t.Fatalf("%s edits.items missing %q", def.Name, k)
				}
			}
		}
	}
	notesAgentSetSchemaCheck := func(t *testing.T, def llm.ToolDefinition) {
		t.Helper()
		props := def.Parameters["properties"].(map[string]any)
		content, ok := props["content"].(map[string]any)
		if !ok {
			t.Fatalf("content property missing or malformed: %v", props["content"])
		}
		desc, _ := content["description"].(string)
		if !strings.Contains(desc, "one string") {
			t.Errorf("content property description must say all parts go in one string, got: %q", desc)
		}
	}
	jobListSchemaCheck := func(t *testing.T, def llm.ToolDefinition) {
		t.Helper()
		props, ok := def.Parameters["properties"].(map[string]any)
		if !ok {
			t.Fatalf("job_list properties = %T, want map[string]any", def.Parameters["properties"])
		}
		status, ok := props["status"].(map[string]any)
		if !ok {
			t.Fatalf("job_list missing status property")
		}
		items, ok := status["items"].(map[string]any)
		if !ok {
			t.Fatalf("job_list status items = %T, want map[string]any", status["items"])
		}
		enum, ok := items["enum"].([]any)
		if !ok {
			t.Fatalf("job_list status enum = %T, want []any", items["enum"])
		}
		got := map[string]bool{}
		for _, value := range enum {
			if s, ok := value.(string); ok {
				got[s] = true
			}
		}
		if !got["command_exited_nonzero"] || !got["command_killed"] {
			t.Fatalf("job_list status enum = %v, want command_exited_nonzero and command_killed", enum)
		}
		want := map[string]bool{}
		for _, name := range appwire.JobListStatusFilterNames() {
			want[name] = true
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("job_list status enum = %v, want the declared filter set %v", enum, appwire.JobListStatusFilterNames())
		}
	}
	taskListSchemaCheck := func(t *testing.T, def llm.ToolDefinition) {
		t.Helper()
		params := def.Parameters
		props := params["properties"].(map[string]any)
		if _, has := props["action"]; has {
			t.Fatal("schema must not have an action property")
		}
		add, has := props["add"]
		if !has {
			t.Fatal("schema must have an add property")
		}
		addItems := add.(map[string]any)["items"].(map[string]any)
		addReq, ok := addItems["required"].([]string)
		if !ok || len(addReq) != 2 || addReq[0] != "description" || addReq[1] != "prompt" {
			t.Fatalf("add item required = %v, want [description prompt]", addItems["required"])
		}
		if addItems["additionalProperties"] != false {
			t.Fatalf("add item additionalProperties = %v, want false", addItems["additionalProperties"])
		}
		if _, has := addItems["properties"].(map[string]any)["brief"]; has {
			t.Fatal("add item schema must not accept a brief alias")
		}
		update, has := props["update"]
		if !has {
			t.Fatal("schema must have an update property")
		}
		updateItems := update.(map[string]any)["items"].(map[string]any)
		updateReq, ok := updateItems["required"].([]string)
		if !ok || len(updateReq) != 1 || updateReq[0] != "id" {
			t.Fatalf("update item required = %v, want [id]", updateItems["required"])
		}
		if updateItems["additionalProperties"] != false {
			t.Fatalf("update item additionalProperties = %v, want false", updateItems["additionalProperties"])
		}
		if _, has := updateItems["properties"].(map[string]any)["brief"]; has {
			t.Fatal("update item schema must not accept a brief alias")
		}
		if top, has := params["required"]; has {
			t.Fatalf("schema must not force-require add/update at top level: %v", top)
		}
		effortDef := DefTaskList([]string{"low", "medium", "high"})
		effortProps := effortDef.Parameters["properties"].(map[string]any)
		wantEffort := []string{"low", "medium", "high", "inherit"}
		for _, arrayName := range []string{"add", "update"} {
			arraySchema := effortProps[arrayName].(map[string]any)
			item := arraySchema["items"].(map[string]any)
			effortSchema := item["properties"].(map[string]any)["reasoning_effort"].(map[string]any)
			enum, ok := effortSchema["enum"].([]string)
			if !ok {
				t.Fatalf("%s reasoning_effort enum missing: %#v", arrayName, effortSchema)
			}
			if !reflect.DeepEqual(enum, wantEffort) {
				t.Fatalf("%s reasoning_effort enum = %v, want %v", arrayName, enum, wantEffort)
			}
		}
		descDef := DefTaskList(nil)
		wantDesc := "One `in_progress` task at a time; complete or defer the current one in the same `update` to switch."
		if !strings.Contains(descDef.Description, wantDesc) {
			t.Fatalf("DefTaskList description = %q, want to contain %q", descDef.Description, wantDesc)
		}
	}
	toolSearchSchemaCheck := func(t *testing.T, def llm.ToolDefinition) {
		t.Helper()
		if strings.TrimSpace(def.Description) == "" || strings.Contains(def.Description, "\n") {
			t.Fatalf("Description = %q, want compact 1-line description", def.Description)
		}
	}
	readTranscriptSchemaCheck := func(t *testing.T, def llm.ToolDefinition) {
		t.Helper()
		rp := def.Parameters["properties"].(map[string]any)
		format := rp["format"].(map[string]any)
		if _, has := format["default"]; has {
			t.Errorf("format must not declare schema default (rejected on artifact/hub refs), got %v", format["default"])
		}
		formatEnum := format["enum"].([]any)
		wantFormat := map[string]bool{"outline": true, "markdown": true, "jsonl": true}
		if len(formatEnum) != 4 {
			t.Errorf("format enum = %v, want outline|markdown|jsonl|null", formatEnum)
		}
		for _, value := range formatEnum {
			if value == nil {
				continue
			}
			f, ok := value.(string)
			if !ok || !wantFormat[f] {
				t.Errorf("unexpected format value %#v", value)
			}
		}
		for _, name := range []string{"format", "range", "expand_turn"} {
			types, ok := rp[name].(map[string]any)["type"].([]any)
			if !ok || len(types) != 2 || types[1] != "null" {
				t.Errorf("%s type = %#v, want nullable schema", name, rp[name].(map[string]any)["type"])
			}
		}
		expandDescription := rp["expand_turn"].(map[string]any)["description"].(string)
		for _, contract := range []string{"any semantic Turn N", "byte-paged", "transcript_v2_jsonl"} {
			if !strings.Contains(expandDescription, contract) {
				t.Errorf("expand_turn description = %q, want public contract %q", expandDescription, contract)
			}
		}
		if req, ok := def.Parameters["required"].([]string); ok && slices.Contains(req, "transcript_ref") {
			t.Errorf("read_transcript must leave transcript_ref optional, got required: %v", req)
		}
		outputMatch := rp["output_match"].(map[string]any)
		outputMatchTypes, ok := outputMatch["type"].([]any)
		if !ok || len(outputMatchTypes) != 2 || outputMatchTypes[0] != "string" || outputMatchTypes[1] != "null" || !strings.Contains(outputMatch["description"].(string), "RE2") {
			t.Errorf("output_match schema = %#v, want nullable RE2 string", outputMatch)
		}
		if outputMatch["maxLength"] != 65_536 {
			t.Errorf("output_match schema = %#v, want 65,536-character maxLength bound", outputMatch)
		}
		contextLines := rp["context_lines"].(map[string]any)
		contextLineTypes, ok := contextLines["type"].([]any)
		if !ok || len(contextLineTypes) != 2 || contextLineTypes[0] != "integer" || contextLineTypes[1] != "null" || contextLines["minimum"] != 0 || contextLines["maximum"] != 10 {
			t.Errorf("context_lines schema = %#v, want nullable integer 0..10", contextLines)
		}
		if _, has := contextLines["default"]; has {
			t.Errorf("context_lines must not declare schema default (requires output_match and rejected on hub refs), got %v", contextLines["default"])
		}
	}
	cases := []definitionSchemaCase{
		{
			name:                      "shell",
			def:                       DefShell(),
			additionalPropertiesFalse: true,
			presentProperties:         []string{"command", "description", "mode"},
			bannedProperties:          []string{"max_runtime_ms", "timeout_ms", "max_wait_ms", "block", "block_timeout_ms", "background"},
			propertyTypes:             map[string]string{"mode": "string"},
			descriptionBanned:         []string{"max_runtime", "runtime cap", "timeout"},
			check: func(t *testing.T, def llm.ToolDefinition) {
				t.Helper()
				props := def.Parameters["properties"].(map[string]any)
				mode := props["mode"].(map[string]any)
				want := []any{"foreground", "background", "detached"}
				if got := mode["enum"]; !reflect.DeepEqual(got, want) {
					t.Fatalf("mode enum = %#v, want %#v", got, want)
				}
				if got := mode["default"]; got != "foreground" {
					t.Fatalf("mode default = %v, want foreground", got)
				}

				noDetachDef := DefShellWithDetach(false, true)
				noDetachProps := noDetachDef.Parameters["properties"].(map[string]any)
				noDetachMode, ok := noDetachProps["mode"].(map[string]any)
				if !ok {
					t.Fatal("DefShellWithDetach(false) missing mode property")
				}
				wantNoDetach := []any{"foreground", "background"}
				if got := noDetachMode["enum"]; !reflect.DeepEqual(got, wantNoDetach) {
					t.Fatalf("DefShellWithDetach(false) mode enum = %#v, want %#v", got, wantNoDetach)
				}
				if got := noDetachMode["default"]; got != "foreground" {
					t.Fatalf("DefShellWithDetach(false) mode default = %v, want foreground", got)
				}
				noDetachDesc, _ := noDetachMode["description"].(string)
				if strings.TrimSpace(noDetachDesc) == "" {
					t.Fatal("DefShellWithDetach(false) mode description is empty")
				}
				if strings.Contains(noDetachDef.Description, "detached") || strings.Contains(noDetachDesc, "detached") {
					t.Fatalf("DefShellWithDetach(false) must omit unavailable detached mode from prose: desc=%q mode=%q", noDetachDef.Description, noDetachDesc)
				}
				for _, detach := range []bool{false, true} {
					variant := DefShellWithDetach(detach, true)
					for _, want := range []string{
						"retaining the output on disk for `read_transcript(transcript_ref=\"job:<job_id>\", output_match=...)`",
						"run commands bare",
						"piping through `head`/`tail`",
					} {
						if !strings.Contains(variant.Description, want) {
							t.Errorf("detach=%v shell description missing %q:\n%s", detach, want, variant.Description)
						}
					}
				}
				omitted := DefShellWithDetach(true, false)
				for _, want := range []string{
					"retaining the output on disk",
					"run commands bare",
				} {
					if !strings.Contains(omitted.Description, want) {
						t.Errorf("shell description missing %q:\n%s", want, omitted.Description)
					}
				}
				if strings.Contains(omitted.Description, "read_transcript") {
					t.Errorf("shell description must not name a tool the session cannot call:\n%s", omitted.Description)
				}
			},
		},
		{
			name:                      "delegate",
			def:                       DefDelegate(),
			strictFalse:               true,
			additionalPropertiesFalse: true,
			requiredExactly:           []string{"prompt"},
			presentProperties:         []string{"prompt", "task_list", "agent_type", "model", "reasoning_effort", "result_schema", "delegation_allowance", "watch_parent", "sandbox"},
			bannedProperties:          []string{"task", "background", "block", "block_timeout_ms", "max_wait_ms", "sandbox_net"},
			propertyTypes:             map[string]string{"prompt": "string", "task_list": "array", "watch_parent": "boolean", "sandbox": "string"},
			strictZeroProperties:      []string{"delegation_allowance"},
			descriptionContains:       []string{"delegate_id", "delegate_send(to=<delegate_id>)", "watch_parent=true"},
			descriptionBanned:         []string{"job_id", "started job", "send_and_end_turn", "log_quietly_and_end_turn"},
			check: func(t *testing.T, def llm.ToolDefinition) {
				t.Helper()
				props := def.Parameters["properties"].(map[string]any)
				configured := DefDelegateWithSandbox(agentTypes, DelegateSandboxSchema{
					Available: true,
					Modes:     []string{"off", "read-only", "workspace-write", "restricted"},
				})
				if configured.Name != "delegate" {
					t.Fatalf("configured name = %q, want delegate", configured.Name)
				}
				if configured.Strict == nil || *configured.Strict {
					t.Fatalf("configured Strict = %v, want false", configured.Strict)
				}
				configuredProps := configured.Parameters["properties"].(map[string]any)
				at := configuredProps["agent_type"].(map[string]any)
				enum := at["enum"].([]string)
				if len(enum) != 2 || enum[0] != "explorer" || enum[1] != "implementer" {
					t.Errorf("agent_type enum = %v, want [explorer implementer]", enum)
				}
				agentTypes[0] = "mutated"
				if enum[0] != "explorer" {
					t.Errorf("agent_type enum was not copied: %v", enum)
				}
				effortEnum := configuredProps["reasoning_effort"].(map[string]any)["enum"].([]string)
				wantEffortEnum := []string{"minimal", "low", "medium", "high", "xhigh", "max", "none"}
				if !reflect.DeepEqual(effortEnum, wantEffortEnum) {
					t.Errorf("reasoning_effort enum = %v, want %v", effortEnum, wantEffortEnum)
				}
				resultDesc := props["result_schema"].(map[string]any)["description"].(string)
				for _, want := range []string{"resumed", "structured_result", "structured_result_reason"} {
					if !strings.Contains(resultDesc, want) {
						t.Fatalf("result_schema description = %q, want %q", resultDesc, want)
					}
				}
				watchParent := props["watch_parent"].(map[string]any)
				if desc, _ := watchParent["description"].(string); strings.TrimSpace(desc) == "" {
					t.Fatal("watch_parent description is empty")
				}
				sb := props["sandbox"].(map[string]any)
				enumSandbox, ok := sb["enum"].([]string)
				if !ok {
					t.Fatalf("sandbox enum = %T, want []string", sb["enum"])
				}
				wantSandbox := []string{
					"off",
					"read-only", "read-only+nonet",
					"workspace-write", "workspace-write+nonet",
					"restricted", "restricted+nonet",
					"nonet",
				}
				if !reflect.DeepEqual(enumSandbox, wantSandbox) {
					t.Errorf("sandbox enum = %v, want %v", enumSandbox, wantSandbox)
				}
				sbDesc, _ := sb["description"].(string)
				if !strings.Contains(sbDesc, "at least as confining") {
					t.Errorf("sandbox description must explain the no-escalation floor, got %q", sbDesc)
				}
				for _, want := range []string{"read-only", "workspace-write", "restricted", "no writes", "working tree", "+nonet"} {
					if !strings.Contains(sbDesc, want) {
						t.Errorf("sandbox description must define the modes (missing %q), got %q", want, sbDesc)
					}
				}
				configuredSB, ok := configuredProps["sandbox"].(map[string]any)
				if !ok {
					t.Fatalf("configured sandbox = %T, want map[string]any", configuredProps["sandbox"])
				}
				if got, ok := configuredSB["enum"].([]string); !ok || !reflect.DeepEqual(got, wantSandbox) {
					t.Errorf("configured sandbox enum = %v, want %v", configuredSB["enum"], wantSandbox)
				}
				if _, hasOneOf := def.Parameters["oneOf"]; hasOneOf {
					t.Fatal("DefDelegate must not carry a oneOf constraint")
				}
				if _, has := props["agent_type"].(map[string]any)["enum"]; has {
					t.Errorf("agent_type must have no enum when no types are available")
				}
				configuredWatchParent, ok := configuredProps["watch_parent"].(map[string]any)
				if !ok {
					t.Fatalf("configured watch_parent = %T, want map[string]any", configuredProps["watch_parent"])
				}
				if got, _ := configuredWatchParent["type"].(string); got != "boolean" {
					t.Errorf("configured watch_parent type = %q, want boolean", got)
				}
				if desc, _ := configuredWatchParent["description"].(string); strings.TrimSpace(desc) == "" {
					t.Fatal("configured watch_parent description is empty")
				}
				if !strings.Contains(configured.Description, "watch_parent=true") {
					t.Errorf("configured delegate description = %q, want watch_parent=true", configured.Description)
				}
				for _, leaked := range []string{"send_and_end_turn", "log_quietly_and_end_turn"} {
					if strings.Contains(configured.Description, leaked) {
						t.Fatalf("configured delegate description must not teach observer reporting (%q): %q", leaked, configured.Description)
					}
				}
				noSandbox := DefDelegateWithSandbox(nil, DelegateSandboxSchema{Available: false})
				if _, has := noSandbox.Parameters["properties"].(map[string]any)["sandbox"]; has {
					t.Fatal("delegate schema must omit sandbox property when unavailable")
				}
				if strings.Contains(strings.ToLower(noSandbox.Description), "sandbox") {
					t.Fatalf("delegate description must not announce unavailable sandboxing: %q", noSandbox.Description)
				}
				withModel := DefDelegateWithSandbox(nil, DelegateSandboxSchema{
					Available:        true,
					Modes:            []string{"off"},
					ModelDescription: "Verified at startup (snapshot v1): openai/gpt-5, vertex/gemini-2.5.",
				})
				if got := withModel.Parameters["properties"].(map[string]any)["model"].(map[string]any)["description"].(string); !strings.Contains(got, "openai/gpt-5") {
					t.Fatalf("model description = %q", got)
				}
				withoutModel := DefDelegateWithSandbox(nil, DelegateSandboxSchema{
					ModelDescription: "Verified at startup (snapshot v1): openai/gpt-5.",
				})
				if got := withoutModel.Parameters["properties"].(map[string]any)["model"].(map[string]any)["description"].(string); !strings.Contains(got, "openai/gpt-5") {
					t.Fatalf("model description = %q", got)
				}
				prompt := props["prompt"].(map[string]any)
				if desc, _ := prompt["description"].(string); desc == "" {
					t.Error("prompt must carry a description; it is the only input the delegate sees")
				}
				tl := props["task_list"].(map[string]any)
				if desc, _ := tl["description"].(string); desc == "" {
					t.Error("task_list must carry a description")
				}
				items := tl["items"].(map[string]any)
				if items["type"] != "object" {
					t.Errorf("task_list items type = %v, want object", items["type"])
				}
				itemProps := items["properties"].(map[string]any)
				for _, p := range []string{"title", "prompt", "reasoning_effort", "type"} {
					if _, ok := itemProps[p]; !ok {
						t.Errorf("task_list item missing property %q", p)
					}
				}
				req := items["required"].([]string)
				if len(req) != 2 || req[0] != "title" || req[1] != "prompt" {
					t.Errorf("task_list item required = %v, want [title prompt]", req)
				}
				if items["additionalProperties"] != false {
					t.Errorf("task_list items additionalProperties = %v, want false", items["additionalProperties"])
				}
				acceptedEffortEnum := llm.AcceptedReasoningEfforts()
				bareEffortEnum := props["reasoning_effort"].(map[string]any)["enum"].([]string)
				if !reflect.DeepEqual(bareEffortEnum, acceptedEffortEnum) {
					t.Fatalf("reasoning_effort enum = %v, want %v", bareEffortEnum, acceptedEffortEnum)
				}
				taskList := props["task_list"].(map[string]any)["items"].(map[string]any)
				bareTaskEnum := taskList["properties"].(map[string]any)["reasoning_effort"].(map[string]any)["enum"].([]string)
				wantTaskEnum := append(slices.Clone(acceptedEffortEnum), "inherit")
				if !reflect.DeepEqual(bareTaskEnum, wantTaskEnum) {
					t.Fatalf("task_list reasoning_effort enum = %v, want %v", bareTaskEnum, wantTaskEnum)
				}
			},
		},
		{
			name:                      "delegate_send",
			def:                       DefDelegateSend(),
			additionalPropertiesFalse: true,
			requiredContains:          []string{"to", "content"},
			exactProperties:           []string{"content", "max_wait_ms", "to"},
			bannedProperties:          []string{"target", "on_finished", "on_idle", "background", "block", "block_timeout_ms"},
			strictZeroProperties:      []string{"max_wait_ms"},
			descriptionContains:       []string{"dlg_..."},
			check: func(t *testing.T, def llm.ToolDefinition) {
				t.Helper()
				renamed := DefDelegateSendNamed("submit_report")
				if !strings.Contains(renamed.Description, "submit_report") || strings.Contains(renamed.Description, DefaultResultToolName) {
					t.Fatalf("DefDelegateSendNamed did not propagate result tool name: %q", renamed.Description)
				}
				props := def.Parameters["properties"].(map[string]any)
				combined := def.Description + "\n" + props["to"].(map[string]any)["description"].(string)
				for _, banned := range []string{"job_send_message", "watched", "main"} {
					if strings.Contains(combined, banned) {
						t.Fatalf("delegate_send description must not contain %q: %q", banned, combined)
					}
				}
			},
		},
		{
			name:                      "job_stop",
			def:                       DefJobStop(),
			additionalPropertiesFalse: true,
			bannedProperties:          []string{"background", "block", "block_timeout_ms"},
			strictZeroProperties:      []string{"max_wait_ms"},
		},
		{
			name:        "task_list",
			def:         DefTaskList([]string{"low", "high"}),
			strictFalse: true,
			check:       taskListSchemaCheck,
		},
		{
			name:                      "communicate",
			def:                       DefCommunicate(),
			strictFalse:               true,
			additionalPropertiesFalse: true,
			requiredExactly:           []string{"content"},
			exactProperties:           []string{"content", "next", "output"},
			check:                     communicateSchemaCheck,
		},
		{
			name:                      "submit_report",
			def:                       DefCommunicateNamed("submit_report"),
			strictFalse:               true,
			additionalPropertiesFalse: true,
			requiredExactly:           []string{"content"},
			exactProperties:           []string{"content", "next", "output"},
			check:                     communicateSchemaCheck,
		},
		{
			name:                "job_list",
			def:                 DefJobList(),
			strictFalse:         true,
			descriptionContains: []string{"command_exited_nonzero", "command_killed", `next="send_and_end_turn"`, "audit or diagnosis"},
			check:               jobListSchemaCheck,
		},
		{
			name:        "job_status",
			def:         DefJobStatus(),
			strictFalse: true,
		},
		{
			name:              "find_session_transcripts",
			def:               DefFindSessionTranscripts(),
			strictFalse:       true,
			bannedProperties:  []string{"transcript_ref"},
			presentProperties: []string{"query", "children_of", "kind", "has_children", "min_turns", "max_turns", "updated_after", "updated_before", "scope", "limit"},
		},
		{
			name:                "read_transcript",
			def:                 DefReadTranscript(),
			strictFalse:         true,
			presentProperties:   []string{"transcript_ref", "format", "range", "expand_turn", "offset_bytes", "output_match", "context_lines"},
			bannedProperties:    []string{"source", "attempt_id", "body", "max_bytes"},
			descriptionContains: []string{"fixed 16 KiB", "session ref", "job:", "artifact:", "output_match", "context_lines", "retained_start_bytes", "job_status"},
			descriptionBanned:   []string{"read_session_transcript", "api_log", "max_bytes"},
			check:               readTranscriptSchemaCheck,
		},
		{
			name:                      "edit_file",
			def:                       DefEditFile(),
			additionalPropertiesFalse: true,
			requiredContains:          []string{"file_path", "edits"},
			bannedProperties:          []string{"old_string", "new_string"},
			check:                     editFileSchemaCheck(false),
		},
		{
			name:                      "memory_edit",
			def:                       DefMemoryEdit(),
			additionalPropertiesFalse: true,
			requiredContains:          []string{"file_path", "edits", "scope"},
			bannedProperties:          []string{"old_string", "new_string"},
			check:                     editFileSchemaCheck(true),
		},
		{
			name:                      "tool_search",
			def:                       DefToolSearch(),
			strictFalse:               true,
			additionalPropertiesFalse: true,
			propertyTypes:             map[string]string{"names": "array", "query": "string"},
			check:                     toolSearchSchemaCheck,
		},
		{
			name:                "notes_agent_set",
			def:                 DefNotesAgentSet(),
			descriptionContains: []string{"single `content` string", `"Now:"`, `"Next:"`, "separate lines"},
			check:               notesAgentSetSchemaCheck,
		},
		{
			name:            "update_goal",
			def:             DefUpdateGoal(),
			requiredExactly: []string{"status"},
			propertyTypes:   map[string]string{"status": "string"},
			check: func(t *testing.T, def llm.ToolDefinition) {
				t.Helper()
				enum, ok := def.Parameters["properties"].(map[string]any)["status"].(map[string]any)["enum"].([]string)
				if !ok {
					t.Fatalf("status enum = %T, want []string", def.Parameters["properties"].(map[string]any)["status"].(map[string]any)["enum"])
				}
				if !slices.Contains(enum, "complete") || !slices.Contains(enum, "blocked") {
					t.Fatalf("status enum = %v, want complete and blocked", enum)
				}
			},
		},
		{
			name:                      "job_watch",
			def:                       DefJobWatch([]string{"communicate", "job.notification"}),
			strictFalse:               true,
			additionalPropertiesFalse: true,
			requiredExactly:           []string{"operation"},
			presentProperties:         []string{"operation", "watch_id", "source", "output_match", "progress_interval_ms", "events", "event_filter", "every", "after_seconds", "repeat_seconds", "note"},
			bannedProperties:          []string{"target", "send", "clear"},
			nullableProperties:        []string{"output_match", "events", "event_filter", "source", "after_seconds", "repeat_seconds", "note"},
			descriptionContains: []string{
				"communicate", "job.notification", "source you can observe", "Delivery is implicit",
				`next="send_and_end_turn"`, `next="log_quietly_and_end_turn"`,
			},
			descriptionBanned: []string{"send.to", "target=", "`*`", "watched"},
			check: func(t *testing.T, def llm.ToolDefinition) {
				t.Helper()
				none := DefJobWatch(nil)
				if none.Name != "job_watch" {
					t.Fatalf("Name = %q, want job_watch", none.Name)
				}
				if !strings.Contains(none.Description, "none available this session") {
					t.Fatalf("nil kinds should read 'none available this session':\n%s", none.Description)
				}
				some := DefJobWatch([]string{"a", "b"})
				if !strings.Contains(some.Description, "available: a, b") {
					t.Fatalf("kinds should interpolate 'a, b':\n%s", some.Description)
				}
				if strings.Contains(some.Description, "none available this session") {
					t.Fatal("non-empty kinds should not say 'none available this session'")
				}
				props := def.Parameters["properties"].(map[string]any)
				source := props["source"].(map[string]any)
				if _, has := source["default"]; has {
					t.Fatalf("source must not declare schema default (timer-only default), got %v", source["default"])
				}
				sourceDesc := source["description"].(string)
				for _, want := range []string{"self", "parent", "job_id", "dlg_..."} {
					if !strings.Contains(sourceDesc, want) {
						t.Fatalf("source description = %q, want %q", sourceDesc, want)
					}
				}
				if _, has := props["every"].(map[string]any)["default"]; has {
					t.Fatalf("every must not declare schema default, got %v", props["every"].(map[string]any)["default"])
				}
			},
		},
		{
			name:                      "manage_worktree",
			def:                       DefManageWorktree(),
			additionalPropertiesFalse: true,
			requiredExactly:           []string{"operation"},
			presentProperties:         []string{"operation", "name", "base_ref", "path", "force", "force_dirty", "delete_branch", "id", "limit", "offset"},
			propertyTypes:             map[string]string{"force": "boolean", "delete_branch": "boolean", "limit": "integer", "offset": "integer"},
			check: func(t *testing.T, def llm.ToolDefinition) {
				t.Helper()
				props := def.Parameters["properties"].(map[string]any)
				opEnum, ok := props["operation"].(map[string]any)["enum"].([]string)
				if !ok {
					t.Fatalf("operation enum = %T, want []string", props["operation"].(map[string]any)["enum"])
				}
				wantEnum := map[string]bool{"create": true, "list": true, "switch": true, "adopt": true, "exit": true, "remove": true, "sweep": true, "unlock": true, "dispose": true}
				if len(opEnum) != len(wantEnum) {
					t.Errorf("operation enum = %v, want exactly %v", opEnum, wantEnum)
				}
				for _, v := range opEnum {
					if !wantEnum[v] {
						t.Errorf("unexpected operation enum value %q", v)
					}
				}
				limitProp := props["limit"].(map[string]any)
				if limitProp["maximum"] != 15 || limitProp["minimum"] != 1 {
					t.Errorf("limit property = %v, want integer type with min 1, max 15", props["limit"])
				}
				offsetProp := props["offset"].(map[string]any)
				if offsetProp["minimum"] != 0 {
					t.Errorf("offset property = %v, want integer type with min 0", props["offset"])
				}
				desc := strings.ToLower(def.Description)
				for _, phrase := range []string{"isolated", "parallel", "risky"} {
					if !strings.Contains(desc, phrase) {
						t.Errorf("description missing usage-policy phrase %q; got: %s", phrase, def.Description)
					}
				}
			},
		},
		{
			name:                      "ask_user",
			def:                       DefAskUser(),
			strictFalse:               true,
			additionalPropertiesFalse: true,
			requiredExactly:           []string{"questions"},
			descriptionContains:       []string{"`communicate`", "[answers]"},
			check: func(t *testing.T, def llm.ToolDefinition) {
				t.Helper()
				params := def.Parameters
				qs := params["properties"].(map[string]any)["questions"].(map[string]any)
				if qs["minItems"] != 1 || qs["maxItems"] != 4 {
					t.Fatalf("questions bounds = %v/%v", qs["minItems"], qs["maxItems"])
				}
				item := qs["items"].(map[string]any)
				props := item["properties"].(map[string]any)
				for _, k := range []string{"header", "question", "options", "multi_select", "why", "if_unanswered"} {
					if _, ok := props[k]; !ok {
						t.Fatalf("missing question property %q", k)
					}
				}
				if props["header"].(map[string]any)["type"] != "string" {
					t.Fatal("header is not a string")
				}
				if _, ok := props["header"].(map[string]any)["maxLength"]; ok {
					t.Fatal("header must not have a hard maxLength")
				}
				opts := props["options"].(map[string]any)
				if opts["minItems"] != 2 || opts["maxItems"] != 5 {
					t.Fatalf("options bounds = %v/%v", opts["minItems"], opts["maxItems"])
				}
				optItems := opts["items"].(map[string]any)
				optProps := optItems["properties"].(map[string]any)
				for _, k := range []string{"label", "description", "recommended"} {
					if _, ok := optProps[k]; !ok {
						t.Fatalf("missing option property %q", k)
					}
				}
				if _, ok := optProps["detail"]; ok {
					t.Fatal("option detail text is the description property; detail is the pre-2026-12-04 key")
				}
				if req := optItems["required"].([]string); !reflect.DeepEqual(req, []string{"label", "description"}) {
					t.Fatalf("option required = %v", req)
				}
				req := item["required"].([]string)
				want := []string{"question", "options"}
				if !reflect.DeepEqual(req, want) {
					t.Fatalf("required = %v, want %v", req, want)
				}
				renamed := DefAskUserNamed("submit_report")
				if !strings.Contains(renamed.Description, "`submit_report`") || strings.Contains(renamed.Description, DefaultResultToolName) {
					t.Fatalf("DefAskUserNamed did not propagate result tool name: %q", renamed.Description)
				}
			},
		},
		{
			name:                      "model_list",
			def:                       DefModelList(),
			additionalPropertiesFalse: true,
			check: func(t *testing.T, def llm.ToolDefinition) {
				t.Helper()
				props := def.Parameters["properties"].(map[string]any)
				for _, tc := range []struct {
					param string
					deflt int
				}{
					{"max_count", modelavailability.DefaultInlineMaxCount},
					{"max_bytes", modelavailability.DefaultInlineMaxBytes},
				} {
					prop, ok := props[tc.param].(map[string]any)
					if !ok {
						t.Fatalf("model_list missing %s property; got properties: %v", tc.param, props)
					}
					if bound, ok := prop["maximum"].(int); !ok || bound != tc.deflt {
						t.Errorf("model_list %s maximum = %v (%T), want the enforced bound %d", tc.param, prop["maximum"], prop["maximum"], tc.deflt)
					}
					if _, has := prop["default"]; has {
						t.Errorf("model_list %s must not declare schema default (rejected on hub reads), got %v", tc.param, prop["default"])
					}
					desc, _ := prop["description"].(string)
					if !descriptionMentions(desc, tc.deflt) {
						t.Errorf("model_list %s description should document the default of %d, got: %q", tc.param, tc.deflt, desc)
					}
				}
				maxBytesProp, ok := props["max_bytes"].(map[string]any)
				if !ok {
					t.Fatalf("missing max_bytes prop")
				}
				if minBytes, ok := maxBytesProp["minimum"].(int); !ok || minBytes != 512 {
					t.Errorf("model_list max_bytes minimum = %v, want 512", maxBytesProp["minimum"])
				}
			},
		},
		{
			name: "grep",
			def:  DefGrep(),
			check: func(t *testing.T, def llm.ToolDefinition) {
				t.Helper()
				props := def.Parameters["properties"].(map[string]any)
				cl, ok := props["context_lines"].(map[string]any)
				if !ok {
					t.Fatalf("grep missing context_lines property; got properties: %v", props)
				}
				if cl["type"] != "integer" {
					t.Errorf("context_lines type = %v, want integer", cl["type"])
				}
				if cl["default"] != 0 {
					t.Errorf("context_lines default = %v, want 0", cl["default"])
				}
				desc, _ := cl["description"].(string)
				if !strings.Contains(desc, "0-10") {
					t.Errorf("context_lines description should document the 0-10 range, got: %q", desc)
				}
				if !strings.Contains(strings.ToLower(desc), "context") {
					t.Errorf("context_lines description should mention context lines, got: %q", desc)
				}
				mr, ok := props["max_results"].(map[string]any)
				if !ok {
					t.Fatalf("grep missing max_results property; got properties: %v", props)
				}
				if mr["type"] != "integer" {
					t.Errorf("max_results type = %v, want integer", mr["type"])
				}
				if mr["default"] != execenv.DefaultGrepMaxResults {
					t.Errorf("max_results default = %v, want %d", mr["default"], execenv.DefaultGrepMaxResults)
				}
			},
		},
		{
			name: "read_file",
			def:  DefReadFile(),
			check: func(t *testing.T, def llm.ToolDefinition) {
				t.Helper()
				props := def.Parameters["properties"].(map[string]any)
				offset, ok := props["offset"].(map[string]any)
				if !ok {
					t.Fatalf("read_file missing offset property; got properties: %v", props)
				}
				limit, ok := props["limit"].(map[string]any)
				if !ok {
					t.Fatalf("read_file missing limit property; got properties: %v", props)
				}
				offsetDesc, _ := offset["description"].(string)
				limitDesc, _ := limit["description"].(string)
				if _, has := offset["default"]; has {
					t.Errorf("offset must not declare schema default, got %v", offset["default"])
				}
				if !strings.Contains(offsetDesc, "1-based") || !strings.Contains(offsetDesc, "negative") {
					t.Errorf("offset description should document a 1-based start line and negative tail reads, got: %q", offsetDesc)
				}
				if _, has := limit["default"]; has {
					t.Errorf("limit must not declare schema default, got %v", limit["default"])
				}
				if !descriptionMentions(limitDesc, 2000) || !descriptionMentions(limitDesc, execenv.DefaultReadLines) || !strings.Contains(limitDesc, "48 KB") || !strings.Contains(limitDesc, "uncut") {
					t.Errorf("limit description should document the default of %d (~48 KB cap) and the limit=1 uncut escape, got: %q", execenv.DefaultReadLines, limitDesc)
				}
				vp, ok := props["vision_prompt"].(map[string]any)
				if !ok {
					t.Fatalf("read_file missing vision_prompt property; got properties: %v", props)
				}
				if vp["type"] != "string" {
					t.Errorf("vision_prompt type = %v, want string", vp["type"])
				}
				if desc, _ := vp["description"].(string); !strings.Contains(desc, "Image/PDF") {
					t.Errorf("vision_prompt description should scope itself to image/PDF reads, got: %q", desc)
				}
				if _, has := props["intent"]; has {
					t.Errorf("DefReadFile must not define its own intent property (vision prose moved to vision_prompt); got: %v", props["intent"])
				}
				if !strings.Contains(def.Description, "vision_prompt") {
					t.Errorf("read_file description should direct image/PDF asks to vision_prompt, got: %q", def.Description)
				}
				regProps, ok := WithIntentParameter(def).Parameters["properties"].(map[string]any)
				if !ok {
					t.Fatalf("registered read_file properties = %T, want map[string]any", WithIntentParameter(def).Parameters["properties"])
				}
				intent, ok := regProps["intent"].(map[string]any)
				if !ok {
					t.Fatalf("registered read_file missing injected intent; got properties: %v", regProps)
				}
				if desc, _ := intent["description"].(string); desc != toolIntentDescription {
					t.Errorf("read_file intent should carry the generic tool-intent description, got: %q", desc)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			def := tc.def
			if def.Name != tc.name {
				t.Fatalf("name = %q, want %q", def.Name, tc.name)
			}
			if tc.strictFalse && (def.Strict == nil || *def.Strict) {
				t.Fatalf("Strict = %v, want false", def.Strict)
			}
			if tc.additionalPropertiesFalse && def.Parameters["additionalProperties"] != false {
				t.Errorf("additionalProperties = %v, want false", def.Parameters["additionalProperties"])
			}
			props, ok := def.Parameters["properties"].(map[string]any)
			if !ok {
				t.Fatalf("properties = %T, want map[string]any", def.Parameters["properties"])
			}
			if tc.requiredExactly != nil {
				raw, ok := def.Parameters["required"].([]string)
				if !ok || !reflect.DeepEqual(raw, tc.requiredExactly) {
					t.Errorf("required = %v (%T), want %v", def.Parameters["required"], def.Parameters["required"], tc.requiredExactly)
				}
			}
			if tc.requiredContains != nil {
				required(t, def, tc.name, tc.requiredContains)
			}
			if tc.exactProperties != nil {
				if got := slices.Sorted(maps.Keys(props)); !slices.Equal(got, tc.exactProperties) {
					t.Errorf("properties = %v, want exactly %v", got, tc.exactProperties)
				}
			}
			for _, name := range tc.presentProperties {
				if _, ok := props[name]; !ok {
					t.Errorf("%s missing param %q", tc.name, name)
				}
			}
			for _, name := range tc.bannedProperties {
				if _, ok := props[name]; ok {
					t.Errorf("%s must not expose param %q", tc.name, name)
				}
			}
			for name, want := range tc.propertyTypes {
				prop, ok := props[name].(map[string]any)
				if !ok {
					t.Errorf("%s property %q = %T, want map[string]any", tc.name, name, props[name])
					continue
				}
				if got, _ := prop["type"].(string); got != want {
					t.Errorf("%s %s type = %q, want %q", tc.name, name, got, want)
				}
			}
			for _, name := range tc.nullableProperties {
				prop, ok := props[name].(map[string]any)
				if !ok {
					t.Errorf("%s property %q = %T, want map[string]any", tc.name, name, props[name])
					continue
				}
				types, _ := prop["type"].([]string)
				if len(types) != 2 || types[1] != "null" {
					t.Errorf("%s %s type = %v, want nullable", tc.name, name, prop["type"])
				}
			}
			for _, name := range tc.strictZeroProperties {
				prop, ok := props[name].(map[string]any)
				if !ok {
					t.Errorf("%s missing param %q", tc.name, name)
					continue
				}
				if typ, _ := prop["type"].(string); typ != "integer" {
					t.Errorf("%s %s type = %q, want integer", tc.name, name, typ)
				}
				for _, banned := range []string{"minimum", "maximum", "default"} {
					if _, ok := prop[banned]; ok {
						t.Errorf("%s %s must not have keyword %q", tc.name, name, banned)
					}
				}
				if desc, _ := prop["description"].(string); strings.TrimSpace(desc) == "" {
					t.Errorf("%s %s must document its rule in description", tc.name, name)
				}
			}
			for _, want := range tc.descriptionContains {
				if !strings.Contains(def.Description, want) {
					t.Errorf("%s description missing %q: %q", tc.name, want, def.Description)
				}
			}
			for _, banned := range tc.descriptionBanned {
				if strings.Contains(def.Description, banned) {
					t.Errorf("%s description must not contain %q: %q", tc.name, banned, def.Description)
				}
			}
			if tc.check != nil {
				tc.check(t, def)
			}
		})
	}
}

const exactTypedSchemaNumber = json.Number("9007199254740993")

type typedSchemaStruct struct {
	Entry map[string]any `json:"entry"`
}

type typedNestedObjectSchema struct {
	Type    string         `json:"type"`
	Default map[string]any `json:"default"`
}

func TestCloneSchemaMapTypedContainerIsolation(t *testing.T) {
	t.Parallel()

	newEntry := func() map[string]any {
		return map[string]any{
			"marker": "original",
			"number": exactTypedSchemaNumber,
			"float":  float64(1.25),
		}
	}
	cases := []struct {
		name  string
		value func(map[string]any) any
	}{
		{name: "typed map", value: func(entry map[string]any) any {
			return map[string]map[string]any{"entry": entry}
		}},
		{name: "typed slice", value: func(entry map[string]any) any {
			return []map[string]any{entry}
		}},
		{name: "typed array", value: func(entry map[string]any) any {
			return [1]map[string]any{entry}
		}},
		{name: "struct", value: func(entry map[string]any) any {
			return typedSchemaStruct{Entry: entry}
		}},
		{name: "pointer", value: func(entry map[string]any) any {
			return &typedSchemaStruct{Entry: entry}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sourceEntry := newEntry()
			clone := CloneSchemaMap(map[string]any{"container": tc.value(sourceEntry)})
			assertTypedSchemaContainerContents(t, clone["container"], "original")

			sourceEntry["marker"] = "source-mutated"
			assertTypedSchemaContainerContents(t, clone["container"], "original")

			replaceTypedSchemaMarker(t, clone["container"], "clone-mutated")
			if got := sourceEntry["marker"]; got != "source-mutated" {
				t.Errorf("source marker after clone mutation = %#v, want source-mutated", got)
			}
			assertTypedSchemaContainerContents(t, clone["container"], "clone-mutated")
		})
	}

	t.Run("nil and empty values", func(t *testing.T) {
		if got := CloneSchemaMap(nil); got != nil {
			t.Fatalf("CloneSchemaMap(nil) = %#v, want nil", got)
		}
		empty := CloneSchemaMap(map[string]any{})
		if empty == nil || len(empty) != 0 {
			t.Fatalf("CloneSchemaMap(empty) = %#v, want non-nil empty map", empty)
		}

		var typedNil []typedSchemaStruct
		clone := CloneSchemaMap(map[string]any{
			"typed_nil":   typedNil,
			"typed_empty": map[string]typedSchemaStruct{},
			"nil":         nil,
		})
		assertTypedSchemaJSON(t, clone["typed_nil"], "null")
		assertTypedSchemaJSON(t, clone["typed_empty"], "{}")
		assertTypedSchemaJSON(t, clone["nil"], "null")
	})

	t.Run("unserializable container fallback", func(t *testing.T) {
		unserializable := map[string]func(){"first": func() {}}
		clone := CloneSchemaMap(map[string]any{"container": unserializable})
		got, ok := clone["container"].(map[string]func())
		if !ok {
			t.Fatalf("unserializable fallback type = %T, want map[string]func()", clone["container"])
		}
		unserializable["second"] = func() {}
		if len(got) != 2 {
			t.Fatalf("unserializable fallback no longer returns the source value: len = %d, want 2", len(got))
		}
	})
}

func TestWithIntentParameterTypedSchemaIsolation(t *testing.T) {
	t.Parallel()

	sourceDefault := map[string]any{
		"marker": "original",
		"number": exactTypedSchemaNumber,
		"float":  float64(1.25),
	}
	decorated := WithIntentParameter(llm.ToolDefinition{
		Name: "typed_schema",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"payload": typedNestedObjectSchema{
					Type:    "object",
					Default: sourceDefault,
				},
			},
		},
	})
	if _, err := compileSchema(decorated.Parameters); err != nil {
		t.Fatalf("compile valid typed nested schema: %v", err)
	}

	semantic := typedSchemaSemanticValue(t, decorated.Parameters)
	root := typedSchemaObject(t, semantic)
	properties := typedSchemaObject(t, root["properties"])
	if _, ok := properties["payload"]; !ok {
		t.Fatal("decorated schema lost the typed payload property")
	}
	if _, ok := properties["intent"]; !ok {
		t.Fatal("decorated schema did not add the intent property")
	}
	assertTypedSchemaContainerContents(t, properties["payload"], "original")

	sourceDefault["marker"] = "source-mutated"
	assertTypedSchemaContainerContents(t, decorated.Parameters, "original")

	replaceTypedSchemaMarker(t, decorated.Parameters, "clone-mutated")
	if got := sourceDefault["marker"]; got != "source-mutated" {
		t.Errorf("source marker after decorated clone mutation = %#v, want source-mutated", got)
	}
	assertTypedSchemaContainerContents(t, decorated.Parameters, "clone-mutated")
}

func assertTypedSchemaContainerContents(t *testing.T, value any, wantMarker string) {
	t.Helper()

	semantic := typedSchemaSemanticValue(t, value)
	entry, ok := findTypedSchemaMarker(semantic)
	if !ok {
		t.Fatalf("semantic value %#v has no marker entry", semantic)
	}
	if got := entry["marker"]; got != wantMarker {
		t.Errorf("marker = %#v, want %q", got, wantMarker)
	}
	number, ok := entry["number"].(json.Number)
	if !ok {
		t.Errorf("number type = %T, want json.Number", entry["number"])
		return
	}
	if number != exactTypedSchemaNumber {
		t.Errorf("number = %q, want %q", number, exactTypedSchemaNumber)
	}
	float, ok := entry["float"].(json.Number)
	if !ok {
		t.Errorf("semantic float type = %T, want json.Number", entry["float"])
		return
	}
	if float != json.Number("1.25") {
		t.Errorf("semantic float = %q, want 1.25", float)
	}
}

func typedSchemaSemanticValue(t *testing.T, value any) any {
	t.Helper()

	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal semantic schema value: %v", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var semantic any
	if err := decoder.Decode(&semantic); err != nil {
		t.Fatalf("decode semantic schema value: %v", err)
	}
	return semantic
}

func typedSchemaObject(t *testing.T, value any) map[string]any {
	t.Helper()

	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("semantic schema value type = %T, want object", value)
	}
	return object
}

func findTypedSchemaMarker(value any) (map[string]any, bool) {
	switch value := value.(type) {
	case map[string]any:
		if _, ok := value["marker"]; ok {
			return value, true
		}
		for _, child := range value {
			if entry, ok := findTypedSchemaMarker(child); ok {
				return entry, true
			}
		}
	case []any:
		for _, child := range value {
			if entry, ok := findTypedSchemaMarker(child); ok {
				return entry, true
			}
		}
	}
	return nil, false
}

func replaceTypedSchemaMarker(t *testing.T, value any, replacement string) {
	t.Helper()

	if !replaceTypedSchemaMarkerValue(reflect.ValueOf(value), replacement) {
		t.Fatal("clone contains no mutable marker")
	}
}

func replaceTypedSchemaMarkerValue(value reflect.Value, replacement string) bool {
	if !value.IsValid() {
		return false
	}
	for value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return false
		}
		value = value.Elem()
	}

	switch value.Kind() {
	case reflect.Map:
		for _, key := range value.MapKeys() {
			child := value.MapIndex(key)
			if key.Kind() == reflect.String && key.String() == "marker" {
				replacementValue := reflect.ValueOf(replacement)
				if replacementValue.Type().AssignableTo(value.Type().Elem()) {
					value.SetMapIndex(key, replacementValue)
					return true
				}
				if value.Type().Elem().Kind() == reflect.Interface {
					value.SetMapIndex(key, replacementValue)
					return true
				}
			}
			if replaceTypedSchemaMarkerValue(child, replacement) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			if replaceTypedSchemaMarkerValue(value.Index(i), replacement) {
				return true
			}
		}
	case reflect.Struct:
		for _, field := range value.Fields() {
			if replaceTypedSchemaMarkerValue(field, replacement) {
				return true
			}
		}
	}
	return false
}

func assertTypedSchemaJSON(t *testing.T, value any, want string) {
	t.Helper()

	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal schema value: %v", err)
	}
	if got := string(raw); got != want {
		t.Fatalf("schema JSON = %s, want %s", got, want)
	}
}
