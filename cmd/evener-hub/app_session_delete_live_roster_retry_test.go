package hub

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

// TestSessionDeleteRetryAfterParentMetadataGoneWithLiveRoster pins the retry of
// a partially unlinked session tree on a hub that also runs an unrelated live
// session. The committed session-tree record already owns its unlinked root;
// the retry must treat that target as done, finish the remaining children
// before the root, and mark the generation deleted instead of refusing a
// target for metadata the first attempt itself removed.
func TestSessionDeleteRetryAfterParentMetadataGoneWithLiveRoster(t *testing.T) {
	fixture := buildACPDeleteProject(t, 2)
	parentID := fixture.parentID
	children := fixture.childIDs
	allIDs := append([]string{parentID}, children...)

	// The first attempt already removed the parent's metadata; only the
	// children and the root's remaining artifacts are left.
	if err := os.Remove(schema.SessionMetaPath(fixture.stateDir, parentID)); err != nil {
		t.Fatal(err)
	}
	past := fixture.past(t)
	if _, ok := past.Find(parentID); ok {
		t.Fatal("fixture still indexes the removed parent metadata")
	}

	// An unrelated live session keeps the roster from establishing global
	// absence: the retry cannot lean on an empty hub to explain the missing
	// metadata.
	unrelatedID := identifier.MustNewSessionID()
	web := NewWebServer(hubcore.WebConfig{
		HubStateRoot: t.TempDir(),
		StateDir:     fixture.root,
		Past:         past,
		Roster: hubcore.NewRosterWithEntries(hubcore.LiveEntry{
			PID: 4243, SessionID: unrelatedID, StateDir: t.TempDir(), Protocol: appwire.ProtocolVersion,
		}),
	})

	targets := make([]string, 0, len(allIDs))
	for _, id := range allIDs {
		targets = append(targets, fmt.Sprintf(`{"ref":%q,"thread_id":%q}`, localAppRef(id), id))
	}
	state := fmt.Sprintf(`{"version":1,"records":[{"project_id":%q,"generation":1,"state":"deleting","session_only":true,"root_thread_id":%q,"targets":[%s]}]}`,
		fixture.project.ID, parentID, strings.Join(targets, ","))
	statePath := filepath.Join(fixture.root, "deletions", "state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	store, storeErr := hubcore.NewDeletionStore(fixture.root)
	web.cfg.DeletionStore = store
	web.deletionStoreErr = storeErr

	var order []string
	oldRemoveFile := removeProjectSessionFile
	oldRemoveDir := removeProjectSessionDir
	removeProjectSessionFile = func(path string) error {
		recordRemovalOrder(path, allIDs, &order)
		return oldRemoveFile(path)
	}
	removeProjectSessionDir = func(path string) error {
		recordRemovalOrder(path, allIDs, &order)
		return oldRemoveDir(path)
	}
	t.Cleanup(func() {
		removeProjectSessionFile = oldRemoveFile
		removeProjectSessionDir = oldRemoveDir
	})

	response, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{Ref: localAppRef(parentID)})
	if storeErr != nil {
		t.Fatalf("load the committed session tree record: %v", storeErr)
	}
	if err != nil {
		t.Fatalf("retry session tree delete: %v", err)
	}
	if len(response.Skipped) != 0 {
		t.Fatalf("retry skipped a target the live hub made unverifiable: %+v", response.Skipped)
	}
	fixture.requireTargetsDeleted(t, store, allIDs...)
	if records := store.Deleting(); len(records) != 0 {
		t.Fatalf("completed retry left %+v in progress", records)
	}
	for _, id := range children {
		if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, id)); !os.IsNotExist(err) {
			t.Fatalf("retry left child %s metadata: %v", id, err)
		}
	}
	if _, err := os.Stat(filepath.Join(fixture.stateDir, "sessions", parentID)); !os.IsNotExist(err) {
		t.Fatalf("retry left the root's session directory: %v", err)
	}
	parentAt := slices.Index(order, parentID)
	if parentAt < 0 {
		t.Fatalf("retry never unlinked the root's remaining artifacts; order=%v", order)
	}
	for _, childID := range children {
		if at := slices.Index(order, childID); at < 0 || at > parentAt {
			t.Fatalf("retry unlink order = %v, want every child before the root", order)
		}
	}
}
