package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// A Manager tool invoked before its runtime-private binding lands waits for
// the binding rather than failing immediately.
func TestManagerWatchCreateWaitsForHubBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
		updates := make(chan appwire.SessionWatchUpdate, 1)
		updates <- rosterUpdate(1, true, rosterEntry("local:worker", "new"))
		client := &managerSetupCancelClient{
			view:     appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
			watchCtx: make(chan context.Context, 1),
			updates:  updates,
		}
		done := make(chan tool.ExecResult, 1)
		go func() {
			done <- root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{
				ID: "watch", Name: "job_watch",
				Arguments: json.RawMessage(`{"operation":"create","hub":{"scope":"top_level"},"intent":"Watching the roster"}`),
			})
		}()
		// Parked on the binding, not already refused: the binding then lands.
		synctest.Wait()
		root.SetHubClient(client)
		synctest.Wait()
		if res := <-done; res.IsError {
			t.Fatalf("Manager watch create refused while the binding was still being installed: %+v", res)
		}
	})
}

// The ordinary runtime must reject a forged Manager extension at execution,
// even when a caller bypasses the advertised schema.
func TestManagerAdmissionOrdinaryForgedDiscovery(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter()
	adapter.script("root", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "forged-discovery", Name: "job_list", Arguments: json.RawMessage(`{"hub":{"mode":"discovery"}}`), Type: "function"})
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	root := newMessagingRoot(t, adapter, nil)
	ctx := tripwireCtx(t)
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatal(err)
	}
	requests := adapter.waitForRequests(t, "root", 2)
	for _, def := range requests[0].Tools {
		if def.Name == "job_list" {
			if _, present := def.Parameters["properties"].(map[string]any)["hub"]; present {
				t.Fatal("ordinary request exposes Manager arguments")
			}
		}
	}
	result, err := jobListTool(root, map[string]any{"hub": map[string]any{"mode": "discovery"}}, jobToolResultDefaultMaxChar)
	if err == nil {
		t.Fatalf("forged Manager discovery executed as ordinary job_list: %+v", result)
	}
	ordinary := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{ID: "ordinary", Name: "job_list", Arguments: json.RawMessage(`{}`)})
	if ordinary.IsError {
		t.Fatalf("ordinary job_list failed: %+v", ordinary)
	}
}

type managerStateForUnit struct {
	enabled    atomic.Bool
	stateCalls atomic.Int32
	err        error
}

type managerInputForUnit struct {
	managerStateForUnit
	requests []appwire.SessionOperationRequest
}

func (c *managerInputForUnit) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	c.requests = append(c.requests, request)
	if request.Start != nil {
		return appwire.SessionOperationResponse{Start: &appwire.TurnStartResponse{Receipt: appwire.MutationReceipt{ClientMutationID: request.Start.ClientMutationID}}}, nil
	}
	return appwire.SessionOperationResponse{Control: &appwire.SessionControlResponse{Actor: appwire.SessionActor{Kind: "manager", ManagerRef: "local:manager"}}}, nil
}

func TestManagerInputToolUsesBoundTypedOperations(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	client := &managerInputForUnit{}
	root.SetHubClient(client)
	ctx := t.Context()
	call := func(name, args string) {
		t.Helper()
		result := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{ID: name, Name: name, Arguments: json.RawMessage(args)})
		if result.IsError {
			t.Fatalf("%s refused implemented Manager action: %+v", name, result)
		}
	}
	call("delegate_send", `{"to":"local:worker","input_mode":"start","content":"reply","client_mutation_id":"reply-1","expected_instance_id":"instance-1","intent":"Answering the worker question"}`)
	if len(client.requests) != 1 || client.requests[0].Start == nil || client.requests[0].Start.ClientMutationID != "reply-1" || client.requests[0].Start.ManagerProof != nil || len(client.requests[0].Start.Input) != 1 || client.requests[0].Start.Input[0].Text != "reply" {
		t.Fatalf("input tool did not forward typed request: %+v", client.requests)
	}
	call("session_control", `{"action":"approval","arguments":{"ref":"local:worker","escalationId":"esc-1","approve":false},"intent":"Denying the pending sandbox request"}`)
	if len(client.requests) != 2 || client.requests[1].Control == nil || client.requests[1].Control.Approval == nil || client.requests[1].Control.Approval.EscalationID != "esc-1" || client.requests[1].Control.Approval.Approve {
		t.Fatalf("approval tool did not forward typed decision: %+v", client.requests)
	}
	for _, forged := range []struct{ name, args string }{
		{"session_control", `{"action":"approval","arguments":{"ref":"local:worker","escalationId":"esc-1","approve":true},"actor":{"kind":"human"}}`},
		{"delegate_send", `{"to":"local:worker","input_mode":"start","content":1,"client_mutation_id":"reply-2","expected_instance_id":"instance-1"}`},
	} {
		result := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{ID: "forged", Name: forged.name, Arguments: json.RawMessage(forged.args)})
		if !result.IsError || len(client.requests) != 2 {
			t.Fatalf("forged Manager argument reached hub: %+v, requests=%+v", result, client.requests)
		}
	}
}

// A hub refusal on a Manager tool must surface as a tool error carrying the
// hub's message.
func TestManagerHubErrorReachesToolResult(t *testing.T) {
	for _, tc := range []struct {
		name string
		tool string
		args string
		err  string
	}{
		{"input", "delegate_send", `{"to":"local:worker","input_mode":"start","content":"reply","client_mutation_id":"reply-1","expected_instance_id":"instance-1","intent":"Answering the worker question"}`, "hub refused start: session crashed"},
		{"stop", "job_stop", `{"hub":{"mode":"job","arguments":{"ref":"local:worker","jobId":"job_1"}},"intent":"Stopping the worker job"}`, "hub refused stop: job already closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
			root.SetHubClient(&managerStateForUnit{err: errors.New(tc.err)})
			result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{
				ID:        "hub-refused-" + tc.name,
				Name:      tc.tool,
				Arguments: json.RawMessage(tc.args),
			})
			if !result.IsError {
				t.Fatalf("hub error was not reported as a tool error: %+v", result)
			}
			if !strings.Contains(result.Output, tc.err) {
				t.Fatalf("tool output omitted the hub error: %q", result.Output)
			}
		})
	}
}

// A session started without Manager never exposes Manager tools, even when a
// hub client is bound.
func TestOrdinarySessionNeverGainsManagerTools(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	client := &managerInputForUnit{}
	root.SetHubClient(client)
	if root.reg.Get("session_control") != nil {
		t.Fatal("ordinary session registered Manager tools")
	}
	if result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "ordinary", Name: "delegate_send", Arguments: json.RawMessage(`{"to":"local:worker","content":"reply","intent":"Answering a worker question"}`)}); !result.IsError {
		t.Fatal("ordinary session forwarded hub input")
	}
}

func TestManagerModeKeepsRunningAndIdleOwnedDelegateSend(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "disabled"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			fixture.meta.Config.Manager = enabled
			entered, release := make(chan struct{}), make(chan struct{})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			fixture.adapter.setSteps([]func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					close(entered)
					<-release
					return agenttest.FinalResponse("first result")
				},
				func(llm.Request) llm.Response { return agenttest.FinalResponse("steering consumed") },
				func(llm.Request) llm.Response { return agenttest.FinalResponse("idle follow-up consumed") },
			})
			root := restoreSupervisionRoot(t, fixture, nil)
			state := &managerStateForUnit{}
			root.SetHubClient(state)
			start := (delegateRuntime{owner: root}).send(t.Context(), fixture.delegateID, "initial", 0)
			if start.result.Err != nil || start.result.Action != "started" {
				t.Fatalf("start owned delegate: %+v", start.result)
			}
			testwait.Receive(t, "the owned delegate to reach running state", entered)
			send := func(message string) {
				t.Helper()
				args, err := json.Marshal(map[string]any{"to": fixture.delegateID, "content": message})
				if err != nil {
					t.Fatal(err)
				}
				result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: message, Name: "delegate_send", Arguments: args})
				if result.IsError {
					t.Fatalf("owned delegate_send %q with Manager=%v: %+v", message, enabled, result)
				}
			}
			send("while running")
			close(release)
			waitForStableSupervisionRun(t, root, fixture.childID)
			before := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID).Generation
			send("while idle")
			if after := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID).Generation; after != before+1 {
				t.Fatalf("idle delegate_send generation = %d, want %d", after, before+1)
			}
			waitForStableSupervisionRun(t, root, fixture.childID)
			if !requestsContain(fixture.adapter.Requests(), "while running") || !requestsContain(fixture.adapter.Requests(), "while idle") {
				t.Fatal("owned running or idle delegate did not consume ordinary message")
			}
		})
	}
}

func (c *managerStateForUnit) State(context.Context) (appwire.ManagerView, error) {
	c.stateCalls.Add(1)
	if c.err != nil {
		return appwire.ManagerView{}, c.err
	}
	return appwire.ManagerView{Manager: c.enabled.Load()}, nil
}
func (c *managerStateForUnit) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if c.err != nil {
		return appwire.SessionOperationResponse{}, c.err
	}
	return appwire.SessionOperationResponse{}, errors.New("unit fixture does not implement hub operations")
}
func (*managerStateForUnit) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, errors.New("unit fixture does not implement observations")
}

// TestManagerToolsComeFromSessionConfigNotHubState pins that Manager tool
// exposure comes from SessionConfig.Manager without reading hub state.
func TestManagerToolsComeFromSessionConfigNotHubState(t *testing.T) {
	for _, tc := range []struct{ manager, wantTool bool }{{true, true}, {false, false}} {
		root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = tc.manager })
		client := &managerStateForUnit{err: errors.New("no state read may gate Manager tools")}
		root.SetHubClient(client)
		for _, name := range []string{"session_control", "schedule"} {
			if got := root.reg.Get(name); (got != nil) != tc.wantTool {
				t.Fatalf("Manager=%v: %s registered = %v, want %v", tc.manager, name, got != nil, tc.wantTool)
			}
		}
		if client.stateCalls.Load() != 0 {
			t.Fatal("Manager tool availability read hub state")
		}
	}
}

func TestManagerRequestActualPolicyMatrix(t *testing.T) {
	for _, name := range []string{"job_list", "job_status"} {
		for _, mode := range []string{"present", "absent", "denied", "allowlist", "zero-allowance"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				build := func(manager bool) (*Session, *messagingAdapter) {
					adapter := newMessagingAdapter()
					adapter.script("root", func(llm.Request) llm.Response { return agenttest.FinalResponse("capture") })
					root := newManagerPromptRoot(t, adapter, func(cfg *SessionConfig) { cfg.Manager = manager })
					root.mu.Lock()
					switch mode {
					case "absent":
						// Drop the snapshot so Compose re-snapshots without this tool.
						root.hub.SetEnabled(false)
						root.composeHubToolsLocked()
						root.reg.Remove(name)
						root.hub.SetEnabled(manager)
					case "denied":
						root.cfg.spawn.deniedToolNames = []string{name}
						root.reg.Remove(name)
					case "allowlist":
						root.cfg.spawn.allowedToolNames = []string{"communicate"}
						root.reg.Remove(name)
					case "zero-allowance":
						root.delegationAllowance = 0
						root.reg.Remove("delegate")
					}
					root.rebuildToolDefsCache()
					root.mu.Unlock()
					root.SetHubClient(&managerStateForUnit{})
					return root, adapter
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				for _, manager := range []bool{false, true} {
					root, adapter := build(manager)
					if _, err := root.ProcessInput(ctx, "capture request", nil); err != nil {
						t.Fatal(err)
					}
					if manager && (mode == "denied" || mode == "allowlist" || mode == "absent") {
						args := json.RawMessage(`{}`)
						if mode != "absent" {
							if name == "job_list" {
								args = json.RawMessage(`{"hub":{"mode":"discovery"}}`)
							} else {
								args = json.RawMessage(`{"hub":{"ref":"local:a"}}`)
							}
						}
						if result := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{ID: "policy-execution", Name: name, Arguments: args}); !result.IsError {
							t.Fatalf("unavailable branch executed: %+v", result)
						}
					}
					req := adapter.waitForRequests(t, "root", 1)[0]
					var control *llm.ToolDefinition
					for _, definition := range req.Tools {
						if definition.Name == "session_control" {
							controlDefinition := definition
							control = &controlDefinition
						}
					}
					if (control != nil) != (manager && mode != "allowlist") {
						t.Fatalf("manager=%v: session_control exposure = %v", manager, control != nil)
					}
					if control != nil {
						props := control.Parameters["properties"].(map[string]any)
						actions := props["action"].(map[string]any)["enum"]
						encoded, _ := json.Marshal(actions)
						if string(encoded) != `["approval","resume","fork","clear","model","vision_model","reasoning_effort","compact","drain_queue","promote_queued","cancel_queued","rename","goal","human_notes","remove_url","archive","delete","pin","unpin","seen"]` {
							t.Fatalf("session_control actions differ from the twenty implemented owners: %s", encoded)
						}
					}
					var found *llm.ToolDefinition
					for _, def := range req.Tools {
						if def.Name == name {
							foundDefinition := def
							found = &foundDefinition
						}
					}
					denied := mode == "denied" || mode == "allowlist"
					expected := !denied && (mode != "absent" || manager)
					if (found != nil) != expected {
						t.Fatalf("manager=%v, exposed=%v want %v", manager, found != nil, expected)
					}
					if found != nil {
						_, hub := found.Parameters["properties"].(map[string]any)["hub"]
						if hub != manager {
							t.Fatalf("manager=%v hub=%v", manager, hub)
						}
					}
					if mode == "zero-allowance" && manager {
						for _, def := range req.Tools {
							if def.Name == "delegate" {
								t.Fatal("Manager granted ordinary delegation")
							}
						}
					}
					// Execution still rejects a forged Manager branch: an ordinary
					// session never executes hub arguments, and a Manager session
					// never executes the ordinary branch of a denied tool.
					call := llm.ToolCallData{ID: "forged-branch", Name: name, Arguments: json.RawMessage(`{"hub":{"mode":"discovery","ref":"local:a"}}`)}
					if manager {
						result := root.reg.ExecuteCall(ctx, root.currentEnv(), call)
						if !result.IsError && denied {
							t.Fatal("denied Manager branch executed")
						}
					} else if result := root.reg.ExecuteCall(ctx, root.currentEnv(), call); !result.IsError {
						t.Fatal("stale Manager call executed on an ordinary session")
					}
				}
			})
		}
	}
}

// These are composition/execution unit tests. The hub package separately
// proves actual provider requests and tool reads over real authenticated sockets.
func TestManagerRequestCompositionMatrix(t *testing.T) {
	for _, name := range []string{"job_list", "job_status"} {
		for _, mode := range []string{"present", "absent", "denied", "allowlist", "ceiling", "profile-omitted", "zero-allowance"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				root := newSession(t, withConfig(SessionConfig{Manager: true}))
				baseline := newSession(t).reg.Get(name)
				root.mu.Lock()
				switch mode {
				case "absent":
					// Drop the snapshot so Compose re-snapshots without this tool.
					root.hub.SetEnabled(false)
					root.composeHubToolsLocked()
					root.reg.Remove(name)
					root.hub.SetEnabled(true)
				case "denied":
					root.cfg.spawn.deniedToolNames = []string{name}
					root.reg.Remove(name)
				case "allowlist":
					root.cfg.spawn.allowedToolNames = []string{"communicate"}
					root.reg.Remove(name)
				case "ceiling":
					root.cfg.spawn.toolNameCeiling = []string{"communicate"}
					root.reg.Remove(name)
				case "profile-omitted":
					root.profile = &provider.Profile{}
				case "zero-allowance":
					root.delegationAllowance = 0
					root.reg.Remove("delegate")
				}
				root.rebuildToolDefsCache()
				root.mu.Unlock()
				registered := root.reg.Get(name)
				denied := mode == "denied" || mode == "allowlist" || mode == "ceiling"
				if denied {
					if registered != nil {
						t.Fatal("explicitly denied tool was restored")
					}
					if _, err := root.hub.InvokeRead(t.Context(), sessionHubHost{s: root}, name, map[string]any{"hub": map[string]any{"mode": "discovery", "ref": "local:a"}}); err == nil {
						t.Fatal("denied execution accepted")
					}
					for _, def := range root.ToolDefinitions() {
						if def.Name == name {
							t.Fatal("denied tool exposed")
						}
					}
				} else {
					if registered == nil {
						t.Fatal("Manager tool missing")
					}
					hub := map[string]any{"mode": "discovery"}
					ordinary := map[string]any{}
					mixed := map[string]any{"hub": hub, "limit": 1}
					if name == "job_status" {
						hub = map[string]any{"ref": "local:a"}
						ordinary["job_id"] = "job_test"
						mixed = map[string]any{"hub": hub, "job_id": "job_test"}
					}
					if err := registered.Schema.Validate(map[string]any{"hub": hub}); err != nil {
						t.Fatalf("Manager schema: %v", err)
					}
					if err := registered.Schema.Validate(mixed); err == nil {
						t.Fatal("schema accepts mixed arguments")
					}
					onlyManager := mode == "absent" || mode == "profile-omitted"
					if err := registered.Schema.Validate(ordinary); (err != nil) != onlyManager {
						t.Fatalf("ordinary schema, mode %s: %v", mode, err)
					}
					if onlyManager {
						if _, err := registered.Exec(t.Context(), root.currentEnv(), ordinary); err == nil {
							t.Fatal("synthetic registration grants ordinary execution")
						}
					}
					if mode == "zero-allowance" && root.reg.Get("delegate") != nil {
						t.Fatal("Manager granted ordinary delegation")
					}
				}
				// The ordinary twin carries the mode's policy consequences without
				// the start flag: no synthetic registration for Manager-only tools,
				// and the shared tools keep their ordinary schema and limit.
				ordinaryRoot := newSession(t)
				ordinaryRoot.mu.Lock()
				switch mode {
				case "denied":
					ordinaryRoot.cfg.spawn.deniedToolNames = []string{name}
					ordinaryRoot.reg.Remove(name)
				case "allowlist":
					ordinaryRoot.cfg.spawn.allowedToolNames = []string{"communicate"}
					ordinaryRoot.reg.Remove(name)
				case "ceiling":
					ordinaryRoot.cfg.spawn.toolNameCeiling = []string{"communicate"}
					ordinaryRoot.reg.Remove(name)
				}
				ordinaryRoot.rebuildToolDefsCache()
				ordinaryRoot.mu.Unlock()
				after := ordinaryRoot.reg.Get(name)
				if denied {
					if after != nil {
						t.Fatal("policy-removed tool survived on an ordinary session")
					}
				} else {
					// Absent mode removed the tool only from the Manager root; an
					// ordinary session keeps the ordinary registration.
					if after == nil {
						t.Fatal("ordinary registration removed")
					}
					if _, ok := after.Definition.Parameters["properties"].(map[string]any)["hub"]; ok {
						t.Fatal("Manager schema on an ordinary session")
					}
					if after.Limit != baseline.Limit {
						t.Fatal("ordinary output limit changed")
					}
				}
			})
		}
	}
}

type peersHubClient struct {
	messages []appwire.SessionMessageRequest
	inputs   []appwire.SessionOperationRequest
}

func (*peersHubClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, nil
}
func (*peersHubClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.InvalidRequest("unexpected watch")
}

func (c *peersHubClient) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if m := request.Message; m != nil {
		c.messages = append(c.messages, *m)
		return appwire.SessionOperationResponse{Message: &appwire.SessionMessageResponse{Delivery: appwire.SessionMessageWoken, MessageID: m.ClientMutationID}}, nil
	}
	if request.Start != nil || request.Queue != nil || request.Steer != nil {
		c.inputs = append(c.inputs, request)
		return appwire.SessionOperationResponse{}, nil
	}
	return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unexpected operation")
}

func peerMessagingSession(t *testing.T, change func(*SessionConfig)) *Session {
	t.Helper()
	cfg := minimalTestSessionConfig(t)
	cfg.PeerMessaging = true
	if change != nil {
		change(&cfg)
	}
	return newSession(t, withConfig(cfg))
}

func peerMessagingHub(t *testing.T, change func(*SessionConfig)) (*Session, *peersHubClient) {
	t.Helper()
	s := peerMessagingSession(t, change)
	hub := &peersHubClient{}
	s.SetHubClient(hub)
	return s, hub
}

func callDelegateSend(s *Session, args string) tool.ExecResult {
	return s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "send", Name: "delegate_send", Arguments: json.RawMessage(args)})
}

// The model learns the argument from the full definition tool_search returns,
// so that definition decides whether the feature exists for a session.
func TestJobListOffersPeersOnlyToEligibleSessions(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*SessionConfig)
		want   bool
	}{
		"switch on":  {nil, true},
		"switch off": {func(c *SessionConfig) { c.PeerMessaging = false }, false},
		"manager":    {func(c *SessionConfig) { c.Manager = true }, true},
		"delegate":   {func(c *SessionConfig) { c.spawn.parentSessionID = "parent" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := peerMessagingSession(t, tc.change)
			s.mu.Lock()
			def, deferred := s.deferredToolDefinitionLocked("job_list")
			s.mu.Unlock()
			if !deferred {
				def = s.reg.Get("job_list").Definition
			}
			properties, _ := def.Parameters["properties"].(map[string]any)
			if _, got := properties["peers"]; got != tc.want {
				t.Fatalf("job_list offers peers = %v, want %v", got, tc.want)
			}
		})
	}
}

// Argument repair drops properties a schema lacks, which would answer a peers
// call with the caller's own jobs.
func TestJobListRefusesPeersWhenUnavailable(t *testing.T) {
	t.Parallel()
	s := peerMessagingSession(t, func(cfg *SessionConfig) { cfg.PeerMessaging = false })
	call := llm.ToolCallData{ID: "list", Name: "job_list", Arguments: json.RawMessage(`{"peers":{},"intent":"Looking around"}`)}
	if got := toolexec.PrepareToolCall(call, s.reg.Get("job_list"), []string{"job_list"}, "job_list", "communicate", ""); got.Err == nil && got.PrevalErr == "" {
		t.Fatalf("the call was repaired to %s", got.Call.Arguments)
	}
}

// A session that may create no delegates, and one driven by an external
// harness, still have peers to message.
func TestDelegateSendReachesPeerFromEveryTopLevelSession(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*SessionConfig){
		"ordinary":        nil,
		"project manager": func(c *SessionConfig) { c.Manager, c.ProjectManager = true, true },
		"delegation off":  func(c *SessionConfig) { c.DisableSubagents = true },
		"harness":         func(c *SessionConfig) { c.ToolsOnly = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, hub := peerMessagingHub(t, change)
			s.replaceActiveProvenance(provenance.WithSessionMessage(nil, "local:asker", "m1"))

			call := callDelegateSend(s, `{"to":"local:other","content":"hello"}`)
			if call.IsError {
				t.Fatalf("delegate_send to a peer: %s", call.Output)
			}
			if len(hub.messages) != 1 {
				t.Fatalf("messages = %+v", hub.messages)
			}
			got := hub.messages[0]
			if got.Ref != "local:other" || got.Text != "hello" || got.ClientMutationID == "" || provenance.SessionMessages(got.Provenance) != 1 {
				t.Fatalf("message = %+v", got)
			}
			var receipt appwire.SessionMessageResponse
			if err := json.Unmarshal([]byte(call.Output), &receipt); err != nil || receipt.Delivery != appwire.SessionMessageWoken {
				t.Fatalf("receipt = %+v, %v", receipt, err)
			}
		})
	}
}

// A top-level Manager session with peer messaging on, after its Manager hub binding composes the tool, can reply
// to a peer ref through the registered delegate_send without an input_mode, can still message its own child, and
// an explicit Manager input keeps its route; a subagent has none of these.
func TestTopLevelManagerHasPeerSendWhenPeerMessagingOn(t *testing.T) {
	t.Parallel()
	s, hub := peerMessagingHub(t, func(c *SessionConfig) { c.Manager = true })

	first := callDelegateSend(s, `{"to":"local:other","content":"hello"}`)
	if first.IsError {
		t.Fatalf("delegate_send to a peer: %s", first.Output)
	}
	var receipt appwire.SessionMessageResponse
	if err := json.Unmarshal([]byte(first.Output), &receipt); err != nil || receipt.MessageID == "" {
		t.Fatalf("receipt = %q, %v, want the message's ID", first.Output, err)
	}
	retry := callDelegateSend(s, fmt.Sprintf(`{"to":"local:other","retryMessageId":%q}`, receipt.MessageID))
	if retry.IsError {
		t.Fatalf("delegate_send retry to a peer: %s", retry.Output)
	}
	if len(hub.messages) != 2 || hub.messages[0].Ref != "local:other" || hub.messages[0].Text != "hello" || hub.messages[1].ClientMutationID != receipt.MessageID || hub.messages[1].Text != "" {
		t.Fatalf("messages = %+v, want the reply to the peer and its retry under ID %q", hub.messages, receipt.MessageID)
	}
	if len(hub.inputs) != 0 {
		t.Fatalf("a plain reply reached the Manager input route: %+v", hub.inputs)
	}

	if call := callDelegateSend(s, `{"to":"local:other","input_mode":"steer","content":"reply","client_mutation_id":"input-1","expected_instance_id":"instance-1"}`); call.IsError {
		t.Fatalf("delegate_send Manager input: %s", call.Output)
	}
	if len(hub.inputs) != 1 || hub.inputs[0].Steer == nil || hub.inputs[0].Steer.Ref != "local:other" || hub.inputs[0].Steer.ClientMutationID != "input-1" || len(hub.messages) != 2 {
		t.Fatalf("inputs = %+v, messages = %+v, want one steer to the peer and no further message", hub.inputs, hub.messages)
	}

	// With peer messaging off a peer ref stays Manager input, which the hub
	// refuses without its input fields, and a subagent cannot message a peer.
	off := peerMessagingSession(t, func(c *SessionConfig) { c.Manager, c.PeerMessaging = true, false })
	off.SetHubClient(hub)
	if call := callDelegateSend(off, `{"to":"local:other","content":"hello"}`); !call.IsError || len(hub.messages) != 2 {
		t.Fatalf("a Manager with peer messaging off sent a peer message: error %v, messages %+v", call.IsError, hub.messages)
	}
	subagent := peerMessagingSession(t, func(c *SessionConfig) { c.spawn.parentSessionID = "parent" })
	subagent.SetHubClient(hub)
	if call := callDelegateSend(subagent, `{"to":"local:other","content":"hello"}`); !call.IsError || len(hub.messages) != 2 || len(hub.inputs) != 1 {
		t.Fatalf("a subagent reached the hub: error %v, messages %+v, inputs %+v", call.IsError, hub.messages, hub.inputs)
	}

	// A child of the same Manager session still receives its send through the
	// delegate runtime.
	fixture := newColdDelegateFixture(t, "")
	fixture.meta.Config.Manager = true
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(entered)
			<-release
			return agenttest.FinalResponse("first result")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("steering consumed") },
	})
	root := restoreSupervisionRoot(t, fixture, nil, func(restore *RestoreSessionConfig) { restore.PeerMessaging = true })
	childHub := &peersHubClient{}
	root.SetHubClient(childHub)
	start := (delegateRuntime{owner: root}).send(t.Context(), fixture.delegateID, "initial", 0)
	if start.result.Err != nil || start.result.Action != "started" {
		t.Fatalf("start owned delegate: %+v", start.result)
	}
	testwait.Receive(t, "the owned delegate to reach running state", entered)
	args, err := json.Marshal(map[string]any{"to": fixture.delegateID, "content": "from the Manager"})
	if err != nil {
		t.Fatal(err)
	}
	if result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "child", Name: "delegate_send", Arguments: args}); result.IsError {
		t.Fatalf("owned delegate_send: %+v", result)
	}
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !requestsContain(fixture.adapter.Requests(), "from the Manager") {
		t.Fatal("the owned delegate did not consume the Manager's message")
	}
	if len(childHub.messages) != 0 || len(childHub.inputs) != 0 {
		t.Fatalf("a child send reached the hub: messages %+v, inputs %+v", childHub.messages, childHub.inputs)
	}
}

func TestHarnessSessionOffersDelegateSendOnlyForPeers(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		s := peerMessagingSession(t, func(c *SessionConfig) { c.ToolsOnly, c.PeerMessaging = true, on })
		got := slices.ContainsFunc(s.ExternalToolDefinitions(), func(d llm.ToolDefinition) bool { return d.Name == "delegate_send" })
		if got != on {
			t.Errorf("peer messaging %v: delegate_send offered = %v", on, got)
		}
	}
}

// A delegate ID stays with the delegate runtime, and a peer's answer arrives
// as its own message, so waiting for one is refused.
func TestDelegateSendKeepsDelegateAndPeerFormsApart(t *testing.T) {
	t.Parallel()
	s, hub := peerMessagingHub(t, nil)
	for _, args := range []string{
		`{"to":"dlg_missing","content":"hello"}`,
		`{"to":"local:other","content":"hello","max_wait_ms":1000}`,
	} {
		if call := callDelegateSend(s, args); !call.IsError {
			t.Errorf("%s succeeded: %s", args, call.Output)
		}
	}
	if len(hub.messages) != 0 {
		t.Fatalf("messages = %+v", hub.messages)
	}

	off := peerMessagingSession(t, func(c *SessionConfig) { c.PeerMessaging = false })
	off.SetHubClient(hub)
	if call := callDelegateSend(off, `{"to":"local:other","content":"hello"}`); !call.IsError || len(hub.messages) != 0 {
		t.Fatalf("a session with peer messaging off sent %+v", hub.messages)
	}
}

// In a session with native delegates, `project` is a peer target: the send
// reaches the hub, not the delegate lookup. With peer messaging off it stays
// with the lookup, like a delegate ID.
func TestDelegateSendRoutesProjectToPeerPath(t *testing.T) {
	t.Parallel()
	s, hub := peerMessagingHub(t, nil)
	if call := callDelegateSend(s, `{"to":"project","content":"hello"}`); call.IsError {
		t.Fatalf("delegate_send to the project: %s", call.Output)
	}
	if len(hub.messages) != 1 || !hub.messages[0].ToProject {
		t.Fatalf("messages = %+v, want one project send", hub.messages)
	}

	off := peerMessagingSession(t, func(c *SessionConfig) { c.PeerMessaging = false })
	off.SetHubClient(hub)
	if call := callDelegateSend(off, `{"to":"project","content":"hello"}`); !call.IsError || len(hub.messages) != 1 {
		t.Fatalf("a session with peer messaging off sent %+v", hub.messages)
	}
}

// startSessionHubClient scripts only the hub boundary; everything below it is
// the real session, tool registry, and execution code.
type startSessionHubClient struct {
	spawns []appwire.SessionSpawnRequest
	create *appwire.ThreadStartResponse
}

func (*startSessionHubClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, nil
}
func (*startSessionHubClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.InvalidParams("unexpected watch")
}

func (c *startSessionHubClient) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if request.Spawn == nil {
		return appwire.SessionOperationResponse{}, appwire.InvalidParams("unexpected operation")
	}
	c.spawns = append(c.spawns, *request.Spawn)
	create := c.create
	if create == nil {
		create = &appwire.ThreadStartResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{
			Ref: "local:new-session", InstanceID: "new-instance",
		}}}
	}
	return appwire.SessionOperationResponse{Create: create}, nil
}

func newStartSessionTestSession(t *testing.T, change func(*SessionConfig)) *Session {
	t.Helper()
	cfg := minimalTestSessionConfig(t)
	cfg.SessionSpawning = true
	if change != nil {
		change(&cfg)
	}
	return newSession(t, withConfig(cfg))
}

func TestStartSessionOffersTaskOnlyAndReturnsCanonicalLink(t *testing.T) {
	t.Parallel()
	hub := &startSessionHubClient{create: &appwire.ThreadStartResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{
		Ref: "local:child-session", InstanceID: "child-instance",
	}}}}
	root := newStartSessionTestSession(t, nil)
	root.SetHubClient(hub)
	if root.cfg.Manager || root.peerMessagingEnabled() {
		t.Fatal("fixture must be a spawning-only root")
	}

	def, ok := findToolDef(root.ToolDefinitions(), startSessionToolName)
	if !ok {
		t.Fatal("start_session unavailable")
	}
	props, _ := def.Parameters["properties"].(map[string]any)
	if _, ok := props["task"]; !ok || len(props) != 1 {
		t.Fatalf("start_session properties = %v", props)
	}

	call := func(id, args string) tool.ExecResult {
		t.Helper()
		return root.reg.ExecuteCall(t.Context(), root.env, llm.ToolCallData{ID: id, Name: startSessionToolName, Arguments: json.RawMessage(args)})
	}
	first := call("start-1", `{"task":"build the thing"}`)
	if first.IsError {
		t.Fatalf("start_session failed: %s", first.Output)
	}
	if !strings.Contains(first.Output, "(session:local:child-session)") {
		t.Fatalf("start_session result = %q, want canonical session link", first.Output)
	}
	second := call("start-2", `{"task":"build another thing"}`)
	if second.IsError {
		t.Fatalf("second start_session failed: %s", second.Output)
	}
	if len(hub.spawns) != 2 {
		t.Fatalf("spawn calls = %d, want 2", len(hub.spawns))
	}
	if hub.spawns[0].Task != "build the thing" || hub.spawns[1].Task != "build another thing" {
		t.Fatalf("spawn tasks = %+v", hub.spawns)
	}
	if hub.spawns[0].ClientMutationID == "" || hub.spawns[1].ClientMutationID == "" {
		t.Fatalf("missing generated mutation ids: %+v", hub.spawns)
	}
	if hub.spawns[0].ClientMutationID == hub.spawns[1].ClientMutationID {
		t.Fatalf("separate calls reused mutation id %q", hub.spawns[0].ClientMutationID)
	}

	before := len(hub.spawns)
	for _, args := range []string{
		`{"task":"forged","client_mutation_id":"forged-id"}`,
		`{"task":"   "}`,
	} {
		if got := call("invalid-"+args, args); !got.IsError {
			t.Fatalf("invalid start_session args accepted: %s", args)
		}
	}
	if len(hub.spawns) != before {
		t.Fatalf("invalid calls reached hub: spawns = %+v", hub.spawns[before:])
	}
}

func requireStartSessionAccess(t *testing.T, root *Session, task string, want bool) {
	t.Helper()
	hub := &startSessionHubClient{}
	root.SetHubClient(hub)
	if _, got := findToolDef(root.ToolDefinitions(), startSessionToolName); got != want {
		t.Fatalf("advertised start_session = %v, want %v", got, want)
	}
	_, err := root.hub.StartSession(t.Context(), sessionHubHost{s: root}, startSessionToolName, map[string]any{"task": task})
	if (err == nil) != want {
		t.Fatalf("execution error = %v, want success %v", err, want)
	}
	if want && len(hub.spawns) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(hub.spawns))
	}
	if !want && len(hub.spawns) != 0 {
		t.Fatalf("unauthorized session reached hub: %+v", hub.spawns)
	}
}

func TestStartSessionToolRequiresSpawningGrantAndRoot(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*SessionConfig)
		want   bool
	}{
		"root spawning":  {nil, true},
		"root off":       {func(c *SessionConfig) { c.SessionSpawning = false }, false},
		"manager only":   {func(c *SessionConfig) { c.SessionSpawning = false; c.Manager = true }, false},
		"subagent":       {func(c *SessionConfig) { c.spawn.parentSessionID = "parent" }, false},
		"denied":         {func(c *SessionConfig) { c.spawn.deniedToolNames = []string{startSessionToolName} }, false},
		"allowlist miss": {func(c *SessionConfig) { c.spawn.allowedToolNames = []string{"communicate"} }, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := newStartSessionTestSession(t, tc.change)
			if got := root.reg.Get(startSessionToolName) != nil; got != tc.want {
				t.Fatalf("registry start_session = %v, want %v", got, tc.want)
			}
			requireStartSessionAccess(t, root, "work", tc.want)
		})
	}
}

func TestStartSessionDoesNotDependOnDelegationManagerOrPeers(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*SessionConfig){
		"spawning only":       nil,
		"manager also":        func(c *SessionConfig) { c.Manager = true },
		"project manager":     func(c *SessionConfig) { c.Manager, c.ProjectManager = true, true },
		"peer messaging also": func(c *SessionConfig) { c.PeerMessaging = true },
		"delegation disabled": func(c *SessionConfig) { c.DisableSubagents = true },
	} {
		t.Run(name, func(t *testing.T) {
			root := newStartSessionTestSession(t, change)
			requireStartSessionAccess(t, root, "independent", true)
		})
	}
}

func TestStartSessionPromptSectionGatedByRootGrant(t *testing.T) {
	t.Parallel()
	root := newManagerPromptRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.SessionSpawning = true
	})
	if !strings.Contains(root.SystemPrompt(), startSessionToolName) {
		t.Fatal("spawning root prompt does not mention start_session")
	}
	withoutGrant := newManagerPromptRoot(t, newMessagingAdapter(), nil)
	if strings.Contains(withoutGrant.SystemPrompt(), startSessionToolName) {
		t.Fatal("non-spawning root prompt mentions start_session")
	}

	prepared, err := prepareSubagentRunForTest(root, "default", root.currentEnv().WorkingDirectory())
	if err != nil {
		t.Fatalf("prepare subagent: %v", err)
	}
	defer prepared.disposeUnadopted()
	if strings.Contains(prepared.sub.sess.SystemPrompt(), startSessionToolName) {
		t.Fatal("subagent prompt mentions start_session")
	}
}

func TestSpawningGrantClearedForForkAsideAndPromptInheritance(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	parent := newStartSessionTestSession(t, func(cfg *SessionConfig) {
		cfg.StateDir = stateDir
		cfg.ForceRealIO = true
		cfg.testOnly.minimalSystemPrompt = false
	})
	parent.appendTurn(schema.TurnUserInput, llm.User("fork me"))
	parentID := parent.ID()
	parent.Close()
	parentMeta := mustSessionMetaForTest(t, stateDir, parentID)
	if !parentMeta.Config.SessionSpawning || sessionHeader(t, stateDir, parentID).SystemPrompt == "" {
		t.Fatal("expected a saved spawning parent with a launch prompt")
	}

	forkID, err := ForkSession(stateDir, parentID, 1, "edited", "")
	if err != nil {
		t.Fatal(err)
	}
	asideID, err := AsideSessionWithConfig(stateDir, parentID, parentMeta.Config.Clone())
	if err != nil {
		t.Fatal(err)
	}
	for kind, id := range map[string]string{"fork": forkID, "aside": asideID} {
		if mustSessionMetaForTest(t, stateDir, id).Config.SessionSpawning {
			t.Errorf("%s inherited the spawning grant", kind)
		}
		if sessionHeader(t, stateDir, id).SystemPrompt != "" {
			t.Errorf("%s inherited the spawning parent's prompt", kind)
		}
	}
}

func TestSpawningGrantClearedForSubagentsAndDelegates(t *testing.T) {
	t.Parallel()
	root := newStartSessionTestSession(t, func(cfg *SessionConfig) {
		cfg.StateDir = t.TempDir()
		cfg.MaxSubagentDepth = 3
	})

	prepared, err := prepareSubagentRunForTest(root, "default", root.currentEnv().WorkingDirectory())
	if err != nil {
		t.Fatalf("prepare subagent: %v", err)
	}
	child := prepared.sub.sess
	if child.cfg.SessionSpawning {
		t.Fatal("subagent inherited the spawning grant")
	}
	if child.reg.Get(startSessionToolName) != nil {
		t.Fatal("subagent registered start_session")
	}
	prepared.disposeUnadopted()

	args := delegateArgs{Task: "delegate work", DelegationAllowance: new(0)}
	selection, err := root.selectSubagentModel(t.Context(), args.Model, args.AgentType)
	if err != nil {
		t.Fatal(err)
	}
	ceiling, _ := root.delegateEffectiveToolNameCeiling(t.Context(), selection, args, "")
	descriptor, _, err := (delegateRuntime{owner: root}).describe(t.Context(), args, args.Task, "", nil, selection, ceiling)
	if err != nil {
		t.Fatalf("describe delegate: %v", err)
	}
	if descriptor.Config.SessionSpawning {
		t.Fatal("delegate descriptor inherited the spawning grant")
	}
	if descriptor.Config.Manager {
		t.Fatal("delegate descriptor inherited the Manager role")
	}
}
