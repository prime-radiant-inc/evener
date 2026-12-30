package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func newManagerNumberSession(t *testing.T, pluginDirs []string) (*Session, *managerQuestionClient) {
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

func TestManagerAskRevisionSurvivesJSONRepair(t *testing.T) {
	t.Parallel()
	root, client := newManagerNumberSession(t, nil)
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
	root, client := newManagerNumberSession(t, nil)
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
					root, client := newManagerNumberSession(t, pluginDirs)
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
