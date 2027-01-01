package admission

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func TestQueueProjectionSeparatesFIFOFromPendingExecutions(t *testing.T) {
	t.Parallel()
	manager := schema.SessionActor{Kind: "manager"}
	snapshot := mutationstore.Snapshot{
		QueueRevision: 5,
		InputQueue: []mutationstore.QueueEntry{
			{ID: "q1", ClientMutationID: "z", Actor: manager, Input: []appwire.InputItem{
				{Type: "text", Text: "x", Mentions: []appwire.InputMention{{Offset: 0}}},
			}},
			{ID: "q2", ClientMutationID: "a"},
		},
		Journal: map[string]mutationstore.Record{
			"z": {Method: mutationstore.MethodQueue, Actor: manager},
		},
		PendingExecutions: map[string]appwire.PendingMutation{
			"a":       {ClientMutationID: "a", Method: mutationstore.MethodQueue, QueueEntryIDs: []string{"q2"}, TurnID: "turn-a", Input: []appwire.InputItem{{Type: "image", Data: []byte{1}}}},
			"done":    {ClientMutationID: "done", Method: mutationstore.MethodStart, ExecutionState: "incorporated"},
			"message": {ClientMutationID: "message", Method: mutationstore.MethodSessionMessage},
		},
	}
	queue, pending := QueueProjection(snapshot)
	if queue.Revision != 5 || !slices.Equal(queue.IDs, []string{"q1", "q2"}) || !slices.Equal(queue.ClientMutationIDs, []string{"z", "a"}) {
		t.Fatalf("queue = %+v", queue)
	}
	if len(queue.Actors) != 2 || queue.Actors[0].Kind != "manager" || queue.Actors[1].Kind != "human" {
		t.Fatalf("queue actors = %+v", queue.Actors)
	}
	if len(pending) != 2 || pending[0].ClientMutationID != "a" || pending[0].TurnID != "turn-a" || pending[1].ClientMutationID != "z" || pending[1].Actor.Kind != "manager" {
		t.Fatalf("pending = %+v", pending)
	}
	queue.Mentions[0][0].Offset = 1
	pending[0].QueueEntryIDs[0] = "other"
	pending[0].Input[0].Data[0] = 2
	pending[1].Input[0].Mentions[0].Offset = 2
	if p := snapshot.PendingExecutions["a"]; p.QueueEntryIDs[0] != "q2" || p.Input[0].Data[0] != 1 {
		t.Fatalf("projected pending execution mutated snapshot: %+v", p)
	}
	if snapshot.InputQueue[0].Input[0].Mentions[0].Offset != 0 || queue.Mentions[0][0].Offset != 1 {
		t.Fatal("queue, pending input and stored mentions share editing state")
	}
}

func TestReconcileTranscriptMatchesClaimedQueueTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		turn    string
		wantIDs []string
	}{
		{"stale", []string{"q1", "q2"}},
		{"current", []string{"q2"}},
	} {
		t.Run(tc.turn, func(t *testing.T) {
			snapshot := mutationstore.Snapshot{
				QueueRevision: 5,
				InputQueue:    []mutationstore.QueueEntry{{ID: "q1", ClientMutationID: "first"}, {ID: "q2", ClientMutationID: "next"}},
				Journal: map[string]mutationstore.Record{
					"first": {ClientMutationID: "first", Method: mutationstore.MethodQueue, StableTurnID: "current"},
				},
				PendingExecutions:  make(map[string]appwire.PendingMutation),
				BudgetReservations: make(map[string]mutationstore.BudgetReservation),
			}
			ClaimQueueHead(&snapshot, true)
			if err := ReconcileTranscript(&snapshot, map[string]string{"first": tc.turn}, nil); err != nil {
				t.Fatal(err)
			}
			queue, pending := QueueProjection(snapshot)
			if queue.Revision != 7 || !slices.Equal(queue.IDs, tc.wantIDs) || len(pending) != len(tc.wantIDs) {
				t.Fatalf("queue = %+v, pending = %+v", queue, pending)
			}
			if tc.turn == "current" {
				if snapshot.AcceptedTurns != 1 || snapshot.Journal["first"].ProjectionState != appwire.MutationProjectionReflected || pending[0].ClientMutationID != "next" {
					t.Fatalf("recorded claim = %+v, pending = %+v", snapshot, pending)
				}
			} else if snapshot.AcceptedTurns != 0 || snapshot.ActiveTurnID != "" || snapshot.BudgetReservations["first"] != (mutationstore.BudgetReservation{TurnID: "current", Slots: 1}) {
				t.Fatalf("returned claim = %+v", snapshot)
			}
		})
	}
}

func TestQueueResponseFromRecord(t *testing.T) {
	t.Parallel()
	t.Run("with result", func(t *testing.T) {
		resultJSON := `{"receipt":{"client_mutation_id":"cm_1"}}`
		record := mutationstore.Record{
			ClientMutationID:    "cm_1",
			StableQueueEntryIDs: []string{"queue_1"},
			Result:              json.RawMessage(resultJSON),
			ProjectionState:     appwire.MutationProjectionPending,
		}
		resp, err := QueueResponseFromRecord("thread_1", record, appwire.MutationDispositionReplayed)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Receipt.ClientMutationID != "cm_1" {
			t.Fatalf("cmID = %q", resp.Receipt.ClientMutationID)
		}
		if resp.Receipt.Disposition != appwire.MutationDispositionReplayed {
			t.Fatalf("disposition = %v", resp.Receipt.Disposition)
		}
		if resp.Receipt.ThreadID != "thread_1" {
			t.Fatalf("threadID = %q", resp.Receipt.ThreadID)
		}
		if len(resp.Receipt.QueueEntryIDs) != 1 || resp.Receipt.QueueEntryIDs[0] != "queue_1" {
			t.Fatalf("queueEntryIDs = %v", resp.Receipt.QueueEntryIDs)
		}
		if resp.Receipt.ProjectionState != appwire.MutationProjectionPending {
			t.Fatalf("projectionState = %v", resp.Receipt.ProjectionState)
		}
	})
	t.Run("empty result", func(t *testing.T) {
		record := mutationstore.Record{ClientMutationID: "cm_2"}
		resp, err := QueueResponseFromRecord("t", record, appwire.MutationDispositionApplied)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Receipt.ClientMutationID != "cm_2" {
			t.Fatalf("cmID = %q", resp.Receipt.ClientMutationID)
		}
	})
	t.Run("invalid result json", func(t *testing.T) {
		record := mutationstore.Record{Result: json.RawMessage(`invalid`)}
		_, err := QueueResponseFromRecord("t", record, appwire.MutationDispositionApplied)
		if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
			t.Fatalf("expected decode error, got %v", err)
		}
	})
}
