package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
)

var peerEpoch = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// peerEntry is a running root session; a higher n started later.
func peerEntry(n int, id string) hubcore.LiveEntry {
	return hubcore.LiveEntry{
		Entry: rendezvous.Entry{
			PID: 1000 + n, SourceID: "local", ThreadID: id, SessionID: id, InstanceID: id,
			WorkspaceRef: "local:" + id, WorkingDir: "/work/" + id, StartedAt: peerEpoch.Add(time.Duration(n) * time.Minute),
		},
		SessionID: id,
		Status:    appwire.ThreadStatusIdle,
	}
}

// peerOperations is a hub with a tree and a roster listing entries.
func peerOperations(t *testing.T, entries ...hubcore.LiveEntry) *sessionOperations {
	t.Helper()
	o := &sessionOperations{cfg: testWebConfig(t, hubcore.WebConfig{
		HubID: "hub-test", PeerMessaging: true, Roster: hubcore.NewRosterWithEntries(entries...),
	})}
	o.navigation = newTestNavigationService(t, newTestNavigationSource(peerEpoch))
	return o
}

func listPeers(t *testing.T, o *sessionOperations, request appwire.SessionPeersRequest) appwire.SessionPeersResponse {
	t.Helper()
	response, err := o.Invoke(t.Context(), appwire.ManagerView{Ref: "local:caller"}, appwire.SessionOperationRequest{Peers: &request})
	if err != nil {
		t.Fatal(err)
	}
	if response.Peers == nil {
		t.Fatalf("no peers in %+v", response)
	}
	return *response.Peers
}

func peerRefs(response appwire.SessionPeersResponse) []string {
	refs := []string{}
	for _, peer := range response.Peers {
		refs = append(refs, peer.Ref)
	}
	return refs
}

func TestPeersListsOtherRunningSessions(t *testing.T) {
	t.Parallel()
	busy := peerEntry(2, "busy")
	busy.Status = appwire.ThreadStatusActive
	busy.AgentNote = "Fixing the scroll jump\nNow: testing"
	busy.Tasks = &appwire.TaskAggregate{Total: 5, Done: 3, Current: &appwire.TaskSummary{Description: "Add a test"}}
	crashed := peerEntry(3, "crashed")
	crashed.Crashed = true
	o := peerOperations(t, peerEntry(1, "caller"), busy, crashed, peerEntry(0, "older"))

	got := listPeers(t, o, appwire.SessionPeersRequest{})
	if refs := peerRefs(got); !slices.Equal(refs, []string{"local:busy", "local:older"}) {
		t.Fatalf("peers = %v, want the other running sessions, newest first", refs)
	}
	row := got.Peers[0]
	if row.Project != "busy" || row.CWD != "/work/busy" || row.Status != appwire.ThreadStatusActive || row.Whiteboard != busy.AgentNote {
		t.Fatalf("row = %+v", row)
	}
	if row.Tasks == nil || *row.Tasks != (appwire.SessionPeerTasks{Done: 3, Total: 5, Current: "Add a test"}) {
		t.Fatalf("tasks = %+v", row.Tasks)
	}
}

func TestPeersSearchMatchesWhatRowsShow(t *testing.T) {
	t.Parallel()
	noted := peerEntry(1, "noted")
	noted.AgentNote = "Rewriting TranscriptHistory"
	noted.Status = appwire.ThreadStatusActive
	placed := peerEntry(2, "placed")
	placed.WorkingDir = "/src/Serpent"
	o := peerOperations(t, noted, placed)
	for search, want := range map[string][]string{
		"transcripthistory": {"local:noted"},
		"serpent":           {"local:placed"},
		"/WORK/noted":       {"local:noted"},
		"active":            {"local:noted"},
		"absent":            {},
	} {
		if refs := peerRefs(listPeers(t, o, appwire.SessionPeersRequest{Search: search})); !slices.Equal(refs, want) {
			t.Errorf("search %q = %v, want %v", search, refs, want)
		}
	}
}

func TestPeersPagesResumeAfterACursorRowExits(t *testing.T) {
	t.Parallel()
	var entries []hubcore.LiveEntry
	for n := range 26 {
		entries = append(entries, peerEntry(n, fmt.Sprintf("s%02d", n)))
	}
	first := listPeers(t, peerOperations(t, entries...), appwire.SessionPeersRequest{})
	if len(first.Peers) != 25 || first.NextCursor == "" {
		t.Fatalf("first page = %d rows, cursor %q", len(first.Peers), first.NextCursor)
	}
	// The newest rows sort first, so the page's last row is s01.
	withoutCursorRow := slices.Delete(slices.Clone(entries), 1, 2)
	for name, roster := range map[string][]hubcore.LiveEntry{"unchanged": entries, "cursor row exited": withoutCursorRow} {
		second := listPeers(t, peerOperations(t, roster...), appwire.SessionPeersRequest{Cursor: first.NextCursor})
		if refs := peerRefs(second); !slices.Equal(refs, []string{"local:s00"}) || second.NextCursor != "" {
			t.Errorf("%s: second page = %v, cursor %q", name, refs, second.NextCursor)
		}
	}
}

// A session that moved to another worktree or switched branches is described
// where it is now, not where it started.
func TestPeersDescribeWhereASessionWorksNow(t *testing.T) {
	t.Parallel()
	moved := peerEntry(1, "moved")
	moved.CurrentWorkingDir = t.TempDir()
	canonical, err := filepath.EvalSymlinks(moved.CurrentWorkingDir)
	if err != nil {
		t.Fatal(err)
	}
	o := peerOperations(t, moved)
	o.cfg.ResolveGitHead = func(_ context.Context, dir string) (string, error) {
		if dir != canonical {
			return "", fmt.Errorf("unexpected directory %q", dir)
		}
		return "live-branch", nil
	}
	for _, search := range []string{"", "live-branch"} {
		got := listPeers(t, o, appwire.SessionPeersRequest{Search: search})
		if len(got.Peers) != 1 || got.Peers[0].CWD != moved.CurrentWorkingDir || got.Peers[0].Branch != "live-branch" {
			t.Errorf("search %q: peers = %+v", search, got.Peers)
		}
	}
}

// A session in a linked worktree belongs to its main checkout's project.
func TestPeersNameTheMainCheckoutsProject(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	main, linked := filepath.Join(root, "serpent"), filepath.Join(root, "wip")
	gitDir := filepath.Join(main, ".git", "worktrees", "wip")
	for _, dir := range []string{gitDir, linked} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(main, ".git", "HEAD"): "ref: refs/heads/main\n",
		filepath.Join(gitDir, "HEAD"):       "ref: refs/heads/wip\n",
		filepath.Join(gitDir, "commondir"):  "../..\n",
		filepath.Join(gitDir, "gitdir"):     filepath.Join(linked, ".git") + "\n",
		filepath.Join(linked, ".git"):       "gitdir: " + gitDir + "\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entry := peerEntry(1, "linked")
	entry.WorkingDir = linked
	if got := listPeers(t, peerOperations(t, entry), appwire.SessionPeersRequest{}); got.Peers[0].Project != "serpent" {
		t.Fatalf("project = %q, want the main checkout's name", got.Peers[0].Project)
	}
}

// A row carries the project facts a project message addresses a session by,
// and the listing names the caller's own project: its repository when its
// tree row recorded one.
func TestPeersCarriesCallerScopeAndRepositoryFields(t *testing.T) {
	t.Parallel()
	shared, alone, unversioned := t.TempDir(), t.TempDir(), t.TempDir()
	caller := peerEntry(0, "caller")
	caller.WorkingDir = shared
	sibling := peerEntry(1, "sibling")
	sibling.WorkingDir = shared
	elsewhere := peerEntry(2, "elsewhere")
	elsewhere.WorkingDir = alone
	loose := peerEntry(3, "loose")
	loose.WorkingDir = unversioned
	o := projectRosterHub(t, map[string]string{shared: "repo-one", alone: "repo-two"}, caller, sibling, elsewhere, loose)

	got := listPeers(t, o, appwire.SessionPeersRequest{})
	if got.Scope == nil || *got.Scope != (appwire.SessionCallerScope{Repository: "repo-one"}) {
		t.Fatalf("scope = %+v, want the caller's directory project named by its repository", got.Scope)
	}
	rows := map[string]appwire.SessionPeer{}
	for _, row := range got.Peers {
		rows[row.Ref] = row
	}
	if row := rows["local:sibling"]; row.ProjectKey != resolvedProject(t, shared).ID || row.Repository != "repo-one" || row.InstanceID != "sibling" {
		t.Fatalf("sibling row = %+v, want its project's key and repository and its running instance", row)
	}
	if row := rows["local:elsewhere"]; row.ProjectKey != resolvedProject(t, alone).ID || row.Repository != "repo-two" || row.InstanceID != "elsewhere" {
		t.Fatalf("elsewhere row = %+v, want its own project's facts", row)
	}
	if row := rows["local:loose"]; row.ProjectKey != resolvedProject(t, unversioned).ID || row.Repository != "" {
		t.Fatalf("unversioned row = %+v, want its project's key and no repository", row)
	}
}

// A project that recorded no repository is named by its project key on the
// caller's host, the same key its rows carry, and a caller with no directory
// has no project to name.
func TestPeersScopeNamesAProjectWithoutARepository(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	caller := peerEntry(0, "caller")
	caller.WorkingDir = dir
	sibling := peerEntry(1, "sibling")
	sibling.WorkingDir = dir
	key := resolvedProject(t, dir).ID
	got := listPeers(t, projectRosterHub(t, nil, caller, sibling), appwire.SessionPeersRequest{})
	want := appwire.SessionCallerScope{Directory: key, Host: appwire.LocalSourceID}
	if got.Scope == nil || *got.Scope != want {
		t.Fatalf("scope = %+v, want the caller's project key on its hub %+v", got.Scope, want)
	}
	// The scope's directory is the field a row matches exactly.
	if row := got.Peers[0]; row.Ref != "local:sibling" || row.ProjectKey != got.Scope.Directory {
		t.Fatalf("sibling row = %+v, want the project key the scope names %q", row, got.Scope.Directory)
	}

	caller.WorkingDir = ""
	if got := listPeers(t, projectRosterHub(t, nil, caller, peerEntry(1, "other")), appwire.SessionPeersRequest{}); got.Scope != nil {
		t.Fatalf("scope = %+v, want none for a caller with no directory", got.Scope)
	}
}

// A repository is where two clones agree while their directory names differ,
// so search reads it.
func TestPeersSearchMatchesARepository(t *testing.T) {
	t.Parallel()
	one, two := t.TempDir(), t.TempDir()
	first, second := peerEntry(1, "first"), peerEntry(2, "second")
	first.WorkingDir, second.WorkingDir = one, two
	o := projectRosterHub(t, map[string]string{one: "forge/first", two: "forge/second"}, first, second)
	for search, want := range map[string][]string{
		"forge/first":  {"local:first"},
		"FORGE/SECOND": {"local:second"},
		"forge/third":  {},
	} {
		if refs := peerRefs(listPeers(t, o, appwire.SessionPeersRequest{Search: search})); !slices.Equal(refs, want) {
			t.Errorf("search %q = %v, want %v", search, refs, want)
		}
	}
}

// A hub that cannot read its tree still lists its sessions with the facts
// that need no tree: project keys, instances and directories. Only the tree
// holds repositories, so those wait for its next successful read, and the
// caller's scope names its directory rung meanwhile.
func TestPeersKeepsProjectKeysWithoutATree(t *testing.T) {
	t.Parallel()
	shared := t.TempDir()
	caller := peerEntry(0, "caller")
	caller.WorkingDir = shared
	sibling := peerEntry(1, "sibling")
	sibling.WorkingDir = shared
	source := projectsNavigationSource(t, map[string]string{shared: "repo-one"})
	o := peerOperations(t, caller, sibling)
	o.navigation = newTestNavigationService(t, source)
	key := resolvedProject(t, shared).ID
	// failRead fails the source's next capture at a new revision, so the
	// running service rebuilds and reads that failure.
	failRead := func(err error) {
		source.mu.Lock()
		defer source.mu.Unlock()
		source.err = err
		source.revision++
	}

	got := listPeers(t, o, appwire.SessionPeersRequest{})
	if row := got.Peers[0]; row.Repository != "repo-one" || got.Scope == nil || *got.Scope != (appwire.SessionCallerScope{Repository: "repo-one"}) {
		t.Fatalf("before the failure: rows %+v, scope %+v, want the repository in the row and the scope", got.Peers, got.Scope)
	}

	failRead(errors.New("capture failed"))
	got = listPeers(t, o, appwire.SessionPeersRequest{})
	want := appwire.SessionCallerScope{Directory: key, Host: appwire.LocalSourceID}
	if got.Scope == nil || *got.Scope != want {
		t.Fatalf("scope = %+v, want the caller's directory rung %+v without a tree", got.Scope, want)
	}
	if len(got.Peers) != 1 {
		t.Fatalf("rows = %+v, want the sibling alone", got.Peers)
	}
	row := got.Peers[0]
	if row.Ref != "local:sibling" || row.ProjectKey != key || row.InstanceID != "sibling" || row.CWD != shared {
		t.Fatalf("row = %+v, want the sibling's project key, instance and directory", row)
	}
	// Repository has no rung to name without the tree, so it leaves the row
	// and the scope entirely rather than answering with an empty value.
	for name, wire := range map[string]any{"row": row, "scope": *got.Scope} {
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if _, present := fields["repository"]; present {
			t.Fatalf("%s = %+v carries a repository field without a tree", name, wire)
		}
	}

	failRead(nil)
	got = listPeers(t, o, appwire.SessionPeersRequest{})
	if got.Peers[0].Repository != "repo-one" || got.Scope == nil || *got.Scope != (appwire.SessionCallerScope{Repository: "repo-one"}) {
		t.Fatalf("after a successful read: rows %+v, scope %+v, want the repository back", got.Peers, got.Scope)
	}
}

// One session's unbounded text cannot push its row past the page limit.
func TestPeersHugeRowFitsAPage(t *testing.T) {
	t.Parallel()
	huge := strings.Repeat("<", 40_000)
	entry := peerEntry(1, "huge")
	entry.AgentNote = huge
	entry.Tasks = &appwire.TaskAggregate{Total: 1, Current: &appwire.TaskSummary{Description: huge}}
	page := listPeers(t, peerOperations(t, entry), appwire.SessionPeersRequest{})
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Peers) != 1 || len(raw) > peersPageMaxJSONBytes {
		t.Fatalf("%d rows in %d bytes, limit %d", len(page.Peers), len(raw), peersPageMaxJSONBytes)
	}
}

// A page must survive the job_list result cap whole: a truncated page is
// unreadable JSON.
func TestPeersPageStaysUnderToolResultCap(t *testing.T) {
	t.Parallel()
	var entries []hubcore.LiveEntry
	for n := range 25 {
		entry := peerEntry(n, fmt.Sprintf("s%02d", n))
		entry.AgentNote = strings.Repeat("\n<", 1000)
		entries = append(entries, entry)
	}
	o := peerOperations(t, entries...)
	seen := []string{}
	for request := (appwire.SessionPeersRequest{}); ; {
		page := listPeers(t, o, request)
		raw, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > peersPageMaxJSONBytes {
			t.Fatalf("page of %d rows is %d bytes", len(page.Peers), len(raw))
		}
		seen = append(seen, peerRefs(page)...)
		if page.NextCursor == "" {
			break
		}
		request.Cursor = page.NextCursor
	}
	slices.Sort(seen)
	if len(slices.Compact(seen)) != len(entries) {
		t.Fatalf("paging returned %d distinct peers, want %d", len(seen), len(entries))
	}
}

func TestPeerAccessIsNarrow(t *testing.T) {
	t.Parallel()
	o := peerOperations(t, peerEntry(1, "other"))
	ordinary := appwire.ManagerView{Ref: "local:caller"}
	for name, request := range map[string]appwire.SessionOperationRequest{
		"discover": {Discover: &appwire.ThreadListParams{}},
		"read":     {Read: &appwire.ThreadReadParams{Ref: "local:other"}},
		"steer":    {Steer: &appwire.TurnSteerParams{Ref: "local:other"}},
	} {
		if _, err := o.Invoke(t.Context(), ordinary, request); err == nil {
			t.Errorf("an ordinary session was allowed %s", name)
		}
	}
	if _, err := o.Invoke(t.Context(), ordinary, appwire.SessionOperationRequest{Peers: &appwire.SessionPeersRequest{Cursor: "junk"}}); err == nil {
		t.Error("a malformed cursor was accepted")
	}
	o.cfg.PeerMessaging = false
	if _, err := o.Invoke(t.Context(), ordinary, appwire.SessionOperationRequest{Peers: &appwire.SessionPeersRequest{}}); err == nil {
		t.Error("peers answered with the hub switch off")
	}
}
