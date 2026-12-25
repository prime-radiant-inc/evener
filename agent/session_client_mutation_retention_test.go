package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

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
// count more ids in a single write, all settled at settledAt.
func seedSettledForTest(t *testing.T, store *HeadlessClientMutationStore, count int, settledAt time.Time) []string {
	t.Helper()
	if _, err := store.SetHumanNote("seed", "the note"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	ids := make([]string, count)
	if err := store.store.mutate(func(snapshot *clientMutationSnapshot) error {
		record := snapshot.Journal["seed"]
		delete(snapshot.Journal, "seed")
		record.SettledAt = settledAt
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

// A record is dropped only when it is both past the retention age and outside
// the newest retained count. Work still pending is kept at any age.
func TestClientMutationJournalDropsOnlyOldSettledRecordsBeyondTheNewest(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)

	// The first save changes the note, so its steering stays pending.
	if _, err := store.SetHumanNote("live", "the note"); err != nil {
		t.Fatalf("first SetHumanNote: %v", err)
	}
	const extra = 25
	old := seedSettledForTest(t, store, clientMutationJournalKeepNewest+extra, time.Now())
	if got := countRetained(store, old); got != len(old) {
		t.Fatalf("%d of %d recently settled records retained, want all", got, len(old))
	}

	// All but the first of the old records pass the retention age.
	recentlySettled := old[0]
	store = rewriteJournalForTest(t, fs, stateDir, func(record *clientMutationRecord) {
		if record.ClientMutationID == recentlySettled || record.SettledAt.IsZero() {
			return
		}
		record.SettledAt = record.SettledAt.Add(-clientMutationJournalKeepFor - time.Hour)
	})
	if _, err := store.SetHumanNote("fresh", "the note"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}

	snapshot, err := loadClientMutationSnapshotFS(fs, stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if got, want := len(snapshot.Journal), clientMutationJournalKeepNewest+1; got != want {
		t.Fatalf("journal holds %d records, want the newest settled ones and the live one (%d)", got, want)
	}
	for _, id := range []string{"live", recentlySettled, "fresh", old[len(old)-1]} {
		if _, ok := snapshot.Journal[id]; !ok {
			t.Errorf("record %s was dropped", id)
		}
	}
	if _, ok := snapshot.Journal[old[1]]; ok {
		t.Error("an old settled record beyond the newest survived")
	}

	replay, err := store.SetHumanNote(recentlySettled, "the note")
	if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retry of a retained mutation = %+v, %v, want its receipt replayed", replay.Receipt, err)
	}
	rerun, err := store.SetHumanNote(old[1], "the note")
	if err != nil || rerun.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("retry of a dropped mutation = %+v, %v, want it applied as a new one", rerun.Receipt, err)
	}
}

// Records journaled without a settlement time count as settled when first
// seen, so none is dropped for its unknown age.
func TestClientMutationJournalStampsUnstampedSettledRecordsWhenFirstSeen(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)
	if _, err := store.SetHumanNote("live", "the note"); err != nil {
		t.Fatalf("first SetHumanNote: %v", err)
	}
	ids := seedSettledForTest(t, store, clientMutationJournalKeepNewest+5, time.Now())
	store = rewriteJournalForTest(t, fs, stateDir, func(record *clientMutationRecord) { record.SettledAt = time.Time{} })
	before := time.Now().Add(-time.Second)
	if _, err := store.SetHumanNote("next", "the note"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}

	if got := countRetained(store, ids); got != len(ids) {
		t.Fatalf("%d of %d unstamped records retained, want all", got, len(ids))
	}
	snapshot, err := loadClientMutationSnapshotFS(fs, stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if got := snapshot.Journal[ids[0]].SettledAt; got.Before(before) {
		t.Fatalf("unstamped record settled at %v, want when it was first seen", got)
	}
	if got := snapshot.Journal["live"].SettledAt; !got.IsZero() {
		t.Fatalf("live record settled at %v, want no settlement time", got)
	}
}

// A mutation refused while it is being prepared settles in its first write, so
// that write applies retention too.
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
		if !ok || record.SettledAt.IsZero() || len(record.Payload) != 0 || len(record.CommandPreparations) != 0 {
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
	if record, ok := store.store.committed().Journal["cancel"]; !ok || record.SettledAt.IsZero() {
		t.Fatalf("cancel record = %+v, want it settled", record)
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

// Client mutation ids are bounded the same way the hub bounds them, so an
// oversized id is refused before anything is journaled.
func TestClientMutationJournalRefusesOversizedIDs(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)
	longest := strings.Repeat("m", 128)
	if _, err := store.SetHumanNote(longest, "note"); err != nil {
		t.Fatalf("128-byte id refused: %v", err)
	}
	if _, err := store.SetHumanNote(longest+"m", "note"); err == nil {
		t.Fatal("129-byte id accepted")
	}
	snapshot, err := loadClientMutationSnapshotFS(fs, stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if len(snapshot.Journal) != 1 {
		t.Fatalf("journal holds %d records, want only the accepted one", len(snapshot.Journal))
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
	seedSettledForTest(t, store, settled, time.Now())
	s := &Session{id: headlessSessionID, clientMutations: store.store}
	s.ConversationProvenance()

	for name, read := range map[string]func(){
		"active turn owner":    func() { s.activeTurnOwner() },
		"running turn name":    func() { s.runningTurnNameHasOwner() },
		"pending turns":        func() { s.turnsPendingWork() },
		"claimed input":        func() { s.claimedInputRecordedInTranscript() },
		"owed input":           func() { s.owesClientInput() },
		"recovered start":      func() { s.recoveredStartTurnID() },
		"queue projection":     func() { s.ClientMutationProjectionSnapshot() },
		"headless projection":  func() { store.QueueProjectionSnapshot() },
		"steering reflection":  func() { s.reflectDurableClientSteering() },
		"unchanged provenance": func() { s.ConversationProvenance() },
	} {
		if allocs := testing.AllocsPerRun(5, read); allocs > budget {
			t.Errorf("%s allocates %v times over %d settled records, budget %d", name, allocs, settled, budget)
		}
	}
}
