package agent

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/llm"
)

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
func newManagerHubRoot(t *testing.T, adapter *messagingAdapter, client appwire.SessionHubClient, configure ...func(*SessionConfig)) *Session {
	t.Helper()
	root := newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.Manager = true
		for _, apply := range configure {
			apply(cfg)
		}
	})
	if client != nil {
		root.SetHubClient(client)
	}
	return root
}

func TestManagerReadProjectionRejectsLocalOnlyArguments(t *testing.T) {
	client := &managerReadCapture{}
	root := newManagerHubRoot(t, newMessagingAdapter(), client)
	cases := []struct{ name, args string }{
		{"read_transcript", `{"hub":{"ref":"local:worker","format":"jsonl"}}`},
		{"read_transcript", `{"hub":{"ref":"local:worker","expand_turn":4}}`},
		{"read_transcript", `{"hub":{"ref":"local:worker","range":"1-20"}}`},
		{"read_transcript", `{"hub":{"ref":"local:worker"},"format":"jsonl"}`},
		{"job_status", `{"hub":{"ref":"local:worker","target":"job_123"}}`},
		{"job_list", `{"hub":{"mode":"discovery"},"include_nested":true}`},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/"+tc.args, func(t *testing.T) {
			result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "invalid-hub-read", Name: tc.name, Arguments: json.RawMessage(tc.args)})
			if !result.IsError || len(client.requests) != 0 {
				t.Fatalf("local-only argument reached projected hub reader: result=%+v requests=%+v", result, client.requests)
			}
		})
	}
}

func TestManagerReadProjectionUsesExistingTools(t *testing.T) {
	client := &managerReadCapture{}
	root := newManagerHubRoot(t, newMessagingAdapter(), client)
	for _, tc := range []struct {
		name, args string
		assert     func(appwire.SessionOperationRequest) bool
	}{
		{"job_list", `{"hub":{"mode":"discovery","limit":2}}`, func(r appwire.SessionOperationRequest) bool { return r.Discover != nil && r.Discover.Limit == 2 }},
		{"job_status", `{"hub":{"ref":"local:worker"}}`, func(r appwire.SessionOperationRequest) bool { return r.Read != nil && r.Read.Ref == "local:worker" }},
		{"read_transcript", `{"hub":{"ref":"local:worker","cursor":"older","itemLimit":2}}`, func(r appwire.SessionOperationRequest) bool {
			return r.Turns != nil && r.Turns.Cursor == "older" && r.Turns.ItemLimit == 2
		}},
		{"job_list", `{"hub":{"mode":"tasks","ref":"local:worker","offset":2,"limit":2,"snapshot":"hash"}}`, func(r appwire.SessionOperationRequest) bool {
			return r.Tasks != nil && r.Tasks.Ref == "local:worker" && r.Tasks.Offset == 2 && r.Tasks.Limit == 2 && r.Tasks.Snapshot == "hash"
		}},
		{"job_list", `{"hub":{"mode":"activity","ref":"local:worker","resource":"delegates"}}`, func(r appwire.SessionOperationRequest) bool {
			return r.Activity != nil && r.Activity.Resource == appwire.SessionActivityResourceDelegates
		}},
		{"job_list", `{"hub":{"mode":"activity","ref":"local:worker","resource":"jobs","scope":"subtree","cursor":"older","limit":1}}`, func(r appwire.SessionOperationRequest) bool {
			return r.Activity != nil && r.Activity.Ref == "local:worker" && r.Activity.Resource == appwire.SessionActivityResourceJobs && r.Activity.Scope == appwire.SessionActivityScopeSubtree && r.Activity.Cursor == "older" && r.Activity.Limit == 1
		}},
		{"job_status", `{"hub":{"ref":"local:worker","jobId":"job-1"}}`, func(r appwire.SessionOperationRequest) bool { return r.Job != nil && r.Job.JobID == "job-1" }},
		{"read_transcript", `{"hub":{"ref":"local:worker","jobId":"job-1","maxBytes":64}}`, func(r appwire.SessionOperationRequest) bool {
			return r.JobOutput != nil && r.JobOutput.JobID == "job-1" && r.JobOutput.MaxBytes == 64
		}},
		{"model_list", `{"hub":{"host":"remote","refresh":true}}`, func(r appwire.SessionOperationRequest) bool {
			return r.Models != nil && r.Models.Harness == "remote" && r.Models.Refresh
		}},
	} {
		t.Run(tc.name+"/"+tc.args, func(t *testing.T) {
			before := len(client.requests)
			result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "hub-read", Name: tc.name, Arguments: json.RawMessage(tc.args)})
			if result.IsError || len(client.requests) != before+1 || !tc.assert(client.requests[before]) {
				t.Fatalf("existing tool failed typed hub read: %+v requests=%+v", result, client.requests[before:])
			}
		})
	}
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
			_, err := root.invokeHubRead(t.Context(), tc.tool, args)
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

// A Manager hub argument the schema rejects must come back naming the
// property and showing a call the schema accepts. The generic
// `argument "hub" has the wrong type or value. Example: {}` names neither.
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
			// An example a Manager could resend keeps the qualified ref it
			// already supplied; rewriting it to a placeholder passes the
			// schema and then fails ref parsing before dispatch.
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
	root := newManagerHubRoot(t, newMessagingAdapter(), client, func(cfg *SessionConfig) {
		cfg.PluginDirs = pluginDirs
	})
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

// Check the registered schema and its actual executor separately: direct Exec
// must refuse malformed arguments even when schema validation is bypassed.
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
			gotJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			wantJSON, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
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
		root.hubEnabled = true
		root.composeHubRegistry()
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
	root.hubEnabled = false
	root.composeHubRegistry()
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
