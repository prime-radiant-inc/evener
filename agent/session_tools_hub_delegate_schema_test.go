package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

func managerDelegateSession(t *testing.T, hubOnly bool) (*Session, *tool.RegisteredTool) {
	t.Helper()
	root := newManagerHubRoot(t, newMessagingAdapter(), nil)
	if hubOnly {
		root.mu.Lock()
		root.profile = &provider.Profile{}
		root.rebuildToolDefsCache()
		root.mu.Unlock()
	}
	registered := root.reg.Get("delegate")
	if registered == nil {
		t.Fatal("Manager delegate tool not registered")
	}
	return root, registered
}

func managerDelegateRegistration(t *testing.T, hubOnly bool) *tool.RegisteredTool {
	t.Helper()
	_, registered := managerDelegateSession(t, hubOnly)
	return registered
}

// TestManagerDelegateHubCallPrevalidation checks Manager delegate prevalidation
// for accepted optional/placeholder arguments and rejected extra arguments on
// both ordinary+hub and hub-only profiles.
func TestManagerDelegateHubCallPrevalidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		hubOnly bool
		args    string
		want    []string // substrings required in refusal; empty means accepted
		forbid  []string // substrings forbidden in refusal
	}{
		{
			name: "accepts_reasoning_effort",
			args: `{"prompt":"worker task","hub":{"cwd":"/tmp","model":"openai/gpt-5.2","watch":{"completion":true}},"reasoning_effort":"high","intent":"spawn the worker"}`,
		},
		{
			name:   "extra_argument_does_not_claim_missing_prompt",
			args:   `{"prompt":"worker task","hub":{"cwd":"/tmp","model":"openai/gpt-5.2","watch":{"completion":true}},"name":"watch-delivery-fix","intent":"spawn the worker"}`,
			want:   []string{"name"},
			forbid: []string{"prompt"},
		},
		{
			name: "names_every_rejected_argument",
			args: `{"prompt":"worker task","hub":{"cwd":"/tmp","model":"openai/gpt-5.2","watch":{"completion":true}},"name":"watch-delivery-fix","agent_type":"default","isolation":"bogus","intent":"spawn the worker"}`,
			want: []string{"name", "agent_type", "isolation"},
		},
		{
			name: "null_placeholders_allowed",
			args: `{"prompt":"worker task","hub":{"cwd":"/tmp","model":"openai/gpt-5.2","watch":{"completion":true}},"name":null,"agent_type":null,"intent":"spawn the worker"}`,
		},
		{
			name: "empty_enum_placeholder_allowed",
			args: `{"prompt":"worker task","hub":{"cwd":"/tmp","model":"openai/gpt-5.2","watch":{"completion":true}},"isolation":"","intent":"spawn the worker"}`,
		},
		{
			name: "ordinary_call_with_null_hub_allowed",
			args: `{"prompt":"worker task","hub":null,"name":"worker-lane","intent":"spawn the worker"}`,
		},
		{
			name:    "hub_only_empty_enum_placeholder_allowed",
			hubOnly: true,
			args:    `{"prompt":"worker task","hub":{"cwd":"/tmp","model":"openai/gpt-5.2","watch":{"completion":true}},"isolation":"","intent":"spawn the worker"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registered := managerDelegateRegistration(t, tc.hubOnly)
			res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "hub-call", Name: "delegate", Arguments: json.RawMessage(tc.args)},
				registered, []string{"delegate"}, "delegate", "communicate", "")
			if len(tc.want) == 0 {
				if res.PrevalErr != "" {
					t.Fatalf("call was refused: %s", res.PrevalErr)
				}
				return
			}
			if res.PrevalErr == "" {
				t.Fatal("call with extra argument(s) was accepted")
			}
			for _, sub := range tc.want {
				if !strings.Contains(res.PrevalErr, sub) {
					t.Errorf("refusal did not name %q: %s", sub, res.PrevalErr)
				}
			}
			for _, sub := range tc.forbid {
				if strings.Contains(res.PrevalErr, sub) {
					t.Errorf("refusal unexpectedly named %q: %s", sub, res.PrevalErr)
				}
			}
		})
	}
}

// The refusal covers the registry's dispatch path too: a call preparation
// never saw — a hook rewrote its arguments mid-flight — reaches ExecuteCall,
// where the same PreValidate must refuse before generic schema validation and
// repair can drop the extra.
func TestManagerDelegateHubExtraRefusedAtRegistryDispatch(t *testing.T) {
	t.Parallel()
	root, _ := managerDelegateSession(t, false)
	res := root.reg.ExecuteCall(context.Background(), nil, llm.ToolCallData{
		ID:        "dispatch-hub-extra",
		Name:      "delegate",
		Arguments: json.RawMessage(`{"prompt":"worker task","hub":{"cwd":"/tmp","model":"openai/gpt-5.2","watch":{"completion":true}},"name":"watch-delivery-fix","intent":"spawn the worker"}`),
	})
	if !res.IsError {
		t.Fatalf("dispatched hub call with an extra argument was applied: %+v", res)
	}
	if !strings.Contains(res.Output, "name") {
		t.Fatalf("dispatch refusal did not name the rejected argument: %s", res.Output)
	}
	if strings.Contains(res.Output, "prompt") {
		t.Fatalf("dispatch refusal claimed the supplied prompt argument was missing: %s", res.Output)
	}
}

func TestManagerDelegateSchemaFollowsProfile(t *testing.T) {
	t.Parallel()
	for _, hubOnly := range []bool{false, true} {
		registered := managerDelegateRegistration(t, hubOnly)
		args := map[string]any{"prompt": "worker task", "intent": "start a worker"}
		if err := registered.Schema.Validate(args); (err != nil) != hubOnly {
			t.Fatalf("ordinary delegate with hubOnly=%t: %v", hubOnly, err)
		}
		args["hub"] = map[string]any{
			"cwd": "/tmp", "model": "openai/gpt-5.2", "watch": map[string]any{"completion": true},
		}
		if err := registered.Schema.Validate(args); err != nil {
			t.Fatalf("hub delegate with hubOnly=%t: %v", hubOnly, err)
		}
	}
}

func TestProjectManagerDelegateOnlyAcceptsOwnedWork(t *testing.T) {
	t.Parallel()
	root := newManagerPromptRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager, cfg.ProjectManager = true, true
	})
	registered := root.reg.Get("delegate")
	if registered == nil {
		t.Fatal("owned delegation unavailable")
	}
	for _, tc := range []struct {
		args string
		want bool
	}{
		{`{"prompt":"task","name":"worker","intent":"delegate work"}`, true},
		{`{"prompt":"task","hub":{"cwd":"/tmp","model":"fake/model","watch":{"completion":true}},"intent":"create worker"}`, false},
	} {
		call := llm.ToolCallData{ID: "worker", Name: "delegate", Arguments: json.RawMessage(tc.args)}
		prepared := toolexec.PrepareToolCall(call, registered, []string{"delegate"}, "delegate", "communicate", "")
		if (prepared.PrevalErr == "") != tc.want {
			t.Errorf("%s: prepared=%t, want %t: %s", tc.args, prepared.PrevalErr == "", tc.want, prepared.PrevalErr)
		}
	}
	root.mu.Lock()
	root.profile = &provider.Profile{}
	root.rebuildToolDefsCache()
	root.mu.Unlock()
	if root.reg.Get("delegate") != nil {
		t.Error("delegate available without an owned-delegate profile")
	}
}

// TestHubDelegateSchemaCarriesTheCurrentRoster pins that a Manager session's
// delegate schema carries the same role capabilities the prompt renders.
func TestHubDelegateSchemaCarriesTheCurrentRoster(t *testing.T) {
	t.Parallel()
	root := newManagerHubRoot(t, newMessagingAdapter(), nil)

	// A role whose default tools include a tool the session registers, so its
	// roster entry is neither empty nor trivially stable.
	root.mu.Lock()
	root.plugins.agents["schema-probe"] = plugin.Agent{
		Name:       "schema-probe",
		Tools:      []string{"read_file", "shell"},
		PluginName: "test",
	}
	root.rebuildToolDefsCache()
	root.mu.Unlock()

	roster := func() string {
		root.mu.Lock()
		defer root.mu.Unlock()
		return root.delegateCapabilityRoster()
	}
	schemaRoster := func() string {
		root.mu.Lock()
		defer root.mu.Unlock()
		return descriptionOfRegisteredDelegate(t, root)
	}

	before := roster()
	if before == "" {
		t.Fatal("fixture is wrong: the Manager session rendered no roster, so this test could not tell the surfaces apart")
	}
	if !strings.Contains(schemaRoster(), before) {
		t.Fatalf("the hub-composed delegate schema does not carry the current roster %q: %s", before, schemaRoster())
	}

	// Now move the world. A role added after the last composition changes the
	// roster without touching the registry's delegate definition, which is the
	// state Manager composition would otherwise freeze.
	root.mu.Lock()
	root.plugins.agents["late-role"] = plugin.Agent{
		Name:       "late-role",
		Tools:      []string{"read_file"},
		PluginName: "test",
	}
	root.rebuildToolDefsCache()
	root.mu.Unlock()

	after := roster()
	if after == before {
		t.Fatalf("fixture is wrong: adding a role did not change the roster: %q", after)
	}
	if !strings.Contains(schemaRoster(), after) {
		t.Errorf("the schema still advertises the roster from before the role was added, while the prompt advertises the current one: schema=%s want roster=%q", schemaRoster(), after)
	}
	if !strings.Contains(schemaRoster(), "late-role") {
		t.Errorf("the schema does not name the role the prompt roster lists: %s", schemaRoster())
	}
}

// TestHubRosterWriteLeavesThePublishedSchemaAlone pins that refreshing the
// roster on a copied definition does not mutate the registered tool's map.
func TestHubRosterWriteLeavesThePublishedSchemaAlone(t *testing.T) {
	t.Parallel()
	root := newManagerHubRoot(t, newMessagingAdapter(), nil)
	root.mu.Lock()
	root.plugins.agents["schema-probe"] = plugin.Agent{
		Name:       "schema-probe",
		Tools:      []string{"read_file"},
		PluginName: "test",
	}
	root.rebuildToolDefsCache()
	root.mu.Unlock()

	description := func(definition llm.ToolDefinition) string {
		props, _ := definition.Parameters["properties"].(map[string]any)
		agentType, _ := props["agent_type"].(map[string]any)
		text, _ := agentType["description"].(string)
		return text
	}

	root.mu.Lock()
	registered := root.reg.Get("delegate")
	if registered == nil {
		root.mu.Unlock()
		t.Fatal("Manager delegate tool not registered")
	}
	// Exactly what a request path holds after Registry.Get: a struct copy whose
	// Parameters map is still the registered one.
	published := *registered
	before := description(registered.Definition)
	// Add a role BETWEEN the read and the write, so the roster this call writes
	// differs from the one already baked into the registration. Writing an
	// identical string would be invisible through a shared map, and the test
	// would pass with the aliasing still there.
	root.plugins.agents["late-role"] = plugin.Agent{
		Name:       "late-role",
		Tools:      []string{"read_file"},
		PluginName: "test",
	}
	// A request-time refresh writes the current roster into ITS definition.
	root.applyDelegateCapabilityRoster(&published.Definition)
	after := description(registered.Definition)
	root.mu.Unlock()

	if after != before {
		t.Errorf("the roster write reached through the registration's shared parameter map: registered description changed from %q to %q", before, after)
	}
	if strings.Contains(after, "late-role") {
		t.Errorf("the registration gained the role that was only in the caller's roster: %s", after)
	}

	// The caller still gets the roster — the fix moves the write, it does not
	// drop it. Assert the role that was added between the read and the write,
	// not the phrase that introduces it: the phrase is in the registration
	// already, so it would pass on a roster the refresh never touched.
	if !strings.Contains(description(published.Definition), "late-role") {
		t.Errorf("the refreshed definition did not receive the roster the caller resolved: %s", description(published.Definition))
	}
}

// TestManagerAndOrdinaryDelegateSchemasAgreeOnTheRoster pins that Manager and
// ordinary sessions render the same roster description across rebuilds.
func TestManagerAndOrdinaryDelegateSchemasAgreeOnTheRoster(t *testing.T) {
	t.Parallel()
	rosterDescription := func(manager bool) string {
		root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = manager })
		root.mu.Lock()
		defer root.mu.Unlock()
		root.plugins.agents["schema-probe"] = plugin.Agent{
			Name:       "schema-probe",
			Tools:      []string{"read_file", "shell"},
			PluginName: "test",
		}
		root.rebuildToolDefsCache()
		return descriptionOfRegisteredDelegate(t, root)
	}

	ordinary := rosterDescription(false)
	manager := rosterDescription(true)
	if ordinary == "" {
		t.Fatal("the ordinary session's delegate schema carries no agent_type description, so the comparison proves nothing")
	}
	if manager != ordinary {
		t.Errorf("the Manager and ordinary delegate schemas describe the role capabilities differently:\nmanager:  %s\nordinary: %s", manager, ordinary)
	}

	// One decoration, however many rebuilds ran. The schema is recomposed on
	// every rebuild, so a decoration that appended to the PREVIOUS composed
	// description instead of composing from the base would grow the text without
	// bound — and the roster is a sentence a model reads, not a set it dedupes.
	root := newManagerHubRoot(t, newMessagingAdapter(), nil)
	root.mu.Lock()
	defer root.mu.Unlock()
	root.plugins.agents["schema-probe"] = plugin.Agent{Name: "schema-probe", Tools: []string{"read_file"}, PluginName: "test"}
	root.rebuildToolDefsCache()
	first := descriptionOfRegisteredDelegate(t, root)
	for range 3 {
		root.rebuildToolDefsCache()
	}
	if again := descriptionOfRegisteredDelegate(t, root); again != first {
		t.Errorf("rebuilding the cache re-decorated the same schema:\nfirst: %s\nafter: %s", first, again)
	}
}

// descriptionOfRegisteredDelegate returns the registered delegate schema's
// agent_type description. Callers hold s.mu.
func descriptionOfRegisteredDelegate(t *testing.T, s *Session) string {
	t.Helper()
	registered := s.reg.Get("delegate")
	if registered == nil {
		t.Fatal("delegate tool not registered")
	}
	props, _ := registered.Definition.Parameters["properties"].(map[string]any)
	agentType, _ := props["agent_type"].(map[string]any)
	description, _ := agentType["description"].(string)
	return description
}

// A hub-branch schema failure must not misattribute the error to the supplied
// prompt parameter.
func TestManagerDelegateHubExtraSchemaExplanationDoesNotNameSuppliedPrompt(t *testing.T) {
	t.Parallel()
	registered := managerDelegateRegistration(t, false)
	args := map[string]any{
		"prompt": "worker task",
		"hub":    map[string]any{"cwd": "/tmp", "model": "openai/gpt-5.2", "watch": map[string]any{"completion": true}},
		"name":   "watch-delivery-fix",
	}
	err := registered.Schema.Validate(args)
	if err == nil {
		t.Fatal("hub-branch call with an extra argument validated against the composed schema")
	}
	msg, path := toolexec.ExplainSchemaError("delegate", registered.Definition.Parameters, args, err)
	if path == "prompt" {
		t.Fatalf("explanation claimed the supplied prompt argument was missing: %s", msg)
	}
	if !strings.Contains(msg, "reasoning_effort") {
		t.Fatalf("explanation did not render the hub arm's accepted-argument set: %s", msg)
	}
	delete(args, "name")
	if err := registered.Schema.Validate(args); err != nil {
		t.Fatalf("removing only the extra argument left a schema error: %v", err)
	}
}

// A hub-only profile must refuse an undeclared extra before repair can drop it.
func TestManagerDelegateHubOnlyCallExtraArgumentNamesTheRejectedArgument(t *testing.T) {
	t.Parallel()
	registered := managerDelegateRegistration(t, true)
	res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "hub-only", Name: "delegate",
		Arguments: json.RawMessage(`{"prompt":"worker task","hub":{"cwd":"/tmp","model":"openai/gpt-5.2","watch":{"completion":true}},"name":"watch-delivery-fix","intent":"spawn the worker"}`),
	}, registered, []string{"delegate"}, "delegate", "communicate", "")
	if res.PrevalErr == "" {
		t.Fatal("hub-only call with an extra owned-delegate argument was accepted")
	}
	if strings.Contains(res.PrevalErr, "prompt") {
		t.Fatalf("refusal claimed a supplied required argument was missing: %s", res.PrevalErr)
	}
	if !strings.Contains(res.PrevalErr, "name") {
		t.Fatalf("refusal did not name the rejected argument: %s", res.PrevalErr)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("refusal still recorded argument changes: %+v", res.Changes)
	}
	var args map[string]any
	if err := json.Unmarshal(res.Call.Arguments, &args); err != nil {
		t.Fatal(err)
	}
	delete(args, "name")
	if err := registered.Schema.Validate(args); err != nil {
		t.Fatalf("removing only the extra argument left a schema error: %v", err)
	}
}
