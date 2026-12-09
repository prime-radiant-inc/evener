package agent

import (
	"errors"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

const headlessSessionID = "02wMz5TxvEMoJEDTDGOTil"

func newHeadlessStoreForTest(t *testing.T, cfg HeadlessClientMutationConfig) (*HeadlessClientMutationStore, string) {
	t.Helper()
	stateDir := t.TempDir()
	store, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, cfg)
	if err != nil {
		t.Fatalf("NewHeadlessClientMutationStore: %v", err)
	}
	return store, stateDir
}

func loadHeadlessSnapshot(t *testing.T, stateDir string) clientMutationSnapshot {
	t.Helper()
	snapshot, err := loadClientMutationSnapshotFS(afero.NewOsFs(), stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load client mutation snapshot: %v", err)
	}
	return snapshot
}

// A human-note save on a headless store has no native steering loop to consume
// its notification, so the receipt is already reflected and the snapshot keeps
// no pending steering.
func TestHeadlessClientMutationNoteIsReflectedWithoutSteering(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})

	response, err := store.SetHumanNote("save", " sentinel ")
	if err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if response.Note != "sentinel" || response.Receipt.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("response = %+v, want a reflected canonical note", response)
	}
	if persisted.HumanNote != "sentinel" {
		t.Fatalf("persisted human note = %q, want %q", persisted.HumanNote, "sentinel")
	}

	snapshot := loadHeadlessSnapshot(t, stateDir)
	if len(snapshot.PendingExecutions) != 0 || len(snapshot.SteeringOrder) != 0 {
		t.Fatalf("headless note armed steering: pending=%+v order=%v", snapshot.PendingExecutions, snapshot.SteeringOrder)
	}
	record := snapshot.Journal["save"]
	if record.OperationState != clientMutationOperationApplied || record.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("journal record = %+v, want an applied reflected note", record)
	}

	receipts, err := ReadPersistedClientMutationStatus(stateDir, headlessSessionID, []string{"save"})
	if err != nil || len(receipts) != 1 || receipts[0].ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("persisted receipts = %+v, err=%v", receipts, err)
	}
}

// Saving the same canonical note again changes nothing to project, so the
// receipt is removed and still arms no steering.
func TestHeadlessClientMutationUnchangedNoteIsRemoved(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})

	first, err := store.SetHumanNote("save", "sentinel")
	if err != nil || first.Receipt.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("first save = %+v, err=%v, want reflected", first, err)
	}
	same, err := store.SetHumanNote("same", " sentinel ")
	if err != nil {
		t.Fatalf("unchanged save: %v", err)
	}
	if same.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("unchanged receipt = %+v, want removed", same.Receipt)
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	if len(snapshot.PendingExecutions) != 0 || len(snapshot.SteeringOrder) != 0 {
		t.Fatalf("unchanged save armed steering: pending=%+v order=%v", snapshot.PendingExecutions, snapshot.SteeringOrder)
	}
	if record := snapshot.Journal["same"]; record.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("unchanged journal record = %+v, want removed", record)
	}
}

// TestHeadlessClientMutationNoteReplayHealsSkippedPersist pins the crash-window
// recovery: the journal commits before the metadata write, so a crash between
// the two leaves the journal applied while the metadata never landed. The
// retry that replays the receipt re-runs the persisted effect, so the
// metadata catches up instead of the mutation stranding behind the receipt.
func TestHeadlessClientMutationNoteReplayHealsSkippedPersist(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})
	if _, err := store.SetHumanNote("window", "crash-window note"); err != nil {
		t.Fatalf("first SetHumanNote: %v", err)
	}
	// Simulate the crash window: the journal's applied record committed, but
	// the metadata write never landed.
	persisted = schema.SessionMeta{}

	if _, err := store.SetHumanNote("window", "crash-window note"); err != nil {
		t.Fatalf("replayed SetHumanNote: %v", err)
	}
	if persisted.HumanNote != "crash-window note" {
		t.Fatalf("persisted human note after replay = %q, want the replay to heal the skipped write", persisted.HumanNote)
	}
}

// TestHeadlessClientMutationNoteReplayKeepsNewerNote pins the replay heal's
// authority: a stale retry of an older note mutation after a newer one
// committed must not revert the newer note. The heal restores the journal's
// committed note — the latest — never the older record's own answer.
func TestHeadlessClientMutationNoteReplayKeepsNewerNote(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})
	if _, err := store.SetHumanNote("older", "first note"); err != nil {
		t.Fatalf("older SetHumanNote: %v", err)
	}
	if _, err := store.SetHumanNote("newer", "second note"); err != nil {
		t.Fatalf("newer SetHumanNote: %v", err)
	}

	if _, err := store.SetHumanNote("older", "first note"); err != nil {
		t.Fatalf("stale replay: %v", err)
	}
	if persisted.HumanNote != "second note" {
		t.Fatalf("persisted human note after stale replay = %q, want the newer committed note kept", persisted.HumanNote)
	}
}

// TestHeadlessClientMutationURLRemoveReplayKeepsReAddedEntry pins that a
// replayed urls/remove never re-runs its persisted effect: the journal holds
// no URL-list authority to distinguish a crash window from a later re-add of
// the same entry, so a blind re-run would destroy the re-added work.
func TestHeadlessClientMutationURLRemoveReplayKeepsReAddedEntry(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})
	persisted.SessionURLs = []schema.SessionURL{{ID: "u1", URL: "https://example.test/a"}}
	if _, err := store.RemoveSessionURL("urls-stale", "u1"); err != nil {
		t.Fatalf("first RemoveSessionURL: %v", err)
	}
	// The entry is back: a later add re-created what the removal took.
	persisted.SessionURLs = []schema.SessionURL{{ID: "u1", URL: "https://example.test/a"}}

	removed, err := store.RemoveSessionURL("urls-stale", "u1")
	if err != nil || !removed {
		t.Fatalf("replayed RemoveSessionURL = %t, %v, want the replayed removal receipt", removed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u1" {
		t.Fatalf("persisted urls after replay = %+v, want the re-added entry kept", persisted.SessionURLs)
	}
}

// The metadata projection is part of the mutation: when it cannot be written,
// the journal commit is rolled back so no reader sees an applied receipt the
// session metadata does not hold, and a retry still owns the mutation.
func TestHeadlessClientMutationPersistenceFailureRollsBack(t *testing.T) {
	t.Parallel()
	injected := errors.New("metadata save failed")
	fail := true
	var persisted schema.SessionMeta
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			if fail {
				return injected
			}
			mutate(&persisted)
			return nil
		},
	})

	if _, err := store.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("SetHumanNote accepted a metadata persistence failure")
	} else {
		var wire appwire.WireError
		if !errors.As(err, &wire) {
			t.Fatalf("SetHumanNote error = %v, want a structured mutation error", err)
		}
		info, ok := wire.Data.(appwire.ErrorData)
		if !ok || info.Cause != "persistenceUnavailable" {
			t.Fatalf("SetHumanNote error data = %+v, want persistenceUnavailable", wire.Data)
		}
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	if _, ok := snapshot.Journal["save"]; ok {
		t.Fatalf("persistence failure left a journal record: %+v", snapshot.Journal["save"])
	}
	if snapshot.HumanNote != nil {
		t.Fatalf("persistence failure left human note %q", *snapshot.HumanNote)
	}
	if persisted.HumanNote != "" {
		t.Fatalf("persistence failure wrote metadata note %q", persisted.HumanNote)
	}
	receipts, err := ReadPersistedClientMutationStatus(stateDir, headlessSessionID, []string{"save"})
	if err != nil || len(receipts) != 0 {
		t.Fatalf("receipts after rollback = %+v, err=%v, want none", receipts, err)
	}

	fail = false
	response, err := store.SetHumanNote("save", "sentinel")
	if err != nil || response.Receipt.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("retry after rollback = %+v, err=%v, want reflected", response, err)
	}
	if persisted.HumanNote != "sentinel" {
		t.Fatalf("retry persisted %q, want sentinel", persisted.HumanNote)
	}
}

// urls/remove journals a reflected receipt and projects the removal into
// metadata in the same commit; an unknown entry id is a typed refusal that
// journals nothing.
func TestHeadlessClientMutationURLRemoveIsReflectedWithoutSteering(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})
	urls := []schema.SessionURL{
		{ID: "u1", URL: "https://example.test/a"},
		{ID: "u2", URL: "https://example.test/b"},
	}
	persisted.SessionURLs = urls

	removed, err := store.RemoveSessionURL("urls-rm", "u1")
	if err != nil || !removed {
		t.Fatalf("RemoveSessionURL = %t, %v, want removed", removed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("persisted urls = %+v, want only u2", persisted.SessionURLs)
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	if len(snapshot.PendingExecutions) != 0 || len(snapshot.SteeringOrder) != 0 {
		t.Fatalf("urls removal armed steering: pending=%+v order=%v", snapshot.PendingExecutions, snapshot.SteeringOrder)
	}
	if record := snapshot.Journal["urls-rm"]; record.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("urls receipt = %+v, want reflected", record)
	}

	if _, err := store.RemoveSessionURL("urls-missing", "nope"); err == nil {
		t.Fatal("unknown URL id was accepted")
	} else {
		var wire appwire.WireError
		if !errors.As(err, &wire) {
			t.Fatalf("unknown URL id error = %v, want a structured wire error", err)
		}
		if wire.Code != appwire.CodeInvalidParams {
			t.Fatalf("unknown URL id error code = %d, want InvalidParams %d", wire.Code, appwire.CodeInvalidParams)
		}
	}
	snapshot = loadHeadlessSnapshot(t, stateDir)
	if _, ok := snapshot.Journal["urls-missing"]; ok {
		t.Fatalf("unknown URL id left a journal record: %+v", snapshot.Journal["urls-missing"])
	}
}

// A urls/remove retry after a successful removal replays the journaled
// success the way the native daemon's TestRemoveSessionURLRetryReplaysSuccess
// does: the entry is gone from fresh metadata, but the outer client mutation
// ID still owns a completed removal.
func TestHeadlessClientMutationURLRemoveRetryReplaysSuccess(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})
	urls := []schema.SessionURL{
		{ID: "u1", URL: "https://example.test/a"},
		{ID: "u2", URL: "https://example.test/b"},
	}
	persisted.SessionURLs = urls

	removed, err := store.RemoveSessionURL("urls-retry", "u1")
	if err != nil || !removed {
		t.Fatalf("first remove = %t, %v, want removed", removed, err)
	}
	current := append([]schema.SessionURL(nil), persisted.SessionURLs...)
	if len(current) != 1 || current[0].ID != "u2" {
		t.Fatalf("post-removal urls = %+v, want only u2", current)
	}

	replayed, err := store.RemoveSessionURL("urls-retry", "u1")
	if err != nil || !replayed {
		t.Fatalf("retry remove = %t, %v, want replayed success", replayed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("urls after retry = %+v, want only u2", persisted.SessionURLs)
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	record := snapshot.Journal["urls-retry"]
	if record.OperationState != clientMutationOperationApplied || record.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("retry journal record = %+v, want an applied reflected removal", record)
	}
}

// A URL committed between an earlier metadata read and the removal's
// projection survives the removal. The store must project the removal onto the
// authoritative metadata inside the write rather than replacing the list with
// a snapshot read earlier.
func TestHeadlessClientMutationURLRemoveKeepsConcurrentAddition(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})
	persisted.SessionURLs = []schema.SessionURL{
		{ID: "u1", URL: "https://example.test/a"},
		{ID: "u2", URL: "https://example.test/b"},
		{ID: "u3", URL: "https://example.test/added-after-read"},
	}
	removed, err := store.RemoveSessionURL("urls-concurrent-add", "u1")
	if err != nil || !removed {
		t.Fatalf("RemoveSessionURL = %t, %v, want removed", removed, err)
	}
	var ids []string
	for _, entry := range persisted.SessionURLs {
		ids = append(ids, entry.ID)
	}
	if len(ids) != 2 || ids[0] != "u2" || ids[1] != "u3" {
		t.Fatalf("persisted urls after removal = %v, want the removal applied to the current list without dropping %q", ids, "u3")
	}
}

// Reusing an outer client mutation ID for a different URL entry id conflicts
// on the journaled payload without touching the stored list, matching the
// native daemon's TestRemoveSessionURLReusedIDWithDifferentInputConflicts.
func TestHeadlessClientMutationURLRemoveReusedIDWithDifferentIDConflicts(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})
	urls := []schema.SessionURL{
		{ID: "u1", URL: "https://example.test/a"},
		{ID: "u2", URL: "https://example.test/b"},
	}
	persisted.SessionURLs = urls

	removed, err := store.RemoveSessionURL("urls-reuse", "u1")
	if err != nil || !removed {
		t.Fatalf("first remove = %t, %v, want removed", removed, err)
	}

	conflicted, err := store.RemoveSessionURL("urls-reuse", "u2")
	if conflicted || err == nil {
		t.Fatalf("reused ID with a different entry = %t, %v, want a conflict", conflicted, err)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidRequest {
		t.Fatalf("reused ID error = %v, want an invalid-request wire error", err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("urls after conflict = %+v, want only u2", persisted.SessionURLs)
	}
}
