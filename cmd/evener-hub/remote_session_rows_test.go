package hub

import (
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/fuzz/reflectfill"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/rendezvous"
)

// The hub's own list rows carry a root's task progress, pending question and
// failure summary, and an in-process subagent alias carries only the fields
// it owns. Every field of live starts non-zero (reflectfill.Fill), so
// comparing the WHOLE alias entry against an explicit "want" of only the
// fields the alias is meant to carry means a field added to the root later (a
// last message) needs no field-specific "only on the root" test of its own,
// and no update to this fixture: any root-only field the alias literal in
// localDaemonEntriesFromRoster accidentally starts copying makes the
// comparison fail the moment it stops being nil/zero on one side only (S13b
// and S1b; fixes #2589).
func TestLocalDaemonEntriesFromRosterAliasCarriesOnlyItsOwnFields(t *testing.T) {
	var live hubcore.LiveEntry
	reflectfill.Fill(t, reflect.ValueOf(&live).Elem(), "hubcore.LiveEntry")
	// Fields that drive the alias's construction, rather than being carried
	// or withheld verbatim, need specific, mutually consistent values instead
	// of the filler's arbitrary ones.
	rootEntry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:50001/rpc", ThreadID: "sess_root", SessionID: "sess_root"}
	live.Entry = rootEntry
	live.SessionID = "sess_root"
	live.Crashed = false // a crashed entry is skipped entirely; must not be filled true
	live.RunningSubagentIDs = []string{"sess_child"}
	live.RunningSubagentStates = map[string]string{"sess_child": "working"}
	childWatches := []appwire.EvenerWatchInfo{{ID: "watch_child"}}
	live.ChildWatches = map[string][]appwire.EvenerWatchInfo{"sess_child": childWatches}

	entries := localDaemonEntriesFromRoster([]hubcore.LiveEntry{live})
	if len(entries) != 2 {
		t.Fatalf("entries = %+v, want the root and its one alias", entries)
	}
	if !reflect.DeepEqual(entries[0].Tasks, live.Tasks) {
		t.Fatalf("root entry tasks = %+v, want %+v", entries[0].Tasks, live.Tasks)
	}
	if !reflect.DeepEqual(entries[0].PendingQuestion, live.PendingQuestion) {
		t.Fatalf("root entry question = %+v, want %+v", entries[0].PendingQuestion, live.PendingQuestion)
	}
	if !reflect.DeepEqual(entries[0].Failure, live.Failure) {
		t.Fatalf("root entry failure = %+v, want %+v", entries[0].Failure, live.Failure)
	}
	if entries[0].LastMessage != live.LastMessage {
		t.Fatalf("root entry last message = %q, want %q", entries[0].LastMessage, live.LastMessage)
	}
	want := appsource.LocalDaemonEntry{
		Entry:             rootEntry,
		SessionID:         "sess_child",
		OwnerSessionID:    "sess_root",
		Status:            "working",
		Watches:           childWatches,
		Capabilities:      live.Capabilities,
		CapabilitiesKnown: true,
		ReadOnlyAlias:     true,
	}
	if !reflect.DeepEqual(entries[1], want) {
		t.Fatalf("alias entry = %+v, want only its own fields %+v", entries[1], want)
	}
}

// A controller reads a remote host's task progress off its list row, so the
// remote live row carries its task line like a local one (S13b).
func TestNavigationRemoteLiveRowCarriesItsTaskProgress(t *testing.T) {
	projection := remoteNavigationProjection(t, []appwire.Thread{{
		ID: "planned", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{Tasks: &appwire.TaskAggregate{Total: 7, Done: 3, Remaining: 4, Current: &appwire.TaskSummary{ID: 4, Description: "Fix the settle/drain race"}}},
	}})
	want := &hubapi.NavigationTaskProgress{Total: 7, Done: 3, CurrentID: 4, Current: "Fix the settle/drain race"}
	if row := navigationProjectedSummary(t, projection, "host-a:planned"); !reflect.DeepEqual(row.Tasks, want) {
		t.Fatalf("remote row tasks = %+v, want %+v", row.Tasks, want)
	}
}

// The hub's own list rows name a root's current model and never lend it to
// the root's in-process subagent aliases.
func TestLocalDaemonEntriesFromRosterNameTheCurrentModelOnlyOnTheRoot(t *testing.T) {
	entries := localDaemonEntriesFromRoster([]hubcore.LiveEntry{{
		Entry:     rendezvous.Entry{ThreadID: "sess_root", SessionID: "sess_root", Model: "kimi-k3"},
		SessionID: "sess_root", Status: appwire.ThreadStatusIdle,
		RunningSubagentIDs: []string{"sess_child"}, CurrentModel: "gpt-5.6",
	}})
	if len(entries) != 2 || entries[0].CurrentModel != "gpt-5.6" || entries[1].CurrentModel != "" {
		t.Fatalf("entries = %+v, want the root's current model and none on its alias", entries)
	}
}

func TestNavigationRemoteRowsNameTheirModelAndCarryTheirLastMessage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		threads    []appwire.Thread
		sources    []appsource.Source
		capturedAt time.Time
		field      func(hubapi.NavigationSessionSummary) string
		fieldWords string
		want       map[string]string
	}{
		// A controller reads a remote host's model off its list row, so the remote row
		// names it like a local one: an online host's live row from the row as its
		// live entry, and an offline host's last-known row, which is not live, from
		// the row as its meta (S17).
		{
			name: "online and offline remote rows name their model",
			threads: []appwire.Thread{
				{ID: "online-thread", Source: "remote-online", ModelProvider: "gpt-5.6", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}},
				{ID: "offline-thread", Source: "remote-offline", ModelProvider: "claude-opus-4-7", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}},
			},
			sources: []appsource.Source{
				&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-online"}, online: true},
				&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-offline"}, online: false},
			},
			capturedAt: time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC),
			field:      func(row hubapi.NavigationSessionSummary) string { return row.ModelName },
			fieldWords: "model name",
			want: map[string]string{
				"remote-online:online-thread":   "Gpt 5.6",
				"remote-offline:offline-thread": "Claude Opus 4 7",
			},
		},
		// A controller reads a remote host's last message off its list row, so the
		// remote row carries it like a local one: an online host's live row from the
		// row as its live entry, and an offline host's last-known row, which is not
		// live, from the row as its meta (S1d).
		{
			name: "online and offline remote rows carry their last message",
			threads: []appwire.Thread{
				{ID: "online-thread", Source: "remote-online", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}, Evener: appwire.EvenerThread{LastMessage: "The online host's words."}},
				{ID: "offline-thread", Source: "remote-offline", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}, Evener: appwire.EvenerThread{LastMessage: "The offline host's words."}},
			},
			sources: []appsource.Source{
				&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-online"}, online: true},
				&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-offline"}, online: false},
			},
			capturedAt: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC),
			field:      func(row hubapi.NavigationSessionSummary) string { return row.LastMessage },
			fieldWords: "last message",
			want: map[string]string{
				"remote-online:online-thread":   "The online host's words.",
				"remote-offline:offline-thread": "The offline host's words.",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := &hubcore.RemoteThreadCache{}
			cache.Store(remoteThreadSnapshotForTest(tc.threads, true), nil)
			registry := appsource.NewRegistry()
			for _, source := range tc.sources {
				registry.Add(source)
			}
			web := NewWebServer(hubcore.WebConfig{RemoteThreadCache: cache})
			web.sources = registry

			captured, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", tc.capturedAt)
			if err != nil {
				t.Fatalf("Capture: %v", err)
			}
			projection, err := buildNavigationProjection(t.Context(), captured.Inputs)
			if err != nil {
				t.Fatalf("buildNavigationProjection: %v", err)
			}
			for ref, want := range tc.want {
				if row := navigationProjectedSummary(t, projection, ref); tc.field(row) != want {
					t.Errorf("%s %s = %q (live %v), want %q", ref, tc.fieldWords, tc.field(row), row.Live, want)
				}
			}
		})
	}
}

// The hub's own list rows carry a root's turn end and never lend it to the
// root's in-process subagent aliases: a child's row is not the root's turn.
func TestLocalDaemonEntriesFromRosterCarryTheTurnEndOnlyOnTheRoot(t *testing.T) {
	ended := time.Date(2026, 9, 26, 11, 58, 0, 123_000_000, time.UTC)
	entries := localDaemonEntriesFromRoster([]hubcore.LiveEntry{{
		Entry:     rendezvous.Entry{ThreadID: "sess_root", SessionID: "sess_root"},
		SessionID: "sess_root", Status: appwire.ThreadStatusIdle,
		RunningSubagentIDs: []string{"sess_child"}, LastTurnEndedAt: ended,
	}})
	if len(entries) != 2 || entries[0].LastTurnEndedAt != ended.UnixMilli() || entries[1].LastTurnEndedAt != 0 {
		t.Fatalf("entries = %+v, want the root at %d and its alias with none", entries, ended.UnixMilli())
	}
}

// A controller reads a remote host's turn end off its list row, so the remote
// live row carries turn_ended_at and unseen exactly like a local one (S4).
func TestNavigationRemoteLiveRowCarriesTurnEndAndUnseen(t *testing.T) {
	ended := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Minute)
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{{
		ID: "th_1", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
		Evener: appwire.EvenerThread{Ref: "host-a:th_1", LastTurnEndedAt: ended.UnixMilli()},
	}}, true), nil)
	registry := appsource.NewRegistry()
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "host-a"}, online: true})
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", RemoteThreadCache: cache, Past: hubcore.NewPastIndex("")})
	web.sources = registry

	snapshot := web.navigationSnapshotInputs(t.Context())
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, map[hubcore.ArchiveKey]bool{}, snapshot.projects, snapshot.reportedProjects)
	inputs := navigationBuildInputsFromTreeSnapshot("generation", 1, tree, web.apiTreeSources(), hubapi.AttentionSummary{}, snapshot.live, nil, nil, nil, nil, nil)
	inputs.SessionSeen = hubcore.SessionSeenSnapshot{Epoch: ended.Add(-time.Hour)}
	projection, err := buildNavigationProjection(t.Context(), inputs)
	if err != nil {
		t.Fatalf("buildNavigationProjection: %v", err)
	}
	row := navigationProjectedSummary(t, projection, "host-a:th_1")
	if row.TurnEndedAt == nil || !row.TurnEndedAt.Equal(ended) || !row.Unseen {
		t.Fatalf("remote row = %+v, want turn end %v and unseen", row, ended)
	}
}

// The hub's own list rows carry a root's tally and never lend it to the root's
// in-process subagent aliases.
func TestLocalDaemonEntriesFromRosterCarryTheTallyOnlyOnTheRoot(t *testing.T) {
	tally := appwire.SubagentTally{Running: 1, Done: 2}
	entries := localDaemonEntriesFromRoster([]hubcore.LiveEntry{{
		Entry:     rendezvous.Entry{ThreadID: "sess_root", SessionID: "sess_root"},
		SessionID: "sess_root", Status: appwire.ThreadStatusActive,
		RunningSubagentIDs: []string{"sess_child"}, Subagents: tally,
	}})
	if len(entries) != 2 || entries[0].Subagents != tally || entries[1].Subagents != (appwire.SubagentTally{}) {
		t.Fatalf("entries = %+v, want the root's tally %+v and none on its alias", entries, tally)
	}
}

// A controller reads a remote host's tally off its list row, so the remote
// live row carries subagents exactly like a local one (S3), and a remote row
// whose tree has no subagent carries no key.
func TestNavigationRemoteLiveRowCarriesItsSubagentTally(t *testing.T) {
	projection := remoteNavigationProjection(t, []appwire.Thread{
		{ID: "coordinating", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}, Evener: appwire.EvenerThread{Subagents: &appwire.SubagentTally{Running: 3, Failed: 1}}},
		{ID: "alone", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}},
	})
	row := navigationProjectedSummary(t, projection, "host-a:coordinating")
	if want := (hubapi.NavigationSubagentTally{Running: 3, Failed: 1}); row.Subagents == nil || *row.Subagents != want {
		t.Fatalf("remote row tally = %+v, want %+v", row.Subagents, want)
	}
	if _, carried := navigationSummaryJSONFields(t, navigationProjectedSummary(t, projection, "host-a:alone"))["subagents"]; carried {
		t.Fatal("a remote row with no subagent carries the subagents key")
	}
}

// A controller reads a remote host's failure summary off its list row, so the
// remote Failed row says why exactly like a local one (S1c).
func TestNavigationRemoteRowCarriesItsFailure(t *testing.T) {
	projection := remoteNavigationProjection(t, []appwire.Thread{{
		ID: "failed", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusSystemError},
		Evener: appwire.EvenerThread{Failure: &appwire.ThreadFailure{Title: "Usage limit reached", Cause: &appwire.DiagnosticCause{Kind: "provider", Provider: "codex-jesse-fsck.com", Status: 429}}},
	}})
	want := &hubapi.NavigationFailure{Title: "Usage limit reached", CauseKind: "provider", Provider: "codex-jesse-fsck.com", Status: 429}
	if row := navigationProjectedSummary(t, projection, "host-a:failed"); row.State != "errored" || !reflect.DeepEqual(row.Failure, want) {
		t.Fatalf("remote row = state %q, failure %+v; want errored with %+v", row.State, row.Failure, want)
	}
}

// A controller reads a remote host's pending question off its list row, so
// the remote row names it exactly like a local one (S1b).
func TestNavigationRemoteRowCarriesItsPendingQuestion(t *testing.T) {
	projection := remoteNavigationProjection(t, []appwire.Thread{{
		ID: "asking", Source: "host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
		Evener: appwire.EvenerThread{AskPending: true, PendingQuestion: &appwire.PendingQuestion{Question: "Which datastore?", Options: []string{"Postgres", "SQLite"}, Count: 2}},
	}})
	want := &hubapi.NavigationQuestion{Text: "Which datastore?", Options: []string{"Postgres", "SQLite"}, Count: 2}
	if row := navigationProjectedSummary(t, projection, "host-a:asking"); !row.AskPending || !reflect.DeepEqual(row.Question, want) {
		t.Fatalf("remote row = ask %v, question %+v; want %+v", row.AskPending, row.Question, want)
	}
}
