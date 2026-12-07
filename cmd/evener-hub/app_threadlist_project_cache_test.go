package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

// A hub thread/list resolves each local working directory through the
// server's project-resolution cache: the list runs on every client poll and
// pays per distinct directory, so the request path decides whether that
// measured cost is memoized. The direct-resolution seam records every call,
// proving the cached arm is the one that ran; the identity assertion proves
// the cached answer is the resolution's own.
func TestThreadListResolvesLocalProjectsThroughTheServerCache(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sessionID := identifier.EncodeUUID(uuid.Must(uuid.NewV7()))
	cfg := seedPastProjectSession(t, root, repo, "threadlist-cache-0000000000", sessionID)
	cfg.ProjectMapCache = hubcore.NewProjectMapCache()

	var resolved []string
	oldResolve := resolveThreadProject
	resolveThreadProject = func(path string) (identifier.Project, error) {
		resolved = append(resolved, path)
		return oldResolve(path)
	}
	t.Cleanup(func() { resolveThreadProject = oldResolve })

	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("thread/list: %v", err)
	}
	if len(resolved) != 0 {
		t.Fatalf("thread/list resolved %v through the direct seam, want the server cache to serve local project resolution", resolved)
	}
	want, err := identifier.ResolveProject(repo)
	if err != nil {
		t.Fatalf("reference resolution: %v", err)
	}
	var thread *appwire.Thread
	for i := range response.Data {
		if response.Data[i].ID == sessionID {
			thread = &response.Data[i]
		}
	}
	if thread == nil {
		t.Fatalf("saved session missing from thread/list: %+v", response.Data)
	}
	if thread.ProjectID != want.ID || thread.ProjectPath != want.CanonicalPath {
		t.Fatalf("thread/list project = %q/%q, want %q/%q", thread.ProjectID, thread.ProjectPath, want.ID, want.CanonicalPath)
	}
}
