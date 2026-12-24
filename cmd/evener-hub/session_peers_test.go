package hub

import (
	"context"
	"encoding/json"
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

func peerOperations(t *testing.T, entries ...hubcore.LiveEntry) *sessionOperations {
	t.Helper()
	return &sessionOperations{cfg: testWebConfig(t, hubcore.WebConfig{
		HubID: "hub-test", PeerMessaging: true, Roster: hubcore.NewRosterWithEntries(entries...),
	})}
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

// One session's unbounded text cannot push its row past the page limit, and a
// caller with a smaller result limit gets smaller pages.
func TestPeersPagesFitTheCallersLimit(t *testing.T) {
	t.Parallel()
	huge := strings.Repeat("<", 40_000)
	var entries []hubcore.LiveEntry
	for n := range 4 {
		entry := peerEntry(n, fmt.Sprintf("s%d", n))
		entry.AgentNote = strings.Repeat("n", 900)
		entries = append(entries, entry)
	}
	entries[3].AgentNote = huge
	entries[3].Tasks = &appwire.TaskAggregate{Total: 1, Current: &appwire.TaskSummary{Description: huge}}
	for name, tc := range map[string]struct {
		entries  []hubcore.LiveEntry
		maxBytes int
		limit    int
	}{
		"huge row":       {entries: entries, limit: peersPageMaxJSONBytes},
		"smaller caller": {entries: entries[:3], maxBytes: 2000, limit: 2000},
		"smallest limit": {entries: entries, maxBytes: 640, limit: 640},
	} {
		page := listPeers(t, peerOperations(t, tc.entries...), appwire.SessionPeersRequest{MaxBytes: tc.maxBytes})
		raw, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Peers) == 0 || len(raw) > tc.limit {
			t.Errorf("%s: %d rows in %d bytes, limit %d", name, len(page.Peers), len(raw), tc.limit)
		}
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
