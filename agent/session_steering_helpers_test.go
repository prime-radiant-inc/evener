package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func queueWatchProvenance() *provenance.Causal {
	return &provenance.Causal{WatchKeys: []provenance.WatchKey{{WatchID: "queue-watch", WatchGeneration: "1"}}}
}

// claimSteeringCarrierTurn is the tests' shorthand for claimSteeringCarrierInput
// when only the reserved turn id the claim published matters.
func (s *Session) claimSteeringCarrierTurn() (turnID string, ok bool) {
	carrier, _ := s.claimSteeringCarrierInput()
	return carrier.StableTurnID, carrier.SteeringCarrier
}

const parkedSteerText = "actually do it this way"

// steerThenStop leaves s as a person leaves it who steers a running turn and
// stops it before the turn takes the steer: at rest, with "steer-parked" held.
// Messages in queued wait in the queue since before the Stop.
func steerThenStop(t *testing.T, s *Session, queued ...string) {
	t.Helper()
	runningStartTurn(t, s, "running-turn", "do the thing")
	for _, id := range queued {
		queueOneMutation(t, s, id, "text of "+id)
	}
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-parked",
		Input:            []appwire.InputItem{{Type: "text", Text: parkedSteerText}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-steering",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !s.clientMutations.Committed().SteeringHeld {
		t.Fatal("precondition: the Stop did not hold the steer")
	}
}

func requireSteerParked(t *testing.T, s *Session) {
	t.Helper()
	if owner, delivered := steeringTurnOwner(s, "steer-parked"); delivered {
		t.Fatalf("turn %q took the parked steer", owner)
	}
	if !s.clientMutations.Committed().SteeringHeld {
		t.Fatal("the Stop's hold is gone although the person has not written again")
	}
	_, pending := s.ClientMutationProjection()
	shown := 0
	for _, p := range pending {
		if p.ClientMutationID == "steer-parked" && p.ExecutionState == "accepted" {
			shown++
		}
	}
	if shown != 1 {
		t.Fatalf("clients are shown the parked steer %d times, want once: %+v", shown, pending)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := 0
	for _, msg := range s.inbox.SteeringSnapshot() {
		if msg.ClientMutationID == "steer-parked" {
			queued++
		}
	}
	if queued != 1 {
		t.Fatalf("the parked steer is queued %d times, want once", queued)
	}
}

// deliveredSteers lists the client steers the history holds, in order.
func deliveredSteers(s *Session) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && turn.ClientMutationID != "" {
			ids = append(ids, turn.ClientMutationID)
		}
	}
	return ids
}
