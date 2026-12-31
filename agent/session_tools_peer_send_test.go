package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func callDelegateSend(s *Session, args string) tool.ExecResult {
	return s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "send", Name: "delegate_send", Arguments: json.RawMessage(args)})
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
			s := peerMessagingSession(t, change)
			hub := &peersHubClient{}
			s.SetHubClient(hub)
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
	s := peerMessagingSession(t, nil)
	hub := &peersHubClient{}
	s.SetHubClient(hub)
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
	for _, tc := range []struct {
		name     string
		args     string
		wantText string
		// wantID is empty for a send that takes a fresh message ID.
		wantID string
	}{
		{"first send", `{"to":"project","content":"hello"}`, "hello", ""},
		{"retry", `{"to":"project","retryMessageId":"035Nk"}`, "", "035Nk"},
		{"retry with text", `{"to":"project","retryMessageId":"035Nk","content":"again"}`, "again", "035Nk"},
	} {
		for shape, change := range shapes {
			t.Run(shape+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				s := peerMessagingSession(t, change)
				hub := &peersHubClient{}
				s.SetHubClient(hub)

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
	hub := &peersHubClient{}
	s := peerMessagingSession(t, nil)
	s.SetHubClient(hub)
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
				s := peerMessagingSession(t, nil)
				hub := &peersHubClient{sendErrs: tc.errs}
				s.SetHubClient(hub)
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
				s := peerMessagingSession(t, nil)
				s.SetHubClient(&peersHubClient{sendErrs: []error{lost, tc.retry}})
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
				s := peerMessagingSession(t, nil)
				hub := &peersHubClient{sendErrs: []error{lost, refusal}}
				s.SetHubClient(hub)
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
