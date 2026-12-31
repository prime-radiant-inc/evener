package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

// A live read projects a past entry only to fill fields the daemon did not
// send, and mergePastThreadForRead never copies ProjectID/ProjectPath. Resolving
// the past CWD's project identity there is work whose answer is discarded
// (#4692), so only the complete pastEntryThread wrapper annotates.
func TestLiveMergeDoesNotResolveDiscardedProjectIdentity(t *testing.T) {
	root := t.TempDir()
	workingDir := filepath.Join(root, "project")
	if err := os.MkdirAll(workingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionID := "02wMz5Txv5aIxgf9yVdd0N"
	cfg := seedPastProjectSession(t, root, workingDir, "project-live-merge-0000000000", sessionID)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}

	var resolved []string
	oldResolve := resolveThreadProject
	resolveThreadProject = func(path string) (identifier.Project, error) {
		resolved = append(resolved, path)
		return oldResolve(path)
	}
	t.Cleanup(func() { resolveThreadProject = oldResolve })

	live, err := mergePastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID}, appwire.Thread{
		ID:          sessionID,
		SessionID:   sessionID,
		CWD:         workingDir,
		ProjectID:   "live-project",
		ProjectPath: "/live/project",
	}, false)
	if err != nil {
		t.Fatalf("mergePastThreadForRead: %v", err)
	}
	if len(resolved) != 0 {
		t.Fatalf("live merge resolved project identity %d times (%v); the merged thread cannot carry it", len(resolved), resolved)
	}
	if live.ProjectID != "live-project" || live.ProjectPath != "/live/project" {
		t.Fatalf("merged project identity = %q %q, want the live thread's own", live.ProjectID, live.ProjectPath)
	}

	archived, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), false)
	if err != nil {
		t.Fatalf("pastEntryThread: %v", err)
	}
	if len(resolved) != 1 || resolved[0] != workingDir {
		t.Fatalf("archived read resolved %v, want one resolution of %q", resolved, workingDir)
	}
	wantProject, err := identifier.ResolveProject(workingDir)
	if err != nil {
		t.Fatalf("ResolveProject: %v", err)
	}
	if archived.ProjectID != wantProject.ID || archived.ProjectPath != wantProject.CanonicalPath {
		t.Fatalf("archived project identity = %q %q, want %q %q", archived.ProjectID, archived.ProjectPath, wantProject.ID, wantProject.CanonicalPath)
	}
}

// listedAndReadGitInfo returns the git info the hub serves for one past session
// on its thread/list row and on its thread/read detail.
func listedAndReadGitInfo(t *testing.T, cfg hubcore.WebConfig, sessionID string) (listed, read *appwire.GitInfo) {
	t.Helper()
	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 {
		t.Fatalf("thread list = %+v, want the one past row", response.Data)
	}
	detail, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead = (%t, %v), want the past detail", ok, err)
	}
	return response.Data[0].GitInfo, detail.GitInfo
}

func requireGitInfo(t *testing.T, row string, info *appwire.GitInfo, want appwire.GitInfo) {
	t.Helper()
	if info == nil || *info != want {
		t.Fatalf("%s row git info = %+v, want %+v", row, info, want)
	}
}

// A thread row carries the repository identity of the hub that owns the
// session, derived from the origin that hub recorded, so a hub relaying the
// row never derives one from a foreign origin itself. A row whose session
// recorded no origin carries none.
func TestThreadRowCarriesOwnerNormalizedRepository(t *testing.T) {
	cfg, meta := seedPastGitOrigin(t, "main", "git@github.com:owner/evener.git")
	listed, read := listedAndReadGitInfo(t, cfg, meta.ID)
	want := appwire.GitInfo{Branch: "main", OriginURL: "git@github.com:owner/evener.git", Repository: "github.com/owner/evener"}
	requireGitInfo(t, "listed", listed, want)
	requireGitInfo(t, "read", read, want)

	cfg, meta = seedPastGitOrigin(t, "work/no-origin", "")
	listed, read = listedAndReadGitInfo(t, cfg, meta.ID)
	want = appwire.GitInfo{Branch: "work/no-origin"}
	requireGitInfo(t, "listed", listed, want)
	requireGitInfo(t, "read", read, want)

	// A userless scp-like origin whose path could hold a credential carries no
	// identity: the sanitizer omits its URL, and the repository never publishes
	// the same path on its own.
	cfg, meta = seedPastGitOrigin(t, "work/ambiguous-origin", "github.com:token@host/owner/repo.git")
	listed, read = listedAndReadGitInfo(t, cfg, meta.ID)
	want = appwire.GitInfo{Branch: "work/ambiguous-origin"}
	requireGitInfo(t, "listed", listed, want)
	requireGitInfo(t, "read", read, want)

	// An external transport remote runs a helper command whose arguments can
	// hold a credential, so it names no repository: the sanitizer omits its
	// URL for the same reason.
	cfg, meta = seedPastGitOrigin(t, "work/helper-origin", `ext::sh -c "git-upload-pack /srv/git/tool" --token SECRET`)
	listed, read = listedAndReadGitInfo(t, cfg, meta.ID)
	want = appwire.GitInfo{Branch: "work/helper-origin"}
	requireGitInfo(t, "listed", listed, want)
	requireGitInfo(t, "read", read, want)
}

// A short-host origin the sanitizer cannot turn into a link still names a
// repository, so a branchless session keeps its git info on the wire: the
// origin URL is empty and the repository carries the identity.
func TestShortHostRemoteKeepsRepositoryOnTheWire(t *testing.T) {
	cfg, meta := seedPastGitOrigin(t, "", "gitbox:repos/tool.git")
	listed, read := listedAndReadGitInfo(t, cfg, meta.ID)
	want := appwire.GitInfo{Repository: "gitbox/~/repos/tool"}
	requireGitInfo(t, "listed", listed, want)
	requireGitInfo(t, "read", read, want)
}
