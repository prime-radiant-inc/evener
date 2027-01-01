package mutationstore

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
)

func TestClientMutationStore_ReserveReplayAndReject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		terminal  OperationState
		result    json.RawMessage
		rejection *Rejection
	}{
		{
			name:     "applied mutation replays",
			terminal: OperationApplied,
			result:   json.RawMessage(`{"turnId":"turn-7"}`),
		},
		{
			name:     "incorporated terminal mutation replays",
			terminal: OperationTerminal,
			result:   json.RawMessage(`{"turnId":"turn-7"}`),
		},
		{
			name:     "terminal rejection replays",
			terminal: OperationRejected,
			rejection: &Rejection{
				Code:    appwire.CodeConflict,
				Message: "expected turn no longer active",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestClientMutationStore(t, Faults{})
			request := testClientMutationRequest(t, "turn/start", "mutation-1", appwire.TurnStartParams{
				ClientMutationID: "mutation-1",
				Input:            []appwire.InputItem{{Type: "text", Text: "ship it"}},
			})

			first, err := store.Reserve(request)
			if err != nil {
				t.Fatalf("reserve unseen mutation: %v", err)
			}
			if first.Disposition != DispositionReserved {
				t.Fatalf("unseen disposition = %q, want %q", first.Disposition, DispositionReserved)
			}
			if first.Record.AttemptGeneration != 1 {
				t.Fatalf("unseen attempt generation = %d, want 1", first.Record.AttemptGeneration)
			}
			if len(first.Record.Payload) == 0 {
				t.Fatal("unseen reservation did not retain the canonical payload")
			}

			if err := store.Update(first.Lease, func(_ *Snapshot, record *Record) error {
				record.OperationState = tt.terminal
				record.Result = tt.result
				record.Rejection = tt.rejection
				return nil
			}); err != nil {
				t.Fatalf("commit terminal mutation: %v", err)
			}
			if owners := len(store.owners); owners != 0 {
				t.Fatalf("owners after terminal outcome = %d, want 0", owners)
			}

			replay, err := store.Reserve(request)
			if err != nil {
				t.Fatalf("reserve completed mutation: %v", err)
			}
			if replay.Disposition != DispositionReplayed {
				t.Fatalf("completed disposition = %q, want %q", replay.Disposition, DispositionReplayed)
			}
			if !reflect.DeepEqual(replay.Record.Rejection, tt.rejection) {
				t.Fatalf("replayed rejection = %#v, want %#v", replay.Record.Rejection, tt.rejection)
			}
			if string(replay.Record.Result) != string(tt.result) {
				t.Fatalf("replayed result = %s, want %s", replay.Record.Result, tt.result)
			}
		})
	}
}

func TestClientMutationStore_SameIDPayloadMismatch(t *testing.T) {
	t.Parallel()
	store := newTestClientMutationStore(t, Faults{})
	original := testClientMutationRequest(t, "turn/queue", "mutation-1", appwire.TurnQueueParams{
		ClientMutationID: "mutation-1",
		Input:            []appwire.InputItem{{Type: "text", Text: "first"}},
	})
	reserved, err := store.Reserve(original)
	if err != nil {
		t.Fatalf("reserve original: %v", err)
	}
	reserved.Lease.Release()

	tests := []struct {
		name    string
		request Request
	}{
		{
			name: "different payload",
			request: testClientMutationRequest(t, "turn/queue", "mutation-1", appwire.TurnQueueParams{
				ClientMutationID: "mutation-1",
				Input:            []appwire.InputItem{{Type: "text", Text: "different"}},
			}),
		},
		{
			name:    "different method",
			request: testClientMutationRequest(t, "turn/steer", "mutation-1", appwire.TurnQueueParams{ClientMutationID: "mutation-1"}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := store.Reserve(tt.request)
			if !errors.Is(err, ErrMismatch) {
				t.Fatalf("reserve mismatch error = %v, want %v", err, ErrMismatch)
			}
		})
	}
}

func TestClientMutationStore_RejectionIsIsolatedAcrossReplayAndRestart(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	store, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	request := testClientMutationRequest(t, "turn/steer", "mutation-1", appwire.TurnSteerParams{
		ClientMutationID: "mutation-1",
		Input:            []appwire.InputItem{{Type: "text", Text: "too late"}},
	})
	reserved, err := store.Reserve(request)
	if err != nil {
		t.Fatalf("reserve mutation: %v", err)
	}
	originalRejection := &Rejection{
		Code:    appwire.CodeConflict,
		Message: "expected turn no longer active",
		Data: appwire.ErrorData{
			EvenerErrorInfo:  appwire.ErrorConflict,
			ClientMutationID: "mutation-1",
			MutationOutcome:  appwire.MutationOutcomeNotAccepted,
			RetryDisposition: appwire.RetryDispositionNone,
			Cause:            "expected turn no longer active",
		},
	}
	callbackInput := []QueueEntry{{
		ID:               "queue-1",
		ClientMutationID: "mutation-1",
		Input: []appwire.InputItem{{
			Type:     "image",
			Data:     []byte{1, 2, 3},
			Metadata: map[string]string{"source": "original"},
		}},
	}}
	if err := store.Update(reserved.Lease, func(snapshot *Snapshot, record *Record) error {
		snapshot.InputQueue = callbackInput
		record.OperationState = OperationRejected
		record.Rejection = originalRejection
		return nil
	}); err != nil {
		t.Fatalf("commit rejection: %v", err)
	}

	originalRejection.Data.Cause = "mutated by callback owner"
	callbackInput[0].Input[0].Data[0] = 9
	callbackInput[0].Input[0].Metadata["source"] = "mutated"
	storedInput := store.Snapshot().InputQueue[0].Input[0]
	if !reflect.DeepEqual(storedInput.Data, []byte{1, 2, 3}) || storedInput.Metadata["source"] != "original" {
		t.Fatalf("stored callback input = %#v, want isolated original input", storedInput)
	}
	firstReplay, err := store.Reserve(request)
	if err != nil {
		t.Fatalf("first rejection replay: %v", err)
	}
	if got := firstReplay.Record.Rejection.Data.Cause; got != "expected turn no longer active" {
		t.Fatalf("first replay cause = %v, want original cause", got)
	}

	firstReplay.Record.Rejection.Data.Cause = "mutated by replay caller"
	secondReplay, err := store.Reserve(request)
	if err != nil {
		t.Fatalf("second rejection replay: %v", err)
	}
	if got := secondReplay.Record.Rejection.Data.Cause; got != "expected turn no longer active" {
		t.Fatalf("second replay cause = %v, want original cause", got)
	}

	restarted, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("restart mutation store: %v", err)
	}
	restartReplay, err := restarted.Reserve(request)
	if err != nil {
		t.Fatalf("restart rejection replay: %v", err)
	}
	wantRejection := &Rejection{
		Code:    appwire.CodeConflict,
		Message: "expected turn no longer active",
		Data: appwire.ErrorData{
			EvenerErrorInfo:  appwire.ErrorConflict,
			ClientMutationID: "mutation-1",
			MutationOutcome:  appwire.MutationOutcomeNotAccepted,
			RetryDisposition: appwire.RetryDispositionNone,
			Cause:            "expected turn no longer active",
		},
	}
	if !reflect.DeepEqual(restartReplay.Record.Rejection, wantRejection) {
		t.Fatalf("restart replay rejection = %#v, want %#v", restartReplay.Record.Rejection, wantRejection)
	}
}

func TestClientMutationOwnership_JoinReleaseAndTakeover(t *testing.T) {
	t.Parallel()
	store := newTestClientMutationStore(t, Faults{})
	request := testClientMutationRequest(t, "turn/start", "mutation-1", appwire.TurnStartParams{
		ClientMutationID: "mutation-1",
		Input:            []appwire.InputItem{{Type: "text", Text: "hello"}},
	})

	first, err := store.Reserve(request)
	if err != nil {
		t.Fatalf("reserve first owner: %v", err)
	}
	joined, err := store.Reserve(request)
	if err != nil {
		t.Fatalf("join active owner: %v", err)
	}
	if joined.Disposition != DispositionJoined {
		t.Fatalf("active-owner disposition = %q, want %q", joined.Disposition, DispositionJoined)
	}
	if joined.OwnerAttemptGeneration != first.Record.AttemptGeneration {
		t.Fatalf("joined attempt = %d, want %d", joined.OwnerAttemptGeneration, first.Record.AttemptGeneration)
	}

	first.Lease.Release()
	select {
	case <-joined.OwnerDone:
	default:
		t.Fatal("joined owner was not notified when the nonterminal owner released")
	}

	takeover, err := store.Reserve(request)
	if err != nil {
		t.Fatalf("take over unowned mutation: %v", err)
	}
	if takeover.Disposition != DispositionReserved {
		t.Fatalf("takeover disposition = %q, want %q", takeover.Disposition, DispositionReserved)
	}
	if takeover.Record.AttemptGeneration != first.Record.AttemptGeneration+1 {
		t.Fatalf("takeover generation = %d, want %d", takeover.Record.AttemptGeneration, first.Record.AttemptGeneration+1)
	}
	takeover.Lease.Release()
}

func TestClientMutationOwnership_AfterReservationFaultReleasesOwner(t *testing.T) {
	t.Parallel()
	injected := errors.New("after reservation")
	store := newTestClientMutationStore(t, Faults{
		AfterReservation: func() error { return injected },
	})
	request := testClientMutationRequest(t, "turn/start", "mutation-1", appwire.TurnStartParams{
		ClientMutationID: "mutation-1",
		Input:            []appwire.InputItem{{Type: "text", Text: "survives"}},
	})

	if _, err := store.Reserve(request); !errors.Is(err, injected) {
		t.Fatalf("reserve error = %v, want %v", err, injected)
	}
	store.Faults.AfterReservation = nil

	takeover, err := store.Reserve(request)
	if err != nil {
		t.Fatalf("take over after injected exit: %v", err)
	}
	if takeover.Disposition != DispositionReserved {
		t.Fatalf("takeover disposition = %q, want reserved", takeover.Disposition)
	}
	if takeover.Record.AttemptGeneration != 2 {
		t.Fatalf("takeover generation = %d, want 2", takeover.Record.AttemptGeneration)
	}
	takeover.Lease.Release()
}

func TestClientMutationStore_CommandPreparationsPersistAndClone(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	store, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	for _, id := range []string{"mutation-a", "mutation-b"} {
		reserved, err := store.Reserve(testClientMutationRequest(t, MethodQueue, id, appwire.TurnQueueParams{ClientMutationID: id}))
		if err != nil {
			t.Fatalf("reserve %s: %v", id, err)
		}
		reserved.Lease.Release()
	}
	if got := store.CommandPreparations("mutation-a"); got != nil {
		t.Fatalf("initial preparations = %#v, want nil", got)
	}
	if got := store.CommandPreparations("missing"); got != nil {
		t.Fatalf("missing owner preparations = %#v, want nil", got)
	}

	steps := []CommandPreparation{
		{Name: "first", State: "in_progress"},
		{Name: "second", State: "in_progress"},
		{Name: "third", State: "in_progress"},
		{Name: "direct", State: "completed", Body: "direct body"},
		{Name: "second", State: "uncertain"},
		{Name: "first", State: "completed", Body: "expanded first"},
		{Name: "second", State: "completed", Body: "expanded second"},
		{Name: "third", State: "uncertain"},
	}
	for _, prepared := range steps {
		if err := store.SaveCommandPreparation("mutation-a", prepared); err != nil {
			t.Fatalf("save %s/%s: %v", prepared.Name, prepared.State, err)
		}
	}
	want := []CommandPreparation{
		{Name: "first", State: "completed", Body: "expanded first"},
		{Name: "second", State: "completed", Body: "expanded second"},
		{Name: "third", State: "uncertain"},
		{Name: "direct", State: "completed", Body: "direct body"},
	}
	got := store.CommandPreparations("mutation-a")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("preparations = %#v, want %#v", got, want)
	}
	if other := store.CommandPreparations("mutation-b"); other != nil {
		t.Fatalf("other mutation preparations = %#v, want nil", other)
	}
	got[0].Name = "changed"
	got[0].State = "in_progress"
	got[0].Body = "changed"
	if again := store.CommandPreparations("mutation-a"); !reflect.DeepEqual(again, want) {
		t.Fatalf("caller mutation changed stored preparations: %#v, want %#v", again, want)
	}

	reloaded, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("reload mutation store: %v", err)
	}
	if durable := reloaded.CommandPreparations("mutation-a"); !reflect.DeepEqual(durable, want) {
		t.Fatalf("durable preparations = %#v, want %#v", durable, want)
	}
	if durable := reloaded.CommandPreparations("mutation-b"); durable != nil {
		t.Fatalf("durable other mutation preparations = %#v, want nil", durable)
	}
}

func TestClientMutationStore_CommandPreparationRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		mutationID string
		reserve    bool
		seed       []CommandPreparation
		attempt    CommandPreparation
		want       []CommandPreparation
	}{
		{
			name:       "missing durable owner",
			mutationID: "missing",
			attempt:    CommandPreparation{Name: "build", State: "in_progress"},
		},
		{
			name:       "in_progress row cannot be saved in progress again",
			mutationID: "mutation-a",
			reserve:    true,
			seed:       []CommandPreparation{{Name: "build", State: "in_progress"}},
			attempt:    CommandPreparation{Name: "build", State: "in_progress"},
			want:       []CommandPreparation{{Name: "build", State: "in_progress"}},
		},
		{
			name:       "completed row cannot be replaced",
			mutationID: "mutation-a",
			reserve:    true,
			seed: []CommandPreparation{
				{Name: "build", State: "in_progress"},
				{Name: "build", State: "completed", Body: "original"},
			},
			attempt: CommandPreparation{Name: "build", State: "completed", Body: "replacement"},
			want:    []CommandPreparation{{Name: "build", State: "completed", Body: "original"}},
		},
		{
			name:       "completed row cannot be reopened",
			mutationID: "mutation-a",
			reserve:    true,
			seed: []CommandPreparation{
				{Name: "build", State: "in_progress"},
				{Name: "build", State: "completed", Body: "original"},
			},
			attempt: CommandPreparation{Name: "build", State: "in_progress"},
			want:    []CommandPreparation{{Name: "build", State: "completed", Body: "original"}},
		},
		{
			name:       "uncertain row cannot be reopened",
			mutationID: "mutation-a",
			reserve:    true,
			seed: []CommandPreparation{
				{Name: "build", State: "in_progress"},
				{Name: "build", State: "uncertain"},
			},
			attempt: CommandPreparation{Name: "build", State: "in_progress"},
			want:    []CommandPreparation{{Name: "build", State: "uncertain"}},
		},
		{
			name:       "completed row cannot become uncertain",
			mutationID: "mutation-a",
			reserve:    true,
			seed: []CommandPreparation{
				{Name: "build", State: "in_progress"},
				{Name: "build", State: "completed", Body: "original"},
			},
			attempt: CommandPreparation{Name: "build", State: "uncertain"},
			want:    []CommandPreparation{{Name: "build", State: "completed", Body: "original"}},
		},
		{
			name:       "invalid new row leaves committed rows unchanged",
			mutationID: "mutation-a",
			reserve:    true,
			seed:       []CommandPreparation{{Name: "build", State: "in_progress"}},
			attempt:    CommandPreparation{Name: "other", State: "bogus"},
			want:       []CommandPreparation{{Name: "build", State: "in_progress"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fs := afero.NewMemMapFs()
			store, err := New(fs, "/state", "session-1", Faults{})
			if err != nil {
				t.Fatalf("new mutation store: %v", err)
			}
			if tt.reserve {
				reserved, err := store.Reserve(testClientMutationRequest(t, MethodQueue, tt.mutationID, appwire.TurnQueueParams{ClientMutationID: tt.mutationID}))
				if err != nil {
					t.Fatalf("reserve %s: %v", tt.mutationID, err)
				}
				reserved.Lease.Release()
			}
			for _, prepared := range tt.seed {
				if err := store.SaveCommandPreparation(tt.mutationID, prepared); err != nil {
					t.Fatalf("seed %s/%s: %v", prepared.Name, prepared.State, err)
				}
			}
			if err := store.SaveCommandPreparation(tt.mutationID, tt.attempt); err == nil {
				t.Fatal("conflicting preparation saved")
			}
			if got := store.CommandPreparations(tt.mutationID); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("preparations after refusal = %#v, want %#v", got, tt.want)
			}
			if _, ok := store.Snapshot().Journal[tt.mutationID]; ok != tt.reserve {
				t.Fatalf("journal entry presence = %v for %s, want %v", ok, tt.mutationID, tt.reserve)
			}
			reloaded, err := New(fs, "/state", "session-1", Faults{})
			if err != nil {
				t.Fatalf("reload mutation store: %v", err)
			}
			if got := reloaded.CommandPreparations(tt.mutationID); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("durable preparations after refusal = %#v, want %#v", got, tt.want)
			}
		})
	}
}
