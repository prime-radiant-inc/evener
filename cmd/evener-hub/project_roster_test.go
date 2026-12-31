package hub

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

// projectRosterHub is a hub whose tree holds one own project row per directory
// in repositories, keyed the way the tree keys a session working there, and
// whose roster lists entries.
func projectRosterHub(t *testing.T, repositories map[string]string, entries ...hubcore.LiveEntry) *sessionOperations {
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
	o := peerOperations(t, entries...)
	o.navigation = newTestNavigationService(t, source)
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
		if project.WorkingDir == "" || project.Source != "" {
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
