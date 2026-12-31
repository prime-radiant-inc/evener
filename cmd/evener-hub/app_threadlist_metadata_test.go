package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

func TestHubThreadListPastRowsKeepCheapMetadataWithoutHydratingDetail(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, []task.TaskInput{
		{Type: task.TaskTypeImplement, Description: "distinctive persisted detail", Prompt: "ship it"},
	})
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load fixture metadata: %v", err)
	}
	meta.Goal = &schema.GoalSnapshot{Objective: "persisted list goal", Status: "active", Iterations: 3}
	meta.WorkMillis = 4200
	meta.CumulativeUsage = schema.CumulativeUsage{InputTokens: 600, OutputTokens: 400, TotalTokens: 1000}
	meta.VisionModel = "off"
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save fixture metadata: %v", err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatalf("rebuild fixture index: %v", err)
	}

	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 {
		t.Fatalf("thread list = %+v, want one past row", response.Data)
	}
	row := response.Data[0]
	if row.ID != sessionID || row.ModelProvider != "gpt-5" || row.CWD != "/tmp/project" {
		t.Fatalf("past row metadata = %+v, want session/model/cwd preserved", row)
	}
	if row.Evener.Tasks != nil {
		t.Fatalf("past list hydrated task detail = %+v, want absent", row.Evener.Tasks)
	}
	if row.Evener.Capabilities == (appwire.ThreadCapabilities{}) {
		t.Fatal("past list dropped cheap capability metadata")
	}
	if row.Evener.Goal == nil || row.Evener.Goal.Objective != "persisted list goal" || row.Evener.WorkMillis != 4200 || row.Evener.Usage == nil || row.Evener.Usage.TotalTokens != 1000 || row.Evener.VisionModel != "off" {
		t.Fatalf("past list cheap metadata = %+v, want persisted goal/usage/work/cost/vision", row.Evener)
	}

	detail, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead = (%+v, %t, %v), want detail", detail, ok, err)
	}
	if detail.Evener.Tasks == nil || detail.Evener.Tasks.Total != 1 || detail.Evener.Tasks.Remaining != 1 {
		t.Fatalf("past thread detail = %+v, want persisted task", detail.Evener.Tasks)
	}
	if detail.Evener.Goal == nil || detail.Evener.Goal.Objective != "persisted list goal" || detail.Evener.WorkMillis != 4200 || detail.Evener.Usage == nil || detail.Evener.Usage.TotalTokens != 1000 || detail.Evener.Cost != row.Evener.Cost || detail.Evener.VisionModel != "off" {
		t.Fatalf("past thread cheap metadata = %+v, want same persisted values", detail.Evener)
	}
}

func TestPastThreadReadPreservesProjectIdentity(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	meta.EnvInfo.WorkingDir = t.TempDir()
	meta.EnvInfo.GitBranch = "work/no-origin"
	project, err := identifier.ResolveProject(meta.EnvInfo.WorkingDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead = (%t, %v), want detail", ok, err)
	}
	if thread.ProjectID != project.ID || thread.ProjectPath != project.CanonicalPath {
		t.Fatalf("project = (%q, %q), want (%q, %q)", thread.ProjectID, thread.ProjectPath, project.ID, project.CanonicalPath)
	}
	if thread.GitInfo == nil || thread.GitInfo.Branch != "work/no-origin" || thread.GitInfo.OriginURL != "" {
		t.Fatal("thread read did not preserve the branch without a recorded origin")
	}
}

func seedPastGitOrigin(t *testing.T, branch, origin string) (hubcore.WebConfig, schema.SessionMeta) {
	t.Helper()
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	meta.EnvInfo.GitBranch = branch
	meta.EnvInfo.GitOriginURL = origin
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	return cfg, meta
}

func requireListedGitOrigin(t *testing.T, cfg hubcore.WebConfig) (appwire.GitInfo, string) {
	t.Helper()
	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].GitInfo == nil {
		t.Fatalf("thread list = %+v, want a row carrying recorded git info", response.Data)
	}
	treeMeta, _, ok := appThreadTreeEntries(response.Data[0])
	if !ok {
		t.Fatal("appThreadTreeEntries rejected the listed thread")
	}
	return *response.Data[0].GitInfo, treeMeta.EnvInfo.GitOriginURL
}

func TestThreadListCarriesSanitizedGitOriginForNavigation(t *testing.T) {
	cfg, meta := seedPastGitOrigin(t, "main", "https://user:secret@github.com/Owner/Repo.git?token=hidden#fragment")
	got, treeOrigin := requireListedGitOrigin(t, cfg)
	want := appwire.GitInfo{Branch: "main", OriginURL: "https://github.com/Owner/Repo.git", Repository: "github.com/owner/repo"}
	if got != want {
		t.Fatalf("thread list git info = %+v, want %+v", got, want)
	}
	if treeOrigin != want.OriginURL {
		t.Fatalf("tree meta git origin = %q, want %q", treeOrigin, want.OriginURL)
	}
	merged, err := mergePastMetadataForList(context.Background(), cfg, "local", appwire.Thread{
		ID: meta.ID, CWD: meta.EnvInfo.WorkingDir,
	})
	if err != nil {
		t.Fatalf("mergePastMetadataForList: %v", err)
	}
	if merged.GitInfo == nil || *merged.GitInfo != want {
		t.Fatalf("merged live row git info = %+v, want %+v", merged.GitInfo, want)
	}
}

func TestThreadListPreservesGenericSSHAccountForRepositoryIdentity(t *testing.T) {
	cfg, _ := seedPastGitOrigin(t, "main", "ssh://alice:secret@gitbox.example/~/repos/tool.git")
	listed, treeOrigin := requireListedGitOrigin(t, cfg)
	if got, want := listed.OriginURL, "ssh://alice@gitbox.example/~/repos/tool.git"; got != want {
		t.Fatalf("listed origin = %q, want %q", got, want)
	}
	alice := identifier.NormalizeRepository(treeOrigin)
	if alice != "alice@gitbox.example/~/repos/tool" {
		t.Fatalf("alice origin normalized to %q", alice)
	}
	if bob := identifier.NormalizeRepository(sanitizeGitRemote("ssh://bob@gitbox.example/~/repos/tool.git")); bob == alice {
		t.Fatalf("bob and alice shared repository identity %q", bob)
	}
	if same := identifier.NormalizeRepository(sanitizeGitRemote("alice@gitbox.example:repos/tool.git")); same != alice {
		t.Fatalf("same account scp origin normalized to %q, want %q", same, alice)
	}
}

func TestThreadListShortHostScpOriginReachesTreeMetadata(t *testing.T) {
	const rawOrigin = "gitbox:/srv/git/tool.git"
	cfg, _ := seedPastGitOrigin(t, "", rawOrigin)
	listed, treeOrigin := requireListedGitOrigin(t, cfg)
	if got, want := listed.OriginURL, "ssh://gitbox/srv/git/tool.git"; got != want {
		t.Fatalf("listed origin = %q, want %q", got, want)
	}
	got := identifier.NormalizeRepository(treeOrigin)
	if want := identifier.NormalizeRepository(rawOrigin); got == "" || got != want {
		t.Fatalf("listed short-host origin normalized to %q, want local identity %q", got, want)
	}
}

func TestThreadListIPv4ScpOriginReachesTreeMetadata(t *testing.T) {
	const rawOrigin = "192.168.1.20:/srv/git/tool.git"
	cfg, _ := seedPastGitOrigin(t, "", rawOrigin)
	listed, treeOrigin := requireListedGitOrigin(t, cfg)
	if got, want := listed.OriginURL, "ssh://192.168.1.20/srv/git/tool.git"; got != want {
		t.Fatalf("listed origin = %q, want %q", got, want)
	}
	if got, want := identifier.NormalizeRepository(treeOrigin), identifier.NormalizeRepository(rawOrigin); got == "" || got != want {
		t.Fatalf("listed IPv4 origin normalized to %q, want local origin identity %q", got, want)
	}
}

func TestThreadListUserlessScpOriginReachesTreeMetadata(t *testing.T) {
	cfg, _ := seedPastGitOrigin(t, "main", "github.com:owner/repo.git")
	listed, treeOrigin := requireListedGitOrigin(t, cfg)
	if got, want := listed.OriginURL, "ssh://github.com/owner/repo.git"; got != want {
		t.Fatalf("listed origin = %q, want %q", got, want)
	}
	if normalized := identifier.NormalizeRepository(treeOrigin); normalized != "github.com/owner/repo" {
		t.Fatalf("tree meta origin normalized to %q, want the controller HTTPS identity", normalized)
	}
	if normalized := identifier.NormalizeRepository("https://github.com/owner/repo.git"); normalized != "github.com/owner/repo" {
		t.Fatalf("controller HTTPS origin normalized to %q", normalized)
	}
}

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
