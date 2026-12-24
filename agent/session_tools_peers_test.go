package agent

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

type peersHubClient struct {
	requests []appwire.SessionPeersRequest
	peers    []appwire.SessionPeer
}

func (c *peersHubClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, nil
}

func (c *peersHubClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.InvalidRequest("unexpected watch")
}

func (c *peersHubClient) Invoke(_ context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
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
		"manager":    {func(c *SessionConfig) { c.Manager = true }, false},
		"delegate":   {func(c *SessionConfig) { c.spawn.parentSessionID = "parent" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := peerMessagingSession(t, tc.change)
			s.mu.Lock()
			def, deferred := s.cachedDeferredFullDefs["job_list"]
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

// The hub sizes pages, so it has to know a configured job_list limit.
// A page within that limit then reaches the model whole.
func TestJobListPeersSendsItsResultLimit(t *testing.T) {
	t.Parallel()
	s := peerMessagingSession(t, func(cfg *SessionConfig) {
		cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{"job_list": {MaxChars: 3000, MaxLines: 5}}
	})
	hub := &peersHubClient{}
	for size := 0; size < 2600; {
		peer := appwire.SessionPeer{Ref: "local:other", Name: "Other", Status: "idle"}
		raw, err := json.Marshal(peer)
		if err != nil {
			t.Fatal(err)
		}
		size += len(raw) + 1
		hub.peers = append(hub.peers, peer)
	}
	s.SetHubClient(hub)
	call := callJobList(s, `{"peers":{}}`)
	if call.IsError {
		t.Fatalf("job_list peers: %s", call.Output)
	}
	if got := hub.requests[0].MaxBytes; got <= 0 || got >= 3000 {
		t.Fatalf("page limit = %d, want room for the note inside 3000", got)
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
	if got := prepareToolCall(call, s.reg.Get("job_list"), []string{"job_list"}, "job_list", "communicate", ""); got.Err == nil && got.PrevalErr == "" {
		t.Fatalf("the call was repaired to %s", got.Call.Arguments)
	}
}
