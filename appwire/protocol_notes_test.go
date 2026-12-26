package appwire

import (
	"encoding/json"
	"testing"
)

// TestNotesAgentToolVerbsAreNotRPCMethods pins that the agent-tool verbs
// (notes/agent/set, urls/add) stay out of the method catalog: they are
// agent-invoked tools with no hub-to-daemon RPC route (cross-channel
// invocation fails as unknown method by construction), the same way
// update_goal has no catalog entry. They carry no mutation envelope, so the
// mutation validator ignores them as well.
func TestNotesAgentToolVerbsAreNotRPCMethods(t *testing.T) {
	for _, method := range []string{MethodNotesAgentSet, MethodUrlsAdd} {
		t.Run(method, func(t *testing.T) {
			for _, m := range Methods {
				if m.Name == method {
					t.Fatalf("agent-tool verb is in the RPC method catalog")
				}
			}
		})
	}
}

// TestNotesMutationParamsRequireIdentityAndFence pins the retry-safe envelope
// on the two hub RPCs: a valid shape passes, and anything missing
// clientMutationId or expectedInstanceId is rejected. Agent-tool verbs carry
// no envelope, so the validator ignores them.
func TestNotesMutationParamsRequireIdentityAndFence(t *testing.T) {
	for _, method := range []string{MethodNotesHumanSet, MethodUrlsRemove} {
		t.Run(method, func(t *testing.T) {
			valid := `{"clientMutationId":"m1","expectedInstanceId":"i1"}`
			if err := ValidateMutationParams(method, json.RawMessage(valid)); err != nil {
				t.Fatalf("valid shape rejected: %v", err)
			}
			for _, raw := range []string{
				`{}`,
				`{"clientMutationId":"m1"}`,
				`{"expectedInstanceId":"i1"}`,
				`{"clientMutationId":"","expectedInstanceId":"i1"}`,
			} {
				if err := ValidateMutationParams(method, json.RawMessage(raw)); err == nil {
					t.Fatalf("invalid shape %s accepted", raw)
				}
			}
		})
	}
	for _, method := range []string{MethodNotesAgentSet, MethodUrlsAdd} {
		t.Run(method+"/no-envelope", func(t *testing.T) {
			if err := ValidateMutationParams(method, json.RawMessage(`{}`)); err != nil {
				t.Fatalf("agent-tool verb %q rejected by mutation validator: %v", method, err)
			}
		})
	}
}

// TestNotesCloneDoesNotAliasURLSlice pins the clone safety for the session
// URL list: mutating the clone's entries must not touch the original.
func TestNotesCloneDoesNotAliasURLSlice(t *testing.T) {
	a := EvenerThread{SessionURLs: []SessionURL{{ID: "u1", URL: "https://x.test/"}}}
	b := cloneEvenerThread(a)
	b.SessionURLs[0].URL = "mutated"
	if a.SessionURLs[0].URL != "https://x.test/" {
		t.Fatalf("clone aliases URL slice: original URL = %q", a.SessionURLs[0].URL)
	}
	// Appending to the clone must not disturb the original either.
	b.SessionURLs = append(b.SessionURLs, SessionURL{ID: "u2", URL: "https://y.test/"})
	if len(a.SessionURLs) != 1 {
		t.Fatalf("clone append disturbed original: len = %d", len(a.SessionURLs))
	}
}
