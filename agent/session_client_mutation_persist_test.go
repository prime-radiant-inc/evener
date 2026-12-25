package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"syscall"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/llm"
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
	store, err := newClientMutationStoreFS(afero.NewMemMapFs(), "/state", "session-1", clientMutationFaults{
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
		mutated <- store.mutate(func(next *clientMutationSnapshot) error {
			next.ActiveTurnID = "turn-1"
			return nil
		})
	}()
	<-writing

	if got := store.snapshot().ActiveTurnID; got != "" {
		t.Fatalf("active turn during an uncommitted write = %q, want the last committed generation", got)
	}

	close(release)
	if err := <-mutated; err != nil {
		t.Fatalf("mutate: %v", err)
	}
	if got := store.snapshot().ActiveTurnID; got != "turn-1" {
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
	store, err := newClientMutationStoreFS(disk, dir, "session-1", clientMutationFaults{})
	if err != nil {
		t.Fatal(err)
	}
	for revision := range uint64(3) {
		if err := store.mutate(func(next *clientMutationSnapshot) error {
			next.QueueRevision = revision + 1
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for cut, after := range disk.AfterPowerLoss() {
			restored, err := newClientMutationStoreFS(after, dir, "session-1", clientMutationFaults{})
			if err != nil {
				t.Fatalf("%s, after save %d: %v", cut, revision+1, err)
			}
			if got := restored.snapshot().QueueRevision; got != revision+1 {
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
	for _, dir := range []string{"/state", "/state/" + clientMutationPersistSubdir} {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			disk, err := fault.NewPowerLossFs("/state")
			if err != nil {
				t.Fatal(err)
			}
			store, err := newClientMutationStoreFS(&refusedDirSyncFs{Fs: disk, dir: dir}, "/state", "session-1", clientMutationFaults{})
			if err != nil {
				t.Fatal(err)
			}
			for revision := range uint64(2) {
				if err := store.mutate(func(next *clientMutationSnapshot) error {
					next.QueueRevision = revision + 1
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			for cut, after := range disk.AfterPowerLoss() {
				restored, err := newClientMutationStoreFS(after, "/state", "session-1", clientMutationFaults{})
				if err != nil {
					t.Fatalf("%s: %v", cut, err)
				}
				if got := restored.snapshot().QueueRevision; got != 2 {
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
	store, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{
		AfterReservation: func() error { return injected },
	})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	request := testClientMutationRequest(t, "turn/start", "mutation-1", appwire.TurnStartParams{
		ClientMutationID: "mutation-1",
		Input:            []appwire.InputItem{{Type: "text", Text: "reserve atomically"}},
	})
	prepareCalls := 0
	preparedQueueIDs := []string{"queue-1", "queue-2"}
	prepare := func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		prepareCalls++
		snapshot.NextTurnSequence++
		record.StableTurnID = fmt.Sprintf("turn-%d", snapshot.NextTurnSequence)
		snapshot.NextQueueEntrySequence += uint64(len(preparedQueueIDs))
		record.StableQueueEntryIDs = preparedQueueIDs
		snapshot.BudgetReservations[record.ClientMutationID] = clientMutationBudgetReservation{
			TurnID: record.StableTurnID,
			Slots:  1,
		}
		return nil
	}

	if _, err := store.reservePrepared(request, prepare); !errors.Is(err, injected) {
		t.Fatalf("reserve error = %v, want %v", err, injected)
	}
	if prepareCalls != 1 {
		t.Fatalf("preparation calls after unseen reservation = %d, want 1", prepareCalls)
	}
	preparedQueueIDs[0] = "mutated-by-prepare-caller"
	if got := store.snapshot().Journal["mutation-1"].StableQueueEntryIDs; !reflect.DeepEqual(got, []string{"queue-1", "queue-2"}) {
		t.Fatalf("same-process stable queue IDs = %v, want isolated original IDs", got)
	}

	recovered, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{})
	if err != nil {
		t.Fatalf("reload post-reservation snapshot: %v", err)
	}
	durable := recovered.snapshot()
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
	if got := durable.BudgetReservations["mutation-1"]; got != (clientMutationBudgetReservation{TurnID: "turn-1", Slots: 1}) {
		t.Fatalf("durable budget reservation = %#v, want turn-1/1", got)
	}

	store.faults.AfterReservation = nil
	takeover, err := store.reservePrepared(request, prepare)
	if err != nil {
		t.Fatalf("same-process takeover: %v", err)
	}
	if prepareCalls != 1 {
		t.Fatalf("preparation calls after same-process takeover = %d, want 1", prepareCalls)
	}
	takeover.Lease.Release()

	restarted, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{})
	if err != nil {
		t.Fatalf("restart mutation store: %v", err)
	}
	owner, err := restarted.reservePrepared(request, prepare)
	if err != nil {
		t.Fatalf("restart takeover: %v", err)
	}
	joined, err := restarted.reservePrepared(request, prepare)
	if err != nil {
		t.Fatalf("active-owner join: %v", err)
	}
	if joined.Disposition != clientMutationDispositionJoined {
		t.Fatalf("active-owner disposition = %q, want joined", joined.Disposition)
	}
	if prepareCalls != 1 {
		t.Fatalf("preparation calls after restart takeover and join = %d, want 1", prepareCalls)
	}
	if err := restarted.update(owner.Lease, func(_ *clientMutationSnapshot, record *clientMutationRecord) error {
		record.OperationState = clientMutationOperationApplied
		record.Result = json.RawMessage(`{"turnId":"turn-1"}`)
		return nil
	}); err != nil {
		t.Fatalf("complete mutation: %v", err)
	}
	replay, err := restarted.reservePrepared(request, prepare)
	if err != nil {
		t.Fatalf("terminal replay: %v", err)
	}
	if replay.Disposition != clientMutationDispositionReplayed {
		t.Fatalf("terminal disposition = %q, want replayed", replay.Disposition)
	}
	if prepareCalls != 1 {
		t.Fatalf("preparation calls after terminal replay = %d, want 1", prepareCalls)
	}
}

func TestClientMutationPersist_FullSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	store, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	request := testClientMutationRequest(t, "turn/queue", "mutation-1", appwire.TurnQueueParams{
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
	request.Preconditions = clientMutationPreconditions{
		ExpectedQueueRevision: uint64Pointer(8),
	}

	reserved, err := store.reservePrepared(request, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		record.StableTurnID = "turn-7"
		record.StableQueueEntryIDs = []string{"queue-11", "queue-12"}
		snapshot.NextTurnSequence = 7
		snapshot.NextQueueEntrySequence = 13
		snapshot.BudgetReservations["mutation-1"] = clientMutationBudgetReservation{
			TurnID: "turn-7",
			Slots:  1,
		}
		return nil
	})
	if err != nil {
		t.Fatalf("reserve mutation: %v", err)
	}
	if err := store.update(reserved.Lease, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		snapshot.InputQueue = []clientMutationQueueEntry{{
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
		snapshot.InterruptFence = &clientMutationInterruptFence{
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
		record.OperationState = clientMutationOperationApplied
		record.ExecutionState = "queued"
		record.ProjectionState = appwire.MutationProjectionPending
		return nil
	}); err != nil {
		t.Fatalf("persist full effect snapshot: %v", err)
	}

	reloaded, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{})
	if err != nil {
		t.Fatalf("reload mutation store: %v", err)
	}
	got := reloaded.snapshot()
	want := store.snapshot()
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
	store, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{
		BeforeEffectSnapshotRename: func() error { return injected },
	})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	request := testClientMutationRequest(t, "turn/start", "mutation-1", appwire.TurnStartParams{
		ClientMutationID: "mutation-1",
		Input: []appwire.InputItem{{
			Type:      "image",
			MediaType: "image/png",
			Data:      []byte{9, 8, 7, 6},
		}},
	})

	reserved, err := store.reserve(request)
	if err != nil {
		t.Fatalf("reserve mutation: %v", err)
	}
	err = store.update(reserved.Lease, func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		record.OperationState = clientMutationOperationApplied
		record.Result = json.RawMessage(`{"turnId":"turn-1"}`)
		snapshot.QueueRevision = 99
		return nil
	})
	if !errors.Is(err, injected) {
		t.Fatalf("effect update error = %v, want %v", err, injected)
	}

	reloaded, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{})
	if err != nil {
		t.Fatalf("reload after failed effect: %v", err)
	}
	durable := reloaded.snapshot()
	record := durable.Journal["mutation-1"]
	if record.OperationState != clientMutationOperationInFlight {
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

	takeover, err := store.reserve(request)
	if err != nil {
		t.Fatalf("same-process takeover after failed effect: %v", err)
	}
	if takeover.Disposition != clientMutationDispositionReserved {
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
	first, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{})
	if err != nil {
		t.Fatalf("new first store: %v", err)
	}
	request := testClientMutationRequest(t, "turn/start", "mutation-1", appwire.TurnStartParams{
		ClientMutationID: "mutation-1",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume me"}},
	})
	reserved, err := first.reserve(request)
	if err != nil {
		t.Fatalf("reserve before restart: %v", err)
	}

	restarted, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{})
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	takeover, err := restarted.reserve(request)
	if err != nil {
		t.Fatalf("recover reservation: %v", err)
	}
	if takeover.Disposition != clientMutationDispositionReserved {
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
	store, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{
		AfterEffectSnapshotRename: func() error { return injected },
	})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	request := testClientMutationRequest(t, "turn/start", "mutation-1", appwire.TurnStartParams{ClientMutationID: "mutation-1"})
	reserved, err := store.reserve(request)
	if err != nil {
		t.Fatalf("reserve mutation: %v", err)
	}
	err = store.update(reserved.Lease, func(_ *clientMutationSnapshot, record *clientMutationRecord) error {
		record.OperationState = clientMutationOperationApplied
		return nil
	})
	if !errors.Is(err, injected) {
		t.Fatalf("effect update error = %v, want %v", err, injected)
	}
	if got := store.snapshot().Journal["mutation-1"].OperationState; got != clientMutationOperationApplied {
		t.Fatalf("in-memory state after successful rename = %q, want applied", got)
	}
	reloaded, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{})
	if err != nil {
		t.Fatalf("reload mutation store: %v", err)
	}
	if got := reloaded.snapshot().Journal["mutation-1"].OperationState; got != clientMutationOperationApplied {
		t.Fatalf("durable state after successful rename = %q, want applied", got)
	}
}

func TestClientMutationPersist_RejectsIncompleteSnapshot(t *testing.T) {
	t.Parallel()
	request := testClientMutationRequest(t, "turn/start", "mutation-1", appwire.TurnStartParams{
		ClientMutationID: "mutation-1",
	})
	valid := newEmptyClientMutationSnapshot("session-1")
	valid.Journal["mutation-1"] = clientMutationRecord{
		ClientMutationID:  request.ClientMutationID,
		Method:            request.Method,
		Payload:           request.Payload,
		PayloadHash:       request.PayloadHash,
		OperationState:    clientMutationOperationInFlight,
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
			path := clientMutationFilePath("/state", "session-1")
			if err := fs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatalf("create fixture dir: %v", err)
			}
			if err := afero.WriteFile(fs, path, data, 0o644); err != nil {
				t.Fatalf("write invalid fixture: %v", err)
			}
			if _, err := newClientMutationStoreFS(fs, "/state", "session-1", clientMutationFaults{}); err == nil {
				t.Fatal("loaded an incomplete client mutation snapshot")
			}
		})
	}
}

func TestNewSessionMutationSnapshotUsesSnakeCaseStorageKeys(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newQueuePersistTestSession(t, stateDir)
	defer sess.Close()

	const mutationID = "fresh-session-mutation"
	_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: mutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. persist me"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	const queuedMutationID = "fresh-session-queue"
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		Ref:              sess.ID(),
		ClientMutationID: queuedMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "queue me"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	const rejectedMutationID = "fresh-session-rejection"
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: rejectedMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. reject me"}},
	}); err == nil {
		t.Fatal("a reply behind a waiting reply was accepted")
	}
	if err := sess.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		pending := snapshot.PendingExecutions[mutationID]
		pending.QueueEntryIDs = []string{"queue-1"}
		snapshot.PendingExecutions[mutationID] = pending
		return nil
	}); err != nil {
		t.Fatalf("add pending queue identity: %v", err)
	}

	data, err := os.ReadFile(clientMutationFilePath(stateDir, sess.ID()))
	if err != nil {
		t.Fatalf("read fresh session mutation snapshot: %v", err)
	}
	var snapshot map[string]any
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatalf("decode fresh session mutation snapshot: %v", err)
	}
	assertSnakeCaseStorageKeys(t, "snapshot", snapshot)
	pendingExecutions, ok := snapshot["pending_executions"].(map[string]any)
	if !ok {
		t.Fatalf("pending_executions = %#v, want object", snapshot["pending_executions"])
	}
	pending, ok := pendingExecutions[mutationID].(map[string]any)
	if !ok {
		t.Fatalf("pending execution %q = %#v, want object", mutationID, pendingExecutions[mutationID])
	}
	assertSnakeCaseStorageKeys(t, "pending execution", pending)
	journal, ok := snapshot["journal"].(map[string]any)
	if !ok {
		t.Fatalf("journal = %#v, want object", snapshot["journal"])
	}
	for mutationID, raw := range journal {
		record, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("journal record %q = %#v, want object", mutationID, raw)
		}
		assertSnakeCaseStorageKeys(t, "journal record", record)
		if preconditions, present := record["preconditions"]; present {
			object, ok := preconditions.(map[string]any)
			if !ok {
				t.Fatalf("journal preconditions %q = %#v, want object", mutationID, preconditions)
			}
			assertSnakeCaseStorageKeys(t, "journal preconditions", object)
		}
	}
	rejected, ok := journal[rejectedMutationID].(map[string]any)
	if !ok {
		t.Fatalf("journal rejection %q = %#v, want object", rejectedMutationID, journal[rejectedMutationID])
	}
	rejection, ok := rejected["rejection"].(map[string]any)
	if !ok {
		t.Fatalf("rejection = %#v, want object", rejected["rejection"])
	}
	assertSnakeCaseStorageKeys(t, "rejection", rejection)
	rejectionData, ok := rejection["data"].(map[string]any)
	if !ok {
		t.Fatalf("rejection data = %#v, want object", rejection["data"])
	}
	assertSnakeCaseStorageKeys(t, "rejection data", rejectionData)
	inputQueue, ok := snapshot["input_queue"].([]any)
	if !ok || len(inputQueue) != 1 {
		t.Fatalf("input_queue = %#v, want one entry", snapshot["input_queue"])
	}
	queueEntry, ok := inputQueue[0].(map[string]any)
	if !ok {
		t.Fatalf("input_queue entry = %#v, want object", inputQueue[0])
	}
	assertSnakeCaseStorageKeys(t, "input queue entry", queueEntry)
	budgetReservations, ok := snapshot["budget_reservations"].(map[string]any)
	if !ok {
		t.Fatalf("budget_reservations = %#v, want object", snapshot["budget_reservations"])
	}
	for mutationID, raw := range budgetReservations {
		reservation, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("budget reservation %q = %#v, want object", mutationID, raw)
		}
		assertSnakeCaseStorageKeys(t, "budget reservation", reservation)
	}
}

func assertSnakeCaseStorageKeys(t *testing.T, scope string, object map[string]any) {
	t.Helper()
	for key := range object {
		for _, char := range key {
			if char != '_' && (char < 'a' || char > 'z') && (char < '0' || char > '9') {
				t.Errorf("%s emitted non-snake-case key %q", scope, key)
				break
			}
		}
	}
}

func TestClientMutationPersist_RestoreRejectsMalformedSnapshot(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(stateDir),
		SessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sessionID := sess.ID()
	sess.Close()

	path := filepath.Join(stateDir, "mutations", sessionID+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"journal":`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(stateDir),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if restored != nil {
		restored.Close()
		t.Fatal("RestoreSessionFromMetaWithConfig returned a session for a malformed mutation snapshot")
	}
	if err == nil {
		t.Fatal("RestoreSessionFromMetaWithConfig accepted a malformed mutation snapshot")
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

// TestClientMutationFileJournalKeepsCanonicalPayloadOnly pins the durability
// contract for file attachments: the journal describes the bytes by hash and
// never stores them, an identical retry replays, a retry with different bytes
// is a conflict, and evener-doctor reads the same document.
func TestClientMutationFileJournalKeepsCanonicalPayloadOnly(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

	data := bytes.Repeat([]byte("a"), 1<<20)
	params := appwire.TurnStartParams{
		ClientMutationID: "cm-file-journal",
		Input: []appwire.InputItem{
			{Type: "text", Text: "summarize this"},
			{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: data, Metadata: map[string]string{"marker": "1"}},
		},
	}
	if _, err := s.AcceptClientMutationStart(params); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}

	raw, err := os.ReadFile(clientMutationFilePath(s.stateDir, s.ID()))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if len(raw) > 10*1024 {
		t.Fatalf("journal is %d bytes for a 1 MiB upload; file bytes leaked into the durable record", len(raw))
	}
	snapshot, err := decodeClientMutationSnapshot(raw, s.ID())
	if err != nil {
		t.Fatalf("journal does not decode/hash-verify: %v", err)
	}
	record := snapshot.Journal["cm-file-journal"]
	if len(record.Files) != 1 {
		t.Fatalf("journal record carries %d files, want 1", len(record.Files))
	}
	if record.Files[0].SHA != sha256Hex(data) || record.Files[0].Size != int64(len(data)) {
		t.Fatalf("recorded file = sha %q size %d, want sha %q size %d", record.Files[0].SHA, record.Files[0].Size, sha256Hex(data), len(data))
	}
	if info, err := os.Stat(record.Files[0].Path); err != nil || info.Size() != int64(len(data)) {
		t.Fatalf("recorded path %q: info=%v err=%v", record.Files[0].Path, info, err)
	}
	var payload struct {
		CanonicalFiles []clientMutationCanonicalFile `json:"canonical_files"`
		Input          []appwire.InputItem           `json:"input"`
	}
	if err := json.Unmarshal(record.Payload, &payload); err != nil {
		t.Fatalf("decode canonical payload: %v", err)
	}
	if len(payload.CanonicalFiles) != 1 || payload.CanonicalFiles[0].SHA != sha256Hex(data) {
		t.Fatalf("payload canonical_files = %+v", payload.CanonicalFiles)
	}
	if len(payload.Input) != 2 || payload.Input[1].Type != "file" || len(payload.Input[1].Data) != 0 {
		t.Fatalf("payload file item still carries bytes: %+v", payload.Input)
	}

	replayed, err := s.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("identical retry: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("identical retry disposition = %q, want replayed", replayed.Receipt.Disposition)
	}

	conflict := params
	conflict.Input = slices.Clone(params.Input)
	conflict.Input[1].Data = bytes.Repeat([]byte("b"), 1<<20)
	if _, err := s.AcceptClientMutationStart(conflict); !errors.Is(err, errClientMutationMismatch) {
		t.Fatalf("different bytes under the same clientMutationId: err = %v, want errClientMutationMismatch", err)
	}

	if _, err := doctor.Mutations(s.stateDir, s.ID()); err != nil {
		t.Fatalf("evener-doctor cannot read the journal with files: %v", err)
	}
}
