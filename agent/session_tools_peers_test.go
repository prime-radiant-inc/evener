package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

type peersHubClient struct {
	requests []appwire.SessionPeersRequest
	peers    []appwire.SessionPeer
	messages []appwire.SessionMessageRequest
	// inputs are the Manager inputs the session sent through the hub.
	inputs []appwire.SessionOperationRequest
	// sendErrs answers each message in turn; past its end, messages are accepted.
	sendErrs []error
}

func (c *peersHubClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, nil
}

func (c *peersHubClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.InvalidRequest("unexpected watch")
}

func (c *peersHubClient) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if m := request.Message; m != nil {
		c.messages = append(c.messages, *m)
		if n := len(c.messages); n <= len(c.sendErrs) {
			return appwire.SessionOperationResponse{}, c.sendErrs[n-1]
		}
		return appwire.SessionOperationResponse{Message: &appwire.SessionMessageResponse{Delivery: appwire.SessionMessageWoken, MessageID: m.ClientMutationID}}, nil
	}
	if request.Start != nil || request.Queue != nil || request.Steer != nil {
		c.inputs = append(c.inputs, request)
		return appwire.SessionOperationResponse{}, nil
	}
	if request.Peers == nil {
		return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unexpected operation")
	}
	c.requests = append(c.requests, *request.Peers)
	if c.peers != nil {
		return appwire.SessionOperationResponse{Peers: &appwire.SessionPeersResponse{Peers: c.peers}}, nil
	}
	return appwire.SessionOperationResponse{Peers: &appwire.SessionPeersResponse{
		Peers:      []appwire.SessionPeer{{Ref: "local:other", Name: "Other"}},
		NextCursor: "next",
	}}, nil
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

func callJobList(s *Session, args string) tool.ExecResult {
	return s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "list", Name: "job_list", Arguments: json.RawMessage(args)})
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

func TestJobListPeersReachesHub(t *testing.T) {
	t.Parallel()
	s, hub := peerMessagingHub(t, nil)

	call := callJobList(s, `{"peers":{"search":"scroll","cursor":"c1"}}`)
	if call.IsError {
		t.Fatalf("job_list peers: %s", call.Output)
	}
	if len(hub.requests) != 1 || hub.requests[0].Search != "scroll" || hub.requests[0].Cursor != "c1" {
		t.Fatalf("hub requests = %+v", hub.requests)
	}
	var got appwire.SessionPeersResponse
	if err := json.Unmarshal([]byte(call.Output), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Peers) != 1 || got.Peers[0].Ref != "local:other" || got.NextCursor != "next" {
		t.Fatalf("result = %+v", got)
	}

	if call := callJobList(s, `{"peers":{},"status":["running"]}`); !call.IsError {
		t.Fatalf("peers combined with an ordinary filter was accepted: %s", call.Output)
	}
	if call := callJobList(s, `{}`); call.IsError || len(hub.requests) != 1 {
		t.Fatalf("an ordinary listing changed: error %v, hub requests %d", call.IsError, len(hub.requests))
	}
}

// The hub installs its binding after the session starts, so a first-turn
// call can arrive before it.
func TestJobListPeersWaitsForHubBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := peerMessagingSession(t, nil)
		done := make(chan tool.ExecResult, 1)
		go func() { done <- callJobList(s, `{"peers":{}}`) }()
		// Parked on the binding, not already refused: the binding then lands.
		synctest.Wait()
		s.SetHubClient(&peersHubClient{})
		if call := <-done; call.IsError {
			t.Fatalf("job_list peers before the binding: %s", call.Output)
		}
	})
}

// The largest page the hub sends reaches the model whole.
func TestJobListPeersPageIsNotCut(t *testing.T) {
	t.Parallel()
	s, hub := peerMessagingHub(t, nil)
	for range 25 {
		hub.peers = append(hub.peers, appwire.SessionPeer{Ref: "local:other", Name: "Other", Status: "idle", Whiteboard: strings.Repeat("w", 570)})
	}
	call := callJobList(s, `{"peers":{}}`)
	if call.IsError {
		t.Fatalf("job_list peers: %s", call.Output)
	}
	var got appwire.SessionPeersResponse
	if err := json.Unmarshal([]byte(call.Output), &got); err != nil {
		t.Fatalf("a page within the limit was cut: %v", err)
	}
	if len(got.Peers) != len(hub.peers) {
		t.Fatalf("peers = %d, want %d", len(got.Peers), len(hub.peers))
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
		"ordinary":       nil,
		"delegation off": func(c *SessionConfig) { c.DisableSubagents = true },
		"harness":        func(c *SessionConfig) { c.ToolsOnly = true },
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

// `project` as `to` addresses the caller's project in place of one receiver.
// A retry carries the message ID of the send it repeats, and one with no
// content of its own is answered from the hub's record.
func TestPeerSendProjectTargetSetsToProject(t *testing.T) {
	t.Parallel()
	shapes := map[string]func(*SessionConfig){
		"with delegates": nil,
		"harness":        func(c *SessionConfig) { c.ToolsOnly = true },
	}
	retried := identifier.MustNewClientMutationID()
	for _, tc := range []struct {
		name     string
		args     string
		wantText string
		// wantID is empty for a send that takes a fresh message ID.
		wantID string
	}{
		{"first send", `{"to":"project","content":"hello"}`, "hello", ""},
		{"retry", fmt.Sprintf(`{"to":"project","retryMessageId":%q}`, retried), "", retried},
		{"retry with text", fmt.Sprintf(`{"to":"project","retryMessageId":%q,"content":"again"}`, retried), "again", retried},
	} {
		for shape, change := range shapes {
			t.Run(shape+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				s, hub := peerMessagingHub(t, change)

				call := callDelegateSend(s, tc.args)
				if call.IsError {
					t.Fatalf("delegate_send to the project: %s", call.Output)
				}
				if len(hub.messages) != 1 {
					t.Fatalf("messages = %+v", hub.messages)
				}
				got := hub.messages[0]
				if !got.ToProject || got.Ref != "" || got.Text != tc.wantText {
					t.Fatalf("message = %+v, want a project send with no ref and text %q", got, tc.wantText)
				}
				if tc.wantID == "" {
					if got.ClientMutationID == "" {
						t.Fatalf("message = %+v, want a fresh message ID", got)
					}
				} else if got.ClientMutationID != tc.wantID {
					t.Fatalf("message ID = %q, want the retried send's %q", got.ClientMutationID, tc.wantID)
				}
			})
		}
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

// Only a lost answer is retried, once and under the same ID, so the receiver
// can drop a duplicate. A refusal is the hub's decision.
func TestDelegateSendRetriesOnlyALostAnswer(t *testing.T) {
	lost := appwire.Unavailable("runtime binding disconnected")
	// The hub's answer crosses the wire, so its data arrives as decoded JSON.
	unknown := appwire.WireError{Code: appwire.CodeInternalError, Message: "daemon answer lost", Data: map[string]any{
		"mutationOutcome": string(appwire.MutationOutcomeUnknown),
	}}
	blocked := appwire.WireError{Code: appwire.CodeUnavailable, Message: "resume failed", Data: map[string]any{
		"mutationOutcome": string(appwire.MutationOutcomeUnknown), "retryDisposition": string(appwire.RetryDispositionBlocked),
	}}
	for name, tc := range map[string]struct {
		errs    []error
		sends   int
		isError bool
	}{
		"recovered":  {[]error{lost}, 2, false},
		"unknown":    {[]error{unknown}, 2, false},
		"blocked":    {[]error{blocked}, 1, true},
		"still lost": {[]error{lost, lost}, 2, true},
		"refused":    {[]error{appwire.InvalidRequest("archived").NotAccepted("m")}, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, hub := peerMessagingHub(t, nil)
				hub.sendErrs = tc.errs
				call := callDelegateSend(s, `{"to":"local:other","content":"hello"}`)
				if call.IsError != tc.isError || len(hub.messages) != tc.sends {
					t.Fatalf("error %v after %d sends: %s", call.IsError, len(hub.messages), call.Output)
				}
				if first, last := hub.messages[0], hub.messages[len(hub.messages)-1]; first.ClientMutationID != last.ClientMutationID {
					t.Fatalf("the retry changed the message ID from %q to %q", first.ClientMutationID, last.ClientMutationID)
				}
			})
		})
	}
}

// A retry is judged by the state it finds, so refusing it says nothing about
// whether the copy whose answer was lost had arrived.
func TestDelegateSendStaysUncertainWhenItsRetryIsRefused(t *testing.T) {
	lost := appwire.Unavailable("bridge closed")
	for name, tc := range map[string]struct {
		retry error
	}{
		"no route": {appwire.Unavailable("no such hub is connected").NotAccepted("m")},
		"archived": {appwire.InvalidRequest("archived").NotAccepted("m")},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, hub := peerMessagingHub(t, nil)
				hub.sendErrs = []error{lost, tc.retry}
				_, err := s.sendToPeer(t.Context(), map[string]any{"to": "alpha:other", "content": "hello"})
				if err == nil || definiteRefusal(err) {
					t.Fatalf("err = %v, want an uncertain outcome", err)
				}
			})
		})
	}
}

// When the first attempt's answer is lost and the retry is refused, the tool
// result carries the hub's refusal and keeps the first attempt uncertain.
func TestPeerSendReportsUncertainFirstAttempt(t *testing.T) {
	t.Parallel()
	lost := appwire.Unavailable("bridge closed")
	for name, refusal := range map[string]error{
		"receiver refused": appwire.InvalidRequest("that session is archived").NotAccepted("m"),
		"no receiver":      appwire.InvalidRequest("no other session is running").NotAccepted("m"),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, hub := peerMessagingHub(t, nil)
				hub.sendErrs = []error{lost, refusal}
				call := callDelegateSend(s, `{"to":"local:other","content":"hello"}`)
				if !call.IsError || len(hub.messages) != 2 {
					t.Fatalf("error %v after %d sends: %s", call.IsError, len(hub.messages), call.Output)
				}
				if !strings.Contains(call.Output, refusal.Error()) || !strings.Contains(call.Output, lost.Error()) {
					t.Fatalf("result %q carries neither the refusal %q nor the first failure %q", call.Output, refusal, lost)
				}
				if definiteRefusal(call.Err) {
					t.Fatalf("result %q is a definite refusal, want the first attempt left uncertain", call.Output)
				}
			})
		})
	}
}

// A retryMessageId that is not a message ID is refused before anything is
// sent: the hub holds no record of a made-up ID and could only answer that an
// attempt of it may have arrived. A well-formed one reaches the hub as the
// message ID of the send.
func TestPeerSendRefusesAMalformedRetryID(t *testing.T) {
	t.Parallel()
	s, hub := peerMessagingHub(t, nil)
	if call := callDelegateSend(s, `{"to":"local:other","content":"hello","retryMessageId":"made-up"}`); !call.IsError {
		t.Fatalf("a retry by an ID that is not a message ID was accepted: %s", call.Output)
	}
	if len(hub.messages) != 0 {
		t.Fatalf("the malformed retry sent %+v", hub.messages)
	}

	retried := identifier.MustNewClientMutationID()
	call := callDelegateSend(s, fmt.Sprintf(`{"to":"local:other","retryMessageId":%q}`, retried))
	if call.IsError || len(hub.messages) != 1 || hub.messages[0].ClientMutationID != retried {
		t.Fatalf("a well-formed retry: error %v, messages %+v, want one send under the retried ID", call.IsError, hub.messages)
	}
}

// When a send's answer is lost, the result carries the message ID the send
// went under, so the model can retry it by ID and learn how the first attempt
// ended.
func TestPeerSendLostAnswerNamesTheMessageID(t *testing.T) {
	t.Parallel()
	lost := appwire.Unavailable("bridge closed")
	for name, errs := range map[string][]error{
		"answer still lost": {lost, lost},
		"retry refused":     {lost, appwire.InvalidRequest("that session is archived").NotAccepted("m")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s, hub := peerMessagingHub(t, nil)
				hub.sendErrs = errs
				call := callDelegateSend(s, `{"to":"local:other","content":"hello"}`)
				if !call.IsError || len(hub.messages) != 2 {
					t.Fatalf("error %v after %d sends: %s", call.IsError, len(hub.messages), call.Output)
				}
				id := hub.messages[0].ClientMutationID
				if id == "" || !strings.Contains(call.Output, id) {
					t.Fatalf("result %q does not name the send's message ID %q", call.Output, id)
				}
			})
		})
	}
}

// An error the hub left unannotated says nothing certain about a message, and
// the hub records it as an unknown outcome: the send is tried once more under
// the same ID, and an unannotated failure again is reported as unresolved,
// so a retry by that ID is answered from the record the hub kept.
func TestDelegateSendTreatsAnUnannotatedErrorAsUnknown(t *testing.T) {
	t.Parallel()
	unmarked := appwire.WireError{Code: appwire.CodeInternalError, Message: "daemon answer lost"}
	synctest.Test(t, func(t *testing.T) {
		s, hub := peerMessagingHub(t, nil)
		hub.sendErrs = []error{unmarked, unmarked}
		call := callDelegateSend(s, `{"to":"local:other","content":"hello"}`)
		if len(hub.messages) != 2 {
			t.Fatalf("the hub received %d sends, want the send and its retry", len(hub.messages))
		}
		if !call.IsError {
			t.Fatalf("a send whose every answer was unannotated was reported as delivered: %s", call.Output)
		}
		if messageRefused(call.Err) {
			t.Fatalf("result %q reports a refusal the hub never recorded", call.Output)
		}
	})
}

// startSessionHubClient scripts only the hub boundary; everything below it is
// the real session, tool registry, and execution code.
type startSessionHubClient struct {
	spawns    []appwire.SessionSpawnRequest
	errs      []error
	create    *appwire.ThreadStartResponse
	nilCreate bool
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
	if n := len(c.spawns); n <= len(c.errs) && c.errs[n-1] != nil {
		return appwire.SessionOperationResponse{}, c.errs[n-1]
	}
	if c.nilCreate {
		return appwire.SessionOperationResponse{}, nil
	}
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

func newStartSessionWithHub(t *testing.T, hub *startSessionHubClient) *Session {
	t.Helper()
	root := newStartSessionTestSession(t, nil)
	root.SetHubClient(hub)
	return root
}

func TestStartSessionOffersTaskOnlyAndReturnsCanonicalLink(t *testing.T) {
	t.Parallel()
	hub := &startSessionHubClient{create: &appwire.ThreadStartResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{
		Ref: "local:child-session", InstanceID: "child-instance",
	}}}}
	root := newStartSessionWithHub(t, hub)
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

func TestStartSessionUsesOneStableKeyAcrossRetries(t *testing.T) {
	lost := appwire.Unavailable("runtime binding disconnected")
	unknown := appwire.WireError{Code: appwire.CodeInternalError, Message: "daemon answer lost", Data: map[string]any{
		"mutationOutcome": string(appwire.MutationOutcomeUnknown),
	}}
	blocked := appwire.WireError{Code: appwire.CodeUnavailable, Message: "resume failed", Data: map[string]any{
		"mutationOutcome": string(appwire.MutationOutcomeUnknown), "retryDisposition": string(appwire.RetryDispositionBlocked),
	}}
	for name, tc := range map[string]struct {
		errs        []error
		wantCalls   int
		wantSuccess bool
	}{
		"recovered":  {[]error{lost}, 2, true},
		"unknown":    {[]error{unknown}, 2, true},
		"blocked":    {[]error{blocked}, 1, false},
		"still lost": {[]error{lost, lost}, 2, false},
		"definite":   {[]error{appwire.InvalidRequest("this session cannot start sessions")}, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub := &startSessionHubClient{errs: tc.errs}
				root := newStartSessionWithHub(t, hub)
				got, err := root.startSession(t.Context(), map[string]any{"task": "do the work"})
				if (err == nil) != tc.wantSuccess {
					t.Fatalf("error = %v, want success %v", err, tc.wantSuccess)
				}
				if len(hub.spawns) != tc.wantCalls {
					t.Fatalf("spawn calls = %d, want %d", len(hub.spawns), tc.wantCalls)
				}
				for _, spawn := range hub.spawns {
					if spawn.ClientMutationID == "" || spawn.ClientMutationID != hub.spawns[0].ClientMutationID {
						t.Fatalf("retry changed mutation id: %+v", hub.spawns)
					}
				}
				if tc.wantSuccess && !strings.Contains(got.(string), "(session:local:new-session)") {
					t.Fatalf("result = %v, want canonical link", got)
				}
			})
		})
	}
}

func TestStartSessionStaysUncertainWhenRetryRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lost := appwire.Unavailable("bridge closed")
		hub := &startSessionHubClient{errs: []error{
			lost,
			appwire.InvalidRequest("archived").NotAccepted("m"),
		}}
		root := newStartSessionWithHub(t, hub)
		_, err := root.startSession(t.Context(), map[string]any{"task": "work"})
		if err == nil || definiteRefusal(err) {
			t.Fatalf("err = %v, want an uncertain outcome", err)
		}
		if len(hub.spawns) != 2 || hub.spawns[0].ClientMutationID != hub.spawns[1].ClientMutationID {
			t.Fatalf("spawns = %+v", hub.spawns)
		}
	})
}

func TestStartSessionSurfacesPartialSpawnWithoutRetrying(t *testing.T) {
	t.Parallel()
	const createdRef = "local:partial-child"
	partial := appwire.InvalidRequest("session started but initial turn failed").
		WithThreadStartPartial(createdRef, "partial-instance")
	hub := &startSessionHubClient{errs: []error{partial}}
	root := newStartSessionWithHub(t, hub)
	_, err := root.startSession(t.Context(), map[string]any{"task": "work"})
	if err == nil {
		t.Fatal("partial start returned success")
	}
	if len(hub.spawns) != 1 {
		t.Fatalf("partial start retried: spawns = %d", len(hub.spawns))
	}
	_, target, opened := strings.Cut(err.Error(), "(session:")
	ref, _, closed := strings.Cut(target, ")")
	if !opened || !closed || ref != createdRef {
		t.Fatalf("partial start error = %q, want link to %s", err, createdRef)
	}
	if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != partial.Code {
		t.Fatalf("partial start error lost its wire classification: %v", err)
	}
}

func TestStartSessionRejectsMissingResponseIdentity(t *testing.T) {
	t.Parallel()
	for name, hub := range map[string]*startSessionHubClient{
		"no create": {nilCreate: true},
		"empty ref": {create: &appwire.ThreadStartResponse{}},
	} {
		t.Run(name, func(t *testing.T) {
			root := newStartSessionWithHub(t, hub)
			if _, err := root.startSession(t.Context(), map[string]any{"task": "work"}); err == nil {
				t.Fatal("missing authoritative identity was accepted")
			}
			if len(hub.spawns) != 1 {
				t.Fatalf("spawn calls = %d, want 1", len(hub.spawns))
			}
		})
	}
}

func TestStartSessionWaitsForFirstTurnHubBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := newStartSessionTestSession(t, nil)
		hub := &startSessionHubClient{}
		done := make(chan tool.ExecResult, 1)
		go func() {
			done <- root.reg.ExecuteCall(t.Context(), root.env, llm.ToolCallData{
				ID: "start", Name: startSessionToolName, Arguments: json.RawMessage(`{"task":"wait for binding"}`),
			})
		}()
		synctest.Wait()
		root.SetHubClient(hub)
		if call := <-done; call.IsError {
			t.Fatalf("start_session before binding: %s", call.Output)
		}
		if len(hub.spawns) != 1 {
			t.Fatalf("spawn calls = %d, want 1", len(hub.spawns))
		}
	})
}

func requireStartSessionAccess(t *testing.T, root *Session, task string, want bool) {
	t.Helper()
	hub := &startSessionHubClient{}
	root.SetHubClient(hub)
	if _, got := findToolDef(root.ToolDefinitions(), startSessionToolName); got != want {
		t.Fatalf("advertised start_session = %v, want %v", got, want)
	}
	_, err := root.startSession(t.Context(), map[string]any{"task": task})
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

// communicate checks for an abort when the call starts and again after it has
// parsed and validated the call, before it delivers anything: a session aborted
// at either point gets the abort back, and the message is neither announced nor
// captured as the terminal result.
func TestCommunicateAbortDeliversNothing(t *testing.T) {
	t.Parallel()
	for _, abortOnCheck := range []int{1, 2} {
		t.Run(fmt.Sprintf("check %d", abortOnCheck), func(t *testing.T) {
			t.Parallel()
			assertCommunicateAbortedOnCheck(t, abortOnCheck)
		})
	}
}

func assertCommunicateAbortedOnCheck(t *testing.T, abortOnCheck int) {
	t.Helper()
	abortErr := errors.New("session aborted")
	checks := 0
	delivered, captured := 0, 0
	deps := &toolDeps{
		emit:               func(events.EventData) {},
		deliverCommunicate: func(events.CommunicateData) error { delivered++; return nil },
		abort: func(context.Context) error {
			checks++
			if checks == abortOnCheck {
				return abortErr
			}
			return nil
		},
		drainSteering:   func() []steeringMessage { return nil },
		prependSteering: func([]steeringMessage) {},
		resultToolName:  func() string { return "communicate" },
		setCommunicateTerminal: func(context.Context, string, string, string, any) bool {
			captured++
			return true
		},
	}
	reg := tool.NewRegistry()
	if err := registerCommunicateTool(reg, deps); err != nil {
		t.Fatalf("registerCommunicateTool: %v", err)
	}
	raw, err := json.Marshal(map[string]any{"content": "all done", "next": tool.CommunicateNextSendAndEndTurn})
	if err != nil {
		t.Fatal(err)
	}

	result := reg.ExecuteCall(context.Background(), &agenttest.DenyEnv{}, llm.ToolCallData{
		ID: "communicate-1", Name: "communicate", Arguments: raw, Type: "function",
	})
	if !result.IsError || !errors.Is(result.Err, abortErr) {
		t.Fatalf("result = %#v, want the abort error", result)
	}
	if checks != abortOnCheck || delivered != 0 || captured != 0 {
		t.Fatalf("abort checks = %d, delivered = %d, captured = %d; want %d, 0, 0", checks, delivered, captured, abortOnCheck)
	}
}
