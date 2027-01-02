package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

// projectsNavigation is a navigation service whose tree holds one own project
// row per directory in repositories, keyed the way the tree keys a session
// working there.
func projectsNavigation(t *testing.T, repositories map[string]string) *NavigationService {
	t.Helper()
	return newTestNavigationService(t, projectsNavigationSource(t, repositories))
}

// projectsNavigationSource is the source projectsNavigation builds from, so
// a test can fail or change a running service's next read.
func projectsNavigationSource(t *testing.T, repositories map[string]string) *testNavigationSource {
	t.Helper()
	source := newTestNavigationSource(peerEpoch)
	rows := make([]hubcore.TreeProject, 0, len(repositories))
	for dir, repository := range repositories {
		project := resolvedProject(t, dir)
		rows = append(rows, hubcore.TreeProject{
			Key: project.ID, Name: filepath.Base(dir), WorkingDir: project.CanonicalPath, Repository: repository, Sources: []string{""},
		})
	}
	source.inputs.Tree = hubcore.Tree{Projects: rows}
	return source
}

// projectRosterHub is a hub whose tree holds one own project row per directory
// in repositories, keyed the way the tree keys a session working there, and
// whose roster lists entries.
func projectRosterHub(t *testing.T, repositories map[string]string, entries ...hubcore.LiveEntry) *sessionOperations {
	t.Helper()
	o := peerOperations(t, entries...)
	o.navigation = projectsNavigation(t, repositories)
	return o
}

func resolvedProject(t *testing.T, dir string) identifier.Project {
	t.Helper()
	project, err := identifier.ResolveProject(dir)
	if err != nil {
		t.Fatalf("resolve project %s: %v", dir, err)
	}
	return project
}

// askProjectRoster reads the roster the way a host's hub does, over the bridge
// the answering hub opened to it. The answering hub calls that caller caller-id.
func askProjectRoster(t *testing.T, o *sessionOperations, source, cursor string) appwire.ProjectRosterResponse {
	t.Helper()
	ctx := withHostRoutingOrigin(t.Context(), hostRoutingOriginBridge)
	request := appwire.SessionOperationRequest{Projects: &appwire.ProjectRosterParams{Source: source, Cursor: cursor}}
	response, err := o.answerHub(ctx, "caller-id", request)
	if err != nil {
		t.Fatal(err)
	}
	if response.Projects == nil || response.Actor != (appwire.SessionActor{Kind: "peer"}) {
		t.Fatalf("roster answer = %+v", response)
	}
	return *response.Projects
}

func TestProjectRosterReportsProjectsAndRunningSessions(t *testing.T) {
	t.Parallel()
	shared, alone := t.TempDir(), t.TempDir()
	working := peerEntry(1, "working")
	working.WorkingDir, working.Status, working.AgentNote = shared, appwire.ThreadStatusActive, "Fixing the parser"
	sibling := peerEntry(2, "sibling")
	sibling.WorkingDir = shared
	elsewhere := peerEntry(3, "elsewhere")
	elsewhere.WorkingDir = alone
	crashed := peerEntry(4, "crashed")
	crashed.Crashed = true
	o := projectRosterHub(t, map[string]string{shared: "repo-one", alone: "repo-two"}, working, sibling, elsewhere, crashed)

	roster := askProjectRoster(t, o, "asking", "")

	sharedKey, aloneKey := resolvedProject(t, shared).ID, resolvedProject(t, alone).ID
	projects := map[string]appwire.ProjectRosterProject{}
	for _, project := range roster.Projects {
		if project.WorkingDir == "" {
			t.Errorf("project row = %+v, want this hub's own row with its directory", project)
		}
		projects[project.Key] = project
	}
	if len(projects) != 2 || projects[sharedKey].Repository != "repo-one" || projects[aloneKey].Repository != "repo-two" {
		t.Fatalf("projects = %+v, want both own rows with their repository", roster.Projects)
	}

	if roster.NextCursor != "" {
		t.Fatalf("three running sessions fit one page; nextCursor = %q", roster.NextCursor)
	}
	rows := map[string]appwire.SessionPeer{}
	for _, row := range roster.Sessions {
		rows[row.InstanceID] = row
	}
	if len(rows) != 3 {
		t.Fatalf("sessions = %+v, want one row per running session and none for the crashed one", roster.Sessions)
	}
	row := rows["working"]
	ref, err := appwire.ParseRef(row.Ref)
	if err != nil || ref.SourceID != "asking" || ref.ThreadID != "working" {
		t.Fatalf("working ref = %q, %v; want it under the asking hub's name for this hub", row.Ref, err)
	}
	if row.ProjectKey != sharedKey || row.Repository != "repo-one" || row.CWD != shared || row.Status != appwire.ThreadStatusActive || row.Whiteboard != "" {
		t.Fatalf("working row = %+v", row)
	}
	if sibling := rows["sibling"]; sibling.ProjectKey != sharedKey || sibling.Repository != "repo-one" {
		t.Fatalf("sibling row = %+v, want the project it shares with working", sibling)
	}
	if other := rows["elsewhere"]; other.ProjectKey != aloneKey || other.Repository != "repo-two" {
		t.Fatalf("elsewhere row = %+v, want its own project", other)
	}
}

// A caller follows the cursor over a real bridge until it is empty and sees
// every running session exactly once.
func TestProjectRosterPagesThroughAllSessions(t *testing.T) {
	t.Parallel()
	count := 2*peersPageLimit + 3
	entries := make([]hubcore.LiveEntry, 0, count)
	for n := range count {
		entries = append(entries, peerEntry(n, fmt.Sprintf("s%02d", n)))
	}
	controller := newTestSessionOperations(t, hubcore.WebConfig{HubID: "controller-id"})
	host := projectRosterHub(t, map[string]string{t.TempDir(): "repo-one"}, entries...)
	client := connectHubs(t, controller, "controller-id", host, "alpha")

	seen := map[string]int{}
	var cursor string
	projectRows := 0
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatalf("the roster did not end: %d sessions so far", len(seen))
		}
		var response appwire.SessionOperationResponse
		request := appwire.SessionOperationRequest{Projects: &appwire.ProjectRosterParams{Source: "alpha", Cursor: cursor}}
		if err := client.Request(t.Context(), appwire.MethodHubSessionToolsPeer, request, &response); err != nil {
			t.Fatal(err)
		}
		if response.Projects == nil {
			t.Fatalf("page %d answered %+v without a roster", pages, response)
		}
		page := *response.Projects
		if pages > 0 && len(page.Projects) > 0 {
			t.Fatalf("page %d repeats the project rows: %+v", pages, page.Projects)
		}
		projectRows += len(page.Projects)
		if len(page.Sessions) == 0 || len(page.Sessions) > peersPageLimit {
			t.Fatalf("page %d holds %d sessions", pages, len(page.Sessions))
		}
		for _, row := range page.Sessions {
			seen[row.Ref]++
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if projectRows != 1 {
		t.Fatalf("project rows across pages = %d, want the one row on the first page", projectRows)
	}
	if len(seen) != count {
		t.Fatalf("saw %d sessions, want %d", len(seen), count)
	}
	for ref, times := range seen {
		if times != 1 {
			t.Errorf("%s listed %d times", ref, times)
		}
		if !strings.HasPrefix(ref, "alpha:") {
			t.Errorf("ref %s is not under the name the controller asks by", ref)
		}
	}
}

func TestAnswerHubRefusesProjectsFromNonBridgeCaller(t *testing.T) {
	t.Parallel()
	o := projectRosterHub(t, nil, peerEntry(1, "caller"))
	request := appwire.SessionOperationRequest{Projects: &appwire.ProjectRosterParams{Source: "caller-id"}}
	_, err := o.answerHub(t.Context(), "caller-id", request)
	requireInvalidRequest(t, err)
	// The listing is not bridge-only: the same caller without the bridge
	// origin still lists this hub's sessions, so the refusal is the roster's.
	if _, err := o.answerHub(t.Context(), "caller-id", appwire.SessionOperationRequest{Peers: &appwire.SessionPeersRequest{Source: "caller-id"}}); err != nil {
		t.Fatalf("a direct caller listed: %v", err)
	}
	// A session's own operations never read a hub's roster either.
	_, err = o.Invoke(t.Context(), appwire.ManagerView{Ref: "local:caller", Manager: true}, request)
	requireInvalidRequest(t, err)
}

func requireInvalidRequest(t *testing.T, err error) {
	t.Helper()
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok || wire.Code != appwire.CodeInvalidRequest {
		t.Fatalf("got %v, want an invalid-request refusal", err)
	}
}

// rosterPageFits reports whether a roster page stays inside the bounds the
// bridge holds a session listing to.
func rosterPageFits(t *testing.T, page appwire.ProjectRosterResponse) bool {
	t.Helper()
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	return len(page.Sessions) <= peersPageLimit && len(raw) <= peersPageMaxJSONBytes
}

func TestProjectRosterPagesWithinTheListingByteBound(t *testing.T) {
	t.Parallel()
	// Fewer sessions than one page holds by count, each carrying a working
	// directory wide enough that together they exceed the page's byte bound.
	const count = 20
	entries := make([]hubcore.LiveEntry, 0, count)
	for i := range count {
		entry := peerEntry(i, fmt.Sprintf("wide-%d", i))
		entry.WorkingDir = "/work/" + strings.Repeat("w", 600)
		entries = append(entries, entry)
	}
	o := projectRosterHub(t, nil, entries...)
	seen := map[string]int{}
	pages := 0
	for cursor := ""; ; pages++ {
		page := askProjectRoster(t, o, "caller-id", cursor)
		if !rosterPageFits(t, page) {
			t.Fatalf("page %d holds %d sessions over the bound", pages, len(page.Sessions))
		}
		for _, row := range page.Sessions {
			seen[row.Ref]++
		}
		if page.NextCursor == "" {
			pages++
			break
		}
		cursor = page.NextCursor
	}
	if pages != 2 {
		t.Fatalf("roster came in %d pages, want the byte bound to split it in two", pages)
	}
	if len(seen) != count {
		t.Fatalf("saw %d sessions, want %d", len(seen), count)
	}
	for ref, times := range seen {
		if times != 1 {
			t.Errorf("%s listed %d times", ref, times)
		}
	}
}

func TestProjectRosterWithoutNavigationIsUnavailable(t *testing.T) {
	t.Parallel()
	// A hub built without navigation has no project rows to answer from.
	o := peerOperations(t, peerEntry(1, "working"))
	o.navigation = nil
	ctx := withHostRoutingOrigin(t.Context(), hostRoutingOriginBridge)
	_, err := o.answerHub(ctx, "caller-id", appwire.SessionOperationRequest{Projects: &appwire.ProjectRosterParams{Source: "caller-id"}})
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("got %v, want the roster unavailable without navigation", err)
	}
}

func TestProjectRosterRefusedWhenPeerMessagingIsOff(t *testing.T) {
	t.Parallel()
	o := projectRosterHub(t, nil, peerEntry(1, "working"))
	o.cfg.PeerMessaging = false
	ctx := withHostRoutingOrigin(t.Context(), hostRoutingOriginBridge)
	_, err := o.answerHub(ctx, "caller-id", appwire.SessionOperationRequest{Projects: &appwire.ProjectRosterParams{Source: "caller-id"}})
	roster, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("got %v, want a refusal", err)
	}
	// The listing is the gate's existing answer; the roster refuses alike.
	_, err = o.localPeers(ctx, "local:caller", appwire.SessionPeersRequest{}, treeIndex{}, nil)
	listing, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("the listing answered %v with peer messaging off", err)
	}
	if roster.Code != listing.Code {
		t.Fatalf("roster refused with code %d, want the listing's %d", roster.Code, listing.Code)
	}
}

// Each session is keyed by the project the tree files it under: an indexed
// session by its saved home directory, which survives a worktree it entered
// and lost, and a session launched since the last index fold by the identity
// its live entry carries. A session that resolves to none is left out.
func TestRecordedSessionProjectsKeyEachSessionAsTheTreeDoes(t *testing.T) {
	lost := "/gone/worktree"
	home := identifier.Project{ID: "home-project", CanonicalPath: "/home/checkout"}
	snapshot := navigationSnapshot{
		metas: []schema.SessionMeta{{
			ID: "indexed", WorktreePath: lost, WorktreeRestoreRoot: "/home/checkout",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: lost},
		}},
		localProjects: map[string]identifier.Project{"/home/checkout": home},
		live: []hubcore.LiveEntry{
			{SessionID: "indexed", WorkingDir: lost},
			{SessionID: "fresh", WorkingDir: "/fresh", Project: identifier.Project{ID: "fresh-project"}},
			{SessionID: "unresolved", WorkingDir: "/nowhere"},
		},
	}

	got := snapshot.recordedSessionProjects()

	want := map[string]identifier.Project{"indexed": home, "fresh": {ID: "fresh-project"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("recorded projects = %v, want %v", got, want)
	}
}

func TestRecordedSessionProjectsRequireRemoteEvidence(t *testing.T) {
	project := identifier.Project{ID: "home-project", CanonicalPath: "/src"}
	snapshot := navigationSnapshot{
		metas:    []schema.SessionMeta{{ID: "host:worker", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/src"}}},
		live:     []hubcore.LiveEntry{{SessionID: "host:worker", WorkingDir: "/src", Project: project}},
		projects: map[string]identifier.Project{"/src": project},
	}
	if got := snapshot.recordedSessionProjects(); len(got) != 0 {
		t.Fatalf("host did not confirm the project: %v", got)
	}
}

func TestProjectManagerScheduleProjectResolution(t *testing.T) {
	owner, _, _, caller := managerReadFixture(t)
	managerProjectFixture(t, owner)
	caller.ProjectManager = true
	project, err := owner.managerProject(t.Context(), caller)
	if err != nil || project != (appwire.SessionCallerScope{Repository: "example.org/repo"}) {
		t.Fatalf("manager project = %+v, %v", project, err)
	}
	if scope, manager, err := owner.sessionProject(t.Context(), "remote:shared"); err != nil || manager || scope != project {
		t.Fatalf("archived target = %+v, manager %v, %v", scope, manager, err)
	}
	clone, plain := t.TempDir(), t.TempDir()
	owner.navigation = projectsNavigation(t, map[string]string{clone: project.Repository, plain: ""})
	for dir, want := range map[string]appwire.SessionCallerScope{
		clone: project, plain: {Directory: resolvedProject(t, plain).ID, Host: appwire.LocalSourceID},
	} {
		if scope, err := owner.launchProject(t.Context(), dir); err != nil || scope != want {
			t.Fatalf("launch %s = %+v, %v; want %+v", dir, scope, err, want)
		}
	}
	cfg, id := confirmedStoppedDeletionFixture(t)
	owner.cfg = cfg
	ref := localAppRef(id)
	if _, _, err := owner.sessionProject(t.Context(), ref); err == nil || isTargetDeletedError(err) {
		t.Fatalf("unconfirmed target treated as present or deleted: %v", err)
	}
	markStoppedTargetDeleted(t, cfg, id, hubcore.DeletionStateDeleted)
	if _, _, err := owner.sessionProject(t.Context(), ref); !isTargetDeletedError(err) {
		t.Fatalf("deleted target = %v", err)
	}
}

func newFlatArtifactsSessionID(t *testing.T) string {
	t.Helper()
	sessionID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	return sessionID
}

func writeFlatArtifact(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireFlatArtifactExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("%s should be preserved: %v", filepath.Base(path), err)
	}
}

func requireFlatArtifactGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s after the sweep: %v, want it removed", filepath.Base(path), err)
	}
}

// Deleting a session does not unlink its cross-process meta lock or its
// deletion tombstone: a writer (the daemon) may still hold the lock inode, and
// unlinking it lets that writer recreate the meta through the old inode while
// a new writer locks a fresh one. The tombstone is what stops a writer from
// recreating the meta afterwards.
func TestRemoveFlatProjectSessionArtifactsKeepsMetaLockAndTombstone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionID := newFlatArtifactsSessionID(t)
	metaFile := filepath.Join(dir, sessionID+".meta.json")
	lockFile := filepath.Join(dir, sessionID+schema.SessionMetaLockSuffix)
	tombstoneFile := filepath.Join(dir, sessionID+schema.SessionMetaTombstoneSuffix)
	for _, path := range []string{metaFile, lockFile, tombstoneFile} {
		writeFlatArtifact(t, path)
	}

	if err := removeFlatProjectSessionArtifacts(dir, sessionID); err != nil {
		t.Fatal(err)
	}

	requireFlatArtifactGone(t, metaFile)
	requireFlatArtifactExists(t, lockFile)
	requireFlatArtifactExists(t, tombstoneFile)
}

// The sweep removes files only: a directory whose name starts with the
// session id's prefix is left with its contents.
func TestRemoveFlatProjectSessionArtifactsKeepsPrefixedDirectories(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionID := newFlatArtifactsSessionID(t)
	subDir := filepath.Join(dir, sessionID+".something")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(subDir, "inner.txt")
	writeFlatArtifact(t, inner)
	transcript := filepath.Join(dir, sessionID+schema.SessionTranscriptSuffix)
	writeFlatArtifact(t, transcript)

	if err := removeFlatProjectSessionArtifacts(dir, sessionID); err != nil {
		t.Fatal(err)
	}

	requireFlatArtifactGone(t, transcript)
	requireFlatArtifactExists(t, subDir)
	requireFlatArtifactExists(t, inner)
}

// A malformed session id is refused before anything is listed, so a file
// whose name merely starts with it is left alone.
func TestRemoveFlatProjectSessionArtifactsRejectsMalformedSessionIDs(t *testing.T) {
	t.Parallel()
	for _, badID := range []string{"invalid", "invalid session id with spaces", ""} {
		t.Run(badID, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			artifact := filepath.Join(dir, badID+".transcript.jsonl")
			writeFlatArtifact(t, artifact)

			if err := removeFlatProjectSessionArtifacts(dir, badID); err == nil {
				t.Fatalf("session id %q was accepted", badID)
			}
			requireFlatArtifactExists(t, artifact)
		})
	}
}

// An attention checkpoint written while its session is being deleted goes with
// the session: it repeats messages from the transcript. It swaps the removal
// hook for the whole process, so it does not run in parallel.
func TestRemoveFlatProjectSessionArtifactsRemovesACheckpointWrittenMeanwhile(t *testing.T) {
	dir := t.TempDir()
	sessionID := newFlatArtifactsSessionID(t)
	transcript := filepath.Join(dir, sessionID+schema.SessionTranscriptSuffix)
	checkpoint := transcript + schema.SessionAttentionCheckpointSuffix
	writeFlatArtifact(t, transcript)
	remove := removeProjectSessionFile
	t.Cleanup(func() { removeProjectSessionFile = remove })
	removeProjectSessionFile = func(path string) error {
		if path == transcript {
			writeFlatArtifact(t, checkpoint)
		}
		return remove(path)
	}

	if err := removeFlatProjectSessionArtifacts(dir, sessionID); err != nil {
		t.Fatal(err)
	}

	requireFlatArtifactGone(t, transcript)
	requireFlatArtifactGone(t, checkpoint)
}

// Only the deleted session's own dotted artifacts go: another session's
// files, and files that merely share its characters, stay.
func TestRemoveFlatProjectSessionArtifactsKeepsFilesOfOtherNames(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionID := newFlatArtifactsSessionID(t)
	otherSession := filepath.Join(dir, newFlatArtifactsSessionID(t)+schema.SessionTranscriptSuffix)
	sharedPrefix := filepath.Join(dir, sessionID+"-notes.txt")
	unrelated := filepath.Join(dir, "operator-notes.txt")
	transcript := filepath.Join(dir, sessionID+schema.SessionTranscriptSuffix)
	for _, path := range []string{otherSession, sharedPrefix, unrelated, transcript} {
		writeFlatArtifact(t, path)
	}

	if err := removeFlatProjectSessionArtifacts(dir, sessionID); err != nil {
		t.Fatal(err)
	}

	requireFlatArtifactGone(t, transcript)
	requireFlatArtifactExists(t, otherSession)
	requireFlatArtifactExists(t, sharedPrefix)
	requireFlatArtifactExists(t, unrelated)
}
