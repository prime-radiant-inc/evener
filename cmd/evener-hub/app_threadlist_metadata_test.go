package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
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

func TestThreadListCarriesSanitizedGitOriginForNavigation(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	meta.EnvInfo.GitBranch = "main"
	meta.EnvInfo.GitOriginURL = "https://user:secret@github.com/Owner/Repo.git?token=hidden#fragment"
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	want := appwire.GitInfo{Branch: "main", OriginURL: "https://github.com/Owner/Repo.git"}
	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].GitInfo == nil {
		t.Fatalf("thread list = %+v, want a row carrying recorded git info", response.Data)
	}
	if got := *response.Data[0].GitInfo; got != want {
		t.Fatalf("thread list git info = %+v, want %+v", got, want)
	}
	treeMeta, _, ok := appThreadTreeEntries(response.Data[0])
	if !ok {
		t.Fatal("appThreadTreeEntries rejected the listed thread")
	}
	if treeMeta.EnvInfo.GitOriginURL != want.OriginURL {
		t.Fatalf("tree meta git origin = %q, want %q", treeMeta.EnvInfo.GitOriginURL, want.OriginURL)
	}
	merged, err := mergePastMetadataForList(context.Background(), cfg, "local", appwire.Thread{
		ID: sessionID, CWD: meta.EnvInfo.WorkingDir,
	})
	if err != nil {
		t.Fatalf("mergePastMetadataForList: %v", err)
	}
	if merged.GitInfo == nil || *merged.GitInfo != want {
		t.Fatalf("merged live row git info = %+v, want %+v", merged.GitInfo, want)
	}
}

func TestThreadListPreservesGenericSSHAccountForRepositoryIdentity(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	meta.EnvInfo.GitBranch = "main"
	meta.EnvInfo.GitOriginURL = "ssh://alice:secret@gitbox.example/~/repos/tool.git"
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].GitInfo == nil {
		t.Fatalf("thread list = %+v, want a row carrying the SSH account", response.Data)
	}
	if got, want := response.Data[0].GitInfo.OriginURL, "ssh://alice@gitbox.example/~/repos/tool.git"; got != want {
		t.Fatalf("listed origin = %q, want %q", got, want)
	}
	treeMeta, _, ok := appThreadTreeEntries(response.Data[0])
	if !ok {
		t.Fatal("appThreadTreeEntries rejected the listed thread")
	}
	alice := identifier.NormalizeRepository(treeMeta.EnvInfo.GitOriginURL)
	if alice != "alice@gitbox.example/~/repos/tool" {
		t.Fatalf("alice origin normalized to %q", alice)
	}
	if bob := identifier.NormalizeRepository(identifier.SanitizeGitRemote("ssh://bob@gitbox.example/~/repos/tool.git")); bob == alice {
		t.Fatalf("bob and alice shared repository identity %q", bob)
	}
	if same := identifier.NormalizeRepository(identifier.SanitizeGitRemote("alice@gitbox.example:repos/tool.git")); same != alice {
		t.Fatalf("same account scp origin normalized to %q, want %q", same, alice)
	}
}

func TestThreadListShortHostScpOriginReachesTreeMetadata(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	const rawOrigin = "gitbox:/srv/git/tool.git"
	meta.EnvInfo.GitOriginURL = rawOrigin
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].GitInfo == nil {
		t.Fatalf("thread list = %+v, want a row carrying the short-host origin", response.Data)
	}
	if got, want := response.Data[0].GitInfo.OriginURL, "ssh://gitbox/srv/git/tool.git"; got != want {
		t.Fatalf("listed origin = %q, want %q", got, want)
	}
	treeMeta, _, ok := appThreadTreeEntries(response.Data[0])
	if !ok {
		t.Fatal("appThreadTreeEntries rejected the listed thread")
	}
	got := identifier.NormalizeRepository(treeMeta.EnvInfo.GitOriginURL)
	if want := identifier.NormalizeRepository(rawOrigin); got == "" || got != want {
		t.Fatalf("listed short-host origin normalized to %q, want local identity %q", got, want)
	}
}

func TestThreadListIPv4ScpOriginReachesTreeMetadata(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	const rawOrigin = "192.168.1.20:/srv/git/tool.git"
	meta.EnvInfo.GitOriginURL = rawOrigin
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].GitInfo == nil {
		t.Fatalf("thread list = %+v, want a row carrying the IPv4 origin", response.Data)
	}
	if got, want := response.Data[0].GitInfo.OriginURL, "ssh://192.168.1.20/srv/git/tool.git"; got != want {
		t.Fatalf("listed origin = %q, want %q", got, want)
	}
	treeMeta, _, ok := appThreadTreeEntries(response.Data[0])
	if !ok {
		t.Fatal("appThreadTreeEntries rejected the listed thread")
	}
	if got, want := identifier.NormalizeRepository(treeMeta.EnvInfo.GitOriginURL), identifier.NormalizeRepository(rawOrigin); got == "" || got != want {
		t.Fatalf("listed IPv4 origin normalized to %q, want local origin identity %q", got, want)
	}
}

func TestThreadListUserlessScpOriginReachesTreeMetadata(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	meta.EnvInfo.GitBranch = "main"
	meta.EnvInfo.GitOriginURL = "github.com:owner/repo.git"
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].GitInfo == nil {
		t.Fatalf("thread list = %+v, want a row carrying the userless scp origin", response.Data)
	}
	if got, want := response.Data[0].GitInfo.OriginURL, "ssh://github.com/owner/repo.git"; got != want {
		t.Fatalf("listed origin = %q, want %q", got, want)
	}
	treeMeta, _, ok := appThreadTreeEntries(response.Data[0])
	if !ok {
		t.Fatal("appThreadTreeEntries rejected the listed thread")
	}
	if normalized := identifier.NormalizeRepository(treeMeta.EnvInfo.GitOriginURL); normalized != "github.com/owner/repo" {
		t.Fatalf("tree meta origin normalized to %q, want the controller HTTPS identity", normalized)
	}
	if normalized := identifier.NormalizeRepository("https://github.com/owner/repo.git"); normalized != "github.com/owner/repo" {
		t.Fatalf("controller HTTPS origin normalized to %q", normalized)
	}
}

func TestThreadProjectionUsesProjectHomeForResumedSession(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	projectA := filepath.Join(t.TempDir(), "project-a")
	projectB := filepath.Join(t.TempDir(), "project-b")
	for _, dir := range []string{projectA, projectB} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	meta.ProjectDir = projectA
	meta.ProjectGitOriginURL = "git@github.com:owner/home-a.git"
	meta.EnvInfo.WorkingDir = projectB
	meta.EnvInfo.GitBranch = "main"
	meta.EnvInfo.GitOriginURL = "git@github.com:owner/runtime-b.git"
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	wantA, err := identifier.ResolveProject(projectA)
	if err != nil {
		t.Fatalf("ResolveProject(projectA): %v", err)
	}

	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 {
		t.Fatalf("thread list = %+v, want one row", response.Data)
	}
	row := response.Data[0]
	if row.CWD != projectB {
		t.Fatalf("thread CWD = %q, want runtime dir %q", row.CWD, projectB)
	}
	if got, want := row.Path, filepath.Base(projectA); got != want {
		t.Fatalf("thread Path = %q, want home label %q", got, want)
	}
	if row.ProjectID != wantA.ID || row.ProjectPath != wantA.CanonicalPath {
		t.Fatalf("thread project = (%q, %q), want (%q, %q)", row.ProjectID, row.ProjectPath, wantA.ID, wantA.CanonicalPath)
	}
	if row.GitInfo == nil || row.GitInfo.OriginURL != meta.ProjectGitOriginURL || row.GitInfo.Branch != "" {
		t.Fatalf("thread git origin = %+v, want home origin %q without the runtime repository's branch", row.GitInfo, meta.ProjectGitOriginURL)
	}
	treeMeta, _, ok := appThreadTreeEntries(row)
	if !ok {
		t.Fatal("appThreadTreeEntries rejected the listed thread")
	}
	if treeMeta.ProjectDir != projectA || treeMeta.ProjectGitOriginURL != meta.ProjectGitOriginURL {
		t.Fatalf("tree project = (%q, %q), want home (%q, %q)", treeMeta.ProjectDir, treeMeta.ProjectGitOriginURL, projectA, meta.ProjectGitOriginURL)
	}

	thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead = (%t, %v), want detail", ok, err)
	}
	if got, want := thread.Path, filepath.Base(projectA); got != want {
		t.Fatalf("read Path = %q, want home label %q", got, want)
	}
	if thread.ProjectID != wantA.ID || thread.ProjectPath != wantA.CanonicalPath {
		t.Fatalf("read project = (%q, %q), want (%q, %q)", thread.ProjectID, thread.ProjectPath, wantA.ID, wantA.CanonicalPath)
	}
	if thread.GitInfo == nil || thread.GitInfo.OriginURL != meta.ProjectGitOriginURL || thread.GitInfo.Branch != "" {
		t.Fatalf("read git origin = %+v, want home origin %q without the runtime repository's branch", thread.GitInfo, meta.ProjectGitOriginURL)
	}

	live := appwire.Thread{
		ID:        sessionID,
		SessionID: sessionID,
		Source:    appwire.LocalSourceID,
		CWD:       projectB,
		Path:      filepath.Base(projectB),
		Evener:    appwire.EvenerThread{Ref: "local:" + sessionID},
	}
	merged, err := mergePastMetadataForList(context.Background(), cfg, appwire.LocalSourceID, live)
	if err != nil {
		t.Fatalf("mergePastMetadataForList: %v", err)
	}
	if got, want := merged.Path, filepath.Base(projectA); got != want {
		t.Fatalf("merged live Path = %q, want home label %q", got, want)
	}
	if merged.ProjectDir != projectA {
		t.Fatalf("merged live ProjectDir = %q, want project home %q", merged.ProjectDir, projectA)
	}
	if merged.GitInfo == nil || merged.GitInfo.OriginURL != meta.ProjectGitOriginURL || merged.GitInfo.Branch != "" {
		t.Fatalf("merged live GitInfo = %+v, want home origin %q without the runtime repository's branch", merged.GitInfo, meta.ProjectGitOriginURL)
	}
	if !appThreadMatches(merged, appwire.ThreadListParams{SearchTerm: projectA}) {
		t.Fatalf("thread list search did not match project home %q in %+v", projectA, merged)
	}
}

func TestThreadProjectionKeepsBranchForSameRepoResume(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	projectA := filepath.Join(t.TempDir(), "project-a")
	projectB := filepath.Join(t.TempDir(), "project-b")
	for _, dir := range []string{projectA, projectB} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	meta.ProjectDir = projectA
	meta.ProjectGitOriginURL = "git@github.com:owner/home-a.git"
	meta.EnvInfo.WorkingDir = projectB
	meta.EnvInfo.GitBranch = "topic"
	meta.EnvInfo.GitOriginURL = "https://github.com/owner/home-a.git"
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}

	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].GitInfo == nil {
		t.Fatalf("thread list = %+v, want one row with paired home GitInfo", response.Data)
	}
	if got, want := *response.Data[0].GitInfo, (appwire.GitInfo{Branch: "topic", OriginURL: meta.ProjectGitOriginURL}); got != want {
		t.Fatalf("thread list GitInfo = %+v, want %+v for same-repository checkout", got, want)
	}

	thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead = (%t, %v), want detail", ok, err)
	}
	if thread.GitInfo == nil || thread.GitInfo.Branch != "topic" || thread.GitInfo.OriginURL != meta.ProjectGitOriginURL {
		t.Fatalf("thread read GitInfo = %+v, want home origin %q with branch topic", thread.GitInfo, meta.ProjectGitOriginURL)
	}
}
