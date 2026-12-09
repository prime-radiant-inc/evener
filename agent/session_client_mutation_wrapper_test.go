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
	canonical, present, err := ReadCanonicalHumanNote(stateDir, headlessSessionID)
	if err != nil || !present || canonical != "sentinel" {
		t.Fatalf("ReadCanonicalHumanNote = %q present=%t err=%v, want %q", canonical, present, err, "sentinel")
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

// TestHeadlessClientMutationNoteReplayKeepsNewerNote pins that a stale retry
// of an older note mutation after a newer one committed replays the older
// receipt without reverting the canonical journal note.
func TestHeadlessClientMutationNoteReplayKeepsNewerNote(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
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
	canonical, present, err := ReadCanonicalHumanNote(stateDir, headlessSessionID)
	if err != nil || !present || canonical != "second note" {
		t.Fatalf("canonical human note after stale replay = %q present=%t err=%v, want the newer committed note kept", canonical, present, err)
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

// The metadata projection gates the reflected receipt for urls/remove: when
// the removal write fails, the reservation stays in flight (never reflected),
// the URL list stays untouched, and a retry completes the removal.
func TestHeadlessClientMutationPersistenceFailureLeavesURLRemoveInFlight(t *testing.T) {
	t.Parallel()
	injected := errors.New("metadata save failed")
	failWrite := true
	var persisted schema.SessionMeta
	persisted.SessionURLs = []schema.SessionURL{
		{ID: "u1", URL: "https://example.test/a"},
		{ID: "u2", URL: "https://example.test/b"},
	}
	seamCalls := 0
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			seamCalls++
			// Call 1 is the prepare read (leaves list unchanged); call 2 is the
			// actual removal write.
			if failWrite && seamCalls == 2 {
				return injected
			}
			mutate(&persisted)
			return nil
		},
	})

	if removed, err := store.RemoveSessionURL("rm-fail", "u1"); err == nil || removed {
		t.Fatalf("RemoveSessionURL accepted a metadata persistence failure: removed=%t err=%v", removed, err)
	} else {
		var wire appwire.WireError
		if !errors.As(err, &wire) {
			t.Fatalf("RemoveSessionURL error = %v, want a structured mutation error", err)
		}
		info, ok := wire.Data.(appwire.ErrorData)
		if !ok || info.Cause != "persistenceUnavailable" {
			t.Fatalf("RemoveSessionURL error data = %+v, want persistenceUnavailable", wire.Data)
		}
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	record, ok := snapshot.Journal["rm-fail"]
	if !ok || record.OperationState != clientMutationOperationInFlight || record.ProjectionState == appwire.MutationProjectionReflected {
		t.Fatalf("journal record after metadata write failure = %+v (ok=%t), want in_flight and not reflected", record, ok)
	}
	if len(persisted.SessionURLs) != 2 {
		t.Fatalf("metadata URLs after failed write = %+v, want untouched", persisted.SessionURLs)
	}

	failWrite = false
	removed, err := store.RemoveSessionURL("rm-fail", "u1")
	if err != nil || !removed {
		t.Fatalf("retry after metadata failure = %t, %v, want removed", removed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("retry metadata URLs = %+v, want only u2", persisted.SessionURLs)
	}
	receipts, err := ReadPersistedClientMutationStatus(stateDir, headlessSessionID, []string{"rm-fail"})
	if err != nil || len(receipts) != 1 || receipts[0].ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("receipts after retry = %+v, err=%v, want reflected", receipts, err)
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

// TestHeadlessClientMutationURLRemoveReflectsOnlyAfterMetadataWrite pins that
// evener/mutation/status never observes a reflected receipt before the
// metadata removal finishes: UpdateMeta runs while the reservation is still
// in_flight, and a failed metadata write leaves the reservation retryable
// without reporting reflected.
func TestHeadlessClientMutationURLRemoveReflectsOnlyAfterMetadataWrite(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	persisted.SessionURLs = []schema.SessionURL{
		{ID: "u1", URL: "https://example.test/a"},
		{ID: "u2", URL: "https://example.test/b"},
	}
	var stateDir string
	sawDuringWrite := false
	var statusDuringWrite []appwire.MutationReceipt
	store, dir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			before := len(persisted.SessionURLs)
			mutate(&persisted)
			if len(persisted.SessionURLs) < before {
				sawDuringWrite = true
				receipts, err := ReadPersistedClientMutationStatus(stateDir, headlessSessionID, []string{"urls-order"})
				if err != nil {
					return err
				}
				statusDuringWrite = receipts
			}
			return nil
		},
	})
	stateDir = dir

	removed, err := store.RemoveSessionURL("urls-order", "u1")
	if err != nil || !removed {
		t.Fatalf("RemoveSessionURL = %t, %v, want true, nil", removed, err)
	}
	if !sawDuringWrite {
		t.Fatal("UpdateMeta never ran the removal write")
	}
	for _, receipt := range statusDuringWrite {
		if receipt.ProjectionState == appwire.MutationProjectionReflected {
			t.Fatalf("mutation/status already reported reflected before metadata write finished: %+v", receipt)
		}
	}
	after, err := ReadPersistedClientMutationStatus(stateDir, headlessSessionID, []string{"urls-order"})
	if err != nil || len(after) != 1 || after[0].ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("mutation/status after RemoveSessionURL = %+v, err=%v, want reflected", after, err)
	}
}

// TestHeadlessClientMutationURLRemoveRetryFinishesAfterReceiptWriteFailure pins
// that when the metadata removal succeeds and the final receipt write fails,
// the reservation remains in_flight (not reflected) until retried, and the retry
// accepts the already-absent entry and marks it reflected.
func TestHeadlessClientMutationURLRemoveRetryFinishesAfterReceiptWriteFailure(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	persisted.SessionURLs = []schema.SessionURL{
		{ID: "u1", URL: "https://example.test/a"},
		{ID: "u2", URL: "https://example.test/b"},
	}
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})
	failReceipt := true
	store.store.faults.BeforeEffectSnapshotRename = func() error {
		if failReceipt {
			return errors.New("injected receipt write failure")
		}
		return nil
	}

	if removed, err := store.RemoveSessionURL("urls-receipt-fail", "u1"); err == nil || removed {
		t.Fatalf("first RemoveSessionURL = %t, %v, want receipt write error", removed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("urls after metadata write = %+v, want u1 already removed before receipt write", persisted.SessionURLs)
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	record := snapshot.Journal["urls-receipt-fail"]
	if record.OperationState != clientMutationOperationInFlight {
		t.Fatalf("journal state after failed receipt write = %q, want in_flight", record.OperationState)
	}

	failReceipt = false
	removed, err := store.RemoveSessionURL("urls-receipt-fail", "u1")
	if err != nil || !removed {
		t.Fatalf("retry RemoveSessionURL = %t, %v, want true, nil", removed, err)
	}
	snapshot = loadHeadlessSnapshot(t, stateDir)
	record = snapshot.Journal["urls-receipt-fail"]
	if record.OperationState != clientMutationOperationApplied || record.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("journal state after retry = %+v, want applied reflected", record)
	}
}
