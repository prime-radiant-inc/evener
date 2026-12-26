package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func newMemHeadlessStoreForTest(t *testing.T) (*HeadlessClientMutationStore, afero.Fs, string) {
	t.Helper()
	fs := afero.NewMemMapFs()
	stateDir := "/state"
	store, err := newClientMutationStoreFS(fs, stateDir, headlessSessionID, clientMutationFaults{})
	if err != nil {
		t.Fatalf("newClientMutationStoreFS: %v", err)
	}
	return &HeadlessClientMutationStore{store: store}, fs, stateDir
}

// seedSettledForTest settles one real save, then copies its saved record under
// count more ids in a single write.
func seedSettledForTest(t *testing.T, store *HeadlessClientMutationStore, count int) []string {
	t.Helper()
	if _, err := store.SetHumanNote("seed", "the note"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	ids := make([]string, count)
	if err := store.store.mutate(func(snapshot *clientMutationSnapshot) error {
		record := snapshot.Journal["seed"]
		delete(snapshot.Journal, "seed")
		for i := range ids {
			ids[i] = fmt.Sprintf("save-%05d", i)
			record.ClientMutationID = ids[i]
			snapshot.Journal[ids[i]] = record
		}
		return nil
	}); err != nil {
		t.Fatalf("seed journal: %v", err)
	}
	return ids
}

// rewriteJournalForTest edits the saved records and reopens the store, the way
// a daemon restarted later finds them.
func rewriteJournalForTest(t *testing.T, fs afero.Fs, stateDir string, edit func(*clientMutationRecord)) *HeadlessClientMutationStore {
	t.Helper()
	snapshot, err := loadClientMutationSnapshotFS(fs, stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	for id, record := range snapshot.Journal {
		edit(&record)
		snapshot.Journal[id] = record
	}
	if _, err := saveClientMutationSnapshotFS(fs, stateDir, headlessSessionID, snapshot, clientMutationWriteEffect, clientMutationFaults{}); err != nil {
		t.Fatalf("save snapshot: %v", err)
	}
	store, err := newClientMutationStoreFS(fs, stateDir, headlessSessionID, clientMutationFaults{})
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	return &HeadlessClientMutationStore{store: store}
}

func countRetained(store *HeadlessClientMutationStore, ids []string) int {
	return len(store.MutationStatus(ids))
}

// Every settled receipt is kept for the life of the session so late outbox
// retries never duplicate work and absence from the journal always proves a
// request never arrived, without writing settled_at fields that older binaries
// would reject.
func TestClientMutationJournalKeepsAllSettledReceiptsWithoutWritingSettledAt(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)

	if _, err := store.SetHumanNote("live", "the note"); err != nil {
		t.Fatalf("first SetHumanNote: %v", err)
	}
	ids := seedSettledForTest(t, store, 1050)
	if _, err := store.SetHumanNote("fresh", "the note"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}

	if got := countRetained(store, ids); got != len(ids) {
		t.Fatalf("%d of %d settled records retained, want all", got, len(ids))
	}
	raw, err := afero.ReadFile(fs, clientMutationFilePath(stateDir, headlessSessionID))
	if err != nil {
		t.Fatalf("read raw journal: %v", err)
	}
	if bytes.Contains(raw, []byte(`"settled_at"`)) {
		t.Fatal("persisted journal wrote settled_at, breaking older DisallowUnknownFields readers")
	}

	replay, err := store.SetHumanNote(ids[0], "the note")
	if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retry of earliest settled mutation = %+v, %v, want its receipt replayed", replay.Receipt, err)
	}
}

// Snapshots written while settlement timestamps were persisted still decode
// strictly without rewriting settled_at, while unexpected fields stay rejected.
func TestClientMutationSnapshotReadsSettledAtAndStillRejectsUnknownFields(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)
	if _, err := store.SetHumanNote("first", "the note"); err != nil {
		t.Fatalf("first SetHumanNote: %v", err)
	}
	if _, err := store.SetHumanNote("settled", "the note"); err != nil {
		t.Fatalf("settled SetHumanNote: %v", err)
	}

	path := clientMutationFilePath(stateDir, headlessSessionID)
	raw, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal raw journal: %v", err)
	}
	journal := doc["journal"].(map[string]any)
	settledRec := journal["settled"].(map[string]any)
	settledRec["settled_at"] = "2026-12-25T01:19:37Z"
	mutated, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal mutated journal: %v", err)
	}
	if err := afero.WriteFile(fs, path, mutated, 0o600); err != nil {
		t.Fatalf("write mutated journal: %v", err)
	}

	reopened, err := newClientMutationStoreFS(fs, stateDir, headlessSessionID, clientMutationFaults{})
	if err != nil {
		t.Fatalf("reopen store with settled_at failed: %v", err)
	}
	reopenedHeadless := &HeadlessClientMutationStore{store: reopened}
	if _, err := reopenedHeadless.SetHumanNote("next", "updated"); err != nil {
		t.Fatalf("fresh SetHumanNote after reopening journal with settled_at: %v", err)
	}
	rewritten, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read rewritten journal: %v", err)
	}
	if bytes.Contains(rewritten, []byte(`"settled_at"`)) {
		t.Fatal("rewritten journal still contains settled_at after committing a fresh mutation")
	}
	replay, err := reopenedHeadless.SetHumanNote("settled", "the note")
	if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retry after rewriting legacy journal = %+v, %v, want replayed", replay.Receipt, err)
	}

	settledRec["future_record_field"] = true
	withUnknown, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal unknown-field journal: %v", err)
	}
	if err := afero.WriteFile(fs, path, withUnknown, 0o600); err != nil {
		t.Fatalf("write unknown-field journal: %v", err)
	}
	if _, err := loadClientMutationSnapshotFS(fs, stateDir, headlessSessionID); err == nil {
		t.Fatal("strict decoder accepted unknown record field")
	}
}

// A mutation refused while it is being prepared settles in its first write, so
// that write compacts its payload and prepared command output too.
func TestClientMutationJournalRetainsOnMutationsRefusedWhilePreparing(t *testing.T) {
	t.Parallel()
	store, _, _ := newMemHeadlessStoreForTest(t)
	reject := func(_ *clientMutationSnapshot, record *clientMutationRecord) error {
		record.CommandPreparations = []selectedCommandPreparation{{Name: "review", State: "completed", Body: "prepared"}}
		record.OperationState = clientMutationOperationRejected
		record.Rejection = &clientMutationRejection{Code: 1, Message: "refused"}
		return nil
	}
	for name, run := range map[string]func(clientMutationRequest) error{
		"atomic": func(request clientMutationRequest) error {
			_, err := store.store.executeAtomic(request, reject, nil)
			return err
		},
		"reserve": func(request clientMutationRequest) error {
			_, err := store.store.reservePrepared(request, reject)
			return err
		},
	} {
		payload := []byte(`{"text":"hello"}`)
		sum := sha256.Sum256(payload)
		if err := run(clientMutationRequest{ClientMutationID: name, Method: clientMutationMethodStart, Payload: payload, PayloadHash: hex.EncodeToString(sum[:])}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		record, ok := store.store.committed().Journal[name]
		if !ok || len(record.Payload) != 0 || len(record.CommandPreparations) != 0 {
			t.Errorf("%s: refused record = %+v, want it settled without its payload or prepared commands", name, record)
		}
	}
}

// A settled record no longer carries the request payload: nothing reads it
// once the mutation settled, and a retry is still recognised by its hash.
func TestClientMutationJournalDropsPayloadOnceSettled(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)
	note := strings.Repeat("a long shared note line\n", 2000)
	if _, err := store.SetHumanNote("first", note); err != nil {
		t.Fatalf("first SetHumanNote: %v", err)
	}
	if _, err := store.SetHumanNote("again", note); err != nil {
		t.Fatalf("repeat SetHumanNote: %v", err)
	}

	snapshot, err := loadClientMutationSnapshotFS(fs, stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if record := snapshot.Journal["again"]; len(record.Payload) != 0 || record.PayloadHash == "" {
		t.Fatalf("settled record payload=%d bytes hash=%q, want payload dropped and hash kept", len(record.Payload), record.PayloadHash)
	}
	if record := snapshot.Journal["first"]; len(record.Payload) == 0 {
		t.Fatal("record pending steering still names lost its payload")
	}
	if _, err := store.SetHumanNote("again", "a different note"); err == nil {
		t.Fatal("reusing a settled id with a different payload was accepted")
	}
}

// A client that lost the reply to a queue cancellation recovers the user's
// words by retrying it, even after the cancellation settled and the daemon
// restarted.
func TestClientMutationJournalReplaysCanceledTextOnceSettled(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)
	text := strings.Repeat("words the user typed\n", 2000)
	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID:   "queued",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput(text),
	}, schema.SessionActor{Kind: "human"}); err != nil {
		t.Fatalf("AcceptTurnQueue: %v", err)
	}
	queue, _ := store.QueueProjection()
	cancel := appwire.TurnCancelQueuedParams{
		ClientMutationID:   "cancel",
		ExpectedInstanceID: headlessSessionID,
		ExpectedEntryID:    queue.IDs[0],
	}
	if _, err := store.AcceptTurnCancelQueued(cancel); err != nil {
		t.Fatalf("AcceptTurnCancelQueued: %v", err)
	}
	if _, err := store.SetHumanNote("later", "a later write"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ok := store.store.committed().Journal["cancel"]; !ok {
		t.Fatal("cancel record missing from journal")
	}

	store = rewriteJournalForTest(t, fs, stateDir, func(*clientMutationRecord) {})
	replay, err := store.AcceptTurnCancelQueued(cancel)
	if err != nil {
		t.Fatalf("retry AcceptTurnCancelQueued: %v", err)
	}
	if replay.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.RemovedText != text {
		t.Fatalf("retry disposition=%q with %d bytes of text, want a replay carrying all %d", replay.Receipt.Disposition, len(replay.RemovedText), len(text))
	}
}

// Session mutations accept caller-chosen mutation IDs beyond 128 bytes without
// imposing an arbitrary length cap.
func TestClientMutationJournalAcceptsLongClientMutationIDs(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)
	longID := strings.Repeat("m", 256)
	if _, err := store.SetHumanNote(longID, "note"); err != nil {
		t.Fatalf("256-byte id refused: %v", err)
	}
	replay, err := store.SetHumanNote(longID, "note")
	if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("256-byte id replay = %+v, %v, want replayed", replay.Receipt, err)
	}
	snapshot, err := loadClientMutationSnapshotFS(fs, stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if _, ok := snapshot.Journal[longID]; !ok {
		t.Fatal("256-byte id missing from persisted journal")
	}
}

// Readers that need the active turn, the pending work, the queue or the
// published provenance cost the same however much settled history the journal
// holds.
//
// Not parallel: testing.AllocsPerRun counts every allocation in the process.
func TestClientMutationReadersDoNotCopySettledHistory(t *testing.T) {
	const settled, budget = 2000, 200
	store, _, _ := newMemHeadlessStoreForTest(t)
	seedSettledForTest(t, store, settled)
	s := &Session{id: headlessSessionID, clientMutations: store.store}
	s.ConversationProvenance()

	for name, read := range map[string]func(){
		"active turn owner":     func() { s.activeTurnOwner() },
		"running turn name":     func() { s.runningTurnNameHasOwner() },
		"pending turns":         func() { s.turnsPendingWork() },
		"claimed queue entries": func() { s.claimedQueuedRecordedInTranscript() },
		"recovered start":       func() { s.recoveredStartTurnID() },
		"queue projection":      func() { s.ClientMutationProjectionSnapshot() },
		"headless projection":   func() { store.QueueProjectionSnapshot() },
		"steering reflection":   func() { s.reflectDurableClientSteering() },
		"unchanged provenance":  func() { s.ConversationProvenance() },
	} {
		if allocs := testing.AllocsPerRun(5, read); allocs > budget {
			t.Errorf("%s allocates %v times over %d settled records, budget %d", name, allocs, settled, budget)
		}
	}
}
