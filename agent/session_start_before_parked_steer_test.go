package agent

import (
	"context"
	"slices"
	"testing"

	"primeradiant.com/evener/appwire"
)

// A start accepted before a steer runs by itself after the Stop that parked the
// steer. It is no new word of the person, so the steer waits on; their next
// message takes it along.
func TestAStartAcceptedBeforeAParkedSteerLeavesItParked(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", repeatFinalResponse(3, "done")...)
	s := newTestSessionForEnvctx(t, withAdapter(adapter))
	serveSessionWithMutationStore(t, s)
	start := func(id, text string) {
		t.Helper()
		if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: id, Input: []appwire.InputItem{{Type: "text", Text: text}},
		}); err != nil {
			t.Fatalf("start %s: %v", id, err)
		}
	}
	run := func(want bool) {
		t.Helper()
		if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || ran != want {
			t.Fatalf("ProcessClientMutationStart ran %v, %v; want %v", ran, err, want)
		}
	}
	runningStartTurn(t, s, "running-turn", "do the thing")
	start("before-steer", "sent before the steer")
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-parked", Input: []appwire.InputItem{{Type: "text", Text: parkedSteerText}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-steering",
	}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}

	run(true)
	requests := adapter.Requests()
	if len(requests) != 1 || !requestContainsText(requests[0], "sent before the steer") || requestContainsText(requests[0], parkedSteerText) {
		t.Fatalf("after the Stop the model got %d requests, want one with the earlier start and without the parked steer", len(requests))
	}
	requireSteerParked(t, s)
	run(false)

	start("after-stop", "carry on")
	run(true)
	if got := deliveredSteers(s); !slices.Equal(got, []string{"steer-parked"}) {
		t.Fatalf("delivered steers = %v, want the parked one once", got)
	}
}
