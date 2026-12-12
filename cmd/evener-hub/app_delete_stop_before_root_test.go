package hub

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// recordRemovalOrder notes the first time each target id appears in a removal
// path, so a test can pin children-before-root ordering.
func recordRemovalOrder(path string, ids []string, order *[]string) {
	id := sessionIDFromRemovalPath(path, ids)
	if id != "" && !slices.Contains(*order, id) {
		*order = append(*order, id)
	}
}

// TestProjectDeleteStopsBeforeRootOnFailedChild pins the cleanup loop's
// children-first promise at the moment a child cannot be unlinked: the root
// must not be removed behind a surviving child. A mid-unlink failure on the
// second child keeps the delete fence in progress, reports the failed child
// and the untouched root as skipped, and a retry finishes the remaining
// children before the root.
func TestProjectDeleteStopsBeforeRootOnFailedChild(t *testing.T) {
	fixture := buildACPDeleteProject(t, 2)
	parentID := fixture.parentID
	first, second := fixture.childIDs[0], fixture.childIDs[1]
	// The record is ordered by thread ID and both children sit at the same
	// depth, so the lower ID is unlinked first regardless of how UUIDv7
	// happened to order the two creations.
	if first > second {
		first, second = second, first
	}
	allIDs := []string{parentID, first, second}
	web := NewWebServer(fixture.cfg(t, fixture.past(t)))

	injected := errors.New("stop deletion after the first child unlinked")
	fail := true
	oldRemoveFile := removeProjectSessionFile
	oldRemoveDir := removeProjectSessionDir
	removeProjectSessionDir = func(path string) error {
		if fail && filepath.Base(path) == second {
			return injected
		}
		return oldRemoveDir(path)
	}
	t.Cleanup(func() {
		removeProjectSessionFile = oldRemoveFile
		removeProjectSessionDir = oldRemoveDir
	})

	params := appwire.ProjectDeleteParams{Key: fixture.project.ID, WorkingDir: fixture.project.CanonicalPath}
	response, err := dispatchProjectDelete(t, web, params)
	if err != nil {
		t.Fatalf("project delete with a child unlink failure: %v", err)
	}
	if want := []string{first}; !slices.Equal(response.Deleted, want) {
		t.Fatalf("delete reported deleted %v, want only the first child %s", response.Deleted, first)
	}
	skipped := make([]string, len(response.Skipped))
	for i, skip := range response.Skipped {
		skipped[i] = skip.ID
	}
	if want := []string{second, parentID}; !slices.Equal(skipped, want) {
		t.Fatalf("delete reported skipped %v, want the failed child %s and the untouched root %s", skipped, second, parentID)
	}
	if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, parentID)); err != nil {
		t.Fatalf("a failed child's delete unlinked the root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fixture.stateDir, "sessions", parentID)); err != nil {
		t.Fatalf("a failed child's delete removed the root's session directory: %v", err)
	}
	store := web.cfg.DeletionStore
	record, ok := store.DeletingProject(fixture.project.ID)
	if !ok || record.State != hubcore.DeletionStateDeleting {
		t.Fatalf("partial delete state = %+v, %v; want the fence left deleting", record, ok)
	}

	fail = false
	var order []string
	removeProjectSessionFile = func(path string) error {
		recordRemovalOrder(path, allIDs, &order)
		return oldRemoveFile(path)
	}
	removeProjectSessionDir = func(path string) error {
		recordRemovalOrder(path, allIDs, &order)
		return oldRemoveDir(path)
	}

	response, err = dispatchProjectDelete(t, web, params)
	if err != nil {
		t.Fatalf("retry project delete: %v", err)
	}
	if len(response.Skipped) != 0 {
		t.Fatalf("retry skipped %+v, want the remaining targets removed", response.Skipped)
	}
	fixture.requireTargetsDeleted(t, store, allIDs...)
	if records := store.Deleting(); len(records) != 0 {
		t.Fatalf("completed retry left %+v in progress", records)
	}
	for _, id := range allIDs {
		if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, id)); !os.IsNotExist(err) {
			t.Fatalf("retry left metadata for %s: %v", id, err)
		}
	}
	parentAt := slices.Index(order, parentID)
	if parentAt < 0 {
		t.Fatalf("retry never unlinked the root's remaining artifacts; order=%v", order)
	}
	if secondAt := slices.Index(order, second); secondAt < 0 || secondAt > parentAt {
		t.Fatalf("retry unlink order = %v, want the failed child %s before the root", order, second)
	}
}

// TestProjectDeleteStopsBeforeRootWhenChildMetaRemains pins that a child unlink
// failure BEFORE its meta.json is removed still blocks unlinking the root.
func TestProjectDeleteStopsBeforeRootWhenChildMetaRemains(t *testing.T) {
	fixture := buildACPDeleteProject(t, 2)
	parentID := fixture.parentID
	second := max(fixture.childIDs[0], fixture.childIDs[1])
	web := NewWebServer(fixture.cfg(t, fixture.past(t)))

	secondMeta := schema.SessionMetaPath(fixture.stateDir, second)
	fail := true
	oldRemoveFile := removeProjectSessionFile
	removeProjectSessionFile = func(path string) error {
		if fail && path == secondMeta {
			return errors.New("cannot unlink child meta")
		}
		return oldRemoveFile(path)
	}
	t.Cleanup(func() { removeProjectSessionFile = oldRemoveFile })

	params := appwire.ProjectDeleteParams{Key: fixture.project.ID, WorkingDir: fixture.project.CanonicalPath}
	response, err := dispatchProjectDelete(t, web, params)
	if err != nil {
		t.Fatalf("project delete with meta-intact child failure: %v", err)
	}
	if slices.Contains(response.Deleted, parentID) {
		t.Fatalf("root %s was unlinked even though child %s failed with meta.json intact (deleted=%v skipped=%+v)", parentID, second, response.Deleted, response.Skipped)
	}
	if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, parentID)); err != nil {
		t.Fatalf("root meta.json missing after child failure: %v", err)
	}
}
