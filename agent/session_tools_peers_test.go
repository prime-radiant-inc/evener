package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/appwire"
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

func callJobList(s *Session, args string) tool.ExecResult {
	return s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "list", Name: "job_list", Arguments: json.RawMessage(args)})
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
	s := peerMessagingSession(t, nil)
	hub := &peersHubClient{}
	s.SetHubClient(hub)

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
	s := peerMessagingSession(t, nil)
	hub := &peersHubClient{}
	for range 25 {
		hub.peers = append(hub.peers, appwire.SessionPeer{Ref: "local:other", Name: "Other", Status: "idle", Whiteboard: strings.Repeat("w", 570)})
	}
	s.SetHubClient(hub)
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
