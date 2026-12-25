package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/llm"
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

// clearAgain saves one more replacement of the fixture's conversation, created
// after every session before it, and refreshes the index.
func clearAgain(t *testing.T, cfg hubcore.WebConfig, stateDir, replacement string, order int) {
	t.Helper()
	seedPastAnswerJournal(t, stateDir, replacement, "answer after another clear")
	recordClearedInto(t, stateDir, coldPreClearThreadID, replacement)
	meta, err := schema.LoadSessionMeta(stateDir, replacement)
	if err != nil {
		t.Fatal(err)
	}
	meta.CreatedAt = meta.CreatedAt.Add(time.Duration(order) * time.Minute)
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Past.Find(replacement); !ok {
		t.Fatalf("session %s is not saved", replacement)
	}
}

// threeTimesClearedFixture is the fixture's conversation after two more clears.
// Every replacement kept its claim; sessions lists the conversation's sessions
// in the order they answered for it.
func threeTimesClearedFixture(t *testing.T) (cfg hubcore.WebConfig, sources *appsource.Registry, stateDir string, sessions []string) {
	t.Helper()
	cfg, sources, stateDir = clearedConversationFixture(t)
	sessions = []string{coldPreClearThreadID, coldReplacementThreadID}
	for order := range 2 {
		id := identifier.MustNewSessionID()
		clearAgain(t, cfg, stateDir, id, order+1)
		sessions = append(sessions, id)
	}
	return cfg, sources, stateDir, sessions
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

// However often a conversation was cleared, it is one row, and one deletion
// ends it with every session it ever had.
func TestAConversationClearedThreeTimesIsOneConversation(t *testing.T) {
	cfg, sources, stateDir, sessions := threeTimesClearedFixture(t)
	newest := sessions[len(sessions)-1]
	list := dispatchColdRPC[appwire.ThreadListResponse](t, cfg, sources, appwire.MethodThreadList, appwire.ThreadListParams{})
	if len(list.Data) != 1 || list.Data[0].ID != newest || list.Data[0].Evener.Ref != localAppRef(coldPreClearThreadID) {
		t.Errorf("thread list = %+v, want session %s alone under the conversation's ref", list.Data, newest)
	}
	for _, id := range sessions {
		if got := cfg.Past.CurrentSession(id); got != newest {
			t.Errorf("session %s is answered for by %s, want %s", id, got, newest)
		}
	}

	cfg.Roster = hubcore.NewRosterWithEntries()
	response := mustDeleteSession(t, NewWebServer(cfg), coldPreClearThreadID)
	if !slices.Equal(slices.Sorted(slices.Values(response.Deleted)), slices.Sorted(slices.Values(sessions))) || len(response.Skipped) != 0 {
		t.Errorf("delete = %+v, want every session of the conversation %q", response, sessions)
	}
	if left := cfg.Past.All(); len(left) != 0 {
		t.Errorf("index still holds %d sessions of the deleted conversation", len(left))
	}
	for _, id := range sessions {
		if _, err := os.Stat(schema.SessionTranscriptPath(stateDir, id)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("messages of session %s outlive the deletion: %v", id, err)
		}
	}
}

// A replaced replacement is open under its own ref as that session's history.
// Deleting it there takes nothing from the conversation, which stays one row and
// ends whole when it is deleted itself.
func TestSessionDeleteOfAReplacedReplacementLeavesTheConversation(t *testing.T) {
	cfg, sources, stateDir, sessions := threeTimesClearedFixture(t)
	cfg.Roster = hubcore.NewRosterWithEntries()
	web := NewWebServer(cfg)
	replaced, newest := sessions[1], sessions[len(sessions)-1]
	left := []string{sessions[0], sessions[2], newest}
	conversation := appwire.ThreadReadParams{Ref: localAppRef(coldPreClearThreadID), IncludeTurns: true, ItemLimit: 40}
	before := itemTexts(dispatchColdThreadRead(t, cfg, sources, conversation).Thread.Turns)

	response := mustDeleteSession(t, web, replaced)
	if !slices.Equal(response.Deleted, []string{replaced}) || len(response.Skipped) != 0 {
		t.Fatalf("delete = %+v, want session %s alone", response, replaced)
	}
	if _, err := os.Stat(schema.SessionTranscriptPath(stateDir, replaced)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("messages of the deleted session remain: %v", err)
	}
	for _, id := range left {
		if _, ok := cfg.Past.Find(id); !ok {
			t.Errorf("session %s went with the deleted one", id)
		}
	}
	thread := dispatchColdThreadRead(t, cfg, sources, conversation).Thread
	if after := itemTexts(thread.Turns); thread.ID != newest || !slices.Equal(after, before) {
		t.Errorf("the conversation reads session %s with %q, want %s with %q", thread.ID, after, newest, before)
	}
	list := dispatchColdRPC[appwire.ThreadListResponse](t, cfg, sources, appwire.MethodThreadList, appwire.ThreadListParams{})
	if len(list.Data) != 1 || list.Data[0].ID != newest || list.Data[0].Evener.Ref != localAppRef(coldPreClearThreadID) {
		t.Errorf("thread list = %+v, want session %s alone under the conversation's ref", list.Data, newest)
	}
	found, err := hubSearch(t.Context(), cfg, appwire.SearchParams{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got := searchIDs(found.Past); !slices.Equal(got, []string{newest}) {
		t.Errorf("search found %q, want the current session %q", got, newest)
	}

	response = mustDeleteSession(t, web, coldPreClearThreadID)
	if !slices.Equal(slices.Sorted(slices.Values(response.Deleted)), slices.Sorted(slices.Values(left))) || len(response.Skipped) != 0 {
		t.Errorf("delete = %+v, want the sessions left in the conversation %q", response, left)
	}
	if remain := cfg.Past.All(); len(remain) != 0 {
		t.Errorf("index still holds %d sessions of the deleted conversation", len(remain))
	}
}

// A session deleted alone takes nothing from the conversation it was replaced
// in, also when this hub stopped and resumed that session earlier: the
// conversation still resumes, for a person and for a message, and the deleted
// session does not.
func TestAConversationResumesAfterAReplacedReplacementWasDeleted(t *testing.T) {
	for name, resume := range map[string]func(context.Context, hubcore.WebConfig, *appsource.Registry, appwire.ThreadResumeParams) error{
		"for a person": func(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadResumeParams) error {
			_, err := hubThreadResume(ctx, cfg, sources, params)
			return err
		},
		"for a message": func(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadResumeParams) error {
			_, err := hubThreadAutoResumeWithModel(ctx, cfg, sources, params, "")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, sources, stateDir := clearedConversationFixture(t)
			replaced, newest := coldReplacementThreadID, identifier.MustNewSessionID()
			cfg.RunDir, cfg.Roster, cfg.ResumeLocks = t.TempDir(), hubcore.NewRosterWithEntries(), hubcore.NewResumeLocks()
			stopAndResume(t, cfg.ResumeLocks, coldPreClearThreadID, replaced)
			clearAgain(t, cfg, stateDir, newest, 1)
			var launched []string
			cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
				launched = append(launched, req.SessionID)
				return rendezvous.Entry{}, errors.New("launch observed")
			}}
			web := NewWebServer(cfg)
			if response := mustDeleteSession(t, web, replaced); !slices.Equal(response.Deleted, []string{replaced}) {
				t.Fatalf("delete = %+v, want session %s alone", response, replaced)
			}

			if err := resume(t.Context(), web.cfg, sources, appwire.ThreadResumeParams{Ref: localAppRef(coldPreClearThreadID)}); err == nil {
				t.Fatal("the observed launch reported success")
			}
			if !slices.Equal(launched, []string{newest}) {
				t.Fatalf("resume of the conversation launched %q, want its current session %q", launched, newest)
			}
			if err := resume(t.Context(), web.cfg, sources, appwire.ThreadResumeParams{Ref: localAppRef(replaced)}); err == nil || len(launched) != 1 {
				t.Errorf("resume of the deleted session = %v with launches %q, want it refused", err, launched)
			}
		})
	}
}

// stopAndResume leaves locks as a force stop of the daemon that served current
// under conversation's ref does, once the conversation was resumed again.
func stopAndResume(t *testing.T, locks *hubcore.ResumeLocks, conversation, current string) {
	t.Helper()
	aliases := []string{conversation, current}
	fence := locks.BeginForceStop(aliases)
	if _, err := locks.PersistForceStop(aliases, current, daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	if err := locks.ConfirmForceStop(current); err != nil {
		t.Fatal(err)
	}
	fence.Finish(true)
	epoch := locks.RecoveryState(conversation).Epoch
	if err := locks.ExplicitResumeCompleted(conversation, epoch); err != nil {
		t.Fatal(err)
	}
	locks.RecordResolvedSession(conversation, current, epoch)
}

// The ID of the session that answers now names the conversation as well as its
// ref does.
func TestSessionDeleteByTheCurrentSessionRemovesTheConversation(t *testing.T) {
	cfg, _, _, sessions := threeTimesClearedFixture(t)
	cfg.Roster = hubcore.NewRosterWithEntries()
	response := mustDeleteSession(t, NewWebServer(cfg), sessions[len(sessions)-1])
	if !slices.Equal(slices.Sorted(slices.Values(response.Deleted)), slices.Sorted(slices.Values(sessions))) || len(response.Skipped) != 0 {
		t.Errorf("delete = %+v, want every session of the conversation %q", response, sessions)
	}
}

// A result opens the conversation its ref names. A session that was cleared has
// no conversation of its own to open, and two results never carry one ref.
func TestSearchFindsAClearedConversationOnlyThroughItsCurrentSession(t *testing.T) {
	cfg, _, _, sessions := threeTimesClearedFixture(t)
	newest := sessions[len(sessions)-1]
	index, err := hubcore.OpenMessageSearch(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	if _, err := index.Refresh(t.Context(), messageSearchSessions(cfg.Past.All())); err != nil {
		t.Fatal(err)
	}
	cfg.MessageSearch = index
	search := func(query string) appwire.SearchResponse {
		t.Helper()
		response, err := hubSearch(t.Context(), cfg, appwire.SearchParams{Query: query}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	if got := searchIDs(search("").Past); !slices.Equal(got, []string{newest}) {
		t.Errorf("past results = %q, want the current session %q", got, newest)
	}
	// Every session of the fixture was asked the same question.
	if got := searchIDs(search("question").InSessions); !slices.Equal(got, []string{newest}) {
		t.Errorf("message results = %q, want the current session %q", got, newest)
	}
	if got := searchIDs(search("pre-clear").InSessions); len(got) != 0 {
		t.Errorf("text from before the clear found %q, want nothing", got)
	}

	// A daemon outranks the saved record, so its conversation is the live row.
	cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry:     rendezvous.Entry{PID: 1, SourceID: appwire.LocalSourceID, SessionID: sessions[0], WorkspaceRef: localAppRef(sessions[0])},
		SessionID: sessions[0], Status: appwire.ThreadStatusIdle,
	})
	served := search("")
	if live, past := searchIDs(served.Live), searchIDs(served.Past); !slices.Equal(live, sessions[:1]) || len(past) != 0 {
		t.Errorf("live = %q, past = %q, want the served session %q alone", live, past, sessions[0])
	}
}

// A message names the session that accepted it. Only that session's journal can
// say what became of it, also when the conversation has moved on since.
func TestStatusOfAMessageFromBeforeTheClearComesFromTheSessionThatAcceptedIt(t *testing.T) {
	cfg, sources, stateDir := clearedConversationFixture(t)
	writeReflectedHumanNoteSnapshot(t, stateDir, coldPreClearThreadID, "before-clear", "note")
	writeReflectedHumanNoteSnapshot(t, stateDir, coldReplacementThreadID, "after-clear", "note")
	for name, tc := range map[string]struct{ threadID, answers string }{
		"the session that was cleared": {coldPreClearThreadID, "before-clear"},
		"the replacement":              {coldReplacementThreadID, "after-clear"},
		"the conversation":             {"", "after-clear"},
	} {
		t.Run(name, func(t *testing.T) {
			response, err := hubMutationStatus(t.Context(), cfg, sources, appwire.MutationStatusParams{
				Ref: localAppRef(coldPreClearThreadID), ThreadID: tc.threadID, ClientMutationIDs: []string{"before-clear", "after-clear"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(response.Receipts) != 1 || response.Receipts[0].ClientMutationID != tc.answers {
				t.Errorf("receipts = %+v, want %s alone", response.Receipts, tc.answers)
			}
		})
	}
}

// A cursor names an item of the session that was read. The rest of that item is
// in that session's journal, also when the conversation has moved on since.
func TestTheRestOfAnItemFromBeforeTheClearComesFromTheSessionThatWasRead(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cleared-0000000000")
	answer := strings.Repeat("answer", 4096)
	seedPastAnswerJournal(t, stateDir, coldPreClearThreadID, answer)
	sources := appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSource(appwire.LocalSourceID, func() []rendezvous.Entry { return nil }, nil))
	cfg := hubcore.WebConfig{StateDir: root, Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}
	server := newHubAppServer(cfg, sources)
	operations := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
	ref := localAppRef(coldPreClearThreadID)
	read, err := operations.read(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemLimit: 40,
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 19}, ItemTypes: []string{"agentMessage"}, MessageBytes: 64,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	item := truncatedItemWithCursor(t, read)

	clearAgain(t, cfg, stateDir, coldReplacementThreadID, 1)
	if whole := fetchedThreadItem(t, operations, ref, item.FetchCursor); whole.Text != answer {
		t.Fatalf("the fetched item holds %d bytes, want the %d bytes the cleared session answered with", len(whole.Text), len(answer))
	}
}

// The Board shows the conversation by its current session's age, and so does
// the rule that keeps messages out of archived sessions.
func TestSessionMessageAgesAClearedConversationByItsCurrentSession(t *testing.T) {
	cfg, sources, stateDir := clearedConversationFixture(t)
	meta, err := schema.LoadSessionMeta(stateDir, coldReplacementThreadID)
	if err != nil {
		t.Fatal(err)
	}
	meta.UpdatedAt = time.Now()
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	cfg.Past.RefreshOne(coldReplacementThreadID)
	cfg.PeerMessaging, cfg.Roster = true, hubcore.NewRosterWithEntries()
	owner := &sessionOperations{cfg: cfg, sources: sources, resolve: func(context.Context, string) (pinSession, error) { return pinSession{}, nil }}
	if _, err := owner.admitSessionMessage(t.Context(), appwire.ManagerView{Ref: "local:caller"}, appwire.SessionMessageRequest{
		Ref: localAppRef(coldPreClearThreadID), ClientMutationID: "m1", Text: "hello",
	}); err != nil {
		t.Errorf("a message to a conversation in current use was refused: %v", err)
	}
}

// A scheduled run names its session. A clear afterwards does not change how the
// run ended.
func TestPollOfARunFinishedBeforeTheClearReadsItsOwnSession(t *testing.T) {
	cfg, sources, stateDir := clearedConversationFixture(t)
	// The replacement ran less than the session it replaced, so it has no
	// record of the last run there.
	replacement := identifier.MustNewSessionID()
	now := time.Unix(1700003600, 0).UTC()
	seedPastJournal(t, stateDir, replacement, "", schema.SessionMeta{
		ProfileID: "openai", Model: "gpt-5", TurnCount: 1, WorkspaceRef: localAppRef(coldPreClearThreadID),
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
	}, schema.NewTurn(schema.TurnUserInput, llm.User("one question")))
	if _, ok := cfg.Past.Find(replacement); !ok {
		t.Fatal("the replacement is not saved")
	}
	saved := dispatchColdThreadRead(t, cfg, sources, appwire.ThreadReadParams{ThreadID: coldPreClearThreadID, IncludeTurns: true, ItemLimit: 40}).Thread.Turns
	last := saved[len(saved)-1]
	want, _, _ := findTurnStatus(saved, last.ID)
	adapter := &hubScheduleAdapter{cfg: cfg, sources: sources}
	status, err := adapter.PollTurn(t.Context(), localAppRef(coldPreClearThreadID), coldPreClearThreadID, last.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.DaemonDead || status.Status != want {
		t.Errorf("run = %+v, want the status %q its session recorded", status, want)
	}
}

// A ref formed from a replaced replacement's ID shows that session's history.
// Resuming under it must not take the conversation back from the newest one.
func TestResumeOfAReplacedReplacementStartsTheNewestSession(t *testing.T) {
	cfg, sources, _, sessions := threeTimesClearedFixture(t)
	cfg.ResumeLocks = hubcore.NewResumeLocks()
	replaced, newest := sessions[1], sessions[len(sessions)-1]
	read := dispatchColdThreadRead(t, cfg, sources, appwire.ThreadReadParams{Ref: localAppRef(replaced)}).Thread
	if read.ID != replaced || read.Evener.Ref != localAppRef(replaced) {
		t.Errorf("history served as session %s under %s, want %s under its own ref", read.ID, read.Evener.Ref, replaced)
	}
	target, _, err := resumeOwnershipStep(cfg, replaced)
	if err != nil {
		t.Fatal(err)
	}
	if target != newest {
		t.Errorf("resume starts %s, want %s", target, newest)
	}
}

// Two clients have an ended, cleared conversation open. What one sends starts
// the daemon, and the other sees it without reading again.
func TestEveryClientOfAnEndedClearedConversationSeesWhatOneSends(t *testing.T) {
	fixture := newStoppedSessionFixture(t)
	opened := identifier.MustNewSessionID()
	saved, ok := fixture.cfg.Past.Find(fixture.sessionID)
	if !ok {
		t.Fatal("the stopped session is not saved")
	}
	seedPastAnswerJournal(t, saved.StateDir, opened, "pre-clear answer")
	meta, err := schema.LoadSessionMeta(saved.StateDir, fixture.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	conversation := localAppRef(opened)
	meta.WorkspaceRef = conversation
	if err := schema.SaveSessionMeta(saved.StateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, ok := fixture.cfg.Past.Find(opened); !ok {
		t.Fatal("the cleared session is not saved")
	}
	fixture.cfg.Past.RefreshOne(fixture.sessionID)
	spawner := fixture.cfg.Spawner.(*fakeRPCSpawner)
	launch := spawner.resume
	spawner.resume = func(ctx context.Context, request hubcore.ResumeRequest) (rendezvous.Entry, error) {
		entry, err := launch(ctx, request)
		if err != nil {
			return entry, err
		}
		entry.WorkspaceRef = conversation
		writeRendezvous(t, fixture.cfg.RunDir, entry)
		return entry, nil
	}
	hub, _ := newHubRPCTestServerWithWeb(t, fixture.cfg)
	t.Cleanup(hub.Close)
	subscribed := appwire.ThreadReadParams{Ref: conversation, Subscribe: true}
	watcher, sender := dialHubRPCInitialized(t, hub), dialHubRPCInitialized(t, hub)
	for _, client := range []*appwire.Client{watcher, sender} {
		if _, err := client.ThreadRead(t.Context(), subscribed); err != nil {
			t.Fatal(err)
		}
	}
	if err := sender.Request(t.Context(), appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref: conversation, ClientMutationID: "m1", ExpectedInstanceID: fixture.sessionID,
		Input: []appwire.InputItem{{Type: "text", Text: "carry on"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	// The sender's next read attaches the hub to the daemon's frames.
	if _, err := sender.ThreadRead(t.Context(), subscribed); err != nil {
		t.Fatal(err)
	}

	emit := time.NewTicker(20 * time.Millisecond)
	defer emit.Stop()
	deadline := time.After(5 * time.Second)
	resynced := false
	for {
		select {
		case notification := <-watcher.Notifications():
			switch notification.Method {
			case appwire.NotifyEvenerThreadResync:
				resynced = true
			case appwire.NotifyThreadReasoningEffortChanged:
				if !resynced {
					t.Error("the client was not told that a daemon serves the conversation again")
				}
				return
			}
		case <-emit.C:
			fixture.daemon.Broadcast(fixture.sessionID, appwire.NotifyThreadReasoningEffortChanged, appwire.ThreadReasoningEffortChangedParams{
				ThreadID: fixture.sessionID, Ref: conversation, ReasoningEffort: "high",
			})
		case <-deadline:
			t.Fatal("no frame of the conversation reached the client that did not send")
		}
	}
}

// A daemon can die inside a clear, after the replacement took the conversation
// over and before anyone was told. Whoever has the conversation open is told to
// read again and gets the replacement, although the index had not seen it yet.
func TestClientsLearnOfAClearItsDaemonDiedIn(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cleared-0000000000")
	seedPastAnswerJournal(t, stateDir, coldPreClearThreadID, "pre-clear answer")
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	daemon := startAliasRecoveryDaemon(t, coldPreClearThreadID, coldPreClearThreadID)
	daemon.entry.StateDir = stateDir
	runDir := t.TempDir()
	writeRendezvous(t, runDir, daemon.entry)
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	cfg := testWebConfig(t, hubcore.WebConfig{StateDir: root, Past: past, Roster: roster, RunDir: runDir})
	hub := httptest.NewServer(http.HandlerFunc(newHubAppServer(cfg, newHubSourceRegistry(cfg)).ServeWebSocket))
	t.Cleanup(hub.Close)
	roster.Refresh()
	conversation := localAppRef(coldPreClearThreadID)
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: conversation, Subscribe: true}); err != nil {
		t.Fatal(err)
	}

	seedPastAnswerJournal(t, stateDir, coldReplacementThreadID, "replacement answer")
	recordClearedInto(t, stateDir, coldPreClearThreadID, coldReplacementThreadID)
	moved := daemon.entry
	moved.SessionID, moved.ThreadID = coldReplacementThreadID, coldReplacementThreadID
	writeRendezvous(t, runDir, moved)
	if err := daemon.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	roster.Refresh()

	awaitRelayResync(t, client.Notifications(), coldPreClearThreadID, conversation, 10*time.Second)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: conversation, Subscribe: true, IncludeTurns: true, ItemLimit: 40})
	if err != nil {
		t.Fatal(err)
	}
	assertReplacementAnswers(t, read.Thread)
}

// A client is told under the address it read with, and finds what it has open by
// that address. The conversation keeps its ref over a clear while the session
// that answers has an ID of its own, so each way to name the two hears of a
// rename, without a daemon to announce it. An ID counts before a ref.
func TestEveryReaderOfAnEndedClearedConversationHearsOfItsNewName(t *testing.T) {
	conversation, session := localAppRef(coldPreClearThreadID), localAppRef(coldReplacementThreadID)
	for name, reads := range map[string]struct {
		address appwire.ThreadReadParams
		wantRef string
	}{
		"the conversation":                  {appwire.ThreadReadParams{Ref: conversation}, conversation},
		"the conversation and its first ID": {appwire.ThreadReadParams{Ref: conversation, ThreadID: coldPreClearThreadID}, conversation},
		"the conversation and its session":  {appwire.ThreadReadParams{Ref: conversation, ThreadID: coldReplacementThreadID}, session},
		"the session's own ref":             {appwire.ThreadReadParams{Ref: session}, session},
		"the session's ID without a ref":    {appwire.ThreadReadParams{ThreadID: coldReplacementThreadID}, session},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cfg, sources, _ := clearedConversationFixture(t)
			hub := httptest.NewServer(http.HandlerFunc(newHubAppServer(testWebConfig(t, cfg), sources).ServeWebSocket))
			t.Cleanup(hub.Close)
			reader, renamer := dialHubRPCInitialized(t, hub), dialHubRPCInitialized(t, hub)
			reads.address.Subscribe = true
			if _, err := reader.ThreadRead(ctx, reads.address); err != nil {
				t.Fatal(err)
			}
			if err := renamer.Request(ctx, appwire.MethodEvenerThreadNameSet, appwire.ThreadNameSetParams{Ref: conversation, Name: "renamed"}, nil); err != nil {
				t.Fatal(err)
			}
			got := awaitThreadNameChanged(ctx, t, name, reader)
			want := appwire.ThreadNameChangedParams{ThreadID: coldReplacementThreadID, Ref: reads.wantRef, Name: "renamed", Source: "user"}
			if got != want {
				t.Errorf("name change = %+v, want %+v", got, want)
			}
		})
	}
}

// A session that a later clear replaced answers for itself alone. Its new name
// reaches the readers of that session and no reader of the conversation, who
// have another session open.
func TestTheNewNameOfAReplacedSessionIsNoNewsOfItsConversation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg, sources, stateDir := clearedConversationFixture(t)
	current := identifier.MustNewSessionID()
	clearAgain(t, cfg, stateDir, current, 1)
	hub := httptest.NewServer(http.HandlerFunc(newHubAppServer(testWebConfig(t, cfg), sources).ServeWebSocket))
	t.Cleanup(hub.Close)
	conversation, replaced := localAppRef(coldPreClearThreadID), localAppRef(coldReplacementThreadID)
	readers := map[string]*appwire.Client{conversation: dialHubRPCInitialized(t, hub), replaced: dialHubRPCInitialized(t, hub)}
	for ref, reader := range readers {
		if _, err := reader.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
			t.Fatal(err)
		}
	}
	renamer := dialHubRPCInitialized(t, hub)
	// The conversation is renamed last, so the first change its reader hears of
	// shows whether the other one reached it.
	for _, rename := range []appwire.ThreadNameSetParams{{Ref: replaced, Name: "before"}, {Ref: conversation, Name: "now"}} {
		if err := renamer.Request(ctx, appwire.MethodEvenerThreadNameSet, rename, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []appwire.ThreadNameChangedParams{
		{ThreadID: current, Ref: conversation, Name: "now", Source: "user"},
		{ThreadID: coldReplacementThreadID, Ref: replaced, Name: "before", Source: "user"},
	} {
		if got := awaitThreadNameChanged(ctx, t, want.Ref, readers[want.Ref]); got != want {
			t.Errorf("the reader of %s first heard of %+v, want %+v", want.Ref, got, want)
		}
	}
}
