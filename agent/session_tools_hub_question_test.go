package agent

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"strconv"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

type managerQuestionClient struct {
	managerReadCapture
	response appwire.SessionOperationResponse
}

func (c *managerQuestionClient) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	c.requests = append(c.requests, request)
	return c.response, nil
}

func newManagerQuestionSession(t *testing.T, pluginDirs ...string) (*Session, *managerQuestionClient) {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.PluginDirs = pluginDirs
	})
	client := &managerQuestionClient{}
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
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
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
