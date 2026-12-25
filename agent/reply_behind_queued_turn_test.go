package agent

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// A question takes one reply. The turn of a message that was queued before the
// question answers nothing, so the reply that meets it is the first one. The
// turn of a start may be the answer of somebody else.
func TestReplyMeetsRunningTurn(t *testing.T) {
	for method, accepted := range map[string]bool{
		clientMutationMethodQueue: true,
		clientMutationMethodStart: false,
	} {
		t.Run(method, func(t *testing.T) {
			store, err := newClientMutationStore(t.TempDir(), "session")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.mutate(func(snapshot *clientMutationSnapshot) error {
				snapshot.ActiveTurnID = "turn_m2"
				snapshot.PendingExecutions["earlier"] = appwire.PendingMutation{
					ClientMutationID: "earlier", Method: method, TurnID: "turn_m2", ExecutionState: "incorporated",
					Input: []appwire.InputItem{{Type: "text", Text: "go on"}},
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			s := &Session{clientMutations: store}
			_, err = s.AcceptClientMutationStartAs(appwire.TurnStartParams{
				ClientMutationID: "reply",
				Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. left"}},
			}, schema.SessionActor{Kind: "human"})
			if (err == nil) != accepted {
				t.Fatalf("the reply was accepted: %v, want %v (%v)", err == nil, accepted, err)
			}
			if _, waits := store.committed().PendingExecutions["reply"]; waits != accepted {
				t.Fatalf("the reply waits for its turn: %v, want %v", waits, accepted)
			}
		})
	}
}
