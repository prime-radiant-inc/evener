package notes_test

import (
	"errors"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

func openHeadlessURLs(t *testing.T, stateDir string, meta *schema.SessionMeta) *agent.HeadlessClientMutationStore {
	t.Helper()
	store, err := agent.NewHeadlessClientMutationStore(stateDir, meta.ID, agent.HeadlessClientMutationConfig{
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(meta)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// seedInFlightURLRemove writes an IN-FLIGHT urls/remove journal record for one
// outer client mutation ID, the shape a process leaves behind when it dies
// after reserving the mutation but before its receipt is persisted.
func seedInFlightURLRemove(t *testing.T, stateDir, sessionID, outerID, entryID string) {
	t.Helper()
	request, err := mutationstore.NewRequest(mutationstore.MethodUrlsRemove, outerID, struct{ ID string }{ID: entryID})
	if err != nil {
		t.Fatalf("build the urls/remove request: %v", err)
	}
	store, err := mutationstore.New(afero.NewOsFs(), stateDir, sessionID, mutationstore.Faults{})
	if err != nil {
		t.Fatalf("open mutation store: %v", err)
	}
	lookup, err := store.ReservePrepared(request, nil)
	if err != nil {
		t.Fatalf("seed the in-flight journal record: %v", err)
	}
	if lookup.Lease != nil {
		lookup.Lease.Release()
	}
}

// TestHeadlessURLRemoveTakeoverReappliesAfterCrash pins the crash-takeover
// contract for a urls/remove: an IN-FLIGHT journal record was reserved, the
// removal's metadata write landed, and the process died before the receipt
// was persisted. A retry of the same outer ID and entry id finds the entry
// already gone from fresh metadata; that absence SATISFIES the accepted
// removal, so the takeover re-applies as a success and leaves the current
// list untouched, rather than reporting the entry as an unknown id.
func TestHeadlessURLRemoveTakeoverReappliesAfterCrash(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	persisted := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	persisted.SessionURLs = []schema.SessionURL{{ID: "u2", URL: "https://example.test/kept"}}
	seedInFlightURLRemove(t, stateDir, persisted.ID, "urls-takeover", "u1")
	store := openHeadlessURLs(t, stateDir, &persisted)

	removed, err := store.RemoveSessionURL("urls-takeover", "u1")
	if err != nil || !removed {
		t.Fatalf("takeover retry = %t, %v; want true, nil (the absent entry satisfies the accepted removal)", removed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("current URL list after the takeover = %+v, want the post-removal list unchanged", persisted.SessionURLs)
	}
	snapshot, err := mutationstore.Load(afero.NewOsFs(), stateDir, persisted.ID)
	if err != nil {
		t.Fatal(err)
	}
	record := snapshot.Journal["urls-takeover"]
	if record.OperationState != mutationstore.OperationApplied || record.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("takeover journal record = %+v, want an applied reflected removal", record)
	}
}

// TestHeadlessURLRemoveReusedIDWithAbsentDifferentIDConflicts pins the
// journaled mismatch class on the absent-entry leg: reusing a settled outer ID
// while naming a DIFFERENT entry id that is ABSENT from the current list must
// answer the journal's conflict (the payload hash differs), not the unknown-id
// InvalidParams refusal. It also pins that the original journal record stands
// and the list is untouched.
func TestHeadlessURLRemoveReusedIDWithAbsentDifferentIDConflicts(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	persisted := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	store := openHeadlessURLs(t, stateDir, &persisted)
	persisted.SessionURLs = []schema.SessionURL{{ID: "u1", URL: "https://example.test/a"}}
	if removed, err := store.RemoveSessionURL("urls-reuse", "u1"); err != nil || !removed {
		t.Fatalf("first remove = %t, %v; want true, nil", removed, err)
	}

	conflicted, err := store.RemoveSessionURL("urls-reuse", "u-absent")
	if conflicted || err == nil {
		t.Fatalf("reused ID naming an absent different entry = %t, %v; want a conflict", conflicted, err)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("reused ID error = %v, want a structured wire error", err)
	}
	if wire.Code != appwire.CodeInvalidRequest {
		t.Fatalf("reused ID error code = %d, want the journaled mismatch class %d", wire.Code, appwire.CodeInvalidRequest)
	}
	if wire.Code == appwire.CodeInvalidParams {
		t.Fatalf("reused ID error code = %d, want the journaled mismatch class rather than InvalidParams", wire.Code)
	}
	if len(persisted.SessionURLs) != 0 {
		t.Fatalf("URL list after the conflict = %+v, want it untouched", persisted.SessionURLs)
	}
	snapshot, err := mutationstore.Load(afero.NewOsFs(), stateDir, persisted.ID)
	if err != nil {
		t.Fatal(err)
	}
	record := snapshot.Journal["urls-reuse"]
	if record.OperationState != mutationstore.OperationApplied {
		t.Fatalf("journal record after the conflict = %+v, want the original applied removal", record)
	}
}

// TestHeadlessURLRemoveKeepsEntryAddedOnFirstSeamCall pins that the removal is
// projected onto the metadata as it is at the WRITE, not onto the snapshot the
// prepare step read. The fixture adds an entry while the FIRST metadata-seam
// call is running, so the prepare check sees the list without it and the
// persist step sees the list with it. A snapshot-in-prepare implementation
// would drop the interposed addition; a fresh-in-projection one keeps it.
func TestHeadlessURLRemoveKeepsEntryAddedOnFirstSeamCall(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	persisted.SessionURLs = []schema.SessionURL{
		{ID: "u1", URL: "https://example.test/removed"},
		{ID: "u2", URL: "https://example.test/kept"},
	}
	seamCalls := 0
	store, err := agent.NewHeadlessClientMutationStore(t.TempDir(), identifier.MustNewSessionID(), agent.HeadlessClientMutationConfig{
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			seamCalls++
			mutate(&persisted)
			if seamCalls == 1 {
				persisted.SessionURLs = append(persisted.SessionURLs, schema.SessionURL{
					ID:  "u3",
					URL: "https://example.test/interposed",
				})
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	removed, err := store.RemoveSessionURL("urls-interposed", "u1")
	if err != nil || !removed {
		t.Fatalf("remove = %t, %v; want true, nil", removed, err)
	}
	if seamCalls < 2 {
		t.Fatalf("metadata seam calls = %d, want the prepare read and the persist write", seamCalls)
	}
	var ids []string
	for _, entry := range persisted.SessionURLs {
		ids = append(ids, entry.ID)
	}
	if len(ids) != 2 || ids[0] != "u2" || ids[1] != "u3" {
		t.Fatalf("URL list after the removal = %v, want the interposed addition kept", ids)
	}
}
