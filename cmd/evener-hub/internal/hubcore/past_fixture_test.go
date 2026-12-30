package hubcore

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

// newPastTestProject creates a temp state root with the default test project
// directory under its projects/ dir.
func newPastTestProject(t *testing.T) (root, proj string) {
	t.Helper()
	return newPastProject(t, "project-x-0123456789")
}

// newPastProject creates a temp state root with one project directory under
// its projects/ dir.
func newPastProject(t *testing.T, projectID string) (root, proj string) {
	t.Helper()
	root = t.TempDir()
	proj = newPastProjectDir(t, root, projectID)
	return root, proj
}

// newPastProjectDir creates a project directory under root/projects.
func newPastProjectDir(t *testing.T, root, projectID string) string {
	t.Helper()
	proj := filepath.Join(root, "projects", projectID)
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	return proj
}

// newPastProjectsRoot creates a temp state root with an empty projects/ dir.
func newPastProjectsRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

// newPastFlatProject creates a temp state root with one project directory
// directly under it, without pre-creating the project directory.
func newPastFlatProject(t *testing.T, projectID string) (root, proj string) {
	t.Helper()
	root = t.TempDir()
	return root, filepath.Join(root, projectID)
}

// newPastHubProject creates a temp state root holding one project directory
// directly under it, the layout a root/* state glob scans.
func newPastHubProject(t *testing.T, name string) (root, project string) {
	t.Helper()
	root = t.TempDir()
	project = hubtest.ProjectDir(t, root, name)
	return root, project
}

func newPastIndex(t *testing.T, stateGlob string) *PastIndex {
	t.Helper()
	return closeOnCleanup(t, NewPastIndex(stateGlob))
}

func newPastIndexWithDB(t *testing.T, stateGlob, dbPath string) *PastIndex {
	t.Helper()
	return closeOnCleanup(t, NewPastIndexWithDB(stateGlob, dbPath))
}

func rebuildPastIndex(t *testing.T, idx *PastIndex) {
	t.Helper()
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func newRebuiltPastIndex(t *testing.T, stateGlob string) *PastIndex {
	t.Helper()
	idx := newPastIndex(t, stateGlob)
	rebuildPastIndex(t, idx)
	return idx
}

func newRebuiltPastIndexWithDB(t *testing.T, stateGlob, dbPath string) *PastIndex {
	t.Helper()
	idx := newPastIndexWithDB(t, stateGlob, dbPath)
	rebuildPastIndex(t, idx)
	return idx
}
