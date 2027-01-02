package agent

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/installid"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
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

func newNamerSession(t *testing.T, profile *provider.Profile, steps ...func(llm.Request) llm.Response) *Session {
	t.Helper()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", steps...))
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

func TestSessionNameFromPrompt_UpdatesMetaAndAdvisoryLog(t *testing.T) {
	t.Parallel()
	sess := newNamerSession(t, NewOpenAIProfile("gpt-5.2"), func(req llm.Request) llm.Response {
		if req.Model != "gpt-5.2" {
			t.Fatalf("model = %q, want active model", req.Model)
		}
		return llm.Response{
			Message: llm.Assistant(`{"name":"Fix Flaky Test"}`),
			Usage:   llm.Usage{TotalTokens: 7},
		}
	})
	dir := sess.stateDir

	if err := sess.nameSessionFromText(context.Background(), naming.SourcePrompt, "fix the flaky test"); err != nil {
		t.Fatalf("nameSessionFromText: %v", err)
	}

	meta := sess.Meta()
	if meta.Name != "Fix Flaky Test" {
		t.Fatalf("Name = %q, want Fix Flaky Test", meta.Name)
	}
	if meta.NameSource != naming.SourcePrompt {
		t.Fatalf("NameSource = %q, want prompt", meta.NameSource)
	}
	if meta.NameUpdatedAt.IsZero() {
		t.Fatal("NameUpdatedAt is zero")
	}

	persisted, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if persisted.Name != "Fix Flaky Test" {
		t.Fatalf("persisted Name = %q, want Fix Flaky Test", persisted.Name)
	}

	log := mustNewSessionLog(t, schema.SessionLogPath(dir, sess.ID()))
	entries := log.Entries()
	if len(entries) != 1 {
		t.Fatalf("log entries = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Kind != "advisory" || entry.Action != "session_namer" || entry.Outcome != "success" {
		t.Fatalf("advisory entry mismatch: %+v", entry)
	}
	if !strings.Contains(entry.Summary, meta.Name) || !strings.Contains(entry.Summary, meta.NameSource) {
		t.Fatalf("summary = %q, want prompt-derived name", entry.Summary)
	}
}

func TestSessionNameFromPrompt_LogsAdvisoryFailureWithoutFailingSession(t *testing.T) {
	t.Parallel()
	sess := newNamerSession(t, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"), func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"name":"!!!"}`)}
	})
	dir := sess.stateDir

	namingErr := sess.nameSessionFromText(context.Background(), naming.SourcePrompt, "!!!")
	if namingErr == nil {
		t.Fatal("expected naming error")
	}

	if got := sess.Meta().Name; got != "" {
		t.Fatalf("Name = %q, want empty after failure", got)
	}
	log := mustNewSessionLog(t, schema.SessionLogPath(dir, sess.ID()))
	entries := log.Entries()
	if len(entries) != 1 {
		t.Fatalf("log entries = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Kind != "advisory" || entry.Action != "session_namer" || entry.Outcome != "failure" {
		t.Fatalf("failure advisory mismatch: %+v", entry)
	}
	if len(entry.Failures) != 1 || entry.Failures[0] != namingErr.Error() {
		t.Fatalf("failures = %#v, want generated-name error", entry.Failures)
	}
}

func TestSessionLaunchesInitialPromptNamerAsynchronously(t *testing.T) {
	t.Parallel()
	sess := newNamerSession(t, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"))

	started := make(chan struct{}, 1)
	done := make(chan struct{})
	sess.nameSessionFromTextFunc = func(ctx context.Context, source, text string) error {
		if source != naming.SourcePrompt {
			t.Errorf("source = %q, want prompt", source)
		}
		if text != "initial task" {
			t.Errorf("text = %q, want initial task", text)
		}
		started <- struct{}{}
		<-done
		return nil
	}

	sess.launchInitialPromptNamer(context.Background(), "initial task")
	testwait.Receive(t, "the initial prompt namer to start", started)
	close(done)
}

func TestSessionInitialPromptNamerSkipsWhilePending(t *testing.T) {
	t.Parallel()
	sess := newNamerSession(t, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"))

	// entered is buffered to count namer goroutine launches. Each goroutine sends
	// once on entry (before blocking on done) so we can tally them deterministically.
	entered := make(chan struct{}, 2)
	done := make(chan struct{})
	sess.nameSessionFromTextFunc = func(ctx context.Context, source, text string) error {
		entered <- struct{}{}
		<-done
		return nil
	}

	sess.launchInitialPromptNamer(context.Background(), "initial task")
	testwait.Receive(t, "the initial prompt namer to start", entered)

	// While the first namer goroutine is still in flight, a second launch must
	// be suppressed by the promptPending guard. Call it synchronously — if it
	// bypasses the guard it will have spawned a goroutine before returning.
	sess.launchInitialPromptNamer(context.Background(), "later task")

	// Unblock goroutines then join via sess.Close() (which drains sendersWG).
	// After Close() returns every spawned goroutine has run to completion, so
	// any spurious second goroutine would already have sent to entered.
	close(done)
	sess.Close()

	select {
	case <-entered:
		t.Fatal("second namer goroutine was started while first was still pending")
	default:
	}
}

func TestSessionProcessInput_LaunchesInitialPromptNamerWithoutConfiguredCheapModel(t *testing.T) {
	t.Parallel()
	sess := newNamerSession(t, NewOpenAIProfile("gpt-5.2"), func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("c1", "done"))
	})

	started := make(chan string, 1)
	sess.nameSessionFromTextFunc = func(ctx context.Context, source, text string) error {
		if source != naming.SourcePrompt {
			t.Errorf("source = %q, want prompt", source)
		}
		started <- text
		return nil
	}

	if out, err := sess.ProcessInput(context.Background(), "ship the router cleanup", nil); err != nil || strings.TrimSpace(out) != "done" {
		t.Fatalf("ProcessInput = %q, %v; want done, nil", out, err)
	}
	got := testwait.Receive(t, "the initial prompt namer to start", started)
	if got != "ship the router cleanup" {
		t.Fatalf("namer text = %q, want initial prompt", got)
	}
}

func TestSessionNameFromCompactionTurn_RefreshesPromptName(t *testing.T) {
	t.Parallel()
	var gotText string
	sess := newNamerSession(t, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"), func(req llm.Request) llm.Response {
		gotText = messagesText(req.Messages)
		return llm.Response{Message: llm.Assistant(`{"changed":true,"name":"Compacted Parser Fixes"}`)}
	})
	seedNamingState(sess, "Initial Prompt Name", naming.SourcePrompt)

	turn := schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nImplemented parser fixes and regression tests."))
	if err := sess.nameSessionFromCompactionTurn(context.Background(), turn); err != nil {
		t.Fatalf("nameSessionFromCompactionTurn: %v", err)
	}

	if !strings.Contains(gotText, turn.Message.Text()) {
		t.Fatalf("text = %q, want compaction turn text", gotText)
	}
	meta := sess.Meta()
	if meta.Name != "Compacted Parser Fixes" || meta.NameSource != naming.SourceCompaction {
		t.Fatalf("meta name/source = %q/%q, want compaction refresh", meta.Name, meta.NameSource)
	}
}

// TestSessionNameFromCompactionTurn_SendsCurrentTitleToLLM proves the session's
// existing title crosses into the naming request on the compaction refresh
// path: the model can then keep a goal-level title instead of re-deriving one
// from checkpoint text that may have lost the original goal.
func TestSessionNameFromCompactionTurn_SendsCurrentTitleToLLM(t *testing.T) {
	t.Parallel()
	sess := newNamerSession(t, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"), func(req llm.Request) llm.Response {
		joined := messagesText(req.Messages)
		if !strings.Contains(joined, "Fix Parser Crashes") {
			t.Errorf("naming request missing current title: %q", joined)
		}
		return llm.Response{Message: llm.Assistant(`{"changed":false,"name":""}`)}
	})
	seedNamingState(sess, "Fix Parser Crashes", naming.SourcePrompt)

	turn := schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]\nWorking Notes: debugging test failures"))
	if err := sess.nameSessionFromCompactionTurn(context.Background(), turn); err != nil {
		t.Fatalf("nameSessionFromCompactionTurn: %v", err)
	}
	if got := sess.Meta().Name; got != "Fix Parser Crashes" {
		t.Fatalf("Name = %q, want preserved title", got)
	}
}

func TestSessionNameFromCompactionTurn_SkipsNonCompactionAndManualName(t *testing.T) {
	t.Parallel()
	sess := newNamerSession(t, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"))

	calls := 0
	sess.nameSessionFromTextFunc = func(ctx context.Context, source, text string) error {
		calls++
		return nil
	}

	if err := sess.nameSessionFromCompactionTurn(context.Background(), schema.NewTurn(schema.TurnAssistant, llm.Assistant("not compaction"))); err != nil {
		t.Fatalf("non-compaction turn error: %v", err)
	}
	if calls != 0 {
		t.Fatalf("calls after non-compaction turn = %d, want 0", calls)
	}

	seedNamingState(sess, "Manual Release Name", "manual")
	if err := sess.nameSessionFromCompactionTurn(context.Background(), schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]\nRelease work"))); err != nil {
		t.Fatalf("manual-name compaction turn error: %v", err)
	}
	if calls != 0 {
		t.Fatalf("calls after manual name = %d, want 0", calls)
	}
	if got := sess.Meta().Name; got != "Manual Release Name" {
		t.Fatalf("Name = %q, want manual name preserved", got)
	}
}

func TestSessionLaunchesCompactionNamerAsynchronously(t *testing.T) {
	t.Parallel()
	sess := newNamerSession(t, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"))

	started := make(chan struct{}, 1)
	done := make(chan struct{})
	sess.nameSessionFromTextFunc = func(ctx context.Context, source, text string) error {
		if source != naming.SourceCompaction {
			t.Errorf("source = %q, want compaction", source)
		}
		if !strings.Contains(text, "router cleanup") {
			t.Errorf("text = %q, want compaction text", text)
		}
		started <- struct{}{}
		<-done
		return nil
	}

	sess.launchCompactionNamer(context.Background(), schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]\nrouter cleanup")))
	testwait.Receive(t, "the compaction namer to start", started)
	close(done)
}

func TestRestoreSessionFromMeta_PreservesManualNameAgainstCompaction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	meta := schema.SessionMeta{
		ID:            "01TESTSESSIONMANUALNAME000000",
		ProfileID:     "openai",
		Model:         "gpt-5.2",
		CreatedAt:     time.Now().UTC(),
		Name:          "Manual Release Name",
		NameSource:    "manual",
		NameUpdatedAt: time.Now().UTC(),
	}
	sess, err := RestoreSessionFromMeta(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()

	calls := 0
	sess.nameSessionFromTextFunc = func(ctx context.Context, source, text string) error {
		calls++
		return nil
	}
	if err := sess.nameSessionFromCompactionTurn(context.Background(), schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nrelease work"))); err != nil {
		t.Fatalf("nameSessionFromCompactionTurn: %v", err)
	}
	if calls != 0 {
		t.Fatalf("namer calls = %d, want 0 for restored manual name", calls)
	}
	got := sess.Meta()
	if got.Name != "Manual Release Name" || got.NameSource != "manual" {
		t.Fatalf("restored name/source = %q/%q, want manual name preserved", got.Name, got.NameSource)
	}
}

// namerQuotaHarness is a session whose namer always fails, with a tally of how
// many times the provider was actually reached.
type namerQuotaHarness struct {
	sess     *Session
	dir      string
	namerErr error

	mu    sync.Mutex
	calls int
}

func (h *namerQuotaHarness) callCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

// namerQuotaSwitchProvider is the provider these tests switch to when they
// exercise SetModel. It is a second provider instance with its own allowance,
// which is the whole point: a spent allowance belongs to the account behind one
// provider, so a switch to another one is the user's remedy for it.
const namerQuotaSwitchProvider = "anthropic"

// namerQuotaSwitchTarget resolves the one cross-provider ref these tests use.
// The target configures its own cheap model so the switch also exercises
// explicit cross-provider naming while quota state controls whether it runs.
func namerQuotaSwitchTarget(ref string) (*provider.Profile, error) {
	name, model, ok := strings.Cut(ref, "/")
	if !ok || name != namerQuotaSwitchProvider {
		return nil, nil
	}
	return WithCheapModel(newAnthropicProfile(model), "claude-haiku-4-5"), nil
}

// newNamerQuotaHarness builds a session whose cheap-model namer client always
// returns namerErr. LLMSleep is a no-op so a retryable failure does not burn
// GenerateObject's real 1+2+4+8s backoff as wall time.
func newNamerQuotaHarness(t *testing.T, namerErr error) *namerQuotaHarness {
	t.Helper()
	dir := t.TempDir()

	h := &namerQuotaHarness{dir: dir, namerErr: namerErr}
	namerClient := llm.NewClient()
	// Both the launch provider and the switch target fail the same way, so a
	// post-switch naming attempt is counted rather than dying on a missing
	// adapter.
	namerClient.Register(h.failingNamerAdapter(t, "openai"))
	namerClient.Register(h.failingNamerAdapter(t, namerQuotaSwitchProvider))

	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("ok")}
	}})
	client.Register(&agenttest.ScriptedAdapter{Provider: namerQuotaSwitchProvider, Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("ok")}
	}})

	cfg := SessionConfig{
		StateDir:       dir,
		LLMSleep:       func(context.Context, time.Duration) error { return nil },
		ResolveProfile: namerQuotaSwitchTarget,
	}
	cfg.testOnly.namerClient = namerClient
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano")
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	h.sess = sess
	return h
}

// failingNamerAdapter is an adapter for providerName that tallies each call and
// then fails it with the harness's error.
func (h *namerQuotaHarness) failingNamerAdapter(t *testing.T, providerName string) *agenttest.ScriptedAdapter {
	t.Helper()
	return &agenttest.ScriptedAdapter{
		Provider: providerName,
		FaultResponder: func(llm.Request) error {
			h.mu.Lock()
			h.calls++
			h.mu.Unlock()
			return h.namerErr
		},
		Responder: func(llm.Request) llm.Response {
			t.Error("namer Responder reached; FaultResponder should have failed the call")
			return llm.Response{}
		},
	}
}

// namerFailureAdvisories counts the session log's session_namer failure entries.
func (h *namerQuotaHarness) namerFailureAdvisories(t *testing.T) int {
	t.Helper()
	log := mustNewSessionLog(t, schema.SessionLogPath(h.dir, h.sess.ID()))
	count := 0
	for _, entry := range log.Entries() {
		if entry.Action == "session_namer" && entry.Outcome == "failure" {
			count++
		}
	}
	return count
}

// namerIdle reports whether no naming call is still in flight.
func (h *namerQuotaHarness) namerIdle() bool {
	h.sess.mu.Lock()
	defer h.sess.mu.Unlock()
	return !h.sess.naming.Status().PromptPending
}

// awaitSettledFailures blocks until want failure advisories have been written
// AND no naming call is still in flight.
//
// Both conditions are load-bearing, and waiting on the advisory alone is a race.
// nameSessionFromText writes the advisory and returns; only then does the
// launcher goroutine call naming.State.ClearPromptPendingAfterAttempt. Between those two steps the advisory is already
// visible on disk while promptPending is still set, so an advisory-only wait can
// resume inside that window -- and the next launch would then be suppressed by
// the in-flight pending guard rather than by the quota state.
//
// That is a different mechanism, and it makes these tests measure the wrong
// thing in both directions: the quota tests would pass even without the
// suppression fix, and the transient test would fail even with it. Observed
// once as exactly that failure under -tags evenerfuzz. It is load-dependent, so
// the proof of record is a mutation: inject a delay between those two lines and
// an advisory-only wait fails while this one holds.
//
// The suppression decision itself is recorded before the advisory is written, so
// once both conditions hold the session has fully settled.
func (h *namerQuotaHarness) awaitSettledFailures(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if h.namerFailureAdvisories(t) >= want && h.namerIdle() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d settled namer failures; advisories=%d idle=%v provider calls=%d",
		want, h.namerFailureAdvisories(t), h.namerIdle(), h.callCount())
}

// quotaExhausted429 is the error a provider returns when the plan allowance is
// spent -- the condition kata bmgz observed, whose reset was days away.
func quotaExhausted429() error {
	raw := map[string]any{
		"error": map[string]any{
			"code":    "usage_limit_reached",
			"message": "The usage limit has been reached",
		},
	}
	return llm.ErrorFromHTTPStatus("openai", http.StatusTooManyRequests, "", raw, nil)
}

// transientRateLimit429 is an ordinary "slow down" 429: same status code, and
// it clears in seconds rather than days.
func transientRateLimit429() error {
	raw := map[string]any{
		"error": map[string]any{"code": "rate_limit_exceeded", "message": "Rate limit reached"},
	}
	return llm.ErrorFromHTTPStatus("openai", http.StatusTooManyRequests, "", raw, nil)
}

// TestSessionNamerStopsAfterQuotaExhaustionOnPromptPath is the kata's core stop
// condition. The namer's guard resets after every failure, so before this fix a
// spent allowance was re-dispatched on every user turn for the life of the
// session -- each one a wasted round trip plus a failure advisory.
func TestSessionNamerStopsAfterQuotaExhaustionOnPromptPath(t *testing.T) {
	t.Parallel()
	h := newNamerQuotaHarness(t, quotaExhausted429())

	h.sess.launchInitialPromptNamer(context.Background(), "first task")
	h.awaitSettledFailures(t, 1)

	// Two more turns, each launched only after the previous attempt settled.
	h.sess.launchInitialPromptNamer(context.Background(), "second task")
	h.sess.launchInitialPromptNamer(context.Background(), "third task")
	h.sess.Close()

	if got := h.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1: a spent allowance must not be re-dispatched every turn", got)
	}
	if got := h.namerFailureAdvisories(t); got != 1 {
		t.Errorf("failure advisories = %d, want 1: suppressed turns must not add session-log noise", got)
	}
}

// TestSessionNamerStopsAfterQuotaExhaustionOnCompactionPath covers the second
// launch path. Both paths gate on the same availability predicate, and this
// test is what keeps that true for the compaction one.
func TestSessionNamerStopsAfterQuotaExhaustionOnCompactionPath(t *testing.T) {
	t.Parallel()
	h := newNamerQuotaHarness(t, quotaExhausted429())

	turn := schema.Turn{Kind: schema.TurnSummary, Message: llm.Assistant("a compaction summary")}
	h.sess.launchCompactionNamer(context.Background(), turn)
	h.awaitSettledFailures(t, 1)

	h.sess.launchCompactionNamer(context.Background(), turn)
	h.sess.launchCompactionNamer(context.Background(), turn)
	h.sess.Close()

	if got := h.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1: compaction naming must stop on a spent allowance too", got)
	}
}

// TestSessionNamerResumesAfterCrossProviderModelSwitch pins the escape hatch.
// A spent allowance belongs to the account behind one provider, and switching
// providers is the remedy the error itself pushes the user toward -- so the
// session-lifetime latch must not outlive the profile it was learned on, or the
// remedy leaves naming permanently dead.
func TestSessionNamerResumesAfterCrossProviderModelSwitch(t *testing.T) {
	t.Parallel()
	h := newNamerQuotaHarness(t, quotaExhausted429())

	h.sess.launchInitialPromptNamer(context.Background(), "first task")
	h.awaitSettledFailures(t, 1)
	if got := h.callCount(); got != 1 {
		t.Fatalf("provider calls before switch = %d, want 1", got)
	}

	if err := h.sess.SetModel("", namerQuotaSwitchProvider+"/claude-opus-4-6"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if got := h.sess.currentProfile().CheapProvider(); got != namerQuotaSwitchProvider {
		t.Fatalf("cheap provider after switch = %q, want %q: the switch did not reach a fresh allowance",
			got, namerQuotaSwitchProvider)
	}

	h.sess.launchInitialPromptNamer(context.Background(), "second task")
	h.awaitSettledFailures(t, 2)
	h.sess.Close()

	if got := h.callCount(); got != 2 {
		t.Errorf("provider calls = %d, want 2: a model switch must give the namer a fresh allowance to try", got)
	}
}

// TestSessionNamerResumesAfterSameProviderModelSwitch pins the deliberately
// broad reading of the same rule: the latch clears on any switch, not only a
// cross-provider one. What it protects against is spending round trips on an
// allowance already known to be gone, and any switch is the user telling us the
// model choice changed -- so one wasted call to relearn the fact is the cheaper
// error than naming staying dead for a session that could name itself.
func TestSessionNamerResumesAfterSameProviderModelSwitch(t *testing.T) {
	t.Parallel()
	h := newNamerQuotaHarness(t, quotaExhausted429())

	h.sess.launchInitialPromptNamer(context.Background(), "first task")
	h.awaitSettledFailures(t, 1)

	if err := h.sess.SetModel("", "gpt-5.3"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	h.sess.launchInitialPromptNamer(context.Background(), "second task")
	h.awaitSettledFailures(t, 2)
	h.sess.Close()

	if got := h.callCount(); got != 2 {
		t.Errorf("provider calls = %d, want 2: a same-provider switch must clear the quota latch too", got)
	}
}

// TestSessionNamerKeepsRetryingAfterTransientRateLimit is the other half of the
// distinction the kata asks for. An ordinary rate limit clears in seconds, so
// disabling the namer for the whole session on one would throw away every later
// chance to name the session.
//
// Its mutation is suppress-on-any-error rather than deletion of the guard --
// that is the plausible wrong implementation, and it is what this test kills.
func TestSessionNamerKeepsRetryingAfterTransientRateLimit(t *testing.T) {
	t.Parallel()
	h := newNamerQuotaHarness(t, transientRateLimit429())

	h.sess.launchInitialPromptNamer(context.Background(), "first task")
	h.awaitSettledFailures(t, 1)
	afterFirst := h.callCount()

	h.sess.launchInitialPromptNamer(context.Background(), "second task")
	h.awaitSettledFailures(t, 2)
	h.sess.Close()

	if got := h.callCount(); got <= afterFirst {
		t.Errorf("provider calls = %d, want more than %d: a transient rate limit must not disable the namer",
			got, afterFirst)
	}
}

// TestSuppressSessionNamerIfQuotaExhausted_NonQuota covers the non-quota
// error path (line 251-252).
func TestSuppressSessionNamerIfQuotaExhausted_NonQuota(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.suppressSessionNamerIfQuotaExhausted(nil) {
		t.Fatal("expected false for nil error")
	}
	if s.suppressSessionNamerIfQuotaExhausted(errors.New("some error")) {
		t.Fatal("expected false for non-quota error")
	}
}

func noNamerSleep(context.Context, time.Duration) error { return nil }

const testSessionNamerProvider = "test-session-namer"

// withTestSessionNamer gives a session test an explicit fast-cheap model on a
// dedicated scripted provider so the background naming call cannot consume the
// main provider's response script.
func withTestSessionNamer(client *llm.Client, profile *provider.Profile) *provider.Profile {
	registerTestSessionNamer(client)
	return WithCheapModel(profile, testSessionNamerProvider+"/namer")
}

// The configured cheap model also serves compaction summaries, so it answers a
// summary prompt with a summary: the summarizer rejects anything else and
// falls back to the session model, which would consume the main script.
func registerTestSessionNamer(client *llm.Client) {
	client.Register(&agenttest.ScriptedAdapter{Provider: testSessionNamerProvider, Responder: func(request llm.Request) llm.Response {
		reply := `{"name":"Test Session"}`
		if len(request.Messages) > 0 && strings.Contains(request.Messages[0].Text(), "CONTEXT CHECKPOINT COMPACTION") {
			reply = "## Progress\nTest session summary."
		} else if isGoalProgressEvalRequest(request) {
			if len(request.Messages) > 1 && strings.Contains(request.Messages[1].Text(), "non_mutating_turns: 0") {
				reply = `{"status":"progressing","evidence":"test stub observed mutating progress","next_step":"","impediment_key":""}`
			} else {
				reply = `{"status":"stalled","evidence":"test stub observed no progress","next_step":"complete or block goal","impediment_key":"test_stall"}`
			}
		}
		return llm.Response{
			Provider: testSessionNamerProvider,
			Model:    request.Model,
			Message:  llm.Assistant(reply),
		}
	}})
}

func isGoalProgressEvalRequest(req llm.Request) bool {
	if req.ResponseFormat == nil || req.ResponseFormat.JSONSchema == nil {
		return false
	}
	props, _ := req.ResponseFormat.JSONSchema["properties"].(map[string]any)
	_, hasStatus := props["status"]
	_, hasImpediment := props["impediment_key"]
	return hasStatus && hasImpediment
}

// updateSessionTestConfig synchronizes post-construction test seam changes with
// metadata snapshots taken by the asynchronous session namer — and with the
// production reads of the runtime-mutable seams, which take the same session
// mutex around each read (the drives, the settle tails, and the idle-release
// paths hold nothing across their seam reads, so the brief section is
// deadlock-free).
func updateSessionTestConfig(session *Session, update func(*testConfig)) {
	session.mu.Lock()
	defer session.mu.Unlock()
	update(&session.cfg.testOnly)
}

func messagesText(messages []llm.Message) string {
	var b strings.Builder
	for _, m := range messages {
		b.WriteString(m.Text())
		b.WriteByte('\n')
	}
	return b.String()
}

func TestNewSessionAcquiresOwnershipBeforePersistingIdentity(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	wantErr := errors.New("ownership refused")
	var sessionID string

	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: stateDir,
		AcquireSessionOwnership: func(id string) error {
			sessionID = id
			for _, path := range []string{
				filepath.Join(stateDir, schema.SessionsSubdir, id),
				schema.SessionMetaPath(stateDir, id),
				schema.SessionTranscriptPath(stateDir, id),
			} {
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Fatalf("session artifact %s existed before ownership acquisition: %v", path, statErr)
				}
			}
			return wantErr
		},
	})
	if sess != nil {
		sess.Close()
		t.Fatal("NewSession returned a session after ownership refusal")
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("NewSession error = %v, want ownership refusal", err)
	}
	if sessionID == "" {
		t.Fatal("NewSession did not present its generated ID for ownership acquisition")
	}
}

func TestNewSessionUsesCompactSessionID(t *testing.T) {
	t.Parallel()
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := identifier.ValidateSessionID(sess.ID()); err != nil {
		t.Fatalf("session ID %q: %v", sess.ID(), err)
	}
}

func TestNewSessionReleasesOwnershipWhenInitializationFails(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	logger, err := llm.NewSessionAPILogger(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close() //nolint:errcheck
	client := llm.NewClient()
	client.Use(logger)
	var sessionID string
	cfg := SessionConfig{
		StateDir: stateDir,
		AcquireSessionOwnership: func(id string) error {
			sessionID = id
			return logger.ReserveSession(id)
		},
	}
	cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "new_job_manager" {
			return errors.New("injected initialization failure")
		}
		return nil
	}
	if sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg); err == nil {
		sess.Close()
		t.Fatal("NewSession succeeded after injected initialization failure")
	}
	if sessionID == "" {
		t.Fatal("ownership callback was not called")
	}
	contender, err := llm.NewSessionAPILogger(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer contender.Close() //nolint:errcheck
	if err := contender.ReserveSession(sessionID); err != nil {
		t.Fatalf("failed NewSession retained ownership: %v", err)
	}
}

func TestRestoreSessionReloadsMetadataAfterOwnershipAcquisition(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	meta := schema.SessionMeta{ID: "02wMz5Txv1C3Hut0M8GCeB"}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	metaPath := schema.SessionMetaPath(stateDir, meta.ID)
	acquired := false
	_, err := RestoreSessionFromMetaWithConfig(
		llm.NewClient(),
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{
			StateDir: stateDir,
			AcquireSessionOwnership: func(id string) error {
				acquired = true
				if id != meta.ID {
					t.Fatalf("ownership ID = %q, want %q", id, meta.ID)
				}
				return os.Remove(metaPath)
			},
		},
	)
	if err == nil {
		t.Fatal("restore succeeded after metadata was deleted under ownership")
	}
	if !acquired {
		t.Fatal("restore did not acquire ownership")
	}
	transcriptPath := schema.SessionTranscriptPath(stateDir, meta.ID)
	if _, statErr := os.Stat(transcriptPath); !os.IsNotExist(statErr) {
		t.Fatalf("failed revalidation created transcript: %v", statErr)
	}
}

func TestRestoreSessionFailureRetainsPreAcquiredOwnership(t *testing.T) {
	stateDir := t.TempDir()
	meta := schema.SessionMeta{ID: "02wMz5Txv1C3Hut0M8GCeC"}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	transcriptPath := schema.SessionTranscriptPath(stateDir, meta.ID)
	if err := os.Mkdir(transcriptPath, 0o700); err != nil {
		t.Fatal(err)
	}

	owner, err := llm.NewSessionAPILogger(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close() //nolint:errcheck
	if err := owner.ReserveSession(meta.ID); err != nil {
		t.Fatal(err)
	}
	client := llm.NewClient()
	client.Use(owner)
	acquireCalls := 0

	_, err = RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{
			StateDir:                 stateDir,
			OwnershipAlreadyAcquired: true,
			AcquireSessionOwnership: func(id string) error {
				acquireCalls++
				return owner.ReserveSession(id)
			},
		},
	)
	if err == nil {
		t.Fatal("restore succeeded with an unreadable transcript path")
	}
	if acquireCalls != 0 {
		t.Fatalf("pre-acquired restore called ownership callback %d times, want 0", acquireCalls)
	}

	contender, err := llm.NewSessionAPILogger(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer contender.Close() //nolint:errcheck
	if err := contender.ReserveSession(meta.ID); !errors.Is(err, llm.ErrAPILogTargetLocked) {
		t.Fatalf("failed pre-acquired restore released ownership: %v", err)
	}
}

// Session identity is saved in the session's metadata and state directory and
// must survive restore without being re-derived from ambient launch state.
// These cases pin that persistence contract for the retired origin marker and
// the installation ID.

// legacySessionOriginEnv is the retired launch marker's variable name. It is
// spelled literally because the envvars registry no longer declares it.
const legacySessionOriginEnv = "EVENER_SESSION_ORIGIN"

// restoredOriginMeta is the persisted metadata the origin resume cases restore.
// RestoreSessionFromMetaWithConfig takes the meta value directly, so restore
// needs no state directory; resume must take the saved (or empty) origin from
// the stored record.
func restoredOriginMeta(origin string) schema.SessionMeta {
	return schema.SessionMeta{
		ID:        "restored-origin-session",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Origin:    origin,
		Config:    (SessionConfig{}).toSnapshot(),
	}
}

// TestSessionOriginRetiredFromFreshSessions proves a fresh session ignores the
// retired EVENER_SESSION_ORIGIN marker, so the hub no longer groups a project
// by how its sessions began.
func TestSessionOriginRetiredFromFreshSessions(t *testing.T) {
	t.Setenv(legacySessionOriginEnv, "test")
	sess := newTestSession(t)
	if got := sess.Meta().Origin; got != "" {
		t.Fatalf("fresh Origin = %q, want empty: the retired launch marker must not classify new sessions", got)
	}
}

// TestSessionOriginResumeNotClobberedByEnv pins the resume-preservation
// invariant: restoring a session whose persisted meta.Origin is empty must NOT
// pick up whatever EVENER_SESSION_ORIGIN happens to be set in the ambient
// environment at restore time. Resume takes the origin from the saved meta
// alone.
func TestSessionOriginResumeNotClobberedByEnv(t *testing.T) {
	t.Setenv(legacySessionOriginEnv, "test")
	restored := restoreSession(t, "", restoredOriginMeta(""))
	if got := restored.Meta().Origin; got != "" {
		t.Fatalf("resumed Origin = %q, want \"\" (persisted empty Origin must not be clobbered by ambient EVENER_SESSION_ORIGIN)", got)
	}
}

// TestSessionOriginResumePreservesPersistedValue is the symmetric positive
// case: a saved meta.Origin of "test" survives resume unchanged, so old records
// remain readable after the launch marker's retirement.
func TestSessionOriginResumePreservesPersistedValue(t *testing.T) {
	t.Parallel()
	restored := restoreSession(t, "", restoredOriginMeta("test"))
	if got := restored.Meta().Origin; got != "test" {
		t.Fatalf("resumed Origin = %q, want \"test\" (persisted Origin must survive resume)", got)
	}
}

// TestSession_InstallationIDSurvivesRestore pins the end-to-end durability
// contract behind Session.installID: one state directory yields one
// installation ID across construction and restore, and that ID reaches provider
// metadata on both paths. The installid package tests prove the file is reused
// at the seam, and TestSession_PopulatesModelRequestMetadata proves a fresh
// session writes the file; neither constructs a second Session against the same
// directory, so a wiring regression that minted a fresh ID during restore (or
// stopped threading the persisted ID into request metadata) would leave every
// existing test green.
//
// ForceRealIO opts both constructions back into the on-disk persistence path
// (session_config.go); the test-speed default resolves the ID against an
// in-memory filesystem and would mint a new one on every construction, so it
// cannot observe the invariant.
func TestSession_InstallationIDSurvivesRestore(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	dir := t.TempDir()

	createClient := llm.NewClient()
	createAdapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	createClient.Register(createAdapter)

	created, err := NewSession(createClient, withTestSessionNamer(createClient, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:    stateDir,
		ForceRealIO: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	meta := created.Meta()
	if _, err := created.ProcessInput(context.Background(), "run", nil); err != nil {
		t.Fatalf("created ProcessInput: %v", err)
	}
	createdReqs := createAdapter.Requests()
	created.Close()
	if len(createdReqs) == 0 {
		t.Fatal("created session sent no request")
	}
	createdID := createdReqs[0].ClientMetadata[installid.CodexInstallationIDMetadataKey]
	if createdID == "" {
		t.Fatalf("created request metadata missing %s: %#v", installid.CodexInstallationIDMetadataKey, createdReqs[0].ClientMetadata)
	}

	// The metadata value must be the ID actually persisted under the state
	// directory, not merely some non-empty string.
	stored, err := os.ReadFile(filepath.Join(stateDir, "installation_id"))
	if err != nil {
		t.Fatalf("read persisted installation_id: %v", err)
	}
	if storedID := strings.TrimSpace(string(stored)); storedID != createdID {
		t.Fatalf("persisted installation ID = %q, created request metadata = %q", storedID, createdID)
	}

	restoreClient := llm.NewClient()
	restoreAdapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	restoreClient.Register(restoreAdapter)

	restored := restoreSession(t, stateDir, meta,
		withRestoreClient(restoreClient),
		withRestoreProfile(withTestSessionNamer(restoreClient, NewOpenAIProfile("gpt-5.2"))),
		withRestoreEnv(execenv.NewLocalExecutionEnvironment(dir)),
		withRestoreConfig(RestoreSessionConfig{ForceRealIO: true}),
	)
	if _, err := restored.ProcessInput(context.Background(), "run again", nil); err != nil {
		t.Fatalf("restored ProcessInput: %v", err)
	}
	restoredReqs := restoreAdapter.Requests()
	// Close before the assertions; restoreSession already registered teardown
	// with t.Cleanup, and Close is idempotent.
	restored.Close()
	if len(restoredReqs) == 0 {
		t.Fatal("restored session sent no request")
	}
	restoredID := restoredReqs[0].ClientMetadata[installid.CodexInstallationIDMetadataKey]
	if restoredID != createdID {
		t.Fatalf("installation ID after restore = %q, want the constructed ID %q", restoredID, createdID)
	}
}

// TestRenameSetsUserSourceAndSurvivesCompaction proves Session.Rename sets a
// user-chosen title with NameSource="user" and that neither auto-namer can
// overwrite it afterward, at either launch or completion.
func TestRenameSetsUserSourceAndSurvivesCompaction(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Rename("my chosen title"); err != nil {
		t.Error(err)
	}
	m := sess.Meta()
	if m.Name != "my chosen title" || m.NameSource != "user" {
		t.Fatalf("rename should set Name + NameSource=user, got %+v", m)
	}
	// A compaction-derived name must NOT overwrite a user rename.
	if sess.shouldNameFromCompaction() {
		t.Fatal("user-named session must not accept a compaction name")
	}
	if sess.shouldApplySessionName(naming.SourceCompaction) {
		t.Fatal("compaction-sourced name must not apply over a user rename")
	}
	if sess.shouldApplySessionName(naming.SourcePrompt) {
		t.Fatal("prompt-sourced name must not apply over a user rename")
	}
}

// TestRenameBlankLeavesTheNameUntouched proves a blank title is a no-op: no
// error, and neither the existing name nor its source changes.
func TestRenameBlankLeavesTheNameUntouched(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Rename("my chosen title"); err != nil {
		t.Fatal(err)
	}
	if err := sess.Rename("   "); err != nil {
		t.Fatalf("blank rename: %v", err)
	}
	m := sess.Meta()
	if m.Name != "my chosen title" || m.NameSource != "user" {
		t.Fatalf("blank rename changed the name: got %+v", m)
	}
}

// A claim counts once it is saved. A withdrawal counts at once: a save that
// succeeds later must not bring the claim back.
func TestSetWorkspaceRefWhileTheDiskRefusesWrites(t *testing.T) {
	dir := t.TempDir()
	s, err := NewSession(llm.NewClient(), provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{StateDir: dir, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	refuse := func(ref string) {
		t.Helper()
		s.cfg.testOnly.metaFS = afero.NewReadOnlyFs(afero.NewOsFs())
		defer func() { s.cfg.testOnly.metaFS = nil }()
		if err := s.SetWorkspaceRef(ref); err == nil {
			t.Fatal("a refused save reported success")
		}
	}
	saved := func() string {
		t.Helper()
		if err := s.Rename("a later save"); err != nil {
			t.Fatal(err)
		}
		meta, err := schema.LoadSessionMeta(dir, s.ID())
		if err != nil {
			t.Fatal(err)
		}
		return meta.WorkspaceRef
	}

	refuse("local:opened")
	if got := saved(); got != "" {
		t.Errorf("an unsaved claim was saved later as %q", got)
	}
	if err := s.SetWorkspaceRef("local:opened"); err != nil {
		t.Fatal(err)
	}
	refuse("")
	if got := saved(); got != "" {
		t.Errorf("a withdrawn claim came back as %q", got)
	}
}

// testResolver is a trivial resolver that maps known "provider/model"
// refs to real profiles, and returns an error for unknown providers.
func testResolver(ref string) (*provider.Profile, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 {
		return nil, nil // not a cross-provider ref
	}
	provider := strings.ToLower(parts[0])
	model := parts[1]
	switch provider {
	case "openai":
		return NewOpenAIProfile(model), nil
	case "anthropic":
		return newAnthropicProfile(model), nil
	case "google", "gemini":
		return newGeminiProfile(model), nil
	case "kimi", "glm", "openrouter", "ollama":
		return newOpenAICompatProfile(provider, model, 0), nil
	}
	return nil, nil
}

func TestSelectSubagentModel_CrossProviderPreservesConfiguredCheapRoute(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		cheapRef     string
		wantProvider string
		wantModel    string
	}{
		{name: "relative route", cheapRef: "gpt-5-mini", wantProvider: "anthropic", wantModel: "gpt-5-mini"},
		{name: "qualified route", cheapRef: "openai/gpt-5-mini", wantProvider: "openai", wantModel: "gpt-5-mini"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := llm.NewClient()
			client.Register(&fakeAdapter{name: "openai"})
			client.Register(&fakeAdapter{name: "anthropic"})
			startProfile := WithCheapModel(NewOpenAIProfile("gpt-5.4"), tc.cheapRef)
			sess, err := NewSession(client, startProfile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
				MaxSubagentDepth: 1,
				ResolveProfile:   testResolver,
				testOnly:         testConfig{skipGitSnapshot: true},
			})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			defer sess.Close()

			selected, err := sess.selectSubagentModel(context.Background(), "anthropic/claude-opus-4-6", "")
			if err != nil {
				t.Fatalf("selectSubagentModel: %v", err)
			}
			if got := selected.profile.CheapModelRefString(); got != tc.cheapRef {
				t.Fatalf("CheapModelRefString() = %q, want %q", got, tc.cheapRef)
			}
			providerName, model := selected.profile.CheapModelRef()
			if providerName != tc.wantProvider || model != tc.wantModel {
				t.Fatalf("CheapModelRef() = (%q, %q), want (%q, %q)", providerName, model, tc.wantProvider, tc.wantModel)
			}
		})
	}
}

func TestRestoreSessionFromMetaWithConfig_InstallsResolveProfile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	c.Register(&fakeAdapter{name: "anthropic"})

	resolverCalled := false
	resolver := func(ref string) (*provider.Profile, error) {
		resolverCalled = true
		if ref != "anthropic/claude-opus-4-6" {
			t.Fatalf("resolver ref = %q, want anthropic/claude-opus-4-6", ref)
		}
		return withContextWindow(newAnthropicProfile("claude-opus-4-6"), 987654), nil
	}

	meta := schema.SessionMeta{
		ID:        "01JRESTORERESOLVER0000000001",
		ProfileID: "openai",
		Model:     "gpt-5.4",
		Config:    (SessionConfig{}).toSnapshot(),
	}
	sess, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
		StateDir:       dir,
		ResolveProfile: resolver,
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	sess.SetModel("", "anthropic/claude-opus-4-6")

	if !resolverCalled {
		t.Fatal("expected restored session SetModel to call injected resolver")
	}
	if got := sess.Profile().ID(); got != "anthropic" {
		t.Fatalf("profile ID = %q, want anthropic", got)
	}
	if got := sess.contextMetrics().Window; got != 987654 {
		t.Fatalf("ContextMetrics().Window = %d, want 987654", got)
	}
}

func TestRestoreSessionFromMetaWithConfig_LayersModelFallbacks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	meta := schema.SessionMeta{
		ID:        "01JRESTOREFALLBACKS000000001",
		ProfileID: "openai",
		Model:     "gpt-5.4",
		Config: (SessionConfig{
			ModelFallbacks: []string{"openai/persisted-fallback"},
		}).toSnapshot(),
	}
	sess, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
		StateDir:       dir,
		ModelFallbacks: []string{"openai/runtime-fallback"},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	got := sess.Meta().Config.ModelFallbacks
	if len(got) != 1 || got[0] != "openai/runtime-fallback" {
		t.Fatalf("restored model fallbacks = %v, want [openai/runtime-fallback]", got)
	}
}

func TestRestoreSessionFromMetaWithConfig_LayersOpenAIResponsesContinuation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		id        string
		persisted string
		override  string
		want      string
	}{
		{name: "global auto overrides persisted off", id: "01JRESTORECONTINUATION000000001", persisted: "off", override: "auto", want: "auto"},
		{name: "global off overrides persisted auto", id: "01JRESTORECONTINUATION000000002", persisted: "auto", override: "off", want: "off"},
		{name: "global value is trimmed", id: "01JRESTORECONTINUATION000000003", persisted: "off", override: " auto ", want: "auto"},
		{name: "blank global value keeps the persisted one", id: "01JRESTORECONTINUATION000000004", persisted: "auto", override: "  ", want: "auto"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c := llm.NewClient()
			c.Register(&fakeAdapter{name: "openai"})
			meta := schema.SessionMeta{
				ID:        tc.id,
				ProfileID: "openai",
				Model:     "gpt-5.4",
				Config: (SessionConfig{
					OpenAIResponsesContinuation: tc.persisted,
				}).toSnapshot(),
			}
			sess, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
				StateDir:                    dir,
				OpenAIResponsesContinuation: tc.override,
			})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer sess.Close()
			if got := sess.Meta().Config.OpenAIResponsesContinuation; got != tc.want {
				t.Fatalf("OpenAIResponsesContinuation = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestSetModel_CrossProvider_SwitchToGoogle_DoesNotRegisterWebSearch verifies that
// switching from an openai profile to a google/gemini profile via SetModel
// (with resolver) never registers the legacy web_search function tool.
func TestSetModel_CrossProvider_SwitchToGoogle_DoesNotRegisterWebSearch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	c.Register(&fakeAdapter{name: "gemini"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ResolveProfile: testResolver,
		testOnly:       testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.reg.Get("web_search") != nil {
		t.Fatal("pre-condition: openai session must not have web_search function tool")
	}

	sess.SetModel("", "google/gemini-2.5-pro")

	if sess.reg.Get("web_search") != nil {
		t.Fatal("after switching to google profile, legacy web_search function tool must not be registered")
	}
}

// TestSetModel_CrossProvider_SwitchAwayFromGoogle_KeepsWebSearchAbsent verifies that
// switching between google and openai keeps web_search absent.
func TestSetModel_CrossProvider_SwitchAwayFromGoogle_KeepsWebSearchAbsent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "gemini"})
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, newGeminiProfile("gemini-2.5-pro"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ResolveProfile: testResolver,
		testOnly:       testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	sess.SetModel("", "openai/gpt-5.4")

	if sess.reg.Get("web_search") != nil {
		t.Fatal("after switching to openai, web_search function tool must not be registered")
	}
}

// TestValidateModelFallbacks_CrossSurface_Errors verifies that
// validateModelFallbacks returns an error when a resolver-resolved fallback
// sits on a different surface from the primary profile.
func TestValidateModelFallbacks_CrossSurface_Errors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	c.Register(&fakeAdapter{name: "anthropic"})

	_, err := NewSession(c, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ResolveProfile: testResolver,
		ModelFallbacks: []string{"anthropic/claude-opus-4-6"},
		testOnly:       testConfig{skipGitSnapshot: true},
	})
	if err == nil {
		t.Fatal("NewSession succeeded with cross-surface fallback (with resolver), want error")
	}
	if !strings.Contains(err.Error(), "cross-surface fallbacks are not supported") {
		t.Fatalf("error=%v, want cross-surface rejection message", err)
	}
}

// TestS2Cov_ValidateModelFallbacks_RejectsCrossSurface covers the
// cross-surface fallback rejection path via NewSession, which validates
// fallbacks at init. With no resolver configured the target instance's
// surface cannot be established, so the entry is refused while a same-surface
// fallback is accepted.
func TestS2Cov_ValidateModelFallbacks_RejectsCrossSurface(t *testing.T) {
	t.Parallel()
	sessionWithFallbacks := func(t *testing.T, fallbacks ...string) (*Session, error) {
		t.Helper()
		client := llm.NewClient()
		client.Register(&fakeAdapter{name: "openai"})
		return NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
			MaxSubagentDepth: 1,
			ModelFallbacks:   fallbacks,
		})
	}
	sameSurface, err := sessionWithFallbacks(t, "openai/gpt-5.2")
	if err != nil {
		t.Fatalf("same-surface fallback refused: %v", err)
	}
	t.Cleanup(sameSurface.Close)
	crossSurface, err := sessionWithFallbacks(t, "anthropic/claude-haiku-4-5-20251001")
	if err == nil {
		t.Cleanup(crossSurface.Close)
		t.Fatal("cross-surface fallback was accepted")
	}
}

// TestValidateModelFallbacks_SameSurface_Allowed verifies that same-surface
// fallbacks (different model, same instance) are allowed when a resolver is
// present.
func TestValidateModelFallbacks_SameSurface_Allowed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	// Same-surface fallback: openai/gpt-5.4 → openai/gpt-4.1-mini.
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ResolveProfile: testResolver,
		ModelFallbacks: []string{"openai/gpt-4.1-mini"},
		testOnly:       testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err) // must succeed for same-surface fallback
	}
	sess.Close()
}

// workInstanceResolver resolves a "work" instance onto the openai surface, so
// a fallback naming it crosses instances without crossing surfaces.
func workInstanceResolver(ref string) (*provider.Profile, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 2 && strings.EqualFold(parts[0], "work") {
		return namedOpenAIInstanceProfile("work", parts[1]), nil
	}
	return testResolver(ref)
}

// TestValidateModelFallbacks_CrossInstanceSameSurface_Allowed pins spec §7.5:
// the fallback refusal is about surfaces, not instance names, so an entry
// naming another instance on the same surface validates at init.
func TestValidateModelFallbacks_CrossInstanceSameSurface_Allowed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	c.Register(&fakeAdapter{name: "work"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ResolveProfile: workInstanceResolver,
		ModelFallbacks: []string{"work/gpt-4.1-mini"},
		testOnly:       testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession with a same-surface cross-instance fallback: %v", err)
	}
	sess.Close()
}

// TestSetModel_CrossInstanceFallback_KeptWhileSurfacesMatch pins the same rule
// on the post-switch revalidation: a cross-instance entry survives a
// same-surface switch and is dropped only once the surfaces diverge.
func TestSetModel_CrossInstanceFallback_KeptWhileSurfacesMatch(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "work"}),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withConfig(SessionConfig{
			ResolveProfile: workInstanceResolver,
			ModelFallbacks: []string{"work/gpt-4.1-mini"},
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)

	if err := sess.SetModel("", "gpt-4.1"); err != nil {
		t.Fatalf("SetModel same-surface: %v", err)
	}
	if dropped := sess.DroppedModelFallbacksFromLastSwitch(); len(dropped) != 0 {
		t.Fatalf("same-surface switch dropped %v, want nothing dropped", dropped)
	}
	if len(sess.cfg.ModelFallbacks) != 1 || sess.cfg.ModelFallbacks[0] != "work/gpt-4.1-mini" {
		t.Fatalf("cfg.ModelFallbacks = %v, want [work/gpt-4.1-mini]", sess.cfg.ModelFallbacks)
	}

	if err := sess.SetModel("", "anthropic/claude-opus-4-6"); err != nil {
		t.Fatalf("SetModel cross-surface: %v", err)
	}
	dropped := sess.DroppedModelFallbacksFromLastSwitch()
	if len(dropped) != 1 || dropped[0] != "work/gpt-4.1-mini" {
		t.Fatalf("DroppedModelFallbacksFromLastSwitch() = %v, want [work/gpt-4.1-mini]", dropped)
	}
	if len(sess.cfg.ModelFallbacks) != 0 {
		t.Fatalf("cfg.ModelFallbacks after the cross-surface switch = %v, want empty", sess.cfg.ModelFallbacks)
	}
}

// testResolverFull extends testResolver with minimax and openrouter-anthropic support.
func testResolverFull(ref string) (*provider.Profile, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 {
		return nil, nil
	}
	provider := strings.ToLower(parts[0])
	model := parts[1]
	switch provider {
	case "openai":
		return NewOpenAIProfile(model), nil
	case "anthropic":
		return newAnthropicProfile(model), nil
	case "google", "gemini":
		return newGeminiProfile(model), nil
	case "minimax":
		return newMiniMaxProfile(model), nil
	case "openrouter-anthropic":
		return newOpenRouterAnthropicProfile(model), nil
	case "kimi", "glm", "openrouter", "ollama":
		return newOpenAICompatProfile(provider, model, 0), nil
	}
	return nil, nil
}

// sessionStep answers one model call. It runs with the adapter unlocked and
// sees the call's context, so it can block until the call is cancelled.
type sessionStep func(ctx context.Context, req llm.Request) (llm.Response, error)

// sessionScriptAdapter scripts each session's model calls on its own, keyed
// by the request's session id, so a child blocked in its call never holds up
// its parent's next one. fakeAdapter keeps one script shared by every session
// and holds its lock while a step runs; use this adapter when sessions must
// move independently. A session with no script left (or none at all) is
// answered by otherwise, which says a plain "done" unless the test sets its
// own before the first call.
type sessionScriptAdapter struct {
	name      string
	otherwise sessionStep

	mu      sync.Mutex
	scripts map[string]*agenttest.Script[sessionStep]
}

func newSessionScriptAdapter(name string) *sessionScriptAdapter {
	return &sessionScriptAdapter{
		name:      name,
		otherwise: answerStep(llm.Response{Message: llm.Assistant("done")}),
		scripts:   map[string]*agenttest.Script[sessionStep]{},
	}
}

// script appends steps to sessionID's script.
func (a *sessionScriptAdapter) script(sessionID string, steps ...sessionStep) *sessionScriptAdapter {
	a.mu.Lock()
	defer a.mu.Unlock()
	script := a.scripts[sessionID]
	if script == nil {
		script = &agenttest.Script[sessionStep]{}
		a.scripts[sessionID] = script
	}
	script.Append(steps...)
	return a
}

func (a *sessionScriptAdapter) Name() string { return a.name }

func (a *sessionScriptAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *sessionScriptAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	step := a.otherwise
	steps := a.scripts[req.SessionID]
	a.mu.Unlock()
	if steps != nil {
		if scripted, ok := steps.Shift(); ok {
			step = scripted
		}
	}
	resp, err := step(ctx, req)
	if err != nil {
		return llm.Response{}, err
	}
	resp.Provider = a.name
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return resp, nil
}

// answerStep answers with resp, the way a fakeAdapter step does.
func answerStep(resp llm.Response) sessionStep {
	return func(context.Context, llm.Request) (llm.Response, error) { return resp, nil }
}
