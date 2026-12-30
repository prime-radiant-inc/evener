package agent

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestSessionNamerUsableSkipsOneShot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name            string
		turnEndsProcess bool
		nonInteractive  bool
		want            bool
	}{
		{name: "persistent interactive", turnEndsProcess: false, nonInteractive: false, want: true},
		{name: "persistent non-interactive", turnEndsProcess: false, nonInteractive: true, want: true},
		{name: "one-shot non-interactive", turnEndsProcess: true, nonInteractive: true, want: false},
		{name: "one-shot turn-ends-process", turnEndsProcess: true, nonInteractive: false, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t, withConfig(SessionConfig{
				StateDir:        t.TempDir(),
				TurnEndsProcess: tc.turnEndsProcess,
				NonInteractive:  tc.nonInteractive,
			}))
			if got := sess.sessionNamerUsable(); got != tc.want {
				t.Fatalf("sessionNamerUsable() = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("one-shot initial prompt does not launch namer", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		sess := newSession(t, withConfig(SessionConfig{
			StateDir:        t.TempDir(),
			TurnEndsProcess: true,
			NonInteractive:  true,
		}))
		sess.nameSessionFromTextFunc = func(context.Context, string, string) error {
			calls.Add(1)
			return nil
		}
		sess.launchInitialPromptNamer(context.Background(), "fix the flaky test")
		sess.sendersWG.Wait()
		if got := calls.Load(); got != 0 {
			t.Fatalf("one-shot launchInitialPromptNamer invoked namer %d times, want 0", got)
		}
	})
}

// TestApplySessionNameResult_UnchangedKeepsTitleAndSkipsEffects pins the
// apply-side half of preserve-by-default: an unchanged result leaves the
// naming state alone, emits no name-changed event, and triggers no autosave.
func TestApplySessionNameResult_UnchangedKeepsTitleAndSkipsEffects(t *testing.T) {
	t.Parallel()
	fs := &metaWriteCountingFS{Fs: afero.NewMemMapFs()}
	sess := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), testOnly: testConfig{metaFS: fs}}))
	seededAt := seedNamingState(sess, "Fix Parser Crashes", naming.SourcePrompt)
	drainPendingEvents(sess)
	fs.resetWrites()

	if err := sess.applySessionNameResult(naming.Result{Unchanged: true, Source: naming.SourceCompaction}, naming.UngatedFoldRevision); err != nil {
		t.Fatalf("applySessionNameResult: %v", err)
	}

	sess.mu.Lock()
	title := sess.naming.Status()
	sess.mu.Unlock()
	if title.Name != "Fix Parser Crashes" || title.Source != naming.SourcePrompt {
		t.Fatalf("naming = %q/%q, want the seeded title and source untouched", title.Name, title.Source)
	}
	if !title.UpdatedAt.Equal(seededAt) {
		t.Fatalf("naming updated = %v, want %v", title.UpdatedAt, seededAt)
	}
	if got := len(sessionNameChangedEvents(drainPendingEvents(sess))); got != 0 {
		t.Fatalf("session name changed events = %d, want 0", got)
	}
	if got := fs.writeCount(); got != 0 {
		t.Fatalf("metadata writes = %d, want 0 autosaves", got)
	}

	// The publication and closing gates run before the no-op, exactly as they
	// run before a rename.
	sess.mu.Lock()
	sess.newestPublishedFoldRevision = 5
	sess.mu.Unlock()
	if err := sess.applySessionNameResult(naming.Result{Unchanged: true, Source: naming.SourceCompaction}, 4); err != nil {
		t.Fatalf("stale unchanged applySessionNameResult: %v", err)
	}
	sess.mu.Lock()
	sess.closing = true
	sess.mu.Unlock()
	if err := sess.applySessionNameResult(naming.Result{Unchanged: true, Source: naming.SourceCompaction}, naming.UngatedFoldRevision); !errors.Is(err, context.Canceled) {
		t.Fatalf("closing unchanged error = %v, want context.Canceled", err)
	}
	if got := len(sessionNameChangedEvents(drainPendingEvents(sess))); got != 0 {
		t.Fatalf("gated unchanged name changed events = %d, want 0", got)
	}
	if got := fs.writeCount(); got != 0 {
		t.Fatalf("gated unchanged metadata writes = %d, want 0", got)
	}
	if got := sess.currentSessionName(); got != "Fix Parser Crashes" {
		t.Fatalf("Name after gated unchanged applies = %q, want the seeded title", got)
	}
}

// TestApplySessionNameResult_ChangedUpdatesTitlePersistsAndGates pins the
// changed-goal path end to end: a genuine replacement updates the naming
// state, autosaves before emitting the event, and honors the fold-publication
// staleness gate.
func TestApplySessionNameResult_ChangedUpdatesTitlePersistsAndGates(t *testing.T) {
	t.Parallel()
	fs := &metaWriteCountingFS{Fs: afero.NewMemMapFs()}
	dir := realTempDirForTest(t)
	cfg := SessionConfig{StateDir: dir, testOnly: testConfig{metaFS: fs}}
	cfg.spawn.descendantEvent = func(ev events.SessionEvent) {
		if changed, ok := ev.Data.(events.SessionNameChangedData); ok {
			meta, err := schema.LoadSessionMetaWithFS(fs, dir, ev.SessionID)
			if err != nil || meta.Name != changed.Name {
				t.Errorf("name at notification = %q, %v; want %q", meta.Name, err, changed.Name)
			}
		}
	}
	sess := newSession(t, withConfig(cfg))
	seedNamingState(sess, "Old Title", naming.SourcePrompt)
	drainPendingEvents(sess)
	fs.resetWrites()

	if err := sess.applySessionNameResult(naming.Result{Name: "New Overarching Goal", Source: naming.SourceCompaction}, naming.UngatedFoldRevision); err != nil {
		t.Fatalf("applySessionNameResult: %v", err)
	}
	if got := sess.Meta().Name; got != "New Overarching Goal" {
		t.Fatalf("Name = %q, want New Overarching Goal", got)
	}
	if got := sess.Meta().NameSource; got != naming.SourceCompaction {
		t.Fatalf("NameSource = %q, want compaction", got)
	}
	changed := sessionNameChangedEvents(drainPendingEvents(sess))
	if len(changed) != 1 || changed[0].Name != "New Overarching Goal" {
		t.Fatalf("name changed events = %#v, want one New Overarching Goal", changed)
	}
	if fs.writeCount() == 0 {
		t.Fatal("metadata writes = 0, want the changed title autosaved")
	}

	// A naming attempt launched for an older fold must not overwrite a newer
	// publication's title.
	sess.mu.Lock()
	sess.newestPublishedFoldRevision = 7
	sess.mu.Unlock()
	fs.resetWrites()
	if err := sess.applySessionNameResult(naming.Result{Name: "Stale Fold Title", Source: naming.SourceCompaction}, 6); err != nil {
		t.Fatalf("stale applySessionNameResult: %v", err)
	}
	if got := sess.Meta().Name; got != "New Overarching Goal" {
		t.Fatalf("Name after stale fold = %q, want New Overarching Goal", got)
	}
	if got := len(sessionNameChangedEvents(drainPendingEvents(sess))); got != 0 {
		t.Fatalf("stale fold name changed events = %d, want 0", got)
	}
	if got := fs.writeCount(); got != 0 {
		t.Fatalf("stale fold metadata writes = %d, want 0", got)
	}
}

// TestNameSessionFromText_UserSetTitleImmutable pins that a user-set title is
// never re-derived by compaction naming.
func TestNameSessionFromText_UserSetTitleImmutable(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		t.Error("namer called for a user-set title")
		return llm.Response{Message: llm.Assistant(`{"changed":true,"name":"Overwritten"}`)}
	})
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withConfig(SessionConfig{StateDir: t.TempDir()}))
	seedNamingState(sess, "User Chosen Title", naming.SourceUser)

	if err := sess.nameSessionFromText(context.Background(), naming.SourceCompaction, "[CONTEXT SUMMARY] unrelated work"); err != nil {
		t.Fatalf("nameSessionFromText: %v", err)
	}
	if got := sess.Meta().Name; got != "User Chosen Title" {
		t.Fatalf("Name = %q, want the user-set title", got)
	}
}

// metaWriteCountingFS counts filesystem opens that can write. It makes "no
// autosave" observable without inspecting timing or log output.
type metaWriteCountingFS struct {
	afero.Fs
	mu     sync.Mutex
	writes int
}

func (fs *metaWriteCountingFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE) != 0 {
		fs.mu.Lock()
		fs.writes++
		fs.mu.Unlock()
	}
	return fs.Fs.OpenFile(name, flag, perm)
}

func (fs *metaWriteCountingFS) writeCount() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.writes
}

func (fs *metaWriteCountingFS) resetWrites() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.writes = 0
}

func seedNamingState(sess *Session, value, source string) time.Time {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	now := sess.sclock().Now().UTC()
	sess.naming = naming.Restore(value, source, now)
	return now
}

func sessionNameChangedEvents(evs []events.SessionEvent) []events.SessionNameChangedData {
	var changed []events.SessionNameChangedData
	for _, ev := range evs {
		if data, ok := ev.Data.(events.SessionNameChangedData); ok {
			changed = append(changed, data)
		}
	}
	return changed
}

// A late name result never replaces a user-chosen title, whatever its source.
func TestApplySessionNameResultKeepsAUserTitle(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.naming.ApplyUser("manual", time.Time{})
	for _, source := range []string{naming.SourceCompaction, naming.SourcePrompt} {
		if err := s.applySessionNameResult(naming.Result{Name: "late", Source: source}, naming.UngatedFoldRevision); err != nil {
			t.Fatalf("applySessionNameResult(%s): %v", source, err)
		}
	}
	if title := s.naming.Status(); title.Name != "manual" || title.Source != naming.SourceUser {
		t.Fatalf("naming = %q from %q, want the user title kept", title.Name, title.Source)
	}
}

// A compaction turn with no text, or one that lands on a user-titled session,
// is not named and returns no error.
func TestNameSessionFromCompactionTurnSkipsTurnsItCannotName(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.nameSessionFromCompactionTurn(context.Background(), schema.NewTurn(schema.TurnSummary, llm.User(" "))); err != nil {
		t.Fatalf("empty summary: %v", err)
	}
	s.naming.ApplyUser("manual", time.Time{})
	if err := s.nameSessionFromCompactionTurn(context.Background(), schema.NewTurn(schema.TurnSummary, llm.User("summary"))); err != nil {
		t.Fatalf("user-titled session: %v", err)
	}
	if title := s.naming.Status(); title.Name != "manual" {
		t.Fatalf("title = %q, want the user title kept", title.Name)
	}
}

// A provider failure while naming is returned to the caller as the provider's
// error.
func TestNameSessionFromTextReturnsTheProviderFailure(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{
		Provider:  "openai",
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("unused") },
		FaultResponder: func(llm.Request) error {
			return llm.ErrorFromHTTPStatus("openai", 400, "bad request", nil, nil)
		},
	})
	s := &Session{stateDir: t.TempDir(), id: "failure", client: client, profile: WithCheapModel(NewOpenAIProfile("main"), "cheap")}
	s.cfg.LLMSleep = func(context.Context, time.Duration) error { return nil }
	s.cfg.testOnly.namerClient = client
	err := s.nameSessionFromText(context.Background(), naming.SourcePrompt, "fail")
	if _, ok := errors.AsType[llm.Error](err); !ok {
		t.Fatalf("nameSessionFromText error = %v, want the provider's llm.Error", err)
	}
	if title := s.naming.Status(); title.Name != "" {
		t.Fatalf("title = %q after a failed naming, want none", title.Name)
	}
}

// A closing session starts no naming work for a compaction turn; an open one
// names the session from it.
func TestLaunchCompactionNamerStartsNothingWhileClosing(t *testing.T) {
	t.Parallel()
	summary := schema.NewTurn(schema.TurnSummary, llm.User("summary"))
	for _, tc := range []struct {
		name    string
		closing bool
		want    int32
	}{
		{"open", false, 1},
		{"closing", true, 0},
	} {
		s := &Session{stateDir: t.TempDir(), profile: WithCheapModel(NewOpenAIProfile("main"), "cheap"), closing: tc.closing}
		var named atomic.Int32
		s.nameSessionFromTextFunc = func(context.Context, string, string) error { named.Add(1); return nil }
		s.launchCompactionNamer(context.Background(), summary)
		s.sendersWG.Wait()
		if got := named.Load(); got != tc.want {
			t.Errorf("%s: naming ran %d times, want %d", tc.name, got, tc.want)
		}
	}
}
