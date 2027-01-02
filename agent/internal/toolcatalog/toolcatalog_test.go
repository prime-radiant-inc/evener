package toolcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func testTool(name string) llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        name,
		Description: "test tool " + name,
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
	}
}

func serializedSize(t *testing.T, defs []llm.ToolDefinition) int {
	t.Helper()
	b, err := json.Marshal(defs)
	if err != nil {
		t.Fatalf("marshal tool defs: %v", err)
	}
	return len(b)
}

// A rebuilt version measures exactly its own list, advances the generation and
// hands out copies a caller cannot mutate the version through.
func TestAdvertisementRebuiltMeasuresItsOwnListAndAdvances(t *testing.T) {
	t.Parallel()
	defs := []llm.ToolDefinition{testTool("read_file"), testTool("exec_command")}
	deferred := map[string]llm.ToolDefinition{"job_list": testTool("job_list")}

	first := (Advertisement{}).Rebuilt(defs, deferred)
	if got, want := first.JSONBytes, serializedSize(t, defs); got != want {
		t.Fatalf("JSONBytes = %d, want the serialized list's %d", got, want)
	}
	if first.Generation != 1 {
		t.Fatalf("first generation = %d, want 1", first.Generation)
	}
	if !first.HasDeferredTools() {
		t.Fatalf("rebuilt version does not carry its deferred schemas: %+v", first)
	}
	if !slices.Equal(toolNames(first.Definitions()), toolNames(defs)) {
		t.Fatalf("rebuilt version does not carry its list and deferred schemas: %+v", first)
	}

	// An identical list still advances the generation: a rebuild ran.
	second := first.Rebuilt(defs, deferred)
	if second.Generation != first.Generation+1 {
		t.Fatalf("generation after identical rebuild = %d, want %d", second.Generation, first.Generation+1)
	}

	copied := second.Definitions()
	copied[0].Name = "mutated"
	if second.Advertised[0].Name == "mutated" {
		t.Fatal("Definitions handed out the advertised list itself rather than a copy")
	}

	cleared := second.Cleared()
	if cleared.Generation != second.Generation+1 || cleared.HasDeferredTools() || len(cleared.Definitions()) != 0 || cleared.JSONBytes != 0 {
		t.Fatalf("cleared version = %+v, want an empty version one generation later", cleared)
	}
}

func TestAdvertisementDeferredDefinitionAndPreloadedWireName(t *testing.T) {
	t.Parallel()
	nameMap := map[string]string{"job_list": "jobs_list", "shell": "exec_command"}
	full := testTool("job_list")
	full.Name = "jobs_list"
	advert := (Advertisement{}).Rebuilt(
		[]llm.ToolDefinition{testTool("exec_command"), testTool("report"), testTool("jobs_list_stub")},
		map[string]llm.ToolDefinition{"job_list": full},
	)

	got, ok := advert.DeferredDefinition("job_list")
	if !ok || got.Name != "jobs_list" {
		t.Fatalf("DeferredDefinition(job_list) = (%q, %v)", got.Name, ok)
	}
	if _, ok := advert.DeferredDefinition("shell"); ok {
		t.Fatal("DeferredDefinition(shell) reported a deferred schema for a preloaded tool")
	}

	if wire, ok := advert.PreloadedWireName("shell", nameMap); !ok || wire != "exec_command" {
		t.Fatalf("PreloadedWireName(shell) = (%q, %v), want exec_command", wire, ok)
	}
	if _, ok := advert.PreloadedWireName("job_list", nameMap); ok {
		t.Fatal("PreloadedWireName(job_list) reported a deferred tool as preloaded")
	}
	if _, ok := advert.PreloadedWireName("report", nil); !ok {
		t.Fatal("PreloadedWireName(report) lost a tool under a nil name map")
	}
	if _, ok := advert.PreloadedWireName("missing", nameMap); ok {
		t.Fatal("PreloadedWireName(missing) reported an unadvertised tool")
	}
}

func TestNamesResolveThroughTheProfileMap(t *testing.T) {
	t.Parallel()
	nameMap := map[string]string{"shell": "exec_command", "read_file": "read"}

	if got := CanonicalName(" exec_command ", nameMap); got != "shell" {
		t.Fatalf("CanonicalName(exec_command) = %q, want shell", got)
	}
	if got := CanonicalName("grep", nameMap); got != "grep" {
		t.Fatalf("CanonicalName(grep) = %q, want the unknown name passed through", got)
	}
	if got := CanonicalName("  ", nameMap); got != "" {
		t.Fatalf("CanonicalName(blank) = %q, want empty", got)
	}

	got := CanonicalizeNames([]string{"grep", " read ", "read", "exec_command", "", "shell"}, nameMap)
	if want := []string{"grep", "read_file", "shell"}; !slices.Equal(got, want) {
		t.Fatalf("CanonicalizeNames = %v, want %v", got, want)
	}

	if got := ProviderName("shell", nameMap); got != "exec_command" {
		t.Fatalf("ProviderName(shell) = %q, want exec_command", got)
	}
	if got := ProviderName("grep", nameMap); got != "grep" {
		t.Fatalf("ProviderName(grep) = %q, want the unmapped name passed through", got)
	}
	if got := ProviderName("", nameMap); got != "" {
		t.Fatalf("ProviderName(blank) = %q, want empty", got)
	}

	got = ProviderVisibleNames([]string{"shell", "grep", "", "shell", "read_file"}, nameMap)
	if want := []string{"exec_command", "grep", "read"}; !slices.Equal(got, want) {
		t.Fatalf("ProviderVisibleNames = %v, want %v", got, want)
	}
}

func TestAdmittedKeysAdvertisedWireNamesByCanonicalName(t *testing.T) {
	t.Parallel()
	nameMap := map[string]string{"shell": "exec_command"}
	defs := []llm.ToolDefinition{testTool("exec_command"), testTool("read_file"), {Name: "  "}, testTool("communicate")}
	admitted := SnapshotAdmitted(defs, nameMap)

	if !admitted.AllowsCanonical("shell") || !admitted.AllowsCanonical("read_file") {
		t.Fatal("advertised tools are not admitted under their canonical names")
	}
	if admitted.AllowsCanonical("grep") || admitted.AllowsCanonical("") {
		t.Fatal("an unadvertised or blank name was admitted")
	}

	var nilAdmitted *Admitted
	if !nilAdmitted.AllowsCanonical("anything") {
		t.Fatal("a nil snapshot must admit everything")
	}

	reg := tool.NewRegistry()
	for _, name := range []string{"shell", "communicate", "grep"} {
		if err := reg.Register(tool.RegisteredTool{Definition: testTool(name), ReadOnly: true, Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		}}); err != nil {
			t.Fatal(err)
		}
	}
	got := admitted.VisibleRegisteredNames(reg)
	// read_file is advertised but unregistered; grep is registered but not advertised.
	if want := []string{"communicate", "exec_command"}; !slices.Equal(got, want) {
		t.Fatalf("VisibleRegisteredNames = %v, want %v", got, want)
	}
}

func TestWireToolDefRenamesAndMarksIntentByResultRole(t *testing.T) {
	t.Parallel()
	nameMap := map[string]string{"shell": "exec_command"}

	shell := WireToolDef(testTool("shell"), nameMap, "report")
	if shell.Name != "exec_command" {
		t.Fatalf("wire name = %q, want exec_command", shell.Name)
	}
	intent, _ := shell.Parameters["properties"].(map[string]any)["intent"].(map[string]any)
	if required, _ := shell.Parameters["required"].([]string); len(required) == 0 {
		t.Fatalf("work tool does not require intent: %v", shell.Parameters)
	} else if intent == nil {
		t.Fatal("work tool intent parameter missing")
	}

	// communicate is a result tool whatever the session names its result tool,
	// and the session's result tool is one under its wire name.
	for _, tc := range []struct{ canonical, wire, result string }{
		{"communicate", "communicate", "report"},
		{"report", "report", "report"},
		{"communicate", "final_answer", "report"},
		{"communicate", "communicate", ""},
		{"other", "communicate", ""},
	} {
		wired := WireToolDef(testTool(tc.canonical), map[string]string{tc.canonical: tc.wire}, tc.result)
		if _, present := wired.Parameters["properties"].(map[string]any)["intent"]; present {
			t.Errorf("result tool %q advertises an intent parameter", tc.wire)
		}
	}
}

func TestDeferredStubAndFullSchemaShareTheWireContract(t *testing.T) {
	t.Parallel()
	nameMap := map[string]string{"job_list": "jobs_list"}

	stub := DeferredStub("job_list", nameMap)
	if stub.Name != "jobs_list" || stub.Description != "" {
		t.Fatalf("stub = (%q, %q), want the wire name with no description", stub.Name, stub.Description)
	}
	if additional, _ := stub.Parameters["additionalProperties"].(bool); stub.Parameters["type"] != "object" || !additional {
		t.Fatalf("stub is not an open object: %v", stub.Parameters)
	}
	if stub.Strict == nil || *stub.Strict {
		t.Fatal("stub is not marked non-strict")
	}

	full := WireDeferredToolDef(testTool("job_list"), nameMap)
	if full.Name != "jobs_list" {
		t.Fatalf("full deferred schema name = %q, want jobs_list", full.Name)
	}
	if required, _ := full.Parameters["required"].([]string); len(required) == 0 {
		t.Fatalf("full deferred schema does not require intent: %v", full.Parameters)
	}
}

func TestNormalizeRegistryToolDefinitionClosesPartialSchemas(t *testing.T) {
	t.Parallel()
	got := NormalizeRegistryToolDefinition(llm.ToolDefinition{Name: "custom", Parameters: map[string]any{"properties": map[string]any{}}})
	if got.Parameters["type"] != "object" || got.Parameters["properties"] == nil {
		t.Fatalf("partial schema = %v, want a closed object type with properties", got.Parameters)
	}

	if got := NormalizeRegistryToolDefinition(llm.ToolDefinition{Name: "nil_params"}); got.Parameters != nil {
		t.Fatalf("a tool without parameters gained a schema: %v", got.Parameters)
	}
	typed := llm.ToolDefinition{Name: "typed", Parameters: map[string]any{"type": "object", "properties": map[string]any{"k": "v"}}}
	if got := NormalizeRegistryToolDefinition(typed); !reflect.DeepEqual(got.Parameters, typed.Parameters) {
		t.Fatalf("a typed schema was rewritten: %v", got.Parameters)
	}
}

func TestEncodeLiveToolSchemaIsCompactJSON(t *testing.T) {
	t.Parallel()
	got := EncodeLiveToolSchema(testTool("job_list"))
	var decoded struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	}
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("encoded schema is not JSON: %v", err)
	}
	if decoded.Name != "job_list" || decoded.Description == "" || decoded.Parameters["type"] != "object" {
		t.Fatalf("decoded schema = %+v", decoded)
	}
	if got[len(got)-1] == '\n' {
		t.Fatal("encoded schema ends with a newline")
	}
}

func TestSearchDisclosureKeysIdentifyCompleteRenderedItems(t *testing.T) {
	t.Parallel()
	advert := Advertisement{DeferredFull: map[string]llm.ToolDefinition{"job_list": testTool("jobs_list")}}
	names := map[string]string{"job_list": "jobs_list"}
	const spaced = `{"name": "jobs_list","description":"","parameters":{"type":"object"}}`
	const compact = `{"name":"jobs_list","description":"","parameters":{"type":"object"}}`
	// Persisted keys distinguish byte-for-byte revisions even when the JSON values agree.
	want := []string{
		"job_list\x005e64f460cfb8a99ae5bb3e8b8508760f872838542539e3f65fee0251718df93f",
		"job_list\x0082cfc1c6e6d70c49150862bfad68c78397b7dbdc41e16c97fd7a5b4bc2ae2f23",
	}
	output := `[` + spaced + `,null,{},42,{"name":"read_file"},` + compact + `,{"name":"jobs_list"`
	if got := advert.SearchDisclosureKeys(output, names); !slices.Equal(got, want) {
		t.Fatalf("search keys = %q, want %q", got, want)
	}
	for _, invalid := range []string{"", ` [` + compact + `]`, `[!,` + compact + `]`} {
		if got := advert.SearchDisclosureKeys(invalid, names); got != nil {
			t.Errorf("search keys for %q = %q, want nil", invalid, got)
		}
	}
}

func TestNoticeSchemaItemsKeepCompleteItemsInBlockOrder(t *testing.T) {
	t.Parallel()
	const first, second = `{"name": "one"}`, `{"name":"two"}`
	text := `[` + second + `]#[` + first + `,broken]#[` + second + `,{"name":`
	want := []json.RawMessage{json.RawMessage(first), json.RawMessage(second)}
	if got := NoticeSchemaItems(text, "#"); !reflect.DeepEqual(got, want) {
		t.Fatalf("notice items = %q, want %q", got, want)
	}
}

func TestMissingSchemaUsesLatestSameNameRevision(t *testing.T) {
	t.Parallel()
	def := testTool("jobs_list")
	item := EncodeLiveToolSchema(def)
	advert := Advertisement{DeferredFull: map[string]llm.ToolDefinition{"job_list": def}}
	keys := advert.SearchDisclosureKeys("["+item+"]", map[string]string{"job_list": "jobs_list"})
	if len(keys) != 1 {
		t.Fatalf("search keys = %q, want one", keys)
	}
	current := keys[0]
	const stale = "job_list\x00older"
	turn := func(parts ...[]string) schema.Turn {
		msg := llm.Message{Role: llm.RoleUser}
		for _, keys := range parts {
			msg.Content = append(msg.Content, llm.ContentPart{SchemaDisclosureKeys: &keys})
		}
		return schema.NewTurn(schema.TurnSteering, msg)
	}
	for _, tc := range []struct {
		name    string
		pending [][]string
		history []schema.Turn
		missing bool
	}{
		{"unseen", nil, nil, true},
		{"newer turn", nil, []schema.Turn{turn([]string{stale}), turn(keys)}, false},
		{"newer part", nil, []schema.Turn{turn(keys, []string{stale})}, true},
		{"later item", nil, []schema.Turn{turn([]string{current, stale, "other"})}, true},
		{"pending supersedes visible", [][]string{{stale}, keys}, []schema.Turn{turn(keys)}, true},
		{"latest pending wins", [][]string{{"other"}, keys, {stale}}, []schema.Turn{turn([]string{stale})}, false},
	} {
		got, key := MissingSchema("job_list", def, slices.Values(tc.pending), tc.history)
		var wantItem, wantKey string
		if tc.missing {
			wantItem, wantKey = item, current
		}
		if got != wantItem || key != wantKey {
			t.Errorf("%s: item = %q, key = %q, want %q and %q", tc.name, got, key, wantItem, wantKey)
		}
	}
	def.Parameters["invalid"] = make(chan int)
	if got, key := MissingSchema("job_list", def, slices.Values([][]string(nil)), nil); got != "" || key != "" {
		t.Errorf("unencodable definition produced an item %q and key %q", got, key)
	}
}

func TestDeferredToolsInHistoryKeepFirstCallOrDisclosure(t *testing.T) {
	t.Parallel()
	advert := Advertisement{DeferredFull: map[string]llm.ToolDefinition{
		"job_list": testTool("jobs_list"), "job_stop": testTool("job_stop"), "job_watch": testTool("job_watch"),
	}}
	names := map[string]string{"job_list": "jobs_list"}
	history := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{Name: "jobs_list"}},
		}}),
		schema.NewTurn(schema.TurnSteering, llm.Message{Content: []llm.ContentPart{
			{SchemaDisclosureKeys: &[]string{"job_watch\x00a", "read_file", "job_list", "job_stop", "job_watch\x00b"}},
		}}),
	}
	want := []string{"job_list", "job_watch", "job_stop"}
	if got := advert.DeferredToolsInHistory(history, names); !slices.Equal(got, want) {
		t.Fatalf("folded tool names = %q, want %q", got, want)
	}
}

// The preload rule reads concrete facts only: every tool is preloaded on a
// surface that serves all of them, non-built-in tools always load in full, a
// built-in loads in full when the default set, the configuration or the
// session's role says so, and otherwise it is deferred.
func TestPreloadRulesPreloadByFact(t *testing.T) {
	t.Parallel()
	nameMap := map[string]string{"job_list": "jobs_list"}
	base := PreloadRules{
		ResultToolName:     "report",
		CoreToolNames:      map[string]bool{"job_list": true, "shell": true, "read_file": true, "urls_add": true, "memory_read": true, "model_list": true, "delegate_send": true, "job_watch": true, "run_code": true},
		ConfiguredPreloads: []string{" jobs_list ", "shell"},
	}

	cases := []struct {
		name string
		rule func(PreloadRules) PreloadRules
		tool string
		with bool
	}{
		{name: "result tool", tool: "report", with: true},
		{name: "code_mode_only surface", rule: func(r PreloadRules) PreloadRules { r.AllPreloaded = true; return r }, tool: "memory_read", with: true},
		{name: "non-built-in tool", tool: "mcp__server__tool", with: true},
		{name: "default preloaded", tool: "read_file", with: true},
		{name: "configured preload under its wire name", tool: "job_list", with: true},
		{name: "deferred built-in", tool: "memory_read"},
		{name: "interactive root url tools", rule: func(r PreloadRules) PreloadRules { r.InteractiveRoot = true; return r }, tool: "urls_add", with: true},
		{name: "interactive root memory tools with a memory namespace", rule: func(r PreloadRules) PreloadRules {
			r.InteractiveRoot = true
			r.NativeMemoryTools = []string{"memory_read", "memory_write"}
			return r
		}, tool: "memory_read", with: true},
		{name: "interactive root memory tools without a memory namespace", rule: func(r PreloadRules) PreloadRules { r.InteractiveRoot = true; return r }, tool: "memory_read"},
		{name: "non-root session with a memory namespace", rule: func(r PreloadRules) PreloadRules { r.NativeMemoryTools = []string{"memory_read"}; return r }, tool: "memory_read"},
		{name: "job tools with hub or parent watch", rule: func(r PreloadRules) PreloadRules { r.JobToolsPreloaded = true; return r }, tool: "job_watch", with: true},
		{name: "peer tools with hub only", rule: func(r PreloadRules) PreloadRules { r.JobToolsPreloaded = true; return r }, tool: "delegate_send"},
		{name: "peer tools with hub", rule: func(r PreloadRules) PreloadRules { r.JobToolsPreloaded = true; r.PeerToolsPreloaded = true; return r }, tool: "delegate_send", with: true},
		{name: "model_list with hub", rule: func(r PreloadRules) PreloadRules { r.PeerToolsPreloaded = true; return r }, tool: "model_list", with: true},
	}
	for _, tc := range cases {
		rule := base
		if tc.rule != nil {
			rule = tc.rule(rule)
		}
		if got := rule.Preloads(tc.tool, nameMap); got != tc.with {
			t.Errorf("%s: Preloads(%q) = %v, want %v", tc.name, tc.tool, got, tc.with)
		}
	}
}

// A configured tool mode normalizes once: trimmed and case-folded to one of
// the three modes, with anything else serving hybrid.
func TestParseModeNormalizesTheConfiguredToolMode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want Mode
	}{
		{ModeHybrid, Hybrid},
		{" Hybrid ", Hybrid},
		{"", Hybrid},
		{"unknown", Hybrid},
		{ModeDirect, Direct},
		{"DIRECT", Direct},
		{"\tDIRECT ", Direct},
		{ModeCodeModeOnly, CodeModeOnly},
		{"Code_Mode_Only", CodeModeOnly},
		{" Code_Mode_Only\n", CodeModeOnly},
	} {
		if got := ParseMode(tc.raw); got != tc.want {
			t.Errorf("ParseMode(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	for _, raw := range []string{ModeHybrid, ModeDirect, ModeCodeModeOnly} {
		if string(ParseMode(raw)) != raw {
			t.Errorf("ParseMode(%q) does not preserve the public mode string", raw)
		}
	}
}

func TestIsDirectControlTool(t *testing.T) {
	t.Parallel()
	if !IsDirectControlTool("run_code", "report") || !IsDirectControlTool("compact_context", "report") {
		t.Fatal("a code_mode_only control tool was not admitted directly")
	}
	for _, work := range []string{"read_file", "update_goal", "delegate"} {
		if IsDirectControlTool(work, "report") {
			t.Errorf("tool %q was admitted directly in code_mode_only", work)
		}
	}
	if !IsDirectControlTool("report", "report") {
		t.Fatal("the result tool must be a direct tool")
	}
}

// MCP tools leave the direct list only in hybrid sessions that can run code
// and advertise it; otherwise the authorized MCP tools stay directly callable.
func TestPartitionMCPToolsOnlyWhenRunCodeIsAdvertised(t *testing.T) {
	t.Parallel()
	mcpTools := []llm.ToolDefinition{testTool("mcp__a__x"), testTool("mcp__b__y")}
	withRunCode := map[string]string{"shell": "exec_command", "run_code": "code"}
	defs := []llm.ToolDefinition{testTool("exec_command"), testTool("mcp__a__x"), testTool("mcp__b__y"), testTool("read_file"), testTool("code")}

	if !PartitionsMCPIntoRunCode(defs, withRunCode, true, Hybrid, mcpTools) {
		t.Fatal("hybrid session advertising run_code did not partition MCP tools")
	}
	kept := WithoutMCPTools(defs, withRunCode, mcpTools)
	if want := []string{"exec_command", "read_file", "code"}; !slices.Equal(toolNames(kept), want) {
		t.Fatalf("WithoutMCPTools = %v, want %v", toolNames(kept), want)
	}

	// WithoutMCPTools filters in place, so the shorter list is built fresh.
	withoutRunCode := []llm.ToolDefinition{testTool("exec_command"), testTool("mcp__a__x")}
	for name, tc := range map[string]struct {
		defs []llm.ToolDefinition
		mode Mode
		code bool
		mcp  []llm.ToolDefinition
	}{
		"run_code not advertised": {withoutRunCode, Hybrid, true, mcpTools},
		"direct mode":             {defs, Direct, true, mcpTools},
		"code cannot run":         {defs, Hybrid, false, mcpTools},
		"no MCP tools":            {defs, Hybrid, true, nil},
	} {
		if PartitionsMCPIntoRunCode(tc.defs, withRunCode, tc.code, tc.mode, tc.mcp) {
			t.Errorf("%s: partitioned MCP tools", name)
		}
	}
}

// TestIsResultToolDefinition covers the communicate-default, wire-name match,
// and no-match arms.
func TestIsResultToolDefinition(t *testing.T) {
	t.Parallel()
	if !IsResultToolDefinition("communicate", "anything", "") {
		t.Fatal("canonical communicate should be a result tool")
	}
	if !IsResultToolDefinition("other", "report", "report") {
		t.Fatal("wire name matching the result tool name should be a result tool")
	}
	if IsResultToolDefinition("other", "wire", "report") {
		t.Fatal("non-matching tool should not be a result tool")
	}
	// Empty result tool name defaults to "communicate".
	if !IsResultToolDefinition("other", "communicate", "") {
		t.Fatal("empty result tool name should default to communicate")
	}
}

func toolNames(defs []llm.ToolDefinition) []string {
	names := make([]string, len(defs))
	for i := range defs {
		names[i] = defs[i].Name
	}
	return names
}

// Every registry built for one set of definitions is its own copy, whether it
// was the first (which fills the cache) or came from the cache.
func TestProfileToolRegistriesForTheSameDefinitionsAreIndependent(t *testing.T) {
	defs := []llm.ToolDefinition{{Name: "registry_isolation_probe", Parameters: map[string]any{"type": "object"}}}
	for i := range 3 {
		reg, err := NewProfileToolRegistryForDefs(defs)
		if err != nil {
			t.Fatal(err)
		}
		if reg.Get("registry_isolation_probe") == nil {
			t.Fatalf("registry %d lost the tool an earlier registry removed", i)
		}
		reg.Remove("registry_isolation_probe")
	}
}

// A malformed profile tool definition fails profile registry construction
// rather than silently omitting the placeholder tool.
func TestProfileToolRegistryRejectsInvalidDefinition(t *testing.T) {
	t.Parallel()
	_, err := NewProfileToolRegistryForDefs([]llm.ToolDefinition{{
		Name:        "invalid tool name",
		Description: "invalid profile definition",
		Parameters:  map[string]any{"type": "object"},
	}})
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
		t.Fatalf("NewProfileToolRegistryForDefs error = %v, want *llm.ConfigurationError", err)
	}
}

func TestWithoutDelegateAllowanceClonesMaps(t *testing.T) {
	t.Parallel()
	origProps := map[string]any{
		"agent_type":           map[string]any{"type": "string"},
		"delegation_allowance": map[string]any{"type": "integer"},
	}
	orig := llm.ToolDefinition{
		Name:       "delegate",
		Parameters: map[string]any{"type": "object", "properties": origProps},
	}
	got := WithoutDelegateAllowance(orig)
	gotProps := got.Parameters["properties"].(map[string]any)
	if _, ok := gotProps["delegation_allowance"]; ok {
		t.Fatal("delegation_allowance was not removed")
	}
	if _, ok := origProps["delegation_allowance"]; !ok {
		t.Fatal("original properties map was mutated")
	}
	// Already absent is a no-op returning the definition intact.
	unchanged := WithoutDelegateAllowance(got)
	if _, ok := unchanged.Parameters["properties"].(map[string]any)["agent_type"]; !ok {
		t.Fatal("agent_type missing after idempotent call")
	}
}

func TestApplyDelegateCapabilityRosterClonesMaps(t *testing.T) {
	t.Parallel()
	origAgentType := map[string]any{"type": "string", "description": "orig"}
	origProps := map[string]any{"agent_type": origAgentType}
	td := llm.ToolDefinition{
		Name:        "delegate",
		Description: "base",
		Parameters:  map[string]any{"type": "object", "properties": origProps},
	}
	ApplyDelegateCapabilityRoster(&td, "worker (read/write)")
	if got := td.Parameters["properties"].(map[string]any)["agent_type"].(map[string]any)["description"].(string); got == "orig" || !strings.Contains(got, "worker (read/write)") || !strings.Contains(got, tool.DelegateRoleWriteNote) {
		t.Fatalf("updated agent_type description = %q", got)
	}
	if origAgentType["description"] != "orig" {
		t.Fatalf("original agent_type map mutated: %v", origAgentType["description"])
	}
	// Empty roster and nil definition are no-ops.
	ApplyDelegateCapabilityRoster(nil, "worker (read/write)")
	noop := llm.ToolDefinition{Description: "untouched"}
	ApplyDelegateCapabilityRoster(&noop, "")
	if noop.Description != "untouched" {
		t.Fatalf("empty roster modified description: %q", noop.Description)
	}
}

func TestComposeAdvertisementPure(t *testing.T) {
	t.Parallel()
	commDef := llm.ToolDefinition{
		Name:       "communicate",
		Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
	}
	defs, deferred := ComposeAdvertisement(AdvertisementInput{
		Registered: map[string]bool{
			"shell":         true,
			"communicate":   true,
			"apply_patch":   true,
			"edit_file":     true,
			"start_session": true,
			"mcp__srv__fn":  true,
			"job_watch":     true,
			"tool_search":   true,
		},
		ProfileDefs: []llm.ToolDefinition{testTool("shell"), commDef},
		RegistryDefs: []llm.ToolDefinition{
			testTool("shell"),
			commDef,
			testTool("apply_patch"),
			testTool("edit_file"),
			testTool("start_session"),
			testTool("job_watch"),
			testTool("tool_search"),
		},
		MCPTools:       []llm.ToolDefinition{testTool("mcp__srv__fn")},
		NameMap:        map[string]string{"shell": "exec_cmd"},
		ShellDef:       testTool("shell"),
		ToolMode:       Hybrid,
		HasGoal:        false,
		CanAwaitAnswer: true,
		PreloadRules: PreloadRules{
			ResultToolName: "communicate",
			CoreToolNames:  map[string]bool{"shell": true, "job_watch": true},
		},
	})
	names := toolNames(defs)
	if !slices.Contains(names, "exec_cmd") {
		t.Fatalf("missing renamed shell tool in %v", names)
	}
	if slices.Contains(names, "edit_file") && slices.Contains(names, "apply_patch") {
		t.Fatalf("both apply_patch and edit_file advertised: %v", names)
	}
	if slices.Contains(names, "tool_search") {
		t.Fatalf("tool_search must be excluded when result tool does not own it: %v", names)
	}
	if _, ok := deferred["job_watch"]; !ok {
		t.Fatalf("expected job_watch to be deferred; deferred=%v", deferred)
	}
	for _, td := range defs {
		props, _ := td.Parameters["properties"].(map[string]any)
		switch td.Name {
		case "start_session", "communicate":
			if _, hasIntent := props["intent"]; hasIntent {
				t.Fatalf("%s must omit intent parameter", td.Name)
			}
		case "exec_cmd":
			if _, hasIntent := props["intent"]; !hasIntent {
				t.Fatalf("exec_cmd must require intent parameter")
			}
		}
	}
	// CodeModeOnly filters down to direct control tools (update_goal gated by HasGoal).
	onlyDefs, _ := ComposeAdvertisement(AdvertisementInput{
		Registered:          map[string]bool{"communicate": true, "update_goal": true, "shell": true},
		RegistryDefs:        []llm.ToolDefinition{commDef, testTool("update_goal"), testTool("shell")},
		CodeModeOnlySurface: true,
		HasGoal:             false,
		PreloadRules:        PreloadRules{AllPreloaded: true, ResultToolName: "communicate"},
	})
	if got := toolNames(onlyDefs); !reflect.DeepEqual(got, []string{"communicate"}) {
		t.Fatalf("code_mode_only defs = %v, want [communicate]", got)
	}
}

func TestResolveToolRoundSchemas(t *testing.T) {
	t.Parallel()
	jobDef := testTool("job_watch")
	noteDef := testTool("notes_read")
	advert := Advertisement{}.Rebuilt(
		[]llm.ToolDefinition{DeferredStub("job_watch", nil), DeferredStub("notes_read", nil)},
		map[string]llm.ToolDefinition{"job_watch": jobDef, "notes_read": noteDef},
	)
	searchOut := "[" + EncodeLiveToolSchema(jobDef) + "]"
	calls := []llm.ToolCallData{
		{ID: "c1", Name: "tool_search"},
		{ID: "c2", Name: "job_watch"},
		{ID: "c3", Name: "notes_read"},
	}
	results := []tool.ExecResult{
		{CallID: "c1", ToolName: "tool_search", Output: searchOut},
		{CallID: "c2", ToolName: "job_watch", DeferredSchemaRecovery: true},
		{CallID: "c3", ToolName: "notes_read", DeferredSchemaRecovery: true, DeferredSchemaRecoverySteer: true},
	}
	steerItems, steerKeys := ResolveToolRoundSchemas(advert, nil, false, func(func([]string) bool) {}, nil, calls, results)
	if len(results[0].SchemaDisclosureKeys) != 1 {
		t.Fatalf("tool_search keys = %v, want 1", results[0].SchemaDisclosureKeys)
	}
	if len(results[1].SchemaDisclosureKeys) != 0 || results[1].DeferredSchemaRecovery {
		t.Fatalf("duplicate recovery should be suppressed and flag cleared: %+v", results[1])
	}
	if len(steerItems) != 1 || len(steerKeys) != 1 || results[2].DeferredSchemaRecovery {
		t.Fatalf("steer recovery = items:%v keys:%v flag:%v", steerItems, steerKeys, results[2].DeferredSchemaRecovery)
	}
	// Non-steered recovery appends inline disclosure.
	inlineCalls := []llm.ToolCallData{{ID: "c4", Name: "job_watch"}}
	inlineResults := []tool.ExecResult{{CallID: "c4", ToolName: "job_watch", Output: "err", FullOutput: "err", DeferredSchemaRecovery: true}}
	si, sk := ResolveToolRoundSchemas(advert, nil, false, func(func([]string) bool) {}, nil, inlineCalls, inlineResults)
	if len(si) != 0 || len(sk) != 0 || len(inlineResults[0].SchemaDisclosureKeys) != 1 || !strings.Contains(inlineResults[0].Output, DeferredSchemaNoticeHeading) {
		t.Fatalf("inline recovery unexpected: steer=%v/%v result=%+v", si, sk, inlineResults[0])
	}
}
