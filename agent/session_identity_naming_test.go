package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"pgregory.net/rapid"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/installid"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/toolname"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/fuzz/promoter"
	"primeradiant.com/evener/fuzz/schemagen"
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

// --- builtinAgents() ---

func TestBuiltinAgents_LoadsCoreRoles(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	want := []string{"default", "explorer", "subagent"}
	for _, name := range want {
		agent, ok := agents[name]
		if !ok {
			t.Errorf("missing built-in agent %q", name)
			continue
		}
		if name != defaultAgentName && agent.SystemPrompt == "" {
			t.Errorf("agent %q has empty system prompt", name)
		}
		if agent.Description == "" {
			t.Errorf("agent %q has empty description", name)
		}
	}
}

func TestBuiltinAgents_LoadsDoctor(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	doc, ok := agents["doctor"]
	if !ok {
		t.Fatal("expected built-in 'doctor' agent")
	}
	if doc.PluginName != "builtin" {
		t.Errorf("doctor PluginName = %q, want builtin", doc.PluginName)
	}
	if doc.Description == "" || doc.SystemPrompt == "" {
		t.Error("doctor should have a non-empty description and system prompt")
	}
	hasSkill := false
	for _, s := range doc.Skills {
		if s == "doctoring-evener" {
			hasSkill = true
		}
	}
	if !hasSkill {
		t.Errorf("doctor should auto-inject the doctoring-evener skill, got skills: %v", doc.Skills)
	}
	// The doctor inspects through the in-process doctor_evener tool (its
	// data plane — replacing the shell-out to the CLI, which failed when the
	// binary wasn't on PATH), carries edit tools for the gated Heal/Extend
	// tiers, and retains shell for the repair-guardrails validation gate
	// (go build / go test on a core-tool repair proposal).
	hasTool := map[string]bool{}
	for _, tool := range doc.Tools {
		hasTool[tool] = true
	}
	for _, want := range []string{"doctor_evener", "read_file", "glob", "grep", "write_file", "apply_patch", "shell", "task_list"} {
		if !hasTool[want] {
			t.Errorf("doctor should carry the %q tool, got: %v", want, doc.Tools)
		}
	}
	if len(doc.Tools) != 8 {
		t.Errorf("doctor tool list = %v (%d), want exactly the 8 intended tools — an addition here needs a deliberate decision", doc.Tools, len(doc.Tools))
	}
}

func TestWorkflowPlugin_LoadWorkflowRoles(t *testing.T) {
	t.Parallel()
	agents := coordinatorWorkflowPublicAgentsForTest(t)
	want := []string{"coordinator", "planner", "implementer", "reviewer", "verifier", "worker", "test-engineer"}
	for _, name := range want {
		agent, ok := agents[name]
		if !ok {
			t.Errorf("missing coordinator workflow agent %q", name)
			continue
		}
		if agent.PluginName != coordinatorWorkflowPluginName {
			t.Errorf("agent %q PluginName = %q, want %q", name, agent.PluginName, coordinatorWorkflowPluginName)
		}
		if agent.SystemPrompt == "" {
			t.Errorf("agent %q has empty system prompt", name)
		}
	}
}

func TestBuiltinAgents_DefaultUsesAllToolsShorthand(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	def, ok := agents["default"]
	if !ok {
		t.Fatal("expected built-in 'default' agent")
	}
	if !def.AllTools {
		t.Fatal("default agent should opt into explicit all-tools mode")
	}
	if len(def.Tools) != 0 {
		t.Fatalf("default agent should not need an explicit tool list, got %v", def.Tools)
	}
}

func TestBuiltinAgents_DefaultHasNoTaskWorkflow(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	def, ok := agents["default"]
	if !ok {
		t.Fatal("expected built-in 'default' agent")
	}
	if len(def.Tasks) != 0 {
		t.Fatalf("default agent should not define task templates, got %#v", def.Tasks)
	}
}

func TestSession_DefaultFallbackUsesDefaultAgentPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	foundDefaultRoleSource := false
	for _, src := range sess.promptSourceLog {
		if src.Label == "agent:"+defaultAgentName {
			foundDefaultRoleSource = true
			break
		}
	}
	if !foundDefaultRoleSource {
		t.Fatalf("default session prompt should resolve the default agent role, sources=%v", sess.promptSourceLog)
	}
	if role := strings.TrimSpace(coordinatorWorkflowAgentForTest(t, "coordinator").SystemPrompt); strings.Contains(sess.cachedSystemPrompt, role) {
		t.Fatal("default session prompt carries the coordinator role")
	}
}

func TestBuiltinAgents_LoadsExplorer(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	explorer, ok := agents["explorer"]
	if !ok {
		t.Fatal("expected built-in 'explorer' agent")
	}
	if explorer.Name != "explorer" {
		t.Errorf("Name = %q, want %q", explorer.Name, "explorer")
	}
	if explorer.Model != "inherit" {
		t.Errorf("Model = %q, want %q", explorer.Model, "inherit")
	}
	if explorer.PluginName != "builtin" {
		t.Errorf("PluginName = %q, want %q", explorer.PluginName, "builtin")
	}
	if explorer.Description == "" {
		t.Error("expected non-empty description")
	}
	if explorer.SystemPrompt == "" {
		t.Error("expected non-empty system prompt body")
	}
}

func TestBuiltinAgents_ExplorerTools(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	explorer := agents["explorer"]

	// Explorer tools should be evener canonical names only.
	// The frontmatter uses evener names which pass through toolname.ClaudeToEvener unchanged.
	wantTools := map[string]bool{
		"glob":      true,
		"grep":      true,
		"read_file": true,
		"shell":     true,
		"run_code":  true,
	}
	if len(explorer.Tools) != len(wantTools) {
		t.Fatalf("Tools = %v, want exactly %v", explorer.Tools, wantTools)
	}
	for _, tool := range explorer.Tools {
		if !wantTools[tool] {
			t.Errorf("unexpected tool %q in explorer", tool)
		}
	}
	// Explorer must NOT have write_file (read-only agent).
	for _, tool := range explorer.Tools {
		if tool == "write_file" {
			t.Error("explorer should not have write_file (read-only)")
		}
	}
}

func TestBuiltinAgents_ExplorerIsReadOnly(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	explorer := agents["explorer"]
	prompt := strings.ToLower(explorer.SystemPrompt)
	if !strings.Contains(prompt, "read-only") {
		t.Error("explorer system prompt should mention read-only constraint")
	}
}

func TestBuiltinAgents_ExplorerScanWorkspaceTaskType(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	explorer := agents["explorer"]
	if len(explorer.Tasks) == 0 {
		t.Fatal("expected explorer to have seeded tasks")
	}
	if got := explorer.Tasks[0].Type; got != "research" {
		t.Errorf("explorer task[0].Type = %q, want %q", got, "research")
	}

	store := taskpkg.NewTaskStore(t.TempDir(), "explorer-test")
	if err := store.Load(); err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if err := store.PopulateFromTemplates(explorer.Tasks, nil); err != nil {
		t.Fatalf("PopulateFromTemplates: %v", err)
	}
	current, ok := store.CurrentInProgress()
	if !ok || current.Type != taskpkg.TaskTypeResearch {
		t.Fatalf("seeded task type = %q (found=%v), want %q", current.Type, ok, taskpkg.TaskTypeResearch)
	}
}

func TestBuiltinAgents_ToolNamesAreCanonical(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	for name, agent := range agents {
		for _, tool := range agent.Tools {
			// If a tool name maps to something different, it was a Claude Code name.
			mapped := toolname.ClaudeToEvener(tool)
			if mapped != tool {
				t.Errorf("agent %q tool %q is a Claude Code name (maps to %q), should use evener canonical name", name, tool, mapped)
			}
		}
	}
}

// --- builtinAgents in session ---

func TestSession_HasBuiltinExplorerAgent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	explorer, ok := sess.plugins.agents["explorer"]
	if !ok {
		t.Fatal("session should have built-in 'explorer' agent")
	}
	if explorer.PluginName != "builtin" {
		t.Errorf("explorer PluginName = %q, want %q", explorer.PluginName, "builtin")
	}
}

func TestSession_DoesNotLoadWorkflowPluginByDefault(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	if _, ok := sess.plugins.agents["reviewer"]; ok {
		t.Fatal("vanilla session should not load the coordinator workflow reviewer agent")
	}
}

func TestSession_LoadsWorkflowReviewerAgentFromConfiguredPlugin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"), execenv.NewLocalExecutionEnvironment(dir), coordinatorWorkflowSessionConfig(t, SessionConfig{}))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	reviewer, ok := sess.plugins.agents["reviewer"]
	if !ok {
		t.Fatal("session should expose the configured coordinator workflow reviewer agent")
	}
	if reviewer.PluginName != coordinatorWorkflowPluginName {
		t.Errorf("reviewer PluginName = %q, want %q", reviewer.PluginName, coordinatorWorkflowPluginName)
	}
}

func TestSession_PluginAgentOverridesBuiltin(t *testing.T) {
	t.Parallel()

	// Create a temporary plugin named "coordinator-workflow": this is the only plugin
	// flavor whose agents are exposed under their unqualified name (via
	// exposedAgentCatalogKey), so they can shadow same-named builtins in pluginAgents.
	pluginDir := makePluginDir(t, "coordinator-workflow")
	agentsDir := filepath.Join(pluginDir, "agents")
	if err := os.MkdirAll(agentsDir, 0755); err != nil {
		t.Fatalf("mkdir agents: %v", err)
	}
	explorerMD := "---\nname: explorer\ndescription: Custom explorer from plugin\nmodel: inherit\n---\nCustom prompt.\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "explorer.md"), []byte(explorerMD), 0644); err != nil {
		t.Fatalf("write explorer.md: %v", err)
	}

	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		PluginDirs: []string{pluginDir},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	explorer, ok := sess.plugins.agents["explorer"]
	if !ok {
		t.Fatal("expected explorer agent in session")
	}
	if explorer.PluginName != "coordinator-workflow" {
		t.Errorf("plugin agent should override built-in: PluginName = %q, want %q", explorer.PluginName, "coordinator-workflow")
	}
}

func TestSpawnAgent_NonBlockingSubagentSurvivesParentContextCancellation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	// Every call waits for release; only its own context ends it early, so
	// a run cancelled with its parent's context fails instead of finishing.
	started, release := make(chan struct{}), make(chan struct{})
	var startedOnce sync.Once
	adapter := newSessionScriptAdapter("openai")
	adapter.otherwise = func(ctx context.Context, _ llm.Request) (llm.Response, error) {
		startedOnce.Do(func() { close(started) })
		select {
		case <-release:
			return agenttest.FinalResponse("child done"), nil
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
	}
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	ctx, cancel := context.WithCancel(context.Background())
	created := sess.createDelegate(ctx, delegateArgs{Task: "test task"})
	if created.Err != nil {
		t.Fatalf("createDelegate: %v", created.Err)
	}
	agentID := created.ChildSessionID

	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("subagent did not start")
	}

	cancel()
	close(release)

	runResult := waitForRuntimeSubagent(t, sess, agentID)
	if !runResult.Success {
		t.Fatalf("expected success=true, got false (out=%q)", runResult.Output)
	}
	if runResult.Output != "child done" {
		t.Fatalf("expected output=%q, got %q", "child done", runResult.Output)
	}
}

func TestSpawnAgent_BlockingWithExplorerAgent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentSystemPrompt string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, m := range req.Messages {
			if m.Role == llm.RoleSystem {
				subagentSystemPrompt = m.Text()
			}
		}
		return agenttest.FinalResponse("exploration complete")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly:         testConfig{sandboxProber: bwrapCapableProber(dir)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "survey the project", AgentType: "explorer"})
	waitForRuntimeSubagent(t, sess, agentID)

	// Should have used the explorer's system prompt.
	if !strings.Contains(subagentSystemPrompt, "workspace scout") {
		t.Errorf("subagent should use explorer prompt, got:\n%.200s...", subagentSystemPrompt)
	}
}

func TestSpawnAgent_DefaultSubagentGetsComposedPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentSystemPrompt string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, m := range req.Messages {
			if m.Role == llm.RoleSystem {
				subagentSystemPrompt = m.Text()
			}
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "do something"})
	waitForRuntimeSubagent(t, sess, agentID)

	// Default subagent should get the subagent persona.
	if !strings.Contains(subagentSystemPrompt, "one delegated unit of work") {
		t.Error("default subagent prompt should contain subagent persona instructions")
	}
}

func TestSpawnAgent_SystemPromptFileDoesNotOverrideSubagentPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	promptFile := filepath.Join(dir, "root-system-prompt.md")
	if err := os.WriteFile(promptFile, []byte("ROOT ONLY CUSTOM PROMPT"), 0644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()

	var subagentSystemPrompt string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, m := range req.Messages {
			if m.Role == llm.RoleSystem {
				subagentSystemPrompt = m.Text()
			}
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		SystemPromptFile: promptFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	if !strings.Contains(sess.cachedSystemPrompt, "ROOT ONLY CUSTOM PROMPT") {
		t.Fatal("root cached system prompt should include the custom top-level prompt")
	}

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "do something"})
	waitForRuntimeSubagent(t, sess, agentID)

	if strings.Contains(subagentSystemPrompt, "ROOT ONLY CUSTOM PROMPT") {
		t.Fatalf("subagent prompt should not inherit the root-only system prompt override:\n%s", subagentSystemPrompt)
	}
}

// A bare resume of a delegate restores with no spawn carrier, so depth is zero;
// the persisted subagent flag still keeps the root-only prompt override out.
func TestRestoredDelegate_SystemPromptFileDoesNotOverrideSubagentPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	promptFile := filepath.Join(dir, "root-system-prompt.md")
	if err := os.WriteFile(promptFile, []byte("ROOT ONLY CUSTOM PROMPT"), 0644); err != nil {
		t.Fatal(err)
	}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	meta := schema.SessionMeta{
		// Unpersisted sessions of one process share a state root, and each
		// removes its own work dir when it closes.
		ID:         identifier.MustNewSessionID(),
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		IsSubagent: true,
		Config:     (SessionConfig{SystemPromptFile: promptFile}).toSnapshot(),
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if restored.systemPromptOverride != "" {
		t.Fatalf("restored delegate loaded the root-only prompt override %q", restored.systemPromptOverride)
	}
}

func TestSpawnAgent_ReasoningEffortApplied(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentReasoningEffort *string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		subagentReasoningEffort = req.ReasoningEffort
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "hard problem", ReasoningEffort: "xhigh"})
	waitForRuntimeSubagent(t, sess, agentID)
	if subagentReasoningEffort == nil || *subagentReasoningEffort != "xhigh" {
		got := "<nil>"
		if subagentReasoningEffort != nil {
			got = *subagentReasoningEffort
		}
		t.Errorf("subagent reasoning_effort = %s, want xhigh", got)
	}
}

// --- reviewer agent is read-only ---

func TestWorkflowPlugin_ReviewerIsReadOnly(t *testing.T) {
	t.Parallel()
	agents := coordinatorWorkflowPublicAgentsForTest(t)
	reviewer := agents["reviewer"]
	// Write tools must be absent.
	for _, tool := range reviewer.Tools {
		if tool == "write_file" || tool == "edit_file" || tool == "apply_patch" {
			t.Errorf("reviewer should not have write tool %q", tool)
		}
	}
	// Read tools must be present — reviewer.md declares [glob, grep, read_file, shell].
	wantReadTools := map[string]bool{
		"glob":      false,
		"grep":      false,
		"read_file": false,
	}
	for _, tool := range reviewer.Tools {
		if _, ok := wantReadTools[tool]; ok {
			wantReadTools[tool] = true
		}
	}
	for tool, found := range wantReadTools {
		if !found {
			t.Errorf("reviewer should have read tool %q, got tools: %v", tool, reviewer.Tools)
		}
	}
}

// --- task_list preserved for all subagents ---

func TestSpawnAgent_TaskListPreservedForNamedAgent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentTools []string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, td := range req.Tools {
			subagentTools = append(subagentTools, td.Name)
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly:         testConfig{sandboxProber: bwrapCapableProber(dir)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Spawn an explorer (named agent with explicit tool list that doesn't include task_list).
	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "explore the code", AgentType: "explorer"})
	waitForRuntimeSubagent(t, sess, agentID)

	// task_list should be in the subagent's tools even though explorer.md doesn't list it.
	hasTaskList := slices.Contains(subagentTools, "task_list")
	if !hasTaskList {
		t.Errorf("named subagent should have task_list, got tools: %v", subagentTools)
	}
}

func TestSpawnAgent_BuiltinSubagentKeepsDelegateSendTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentTools []string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, td := range req.Tools {
			subagentTools = append(subagentTools, td.Name)
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "observe and call back", AgentType: "subagent"})
	waitForRuntimeSubagent(t, sess, agentID)

	toolSet := map[string]bool{}
	for _, name := range subagentTools {
		toolSet[name] = true
	}
	if !toolSet["delegate_send"] {
		t.Fatalf("built-in subagent tools = %v, want delegate_send for child delegate follow-up", subagentTools)
	}
	if !toolSet["job_watch"] {
		t.Fatalf("built-in subagent tools = %v, want job_watch so a leaf that runs jobs can await its own promoted job (#2645)", subagentTools)
	}
	if toolSet["delegate"] {
		t.Fatalf("built-in subagent tools = %v, must keep leaf role without delegate", subagentTools)
	}
}

func TestSpawnAgent_AllToolsAgentStripsAgentManagementTools(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var subagentTools []string
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, td := range req.Tools {
			subagentTools = append(subagentTools, td.Name)
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "help with the task", AgentType: "default", DelegationAllowance: new(0)})
	waitForRuntimeSubagent(t, sess, agentID)

	for _, want := range []string{"task_list"} {
		found := slices.Contains(subagentTools, want)
		if !found {
			t.Errorf("all-tools agent should retain %q, got tools: %v", want, subagentTools)
		}
	}
	for _, forbidden := range rootOnlySubagentTools() {
		for _, name := range subagentTools {
			if name == forbidden {
				t.Errorf("all-tools subagent should not receive root-only tool %q, got tools: %v", forbidden, subagentTools)
			}
		}
	}
}

func TestSpawnAgent_DirectNestedCallRejected(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") }))

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "help with a task", DelegationAllowance: new(0)})
	sub := sess.getSub(agentID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("subagent %q not found", agentID)
	}

	if nested := sub.sess.createDelegate(context.Background(), delegateArgs{Task: "nested"}); nested.Err == nil {
		t.Fatal("expected delegation rejection for child with allowance 0")
	}
}

// --- subagent.md leaf callback tools ---

func TestBuiltinAgents_SubagentHasLeafCallbackTools(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	sub := agents["subagent"]
	want := map[string]bool{
		"task_list":     false,
		"delegate_send": false,
	}
	for _, tool := range sub.Tools {
		if _, ok := want[tool]; ok {
			want[tool] = true
		}
	}
	for tool, found := range want {
		if !found {
			t.Errorf("subagent should have %s in tools, got: %v", tool, sub.Tools)
		}
	}
}

// TestCovBuiltinAgents covers builtinAgents and cloneBuiltinAgents.
func TestCovBuiltinAgents(t *testing.T) {
	t.Parallel()
	// This exercises the cached path (sync.Once already fired by prior tests
	// or by this call).
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents() error: %v", err)
	}
	if len(agents) == 0 {
		t.Fatal("expected at least one builtin agent")
	}
	doctor, ok := agents["doctor"]
	if !ok || len(doctor.Tools) == 0 || len(doctor.Skills) == 0 {
		t.Fatalf("builtin doctor lacks mutable tools/skills fixture: %+v", doctor)
	}
	explorer, ok := agents["explorer"]
	if !ok || len(explorer.Tasks) == 0 {
		t.Fatalf("builtin explorer lacks mutable tasks fixture: %+v", explorer)
	}
	wantDoctorTool := doctor.Tools[0]
	wantDoctorSkill := doctor.Skills[0]
	wantExplorerTask := explorer.Tasks[0]
	doctor.Tools[0] = "mutated-api-tool"
	doctor.Skills[0] = "mutated-api-skill"
	explorer.Tasks[0].Title = "mutated-api-task"
	agents["doctor"] = doctor
	agents["explorer"] = explorer

	// Mutating the returned map and nested slices must not change the cached
	// values returned by the API on its next call.
	var cachedName string
	for name := range agents {
		cachedName = name
		break
	}
	delete(agents, cachedName)
	agents2, err := builtinAgents()
	if err != nil {
		t.Fatalf("second builtinAgents() error: %v", err)
	}
	if _, ok := agents2[cachedName]; !ok {
		t.Fatalf("deleting %q from one result mutated the builtin cache", cachedName)
	}
	doctor2 := agents2["doctor"]
	explorer2 := agents2["explorer"]
	if doctor2.Tools[0] != wantDoctorTool || doctor2.Skills[0] != wantDoctorSkill || explorer2.Tasks[0] != wantExplorerTask {
		t.Fatalf("builtinAgents returned cache-aliased nested values: doctor=%+v explorer task=%+v", doctor2, explorer2.Tasks[0])
	}

	// cloneBuiltinAgents must also copy every mutable slice in an Agent value.
	source := map[string]plugin.Agent{
		"worker": {
			Name:   "worker",
			Tools:  []string{"read_file", "exec_command"},
			Skills: []string{"review", "testing"},
			Tasks:  []taskpkg.TaskTemplate{{Title: "inspect", Prompt: "inspect code"}, {Title: "verify", Prompt: "run tests"}},
		},
	}
	cloned := cloneBuiltinAgents(source)
	worker := cloned["worker"]
	worker.Tools[0] = "mutated-tool"
	worker.Skills[0] = "mutated-skill"
	worker.Tasks[0].Title = "mutated-task"
	cloned["worker"] = worker
	delete(cloned, "worker")
	original := source["worker"]
	if original.Tools[0] != "read_file" || original.Skills[0] != "review" || original.Tasks[0].Title != "inspect" {
		t.Fatalf("clone shares mutable agent storage with source: source=%+v", original)
	}
	if _, ok := source["worker"]; !ok {
		t.Fatal("deleting from clone changed source map")
	}
}

// schemaValidator is the tool-argument schema behavior both this suite and the
// tagged tool_args fuzz harness depend on: validating a decoded argument map.
// It lives here (untagged) so the plain `go test` unit gate keeps compiling
// after the fuzz harnesses moved behind the evenerfuzz build tag.
type schemaValidator interface {
	Validate(v any) error
}

// TestToolArgsSchemaFuzz is Phase-1 target #5: schema-AWARE tool-argument
// fuzzing. For every registered tool it feeds that tool's own JSON Schema
// (Definition.Parameters) into schemagen and drives the real compiled validator
// (Registry's *jsonschema.Schema) with adversarial-but-structured input.
//
// SAFETY: like the Phase-0 byte-fuzz target, this stops at the decode+validate
// boundary and NEVER calls a tool's handler. The core set includes shell
// (bash -c), web_fetch (network + out-of-root writes), read_file/edit_file/
// write_file (absolute paths escape any temp dir), and job/delegate (subagent
// spawning) — a temp dir does not sandbox these, so executing them under a
// fuzzer is unsafe and non-deterministic. Schema.Validate is the recover-free
// seam the research flagged, so the validate boundary is itself a live
// panic-hunt; schema-aware generation reaches deeper validator paths than raw
// byte fuzzing.
//
// Oracles (research §3):
//   - Floor: Validate must never panic, for valid OR adjacent input.
//   - Divergence (the payoff): a schema-VALID input must be ACCEPTED. If
//     schemagen produces a value it considers schema-valid and the real
//     validator rejects it, generator and schema disagree — a soft spot worth a
//     permanent regression. Adjacent input may be accepted or rejected; only a
//     panic counts against it.
//
// A discovered failure is routed through the fuzz/promoter so a deterministic
// reproduction becomes a flake-guarded regression test (written to a temp dir;
// promotion into the tree is the human/opt-in step). rapid shrinks to a minimal
// failing case before the cleanup promotes it.
// evener:fuzz rapid
func TestToolArgsSchemaFuzz(t *testing.T) {
	t.Parallel()
	if os.Getenv("EVENER_FUZZ_TESTS") != "1" {
		t.Skip("fuzz: skipped by default; run `make test-fuzz`, or EVENER_FUZZ_TESTS=1 go test ./agent -run TestToolArgsSchemaFuzz -count=1 -v")
	}
	tools := coreToolSchemaDefs(t)
	if len(tools) == 0 {
		t.Fatal("no core tools registered")
	}

	schemas := make(map[string]schemaValidator, len(tools))
	for _, td := range tools {
		schemas[td.name] = td.schema
	}
	// Default-off: PersistPaths returns the temp fallbacks (no tree writes) for
	// every gate run. The local triage tool sets EVENER_FUZZ_PERSIST so a live-found
	// crasher's regression test and bucket land durably in the tree (see
	// fuzz/promoter/persist.go).
	pkgDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	emitDir, bucketsPath, _ := promoter.PersistPaths(pkgDir, t.TempDir(), filepath.Join(t.TempDir(), "buckets.json"))
	adapter := &toolArgsAdapter{schemas: schemas, emitDir: emitDir}
	store, err := promoter.OpenBucketStore(bucketsPath)
	if err != nil {
		t.Fatalf("OpenBucketStore: %v", err)
	}
	promo := promoter.New(adapter, store, quietQuarantiner{}, 5)

	var captured *promoter.Failure
	t.Cleanup(func() {
		if captured == nil {
			return
		}
		out, err := promo.Promote(context.Background(), *captured)
		t.Logf("schema-fuzz failure promoted: outcome=%v err=%v detail=%q", out, err, captured.Detail)
	})

	rapid.Check(t, func(rt *rapid.T) {
		td := tools[rapid.IntRange(0, len(tools)-1).Draw(rt, "tool")]

		mode := schemagen.Valid
		if rapid.Bool().Draw(rt, "adjacent") {
			mode = schemagen.Adjacent
		}
		value := schemagen.Generator(td.params, mode).Draw(rt, "args")

		// Mirror ExecuteCall's real decode path exactly: marshal the generated
		// value and json.Unmarshal it into map[string]any (numbers become
		// float64, etc.). A non-object adjacent value cannot form args — that is
		// the JSON-tokenizer's job, not the validator seam under test.
		raw, err := json.Marshal(value)
		if err != nil {
			return
		}
		var args map[string]any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &args); err != nil {
				return
			}
		}
		if args == nil {
			args = map[string]any{}
		}

		if f := toolArgsFailure(td.name, mode, args, td.schema); f != nil {
			captured = f
			rt.Fatalf("tool %q (%s): %s", td.name, modeName(mode), f.Detail)
		}
	})
}

// TestToolArgsAdapter_PromotesDeterministicFailure exercises the agent-side
// promoter Adapter end-to-end against the REAL promoter: a deterministic
// validate divergence (a Valid-mode failure whose args genuinely violate the
// schema) must survive the flake-guard, emit a regression test, record its
// bucket, and dedup on the second sighting. This proves the four hooks wire up
// without depending on the live fuzzer finding a real bug.
func TestToolArgsAdapter_PromotesDeterministicFailure(t *testing.T) {
	t.Parallel()
	tools := coreToolSchemaDefs(t)
	schemas := make(map[string]schemaValidator, len(tools))
	for _, td := range tools {
		schemas[td.name] = td.schema
	}
	readFile := schemas["read_file"]
	if readFile == nil {
		t.Fatal("read_file not registered")
	}

	adapter := &toolArgsAdapter{schemas: schemas, emitDir: t.TempDir()}
	store, err := promoter.OpenBucketStore(filepath.Join(t.TempDir(), "buckets.json"))
	if err != nil {
		t.Fatalf("OpenBucketStore: %v", err)
	}
	q := &countingQuarantiner{}
	promo := promoter.New(adapter, store, q, 5)

	// read_file requires file_path; these args omit it. Labelling the input
	// Valid makes the validator's rejection a deterministic ErrorShape divergence.
	args := map[string]any{"offset": float64(1)}
	f := toolArgsFailure("read_file", schemagen.Valid, args, readFile)
	if f == nil {
		t.Fatal("expected a divergence failure for required-field omission")
	}

	out, err := promo.Promote(context.Background(), *f)
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if out != promoter.Promoted {
		t.Fatalf("outcome = %v, want Promoted", out)
	}
	sig := adapter.Signature(*f)
	path, ok := store.Get(sig)
	if !ok {
		t.Fatalf("bucket %s not recorded", sig)
	}
	if !strings.HasSuffix(path, "_test.go") {
		t.Fatalf("emitted path %q is not a _test.go file", path)
	}
	if q.count != 0 {
		t.Fatalf("quarantine count = %d, want 0", q.count)
	}

	// Second sighting dedups: no second emission.
	out2, err := promo.Promote(context.Background(), *f)
	if err != nil {
		t.Fatalf("second Promote: %v", err)
	}
	if out2 != promoter.AlreadyKnown {
		t.Fatalf("second outcome = %v, want AlreadyKnown", out2)
	}

	// Exercise the body an emitted regression test runs: replaying a clean
	// artifact (a well-formed read_file call) must pass (the seam does not panic).
	clean, _ := json.Marshal(toolArgsArtifact{
		Tool: "read_file",
		Mode: int(schemagen.Valid),
		Args: map[string]any{"file_path": "x"},
	})
	replayToolArgsArtifact(t, string(clean))
}

// toolArgsAdapter is the agent-side promoter.Adapter for the tool-arg schema
// surface. It carries each tool's compiled validator so Replay can deterministic-
// ally re-run the validate seam against the captured artifact.
type toolArgsAdapter struct {
	schemas map[string]schemaValidator
	emitDir string
}

// toolArgsArtifact is the minimized reproducer: which tool, which generation
// mode, and the concrete (JSON-decoded) argument map.
type toolArgsArtifact struct {
	Tool string         `json:"tool"`
	Mode int            `json:"mode"`
	Args map[string]any `json:"args"`
}

func (a *toolArgsAdapter) Minimize(f promoter.Failure) promoter.Failure { return f }

func (a *toolArgsAdapter) Signature(f promoter.Failure) promoter.Signature {
	key := f.Detail
	if f.Oracle == promoter.Panic && len(f.Stack) > 0 {
		key = strings.Join(topFrames(f.Stack, 4), "|")
	}
	if key == "" {
		key = promoter.ShortHash(f)
	}
	return promoter.Signature{Oracle: f.Oracle, Key: key}
}

func (a *toolArgsAdapter) Replay(_ context.Context, f promoter.Failure) (bool, bool) {
	var art toolArgsArtifact
	if err := json.Unmarshal(f.Artifact, &art); err != nil {
		return false, false
	}
	sv := a.schemas[art.Tool]
	if sv == nil {
		return false, false
	}
	repro := toolArgsFailure(art.Tool, schemagen.Mode(art.Mode), art.Args, sv)
	if repro == nil {
		return false, false
	}
	return true, a.Signature(*repro) == a.Signature(f)
}

func (a *toolArgsAdapter) Emit(f promoter.Failure) (string, error) {
	return promoter.WriteGoTest(a.emitDir, promoter.GoTest{
		Package:    "agent",
		Surface:    f.Surface,
		Oracle:     f.Oracle,
		Signature:  a.Signature(f).String(),
		Seam:       "tool.Registry schema validation",
		Hash:       promoter.ShortHash(f),
		ReplayBody: "\treplayToolArgsArtifact(t, " + strconv.Quote(string(f.Artifact)) + ")",
	})
}

// toolArgsFailure runs the validate-boundary oracle and returns a Failure, or
// nil when the input is handled cleanly. It is the single source of the oracle
// so the live property and the adapter's Replay classify identically.
func toolArgsFailure(tool string, mode schemagen.Mode, args map[string]any, sv schemaValidator) *promoter.Failure {
	panicked, pv, stack, err := safeValidate(sv, args)
	artifact, _ := json.Marshal(toolArgsArtifact{Tool: tool, Mode: int(mode), Args: args})
	switch {
	case panicked:
		return &promoter.Failure{
			Surface:  "toolargs-schema",
			Oracle:   promoter.Panic,
			Stack:    stack,
			Detail:   "validate-panic:" + tool + ":" + firstLine(fmt.Sprint(pv)),
			Artifact: artifact,
		}
	case mode == schemagen.Valid && err != nil:
		return &promoter.Failure{
			Surface:  "toolargs-schema",
			Oracle:   promoter.ErrorShape,
			Detail:   "valid-input-rejected:" + tool,
			Artifact: artifact,
		}
	}
	return nil
}

// safeValidate runs Schema.Validate under a recover so a panic in the (non
// recover-wrapped) validator becomes a classifiable failure rather than crashing
// the fuzzer.
func safeValidate(sv schemaValidator, args map[string]any) (panicked bool, pv any, stack []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			pv = r
			stack = captureStack()
		}
	}()
	err = sv.Validate(args)
	return false, nil, nil, err
}

// replayToolArgsArtifact is the body of an emitted regression test: it rebuilds
// the real registry, finds the tool's schema, and asserts the validate seam no
// longer panics on the recorded artifact. (Generated regression tests call this;
// it is kept here so an emitted test compiles when moved into the package.)
func replayToolArgsArtifact(t *testing.T, artifact string) {
	t.Helper()
	var art toolArgsArtifact
	if err := json.Unmarshal([]byte(artifact), &art); err != nil {
		t.Fatalf("decode artifact: %v", err)
	}
	for _, td := range coreToolSchemaDefs(t) {
		if td.name != art.Tool {
			continue
		}
		if f := toolArgsFailure(art.Tool, schemagen.Mode(art.Mode), art.Args, td.schema); f != nil && f.Oracle == promoter.Panic {
			t.Fatalf("validate still panics on recorded artifact: %s", f.Detail)
		}
		return
	}
	t.Fatalf("tool %q no longer registered", art.Tool)
}

// toolSchemaDef pairs a tool's name with its raw JSON Schema (fed to schemagen)
// and its compiled validator (the real seam).
type toolSchemaDef struct {
	name   string
	params map[string]any
	schema schemaValidator
}

// coreToolSchemaDefs stands up a real Session over a temp dir so registerCoreTools
// wires the full tool set, then returns each tool's name, raw Parameters schema,
// and compiled validator. Mirrors the Phase-0 helper but also exposes Parameters
// so the schema-aware generator sees exactly the schema evener ships.
func coreToolSchemaDefs(t testing.TB) []toolSchemaDef {
	t.Helper()
	dir := t.TempDir()

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		testOnly: testConfig{
			sandboxProber: sandboxtest.FakeProber{Facts: sandbox.HostFacts{OS: "linux", Home: dir, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	var defs []toolSchemaDef
	for _, name := range sess.reg.Names() {
		rt := sess.reg.Get(name)
		if rt == nil || rt.Schema == nil || rt.Definition.Parameters == nil {
			continue
		}
		defs = append(defs, toolSchemaDef{name: name, params: rt.Definition.Parameters, schema: rt.Schema})
	}
	return defs
}

func modeName(m schemagen.Mode) string {
	if m == schemagen.Adjacent {
		return "adjacent"
	}
	return "valid"
}

func firstLine(s string) string {
	if line, _, ok := strings.Cut(s, "\n"); ok {
		return line
	}
	return s
}

func topFrames(frames []string, n int) []string {
	if len(frames) < n {
		return frames
	}
	return frames[:n]
}

// captureStack returns project-relative frames for panic dedup.
func captureStack() []string {
	var pcs [16]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	var out []string
	for {
		fr, more := frames.Next()
		fn := fr.Function
		if i := strings.LastIndex(fn, "evener/"); i >= 0 {
			fn = fn[i+len("evener/"):]
		}
		out = append(out, fmt.Sprintf("%s:%d", fn, fr.Line))
		if !more || len(out) >= 8 {
			break
		}
	}
	return out
}

// quietQuarantiner logs nothing; the live target's cleanup reports outcomes via
// t.Logf, and a quarantined flake is simply not promoted.
type quietQuarantiner struct{}

func (quietQuarantiner) Quarantine(promoter.Failure, int) error { return nil }

// countingQuarantiner records how many failures were quarantined, for assertions.
type countingQuarantiner struct{ count int }

func (q *countingQuarantiner) Quarantine(promoter.Failure, int) error {
	q.count++
	return nil
}
