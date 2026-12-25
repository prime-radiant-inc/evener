package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
)

// clearedConversationFixture is a conversation that was cleared and whose daemon
// has gone: the session that opened it and the replacement are both saved, and
// the replacement's metadata names the conversation it answers for.
func clearedConversationFixture(t *testing.T) (cfg hubcore.WebConfig, sources *appsource.Registry, stateDir string) {
	t.Helper()
	root := t.TempDir()
	stateDir = filepath.Join(root, "projects", "project-cleared-0000000000")
	seedPastAnswerJournal(t, stateDir, coldPreClearThreadID, "pre-clear answer")
	seedPastAnswerJournal(t, stateDir, coldReplacementThreadID, "replacement answer")
	recordClearedInto(t, stateDir, coldPreClearThreadID, coldReplacementThreadID)
	sources = appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSource(appwire.LocalSourceID, func() []rendezvous.Entry { return nil }, nil))
	return hubcore.WebConfig{StateDir: root, Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}, sources, stateDir
}

// recordClearedInto saves in the replacement's metadata that it answers for the
// conversation the opened session started.
func recordClearedInto(t *testing.T, stateDir, opened, replacement string) {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, replacement)
	if err != nil {
		t.Fatal(err)
	}
	meta.WorkspaceRef = localAppRef(opened)
	// A resume resolves the project of a directory that exists.
	meta.EnvInfo.WorkingDir = t.TempDir()
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
}

func assertReplacementAnswers(t *testing.T, thread appwire.Thread) {
	t.Helper()
	if thread.ID != coldReplacementThreadID || thread.Evener.Ref != localAppRef(coldPreClearThreadID) {
		t.Errorf("read served thread %q as %q, want %q as %q", thread.ID, thread.Evener.Ref, coldReplacementThreadID, localAppRef(coldPreClearThreadID))
	}
	texts := itemTexts(thread.Turns)
	if !slices.Contains(texts, "replacement answer") || slices.Contains(texts, "pre-clear answer") {
		t.Errorf("read answered with %q, want only the replacement's journal", texts)
	}
}

// Without a daemon only the saved record can say that the conversation was
// cleared. A client that knows the ref alone, or still holds the ID the ref
// repeats, asks for the conversation, not for the session that was cleared.
func TestColdReadOfAClearedConversationAnswersFromItsReplacement(t *testing.T) {
	for name, params := range map[string]appwire.ThreadReadParams{
		"ref alone":              {Ref: localAppRef(coldPreClearThreadID)},
		"ref and its own thread": {Ref: localAppRef(coldPreClearThreadID), ThreadID: coldPreClearThreadID},
		"ref and replacement":    {Ref: localAppRef(coldPreClearThreadID), ThreadID: coldReplacementThreadID},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, sources, _ := clearedConversationFixture(t)
			params.IncludeTurns, params.ItemLimit = true, 40
			assertReplacementAnswers(t, dispatchColdThreadRead(t, cfg, sources, params).Thread)
		})
	}
}

// The cleared session stays readable by its own ID.
func TestColdReadOfTheClearedSessionByItsID(t *testing.T) {
	cfg, sources, _ := clearedConversationFixture(t)
	response := dispatchColdThreadRead(t, cfg, sources, appwire.ThreadReadParams{ThreadID: coldPreClearThreadID, IncludeTurns: true, ItemLimit: 40})
	if response.Thread.ID != coldPreClearThreadID {
		t.Fatalf("read served %q, want the cleared session %q", response.Thread.ID, coldPreClearThreadID)
	}
}

func TestThreadListShowsAClearedConversationOnce(t *testing.T) {
	cfg, sources, _ := clearedConversationFixture(t)
	list := dispatchColdRPC[appwire.ThreadListResponse](t, cfg, sources, appwire.MethodThreadList, appwire.ThreadListParams{})
	if len(list.Data) != 1 || list.Data[0].ID != coldReplacementThreadID || list.Data[0].Evener.Ref != localAppRef(coldPreClearThreadID) {
		t.Fatalf("thread list = %+v, want the replacement alone under the conversation's ref", list.Data)
	}
}

// A message to a cleared conversation resumes the session that answers for it
// now, also when a resume completed before the clear and the hub still holds
// that redirect.
func TestResumeOfAClearedConversationLaunchesItsReplacement(t *testing.T) {
	const earlier = "02wMz5Txv1C3Hut0M8GCeA"
	for name, redirect := range map[string]string{"no resume before": "", "resumed before the clear": earlier} {
		t.Run(name, func(t *testing.T) {
			cfg, sources, stateDir := clearedConversationFixture(t)
			cfg.RunDir = t.TempDir()
			cfg.ResumeLocks = hubcore.NewResumeLocks()
			if redirect != "" {
				seedPastAnswerJournal(t, stateDir, redirect, "earlier answer")
				cfg.ResumeLocks.RecordResolvedSession(coldPreClearThreadID, redirect, cfg.ResumeLocks.RecoveryState(coldPreClearThreadID).Epoch)
			}
			var launched []string
			cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
				launched = append(launched, req.SessionID)
				return rendezvous.Entry{}, errors.New("launch observed")
			}}
			if _, err := hubThreadResume(t.Context(), cfg, sources, appwire.ThreadResumeParams{Ref: localAppRef(coldPreClearThreadID)}); err == nil {
				t.Fatal("the observed launch reported success")
			}
			if !slices.Equal(launched, []string{coldReplacementThreadID}) {
				t.Errorf("resume launched %q, want the replacement %q", launched, coldReplacementThreadID)
			}
			if got := forkTargetSessionID(cfg, coldPreClearThreadID); got != coldReplacementThreadID {
				t.Errorf("fork branches %q, want the replacement %q", got, coldReplacementThreadID)
			}
		})
	}
}

// The index reads the state directories on an interval of its own. A replacement
// created and lost inside one interval must still answer once its daemon has
// gone.
func TestConversationStaysClearedWhenItsDaemonGoesBeforeTheNextIndexPass(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cleared-0000000000")
	seedPastAnswerJournal(t, stateDir, coldPreClearThreadID, "pre-clear answer")
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	seedPastAnswerJournal(t, stateDir, coldReplacementThreadID, "replacement answer")
	recordClearedInto(t, stateDir, coldPreClearThreadID, coldReplacementThreadID)

	runDir := t.TempDir()
	daemon := rendezvous.Entry{
		PID: os.Getpid(), SourceID: appwire.LocalSourceID, SessionID: coldReplacementThreadID, ThreadID: coldReplacementThreadID,
		WorkspaceRef: localAppRef(coldPreClearThreadID), StateDir: stateDir, Protocol: appwire.ProtocolVersion, StartedAt: time.Now(),
	}
	writeRendezvous(t, runDir, daemon)
	roster := hubcore.NewRoster(runDir, forceStopProberFunc(func(e rendezvous.Entry) hubcore.ProbeResult {
		return hubcore.ProbeResult{OK: true, SessionID: e.SessionID, Status: appwire.ThreadStatusIdle}
	}))
	cfg := hubcore.WebConfig{StateDir: root, Past: past, Roster: roster, RunDir: runDir}
	server := newHubAppServer(cfg, newHubSourceRegistry(cfg))
	roster.Refresh()
	if len(roster.List()) != 1 {
		t.Fatalf("roster = %+v, want the replacement's daemon", roster.List())
	}
	if err := rendezvous.Remove(runDir, daemon.PID); err != nil {
		t.Fatal(err)
	}
	roster.Refresh()

	value, err := server.Router().Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodThreadRead,
		Params: mustPagingJSON(t, appwire.ThreadReadParams{Ref: localAppRef(coldPreClearThreadID), IncludeTurns: true, ItemLimit: 40}),
	})
	if err != nil {
		t.Fatal(err)
	}
	assertReplacementAnswers(t, value.(appwire.ThreadReadResponse).Thread)
}

func TestRenameOfAnEndedClearedConversationNamesItsReplacement(t *testing.T) {
	cfg, sources, stateDir := clearedConversationFixture(t)
	server := newHubAppServerWithNavigation(cfg, sources, nil, nil)
	if err := dispatchThreadNameSet(t, server, appwire.ThreadNameSetParams{Ref: localAppRef(coldPreClearThreadID), Name: "renamed"}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{coldPreClearThreadID: "", coldReplacementThreadID: "renamed"} {
		meta, err := schema.LoadSessionMeta(stateDir, id)
		if err != nil {
			t.Fatal(err)
		}
		if meta.Name != want {
			t.Errorf("session %s is named %q, want %q", id, meta.Name, want)
		}
	}
}

// Deleting a cleared conversation removes everything it answered with. A
// replacement left behind would keep the row the person just deleted, and a
// cleared session left behind would take the row back.
func TestSessionDeleteRemovesAClearedConversationWhole(t *testing.T) {
	cfg, _, _ := clearedConversationFixture(t)
	cfg.Roster = hubcore.NewRosterWithEntries()
	web := NewWebServer(cfg)
	response := mustDeleteSession(t, web, coldPreClearThreadID)
	slices.Sort(response.Deleted)
	if !slices.Equal(response.Deleted, []string{coldPreClearThreadID, coldReplacementThreadID}) || len(response.Skipped) != 0 {
		t.Fatalf("delete = %+v, want both sessions of the conversation", response)
	}
	if left := cfg.Past.All(); len(left) != 0 {
		t.Errorf("index still holds %d sessions of the deleted conversation", len(left))
	}
}
