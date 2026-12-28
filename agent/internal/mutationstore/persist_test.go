package mutationstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/fuzz/fault"
)

// TestClientMutationSnapshotAnswersDuringAnotherMutationsDurableWrite pins
// that reading the committed generation is independent of this store's own
// durable write. The daemon reaches this read from thread/read's snapshot
// callback, which runs under the AppWire projection gate: a read that queued
// behind an unrelated mutation's fsync would hold that gate for the length of
// a disk write, stalling RecordAppEvent -- the whole session event bridge --
// along with every hydration release and every other connection's capture.
//
// A regression deadlocks rather than failing an assertion: the parked writer
// holds the serializer this read would have wanted.
func TestClientMutationSnapshotAnswersDuringAnotherMutationsDurableWrite(t *testing.T) {
	t.Parallel()
	writing := make(chan struct{})
	release := make(chan struct{})
	store, err := New(afero.NewMemMapFs(), "/state", "session-1", Faults{
		BeforeEffectSnapshotRename: func() error {
			close(writing)
			<-release
			return nil
		},
	})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}

	mutated := make(chan error, 1)
	go func() {
		mutated <- store.Mutate(func(next *Snapshot) error {
			next.ActiveTurnID = "turn-1"
			return nil
		})
	}()
	<-writing

	if got := store.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("active turn during an uncommitted write = %q, want the last committed generation", got)
	}

	close(release)
	if err := <-mutated; err != nil {
		t.Fatalf("mutate: %v", err)
	}
	if got := store.Snapshot().ActiveTurnID; got != "turn-1" {
		t.Fatalf("active turn after commit = %q, want turn-1", got)
	}
}

func TestAcceptedClientMutationsOutliveAPowerCut(t *testing.T) {
	// The project is new: only the state root was there before.
	const dir = "/state/projects/one"
	disk, err := fault.NewPowerLossFs("/state")
	if err != nil {
		t.Fatal(err)
	}
	store, err := New(disk, dir, "session-1", Faults{})
	if err != nil {
		t.Fatal(err)
	}
	for revision := range uint64(3) {
		if err := store.Mutate(func(next *Snapshot) error {
			next.QueueRevision = revision + 1
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for cut, after := range disk.AfterPowerLoss() {
			restored, err := New(after, dir, "session-1", Faults{})
			if err != nil {
				t.Fatalf("%s, after save %d: %v", cut, revision+1, err)
			}
			if got := restored.Snapshot().QueueRevision; got != revision+1 {
				t.Fatalf("%s: the store holds revision %d, want %d", cut, got, revision+1)
			}
		}
	}
}

// refusedDirSyncFs refuses the first sync of the directory dir.
type refusedDirSyncFs struct {
	afero.Fs
	dir     string
	refused bool
}

type refusedSyncDir struct{ afero.File }

func (refusedSyncDir) Sync() error { return syscall.EIO }

func (f *refusedDirSyncFs) Open(name string) (afero.File, error) {
	file, err := f.Fs.Open(name)
	if err != nil || f.refused || filepath.Clean(name) != f.dir {
		return file, err
	}
	f.refused = true
	return refusedSyncDir{File: file}, nil
}

// A mutation stands although the disk refused to sync a directory above it, and
// the next one confirms what that sync left open.
func TestNextClientMutationConfirmsARefusedDirectorySync(t *testing.T) {
	for _, dir := range []string{"/state", "/state/" + persistSubdir} {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			disk, err := fault.NewPowerLossFs("/state")
			if err != nil {
				t.Fatal(err)
			}
			store, err := New(&refusedDirSyncFs{Fs: disk, dir: dir}, "/state", "session-1", Faults{})
			if err != nil {
				t.Fatal(err)
			}
			for revision := range uint64(2) {
				if err := store.Mutate(func(next *Snapshot) error {
					next.QueueRevision = revision + 1
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			for cut, after := range disk.AfterPowerLoss() {
				restored, err := New(after, "/state", "session-1", Faults{})
				if err != nil {
					t.Fatalf("%s: %v", cut, err)
				}
				if got := restored.Snapshot().QueueRevision; got != 2 {
					t.Fatalf("%s: the store holds revision %d, want 2", cut, got)
				}
			}
		})
	}
}

func TestClientMutationPersist_UnseenPreparationIsAtomicAndRunsOnce(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	injected := errors.New("after reservation")
	store, err := New(fs, "/state", "session-1", Faults{
		AfterReservation: func() error { return injected },
	})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	request := testClientMutationRequest(t, MethodStart, "mutation-1", appwire.TurnStartParams{
		ClientMutationID: "mutation-1",
		Input:            []appwire.InputItem{{Type: "text", Text: "reserve atomically"}},
	})
	prepareCalls := 0
	preparedQueueIDs := []string{"queue-1", "queue-2"}
	prepare := func(snapshot *Snapshot, record *Record) error {
		prepareCalls++
		snapshot.NextTurnSequence++
		record.StableTurnID = fmt.Sprintf("turn-%d", snapshot.NextTurnSequence)
		snapshot.NextQueueEntrySequence += uint64(len(preparedQueueIDs))
		record.StableQueueEntryIDs = preparedQueueIDs
		snapshot.BudgetReservations[record.ClientMutationID] = BudgetReservation{
			TurnID: record.StableTurnID,
			Slots:  1,
		}
		return nil
	}

	if _, err := store.ReservePrepared(request, prepare); !errors.Is(err, injected) {
		t.Fatalf("reserve error = %v, want %v", err, injected)
	}
	if prepareCalls != 1 {
		t.Fatalf("preparation calls after unseen reservation = %d, want 1", prepareCalls)
	}
	preparedQueueIDs[0] = "mutated-by-prepare-caller"
	if got := store.Snapshot().Journal["mutation-1"].StableQueueEntryIDs; !reflect.DeepEqual(got, []string{"queue-1", "queue-2"}) {
		t.Fatalf("same-process stable queue IDs = %v, want isolated original IDs", got)
	}

	recovered, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("reload post-reservation snapshot: %v", err)
	}
	durable := recovered.Snapshot()
	record := durable.Journal["mutation-1"]
	if record.StableTurnID != "turn-1" {
		t.Fatalf("durable stable turn ID = %q, want turn-1", record.StableTurnID)
	}
	if !reflect.DeepEqual(record.StableQueueEntryIDs, []string{"queue-1", "queue-2"}) {
		t.Fatalf("durable stable queue IDs = %v, want [queue-1 queue-2]", record.StableQueueEntryIDs)
	}
	if durable.NextTurnSequence != 1 || durable.NextQueueEntrySequence != 2 {
		t.Fatalf(
			"durable sequences = turn:%d queue:%d, want turn:1 queue:2",
			durable.NextTurnSequence,
			durable.NextQueueEntrySequence,
		)
	}
	if got := durable.BudgetReservations["mutation-1"]; got != (BudgetReservation{TurnID: "turn-1", Slots: 1}) {
		t.Fatalf("durable budget reservation = %#v, want turn-1/1", got)
	}

	store.Faults.AfterReservation = nil
	takeover, err := store.ReservePrepared(request, prepare)
	if err != nil {
		t.Fatalf("same-process takeover: %v", err)
	}
	if prepareCalls != 1 {
		t.Fatalf("preparation calls after same-process takeover = %d, want 1", prepareCalls)
	}
	takeover.Lease.Release()

	restarted, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("restart mutation store: %v", err)
	}
	owner, err := restarted.ReservePrepared(request, prepare)
	if err != nil {
		t.Fatalf("restart takeover: %v", err)
	}
	joined, err := restarted.ReservePrepared(request, prepare)
	if err != nil {
		t.Fatalf("active-owner join: %v", err)
	}
	if joined.Disposition != DispositionJoined {
		t.Fatalf("active-owner disposition = %q, want joined", joined.Disposition)
	}
	if prepareCalls != 1 {
		t.Fatalf("preparation calls after restart takeover and join = %d, want 1", prepareCalls)
	}
	if err := restarted.Update(owner.Lease, func(_ *Snapshot, record *Record) error {
		record.OperationState = OperationApplied
		record.Result = json.RawMessage(`{"turnId":"turn-1"}`)
		return nil
	}); err != nil {
		t.Fatalf("complete mutation: %v", err)
	}
	replay, err := restarted.ReservePrepared(request, prepare)
	if err != nil {
		t.Fatalf("terminal replay: %v", err)
	}
	if replay.Disposition != DispositionReplayed {
		t.Fatalf("terminal disposition = %q, want replayed", replay.Disposition)
	}
	if prepareCalls != 1 {
		t.Fatalf("preparation calls after terminal replay = %d, want 1", prepareCalls)
	}
}

func TestClientMutationPersist_FullSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	store, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	request := testClientMutationRequest(t, MethodQueue, "mutation-1", appwire.TurnQueueParams{
		Ref:              "thread-ref",
		ClientMutationID: "mutation-1",
		Input: []appwire.InputItem{
			{Type: "text", Text: "inspect this"},
			{
				Type:      "image",
				Name:      "evidence.png",
				MediaType: "image/png",
				Data:      []byte{0, 1, 2, 127, 128, 255},
				Metadata:  map[string]string{"origin": "clipboard"},
			},
		},
	})
	request.Preconditions = Preconditions{
		ExpectedQueueRevision: uint64Pointer(8),
	}

	reserved, err := store.ReservePrepared(request, func(snapshot *Snapshot, record *Record) error {
		record.StableTurnID = "turn-7"
		record.StableQueueEntryIDs = []string{"queue-11", "queue-12"}
		snapshot.NextTurnSequence = 7
		snapshot.NextQueueEntrySequence = 13
		snapshot.BudgetReservations["mutation-1"] = BudgetReservation{
			TurnID: "turn-7",
			Slots:  1,
		}
		return nil
	})
	if err != nil {
		t.Fatalf("reserve mutation: %v", err)
	}
	if err := store.Update(reserved.Lease, func(snapshot *Snapshot, record *Record) error {
		snapshot.InputQueue = []QueueEntry{{
			ID:               "queue-11",
			ClientMutationID: "mutation-1",
			Input: []appwire.InputItem{{
				Type:      "image",
				Name:      "evidence.png",
				MediaType: "image/png",
				Data:      []byte{0, 1, 2, 127, 128, 255},
				Metadata:  map[string]string{"origin": "clipboard"},
			}},
		}}
		snapshot.QueueRevision = 9
		snapshot.InterruptFence = &InterruptFence{
			ClientMutationID: "interrupt-1",
		}
		snapshot.PendingExecutions["mutation-1"] = appwire.PendingMutation{
			ClientMutationID: "mutation-1",
			Method:           "turn/queue",
			Input:            requestInput(t, record.Payload),
			ExecutionState:   "queued",
			QueueEntryIDs:    []string{"queue-11", "queue-12"},
			ProjectionState:  appwire.MutationProjectionPending,
		}
		record.OperationState = OperationApplied
		record.ExecutionState = "queued"
		record.ProjectionState = appwire.MutationProjectionPending
		return nil
	}); err != nil {
		t.Fatalf("persist full effect snapshot: %v", err)
	}

	reloaded, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("reload mutation store: %v", err)
	}
	got := reloaded.Snapshot()
	want := store.Snapshot()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-tripped snapshot mismatch\n got: %#v\nwant: %#v", got, want)
	}

	var payload appwire.TurnQueueParams
	if err := json.Unmarshal(got.Journal["mutation-1"].Payload, &payload); err != nil {
		t.Fatalf("decode canonical payload: %v", err)
	}
	if !reflect.DeepEqual(payload.Input, requestInput(t, got.Journal["mutation-1"].Payload)) {
		t.Fatalf("full payload input did not round trip: %#v", payload.Input)
	}
	if !reflect.DeepEqual(payload.Input[1].Data, []byte{0, 1, 2, 127, 128, 255}) {
		t.Fatalf("image bytes = %v, want exact original bytes", payload.Input[1].Data)
	}
}

func TestClientMutationPersist_FailedEffectWriteRetainsReservation(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	injected := errors.New("before effect rename")
	store, err := New(fs, "/state", "session-1", Faults{
		BeforeEffectSnapshotRename: func() error { return injected },
	})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	request := testClientMutationRequest(t, MethodStart, "mutation-1", appwire.TurnStartParams{
		ClientMutationID: "mutation-1",
		Input: []appwire.InputItem{{
			Type:      "image",
			MediaType: "image/png",
			Data:      []byte{9, 8, 7, 6},
		}},
	})

	reserved, err := store.Reserve(request)
	if err != nil {
		t.Fatalf("reserve mutation: %v", err)
	}
	err = store.Update(reserved.Lease, func(snapshot *Snapshot, record *Record) error {
		record.OperationState = OperationApplied
		record.Result = json.RawMessage(`{"turnId":"turn-1"}`)
		snapshot.QueueRevision = 99
		return nil
	})
	if !errors.Is(err, injected) {
		t.Fatalf("effect update error = %v, want %v", err, injected)
	}

	reloaded, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("reload after failed effect: %v", err)
	}
	durable := reloaded.Snapshot()
	record := durable.Journal["mutation-1"]
	if record.OperationState != OperationInFlight {
		t.Fatalf("durable state = %q, want inFlight reservation", record.OperationState)
	}
	if durable.QueueRevision != 0 {
		t.Fatalf("durable queue revision = %d, want pre-effect 0", durable.QueueRevision)
	}
	var payload appwire.TurnStartParams
	if err := json.Unmarshal(record.Payload, &payload); err != nil {
		t.Fatalf("decode retained payload: %v", err)
	}
	if !reflect.DeepEqual(payload.Input[0].Data, []byte{9, 8, 7, 6}) {
		t.Fatalf("retained payload bytes = %v, want complete input", payload.Input[0].Data)
	}

	takeover, err := store.Reserve(request)
	if err != nil {
		t.Fatalf("same-process takeover after failed effect: %v", err)
	}
	if takeover.Disposition != DispositionReserved {
		t.Fatalf("post-failure disposition = %q, want reserved takeover", takeover.Disposition)
	}
	if takeover.Record.AttemptGeneration != 2 {
		t.Fatalf("post-failure generation = %d, want 2", takeover.Record.AttemptGeneration)
	}
	takeover.Lease.Release()
}

func TestClientMutationPersist_RestartRecoversUnownedReservation(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	first, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("new first store: %v", err)
	}
	request := testClientMutationRequest(t, MethodStart, "mutation-1", appwire.TurnStartParams{
		ClientMutationID: "mutation-1",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume me"}},
	})
	reserved, err := first.Reserve(request)
	if err != nil {
		t.Fatalf("reserve before restart: %v", err)
	}

	restarted, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	takeover, err := restarted.Reserve(request)
	if err != nil {
		t.Fatalf("recover reservation: %v", err)
	}
	if takeover.Disposition != DispositionReserved {
		t.Fatalf("restart disposition = %q, want reserved takeover", takeover.Disposition)
	}
	if takeover.Record.AttemptGeneration != reserved.Record.AttemptGeneration+1 {
		t.Fatalf("restart generation = %d, want %d", takeover.Record.AttemptGeneration, reserved.Record.AttemptGeneration+1)
	}
	reserved.Lease.Release()
	takeover.Lease.Release()
}

func TestClientMutationPersist_AfterEffectRenamePublishesDurableClone(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	injected := errors.New("after effect rename")
	store, err := New(fs, "/state", "session-1", Faults{
		AfterEffectSnapshotRename: func() error { return injected },
	})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	request := testClientMutationRequest(t, MethodStart, "mutation-1", appwire.TurnStartParams{ClientMutationID: "mutation-1"})
	reserved, err := store.Reserve(request)
	if err != nil {
		t.Fatalf("reserve mutation: %v", err)
	}
	err = store.Update(reserved.Lease, func(_ *Snapshot, record *Record) error {
		record.OperationState = OperationApplied
		return nil
	})
	if !errors.Is(err, injected) {
		t.Fatalf("effect update error = %v, want %v", err, injected)
	}
	if got := store.Snapshot().Journal["mutation-1"].OperationState; got != OperationApplied {
		t.Fatalf("in-memory state after successful rename = %q, want applied", got)
	}
	reloaded, err := New(fs, "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("reload mutation store: %v", err)
	}
	if got := reloaded.Snapshot().Journal["mutation-1"].OperationState; got != OperationApplied {
		t.Fatalf("durable state after successful rename = %q, want applied", got)
	}
}

func TestClientMutationPersist_RejectsIncompleteSnapshot(t *testing.T) {
	t.Parallel()
	request := testClientMutationRequest(t, MethodStart, "mutation-1", appwire.TurnStartParams{
		ClientMutationID: "mutation-1",
	})
	valid := NewEmptySnapshot("session-1")
	valid.Journal["mutation-1"] = Record{
		ClientMutationID:  request.ClientMutationID,
		Method:            request.Method,
		Payload:           request.Payload,
		PayloadHash:       request.PayloadHash,
		OperationState:    OperationInFlight,
		ExecutionState:    "pending",
		ProjectionState:   appwire.MutationProjectionPending,
		AttemptGeneration: 1,
	}
	validJSON, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("marshal valid fixture: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{
			name:   "missing journal",
			mutate: func(snapshot map[string]any) { delete(snapshot, "journal") },
		},
		{
			name:   "null journal",
			mutate: func(snapshot map[string]any) { snapshot["journal"] = nil },
		},
		{
			name:   "missing budget reservations",
			mutate: func(snapshot map[string]any) { delete(snapshot, "budget_reservations") },
		},
		{
			name:   "null budget reservations",
			mutate: func(snapshot map[string]any) { snapshot["budget_reservations"] = nil },
		},
		{
			name:   "missing pending executions",
			mutate: func(snapshot map[string]any) { delete(snapshot, "pending_executions") },
		},
		{
			name:   "null pending executions",
			mutate: func(snapshot map[string]any) { snapshot["pending_executions"] = nil },
		},
		{
			name: "missing execution state",
			mutate: func(snapshot map[string]any) {
				record := snapshot["journal"].(map[string]any)["mutation-1"].(map[string]any)
				delete(record, "execution_state")
			},
		},
		{
			name: "missing projection state",
			mutate: func(snapshot map[string]any) {
				record := snapshot["journal"].(map[string]any)["mutation-1"].(map[string]any)
				delete(record, "projection_state")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fixture map[string]any
			if err := json.Unmarshal(validJSON, &fixture); err != nil {
				t.Fatalf("decode valid fixture: %v", err)
			}
			tt.mutate(fixture)
			data, err := json.Marshal(fixture)
			if err != nil {
				t.Fatalf("marshal invalid fixture: %v", err)
			}

			fs := afero.NewMemMapFs()
			path := FilePath("/state", "session-1")
			if err := fs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatalf("create fixture dir: %v", err)
			}
			if err := afero.WriteFile(fs, path, data, 0o644); err != nil {
				t.Fatalf("write invalid fixture: %v", err)
			}
			if _, err := New(fs, "/state", "session-1", Faults{}); err == nil {
				t.Fatal("loaded an incomplete client mutation snapshot")
			}
		})
	}
}

//go:fix inline
func uint64Pointer(value uint64) *uint64 {
	return new(value)
}

func requestInput(t *testing.T, raw json.RawMessage) []appwire.InputItem {
	t.Helper()
	var params appwire.TurnQueueParams
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatalf("decode request input: %v", err)
	}
	return params.Input
}

func testClientMutationRequest(t *testing.T, method, id string, payload any) Request {
	t.Helper()
	request, err := NewRequest(method, id, payload)
	if err != nil {
		t.Fatalf("new mutation request: %v", err)
	}
	return request
}

func newTestClientMutationStore(t *testing.T, faults Faults) *Store {
	t.Helper()
	store, err := New(afero.NewMemMapFs(), "/state", "session-1", faults)
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	return store
}
