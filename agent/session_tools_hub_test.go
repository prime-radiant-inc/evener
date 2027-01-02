package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/auth/githubcopilot"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/google"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/providers/tokenauth"
	"primeradiant.com/evener/llm/registry"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// Only the hub boundary is scripted. Input acceptance and replay use the real
// worker's durable mutation owner, including its persisted pending execution.
type managerCreationClient struct {
	worker        *Session
	stage         string
	createReqs    []appwire.ThreadStartParams
	createHeldErr error
	starts        []appwire.TurnStartParams
}

func newManagerCreation(t *testing.T, adapter *messagingAdapter) (*Session, *managerCreationClient) {
	t.Helper()
	client := &managerCreationClient{worker: newTestSession(t)}
	return newManagerHubRoot(t, adapter, client), client
}

func managerHubCreateRequest(t *testing.T, watch map[string]any) map[string]any {
	t.Helper()
	return map[string]any{
		"prompt": "worker task",
		"hub": map[string]any{
			"cwd": t.TempDir(), "model": "openai/gpt-5.2", "watch": watch,
		},
	}
}

func (*managerCreationClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, nil
}
func (c *managerCreationClient) Invoke(_ context.Context, req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if req.Create != nil {
		c.createReqs = append(c.createReqs, *req.Create)
		if c.createHeldErr != nil {
			return appwire.SessionOperationResponse{}, c.createHeldErr
		}
		if c.stage == "createFailed" {
			return appwire.SessionOperationResponse{}, appwire.WireError{Code: appwire.CodeConflict, Data: appwire.ErrorData{MutationOutcome: appwire.MutationOutcomeNotAccepted}}
		}
		return appwire.SessionOperationResponse{Create: &appwire.ThreadStartResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:" + c.worker.ID(), InstanceID: c.worker.ID()}}}}, nil
	}
	if req.Start != nil {
		c.starts = append(c.starts, *req.Start)
		if c.stage == "notAccepted" {
			return appwire.SessionOperationResponse{}, appwire.WireError{Code: appwire.CodeConflict, Data: appwire.ErrorData{MutationOutcome: appwire.MutationOutcomeNotAccepted}}
		}
		response, err := c.worker.AcceptClientMutationStart(*req.Start)
		if err != nil {
			return appwire.SessionOperationResponse{}, err
		}
		if len(c.starts) == 1 {
			if c.stage == "unknown" {
				return appwire.SessionOperationResponse{}, errors.New("dropped reply")
			}
			if c.stage == "missingReceipt" {
				return appwire.SessionOperationResponse{}, nil
			}
		}
		return appwire.SessionOperationResponse{Start: &response}, nil
	}
	return appwire.SessionOperationResponse{}, errors.New("unexpected operation")
}

func TestManagerCreateRejectsInvalidWatchSelectorsBeforeCreate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		watch map[string]any
	}{
		{name: "empty selector set", watch: map[string]any{"events": []string{}}},
		{name: "unknown event", watch: map[string]any{"events": []string{"unknown"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, client := newManagerCreation(t, newMessagingAdapter())
			_, err := root.hub.CreateDelegate(t.Context(), sessionHubHost{s: root}, managerHubCreateRequest(t, tc.watch))
			if len(client.createReqs) != 0 {
				t.Fatalf("Create calls=%d, want zero before selector rejection", len(client.createReqs))
			}
			if err == nil {
				t.Fatal("invalid watch selectors were accepted")
			}
		})
	}
}

func TestManagerCreateForwarding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, host, effort, wantSource string
	}{
		{name: "completion_only_watch", wantSource: "local"},
		{name: "named_host", host: "host-b", wantSource: "host-b"},
		{name: "reasoning_effort", effort: "high", wantSource: "local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, client := newManagerCreation(t, newMessagingAdapter())
			args := managerHubCreateRequest(t, map[string]any{"events": []string{}, "completion": true})
			if tc.host != "" {
				args["hub"].(map[string]any)["host"] = tc.host
			}
			if tc.effort != "" {
				args["reasoning_effort"] = tc.effort
			}
			value, err := root.hub.CreateDelegate(t.Context(), sessionHubHost{s: root}, args)
			if err != nil {
				t.Fatal(err)
			}
			out, ok := value.(hubtool.CreateOutcome)
			if !ok || out.Created.Status != "created" || out.Watch.Status != "attached" || out.Watch.WatchID == "" || out.Input.Status != "submitted" {
				t.Fatalf("creation stages = %#v", value)
			}
			if len(client.createReqs) != 1 || len(client.starts) != 1 || client.createReqs[0].Source != tc.wantSource || client.createReqs[0].ReasoningEffort != tc.effort {
				t.Fatalf("create=%+v starts=%d", client.createReqs, len(client.starts))
			}
		})
	}
}

func (c *managerCreationClient) Watch(ctx context.Context, req appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	if c.stage == "watchFailed" {
		return nil, appwire.InvalidParams("fixture refusal")
	}
	stream := make(chan appwire.SessionWatchUpdate, 1)
	stream <- appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: "worker-generation", Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: req.Ref, InstanceID: c.worker.ID()}}}, Metadata: appwire.SessionObservationMetadata{Ref: req.Ref, InstanceID: c.worker.ID(), GenerationID: "worker-generation"}}
	go func() { <-ctx.Done(); close(stream) }()
	return stream, nil
}

func TestManagerCreationReturnsPersistedMutationIdentity(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"submitted", "unknown", "missingReceipt", "notAccepted", "watchFailed", "createFailed"} {
		t.Run(stage, func(t *testing.T) {
			adapter := newMessagingAdapter()
			adapter.script("root", func(llm.Request) llm.Response {
				return delegateToolCall("create-worker", map[string]any{"prompt": "worker-input", "hub": map[string]any{"cwd": t.TempDir(), "model": "openai/gpt-5.2", "watch": map[string]any{"events": []string{"communicate"}, "completion": true}}})
			})
			root, client := newManagerCreation(t, adapter)
			client.stage = stage
			if _, err := root.ProcessInput(t.Context(), "create-input", nil); err != nil {
				t.Fatal(err)
			}
			data, err := transcriptview.ReadTranscriptFull(t.Context(), transcriptPath(root.stateDir, root.ID()), "")
			if err != nil {
				t.Fatal(err)
			}
			// Struct decoding would also accept differently cased identity keys.
			var out map[string]map[string]string
			found := false
			for _, entry := range data.Entries {
				for _, part := range entry.Turn.Message.Content {
					if part.ToolResult != nil && part.ToolResult.ToolCallID == "create-worker" {
						body, err := json.Marshal(part.ToolResult.Content)
						if text, ok := part.ToolResult.Content.(string); ok {
							body = []byte(text)
						}
						if err != nil {
							t.Fatal(err)
						}
						if err := json.Unmarshal(body, &out); err != nil {
							t.Fatal(err)
						}
						found = true
					}
				}
			}
			if !found {
				t.Fatal("creation tool result not persisted")
			}
			wantInput := stage
			if stage == "missingReceipt" {
				wantInput = "unknown"
			}
			if stage == "watchFailed" || stage == "createFailed" {
				wantInput = "notSubmitted"
			}
			created, watch, input := out["created"], out["watch"], out["input"]
			if input["status"] != wantInput {
				t.Fatalf("input status=%q want %q", input["status"], wantInput)
			}
			clientMutationID := input["clientMutationId"]
			if len(client.starts) == 0 {
				if clientMutationID != "" {
					t.Fatal("returned mutation ID before generation")
				}
				if stage == "watchFailed" && (created["ref"] == "" || watch["status"] != "failed") {
					t.Fatalf("lost watch failure stage: %+v", out)
				}
				if stage == "createFailed" && created["status"] != "notAccepted" {
					t.Fatalf("lost creation failure: %+v", out)
				}
				return
			}
			if clientMutationID == "" || clientMutationID != client.starts[0].ClientMutationID {
				t.Fatalf("persisted mutation ID=%q, submitted=%q", clientMutationID, client.starts[0].ClientMutationID)
			}
			if created["ref"] == "" || created["instanceId"] != client.worker.ID() || watch["status"] != "attached" {
				t.Fatalf("lost recovery identity: %+v", out)
			}
			if stage == "unknown" || stage == "missingReceipt" {
				value, err := root.hub.InvokeInput(t.Context(), sessionHubHost{s: root}, map[string]any{"to": created["ref"], "input_mode": "start", "content": "worker-input", "client_mutation_id": clientMutationID, "expected_instance_id": created["instanceId"]})
				if err != nil {
					t.Fatal(err)
				}
				response, ok := value.(appwire.SessionOperationResponse)
				if !ok || response.Start == nil || response.Start.Receipt.Disposition != appwire.MutationDispositionReplayed {
					t.Fatalf("retry did not replay: %+v", value)
				}
				snapshot := client.worker.clientMutations.Snapshot()
				if len(snapshot.PendingExecutions) != 1 || len(snapshot.Journal) != 1 {
					t.Fatalf("retry duplicated work: pending=%d journal=%d", len(snapshot.PendingExecutions), len(snapshot.Journal))
				}
			}
		})
	}
}

// A hub-side host refusal stops at the create stage without attaching a watch
// or submitting input.
func TestManagerCreateSurfacesTheHubHostRefusal(t *testing.T) {
	t.Parallel()
	root, client := newManagerCreation(t, newMessagingAdapter())
	client.createHeldErr = appwire.Unavailable("spawn source is not available: ghost")
	args := managerHubCreateRequest(t, map[string]any{"events": []string{}, "completion": true})
	args["hub"].(map[string]any)["host"] = "ghost"
	value, err := root.hub.CreateDelegate(t.Context(), sessionHubHost{s: root}, args)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := value.(hubtool.CreateOutcome)
	if !ok || out.Created.Status == "created" || out.Created.Error == "" {
		t.Fatalf("hub refusal lost: %#v", value)
	}
	if out.Watch.Status != "notAttached" || out.Input.Status != "notSubmitted" {
		t.Fatalf("stages after a refused create: %#v", out)
	}
	if len(client.createReqs) != 1 || len(client.starts) != 0 {
		t.Fatalf("create calls=%d start calls=%d; want one create and no start", len(client.createReqs), len(client.starts))
	}
}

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

func createManagerStopJob(t *testing.T, jm *jobManager, command, parentID string) *jobstore.JobRecord {
	t.Helper()
	jm.setParentJobID(parentID)
	defer jm.setParentJobID("")
	rec, err := jm.createShell(createShellOpts{Command: command})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestManagerStopJobOwner(t *testing.T) {
	for _, includeChildren := range []bool{false, true} {
		t.Run(map[bool]string{false: "job_only", true: "immediate_children"}[includeChildren], func(t *testing.T) {
			jm := newTestJM(t)
			s := &Session{jobManager: jm, id: jm.sessionID}
			parent := createManagerStopJob(t, jm, "parent", "")
			child := createManagerStopJob(t, jm, "child", parent.JobID)
			grandchild := createManagerStopJob(t, jm, "grandchild", child.JobID)
			before, err := loadStoredJobs(jm)
			if err != nil {
				t.Fatal(err)
			}
			result, err := s.StopJobForManager(context.Background(), appwire.SessionJobStopParams{JobID: parent.JobID, IncludeChildren: includeChildren})
			if err != nil || result.JobID != parent.JobID {
				t.Fatalf("job stop=%+v err=%v", result, err)
			}
			after, err := loadStoredJobs(jm)
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != string(jobstore.StatusCancelled) || runningJobByID(t, jm, parent.JobID).StopStatus != jobstore.StatusCancelled {
				t.Fatalf("parent stop not admitted: %+v", result)
			}
			if (runningJobByID(t, jm, child.JobID).StopStatus == jobstore.StatusCancelled) != includeChildren {
				t.Fatalf("child stop flag mismatch: %+v", runningJobByID(t, jm, child.JobID))
			}
			if !reflect.DeepEqual(before[grandchild.JobID], after[grandchild.JobID]) {
				t.Fatal("grandchild stopped, but human include_children stops only immediate children")
			}
			if !includeChildren && !reflect.DeepEqual(before[child.JobID], after[child.JobID]) {
				t.Fatal("unflagged stop changed child")
			}
			if err := jm.finalize(parent.JobID, jobstore.StatusCancelled, "stopped_by_parent", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := s.StopJobForManager(context.Background(), appwire.SessionJobStopParams{JobID: parent.JobID}); err == nil {
				t.Fatal("terminal job accepted")
			}
			settled, err := loadStoredJobs(jm)
			if err != nil {
				t.Fatal(err)
			}
			if settled[parent.JobID].Status != jobstore.StatusCancelled || !reflect.DeepEqual(after[child.JobID], settled[child.JobID]) {
				t.Fatal("terminal refusal changed journal")
			}
			baseline := settled
			if _, err := s.StopJobForManager(context.Background(), appwire.SessionJobStopParams{JobID: "job_unknown"}); err == nil {
				t.Fatal("unknown job accepted")
			}
			if _, err := s.StopJobForManager(context.Background(), appwire.SessionJobStopParams{JobID: "dlg_other"}); err == nil {
				t.Fatal("delegate ID accepted as shell job")
			}
			settled, err = loadStoredJobs(jm)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(baseline, settled) {
				t.Fatal("rejected stop changed journal")
			}
		})
	}
}

func TestManagerStopOwnedDelegateOwner(t *testing.T) {
	s := newSession(t)
	seedStableToolRunningDelegate(t, s, "dlg_manager_parent", "", time.Unix(10, 0).UTC())
	seedStableToolRunningDelegate(t, s, "dlg_manager_child", "dlg_manager_parent", time.Unix(11, 0).UTC())
	result, err := s.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: "dlg_manager_parent"})
	if err != nil || result.JobID != "dlg_manager_parent" {
		t.Fatalf("delegate stop=%+v err=%v", result, err)
	}
	s.delegateController.mu.Lock()
	_, childCovered := s.delegateController.stop.members["dlg_manager_child"]
	s.delegateController.mu.Unlock()
	if !childCovered {
		t.Fatal("owned delegate subtree not stopped")
	}
	if _, err := s.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: "job_wrong"}); err == nil {
		t.Fatal("job ID accepted as stable delegate")
	}
	if _, err := s.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: "dlg_unknown"}); err == nil {
		t.Fatal("unknown stable delegate accepted")
	}
}

func TestManagerStopJobOwnedDelegateSession(t *testing.T) {
	for _, includeChildren := range []bool{false, true} {
		root := newSession(t)
		child := newSession(t)
		child.owningDelegateID = "dlg_owned_child"
		child.jobManager.parentDelegateID = child.owningDelegateID
		root.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child, running: true})
		child.jobManager.forward = root.jobManager.store.Append
		parent := createManagerStopJob(t, child.jobManager, "owned parent", "")
		junior := createManagerStopJob(t, child.jobManager, "owned junior", parent.JobID)
		grandchild := createManagerStopJob(t, child.jobManager, "owned grandchild", junior.JobID)
		result, err := root.StopJobForManager(t.Context(), appwire.SessionJobStopParams{JobID: parent.JobID, IncludeChildren: includeChildren})
		if err != nil || result.JobID != parent.JobID || runningJobByID(t, child.jobManager, parent.JobID).StopStatus != jobstore.StatusCancelled {
			t.Fatalf("direct owned job stop=%+v err=%v", result, err)
		}
		if got := runningJobByID(t, child.jobManager, junior.JobID).StopStatus == jobstore.StatusCancelled; got != includeChildren {
			t.Fatalf("child stopped=%v, includeChildren=%v", got, includeChildren)
		}
		if runningJobByID(t, child.jobManager, grandchild.JobID).StopStatus == jobstore.StatusCancelled {
			t.Fatal("grandchild stopped outside human stopChildren depth")
		}
	}
}

func TestManagerStopOwnedDelegateAlreadySettled(t *testing.T) {
	s := newSession(t)
	const id = "dlg_already_settled"
	descriptor := stableReadonlyDescriptor(s, id)
	started := time.Unix(10, 0).UTC()
	finish := delegateFinishFromRun(delegateTerminalRunInputs{result: "done", communicated: true, descriptor: descriptor, startedAt: started, latestActivityAt: started, endedAt: time.Unix(11, 0).UTC()})
	seedStableReadonlyFinish(t, s, id, descriptor, started, finish, true)
	before := s.delegateController.Snapshot().rows
	for range 2 {
		result, err := s.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: id})
		if err != nil || result.Outcome != "already_stopped" {
			t.Fatalf("settled stop=%+v err=%v", result, err)
		}
	}
	if after := s.delegateController.Snapshot().rows; !reflect.DeepEqual(before, after) {
		t.Fatal("settled stop wrote another stop event")
	}
	if s.delegateController.stop != nil {
		t.Fatal("settled stop started another cancellation cascade")
	}
}

func TestManagerStopJobTerminalRace(t *testing.T) {
	t.Parallel()
	for _, status := range []jobstore.Status{jobstore.StatusCompleted, jobstore.StatusCancelled} {
		for _, includeChildren := range []bool{false, true} {
			name := string(status) + "/job_only"
			if includeChildren {
				name = string(status) + "/include_children"
			}
			t.Run(name, func(t *testing.T) {
				jm := newTestJM(t)
				t.Cleanup(func() { _ = jm.closeStoreOnly() })
				s := &Session{jobManager: jm, id: jm.sessionID}
				parent := createManagerStopJob(t, jm, "parent", "")
				child := createManagerStopJob(t, jm, "child", parent.JobID)
				t.Cleanup(func() { _ = jm.finalize(child.JobID, jobstore.StatusCompleted, "finished", nil) })

				// The hub's earlier JobGet admits this live owned shell. The
				// daemon's own preflight runs only after the real job finishes.
				owner, precheck, err := s.nestedOrLocalJobManager(parent.JobID)
				if err != nil || owner != jm || precheck == nil || precheck.Status != jobstore.StatusRunning || precheck.Type != jobstore.JobShell || precheck.OwnerSessionID != s.id {
					t.Fatalf("live owned precheck: owner=%p record=%+v err=%v", owner, precheck, err)
				}
				if err := jm.finalize(parent.JobID, status, "finished", nil); err != nil {
					t.Fatal(err)
				}
				journal := filepath.Join(jm.dir, "jobs.jsonl")
				before, err := os.ReadFile(journal)
				if err != nil {
					t.Fatal(err)
				}
				result, err := s.StopJobForManager(t.Context(), appwire.SessionJobStopParams{JobID: parent.JobID, IncludeChildren: includeChildren})
				wire := appserver.WireError(err)
				if err == nil || wire.Code != appwire.CodeInvalidParams {
					t.Errorf("terminal stop result=%+v wire code=%d, want %d: %v", result, wire.Code, appwire.CodeInvalidParams, err)
				}
				after, err := os.ReadFile(journal)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, after) {
					t.Fatal("terminal stop appended to the job journal")
				}
				records, err := loadStoredJobs(jm)
				if err != nil {
					t.Fatal(err)
				}
				if records[parent.JobID].Status != status || records[child.JobID].Status != jobstore.StatusRunning || runningJobByID(t, jm, child.JobID).StopStatus != "" {
					t.Fatalf("terminal stop affected parent or child: parent=%+v child=%+v child stop=%q", records[parent.JobID], records[child.JobID], runningJobByID(t, jm, child.JobID).StopStatus)
				}
			})
		}
	}
	t.Run("unrelated_errors", func(t *testing.T) {
		jm := newTestJM(t)
		t.Cleanup(func() { _ = jm.closeStoreOnly() })
		s := &Session{jobManager: jm, id: jm.sessionID}
		for _, params := range []appwire.SessionJobStopParams{
			{JobID: "dlg_not_a_job"},
			{JobID: "job_unknown", MaxWaitMS: -1},
		} {
			_, err := s.StopJobForManager(t.Context(), params)
			if err == nil || appserver.WireError(err).Code != appwire.CodeInvalidParams {
				t.Fatalf("invalid job stop params=%+v: %v", params, err)
			}
		}
		_, err := s.StopJobForManager(t.Context(), appwire.SessionJobStopParams{JobID: "job_unknown"})
		if !errors.Is(err, jobview.ErrNotFound) || appserver.WireError(err).Code != appwire.CodeInternalError {
			t.Fatalf("unknown job should retain not-found error and InternalError wire code: %v", err)
		}
		if err := jm.closeStoreOnly(); err != nil {
			t.Fatal(err)
		}
		_, err = s.StopJobForManager(t.Context(), appwire.SessionJobStopParams{JobID: "job_unknown"})
		if !errors.Is(err, jobstore.ErrStoreClosed) || appserver.WireError(err).Code != appwire.CodeInternalError {
			t.Fatalf("closed store should retain storage error and InternalError wire code: %v", err)
		}
	})
}

// Mutation caught: removing the settled Manager outcome, or changing terminal
// shell outcomes when stopping a naturally settled delegate tree.
// Both delegates and the background shell are created through actual tools.
func TestManagerSettledDelegateAfterRealTreeDrain(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("SETTLED-COORD", "SETTLED-WORKER")
	adapter.script("root", func(llm.Request) llm.Response {
		return delegateToolResponse("coordinator", "SETTLED-COORD")
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("root") })
	adapter.script("SETTLED-COORD", func(llm.Request) llm.Response {
		return delegateToolResponse("worker", "SETTLED-WORKER")
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("coordinator") })
	adapter.script("SETTLED-WORKER", func(llm.Request) llm.Response {
		args, _ := json.Marshal(map[string]any{"command": "printf settled", "mode": "background"})
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: args, Type: "function"})
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("worker") })
	root := newMessagingRoot(t, adapter, nil)
	if _, err := root.ProcessInput(t.Context(), "start", nil); err != nil {
		t.Fatal(err)
	}
	awaitRootReport(t, root)
	rows := root.delegateController.Snapshot().rows
	if len(rows) != 2 {
		t.Fatalf("delegate rows=%d, want 2", len(rows))
	}
	var coordinator, workerSession string
	for _, row := range rows {
		if row.parentID == "" {
			coordinator = row.id
		} else {
			workerSession = row.descriptor.ChildSessionID
			// A root report can precede a shell-notification resumed turn.
			// The live parent, not the root authority owner in the descriptor,
			// holds this nested worker's existing supervision registry.
			root.delegateController.mu.Lock()
			parent := root.delegateController.live[row.parentID].runtime
			root.delegateController.mu.Unlock()
			waitForStableSupervisionRun(t, parent, workerSession)
		}
	}
	for _, row := range rows {
		if row.id == coordinator {
			waitForStableSupervisionRun(t, root, row.descriptor.ChildSessionID)
		}
	}
	for _, row := range root.delegateController.Snapshot().rows {
		if row.currentRunOpen || row.pendingStopSeq != 0 {
			t.Fatalf("unsettled delegate: %s generation=%d", row.id, row.generation)
		}
	}
	store, err := jobstore.Open(filepath.Join(jobsDir(root.stateDir, workerSession), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	records, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("worker shells=%d, want 1", len(records))
	}
	for _, record := range records {
		if !record.Status.IsTerminal() {
			t.Fatalf("settled tree retains running shell: %+v", record)
		}
	}
	result, err := root.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: coordinator})
	if err != nil || result.Outcome != "already_stopped" {
		t.Fatalf("Manager stop=%+v err=%v", result, err)
	}
	// Compare actual human stop outcome, not its additional idle journal event.
	if _, err := jobStopTool(t.Context(), root, map[string]any{"job_id": coordinator}, 0); err != nil {
		t.Fatal(err)
	}
	for _, row := range root.delegateController.Snapshot().rows {
		if row.currentRunOpen {
			t.Fatalf("human stop exposed live run: %+v", row)
		}
	}
	after, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for id, record := range after {
		if !record.Status.IsTerminal() || record.Status != records[id].Status {
			t.Fatalf("human stop changed shell outcome: %+v", record)
		}
	}
}

type managerReadCapture struct {
	managerStateForUnit
	requests []appwire.SessionOperationRequest
	response appwire.SessionOperationResponse
}

func (c *managerReadCapture) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	c.requests = append(c.requests, request)
	return c.response, nil
}

// newManagerHubRoot starts a Manager session and binds client as its hub peer.
func newManagerHubRoot(t *testing.T, adapter *messagingAdapter, client appwire.SessionHubClient) *Session {
	t.Helper()
	root := newMessagingRoot(t, adapter, func(cfg *SessionConfig) { cfg.Manager = true })
	if client != nil {
		root.SetHubClient(client)
	}
	return root
}

// The capture is the external hub peer, not a replacement for the agent's
// registry, read handler, provider shaping or AppWire runtime connection.
type managerReadContractPeer struct {
	requests chan appwire.SessionOperationRequest
}

func (*managerReadContractPeer) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Manager: true}, nil
}

func (p *managerReadContractPeer) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	p.requests <- request
	return appwire.SessionOperationResponse{}, nil
}

func (*managerReadContractPeer) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.InvalidRequest("unused observation")
}

func managerReadContractTransport(t *testing.T, root *Session) <-chan appwire.SessionOperationRequest {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	server := appserver.NewServer(appserver.ServerConfig{})
	installed := make(chan appwire.SessionHubClient, 1)
	server.InstallSessionTools(func(_ context.Context, _ appwire.SessionBinding, client appwire.SessionHubClient) error {
		installed <- client
		return nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(httpServer.Close)
	transport, err := appwire.DialWebSocket(ctx, "ws"+httpServer.URL[len("http"):], httpServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	t.Cleanup(func() { _ = client.Close() })
	peer := &managerReadContractPeer{requests: make(chan appwire.SessionOperationRequest, 1)}
	client.SetSessionTools(appwire.SessionBinding{Ref: "local:manager", InstanceID: "instance", HubID: "hub", BindingID: "binding"}, peer)
	client.Start(t.Context())
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	if err := client.BindSessionTools(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case runtime := <-installed:
		root.SetHubClient(runtime)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return peer.requests
}

func TestManagerWindowedReadSchemasAcceptSelectors(t *testing.T) {
	t.Parallel()
	root, wire := managerProviderSchemas(t)
	raw, err := json.Marshal(wire["read_transcript"])
	if err != nil {
		t.Fatal(err)
	}
	serialized, err := jsonschema.CompileString("https://manager.test/windowed-read.json", string(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		window map[string]any
		extra  map[string]any
		valid  bool
	}{
		{name: "latest", window: map[string]any{"latest": float64(1)}, valid: true},
		{name: "turn", window: map[string]any{"turn": "turn_m2"}, valid: true},
		{name: "since", window: map[string]any{"since": "turn_m2", "limit": float64(3)}, valid: true},
		{name: "before_with_selectors", window: map[string]any{"before": map[string]any{"turnId": "turn_m2", "limit": float64(3)}}, extra: map[string]any{
			"itemTypes": []any{"messages", "reasoning", "commandExecution"}, "previewBytes": float64(256),
			"messageBytes": float64(512), "windowBudgetBytes": float64(1024), "itemLimit": float64(40),
		}, valid: true},
		{name: "mixed", window: map[string]any{"latest": float64(1), "turn": "turn_m2"}, valid: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := map[string]any{"ref": "local:worker", "turnWindow": tc.window}
			maps.Copy(hub, tc.extra)
			args := map[string]any{"hub": hub, "intent": "contract sentinel"}
			for name, schema := range map[string]*jsonschema.Schema{
				"registered":           root.reg.Get("read_transcript").Schema,
				"serialized Responses": serialized,
			} {
				if err := schema.Validate(args); (err == nil) != tc.valid {
					t.Errorf("%s schema valid=%v, want %v: %v", name, err == nil, tc.valid, err)
				}
			}
		})
	}
}

func TestManagerReadContract(t *testing.T) {
	t.Parallel()
	root, wire := managerProviderSchemas(t)
	requests := managerReadContractTransport(t, root)
	compiled := map[string]*jsonschema.Schema{}
	for _, name := range []string{"job_list", "job_status", "read_transcript", "model_list"} {
		raw, err := json.Marshal(wire[name])
		if err != nil {
			t.Fatal(err)
		}
		compiled[name], err = jsonschema.CompileString("https://manager.test/read-contract/"+name+".json", string(raw))
		if err != nil {
			t.Fatal(err)
		}
	}
	zero := int64(0)
	type readCase struct {
		name, tool, args string
		valid            bool
		want             appwire.SessionOperationRequest
	}
	cases := []readCase{
		{"discovery_defaults", "job_list", `{"hub":{"mode":"discovery"}}`, true, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}}},
		{"discovery_all_fields", "job_list", `{"hub":{"mode":"discovery","cursor":"next","limit":2,"searchTerm":"needle","statuses":["running"],"sourceIds":["remote"],"includeSubagents":true,"statusOnly":true}}`, true, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{Cursor: "next", Limit: 2, SearchTerm: "needle", Statuses: []string{"running"}, SourceIDs: []string{"remote"}, IncludeSubagents: true, StatusOnly: true}}},
		{"tasks_defaults", "job_list", `{"hub":{"mode":"tasks","ref":"local:worker"}}`, true, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:worker"}}},
		{"tasks_all_fields", "job_list", `{"hub":{"mode":"tasks","ref":"local:worker","offset":2,"limit":3,"snapshot":"hash"}}`, true, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:worker", Offset: 2, Limit: 3, Snapshot: "hash"}}},
		{"activity_defaults", "job_list", `{"hub":{"mode":"activity","ref":"local:worker","resource":"summary"}}`, true, appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{Ref: "local:worker", Resource: appwire.SessionActivityResourceSummary}}},
		{"activity_all_fields", "job_list", `{"hub":{"mode":"activity","ref":"remote:worker","resource":"jobs","scope":"subtree","cursor":"next","limit":3}}`, true, appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{Ref: "remote:worker", Resource: appwire.SessionActivityResourceJobs, Scope: appwire.SessionActivityScopeSubtree, Cursor: "next", Limit: 3}}},
		{"metadata", "job_status", `{"hub":{"ref":"local:worker"}}`, true, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker"}}},
		{"metadata_empty_job_id", "job_status", `{"hub":{"ref":"local:worker","jobId":""}}`, true, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker"}}},
		{"job_metadata", "job_status", `{"hub":{"ref":"local:worker","jobId":"job-1"}}`, true, appwire.SessionOperationRequest{Job: &appwire.JobsGetParams{Ref: "local:worker", JobID: "job-1"}}},
		{"history_defaults", "read_transcript", `{"hub":{"ref":"local:worker"}}`, true, appwire.SessionOperationRequest{Turns: &appwire.ThreadTurnsListParams{Ref: "local:worker"}}},
		{"history_all_fields", "read_transcript", `{"hub":{"ref":"local:worker","cursor":"next","itemLimit":2}}`, true, appwire.SessionOperationRequest{Turns: &appwire.ThreadTurnsListParams{Ref: "local:worker", Cursor: "next", ItemLimit: 2}}},
		{"history_windowed", "read_transcript", `{"hub":{"ref":"local:worker","turnWindow":{"latest":1},"itemTypes":["messages"]}}`, true, appwire.SessionOperationRequest{Turns: &appwire.ThreadTurnsListParams{Ref: "local:worker", TurnWindow: &appwire.ThreadTurnWindow{Latest: 1}, ItemTypes: []string{"messages"}}}},
		{"history_windowed_all_fields", "read_transcript", `{"hub":{"ref":"local:worker","turnWindow":{"before":{"turnId":"turn_m2","limit":3}},"itemTypes":["messages","reasoning","commandExecution"],"previewBytes":256,"messageBytes":512,"windowBudgetBytes":1024,"itemLimit":40}}`, true, appwire.SessionOperationRequest{Turns: &appwire.ThreadTurnsListParams{Ref: "local:worker", ItemLimit: 40, TurnWindow: &appwire.ThreadTurnWindow{Before: &appwire.ThreadTurnBoundary{TurnID: "turn_m2", Limit: 3}}, ItemTypes: []string{"messages", "reasoning", "commandExecution"}, PreviewBytes: 256, MessageBytes: 512, WindowBudgetBytes: 1024}}},
		{"history_fetch", "read_transcript", `{"hub":{"ref":"local:worker","fetchCursor":"fetch-next"}}`, true, appwire.SessionOperationRequest{Fetch: &appwire.SessionFetchRequest{Ref: "local:worker", FetchCursor: "fetch-next"}}},
		{"history_zero_output_fields", "read_transcript", `{"hub":{"ref":"local:worker","jobId":"","maxBytes":0}}`, true, appwire.SessionOperationRequest{Turns: &appwire.ThreadTurnsListParams{Ref: "local:worker"}}},
		{"output_defaults", "read_transcript", `{"hub":{"ref":"local:worker","jobId":"job-1"}}`, true, appwire.SessionOperationRequest{JobOutput: &appwire.JobsOutputParams{Ref: "local:worker", JobID: "job-1"}}},
		{"output_all_fields", "read_transcript", `{"hub":{"ref":"remote:worker","jobId":"job-1","maxBytes":64,"beforeBytes":0}}`, true, appwire.SessionOperationRequest{JobOutput: &appwire.JobsOutputParams{Ref: "remote:worker", JobID: "job-1", MaxBytes: 64, BeforeBytes: &zero}}},
		{"output_zero_history_fields", "read_transcript", `{"hub":{"ref":"local:worker","jobId":"job-1","cursor":"","itemLimit":0}}`, true, appwire.SessionOperationRequest{JobOutput: &appwire.JobsOutputParams{Ref: "local:worker", JobID: "job-1"}}},
		{"models_all_fields", "model_list", `{"hub":{"host":"remote","cwd":"/work","refresh":true}}`, true, appwire.SessionOperationRequest{Models: &appwire.ModelListParams{Harness: "remote", CWD: "/work", Refresh: true}}},
		{"models_defaults", "model_list", `{"hub":{"host":"local"}}`, true, appwire.SessionOperationRequest{Models: &appwire.ModelListParams{Harness: "local"}}},
		{"missing_mode", "job_list", `{"hub":{}}`, false, appwire.SessionOperationRequest{}},
		{"tasks_missing_ref", "job_list", `{"hub":{"mode":"tasks"}}`, false, appwire.SessionOperationRequest{}},
		{"activity_missing_ref", "job_list", `{"hub":{"mode":"activity","resource":"summary"}}`, false, appwire.SessionOperationRequest{}},
		{"activity_missing_resource", "job_list", `{"hub":{"mode":"activity","ref":"local:worker"}}`, false, appwire.SessionOperationRequest{}},
		{"metadata_missing_ref", "job_status", `{"hub":{}}`, false, appwire.SessionOperationRequest{}},
		{"history_missing_ref", "read_transcript", `{"hub":{}}`, false, appwire.SessionOperationRequest{}},
		{"output_missing_ref", "read_transcript", `{"hub":{"jobId":"job-1"}}`, false, appwire.SessionOperationRequest{}},
		{"models_missing_host", "model_list", `{"hub":{}}`, false, appwire.SessionOperationRequest{}},
		{"discovery_resource", "job_list", `{"hub":{"mode":"discovery","resource":"summary"}}`, false, appwire.SessionOperationRequest{}},
		{"discovery_offset", "job_list", `{"hub":{"mode":"discovery","offset":1}}`, false, appwire.SessionOperationRequest{}},
		{"discovery_ref", "job_list", `{"hub":{"mode":"discovery","ref":"local:worker"}}`, false, appwire.SessionOperationRequest{}},
		{"discovery_scope", "job_list", `{"hub":{"mode":"discovery","scope":"subtree"}}`, false, appwire.SessionOperationRequest{}},
		{"discovery_snapshot", "job_list", `{"hub":{"mode":"discovery","snapshot":"hash"}}`, false, appwire.SessionOperationRequest{}},
		{"tasks_cursor", "job_list", `{"hub":{"mode":"tasks","ref":"local:worker","cursor":"next"}}`, false, appwire.SessionOperationRequest{}},
		{"tasks_resource", "job_list", `{"hub":{"mode":"tasks","ref":"local:worker","resource":"summary"}}`, false, appwire.SessionOperationRequest{}},
		{"tasks_scope", "job_list", `{"hub":{"mode":"tasks","ref":"local:worker","scope":"subtree"}}`, false, appwire.SessionOperationRequest{}},
		{"tasks_discovery_filter", "job_list", `{"hub":{"mode":"tasks","ref":"local:worker","searchTerm":"needle"}}`, false, appwire.SessionOperationRequest{}},
		{"activity_offset", "job_list", `{"hub":{"mode":"activity","ref":"local:worker","resource":"summary","offset":1}}`, false, appwire.SessionOperationRequest{}},
		{"activity_snapshot", "job_list", `{"hub":{"mode":"activity","ref":"local:worker","resource":"summary","snapshot":"hash"}}`, false, appwire.SessionOperationRequest{}},
		{"activity_discovery_filter", "job_list", `{"hub":{"mode":"activity","ref":"local:worker","resource":"summary","sourceIds":["remote"]}}`, false, appwire.SessionOperationRequest{}},
		{"metadata_cursor", "job_status", `{"hub":{"ref":"local:worker","cursor":"next"}}`, false, appwire.SessionOperationRequest{}},
		{"metadata_item_limit", "job_status", `{"hub":{"ref":"local:worker","itemLimit":2}}`, false, appwire.SessionOperationRequest{}},
		{"metadata_max_bytes", "job_status", `{"hub":{"ref":"local:worker","maxBytes":64}}`, false, appwire.SessionOperationRequest{}},
		{"metadata_before_bytes", "job_status", `{"hub":{"ref":"local:worker","beforeBytes":0}}`, false, appwire.SessionOperationRequest{}},
		{"history_max_bytes", "read_transcript", `{"hub":{"ref":"local:worker","maxBytes":64}}`, false, appwire.SessionOperationRequest{}},
		{"history_before_bytes", "read_transcript", `{"hub":{"ref":"local:worker","beforeBytes":0}}`, false, appwire.SessionOperationRequest{}},
		{"history_empty_job_id_with_output", "read_transcript", `{"hub":{"ref":"local:worker","jobId":"","maxBytes":64}}`, false, appwire.SessionOperationRequest{}},
		{"fetch_missing_ref", "read_transcript", `{"hub":{"fetchCursor":"fetch-next"}}`, false, appwire.SessionOperationRequest{}},
		{"fetch_with_window", "read_transcript", `{"hub":{"ref":"local:worker","fetchCursor":"fetch-next","turnWindow":{"latest":1}}}`, false, appwire.SessionOperationRequest{}},
		{"output_cursor", "read_transcript", `{"hub":{"ref":"local:worker","jobId":"job-1","cursor":"next"}}`, false, appwire.SessionOperationRequest{}},
		{"output_item_limit", "read_transcript", `{"hub":{"ref":"local:worker","jobId":"job-1","itemLimit":2}}`, false, appwire.SessionOperationRequest{}},
		{"local_only_format", "read_transcript", `{"hub":{"ref":"local:worker","format":"jsonl"}}`, false, appwire.SessionOperationRequest{}},
		{"local_only_expand_turn", "read_transcript", `{"hub":{"ref":"local:worker","expand_turn":4}}`, false, appwire.SessionOperationRequest{}},
		{"local_only_range", "read_transcript", `{"hub":{"ref":"local:worker","range":"1-20"}}`, false, appwire.SessionOperationRequest{}},
		{"local_only_top_format", "read_transcript", `{"hub":{"ref":"local:worker"},"format":"jsonl"}`, false, appwire.SessionOperationRequest{}},
		{"local_only_top_target", "job_status", `{"hub":{"ref":"local:worker","target":"job_123"}}`, false, appwire.SessionOperationRequest{}},
		{"local_only_top_include_nested", "job_list", `{"hub":{"mode":"discovery"},"include_nested":true}`, false, appwire.SessionOperationRequest{}},
	}
	for _, resource := range []appwire.SessionActivityResource{appwire.SessionActivityResourceDelegates, appwire.SessionActivityResourceWatches} {
		cases = append(cases, readCase{"activity_" + string(resource), "job_list", `{"hub":{"mode":"activity","ref":"local:worker","resource":"` + string(resource) + `"}}`, true, appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{Ref: "local:worker", Resource: resource}}})
	}
	for _, tc := range cases {
		t.Run(tc.tool+"/"+tc.name, func(t *testing.T) {
			var args map[string]any
			if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
				t.Fatal(err)
			}
			args["intent"] = "contract sentinel"
			for name, schema := range map[string]*jsonschema.Schema{"registered": root.reg.Get(tc.tool).Schema, "serialized Responses": compiled[tc.tool]} {
				if err := schema.Validate(args); (err == nil) != tc.valid {
					t.Errorf("%s schema valid=%v, want %v: %v", name, err == nil, tc.valid, err)
				}
			}
			_, err := root.hub.InvokeRead(t.Context(), sessionHubHost{s: root}, tc.tool, args)
			if (err == nil) != tc.valid {
				t.Errorf("read handler valid=%v, want %v: %v", err == nil, tc.valid, err)
			}
			if !tc.valid && err != nil {
				var wireError appwire.WireError
				if !errors.As(err, &wireError) || wireError.Code != appwire.CodeInvalidParams {
					t.Errorf("read handler returned untyped argument refusal: %T %v", err, err)
				}
			}
			checkRequest := func() {
				t.Helper()
				select {
				case got := <-requests:
					if !tc.valid || !reflect.DeepEqual(got, tc.want) {
						t.Errorf("transport request = %+v, want %+v (valid=%v)", got, tc.want, tc.valid)
					}
				default:
					if tc.valid {
						t.Error("valid read did not reach external transport peer")
					}
				}
			}
			checkRequest()
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: tc.name, Name: tc.tool, Arguments: raw})
			if result.IsError == tc.valid {
				t.Errorf("registry error=%v, want %v: %+v", result.IsError, !tc.valid, result)
			}
			checkRequest()
		})
	}
	for _, tc := range []struct {
		tool, args string
		valid      bool
		fails      bool
	}{
		{"job_list", `{}`, true, false},
		{"job_status", `{"job_id":"job_missing"}`, true, true},
		{"read_transcript", `{"transcript_ref":"job:job_missing"}`, false, true},
		{"model_list", `{}`, false, true},
	} {
		t.Run(tc.tool+"/ordinary", func(t *testing.T) {
			var args map[string]any
			if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
				t.Fatal(err)
			}
			args["intent"] = "contract sentinel"
			for name, schema := range map[string]*jsonschema.Schema{"registered": root.reg.Get(tc.tool).Schema, "serialized Responses": compiled[tc.tool]} {
				if err := schema.Validate(args); (err == nil) != tc.valid {
					t.Errorf("%s ordinary schema valid=%v, want %v: %v", name, err == nil, tc.valid, err)
				}
			}
			result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "ordinary", Name: tc.tool, Arguments: json.RawMessage(tc.args)})
			if result.IsError != tc.fails || len(requests) != 0 {
				t.Fatalf("ordinary call error=%v, want %v, hub requests=%d", result.IsError, tc.fails, len(requests))
			}
		})
	}
}

// A Manager hub argument rejection names the offending property and provides a
// valid example call.
func TestManagerJobListHubArgumentRefusalNamesProperty(t *testing.T) {
	t.Parallel()
	root, _ := managerProviderSchemas(t)
	registered := root.reg.Get("job_list")
	for _, tc := range []struct {
		name string
		args string
		want []string
		// wantExampleResource pins the resource a refusal example answers
		// with: the caller's own when the arm accepts it, the schema's
		// first value when it does not.
		wantExampleResource string
	}{
		{"extra_key", `{"hub":{"mode":"discovery","type":"discovery"}}`, []string{"hub", "type"}, ""},
		{"wrong_type", `{"hub":{"mode":"discovery","cursor":123}}`, []string{"hub.cursor", "string"}, ""},
		{"unknown_mode", `{"hub":{"mode":"nope"}}`, []string{"hub.mode", "nope", "discovery"}, ""},
		{"negative_limit", `{"hub":{"mode":"discovery","limit":-5}}`, []string{"hub.limit", "zero or greater"}, ""},
		{"statuses_wrong_item", `{"hub":{"mode":"discovery","statuses":[1]}}`, []string{"hub.statuses", "array of strings"}, ""},
		{"missing_mode", `{"hub":{}}`, []string{"hub", "mode"}, ""},
		{"activity_extra", `{"hub":{"mode":"activity","ref":"local:worker","resource":"summary","bogus":true}}`, []string{"bogus"}, ""},
		{"activity_keeps_resource", `{"hub":{"mode":"activity","ref":"local:worker","resource":"jobs","bogus":true}}`, []string{"bogus"}, "jobs"},
		{"activity_invalid_resource", `{"hub":{"mode":"activity","ref":"local:worker","resource":"nope","bogus":true}}`, []string{"hub.resource", "nope"}, "summary"},
		{"tasks_extra", `{"hub":{"mode":"tasks","ref":"local:worker","bogus":true}}`, []string{"bogus"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := llm.ToolCallData{ID: tc.name, Name: "job_list", Arguments: json.RawMessage(tc.args)}
			res := toolexec.PrepareToolCall(call, registered, []string{"job_list"}, "job_list", "communicate", "")
			if res.PrevalErr == "" {
				t.Fatalf("%s was accepted", tc.args)
			}
			for _, want := range tc.want {
				if !strings.Contains(res.PrevalErr, want) {
					t.Errorf("refusal does not name %q: %q", want, res.PrevalErr)
				}
			}
			example := hubRefusalExample(t, res.PrevalErr)
			exampleHub, ok := example["hub"].(map[string]any)
			if !ok {
				t.Fatalf("refusal example is not a hub call: %v", example)
			}
			if err := registered.Schema.Validate(example); err != nil {
				t.Fatalf("refusal example is not a valid call: %v (%v)", err, example)
			}
			// Keep any supplied qualified ref in the refusal example.
			if tc.wantExampleResource != "" {
				if got, _ := exampleHub["resource"].(string); got != tc.wantExampleResource {
					t.Errorf("refusal example resource = %q, want %q", got, tc.wantExampleResource)
				}
			}
			sentRef := suppliedHubRef(t, tc.args)
			if sentRef == "" {
				return
			}
			if got, _ := exampleHub["ref"].(string); got != sentRef {
				t.Errorf("refusal example ref = %q, want the supplied %q", got, sentRef)
			}
			if _, err := appwire.ParseRef(exampleHub["ref"].(string)); err != nil {
				t.Errorf("refusal example ref does not parse: %v", err)
			}
		})
	}
}

func suppliedHubRef(t *testing.T, args string) string {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(args), &parsed); err != nil {
		t.Fatalf("parse %s: %v", args, err)
	}
	hub, _ := parsed["hub"].(map[string]any)
	refText, _ := hub["ref"].(string)
	if _, err := appwire.ParseRef(refText); err != nil {
		return ""
	}
	return refText
}

func hubRefusalExample(t *testing.T, message string) map[string]any {
	t.Helper()
	_, body, ok := strings.Cut(message, "\nExample: ")
	if !ok {
		t.Fatalf("refusal has no example call: %q", message)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &args); err != nil {
		t.Fatalf("refusal example is not a JSON call: %q", body)
	}
	return args
}

func TestManagerReadContractOrdinarySession(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	requests := managerReadContractTransport(t, root)
	for _, tc := range []struct{ tool, args string }{
		{"job_list", `{"hub":{"mode":"discovery"}}`},
		{"job_status", `{"hub":{"ref":"local:worker"}}`},
		{"read_transcript", `{"hub":{"ref":"local:worker"}}`},
		{"model_list", `{"hub":{"host":"local"}}`},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "forged", Name: tc.tool, Arguments: json.RawMessage(tc.args)})
			if !result.IsError || len(requests) != 0 {
				t.Fatalf("ordinary session admitted Manager read: error=%v, hub requests=%d", result.IsError, len(requests))
			}
		})
	}
}

func newModelBoundSession(t *testing.T, manager bool) *Session {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = manager })
	snapshot := modelavailability.Capture(t.Context(), []string{"provider"}, "provider", func(context.Context, string) ([]string, error) {
		return []string{"a", "b"}, nil
	}, 30*time.Second)
	root.modelSnapshot = &snapshot
	return root
}

func TestOrdinaryModelListKeepsFloatDependentBounds(t *testing.T) {
	t.Parallel()
	for _, manager := range []bool{false, true} {
		t.Run(strconv.FormatBool(manager), func(t *testing.T) {
			root := newModelBoundSession(t, manager)
			for _, prepare := range []bool{false, true} {
				t.Run("prepared_"+strconv.FormatBool(prepare), func(t *testing.T) {
					call := llm.ToolCallData{ID: "ordinary-model-bound", Name: "model_list", Arguments: []byte(`{"max_count":1}`)}
					execute := root.reg.ExecuteCall
					if prepare {
						prepared := toolexec.PrepareToolCall(call, root.reg.Get(call.Name), []string{call.Name}, call.Name, "communicate", "")
						if prepared.PrevalErr != "" {
							if manager {
								return
							}
							t.Fatal(prepared.PrevalErr)
						}
						if manager {
							t.Fatal("Manager-only profile prepared an unavailable ordinary call")
						}
						call = prepared.Call
						execute = root.reg.ExecutePreparedCall
					}
					result := execute(t.Context(), root.currentEnv(), call)
					if manager {
						if !result.IsError {
							t.Fatal("Manager-only profile executed an unavailable ordinary call")
						}
						return
					}
					var page modelavailability.Page
					if err := json.Unmarshal([]byte(result.Output), &page); err != nil || result.IsError {
						t.Fatalf("ordinary model-list result=%+v: %v", result, err)
					}
					if !reflect.DeepEqual(page.Choices, []string{"provider/a"}) || page.Next == "" || page.Terminal {
						t.Errorf("ordinary max_count=1 was not applied: %+v", page)
					}
				})
			}
		})
	}
}

func TestManagerQuestionPrevalidationOrdinaryRepair(t *testing.T) {
	t.Parallel()
	root := newModelBoundSession(t, false)
	registered := root.reg.Get("model_list")
	if registered.PreValidate != nil || registered.UnmarshalArgs != nil {
		t.Fatal("ordinary model_list opted into Manager numeric handling")
	}
	call := llm.ToolCallData{ID: "ordinary-healed-model-bound", Name: "model_list", Arguments: []byte(`{"max_count":"1"}`)}
	prepared := toolexec.PrepareToolCall(call, registered, []string{call.Name}, call.Name, "communicate", "")
	if prepared.PrevalErr != "" || len(prepared.Changes) == 0 {
		t.Fatalf("ordinary numeric string was not healed: %+v", prepared)
	}
	var args map[string]any
	if err := registered.UnmarshalArguments(prepared.Call.Arguments, &args); err != nil || args["max_count"] != float64(1) {
		t.Fatalf("ordinary repaired value/type changed: args=%#v error=%v", args, err)
	}
	result := root.reg.ExecutePreparedCall(t.Context(), root.currentEnv(), prepared.Call)
	var page modelavailability.Page
	if err := json.Unmarshal([]byte(result.Output), &page); err != nil || result.IsError {
		t.Fatalf("ordinary repaired dispatch failed: result=%+v error=%v", result, err)
	}
	if !reflect.DeepEqual(page.Choices, []string{"provider/a"}) || page.Next == "" || page.Terminal {
		t.Errorf("ordinary float-dependent repaired bound was not applied: %+v", page)
	}
}

type managerQuestionClient struct {
	managerReadCapture
}

func newManagerQuestionSession(t *testing.T, pluginDirs ...string) (*Session, *managerQuestionClient) {
	t.Helper()
	client := &managerQuestionClient{}
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.PluginDirs = pluginDirs
	})
	root.SetHubClient(client)
	return root, client
}

func managerCallAndRevisionUpdate(t *testing.T, name string, revision any) (llm.ToolCallData, map[string]any) {
	t.Helper()
	call, _ := numberHookOriginalCall(t, name)
	var args map[string]any
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		t.Fatal(err)
	}
	fields := args
	if name == "job_status" {
		fields = args["hub"].(map[string]any)
	}
	fields["expected_ask_revision"] = revision
	return call, args
}

// Check the registered schema and executor separately so malformed arguments
// are refused even when schema validation is bypassed.
func checkManagerQuestionCall(t *testing.T, root *Session, client *managerQuestionClient, name string, args map[string]any, valid bool, want appwire.SessionOperationRequest) {
	t.Helper()
	registered := root.reg.Get(name)
	if err := registered.Schema.Validate(args); (err == nil) != valid {
		t.Errorf("schema valid=%v, want %v: %v", err == nil, valid, err)
	}
	before := len(client.requests)
	out, err := registered.Exec(t.Context(), root.currentEnv(), args)
	if (err == nil) != valid {
		t.Errorf("executor valid=%v, want %v: %v", err == nil, valid, err)
	}
	if !valid && err != nil {
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
			t.Errorf("refusal code=%v, want InvalidParams", err)
		}
	}
	if valid && !reflect.DeepEqual(out, client.response) {
		t.Errorf("response changed: got %+v want %+v", out, client.response)
	}
	check := func() {
		t.Helper()
		got := client.requests[before:]
		if !valid {
			if len(got) != 0 {
				t.Errorf("invalid call reached hub: %+v", got)
			}
		} else if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(want)
			t.Errorf("hub requests=%s, want %s", gotJSON, wantJSON)
		}
	}
	check()
	before = len(client.requests)
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "question-contract", Name: name, Arguments: raw})
	if result.IsError == valid {
		t.Errorf("registry error=%v, want %v: %+v", result.IsError, !valid, result)
	}
	if valid {
		var rendered appwire.SessionOperationResponse
		if err := json.Unmarshal([]byte(result.Output), &rendered); err != nil || result.Truncated || !reflect.DeepEqual(rendered, client.response) {
			t.Errorf("registry changed response: decoded=%+v truncated=%v error=%v", rendered, result.Truncated, err)
		}
	}
	check()
	if valid {
		before = len(client.requests)
		prepared := toolexec.PrepareToolCall(llm.ToolCallData{ID: "question-prepared-contract", Name: name, Arguments: raw}, registered, []string{name}, name, "communicate", "")
		if prepared.PrevalErr != "" {
			t.Errorf("preparation refused a valid call: %s", prepared.PrevalErr)
		} else {
			result := root.reg.ExecutePreparedCall(t.Context(), root.currentEnv(), prepared.Call)
			if result.IsError {
				t.Errorf("prepared registry refused a valid call: %+v", result)
			}
		}
		check()
	}
}

func TestManagerAskFenceSendContract(t *testing.T) {
	t.Parallel()
	root, client := newManagerQuestionSession(t)
	for _, mode := range []string{"start", "queue", "steer"} {
		for _, typed := range []bool{false, true} {
			for _, revision := range []*uint64{nil, new(uint64(0)), new(uint64(23)), new(uint64(1<<53 + 1)), new(^uint64(0))} {
				fence := "unfenced"
				if revision != nil {
					fence = "revision_" + strconv.FormatUint(*revision, 10)
				}
				t.Run(mode+"/"+map[bool]string{false: "message", true: "input"}[typed]+"/"+fence, func(t *testing.T) {
					args := map[string]any{"to": "local:worker", "input_mode": mode, "client_mutation_id": "mutation-sentinel", "expected_instance_id": "instance-sentinel", "content": "answer-sentinel"}
					input := []appwire.InputItem{{Type: "text", Text: "answer-sentinel"}}
					if typed {
						delete(args, "content")
						args["input"] = []any{map[string]any{"type": "text", "text": "answer-sentinel"}}
					}
					boot := ""
					if revision != nil {
						args["expected_ask_revision"], args["expected_ask_boot_generation"] = *revision, "boot-sentinel"
						boot = "boot-sentinel"
					}
					want := appwire.SessionOperationRequest{}
					switch mode {
					case "start":
						want.Start = &appwire.TurnStartParams{Ref: "local:worker", Input: input, ClientMutationID: "mutation-sentinel", ExpectedInstanceID: "instance-sentinel", ExpectedAskRevision: revision, ExpectedAskBootGeneration: boot}
					case "queue":
						want.Queue = &appwire.TurnQueueParams{Ref: "local:worker", Input: input, ClientMutationID: "mutation-sentinel", ExpectedInstanceID: "instance-sentinel", ExpectedAskRevision: revision, ExpectedAskBootGeneration: boot}
					case "steer":
						want.Steer = &appwire.TurnSteerParams{Ref: "local:worker", Input: input, ClientMutationID: "mutation-sentinel", ExpectedInstanceID: "instance-sentinel", ExpectedAskRevision: revision, ExpectedAskBootGeneration: boot}
					}
					checkManagerQuestionCall(t, root, client, "delegate_send", args, true, want)
				})
			}
		}
	}
	base := map[string]any{"to": "local:worker", "input_mode": "queue", "content": "answer-sentinel", "client_mutation_id": "mutation-sentinel", "expected_instance_id": "instance-sentinel"}
	for name, fields := range map[string]map[string]any{
		"missing_boot":     {"expected_ask_revision": 0},
		"missing_revision": {"expected_ask_boot_generation": "boot-sentinel"},
		"negative":         {"expected_ask_revision": -1, "expected_ask_boot_generation": "boot-sentinel"},
		"fraction":         {"expected_ask_revision": 1.5, "expected_ask_boot_generation": "boot-sentinel"},
		"overflow":         {"expected_ask_revision": json.Number("18446744073709551616"), "expected_ask_boot_generation": "boot-sentinel"},
		"revision_string":  {"expected_ask_revision": "0", "expected_ask_boot_generation": "boot-sentinel"},
		"revision_null":    {"expected_ask_revision": nil, "expected_ask_boot_generation": "boot-sentinel"},
		"revision_bool":    {"expected_ask_revision": false, "expected_ask_boot_generation": "boot-sentinel"},
		"boot_number":      {"expected_ask_revision": 0, "expected_ask_boot_generation": 3},
		"boot_null":        {"expected_ask_revision": 0, "expected_ask_boot_generation": nil},
		"boot_blank":       {"expected_ask_revision": 0, "expected_ask_boot_generation": " "},
		"both_null":        {"expected_ask_revision": nil, "expected_ask_boot_generation": nil},
		"both_inputs":      {"input": []any{}},
		"ordinary_wait":    {"max_wait_ms": 0},
		"unknown":          {"unknown": 0},
	} {
		t.Run(name, func(t *testing.T) {
			args := maps.Clone(base)
			maps.Copy(args, fields)
			checkManagerQuestionCall(t, root, client, "delegate_send", args, false, appwire.SessionOperationRequest{})
		})
	}
	for name, fields := range map[string]map[string]any{
		"revision": {"expected_ask_revision": 0},
		"boot":     {"expected_ask_boot_generation": "boot-sentinel"},
		"pair":     {"expected_ask_revision": 0, "expected_ask_boot_generation": "boot-sentinel"},
	} {
		t.Run("ordinary/"+name, func(t *testing.T) {
			args := map[string]any{"to": "dlg_missing", "content": "answer-sentinel"}
			maps.Copy(args, fields)
			checkManagerQuestionCall(t, root, client, "delegate_send", args, false, appwire.SessionOperationRequest{})
		})
	}
}

func TestManagerPendingAskPageContract(t *testing.T) {
	t.Parallel()
	root, client := newManagerQuestionSession(t)
	read := appwire.HistoryReadResponse(appwire.ThreadReadResponse{
		PendingAskPage: &appwire.PendingAskPage{Composites: []appwire.PendingAskCall{{TurnID: "turn-sentinel", CallID: "call-sentinel"}}, Total: 5, NextOffset: new(3), CalllessCount: 2},
	})
	client.response = appwire.SessionOperationResponse{Read: &read}
	for _, tc := range []struct {
		name string
		hub  map[string]any
		want appwire.SessionOperationRequest
	}{
		{"metadata", map[string]any{"ref": "local:worker"}, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker"}}},
		{"metadata_empty_job", map[string]any{"ref": "local:worker", "jobId": ""}, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker"}}},
		{"job", map[string]any{"ref": "local:worker", "jobId": "job_sentinel"}, appwire.SessionOperationRequest{Job: &appwire.JobsGetParams{Ref: "local:worker", JobID: "job_sentinel"}}},
		{"page_defaults", map[string]any{"ref": "local:worker", "expected_ask_revision": 0, "expected_ask_boot_generation": "boot-sentinel"}, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker", ExpectedAskRevision: new(uint64(0)), ExpectedAskBootGeneration: "boot-sentinel"}}},
		{"page_bounds", map[string]any{"ref": "remote:worker", "expected_ask_revision": 23, "expected_ask_boot_generation": "boot-sentinel", "offset": 2, "limit": 3}, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "remote:worker", ExpectedAskRevision: new(uint64(23)), ExpectedAskBootGeneration: "boot-sentinel", Offset: new(2), Limit: new(3)}}},
		{"page_zero_bounds", map[string]any{"ref": "local:worker", "expected_ask_revision": 0, "expected_ask_boot_generation": "boot-sentinel", "offset": 0, "limit": 0}, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker", ExpectedAskRevision: new(uint64(0)), ExpectedAskBootGeneration: "boot-sentinel", Offset: new(0), Limit: new(0)}}},
		{"page_negative_bounds_for_server_normalization", map[string]any{"ref": "local:worker", "expected_ask_revision": 0, "expected_ask_boot_generation": "boot-sentinel", "offset": -1, "limit": -2}, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker", ExpectedAskRevision: new(uint64(0)), ExpectedAskBootGeneration: "boot-sentinel", Offset: new(-1), Limit: new(-2)}}},
		{"page_exact_large_revision", map[string]any{"ref": "local:worker", "expected_ask_revision": uint64(1<<53 + 1), "expected_ask_boot_generation": "boot-sentinel"}, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker", ExpectedAskRevision: new(uint64(1<<53 + 1)), ExpectedAskBootGeneration: "boot-sentinel"}}},
		{"page_maximum_revision", map[string]any{"ref": "local:worker", "expected_ask_revision": ^uint64(0), "expected_ask_boot_generation": "boot-sentinel"}, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker", ExpectedAskRevision: new(^uint64(0)), ExpectedAskBootGeneration: "boot-sentinel"}}},
		{"page_exact_integer_bounds", map[string]any{"ref": "local:worker", "expected_ask_revision": 0, "expected_ask_boot_generation": "boot-sentinel", "offset": int(^uint(0) >> 1), "limit": -int(^uint(0)>>1) - 1}, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:worker", ExpectedAskRevision: new(uint64(0)), ExpectedAskBootGeneration: "boot-sentinel", Offset: new(int(^uint(0) >> 1)), Limit: new(-int(^uint(0)>>1) - 1)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkManagerQuestionCall(t, root, client, "job_status", map[string]any{"hub": tc.hub}, true, tc.want)
		})
	}
	page := map[string]any{"ref": "local:worker", "expected_ask_revision": 0, "expected_ask_boot_generation": "boot-sentinel", "offset": 0, "limit": 0}
	invalid := map[string]map[string]any{
		"offset_only":       {"ref": "local:worker", "offset": 0},
		"limit_only":        {"ref": "local:worker", "limit": 0},
		"revision_only":     {"ref": "local:worker", "expected_ask_revision": 0},
		"boot_only":         {"ref": "local:worker", "expected_ask_boot_generation": "boot-sentinel"},
		"job_offset_zero":   {"ref": "local:worker", "jobId": "job_sentinel", "offset": 0},
		"job_limit_zero":    {"ref": "local:worker", "jobId": "job_sentinel", "limit": 0},
		"job_revision_zero": {"ref": "local:worker", "jobId": "job_sentinel", "expected_ask_revision": 0},
		"job_boot_empty":    {"ref": "local:worker", "jobId": "job_sentinel", "expected_ask_boot_generation": ""},
	}
	for name, fields := range map[string]map[string]any{
		"page_job":              {"jobId": "job_sentinel"},
		"page_empty_job":        {"jobId": ""},
		"offset_string":         {"offset": "0"},
		"limit_bool":            {"limit": false},
		"offset_fraction":       {"offset": 0.5},
		"limit_fraction":        {"limit": 0.5},
		"offset_null":           {"offset": nil},
		"limit_null":            {"limit": nil},
		"offset_overflow":       {"offset": json.Number("9223372036854775808")},
		"limit_overflow":        {"limit": json.Number("9223372036854775808")},
		"revision_negative":     {"expected_ask_revision": -1},
		"revision_fraction":     {"expected_ask_revision": 1.5},
		"revision_overflow":     {"expected_ask_revision": json.Number("18446744073709551616")},
		"revision_string":       {"expected_ask_revision": "0"},
		"revision_bool":         {"expected_ask_revision": false},
		"revision_null":         {"expected_ask_revision": nil},
		"boot_null":             {"expected_ask_boot_generation": nil},
		"boot_blank":            {"expected_ask_boot_generation": " "},
		"boot_number":           {"expected_ask_boot_generation": 0},
		"job_argument_zero":     {"maxBytes": 0},
		"history_argument_zero": {"itemLimit": 0},
		"camel_case_pair":       {"expectedAskRevision": 0},
	} {
		invalid[name] = maps.Clone(page)
		maps.Copy(invalid[name], fields)
	}
	invalid["missing_ref"] = maps.Clone(page)
	delete(invalid["missing_ref"], "ref")
	for name, hub := range invalid {
		t.Run(name, func(t *testing.T) {
			checkManagerQuestionCall(t, root, client, "job_status", map[string]any{"hub": hub}, false, appwire.SessionOperationRequest{})
		})
	}
	t.Run("ordinary_mixed", func(t *testing.T) {
		checkManagerQuestionCall(t, root, client, "job_status", map[string]any{"hub": page, "target": "job_sentinel"}, false, appwire.SessionOperationRequest{})
	})
	t.Run("history_has_no_page", func(t *testing.T) {
		checkManagerQuestionCall(t, root, client, "read_transcript", map[string]any{"hub": page}, false, appwire.SessionOperationRequest{})
	})
}

func TestManagerAskRevisionSurvivesJSONRepair(t *testing.T) {
	t.Parallel()
	root, client := newManagerQuestionSession(t)
	for _, revision := range []uint64{0, 1<<53 + 1, ^uint64(0)} {
		t.Run(strconv.FormatUint(revision, 10), func(t *testing.T) {
			_, args := managerCallAndRevisionUpdate(t, "job_status", revision)
			raw := []byte(numberHookJSON(t, args))
			call := llm.ToolCallData{ID: "repaired-revision", Name: "job_status", Arguments: raw[:len(raw)-1]}
			prepared := toolexec.PrepareToolCall(call, root.reg.Get(call.Name), []string{call.Name}, call.Name, "communicate", "")
			if prepared.PrevalErr != "" || len(prepared.Changes) == 0 {
				t.Fatalf("JSON repair did not produce a validated call: %+v", prepared)
			}
			var repaired struct {
				Hub struct {
					Revision uint64 `json:"expected_ask_revision"`
				} `json:"hub"`
			}
			if err := json.Unmarshal(prepared.Call.Arguments, &repaired); err != nil || repaired.Hub.Revision != revision {
				t.Errorf("repaired revision=%d, want %d: %v", repaired.Hub.Revision, revision, err)
			}
			before := len(client.requests)
			result := root.reg.ExecutePreparedCall(t.Context(), root.currentEnv(), prepared.Call)
			want := appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{
				Ref: "local:worker", ExpectedAskRevision: new(revision), ExpectedAskBootGeneration: "boot-sentinel",
			}}
			if result.IsError || len(client.requests) != before+1 || !reflect.DeepEqual(client.requests[before], want) {
				t.Errorf("repaired dispatch failed to retain revision %d: %+v, requests=%+v", revision, result, client.requests[before:])
			}
		})
	}
}

func TestManagerQuestionNumberDecoderIsScoped(t *testing.T) {
	t.Parallel()
	root := newManagerHubRoot(t, newMessagingAdapter(), nil)
	for _, definition := range root.reg.Definitions() {
		// The manager question decoder is scoped to its two hub tools. The
		// result tool has its own, narrower output decoder (#5325); every other
		// tool must still use the registry's default float64 decoding.
		want := definition.Name == "delegate_send" || definition.Name == "job_status" || definition.Name == "communicate"
		if got := root.reg.Get(definition.Name).UnmarshalArgs != nil; got != want {
			t.Errorf("%s opted into argument decoding=%v, want %v", definition.Name, got, want)
		}
	}
	raw := []byte(`{"expected_ask_revision":9007199254740993,"max_wait_ms":17,"unrelated":[1.25,9007199254740993],"hub":{"expected_ask_revision":18446744073709551615,"offset":9007199254740993,"limit":23,"max_count":3}}`)
	for _, name := range []string{"delegate_send", "job_status"} {
		t.Run(name, func(t *testing.T) {
			var got, want map[string]any
			if err := root.reg.Get(name).UnmarshalArguments(raw, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
			if got["expected_ask_revision"] != json.Number("9007199254740993") {
				t.Errorf("top-level exact revision=%#v", got["expected_ask_revision"])
			}
			delete(got, "expected_ask_revision")
			delete(want, "expected_ask_revision")
			gotHub, wantHub := got["hub"].(map[string]any), want["hub"].(map[string]any)
			for key, value := range map[string]json.Number{"expected_ask_revision": "18446744073709551615", "offset": "9007199254740993", "limit": "23"} {
				if gotHub[key] != value {
					t.Errorf("%s exact value=%#v, want %#v", key, gotHub[key], value)
				}
				delete(gotHub, key)
				delete(wantHub, key)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("ordinary argument decoding changed: got %#v, want %#v", got, want)
			}
		})
	}
}

func TestManagerAskRevisionPreparationRefusesUnrepresentableValues(t *testing.T) {
	t.Parallel()
	root, client := newManagerQuestionSession(t)
	for _, name := range []string{"delegate_send", "job_status"} {
		for _, revision := range []json.Number{"-1", "18446744073709551616", "1.5", "9007199254740993.5"} {
			t.Run(name+"/"+revision.String(), func(t *testing.T) {
				_, args := managerCallAndRevisionUpdate(t, name, revision)
				call := llm.ToolCallData{ID: "invalid-prepared-revision", Name: name, Arguments: []byte(numberHookJSON(t, args))}
				prepared := toolexec.PrepareToolCall(call, root.reg.Get(name), []string{name}, name, "communicate", "")
				if prepared.PrevalErr == "" {
					result := root.reg.ExecutePreparedCall(t.Context(), root.currentEnv(), prepared.Call)
					if !result.IsError {
						t.Errorf("prepared dispatch accepted unrepresentable revision %s", revision)
					}
				}
				if len(client.requests) != 0 {
					t.Fatalf("unrepresentable revision reached the hub: %+v", client.requests)
				}
			})
		}
	}
}

func TestManagerQuestionSchemaExponentBoundary(t *testing.T) {
	for _, name := range []string{"delegate_send", "job_status"} {
		for _, number := range []json.Number{"1e1000001", "1e-1000001"} {
			for _, route := range []string{"registered", "prepared", "repaired", "hook"} {
				t.Run(name+"/"+number.String()+"/"+route, func(t *testing.T) {
					call, args := managerCallAndRevisionUpdate(t, name, number)
					var pluginDirs []string
					if route == "hook" {
						pluginDir, _ := numberHookPlugin(t, args)
						pluginDirs = []string{pluginDir}
					} else {
						call.Arguments = []byte(numberHookJSON(t, args))
					}
					root, client := newManagerQuestionSession(t, pluginDirs...)
					defer func() {
						if p := recover(); p != nil {
							t.Errorf("selected number panicked on %s: %T", route, p)
						}
						if len(client.requests) != 0 {
							t.Errorf("invalid selected number forwarded: %s", numberHookJSON(t, client.requests))
						}
					}()
					registered := root.reg.Get(name)
					var result tool.ExecResult
					switch route {
					case "registered":
						result = root.reg.ExecuteCall(t.Context(), root.currentEnv(), call)
					case "prepared", "repaired":
						if route == "repaired" {
							call.Arguments = call.Arguments[:len(call.Arguments)-1]
						}
						prepared := toolexec.PrepareToolCall(call, registered, []string{name}, name, "communicate", "")
						if prepared.PrevalErr != "" {
							return
						}
						result = root.reg.ExecutePreparedCall(t.Context(), root.currentEnv(), prepared.Call)
					case "hook":
						result = root.execTool(t.Context(), call, "")
					}
					if !result.IsError {
						t.Errorf("invalid selected number was not refused on %s", route)
					}
				})
			}
		}
	}
}

func TestManagerQuestionPrevalidationComposition(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	client := &managerQuestionClient{}
	root.SetHubClient(client)
	calls := map[string]int{}
	priorError := errors.New("registration-prevalidator-sentinel")
	for _, name := range []string{"delegate_send", "job_status"} {
		base := *root.reg.Get(name)
		base.PreValidate = func(args map[string]any) error {
			calls[name]++
			if args["prior_refusal"] == true {
				return priorError
			}
			return nil
		}
		if err := root.reg.Register(base); err != nil {
			t.Fatal(err)
		}
	}
	for round := range 3 {
		root.mu.Lock()
		root.hub.SetEnabled(true)
		root.composeHubToolsLocked()
		root.mu.Unlock()
		for _, name := range []string{"delegate_send", "job_status"} {
			t.Run(name+"/"+strconv.Itoa(round), func(t *testing.T) {
				registered := root.reg.Get(name)
				refused := map[string]any{"prior_refusal": true, "expected_ask_revision": json.Number("1e1000001")}
				if err := registered.PreValidate(refused); !reflect.ValueOf(err).Equal(reflect.ValueOf(priorError)) {
					t.Fatalf("registration replaced previous prevalidator error: %v", err)
				}
				calls[name] = 0
				call, want := numberHookOriginalCall(t, name)
				call.ID = name + "-" + strconv.Itoa(round)
				if round == 1 {
					call.Arguments = call.Arguments[:len(call.Arguments)-1]
				} else if round == 2 && name == "delegate_send" {
					var args map[string]any
					if err := json.Unmarshal(call.Arguments, &args); err != nil {
						t.Fatal(err)
					}
					args["expected_ask_revision"] = "1"
					call.Arguments = []byte(numberHookJSON(t, args))
				}
				prepared := toolexec.PrepareToolCall(call, registered, []string{name}, name, "communicate", "")
				if prepared.PrevalErr != "" || calls[name] != 1 {
					t.Fatalf("preparation failed or repeated previous callback: %+v calls=%d", prepared, calls[name])
				}
				if (round == 1 || round == 2 && name == "delegate_send") && len(prepared.Changes) == 0 {
					t.Fatal("fixture did not exercise JSON repair or scalar healing")
				}
				before := len(client.requests)
				result := root.reg.ExecutePreparedCall(t.Context(), root.currentEnv(), prepared.Call)
				if result.IsError || calls[name] != 1 || len(client.requests) != before+1 || !reflect.DeepEqual(client.requests[before], want) {
					t.Errorf("prepared dispatch changed previous validation or forwarding: result=%+v calls=%d requests=%s", result, calls[name], numberHookJSON(t, client.requests[before:]))
				}
			})
		}
	}
	root.mu.Lock()
	root.hub.SetEnabled(false)
	root.composeHubToolsLocked()
	root.mu.Unlock()
	for _, name := range []string{"delegate_send", "job_status"} {
		registered := root.reg.Get(name)
		calls[name] = 0
		if err := registered.PreValidate(map[string]any{"expected_ask_revision": json.Number("1e1000001")}); err != nil || calls[name] != 1 {
			t.Errorf("Manager-off did not restore previous prevalidator: error=%v calls=%d", err, calls[name])
		}
		if registered.UnmarshalArgs != nil {
			t.Errorf("Manager-off retained opted-in decoder on %s", name)
		}
	}
}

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

// capturePeerManagerRequest captures a Manager request with peer messaging
// enabled. Each call gets its own root session and cleanup lifetime through
// captureManagerRequest.
func capturePeerManagerRequest(t *testing.T) llm.Request {
	t.Helper()
	_, req := captureManagerRequest(t, func(cfg *SessionConfig) { cfg.PeerMessaging = true })
	return req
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

func TestManagerSchemaArgumentBranches(t *testing.T) {
	t.Parallel()
	root, wire := managerProviderSchemas(t)
	cases := []struct {
		tool, name, args string
		valid            bool
	}{
		{"job_list", "ordinary", `{}`, true},
		{"job_list", "hub", `{"hub":{"mode":"discovery"}}`, true},
		{"job_list", "mixed", `{"hub":{"mode":"discovery"},"limit":1}`, false},
		{"job_list", "missing_mode", `{"hub":{}}`, false},
		{"job_list", "wrong_mode", `{"hub":{"mode":"other"}}`, false},
		{"job_status", "ordinary", `{"job_id":"job_1"}`, true},
		{"job_status", "hub", `{"hub":{"ref":"local:worker"}}`, true},
		{"job_status", "mixed", `{"hub":{"ref":"local:worker"},"job_id":"job_1"}`, false},
		{"job_status", "missing", `{}`, false},
		{"job_status", "malformed", `{"hub":{"ref":1}}`, false},
		{"read_transcript", "ordinary_unavailable_in_profile", `{"transcript_ref":"job:job_1"}`, false},
		{"read_transcript", "hub", `{"hub":{"ref":"local:worker","itemLimit":2}}`, true},
		{"read_transcript", "mixed", `{"hub":{"ref":"local:worker"},"format":"jsonl"}`, false},
		{"read_transcript", "missing_ref", `{"hub":{}}`, false},
		{"read_transcript", "malformed", `{"hub":{"ref":"local:worker","itemLimit":"two"}}`, false},
		{"model_list", "ordinary_unavailable_in_profile", `{}`, false},
		{"model_list", "hub", `{"hub":{"host":"local"}}`, true},
		{"model_list", "mixed", `{"hub":{"host":"local"},"max_count":1}`, false},
		{"model_list", "missing_host", `{"hub":{}}`, false},
		{"model_list", "malformed", `{"hub":{"host":false}}`, false},
		{"job_watch", "ordinary", `{"operation":"list"}`, true},
		{"job_watch", "hub", `{"operation":"create","hub":{"ref":"local:worker","events":["status"]}}`, true},
		{"job_watch", "completion_only", `{"operation":"create","hub":{"ref":"local:worker","completion":true}}`, true},
		{"job_watch", "empty_events_without_completion", `{"operation":"create","hub":{"ref":"local:worker","events":[]}}`, false},
		{"job_watch", "empty_events_with_completion", `{"operation":"create","hub":{"ref":"local:worker","events":[],"completion":true}}`, true},
		{"job_watch", "unknown_event", `{"operation":"create","hub":{"ref":"local:worker","events":["unknown"]}}`, false},
		{"job_watch", "missing_operation", `{"hub":{"ref":"local:worker","events":[]}}`, false},
		{"job_watch", "wrong_operation", `{"operation":"other"}`, false},
		{"job_watch", "malformed", `{"operation":"create","hub":{"ref":1,"events":[]}}`, false},
		{"delegate", "ordinary", `{"prompt":"work"}`, true},
		{"delegate", "hub", `{"prompt":"work","hub":{"cwd":"/tmp","model":"model","watch":{"events":["communicate"]}}}`, true},
		{"delegate", "completion_only", `{"prompt":"work","hub":{"cwd":"/tmp","model":"model","watch":{"completion":true}}}`, true},
		{"delegate", "completion_only_with_empty_events", `{"prompt":"work","hub":{"cwd":"/tmp","model":"model","watch":{"events":[],"completion":true}}}`, true},
		{"delegate", "empty_events_without_completion", `{"prompt":"work","hub":{"cwd":"/tmp","model":"model","watch":{"events":[]}}}`, false},
		{"delegate", "unknown_watch_event", `{"prompt":"work","hub":{"cwd":"/tmp","model":"model","watch":{"events":["unknown"]}}}`, false},
		{"delegate", "mixed", `{"prompt":"work","max_wait_ms":1,"hub":{"cwd":"/tmp","model":"model","watch":{"events":[]}}}`, false},
		{"delegate", "missing_prompt", `{"hub":{"cwd":"/tmp","model":"model","watch":{"events":[]}}}`, false},
		{"delegate", "malformed", `{"prompt":"work","hub":{"cwd":"/tmp","model":"model","watch":{"events":true}}}`, false},
		{"delegate_send", "ordinary", `{"to":"dlg_1","content":"work"}`, true},
		{"delegate_send", "ordinary_wait", `{"to":"dlg_1","content":"work","max_wait_ms":1}`, true},
		{"delegate_send", "hub_message", `{"to":"local:worker","input_mode":"start","content":"work","client_mutation_id":"id","expected_instance_id":"instance"}`, true},
		{"delegate_send", "hub_input", `{"to":"local:worker","input_mode":"queue","input":[{"type":"text","text":"work"}],"client_mutation_id":"id","expected_instance_id":"instance"}`, true},
		{"delegate_send", "both_input_forms", `{"to":"local:worker","input_mode":"steer","content":"work","input":[],"client_mutation_id":"id","expected_instance_id":"instance"}`, false},
		{"delegate_send", "mixed_wait", `{"to":"local:worker","input_mode":"start","content":"work","client_mutation_id":"id","expected_instance_id":"instance","max_wait_ms":1}`, false},
		{"delegate_send", "mixed_ordinary", `{"to":"dlg_1","content":"work","client_mutation_id":"id"}`, false},
		{"delegate_send", "missing_receipt_identity", `{"to":"local:worker","input_mode":"start","content":"work"}`, false},
		{"delegate_send", "wrong_mode", `{"to":"local:worker","input_mode":"other","content":"work","client_mutation_id":"id","expected_instance_id":"instance"}`, false},
		{"delegate_send", "malformed", `{"to":"dlg_1","content":false}`, false},
		{"job_stop", "ordinary", `{"job_id":"job_1"}`, true},
		{"job_stop", "interrupt", `{"hub":{"mode":"interrupt","arguments":{"ref":"local:worker","clientMutationId":"id","expectedInstanceId":"instance"}}}`, true},
		{"job_stop", "delegate", `{"hub":{"mode":"delegate","arguments":{"ref":"local:worker","delegateId":"dlg_1"}}}`, true},
		{"job_stop", "owned_delegate", `{"hub":{"mode":"owned_delegate","arguments":{"ref":"local:worker","delegateId":"dlg_1"}}}`, true},
		{"job_stop", "job", `{"hub":{"mode":"job","arguments":{"ref":"local:worker","jobId":"job_1"}}}`, true},
		{"job_stop", "shutdown", `{"hub":{"mode":"shutdown","arguments":{"ref":"local:worker"}}}`, true},
		{"job_stop", "force_stop", `{"hub":{"mode":"force_stop","arguments":{"ref":"local:worker"}}}`, true},
		{"job_stop", "mixed", `{"job_id":"job_1","hub":{"mode":"shutdown","arguments":{"ref":"local:worker"}}}`, false},
		{"job_stop", "missing", `{}`, false},
		{"job_stop", "wrong_mode", `{"hub":{"mode":"other","arguments":{"ref":"local:worker"}}}`, false},
		{"job_stop", "wrong_payload", `{"hub":{"mode":"job","arguments":{"ref":"local:worker","delegateId":"dlg_1"}}}`, false},
		{"job_stop", "malformed", `{"hub":{"mode":"shutdown","arguments":{"ref":1}}}`, false},
		{"session_control", "clear", `{"action":"clear","arguments":{"ref":"local:worker","clientMutationId":"id","expectedInstanceId":"instance"}}`, true},
		{"session_control", "resume_optional_fields", `{"action":"resume","arguments":{"ref":"local:worker"}}`, true},
		{"session_control", "missing", `{"action":"clear"}`, false},
		{"session_control", "wrong_action", `{"action":"other","arguments":{"ref":"local:worker"}}`, false},
		{"session_control", "wrong_payload", `{"action":"clear","arguments":{"ref":"local:worker","name":"other"}}`, false},
		{"session_control", "forged_proof", `{"action":"clear","arguments":{"ref":"local:worker","managerProof":{}}}`, false},
		{"session_control", "malformed", `{"action":"clear","arguments":{"ref":false}}`, false},
	}
	compiled := map[string]*jsonschema.Schema{}
	for _, name := range managerComposedSchemaNames {
		raw, err := json.Marshal(wire[name])
		if err != nil {
			t.Fatal(err)
		}
		compiled[name], err = jsonschema.CompileString("https://manager.test/"+name+".json", string(raw))
		if err != nil {
			t.Fatalf("compile serialized %s: %v", name, err)
		}
	}
	for _, tc := range cases {
		t.Run(tc.tool+"/"+tc.name, func(t *testing.T) {
			var args map[string]any
			if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
				t.Fatal(err)
			}
			if err := root.reg.Get(tc.tool).Schema.Validate(args); (err == nil) != tc.valid {
				t.Errorf("registered schema valid=%v, want %v: %v", err == nil, tc.valid, err)
			}
			args["intent"] = "Checking Manager argument branches."
			if err := compiled[tc.tool].Validate(args); (err == nil) != tc.valid {
				t.Errorf("serialized Responses schema valid=%v, want %v: %v", err == nil, tc.valid, err)
			}
		})
	}
}

// A Manager session composes its job_watch wrapper once per tool-set rebuild.
// The wrapper's ordinary-branch availability must be decided at that compose
// time, like the read and input tools beside it, so a concurrent registry or
// profile rebuild cannot flip a tool call's branch after the model has
// resolved it.
func TestManagerJobWatchOrdinaryBranchDecidedAtCompose(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter()
	adapter.script("root", func(llm.Request) llm.Response { return agenttest.FinalResponse("idle") })
	root := newManagerPromptRoot(t, adapter, func(cfg *SessionConfig) { cfg.Manager = true })

	stub := tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "job_watch",
			Description: "stub ordinary job_watch",
			Parameters:  map[string]any{"properties": map[string]any{}},
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return "stub ordinary job_watch ran", nil
		},
	}
	root.mu.Lock()
	root.hub.SetEnabled(false)
	root.composeHubToolsLocked()
	root.reg.Remove("job_watch")
	if err := root.reg.Register(stub); err != nil {
		root.mu.Unlock()
		t.Fatal(err)
	}
	root.hub.SetEnabled(true)
	root.rebuildToolDefsCache()
	held := *root.reg.Get("job_watch")
	// The runtime mutation the compose/execution gap exposes: the ordinary
	// tool disappears while the previously composed wrapper is still callable.
	root.hub.SetEnabled(false)
	root.composeHubToolsLocked()
	root.reg.Remove("job_watch")
	root.hub.SetEnabled(true)
	root.rebuildToolDefsCache()
	root.mu.Unlock()

	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	got, err := held.Exec(context.Background(), env, map[string]any{})
	if err != nil {
		t.Fatalf("held wrapper should dispatch to its composed ordinary tool, got error: %v", err)
	}
	if got != "stub ordinary job_watch ran" {
		t.Fatalf("held wrapper result = %v, want the composed ordinary tool's result", got)
	}
}

// The Manager's delegate_send alternatives for a peer message must be
// disjoint: a provider that rewrites anyOf to oneOf rejects an argument
// object that satisfies two alternatives at once, so a retry that also
// carries content has exactly one alternative to satisfy.
func TestManagerDelegateSendPeerAlternativesAreDisjoint(t *testing.T) {
	t.Parallel()
	req := capturePeerManagerRequest(t)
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

func walkSchemaNodes(schema map[string]any, path string, includeExtra bool, visit func(map[string]any, string)) {
	visit(schema, path)
	for _, keyword := range []string{"properties", "$defs", "patternProperties"} {
		if !includeExtra && keyword != "properties" {
			continue
		}
		if children, ok := schema[keyword].(map[string]any); ok {
			for name, child := range children {
				if m, ok := child.(map[string]any); ok {
					walkSchemaNodes(m, path+"."+keyword+"."+name, includeExtra, visit)
				}
			}
		}
	}
	for _, keyword := range []string{"items", "not", "additionalProperties"} {
		if !includeExtra && keyword != "items" {
			continue
		}
		if child, ok := schema[keyword].(map[string]any); ok {
			walkSchemaNodes(child, path+"."+keyword, includeExtra, visit)
		}
	}
	for _, keyword := range []string{"anyOf", "oneOf", "allOf"} {
		if children, ok := schema[keyword].([]any); ok {
			for i, child := range children {
				if m, ok := child.(map[string]any); ok {
					walkSchemaNodes(m, fmt.Sprintf("%s.%s[%d]", path, keyword, i), includeExtra, visit)
				}
			}
		}
	}
}

func checkManagerSchemaTypes(t *testing.T, schema map[string]any, path string) {
	t.Helper()
	walkSchemaNodes(schema, path, true, func(node map[string]any, p string) {
		if node["type"] == nil {
			t.Errorf("%s: schema node has no explicit type", p)
		}
	})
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
		gReq := llm.Request{Model: res.WireID, Tools: tools, Messages: []llm.Message{llm.User("schema check")}}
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

func checkManagerRequiredInProperties(t *testing.T, schema map[string]any, path string) {
	t.Helper()
	walkSchemaNodes(schema, path, false, func(node map[string]any, p string) {
		if reqRaw, ok := node["required"].([]any); ok && len(reqRaw) > 0 {
			props, _ := node["properties"].(map[string]any)
			for _, item := range reqRaw {
				if field, _ := item.(string); props == nil || props[field] == nil {
					t.Errorf("%s: required field %q is not defined in properties", p, field)
				}
			}
		}
	})
}

func TestManagerProviderSchemasRewriteAnyOfOnCopilotGeminiWire(t *testing.T) {
	t.Parallel()
	// Peer messaging composes the retry alternative into delegate_send.
	req := capturePeerManagerRequest(t)
	stateDir := t.TempDir()
	if err := githubcopilot.SaveAuth(stateDir, "github-copilot", githubcopilot.AuthRecord{
		Instance: "github-copilot", Scheme: githubcopilot.AuthScheme, Version: 1,
		AccessToken: "github-access-token", CopilotToken: "copilot-session-token", AccountID: "account-1",
		ObtainedAt: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), CopilotExpiry: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	r, err := registry.Load(registry.WithNoUserLayer(), registry.WithoutCache(), registry.WithOffline(true), registry.WithStateRoot(stateDir), registry.WithEnv(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal(err)
	}
	r.ApplyLiveListing("github-copilot", registry.LiveListing{Authoritative: true, Rows: []registry.Model{{ID: "gemini-3.8-flash"}, {ID: "gemini-4-carbon"}}})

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
			cReq := llm.Request{Model: res.WireID, Tools: shaped.Tools, Messages: []llm.Message{llm.User("schema check")}}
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
				tool, name, args string
				valid            bool
			}{
				{"delegate", "combined_events_and_completion", `{"prompt":"work","intent":"launch worker","hub":{"cwd":"/repo","model":"github-copilot/gemini-4-carbon","watch":{"events":["question","approval"],"completion":true}}}`, true},
				{"delegate", "events_only", `{"prompt":"work","intent":"launch worker","hub":{"cwd":"/repo","model":"github-copilot/gemini-4-carbon","watch":{"events":["question"]}}}`, true},
				{"delegate", "completion_only", `{"prompt":"work","intent":"launch worker","hub":{"cwd":"/repo","model":"github-copilot/gemini-4-carbon","watch":{"completion":true}}}`, true},
				{"delegate", "completion_with_empty_events", `{"prompt":"work","intent":"launch worker","hub":{"cwd":"/repo","model":"github-copilot/gemini-4-carbon","watch":{"events":[],"completion":true}}}`, true},
				{"delegate", "empty_watch_rejected", `{"prompt":"work","intent":"launch worker","hub":{"cwd":"/repo","model":"github-copilot/gemini-4-carbon","watch":{}}}`, false},
				{"delegate_send", "peer_content_only", `{"to":"local:peer","intent":"ask the peer","content":"hello"}`, true},
				{"delegate_send", "peer_retry_only", `{"to":"local:peer","intent":"ask the peer","retryMessageId":"m1"}`, true},
				{"delegate_send", "peer_retry_with_content", `{"to":"local:peer","intent":"ask the peer","retryMessageId":"m1","content":"again"}`, true},
				{"delegate_send", "peer_empty_rejected", `{"to":"local:peer","intent":"ask the peer"}`, false},
				{"delegate_send", "peer_unrelated_field_only_rejected", `{"to":"local:peer","intent":"ask the peer","client_mutation_id":"m1"}`, false},
				{"delegate_send", "manager_input_content", `{"to":"local:worker","intent":"steer the worker","input_mode":"steer","client_mutation_id":"m2","expected_instance_id":"i1","content":"hello"}`, true},
				{"job_watch", "combined_events_and_completion", `{"operation":"create","intent":"watch worker","hub":{"ref":"local:worker","events":["communicate"],"completion":true}}`, true},
				{"job_watch", "completion_only", `{"operation":"create","intent":"watch worker","hub":{"ref":"local:worker","completion":true}}`, true},
				{"job_watch", "events_only", `{"operation":"create","intent":"watch worker","hub":{"ref":"local:worker","events":["status"]}}`, true},
				{"job_watch", "completion_false_only_rejected", `{"operation":"create","intent":"watch worker","hub":{"ref":"local:worker","completion":false}}`, false},
			} {
				rawSchema, err := json.Marshal(seen[tc.tool])
				if err != nil {
					t.Fatal(err)
				}
				compiled, err := jsonschema.CompileString("https://manager.test/copilot/"+tc.tool+"/"+tc.name+".json", string(rawSchema))
				if err != nil {
					t.Fatalf("%s/%s compile: %v", tc.tool, tc.name, err)
				}
				var args map[string]any
				if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
					t.Fatalf("%s/%s args: %v", tc.tool, tc.name, err)
				}
				if err := compiled.Validate(args); (err == nil) != tc.valid {
					t.Errorf("%s/%s: serialized Copilot schema valid=%v, want %v (err=%v)", tc.tool, tc.name, err == nil, tc.valid, err)
				}
			}
		})
	}
}

func checkNoAnyOfOutsideNot(t *testing.T, schema map[string]any, path string) {
	t.Helper()
	walkSchemaNodes(schema, path, false, func(node map[string]any, p string) {
		if _, hasAnyOf := node["anyOf"]; hasAnyOf {
			t.Errorf("%s: Copilot Gemini wire schema must not carry anyOf outside not", p)
		}
	})
}

func TestLiveGeminiManagerToolSchemas(t *testing.T) {
	if !contextmgr.LiveEvalEnabled(os.Getenv(contextmgr.LiveEvalOptInEnv)) {
		t.Skipf("set %s=1 to run live Gemini Manager tool schema validation", contextmgr.LiveEvalOptInEnv)
	}
	targetRef := strings.TrimSpace(os.Getenv("EVENER_LIVE_GEMINI_REF"))
	if targetRef == "" {
		targetRef = "vertex-arc/gemini-4-neon"
	}
	providersConfig, authPath, err := memoryEvalDiscover()
	if err != nil {
		t.Skipf("live provider sources unavailable: %v", err)
	}
	home, _ := os.UserHomeDir()
	credStore, err := credentials.LoadStore(skillsLiveCredentialsPath(home, providersConfig))
	if err != nil {
		t.Fatalf("credentials.LoadStore: %v", err)
	}
	stateRoot := filepath.Dir(filepath.Dir(authPath))
	r, err := registry.Load(
		registry.WithConfigPath(providersConfig),
		registry.WithCredentials(skillsLiveCredentialSource{store: credStore}),
		registry.WithStateRoot(stateRoot),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	res, err := r.Resolve(targetRef)
	if err != nil {
		t.Skipf("cannot resolve %s: %v", targetRef, err)
	}
	prof, err := provider.Resolve(r, targetRef)
	if err != nil {
		t.Fatalf("provider.Resolve(%s): %v", targetRef, err)
	}
	liveClient := llm.NewClient(llm.WithRegistry(r), llm.WithClientStateDir(stateRoot))
	cfg := SessionConfig{StateDir: t.TempDir(), Manager: true}
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(liveClient, withTestSessionNamer(liveClient, prof), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	tools := sess.ToolDefinitions()
	seen := make(map[string]bool, len(tools))
	for _, td := range tools {
		seen[td.Name] = true
	}
	for _, name := range managerComposedSchemaNames {
		if !seen[name] {
			t.Fatalf("Manager session ToolDefinitions missing %q", name)
		}
	}

	send := func(t *testing.T, catalog []llm.ToolDefinition) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		maxTok := 32
		liveReq := llm.Request{
			Provider:  res.Instance,
			Model:     res.ModelID,
			MaxTokens: &maxTok,
			Tools:     catalog,
			Messages:  []llm.Message{llm.User("Reply with the single word ok. Do not call any tool.")},
		}
		stream, err := liveClient.Stream(ctx, liveReq)
		if err != nil {
			return err
		}
		var streamErr error
		for ev := range stream.Events() {
			if ev.Type == llm.StreamEventError {
				streamErr = ev.Err
			}
		}
		if closeErr := stream.Close(); closeErr != nil && streamErr == nil {
			streamErr = closeErr
		}
		return streamErr
	}

	t.Run("all_tools", func(t *testing.T) {
		t.Parallel()
		if err := send(t, tools); err != nil {
			t.Errorf("all tools (%d) rejected by %s: %v", len(tools), targetRef, err)
		}
	})

	t.Run("hub_only/delegate_send", func(t *testing.T) {
		t.Parallel()
		td := hubtool.SendDefinition(tool.DefDelegateSendNamed(tool.DefaultResultToolName), false, false)
		if err := send(t, []llm.ToolDefinition{td}); err != nil {
			t.Errorf("hub-only delegate_send rejected by %s: %v", targetRef, err)
		}
	})

	t.Run("third_party_inherited_combinators", func(t *testing.T) {
		t.Parallel()
		strictFalse := false
		td := llm.ToolDefinition{
			Name:        "mcp_inherited_probe",
			Description: "Third-party schema with combinator-inherited and undefined required fields.",
			Strict:      &strictFalse,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"a": map[string]any{"type": "string"},
					"b": map[string]any{"type": "string"},
				},
				"required": []any{"ghost"},
				"anyOf": []any{
					map[string]any{"type": "object", "required": []string{"a"}},
					map[string]any{"type": "object", "required": []any{"b"}},
				},
			},
		}
		if err := send(t, []llm.ToolDefinition{td}); err != nil {
			t.Errorf("third-party inherited combinator schema rejected by %s: %v", targetRef, err)
		}
	})
}

// liveCopilotGeminiRequestTimeout bounds one live model stream so a hung
// request cannot hold the opt-in gate. The route admits most requests in
// seconds, but the heaviest reasoning model queues under a burst, so the bound
// sits far above the observed admission time and is a hang guard, not a
// latency budget.
const liveCopilotGeminiRequestTimeout = 180 * time.Second

// liveCopilotGeminiModels are the Copilot models the schema defect was
// reproduced on. Both are served over Chat Completions and received the same
// tool schemas the Manager session advertises.
var liveCopilotGeminiModels = []string{"gemini-3.8-flash", "gemini-4-carbon"}

// TestManagerProviderSchemasAgainstCopilotGeminiLive proves every tool a
// Manager session advertises is accepted by Copilot's Gemini Chat Completions
// route, individually and in one request. The route rejected anyOf in a tool
// schema with HTTP 400 before the builder converted it.
//
// It needs EVENER_LIVE_TESTS=1 and the developer's own provider configuration
// and Copilot record; without the opt-in it skips. It never writes a provider
// state root: the registry and the scoped authenticator both read the paths the
// launch would use.
func TestManagerProviderSchemasAgainstCopilotGeminiLive(t *testing.T) {
	if !contextmgr.LiveEvalEnabled(os.Getenv(contextmgr.LiveEvalOptInEnv)) {
		t.Skipf("set %s=1 to run the live Copilot Gemini schema gate", contextmgr.LiveEvalOptInEnv)
	}
	providersConfig, authPath, err := memoryEvalDiscover()
	if err != nil {
		t.Skipf("live user provider sources unavailable: %v", err)
	}
	stateRoot := filepath.Dir(filepath.Dir(authPath))
	reg, err := registry.Load(
		registry.WithConfigPath(providersConfig),
		registry.WithStateRoot(stateRoot),
		registry.WithCredentials(skillsLiveCredentialSource{}),
	)
	if err != nil {
		t.Fatalf("load the live registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(reg), llm.WithClientStateDir(stateRoot))
	ctx := llm.WithScopedAuthenticator(t.Context(), registry.AuthOAuthGitHubCopilot, tokenauth.ScopedCopilot(stateRoot))

	for _, model := range liveCopilotGeminiModels {
		ref := "github-copilot/" + model
		resolved, err := client.Resolve(ref)
		if err != nil {
			t.Fatalf("%s: resolve the live route: %v", model, err)
		}
		if resolved.Protocol != registry.ProtocolOpenAIChat {
			t.Fatalf("%s: protocol = %s, want the Chat Completions route", model, resolved.Protocol)
		}
		if !registry.BoolValue(resolved.Caps.ToolSchemaAnyOfAsOneOf) {
			t.Fatalf("%s: the resolved route does not state the anyOf rewrite", model)
		}
		prof, err := provider.Resolve(reg, ref)
		if err != nil {
			t.Fatalf("%s: provider.Resolve: %v", model, err)
		}
		cfg := SessionConfig{StateDir: t.TempDir(), Manager: true}
		cfg.testOnly = sharingHostProbe(cfg.testOnly)
		sess, err := NewSession(client, withTestSessionNamer(client, prof), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err != nil {
			t.Fatalf("%s: NewSession: %v", model, err)
		}
		t.Cleanup(sess.Close)
		tools := sess.ToolDefinitions()
		seen := make(map[string]bool, len(tools))
		for _, td := range tools {
			seen[td.Name] = true
		}
		for _, name := range managerComposedSchemaNames {
			if !seen[name] {
				t.Fatalf("%s: Manager session ToolDefinitions missing %q", model, name)
			}
		}
		t.Run(model, func(t *testing.T) {
			for _, td := range tools {
				t.Run(td.Name, func(t *testing.T) {
					liveCopilotGeminiSchemaAccepted(ctx, t, client, model, []llm.ToolDefinition{td})
				})
			}
			t.Run("all_manager_tools", func(t *testing.T) {
				liveCopilotGeminiSchemaAccepted(ctx, t, client, model, tools)
			})
		})
	}
}

// liveCopilotGeminiSchemaAccepted drives one real stream and fails on an open
// error or an in-band error event. The response content is irrelevant: the
// contract under test is that the endpoint accepts the emitted tool schemas.
func liveCopilotGeminiSchemaAccepted(parent context.Context, t *testing.T, client *llm.Client, model string, tools []llm.ToolDefinition) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, liveCopilotGeminiRequestTimeout)
	defer cancel()
	stream, err := client.Stream(ctx, llm.Request{
		Provider:  "github-copilot",
		Model:     model,
		Messages:  []llm.Message{llm.User("Call no tools. Reply with ok.")},
		Tools:     tools,
		MaxTokens: new(64),
	})
	if err != nil {
		t.Fatalf("stream open: %v", err)
	}
	defer stream.Close()
	for event := range stream.Events() {
		if event.Type == llm.StreamEventError && event.Err != nil {
			t.Fatalf("stream error: %v", event.Err)
		}
	}
}
