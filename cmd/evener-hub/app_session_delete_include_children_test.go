package hub

import (
	"os"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TestSessionDeleteIncludeChildrenScope pins the explicit tree-delete flag. A
// ref-only delete of an ended ACP root removes only that session and keeps its
// saved delegated child transcripts; includeChildren removes the whole tree.
func TestSessionDeleteIncludeChildrenScope(t *testing.T) {
	t.Run("project manager cannot delete an unconfirmed child", func(t *testing.T) {
		fixture := buildACPDeleteProject(t, 1)
		web := NewWebServer(fixture.cfg(t, fixture.past(t)))
		owner := &sessionOperations{cfg: web.cfg, sources: web.sources}
		source := managerProjectFixture(t, owner)
		source.inputs.Tree.Projects[0].Current[1].ID = fixture.parentID
		source.inputs.SessionProjects[fixture.parentID] = source.inputs.SessionProjects["shared"]
		owner.navigation.deleteSession = web.sessionDelete
		params := appwire.SessionDeleteParams{Ref: localAppRef(fixture.parentID), IncludeChildren: true}
		requireProjectRefusal(t, owner, appwire.SessionOperationRequest{Control: &appwire.SessionControlRequest{Action: "delete", Delete: &params}})
		for _, id := range []string{fixture.parentID, fixture.childIDs[0]} {
			if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, id)); err != nil {
				t.Fatalf("refused delete touched %s: %v", id, err)
			}
		}
	})

	t.Run("ref only keeps saved ACP children", func(t *testing.T) {
		fixture := buildACPDeleteProject(t, 1)
		childID := fixture.childIDs[0]
		web := NewWebServer(fixture.cfg(t, fixture.past(t)))

		response, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{Ref: localAppRef(fixture.parentID)})
		if err != nil {
			t.Fatalf("delete ACP root: %v", err)
		}
		if len(response.Skipped) != 0 {
			t.Fatalf("ref-only delete skipped %+v, want only the root targeted", response.Skipped)
		}
		if len(response.Deleted) != 1 || response.Deleted[0] != fixture.parentID {
			t.Fatalf("ref-only delete removed %v, want only the root %s", response.Deleted, fixture.parentID)
		}
		if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, fixture.parentID)); !os.IsNotExist(err) {
			t.Fatalf("root metadata survived the delete: %v", err)
		}
		for _, path := range []string{
			schema.SessionMetaPath(fixture.stateDir, childID),
			schema.SessionTranscriptPath(fixture.stateDir, childID),
		} {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("ref-only delete removed the saved child artifact %s: %v", path, err)
			}
		}
	})

	t.Run("includeChildren removes the ACP tree", func(t *testing.T) {
		fixture := buildACPDeleteProject(t, 2)
		web := NewWebServer(fixture.cfg(t, fixture.past(t)))

		response, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{
			Ref:             localAppRef(fixture.parentID),
			IncludeChildren: true,
		})
		if err != nil {
			t.Fatalf("delete ACP tree: %v", err)
		}
		if len(response.Skipped) != 0 {
			t.Fatalf("tree delete skipped %+v, want every target removed", response.Skipped)
		}
		deleted := deletedIDSet(response.Deleted)
		for _, id := range append([]string{fixture.parentID}, fixture.childIDs...) {
			if !deleted[id] {
				t.Fatalf("tree delete removed %v, want %s", response.Deleted, id)
			}
			for _, path := range []string{
				schema.SessionMetaPath(fixture.stateDir, id),
				schema.SessionTranscriptPath(fixture.stateDir, id),
			} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("tree delete left %s: %v", path, err)
				}
			}
		}
	})
}
