package agent

import (
	"slices"
	"testing"

	"primeradiant.com/evener/appwire"
)

// The ids sort against the order of acceptance, so an order taken from them
// fails.
func TestClientMutationProjectionListsPendingInTheOrderTheSessionTakesIt(t *testing.T) {
	t.Parallel()
	steer := func(id, turnID string) appwire.PendingMutation {
		return appwire.PendingMutation{ClientMutationID: id, Method: clientMutationMethodSteer, ExecutionState: "accepted", TurnID: turnID}
	}
	start := func(id, turnID, state string) appwire.PendingMutation {
		return appwire.PendingMutation{ClientMutationID: id, Method: clientMutationMethodStart, ExecutionState: state, TurnID: turnID}
	}
	for _, tc := range []struct {
		name     string
		pending  []appwire.PendingMutation
		steering []string
		// queued pairs each queued message's id with its reserved turn.
		queued [][2]string
		want   []string
	}{
		{
			name:     "steers a Stop holds",
			pending:  []appwire.PendingMutation{steer("z", "turn_m7"), steer("a", "turn_m9"), steer("m", "turn_m10")},
			steering: []string{"z", "a", "m"},
			want:     []string{"z", "a", "m"},
		},
		{
			name:     "a claimed start, a steer, a waiting start and the queue",
			pending:  []appwire.PendingMutation{start("z", "turn_m1", "claimed"), steer("x", "turn_m3"), start("b", "turn_m11", "accepted")},
			steering: []string{"x"},
			queued:   [][2]string{{"y", "turn_m2"}, {"a", "turn_m12"}},
			want:     []string{"z", "y", "x", "b", "a"},
		},
		{
			name:     "the steering rail outranks the reserved turns",
			pending:  []appwire.PendingMutation{steer("a", "turn_m4"), steer("b", "turn_m5")},
			steering: []string{"b", "a"},
			want:     []string{"b", "a"},
		},
		{
			name:    "ids that carry no place: an inherited start goes first, the queue after the starts",
			pending: []appwire.PendingMutation{start("z", "turn_11", "accepted"), start("y", "turn_m2", "accepted")},
			queued:  [][2]string{{"b", ""}, {"a", ""}},
			want:    []string{"z", "y", "b", "a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			snapshot := clientMutationSnapshot{
				Journal:           map[string]clientMutationRecord{},
				PendingExecutions: clientMutationPendingExecutions{},
				SteeringOrder:     tc.steering,
			}
			for _, pending := range tc.pending {
				snapshot.PendingExecutions[pending.ClientMutationID] = pending
				snapshot.Journal[pending.ClientMutationID] = clientMutationRecord{ClientMutationID: pending.ClientMutationID, Method: pending.Method, StableTurnID: pending.TurnID}
			}
			for _, entry := range tc.queued {
				snapshot.InputQueue = append(snapshot.InputQueue, clientMutationQueueEntry{ID: "q_" + entry[0], ClientMutationID: entry[0]})
				snapshot.Journal[entry[0]] = clientMutationRecord{ClientMutationID: entry[0], Method: clientMutationMethodQueue, ExecutionState: "accepted", StableTurnID: entry[1]}
			}
			_, projected := clientMutationProjection(snapshot)
			var got []string
			for _, pending := range projected {
				got = append(got, pending.ClientMutationID)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("pending order = %q, want %q", got, tc.want)
			}
		})
	}
}

// A live session and a read of its files after it stopped list the steers of
// two clients as the session delivers them, before and after a Stop holds them.
func TestPendingSteersOfTwoClientsKeepTheirOrderAcrossAStop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	defer sess.Close()
	setTestClientMutationActiveTurn(t, sess, "turn_running")
	want := []string{"phone-z", "phone-a"}
	for _, id := range want {
		if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: id, Input: []appwire.InputItem{{Type: "text", Text: id}}}); err != nil {
			t.Fatalf("AcceptClientMutationSteer(%s): %v", id, err)
		}
	}
	check := func(when string, pending []appwire.PendingMutation) {
		t.Helper()
		var got []string
		for _, mutation := range pending {
			got = append(got, mutation.ClientMutationID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: pending order = %q, want %q", when, got, want)
		}
	}
	_, pending := sess.ClientMutationProjection()
	check("running", pending)
	if _, err := sess.InterruptClientMutation(t.Context(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
		t.Fatalf("InterruptClientMutation: %v", err)
	}
	_, pending = sess.ClientMutationProjection()
	check("held", pending)
	_, pending, err := ReadPersistedClientMutationProjection(t.Context(), dir, sess.ID())
	if err != nil {
		t.Fatalf("ReadPersistedClientMutationProjection: %v", err)
	}
	check("read from the files", pending)
}
