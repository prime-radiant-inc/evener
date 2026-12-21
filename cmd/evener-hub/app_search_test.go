package hub

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/rendezvous"
)

// newSearchPastIndex builds a PastIndex for a test, in-memory or FTS-backed.
type newSearchPastIndex func(t *testing.T, projectsRoot, dbPath string) *hubcore.PastIndex

var searchPastIndexes = []struct {
	name     string
	newIndex newSearchPastIndex
}{
	{"memory", func(t *testing.T, projectsRoot, _ string) *hubcore.PastIndex {
		return closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(projectsRoot, "*")))
	}},
	{"fts", func(t *testing.T, projectsRoot, dbPath string) *hubcore.PastIndex {
		return closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(projectsRoot, "*"), dbPath))
	}},
}

// The Past page is bounded to searchPastLimit per fetch, not math.MaxInt32, on
// both the in-memory and FTS-backed indexes and for an empty query as well as a
// matching one (#2873). This pins the requested page bound; SearchAdmitted's
// FTS branch still materializes the FTS match id set, the indexed-query design
// pass #2873 defers.
func TestHubSearchBoundsThePastFetch(t *testing.T) {
	now := time.Now()
	for _, tc := range searchPastIndexes {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			projectsRoot := filepath.Join(root, "projects")
			stateDir := hubtest.ProjectDir(t, projectsRoot, "alpha")
			// More matching past sessions than one page, so an unbounded fetch
			// would have to return every one of them.
			for i := range searchPastLimit + 5 {
				if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
					ID: hubtest.SessionID(t), UpdatedAt: now.Add(-time.Duration(i+1) * time.Minute),
					Name: "frobnitz chatter",
				}); err != nil {
					t.Fatal(err)
				}
			}
			past := tc.newIndex(t, projectsRoot, filepath.Join(root, "index.db"))
			if _, err := past.Rebuild(); err != nil {
				t.Fatal(err)
			}
			roster := hubcore.NewRosterWithEntries(
				hubcore.LiveEntry{PID: 1, SessionID: hubtest.SessionID(t), Status: appwire.ThreadStatusActive},
				hubcore.LiveEntry{PID: 2, SessionID: hubtest.SessionID(t), Status: appwire.ThreadStatusActive},
			)
			for _, query := range []string{"frobnitz", ""} {
				var limits []int
				past.SetSearchProbeForTest(func(limit, offset int) { limits = append(limits, limit) })
				resp, err := hubSearch(context.Background(), hubcore.WebConfig{Past: past, Roster: roster}, appwire.SearchParams{Query: query}, now)
				if err != nil {
					t.Fatal(err)
				}
				if len(limits) != 1 || limits[0] != searchPastLimit {
					t.Fatalf("query %q: fetch limits=%v, want one bounded page of %d (not math.MaxInt32)", query, limits, searchPastLimit)
				}
				if resp.Past == nil || len(resp.Past) != searchPastLimit {
					t.Fatalf("query %q: past len=%d (nil %t), want a full page of %d", query, len(resp.Past), resp.Past == nil, searchPastLimit)
				}
			}
		})
	}
}

// The scope still filters over the whole index, not just the newest page: newer
// matching unarchived sessions are more numerous than searchPastLimit, so a
// fetch that bounded before filtering would return only unarchived matches and
// leave the archived scope empty. The fetch must filter before the limit cuts
// (#2873).
func TestHubSearchFindsAScopedMatchPastThePageSize(t *testing.T) {
	now := time.Now()
	for _, tc := range searchPastIndexes {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			projectsRoot := filepath.Join(root, "projects")
			stateDir := hubtest.ProjectDir(t, projectsRoot, "alpha")
			for i := range searchPastLimit + 5 {
				if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
					ID: hubtest.SessionID(t), UpdatedAt: now.Add(-time.Duration(i+1) * time.Minute),
					Name: "frobnitz chatter",
				}); err != nil {
					t.Fatal(err)
				}
			}
			archivedID := hubtest.SessionID(t)
			if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
				ID: archivedID, UpdatedAt: now.Add(-time.Hour), Name: "frobnitz archive",
			}); err != nil {
				t.Fatal(err)
			}
			past := tc.newIndex(t, projectsRoot, filepath.Join(root, "index.db"))
			if _, err := past.Rebuild(); err != nil {
				t.Fatal(err)
			}
			archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(root, "index.db")))
			if err := archive.Set("", "session", archivedID, true, now); err != nil {
				t.Fatal(err)
			}
			resp, err := hubSearch(context.Background(), hubcore.WebConfig{Past: past, Archive: archive}, appwire.SearchParams{Query: "frobnitz", Scope: appwire.SearchScopeArchived}, now)
			if err != nil {
				t.Fatal(err)
			}
			if got := searchIDs(resp.Past); !reflect.DeepEqual(got, []string{archivedID}) {
				t.Fatalf("archived past = %v, want the older archived session found past the newer unarchived matches", got)
			}
		})
	}
}

// A search with no admitted past match must still send an empty array, not
// null: the mobile Board search spreads results.past with no null guard.
func TestHubSearchEmptyPastIsAnArray(t *testing.T) {
	now := time.Now()
	projectsRoot := filepath.Join(t.TempDir(), "projects")
	stateDir := hubtest.ProjectDir(t, projectsRoot, "alpha")
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: hubtest.SessionID(t), UpdatedAt: now, Name: "unrelated",
	}); err != nil {
		t.Fatal(err)
	}
	past := newRebuiltPastIndex(t, filepath.Join(projectsRoot, "*"))
	resp, err := hubSearch(context.Background(), hubcore.WebConfig{Past: past}, appwire.SearchParams{Query: "frobnitz"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Past == nil || len(resp.Past) != 0 {
		t.Fatalf("past = %#v (nil %t), want a non-nil empty array", resp.Past, resp.Past == nil)
	}
}

// A live session's own prompt match keeps the same rule Search applies: a query
// whose words appear non-contiguously matches through the FTS token-prefix path
// but not the substring scan, and pastMatched previously retained it. Matches
// must union FTS with the substring scan so the live session still lists (#2873).
func TestHubSearchLivePromptMatchUsesTheFTSRule(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	projectsRoot := filepath.Join(root, "projects")
	stateDir := hubtest.ProjectDir(t, projectsRoot, "alpha")
	liveID := hubtest.SessionID(t)
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: liveID, UpdatedAt: now, Name: "bar and foo",
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/alpha"},
	}); err != nil {
		t.Fatal(err)
	}
	past := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(projectsRoot, "*"), filepath.Join(root, "index.db")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	roster := hubcore.NewRosterWithEntries(hubcore.LiveEntry{PID: 1, WorkingDir: "/projects/alpha", SessionID: liveID, Status: appwire.ThreadStatusActive})
	resp, err := hubSearch(context.Background(), hubcore.WebConfig{Past: past, Roster: roster}, appwire.SearchParams{Query: "foo bar"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := searchIDs(resp.Live); !reflect.DeepEqual(got, []string{liveID}) {
		t.Fatalf("live = %v, want the live session found by its FTS token-prefix prompt match", got)
	}
}

// A query with live sessions but no past index must not panic: the live
// prompt-match lookup treats a nil index as no past match, the same as the map
// it replaced (#2873).
func TestHubSearchWithLiveSessionsAndNoPastIndex(t *testing.T) {
	roster := hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{PID: 1, SessionID: "02wMz5TxvLgZ6BB3uYgqz5", Status: appwire.ThreadStatusActive},
	)
	resp, err := hubSearch(context.Background(), hubcore.WebConfig{Roster: roster}, appwire.SearchParams{Query: "frobnitz"}, time.Now())
	if err != nil {
		t.Fatalf("hubSearch: %v", err)
	}
	if got := searchIDs(resp.Live); len(got) != 0 {
		t.Fatalf("live = %v, want none with no past index and no ID or title match", got)
	}
}

func TestHubSearchIncludesMatchingPastSession(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "projects", "project-x-0123456789")
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{
		ID:             "02wMz5TxvLgZ6BB3uYgqz5",
		UpdatedAt:      time.Now(),
		Name:           "Generated Frobnitz Title",
		OriginalPrompt: "unrelated original prompt",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/projects/alpha"},
	}); err != nil {
		t.Fatal(err)
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))

	resp, err := hubSearch(context.Background(), hubcore.WebConfig{Past: idx}, appwire.SearchParams{Query: "generated"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if resp.Live == nil || resp.Past == nil {
		t.Fatalf("search arrays must be non-nil: %+v", resp)
	}
	if len(resp.Past) != 1 {
		t.Fatalf("past results=%d, want 1: %+v", len(resp.Past), resp.Past)
	}
	got := resp.Past[0]
	if got.ID != "02wMz5TxvLgZ6BB3uYgqz5" || got.Title != "Generated Frobnitz Title" || got.Ref != "local:"+got.ID {
		t.Fatalf("past result=%+v", got)
	}
	// A past session has ended: it has no live ask or escalation left to be
	// pending, the same reason a past navigation row never carries either flag.
	if got.AskPending || got.ApprovalPending {
		t.Fatalf("past result=%+v, want neither AskPending nor ApprovalPending", got)
	}
}

// A saved ACP harness thread is an ordinary session to search: the hub lists
// it in the Past group by its recorded task, and the message index finds its
// transcript text, both admitted the way a native top-level session is.
func TestHubSearchFindsSavedACPThreadInPastAndMessages(t *testing.T) {
	cfg, id, _ := savedACPThread(t)
	index, err := hubcore.OpenMessageSearch(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	refreshHubMessageSearchOnce(context.Background(), index, cfg.Past)
	search := hubcore.WebConfig{Past: cfg.Past, MessageSearch: index}

	past, err := hubSearch(context.Background(), search, appwire.SearchParams{Query: "observation", SessionKind: appwire.SearchSessionKindRoot}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(past.Past) != 1 || past.Past[0].ID != id {
		t.Fatalf("past = %+v, want only the saved ACP thread matched by its task", past.Past)
	}

	messages, err := hubSearch(context.Background(), search, appwire.SearchParams{Query: "observed", SessionKind: appwire.SearchSessionKindRoot}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(messages.InSessions) != 1 || messages.InSessions[0].ID != id || messages.InSessions[0].HitCount != 1 || len(messages.InSessions[0].Hits) != 1 {
		t.Fatalf("inSessions = %+v, want the saved ACP thread's transcript hit", messages.InSessions)
	}
}

// TestHubSearchLiveResultCarriesApprovalPending pins #2567's wire contract: a
// live session blocked on a sandbox approval surfaces in search the same way
// it surfaces in navigation, computed from the same LiveEntry.PendingEscalation
// navigation rows read (hubcore.approvalPendingFor), not a second derivation.
func TestHubSearchLiveResultCarriesApprovalPending(t *testing.T) {
	roster := hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{
			PID: 1, WorkingDir: "/projects/evener", SessionID: "02wMz5TxvLgZ6BB3uYgqz5",
			Status: appwire.ThreadStatusActive, PendingEscalation: true,
		},
	)
	resp, err := hubSearch(context.Background(), hubcore.WebConfig{Roster: roster}, appwire.SearchParams{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Live) != 1 || !resp.Live[0].ApprovalPending {
		t.Fatalf("live=%+v, want one result carrying ApprovalPending", resp.Live)
	}
	if resp.Live[0].AskPending {
		t.Fatalf("live=%+v, want AskPending false with no pending question", resp.Live)
	}
}

// TestHubSearchLiveResultCarriesAskPending mirrors the approval case for an
// unanswered ask_user question (hubcore.askPendingFor's LiveEntry.PendingAsk).
func TestHubSearchLiveResultCarriesAskPending(t *testing.T) {
	roster := hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{
			PID: 1, WorkingDir: "/projects/evener", SessionID: "02wMz5TxvLgZ6BB3uYgqz5",
			Status: appwire.ThreadStatusAwaiting, PendingAsk: true,
		},
	)
	resp, err := hubSearch(context.Background(), hubcore.WebConfig{Roster: roster}, appwire.SearchParams{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Live) != 1 || !resp.Live[0].AskPending {
		t.Fatalf("live=%+v, want one result carrying AskPending", resp.Live)
	}
	if resp.Live[0].ApprovalPending {
		t.Fatalf("live=%+v, want ApprovalPending false with no pending escalation", resp.Live)
	}
}

// A live session paused in send_and_await_answer carries the flag on its
// search hit, the same way its navigation row does.
func TestHubSearchLiveResultCarriesAwaitingAnswer(t *testing.T) {
	roster := hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{
			PID: 1, WorkingDir: "/projects/evener", SessionID: "02wMz5TxvLgZ6BB3uYgqz5",
			Status: appwire.ThreadStatusAwaiting, AwaitingAnswer: true,
		},
	)
	resp, err := hubSearch(context.Background(), hubcore.WebConfig{Roster: roster}, appwire.SearchParams{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Live) != 1 || !resp.Live[0].AwaitingAnswer {
		t.Fatalf("live=%+v, want one result carrying AwaitingAnswer", resp.Live)
	}
	if resp.Live[0].AskPending {
		t.Fatalf("live=%+v, want AskPending false with no pending question", resp.Live)
	}
}

func TestHubSearchOrdersLiveResultsByPastAwareRecency(t *testing.T) {
	base := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	const (
		newestID = "02wMz5Txv1C3Hut0M8GCeB"
		olderID  = "02wMz5Txv2enqVTitaig6F"
		tieAID   = "02wMz5Txv47YP64RR3B9YJ"
		tieBID   = "02wMz5Txv5aIxgf9yVdd0N"
	)
	roster := hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{PID: 2, StartedAt: base.Add(-time.Hour), WorkingDir: "/projects/evener", SessionID: olderID, Status: appwire.ThreadStatusIdle},
		hubcore.LiveEntry{PID: 1, StartedAt: base, WorkingDir: "/projects/evener", SessionID: newestID, Status: appwire.ThreadStatusIdle},
		hubcore.LiveEntry{PID: 4, StartedAt: base.Add(-2 * time.Hour), WorkingDir: "/projects/evener", SessionID: tieBID, Status: appwire.ThreadStatusIdle},
		hubcore.LiveEntry{PID: 3, StartedAt: base.Add(-2 * time.Hour), WorkingDir: "/projects/evener", SessionID: tieAID, Status: appwire.ThreadStatusIdle},
	)

	resp, err := hubSearch(context.Background(), hubcore.WebConfig{Roster: roster}, appwire.SearchParams{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(resp.Live))
	for _, result := range resp.Live {
		got = append(got, result.ID)
	}
	want := []string{newestID, olderID, tieAID, tieBID}
	if len(got) != len(want) {
		t.Fatalf("live result count=%d, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("live order=%v, want %v", got, want)
		}
	}
}

func TestHubRPCSearchRoundTrip(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "projects", "project-x-0123456789")
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{
		ID:             "02wMz5TxvLgZ6BB3uYgqz5",
		UpdatedAt:      time.Now(),
		OriginalPrompt: "fix the frobnitz",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/projects/alpha"},
	}); err != nil {
		t.Fatal(err)
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	hub := newHubRPCTestServer(t, hubcore.WebConfig{Past: past})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	resp, err := client.Search(context.Background(), appwire.SearchParams{Query: "frobnitz"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(resp.Past) != 1 || resp.Past[0].ID != "02wMz5TxvLgZ6BB3uYgqz5" {
		t.Fatalf("past=%+v", resp.Past)
	}
}

func TestCompactSessionPromptTitleKeepsRunesWhole(t *testing.T) {
	got := compactSessionPromptTitle(strings.Repeat("世", 100))
	if !utf8.ValidString(got) {
		t.Fatalf("title split a rune: %q", got)
	}
}

func TestHubSearchLabelsResumedSessionByProjectHome(t *testing.T) {
	now := time.Now()
	for _, tc := range searchPastIndexes {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			projectsRoot := filepath.Join(root, "projects")
			projectA := hubtest.ProjectDir(t, projectsRoot, "project-a")
			projectB := hubtest.ProjectDir(t, projectsRoot, "project-b")
			stateDir := hubtest.ProjectDir(t, projectsRoot, "state-alpha")
			id := hubtest.SessionID(t)
			if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
				ID:         id,
				Name:       "resumed label search",
				UpdatedAt:  now,
				ProjectDir: projectA,
				EnvInfo:    schema.EnvironmentInfo{WorkingDir: projectB},
			}); err != nil {
				t.Fatal(err)
			}
			past := tc.newIndex(t, projectsRoot, filepath.Join(root, "index.db"))
			if _, err := past.Rebuild(); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}

			resp, err := hubSearch(context.Background(), hubcore.WebConfig{Past: past}, appwire.SearchParams{Query: "resumed"}, now)
			if err != nil {
				t.Fatalf("hubSearch: %v", err)
			}
			if len(resp.Past) != 1 || resp.Past[0].ID != id {
				t.Fatalf("past results = %+v, want %s", resp.Past, id)
			}
			if got, want := resp.Past[0].Project, filepath.Base(projectA); got != want {
				t.Fatalf("past result project = %q, want home label %q", got, want)
			}

			entry := rendezvous.Entry{PID: 1, WorkingDir: projectB}
			roster := hubcore.NewRosterWithEntries(hubcore.LiveEntry{
				Entry: entry, SessionID: id, Status: appwire.ThreadStatusIdle,
			})
			resp, err = hubSearch(context.Background(), hubcore.WebConfig{Past: past, Roster: roster}, appwire.SearchParams{Query: "resumed"}, now)
			if err != nil {
				t.Fatalf("hubSearch live: %v", err)
			}
			if len(resp.Live) != 1 || resp.Live[0].ID != id {
				t.Fatalf("live results = %+v, want %s", resp.Live, id)
			}
			if got, want := resp.Live[0].Project, filepath.Base(projectA); got != want {
				t.Fatalf("live result project = %q, want home label %q", got, want)
			}
		})
	}
}
