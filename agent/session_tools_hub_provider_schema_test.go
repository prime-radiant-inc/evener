package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/auth/githubcopilot"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/google"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

var managerComposedSchemaNames = []string{"job_list", "job_status", "read_transcript", "model_list", "job_watch", "delegate_send", "delegate", "job_stop", "session_control", "schedule"}

func captureManagerRequest(t *testing.T, configure ...func(*SessionConfig)) (*Session, llm.Request) {
	t.Helper()
	adapter := newMessagingAdapter()
	adapter.script("root", func(llm.Request) llm.Response { return agenttest.FinalResponse("captured") })
	root := newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.Manager = true
		for _, apply := range configure {
			apply(cfg)
		}
	})
	root.SetHubClient(&managerStateForUnit{})
	if _, err := root.ProcessInput(t.Context(), "capture Manager tool definitions", nil); err != nil {
		t.Fatal(err)
	}
	return root, adapter.waitForRequests(t, "root", 1)[0]
}

func loadOfflineRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	r, err := registry.Load(registry.WithNoUserLayer(), registry.WithoutCache(), registry.WithOffline(true), registry.WithStateRoot(t.TempDir()), registry.WithEnv(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Capture the actual agent request, then use the production Sol route's shaping,
// Responses body builder and JSON encoding. No auth store or network is used.
func managerProviderSchemas(t *testing.T) (*Session, map[string]map[string]any) {
	t.Helper()
	root, req := captureManagerRequest(t)
	r := loadOfflineRegistry(t)
	res, err := r.Resolve("openai-codex/gpt-6.1-sol")
	if err != nil {
		t.Fatal(err)
	}
	if res.Protocol != registry.ProtocolOpenAIResponses || !registry.BoolValue(res.Caps.StrictTools) || !registry.BoolValue(res.Caps.ResponsesLite) {
		t.Fatalf("Sol route changed: protocol=%s capabilities=%+v", res.Protocol, res.Caps)
	}
	req = llm.ShapeRequest(req, res)
	req.Model = res.ModelID
	body, err := (&responses.Protocol{}).BuildBody(req, res)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Input []struct {
			Type  string `json:"type"`
			Tools []struct {
				Name       string         `json:"name"`
				Parameters map[string]any `json:"parameters"`
				Strict     *bool          `json:"strict"`
			} `json:"tools"`
		} `json:"input"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&wire); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, item := range wire.Input {
		if item.Type != "additional_tools" {
			continue
		}
		for _, definition := range item.Tools {
			if slices.Contains(managerComposedSchemaNames, definition.Name) {
				if out[definition.Name] != nil {
					t.Fatalf("duplicate Manager tool %s", definition.Name)
				}
				if definition.Strict == nil || *definition.Strict {
					t.Errorf("serialized %s must explicitly preserve its non-strict argument schema", definition.Name)
				} else {
					t.Logf("serialized %s strict:%v", definition.Name, *definition.Strict)
				}
				for _, advertised := range req.Tools {
					if advertised.Name != definition.Name {
						continue
					}
					before, err := json.Marshal(advertised.Parameters)
					if err != nil {
						t.Fatal(err)
					}
					after, err := json.Marshal(definition.Parameters)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(before, after) {
						t.Errorf("serialized %s changed the advertised argument constraints", definition.Name)
					}
				}
				out[definition.Name] = definition.Parameters
			}
		}
	}
	for _, name := range managerComposedSchemaNames {
		if out[name] == nil || root.reg.Get(name) == nil || root.reg.Get(name).Schema == nil {
			t.Fatalf("missing registered or serialized Manager tool %s", name)
		}
	}
	return root, out
}

func TestManagerProviderSchemaPreservesNumericBounds(t *testing.T) {
	t.Parallel()
	root, wire := managerProviderSchemas(t)
	for _, name := range []string{"delegate_send", "job_status"} {
		raw, err := json.Marshal(wire[name])
		if err != nil {
			t.Fatal(err)
		}
		serialized, err := jsonschema.CompileString("https://manager.test/numeric/"+name+".json", string(raw))
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			revision string
			valid    bool
		}{
			{"-1", false},
			{"0", true},
			{"18446744073709551615", true},
			{"18446744073709551616", false},
		} {
			t.Run(name+"/"+tc.revision, func(t *testing.T) {
				pair := map[string]any{"expected_ask_revision": json.Number(tc.revision), "expected_ask_boot_generation": "boot-sentinel"}
				var args map[string]any
				if name == "delegate_send" {
					args = pair
					args["to"], args["input_mode"], args["content"] = "local:worker", "queue", "answer-sentinel"
					args["client_mutation_id"], args["expected_instance_id"] = "mutation-sentinel", "instance-sentinel"
				} else {
					pair["ref"] = "local:worker"
					args = map[string]any{"hub": pair}
				}
				args["intent"] = "numeric sentinel"
				for boundary, schema := range map[string]*jsonschema.Schema{"registered": root.reg.Get(name).Schema, "serialized": serialized} {
					if err := schema.Validate(args); (err == nil) != tc.valid {
						t.Errorf("%s schema valid=%v, want %v: %v", boundary, err == nil, tc.valid, err)
					}
				}
			})
		}
	}
}

func TestManagerProviderSchemasHaveExplicitTypes(t *testing.T) {
	t.Parallel()
	root, wire := managerProviderSchemas(t)
	for _, name := range managerComposedSchemaNames {
		t.Run(name, func(t *testing.T) {
			// Check both sides: strictification must not hide a bad source node.
			registered, err := json.Marshal(root.reg.Get(name).Definition.Parameters)
			if err != nil {
				t.Fatal(err)
			}
			var source map[string]any
			if err := json.Unmarshal(registered, &source); err != nil {
				t.Fatal(err)
			}
			checkManagerSchemaTypes(t, source, "registered")
			checkManagerSchemaTypes(t, wire[name], "responses.input.additional_tools.parameters")
		})
	}
}

// This is the specific explicit-type contract exposed by the live rejection,
// not an implementation or claim of OpenAI's full supported-schema validator.
// Follow schema keywords only, never enum values or other instance annotations.
func checkManagerSchemaTypes(t *testing.T, schema map[string]any, path string) {
	t.Helper()
	if schema["type"] == nil {
		t.Errorf("%s: schema node has no explicit type", path)
	}
	for _, keyword := range []string{"properties", "$defs", "patternProperties"} {
		if children, ok := schema[keyword].(map[string]any); ok {
			for name, child := range children {
				checkManagerSchemaTypes(t, child.(map[string]any), path+"."+keyword+"."+name)
			}
		}
	}
	for _, keyword := range []string{"items", "not", "additionalProperties"} {
		if child, ok := schema[keyword].(map[string]any); ok {
			checkManagerSchemaTypes(t, child, path+"."+keyword)
		}
	}
	for _, keyword := range []string{"anyOf", "oneOf", "allOf"} {
		if children, ok := schema[keyword].([]any); ok {
			for i, child := range children {
				checkManagerSchemaTypes(t, child.(map[string]any), fmt.Sprintf("%s.%s[%d]", path, keyword, i))
			}
		}
	}
}

func TestManagerProviderSchemasDefineRequiredPropertiesOnGoogleWire(t *testing.T) {
	t.Parallel()
	_, req := captureManagerRequest(t)
	r := loadOfflineRegistry(t)
	res, err := r.Resolve("google/gemini-3.8-flash")
	if err != nil {
		t.Fatal(err)
	}

	checkGoogleTools := func(t *testing.T, tools []llm.ToolDefinition, wantNames []string) {
		t.Helper()
		gReq := llm.Request{
			Model:    res.WireID,
			Tools:    tools,
			Messages: []llm.Message{llm.User("schema check")},
		}
		body, err := (&google.Protocol{}).BuildBody(gReq, res)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Tools []struct {
				Type       string         `json:"type"`
				Name       string         `json:"name"`
				Parameters map[string]any `json:"parameters"`
			} `json:"tools"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&wire); err != nil {
			t.Fatal(err)
		}
		emitted, changed := (&google.Protocol{}).EmitToolSchemas(tools, res)
		if !changed || len(emitted) != len(tools) {
			t.Fatalf("EmitToolSchemas returned len=%d changed=%v, want len=%d changed=true", len(emitted), changed, len(tools))
		}
		seen := make(map[string]bool, len(wire.Tools))
		var funcIndex int
		for _, toolDecl := range wire.Tools {
			if toolDecl.Type != "function" {
				continue
			}
			seen[toolDecl.Name] = true
			checkManagerRequiredInProperties(t, toolDecl.Parameters, "google."+toolDecl.Name)
			wireBytes, err := json.Marshal(toolDecl.Parameters)
			if err != nil {
				t.Fatal(err)
			}
			pricedBytes, err := json.Marshal(emitted[funcIndex].Parameters)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(wireBytes, pricedBytes) {
				t.Errorf("tool %q: EmitToolSchemas bytes differ from BuildBody wire bytes", toolDecl.Name)
			}
			funcIndex++
		}
		for _, name := range wantNames {
			if !seen[name] {
				t.Errorf("serialized Google Interactions body missing Manager tool %q", name)
			}
		}
	}

	t.Run("ordinary_and_hub_session_tools", func(t *testing.T) {
		shaped := llm.ShapeRequest(req, res)
		checkGoogleTools(t, shaped.Tools, managerComposedSchemaNames)
	})

	t.Run("hub_only_manager_tools", func(t *testing.T) {
		hubOnly := []llm.ToolDefinition{
			hubtool.ReadDefinition(tool.DefJobStatusNamed(tool.DefaultResultToolName), false),
			hubtool.ReadDefinition(tool.DefJobListNamed(tool.DefaultResultToolName), false),
			hubtool.ReadDefinition(tool.DefReadTranscript(), false),
			hubtool.ReadDefinition(tool.DefModelList(), false),
			hubtool.DelegateDefinition(tool.DefDelegate(), false),
			hubtool.SendDefinition(tool.DefDelegateSendNamed(tool.DefaultResultToolName), false, false),
		}
		names := make([]string, len(hubOnly))
		for i, td := range hubOnly {
			names[i] = td.Name
		}
		checkGoogleTools(t, hubOnly, names)
	})
}

// Gemini Interactions validates each schema object independently and rejects
// any non-negated object whose required field is absent from its own properties.
func checkManagerRequiredInProperties(t *testing.T, schema map[string]any, path string) {
	t.Helper()
	if reqRaw, ok := schema["required"].([]any); ok && len(reqRaw) > 0 {
		props, _ := schema["properties"].(map[string]any)
		for _, item := range reqRaw {
			field, _ := item.(string)
			if props == nil || props[field] == nil {
				t.Errorf("%s: required field %q is not defined in properties", path, field)
			}
		}
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		for name, child := range props {
			if m, ok := child.(map[string]any); ok {
				checkManagerRequiredInProperties(t, m, path+".properties."+name)
			}
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		checkManagerRequiredInProperties(t, items, path+".items")
	}
	for _, keyword := range []string{"anyOf", "oneOf", "allOf"} {
		if children, ok := schema[keyword].([]any); ok {
			for i, child := range children {
				if m, ok := child.(map[string]any); ok {
					checkManagerRequiredInProperties(t, m, fmt.Sprintf("%s.%s[%d]", path, keyword, i))
				}
			}
		}
	}
}

func TestManagerProviderSchemasRewriteAnyOfOnCopilotGeminiWire(t *testing.T) {
	t.Parallel()
	// Peer messaging composes the retry alternative into delegate_send.
	_, req := captureManagerRequest(t, func(cfg *SessionConfig) { cfg.PeerMessaging = true })
	stateDir := t.TempDir()
	if err := githubcopilot.SaveAuth(stateDir, "github-copilot", githubcopilot.AuthRecord{
		Instance:      "github-copilot",
		Scheme:        githubcopilot.AuthScheme,
		Version:       1,
		AccessToken:   "github-access-token",
		CopilotToken:  "copilot-session-token",
		AccountID:     "account-1",
		ObtainedAt:    time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC),
		CopilotExpiry: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	r, err := registry.Load(
		registry.WithNoUserLayer(),
		registry.WithoutCache(),
		registry.WithOffline(true),
		registry.WithStateRoot(stateDir),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatal(err)
	}
	r.ApplyLiveListing("github-copilot", registry.LiveListing{
		Authoritative: true,
		Rows: []registry.Model{
			{ID: "gemini-3.8-flash"},
			{ID: "gemini-4-carbon"},
		},
	})

	for _, ref := range []string{"github-copilot/gemini-3.8-flash", "github-copilot/gemini-4-carbon"} {
		t.Run(ref, func(t *testing.T) {
			res, err := r.Resolve(ref)
			if err != nil {
				t.Fatalf("Resolve(%s): %v", ref, err)
			}
			if res.Protocol != registry.ProtocolOpenAIChat {
				t.Fatalf("%s: protocol = %s, want %s", ref, res.Protocol, registry.ProtocolOpenAIChat)
			}
			if !registry.BoolValue(res.Caps.ToolSchemaAnyOfAsOneOf) {
				t.Fatalf("%s: ToolSchemaAnyOfAsOneOf = false, want true", ref)
			}
			shaped := llm.ShapeRequest(req, res)
			cReq := llm.Request{
				Model:    res.WireID,
				Tools:    shaped.Tools,
				Messages: []llm.Message{llm.User("schema check")},
			}
			body, err := (&chatcompletions.Protocol{}).BuildBody(cReq, res)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Tools []struct {
					Type     string `json:"type"`
					Function struct {
						Name       string         `json:"name"`
						Parameters map[string]any `json:"parameters"`
					} `json:"function"`
				} `json:"tools"`
			}
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			if err := decoder.Decode(&wire); err != nil {
				t.Fatal(err)
			}
			emitted, changed := (&chatcompletions.Protocol{}).EmitToolSchemas(shaped.Tools, res)
			if !changed || len(emitted) != len(shaped.Tools) {
				t.Fatalf("EmitToolSchemas returned len=%d changed=%v, want len=%d changed=true", len(emitted), changed, len(shaped.Tools))
			}
			seen := make(map[string]map[string]any, len(wire.Tools))
			for i, td := range wire.Tools {
				name := td.Function.Name
				seen[name] = td.Function.Parameters
				checkNoAnyOfOutsideNot(t, td.Function.Parameters, ref+"."+name)
				wireBytes, err := json.Marshal(td.Function.Parameters)
				if err != nil {
					t.Fatal(err)
				}
				pricedBytes, err := json.Marshal(emitted[i].Parameters)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(wireBytes, pricedBytes) {
					t.Errorf("tool %q: EmitToolSchemas bytes differ from BuildBody wire bytes", name)
				}
			}
			for _, name := range managerComposedSchemaNames {
				if seen[name] == nil {
					t.Errorf("%s: serialized wire body missing Manager tool %q", ref, name)
				}
			}
			// Documented combined watch selectors (events + completion:true)
			// must stay valid after anyOf -> oneOf conversion on both delegate
			// and job_watch.
			for _, tc := range []struct {
				tool  string
				name  string
				args  map[string]any
				valid bool
			}{
				{
					tool: "delegate", name: "combined_events_and_completion", valid: true,
					args: map[string]any{
						"prompt": "work",
						"intent": "launch worker",
						"hub": map[string]any{
							"cwd":   "/repo",
							"model": "github-copilot/gemini-4-carbon",
							"watch": map[string]any{"events": []any{"question", "approval"}, "completion": true},
						},
					},
				},
				{
					tool: "delegate", name: "events_only", valid: true,
					args: map[string]any{
						"prompt": "work",
						"intent": "launch worker",
						"hub": map[string]any{
							"cwd":   "/repo",
							"model": "github-copilot/gemini-4-carbon",
							"watch": map[string]any{"events": []any{"question"}},
						},
					},
				},
				{
					tool: "delegate", name: "completion_only", valid: true,
					args: map[string]any{
						"prompt": "work",
						"intent": "launch worker",
						"hub": map[string]any{
							"cwd":   "/repo",
							"model": "github-copilot/gemini-4-carbon",
							"watch": map[string]any{"completion": true},
						},
					},
				},
				{
					tool: "delegate", name: "completion_with_empty_events", valid: true,
					args: map[string]any{
						"prompt": "work",
						"intent": "launch worker",
						"hub": map[string]any{
							"cwd":   "/repo",
							"model": "github-copilot/gemini-4-carbon",
							"watch": map[string]any{"events": []any{}, "completion": true},
						},
					},
				},
				{
					tool: "delegate", name: "empty_watch_rejected", valid: false,
					args: map[string]any{
						"prompt": "work",
						"intent": "launch worker",
						"hub": map[string]any{
							"cwd":   "/repo",
							"model": "github-copilot/gemini-4-carbon",
							"watch": map[string]any{},
						},
					},
				},
				{
					tool: "delegate_send", name: "peer_content_only", valid: true,
					args: map[string]any{"to": "local:peer", "intent": "ask the peer", "content": "hello"},
				},
				{
					tool: "delegate_send", name: "peer_retry_only", valid: true,
					args: map[string]any{"to": "local:peer", "intent": "ask the peer", "retryMessageId": "m1"},
				},
				{
					tool: "delegate_send", name: "peer_retry_with_content", valid: true,
					args: map[string]any{"to": "local:peer", "intent": "ask the peer", "retryMessageId": "m1", "content": "again"},
				},
				{
					tool: "delegate_send", name: "peer_empty_rejected", valid: false,
					args: map[string]any{"to": "local:peer", "intent": "ask the peer"},
				},
				{
					tool: "delegate_send", name: "peer_unrelated_field_only_rejected", valid: false,
					args: map[string]any{"to": "local:peer", "intent": "ask the peer", "client_mutation_id": "m1"},
				},
				{
					tool: "delegate_send", name: "manager_input_content", valid: true,
					args: map[string]any{
						"to": "local:worker", "intent": "steer the worker", "input_mode": "steer", "client_mutation_id": "m2", "expected_instance_id": "i1", "content": "hello",
					},
				},
				{
					tool: "job_watch", name: "combined_events_and_completion", valid: true,
					args: map[string]any{
						"operation": "create",
						"intent":    "watch worker",
						"hub":       map[string]any{"ref": "local:worker", "events": []any{"communicate"}, "completion": true},
					},
				},
				{
					tool: "job_watch", name: "completion_only", valid: true,
					args: map[string]any{
						"operation": "create",
						"intent":    "watch worker",
						"hub":       map[string]any{"ref": "local:worker", "completion": true},
					},
				},
				{
					tool: "job_watch", name: "events_only", valid: true,
					args: map[string]any{
						"operation": "create",
						"intent":    "watch worker",
						"hub":       map[string]any{"ref": "local:worker", "events": []any{"status"}},
					},
				},
				{
					tool: "job_watch", name: "completion_false_only_rejected", valid: false,
					args: map[string]any{
						"operation": "create",
						"intent":    "watch worker",
						"hub":       map[string]any{"ref": "local:worker", "completion": false},
					},
				},
			} {
				rawSchema, err := json.Marshal(seen[tc.tool])
				if err != nil {
					t.Fatal(err)
				}
				compiled, err := jsonschema.CompileString("https://manager.test/copilot/"+tc.tool+"/"+tc.name+".json", string(rawSchema))
				if err != nil {
					t.Fatalf("%s/%s compile: %v", tc.tool, tc.name, err)
				}
				if err := compiled.Validate(tc.args); (err == nil) != tc.valid {
					t.Errorf("%s/%s: serialized Copilot schema valid=%v, want %v (err=%v)", tc.tool, tc.name, err == nil, tc.valid, err)
				}
			}
		})
	}
}

func checkNoAnyOfOutsideNot(t *testing.T, schema map[string]any, path string) {
	t.Helper()
	if _, hasAnyOf := schema["anyOf"]; hasAnyOf {
		t.Errorf("%s: Copilot Gemini wire schema must not carry anyOf outside not", path)
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		for name, child := range props {
			if m, ok := child.(map[string]any); ok {
				checkNoAnyOfOutsideNot(t, m, path+".properties."+name)
			}
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		checkNoAnyOfOutsideNot(t, items, path+".items")
	}
	for _, keyword := range []string{"oneOf", "allOf"} {
		if children, ok := schema[keyword].([]any); ok {
			for i, child := range children {
				if m, ok := child.(map[string]any); ok {
					checkNoAnyOfOutsideNot(t, m, fmt.Sprintf("%s.%s[%d]", path, keyword, i))
				}
			}
		}
	}
}

// The Manager's delegate_send alternatives for a peer message must be
// disjoint: a provider that rewrites anyOf to oneOf rejects an argument
// object that satisfies two alternatives at once, so a retry that also
// carries content has exactly one alternative to satisfy.
func TestManagerDelegateSendPeerAlternativesAreDisjoint(t *testing.T) {
	t.Parallel()
	_, req := captureManagerRequest(t, func(cfg *SessionConfig) { cfg.PeerMessaging = true })
	var schema map[string]any
	for _, def := range req.Tools {
		if def.Name == "delegate_send" {
			schema = def.Parameters
		}
	}
	if schema == nil {
		t.Fatal("Manager request carries no delegate_send tool")
	}
	branches, ok := schema["anyOf"].([]any)
	if !ok || len(branches) != 2 {
		t.Fatalf("delegate_send alternatives = %v, want two", schema["anyOf"])
	}
	var message map[string]any
	for _, branch := range branches {
		if _, isInput := branch.(map[string]any)["oneOf"]; !isInput {
			message = branch.(map[string]any)
		}
	}
	alternatives, ok := message["anyOf"].([]any)
	if !ok || len(alternatives) != 2 {
		t.Fatalf("peer message alternatives = %v, want two", message["anyOf"])
	}
	compile := func(keyword string, schema map[string]any) *jsonschema.Schema {
		t.Helper()
		raw, err := json.Marshal(schema)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := jsonschema.CompileString("https://manager.test/delegate_send/"+keyword+".json", string(raw))
		if err != nil {
			t.Fatal(err)
		}
		return compiled
	}
	either := compile("either", map[string]any{"anyOf": alternatives})
	both := compile("both", map[string]any{"allOf": alternatives})
	peer := func(fields map[string]any) map[string]any {
		args := map[string]any{"to": "local:peer", "intent": "ask the peer"}
		maps.Copy(args, fields)
		return args
	}
	for name, args := range map[string]map[string]any{
		"content":            peer(map[string]any{"content": "hello"}),
		"retry":              peer(map[string]any{"retryMessageId": "m1"}),
		"retry with content": peer(map[string]any{"retryMessageId": "m1", "content": "again"}),
	} {
		if err := either.Validate(args); err != nil {
			t.Errorf("%s: a peer message with %s is rejected: %v", name, name, err)
		}
	}
	for name, args := range map[string]map[string]any{
		"content":            peer(map[string]any{"content": "hello"}),
		"retry":              peer(map[string]any{"retryMessageId": "m1"}),
		"retry with content": peer(map[string]any{"retryMessageId": "m1", "content": "again"}),
		"nothing":            peer(nil),
	} {
		if err := both.Validate(args); err == nil {
			t.Errorf("%s: satisfies both peer message alternatives", name)
		}
	}
	if err := either.Validate(peer(nil)); err == nil {
		t.Error("a peer message with neither content nor a retry ID is accepted")
	}
}
