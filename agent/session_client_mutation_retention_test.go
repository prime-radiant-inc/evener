package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/afero"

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

// A long-lived session keeps sending: the journal keeps the newest settled
// records and every record live work still names, so a recent retry is still
// answered from the journal while the file stays bounded however many
// mutations the session has seen.
func TestClientMutationJournalKeepsNewestSettledRecordsAndLiveWork(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)

	// The first save changes the note, so its steering stays pending: live
	// work that retention must keep however old it gets.
	if _, err := store.SetHumanNote("live", "the note"); err != nil {
		t.Fatalf("first SetHumanNote: %v", err)
	}
	// Every later save repeats the note, so each settles at once.
	const extra = 25
	total := clientMutationJournalRetention + extra
	ids := make([]string, 0, total)
	for i := range total {
		id := fmt.Sprintf("save-%04d", i)
		ids = append(ids, id)
		if _, err := store.SetHumanNote(id, "the note"); err != nil {
			t.Fatalf("SetHumanNote %s: %v", id, err)
		}
	}

	snapshot, err := loadClientMutationSnapshotFS(fs, stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if got, want := len(snapshot.Journal), clientMutationJournalRetention+1; got != want {
		t.Fatalf("journal holds %d records after %d mutations, want %d", got, total+1, want)
	}
	if _, ok := snapshot.Journal["live"]; !ok {
		t.Fatal("retention dropped the record pending steering still names")
	}
	for _, id := range ids[:extra] {
		if _, ok := snapshot.Journal[id]; ok {
			t.Fatalf("oldest settled record %s survived retention", id)
		}
	}
	for _, id := range ids[extra:] {
		if _, ok := snapshot.Journal[id]; !ok {
			t.Fatalf("recent settled record %s was dropped", id)
		}
	}

	newest := ids[len(ids)-1]
	replay, err := store.SetHumanNote(newest, "the note")
	if err != nil {
		t.Fatalf("retry of newest mutation: %v", err)
	}
	if replay.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.Receipt.ClientMutationID != newest {
		t.Fatalf("retry of newest mutation = %+v, want its journaled receipt replayed", replay.Receipt)
	}
	if receipts := store.MutationStatus([]string{ids[0], newest}); len(receipts) != 1 || receipts[0].ClientMutationID != newest {
		t.Fatalf("status = %+v, want only the retained record answered", receipts)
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
