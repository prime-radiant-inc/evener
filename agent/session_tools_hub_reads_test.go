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
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/llm"
)

type managerReadCapture struct {
	managerStateForUnit
	requests []appwire.SessionOperationRequest
}

func (c *managerReadCapture) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	c.requests = append(c.requests, request)
	return appwire.SessionOperationResponse{Actor: appwire.SessionActor{Kind: "manager"}}, nil
}

func TestManagerReadProjectionRejectsLocalOnlyArguments(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	client := &managerReadCapture{}
	root.SetHubClient(client)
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
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	client := &managerReadCapture{}
	root.SetHubClient(client)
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
