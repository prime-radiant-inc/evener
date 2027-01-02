package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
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

type barrierThreadListSource struct {
	*scriptedAppSource
	started chan<- struct{}
	release <-chan struct{}
	current *int32
	maximum *int32
}

func (s *barrierThreadListSource) ListThreads(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	if s.current != nil {
		current := atomic.AddInt32(s.current, 1)
		defer atomic.AddInt32(s.current, -1)
		for {
			maximum := atomic.LoadInt32(s.maximum)
			if current <= maximum || atomic.CompareAndSwapInt32(s.maximum, maximum, current) {
				break
			}
		}
	}
	s.started <- struct{}{}
	<-s.release
	return appwire.ThreadListResponse{Data: []appwire.Thread{s.thread}}, nil
}

type cancelableThreadListSource struct {
	*scriptedAppSource
	started chan<- struct{}
	done    chan<- struct{}
}

type failingThreadListSource struct {
	*scriptedAppSource
	err error
}

func (s *failingThreadListSource) ListThreads(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	return appwire.ThreadListResponse{}, s.err
}

func (s *cancelableThreadListSource) ListThreads(ctx context.Context, _ appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	s.started <- struct{}{}
	<-ctx.Done()
	s.done <- struct{}{}
	return appwire.ThreadListResponse{}, ctx.Err()
}

func TestHubThreadListQueriesSourcesInParallelAndPreservesOrder(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	sources := appsource.NewRegistry()
	sources.Add(&barrierThreadListSource{scriptedAppSource: &scriptedAppSource{id: "first", thread: appwire.Thread{ID: "first-thread", Source: "first"}}, started: started, release: release})
	sources.Add(&barrierThreadListSource{scriptedAppSource: &scriptedAppSource{id: "second", thread: appwire.Thread{ID: "second-thread", Source: "second"}}, started: started, release: release})

	result := make(chan appwire.ThreadListResponse, 1)
	errors := make(chan error, 1)
	go func() {
		response, err := hubThreadListWithSourceTimeout(context.Background(), hubcore.WebConfig{}, sources, appwire.ThreadListParams{}, time.Hour)
		result <- response
		errors <- err
	}()
	for range 2 {
		<-started
	}
	close(release)
	if err := <-errors; err != nil {
		t.Fatal(err)
	}
	response := <-result
	if len(response.Data) != 2 || response.Data[0].ID != "first-thread" || response.Data[1].ID != "second-thread" {
		t.Fatalf("threads=%+v, want source order", response.Data)
	}
}

func TestHubThreadListCancellationReleasesSourceWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{}, 1)
	done := make(chan struct{}, 1)
	sources := appsource.NewRegistry()
	sources.Add(&cancelableThreadListSource{scriptedAppSource: &scriptedAppSource{id: "blocked"}, started: entered, done: done})
	result := make(chan error, 1)
	go func() {
		_, err := hubThreadListWithSourceTimeout(ctx, hubcore.WebConfig{}, sources, appwire.ThreadListParams{}, time.Hour)
		result <- err
	}()
	<-entered
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("hubThreadList error=%v, want context cancellation", err)
	}
	<-done
}

func TestHubThreadListBoundsConcurrentSourcesAndKeepsOptionalErrors(t *testing.T) {
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	var current, maximum int32
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	sources := appsource.NewRegistry()
	for i := range 6 {
		sources.Add(&barrierThreadListSource{scriptedAppSource: &scriptedAppSource{id: fmt.Sprintf("source-%d", i), thread: appwire.Thread{ID: fmt.Sprintf("thread-%d", i)}}, started: started, release: release, current: &current, maximum: &maximum})
	}
	result := make(chan appwire.ThreadListResponse, 1)
	go func() {
		response, _ := hubThreadListWithSourceTimeout(context.Background(), hubcore.WebConfig{}, sources, appwire.ThreadListParams{}, time.Hour)
		result <- response
	}()
	for range threadListSourceWorkers {
		<-started
	}
	releaseOnce.Do(func() { close(release) })
	response := <-result
	if len(response.Data) != 6 {
		t.Fatalf("threads=%d, want 6", len(response.Data))
	}
	if maximum > threadListSourceWorkers {
		t.Fatalf("maximum concurrent sources=%d, want <=%d", maximum, threadListSourceWorkers)
	}
}

func TestHubThreadListZeroSourceTimeoutPreservesOptionalAndExplicitErrors(t *testing.T) {
	sources := appsource.NewRegistry()
	sources.Add(&cancelableThreadListSource{
		scriptedAppSource: &scriptedAppSource{id: "optional-expired"},
		started:           make(chan struct{}, 2),
		done:              make(chan struct{}, 2),
	})
	response, err := hubThreadListWithSourceTimeout(context.Background(), hubcore.WebConfig{}, sources, appwire.ThreadListParams{}, 0)
	if err != nil || len(response.Data) != 0 {
		t.Fatalf("optional expired source response=%+v err=%v, want empty success", response, err)
	}
	params := appwire.ThreadListParams{SourceIDs: []string{"optional-expired"}}
	_, err = hubThreadListWithSourceTimeout(context.Background(), hubcore.WebConfig{}, sources, params, 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("explicit expired source error=%v, want deadline exceeded", err)
	}
}

func TestHubThreadListOptionalAndExplicitSourceErrors(t *testing.T) {
	sources := appsource.NewRegistry()
	sources.Add(&scriptedAppSource{id: "healthy", thread: appwire.Thread{ID: "healthy-thread", Source: "healthy"}})
	sources.Add(&failingThreadListSource{scriptedAppSource: &scriptedAppSource{id: "optional"}, err: context.DeadlineExceeded})
	if response, err := hubThreadListWithSourceTimeout(context.Background(), hubcore.WebConfig{}, sources, appwire.ThreadListParams{}, time.Second); err != nil ||
		len(response.Data) != 1 || response.Data[0].ID != "healthy-thread" {
		t.Fatalf("optional mid-list error response=%+v err=%v, want the healthy source's row only", response, err)
	}
	params := appwire.ThreadListParams{SourceIDs: []string{"optional"}}
	if _, err := hubThreadListWithSourceTimeout(context.Background(), hubcore.WebConfig{}, sources, params, time.Second); err == nil {
		t.Fatal("explicit source error was swallowed")
	}
}

// TestPastEntryThreadSkeletonUsesTheRowOnly proves a roster row is projected
// from the resident row alone: the state directory has no readable detail, so a
// skeleton that loaded meta.json would fail instead of returning the row.
func TestPastEntryThreadSkeletonUsesTheRowOnly(t *testing.T) {
	entry := hubcore.NewPastEntryFromMeta(schema.SessionMeta{ID: "session-1", Manager: true, ProjectManager: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/project"}}, "/path-that-must-not-be-opened")
	thread, err := pastEntryThreadSkeleton(context.Background(), hubcore.WebConfig{}, entry)
	if err != nil {
		t.Fatalf("row projection: %v", err)
	}
	if thread.ID != entry.Row().ID || thread.CWD != entry.Row().WorkingDir || !thread.Evener.Manager || !thread.Evener.ProjectManager {
		t.Fatalf("row projection=%+v, want the resident row", thread)
	}
}

func TestHubThreadListEmptyDataIsArray(t *testing.T) {
	response, err := hubThreadList(context.Background(), hubcore.WebConfig{}, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if response.Data == nil || len(response.Data) != 0 {
		t.Fatalf("thread list data = %#v, want non-nil empty slice", response.Data)
	}
	wire, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("marshal thread list: %v", err)
	}
	var decoded struct {
		Data []appwire.Thread `json:"data"`
	}
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatalf("unmarshal thread list: %v", err)
	}
	if decoded.Data == nil || len(decoded.Data) != 0 {
		t.Fatalf("serialized thread list data = %#v, want empty JSON array", decoded.Data)
	}
}

// TestRemoteHostNamesPrefersLiveRegistry pins the round-2 medium: the
// attachment gates classify hosts from the live registry, so a runtime-added
// host is remote exactly like a configured one; the configured entries remain
// the fallback when no registry is threaded.
func TestRemoteHostNamesPrefersLiveRegistry(t *testing.T) {
	reg, err := hostreg.New([]hostreg.Host{{Name: "m4", SSH: "m4.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	if err := reg.Add(hostreg.Host{Name: "side", SSH: "s.example"}); err != nil {
		t.Fatalf("reg.Add: %v", err)
	}
	names := remoteHostNames(hubcore.WebConfig{RemoteHostRegistry: reg})
	if len(names) != 2 {
		t.Fatalf("remoteHostNames over the live registry = %v, want m4 and the runtime-added side", names)
	}
	if _, ok := names["m4"]; !ok {
		t.Fatalf("remoteHostNames = %v, want m4", names)
	}
	if _, ok := names["side"]; !ok {
		t.Fatalf("remoteHostNames = %v, want the runtime-added host classified remote", names)
	}
	// Without a registry the configured entries are the set.
	fallback := remoteHostNames(hubcore.WebConfig{RemoteHosts: []hostreg.Host{{Name: "m4"}}})
	if len(fallback) != 1 {
		t.Fatalf("remoteHostNames fallback = %v, want only the configured entry", fallback)
	}
	if _, ok := fallback["m4"]; !ok {
		t.Fatalf("remoteHostNames fallback = %v, want m4", fallback)
	}
	if got := remoteHostNames(hubcore.WebConfig{}); got != nil {
		t.Fatalf("remoteHostNames over an empty cfg = %v, want nil", got)
	}
}

func TestNormalizeThreadListStatusFilter(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"active", appwire.ThreadStatusActive},
		{"ACTIVE", appwire.ThreadStatusActive},
		{"notloaded", appwire.ThreadStatusNotLoaded},
		{"systemerror", appwire.ThreadStatusSystemError},
		{"  CuStOm  ", "custom"},
	} {
		if got := normalizeThreadListStatusFilter(tc.in); got != tc.want {
			t.Errorf("normalizeThreadListStatusFilter(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestThreadListSourceIDPrefersTheRowThenItsRefThenTheDefault(t *testing.T) {
	thread := appwire.Thread{
		ID: "id", SessionID: "session", Source: "fallback",
		Evener: appwire.EvenerThread{Ref: appwire.Ref{SourceID: "refsource", ThreadID: "id"}.String()},
	}
	if got := threadListSourceID("default", thread); got != "fallback" {
		t.Fatalf("source with a Source field = %q, want fallback", got)
	}
	thread.Source = ""
	if got := threadListSourceID("default", thread); got != "refsource" {
		t.Fatalf("source from the ref = %q, want refsource", got)
	}
	thread.Evener.Ref = "bad"
	if got := threadListSourceID("default", thread); got != "default" {
		t.Fatalf("source with an unparseable ref = %q, want default", got)
	}
}

func TestThreadListSourceSelection(t *testing.T) {
	params := appwire.ThreadListParams{SourceIDs: []string{"a", "b"}}
	if !sourceAllowedForList("a", params) || sourceAllowedForList("c", params) {
		t.Fatal("a named source list must allow exactly its members")
	}
	if !sourceAllowedForList("c", appwire.ThreadListParams{}) {
		t.Fatal("an empty source list must allow every source")
	}
	if !sourceExplicitlyRequestedForList("b", params) || sourceExplicitlyRequestedForList("c", params) {
		t.Fatal("explicit requests must match exactly the named sources")
	}
	if sourceExplicitlyRequestedForList("c", appwire.ThreadListParams{}) {
		t.Fatal("an empty source list requests no source explicitly")
	}
	if got := threadListSourceKey("local", "id"); got != (appwire.Ref{SourceID: "local", ThreadID: "id"}).String() {
		t.Fatalf("source key = %q", got)
	}
	if got := threadListSourceKey("local", ""); got != "" {
		t.Fatalf("source key without a thread id = %q, want empty", got)
	}
}

func TestAppThreadMatchesFiltersAndSearchesRowText(t *testing.T) {
	thread := appwire.Thread{
		ID: "id", SessionID: "sid", Name: "Name", Preview: "Preview", CWD: "/work", Path: "/path",
		ModelProvider: "Provider", Source: "local",
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{Profile: "Profile"},
	}
	for _, tc := range []struct {
		name   string
		params appwire.ThreadListParams
		want   bool
	}{
		{"no filter", appwire.ThreadListParams{}, true},
		{"search, source and status together", appwire.ThreadListParams{SearchTerm: "preview", SourceIDs: []string{"local"}, Statuses: []string{"ACTIVE"}}, true},
		{"search matches the profile", appwire.ThreadListParams{SearchTerm: "profile"}, true},
		{"search ignores case and padding", appwire.ThreadListParams{SearchTerm: "  PREVIEW "}, true},
		{"search misses", appwire.ThreadListParams{SearchTerm: "absent-suffix"}, false},
		{"other status", appwire.ThreadListParams{Statuses: []string{"idle"}}, false},
		{"other source", appwire.ThreadListParams{SourceIDs: []string{"remote"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := appThreadMatches(thread, tc.params); got != tc.want {
				t.Fatalf("appThreadMatches = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestThreadListLiveMergeSkipsSavedRowConstruction proves the live-row merge
// never pays for the saved row's construction. Every live row's saved entry
// would otherwise run the full construction — including this seam's
// persisted-note file read — for fields the merge discards (#4692's list-path
// twin). The saved-only rows beyond the live set keep the full construction
// and its note read: only those may reach the seam.
func TestThreadListLiveMergeSkipsSavedRowConstruction(t *testing.T) {
	const liveRows, savedOnlyRows = 3, 2
	cfg := benchThreadListHub(t, liveRows, savedOnlyRows)

	previous := readPersistedHumanNote
	var reads atomic.Int32
	readPersistedHumanNote = func(stateDir, sessionID string) (string, bool, error) {
		reads.Add(1)
		return previous(stateDir, sessionID)
	}
	t.Cleanup(func() { readPersistedHumanNote = previous })

	sources := newHubSourceRegistry(cfg)
	if _, err := hubThreadList(context.Background(), cfg, sources, appwire.ThreadListParams{SourceIDs: []string{"local"}, IncludeSubagents: true}); err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if got := reads.Load(); got != savedOnlyRows {
		t.Fatalf("persisted-note reads = %d, want %d (only the saved-only rows construct; the %d live merges must not)", got, savedOnlyRows, liveRows)
	}
}

// The index answers a saved row's text search against the full prompt, so
// thread/list must not repeat a literal phrase filter over the bounded title:
// the newest index match takes the page.
func TestThreadListPastSearchTrustsTheIndexMatchOrder(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "projects", "project-search-0000000000")
	if err := os.MkdirAll(filepath.Join(project, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	olderID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	newerID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0).UTC()
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{
		ID: olderID, Name: "Auth cleanup", CreatedAt: base, UpdatedAt: base,
	}); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{
		ID: newerID, Name: "Preauthorization migration and cleanup",
		CreatedAt: base.Add(time.Second), UpdatedAt: base.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	cfg := hubcore.WebConfig{Past: idx}
	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{
		SearchTerm: "auth cleanup", Limit: 1,
	})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].ID != newerID {
		t.Fatalf("thread list ids = %v, want the newest index match %s", threadListIDsOf(response.Data), newerID)
	}
}

func threadListIDsOf(threads []appwire.Thread) []string {
	ids := make([]string, 0, len(threads))
	for _, thread := range threads {
		ids = append(ids, thread.ID)
	}
	return ids
}

// The past search returns one ordered match sequence. The page is cut from that
// one sequence without another search: a limit of two over five matches must
// run Search once, and the page keeps the single-call order.
func TestThreadListPastSearchFetchesTheMatchSequenceOnce(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "projects", "project-search-0000000000")
	if err := os.MkdirAll(filepath.Join(project, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	names := []string{
		"Preauthorization migration and cleanup", // newest; per-term match only
		"Auth migration; cleanup notes",          // per-term match only
		"Auth cleanup first",                     // the phrase filter admits
		"Preauthenticated cleanup window",        // per-term match only
		"Auth cleanup third",                     // the phrase filter admits
	}
	ids := make([]string, len(names))
	base := time.Unix(1_700_000_000, 0).UTC()
	for n, name := range names {
		id, err := identifier.NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		ids[n] = id
		stamp := base.Add(-time.Duration(n) * time.Second)
		if err := schema.SaveSessionMeta(project, schema.SessionMeta{
			ID: id, Name: name, CreatedAt: stamp, UpdatedAt: stamp,
		}); err != nil {
			t.Fatal(err)
		}
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	var sequence []string
	for _, entry := range idx.Search("auth cleanup", math.MaxInt, 0) {
		sequence = append(sequence, entry.Row().ID)
	}
	if !slices.Equal(sequence, ids) {
		t.Fatalf("search sequence = %v, want the newest-first rows %v", sequence, ids)
	}
	var offsets []int
	idx.SetSearchProbeForTest(func(_, offset int) { offsets = append(offsets, offset) })
	response, err := hubThreadList(context.Background(), hubcore.WebConfig{Past: idx}, appsource.NewRegistry(), appwire.ThreadListParams{
		SearchTerm: "auth cleanup", Limit: 2,
	})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(offsets) != 1 {
		t.Fatalf("past searches = %d (offsets %v), want one fetch for the whole match sequence", len(offsets), offsets)
	}
	if got, want := threadListIDsOf(response.Data), []string{ids[0], ids[1]}; !slices.Equal(got, want) {
		t.Fatalf("thread list ids = %v, want the first matches in sequence order %v", got, want)
	}
}

// pastIndexFixture saves one indexed session and returns its index, state
// directory and id.
func pastIndexFixture(t *testing.T) (*hubcore.PastIndex, string, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-0123456789")
	id := "02wMz5Txv1C3Hut0M8GCeB"
	meta := schema.SessionMeta{
		ID: id, Name: "Past title", ProfileID: "openai", Model: "gpt-5",
		CreatedAt: time.Unix(1_700_000_000, 0), UpdatedAt: time.Unix(1_700_000_100, 0),
		EnvInfo: schema.EnvironmentInfo{WorkingDir: filepath.Join(root, "work")}, TurnCount: 3,
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	return past, stateDir, id
}

func TestMergePastMetadataFillsOnlyWhatTheLiveRowLacks(t *testing.T) {
	past, _, id := pastIndexFixture(t)
	cfg := hubcore.WebConfig{Past: past}
	ctx := context.Background()

	live := appwire.Thread{ID: id, Preview: id, Path: ".", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}}
	got, err := mergePastMetadataForList(ctx, cfg, "local", live)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Past title" || got.CWD == "" || got.Evener.Ref != "local:"+id {
		t.Fatalf("thin live row merged to %+v, want the saved name, working directory and ref", got)
	}

	full := appwire.Thread{ID: id, SessionID: "keep", Preview: "kept preview", Name: "keep", ModelProvider: "keep", Path: "keep", CWD: "keep", Source: "local", Evener: appwire.EvenerThread{Ref: "local:" + id, Profile: "keep"}}
	got, err = mergePastMetadataForList(ctx, cfg, "local", full)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "keep" || got.CWD != "keep" || got.Preview != "kept preview" || got.Evener.Profile != "keep" {
		t.Fatalf("a complete live row was overwritten: %+v", got)
	}

	got, err = mergePastMetadataForList(ctx, cfg, "local", appwire.Thread{SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != id || got.Name != "Past title" {
		t.Fatalf("row known only by session id merged to %+v, want the saved id and name", got)
	}
}

func TestMergePastMetadataLeavesRowsWithoutALocalSavedSessionUntouched(t *testing.T) {
	past, _, id := pastIndexFixture(t)
	live := appwire.Thread{ID: id, Preview: id, Path: ".", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}}
	for _, tc := range []struct {
		name     string
		cfg      hubcore.WebConfig
		sourceID string
		live     appwire.Thread
	}{
		{"no past index", hubcore.WebConfig{}, "local", live},
		{"remote source", hubcore.WebConfig{Past: past}, "remote", live},
		{"unknown id", hubcore.WebConfig{Past: past}, "local", appwire.Thread{ID: "missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mergePastMetadataForList(context.Background(), tc.cfg, tc.sourceID, tc.live)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.live) {
				t.Fatalf("merged = %+v, want the live row unchanged: %+v", got, tc.live)
			}
		})
	}
}

func TestLiveThreadCanMergeLocalPastOnlyForLocalRows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		thread appwire.Thread
		want   bool
	}{
		{"no source information", appwire.Thread{}, true},
		{"local source", appwire.Thread{Source: "local"}, true},
		{"remote source", appwire.Thread{Source: "remote"}, false},
		{"local ref", appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:x"}}, true},
		{"remote ref", appwire.Thread{Evener: appwire.EvenerThread{Ref: "remote:x"}}, false},
		{"unparseable ref", appwire.Thread{Evener: appwire.EvenerThread{Ref: "bad"}}, false},
		{"ref wins over source", appwire.Thread{Source: "remote", Evener: appwire.EvenerThread{Ref: "local:x"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := liveThreadCanMergeLocalPast(tc.thread); got != tc.want {
				t.Fatalf("liveThreadCanMergeLocalPast = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHubThreadListMergesSavedTitleIntoALiveRowAndFiltersBySource(t *testing.T) {
	past, _, id := pastIndexFixture(t)
	cfg := hubcore.WebConfig{Past: past}
	live := appwire.Thread{ID: id, Preview: id, Source: "local", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}}
	registry := appsource.NewRegistry()
	registry.Add(&scriptedAppSource{id: "local", thread: live})

	resp, err := hubThreadList(context.Background(), cfg, registry, appwire.ThreadListParams{SearchTerm: "past", Statuses: []string{"idle"}, SourceIDs: []string{"local"}, Limit: 1})
	if err != nil || len(resp.Data) != 1 || resp.Data[0].Name != "Past title" {
		t.Fatalf("search for the saved title = %+v, %v, want the one live row carrying it", resp, err)
	}
	resp, err = hubThreadList(context.Background(), cfg, registry, appwire.ThreadListParams{SourceIDs: []string{"other"}})
	if err != nil || len(resp.Data) != 0 {
		t.Fatalf("list of an unrelated source = %+v, %v, want no rows", resp, err)
	}
}

// A thread/list request stamps every row it merges, but the roster answers
// those rows ask are the request's: one publication serves the whole response.
// Counting the package's listing seam — the scan liveDaemonForThread falls
// back to for a thread that is not a live daemon's current session — pins that
// the request resolves the roster once. Saved-only rows are the ones that
// miss, so their count is what a per-row shape multiplies.
func TestThreadListResolvesRosterAnswersOncePerRequest(t *testing.T) {
	const liveRows, savedOnlyRows = 200, 50
	cfg := benchThreadListHub(t, liveRows, savedOnlyRows)
	sources := newHubSourceRegistry(cfg)
	params := appwire.ThreadListParams{SourceIDs: []string{"local"}, IncludeSubagents: true}

	var scans atomic.Int64
	previous := hubRosterList
	hubRosterList = func(r *hubcore.Roster) []hubcore.LiveEntry {
		scans.Add(1)
		return previous(r)
	}
	t.Cleanup(func() { hubRosterList = previous })

	response, err := hubThreadList(context.Background(), cfg, sources, params)
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) == 0 {
		t.Fatal("hubThreadList returned no rows")
	}
	if got := scans.Load(); got > 1 {
		t.Fatalf("one thread/list request over %d rows scanned the roster listing %d times; the request's roster answers must be resolved once, not once per row", len(response.Data), got)
	}
}

// The ACP probe that decides whether a merged row keeps its negotiated
// capabilities must answer from the request's publication. A live roster read
// could authorize mutations from a publication the rest of the row did not
// come from — for a delegate the roster published after the request captured
// its facts, that turns archive resume off for a row the hub cannot vouch for.
func TestACPMergeProbesTheBoundPublication(t *testing.T) {
	cfg, id := savedACPMCPThread(t, true)
	cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry:             rendezvous.Entry{SourceID: "local", ThreadID: id, SessionID: id},
		SessionID:         id,
		CapabilitiesKnown: true,
	})
	live := appwire.Thread{
		ID:        id,
		SessionID: id,
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: appwire.LocalRef(id).String()},
	}
	probed, err := mergePastMetadataForList(withHubThreadFacts(t.Context(), requestThreadFacts(cfg)), cfg, "local", live)
	if err != nil {
		t.Fatalf("merge a row whose bound publication knows its owner: %v", err)
	}
	if probed.Evener.ResumeRequired {
		t.Fatalf("a row whose bound publication knows its owner was forced into archive resume: %+v", probed.Evener)
	}
	stale := cfg
	stale.Roster = hubcore.NewRosterWithEntries()
	unprobed, err := mergePastMetadataForList(withHubThreadFacts(t.Context(), requestThreadFacts(stale)), cfg, "local", live)
	if err != nil {
		t.Fatalf("merge a row whose bound publication lacks its owner: %v", err)
	}
	if !unprobed.Evener.ResumeRequired || !unprobed.Evener.Capabilities.PageBefore {
		t.Fatalf("a row whose bound publication cannot establish its owner kept mutation capabilities: %+v", unprobed.Evener)
	}
}

// publishingChildSource publishes a daemon that runs one child as part of
// answering a list, the way a parent daemon can start a delegate while the
// hub is collecting its sources.
type publishingChildSource struct {
	*scriptedAppSource
	publish func()
}

func (s *publishingChildSource) ListThreads(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	s.publish()
	return s.scriptedAppSource.ListThreads(context.Background(), appwire.ThreadListParams{})
}

// A row the local source lists must be stamped from the publication the
// request captured after collecting its sources. A delegate the parent daemon
// published while it was listing is a live child then, and the row stays
// daemon-owned and read-only; facts captured before the fan-out would let it
// offer a fork the fork RPC refuses.
func TestDiscoveryStampsADelegatePublishedWhileListing(t *testing.T) {
	runDir := t.TempDir()
	const child = "child-session"
	parent := residentEntryForTest(t, 6401)
	prober := forceStopProberFunc(func(e rendezvous.Entry) hubcore.ProbeResult {
		return hubcore.ProbeResult{
			OK:                 true,
			SessionID:          e.SessionID,
			Status:             "active",
			RunningSubagentIDs: []string{child},
		}
	})
	roster := hubcore.NewRoster(runDir, prober).SetProcessAlive(func(int) bool { return true })
	roster.Refresh()
	cfg := hubcore.WebConfig{RunDir: runDir, Roster: roster, Past: hubcore.NewPastIndex("")}
	sources := appsource.NewRegistry()
	sources.Add(&publishingChildSource{
		scriptedAppSource: &scriptedAppSource{id: "local", thread: appwire.Thread{
			ID:        child,
			SessionID: child,
			Source:    "local",
			Evener:    appwire.EvenerThread{Ref: appwire.LocalRef(child).String()},
		}},
		publish: func() {
			writeRendezvous(t, runDir, parent)
			roster.Refresh()
		},
	})
	if _, _, _, facts, err := hubThreadListForDiscovery(t.Context(), cfg, sources, appwire.ThreadListParams{SourceIDs: []string{"local"}}); err != nil {
		t.Fatalf("discovery over a delegate published while listing: %v", err)
	} else if !facts.subagentActive(child) {
		t.Fatal("discovery stamped its page from a publication older than the rows it listed; a child published during the list must be a live child")
	}
}

// A row from a source that applies the search text itself must survive the
// controller's filter even when its bounded title does not carry the term; a
// source without that contract keeps the literal title filter. The remote
// source is the real RemoteHubSource over a scripted AppWire peer, so the test
// also pins that it advertises the contract and forwards SearchTerm.
func TestThreadListTrustsASourceThatSearchesText(t *testing.T) {
	const term = "щёлк"
	thread := appwire.Thread{
		ID:        "th_remote",
		SessionID: "th_remote",
		Source:    "local",
		Name:      "bounded title",
		Evener:    appwire.EvenerThread{Ref: "local:th_remote"},
	}
	remoteClient, calls := newScriptedRemoteHub(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodThreadList:
			return appwire.ThreadListResponse{Data: []appwire.Thread{thread}}
		default:
			return appwire.EmptyResponse{}
		}
	})
	remote := appsource.NewRemoteHubSource("remote", nil, func(context.Context, string) (*appwire.Client, error) {
		return remoteClient, nil
	})
	for name, tc := range map[string]struct {
		source   appsource.Source
		included bool
	}{
		"source searches text":      {source: remote, included: true},
		"source does not search it": {source: &listThreadSource{id: "remote", thread: thread}, included: false},
	} {
		t.Run(name, func(t *testing.T) {
			sources := appsource.NewRegistry()
			sources.Add(tc.source)
			resp, err := hubThreadList(context.Background(), hubcore.WebConfig{}, sources, appwire.ThreadListParams{
				SearchTerm: term,
			})
			if err != nil {
				t.Fatalf("hubThreadList: %v", err)
			}
			found := len(resp.Data) == 1 && resp.Data[0].ID == thread.ID
			if found != tc.included {
				t.Fatalf("thread list data = %+v, want included=%v", resp.Data, tc.included)
			}
			if !tc.included {
				return
			}
			forwarded := scriptedRemoteHubParams[appwire.ThreadListParams](t, calls(), appwire.MethodThreadList)
			if len(forwarded) != 1 || forwarded[0].SearchTerm != term {
				t.Fatalf("forwarded thread/list params = %+v, want SearchTerm %q", forwarded, term)
			}
		})
	}
}

// A live local row carries only its bounded title, so the controller cannot
// re-run the text filter over it. The index still answers the query against
// the full prompt, and the row must be admitted through that answer.
func TestThreadListFindsALiveLocalPromptMatchBeyondTheTitle(t *testing.T) {
	const term = "щёлк"
	root := t.TempDir()
	project := filepath.Join(root, "projects", "project-live-0000000000")
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{
		ID:             mustSessionID(t),
		OriginalPrompt: strings.Repeat("filler words before the interesting part ", 10) + term,
		UpdatedAt:      time.Unix(1_700_000_000, 0).UTC(),
	}); err != nil {
		t.Fatalf("save meta: %v", err)
	}
	idx := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(root, "projects", "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	id := idx.Rows()[0].ID
	live := appwire.Thread{
		ID:        id,
		SessionID: id,
		Source:    appwire.LocalSourceID,
		Name:      "bounded title",
		Evener:    appwire.EvenerThread{Ref: "local:" + id},
	}
	sources := appsource.NewRegistry()
	sources.Add(&listThreadSource{id: appwire.LocalSourceID, thread: live})
	resp, err := hubThreadList(context.Background(), hubcore.WebConfig{Past: idx}, sources, appwire.ThreadListParams{
		SearchTerm: term,
	})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != id {
		t.Fatalf("thread list data = %+v, want the live row %s admitted by its prompt match", resp.Data, id)
	}
}
