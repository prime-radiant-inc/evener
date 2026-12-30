package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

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
