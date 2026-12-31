package agent

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// executionSessionConfig is the shared base configuration for a scripted live
// execution session; callers add the state directory or plugin directories
// their journey needs.
func executionSessionConfig() SessionConfig {
	return SessionConfig{
		MaxSubagentDepth: 1,
		LLMRetryPolicy:   &llm.RetryPolicy{MaxRetries: 2},
		LLMSleep:         func(context.Context, time.Duration) error { return nil },
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}
}

func newExecutionSession(t *testing.T, pluginDirs ...string) (*Session, *agenttest.ExecutionAdapter) {
	t.Helper()
	adapter := &agenttest.ExecutionAdapter{}
	client := llm.NewClient()
	client.Register(adapter)
	cfg := executionSessionConfig()
	cfg.StateDir = t.TempDir()
	cfg.PluginDirs = pluginDirs
	s := newSession(t, withClient(client), withConfig(cfg))
	return s, adapter
}

func transcriptTurnsOf(t *testing.T, s *Session) []schema.Turn {
	t.Helper()
	var turns []schema.Turn
	for _, entry := range transcriptEntries(t, s) {
		turns = append(turns, entry.Turn)
	}
	return turns
}

func projectTranscriptFile(t *testing.T, path string) []appwire.Turn {
	t.Helper()
	reg := apptranscript.NewToolCallRegistry()
	proj, err := apptranscript.ItemTurnProjectionFromFile(path, transcript.DefaultMaxLineBytes, func(turn schema.Turn, turnID string, entryIndex int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectTurnParts(turnID, entryIndex, turn, reg, nil, nil)
		return items
	})
	if err != nil {
		t.Fatal(err)
	}
	return proj.Turns
}

func TestUserInputRunsAsOneExecutionTurn(t *testing.T) {
	s, _ := newExecutionSession(t)
	if _, err := s.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatal(err)
	}
	order, byTurn := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
	var execution string
	for _, id := range order {
		if byTurn[id][0].TurnKind == schema.TurnSpanExecution {
			execution = id
		}
	}
	if !strings.HasPrefix(execution, "t_") {
		t.Fatalf("turns %v hold no t_ execution", order)
	}
	span := byTurn[execution]
	sessiontest.RequireExecution(t, span, schema.TurnCompleted)
	sawInput := false
	for _, entry := range span {
		sawInput = sawInput || entry.Kind == schema.TurnUserInput
	}
	if !sawInput {
		t.Fatal("the user input is not in the execution turn")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, turn := range s.history {
		if turn.Kind.TranscriptOnly() {
			t.Fatalf("a %s entry entered history", turn.Kind)
		}
	}
}

func TestIdleAnnouncementsShareOneGapTurn(t *testing.T) {
	s, _ := newExecutionSession(t)
	if _, err := s.ProcessInput(context.Background(), "first", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModel("", "gpt-5.2"); err != nil {
		t.Fatal(err)
	}
	turns := transcriptTurnsOf(t, s)
	first, second := turns[len(turns)-2], turns[len(turns)-1]
	if first.Kind != schema.TurnModelSwitch || second.Kind != schema.TurnModelSwitch {
		t.Fatalf("last entries = %s, %s", first.Kind, second.Kind)
	}
	if first.TurnKind != schema.TurnSpanGap || second.TurnID != first.TurnID || second.TurnKind != "" {
		t.Fatalf("model switches = (%q %q), (%q %q); want one gap turn", first.TurnID, first.TurnKind, second.TurnID, second.TurnKind)
	}
}

func TestExecutionTurnIDKeepsOnlyReservedSpellings(t *testing.T) {
	if got := executionTurnID("turn_m7"); got != "turn_m7" {
		t.Fatalf("turn_m7 -> %q", got)
	}
	for _, name := range []string{"", "turn_11", "q_1_x"} {
		if got := executionTurnID(name); !strings.HasPrefix(got, "t_") {
			t.Fatalf("%q -> %q, want a fresh t_ id", name, got)
		}
	}
}

// A session with no state directory has no transcript writer at all
// (attachTranscript installs a nil *transcript.Writer for it, same as a
// writer that failed to open). beginExecution and completeExecution must
// treat that exactly like any other nil-safe transcript call: processing
// input still runs the model and delivers its answer.
func TestProcessInputWithNoTranscriptDoesNotPanic(t *testing.T) {
	adapter := &agenttest.ExecutionAdapter{}
	client := llm.NewClient()
	client.Register(adapter)
	s := newSession(t, withClient(client), withConfig(executionSessionConfig()))
	if s.TranscriptPath() != "" {
		t.Fatalf("TranscriptPath() = %q, want empty for a no-state-dir session", s.TranscriptPath())
	}
	if _, err := s.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
}

// recordNotice refuses to record a notice whose payload does not match
// schema.NoticeInfo.Validate()'s own contract: the read side drops a
// mismatch silently, so the write side must never persist one in the first
// place. A valid notice still records as a NOTICE entry.
func TestRecordNoticeRefusesAMismatchedPayload(t *testing.T) {
	s, _ := newExecutionSession(t)
	evs := drainEvents(s)
	s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeGoalEnded}) // no payload
	// NOTICE entries are transcript-only (never enter s.history), so read the
	// file directly to confirm the invalid one was never written.
	for _, entry := range decodeTranscriptEntries(t, afero.NewOsFs(), s.TranscriptPath()) {
		if entry.Turn.Kind == schema.TurnNotice {
			t.Fatal("an invalid notice was recorded")
		}
	}
	s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeGoalEnded, GoalEnded: &schema.GoalEndedNotice{Status: "complete"}})
	found := false
	for _, entry := range decodeTranscriptEntries(t, afero.NewOsFs(), s.TranscriptPath()) {
		if entry.Turn.Kind == schema.TurnNotice {
			found = true
		}
	}
	if !found {
		t.Fatal("a valid notice was not recorded")
	}
	s.Close()
	warned := false
	for _, ev := range evs() {
		if ev.Kind == events.EventWarning {
			if data, ok := ev.Data.(events.WarningData); ok && strings.Contains(data.Message, "invalid notice") {
				warned = true
			}
		}
	}
	if !warned {
		t.Fatal("no warning was emitted for the invalid notice")
	}
}

// Attention reaches a session from delivery goroutines at any time. While an
// execution runs it joins that turn; once the turn's completion is recorded it
// takes a delivery turn of its own, even when it was sent while the
// completion was being recorded. The choice is made inside the append lock.
func TestAsyncAttentionJoinsTheRunningTurnAndNeverACompletedOne(t *testing.T) {
	s, adapter := newExecutionSession(t)
	inCall := make(chan struct{})
	release := make(chan struct{})
	adapter.Script(func(context.Context) (llm.Response, error) {
		close(inCall)
		<-release
		return agenttest.CommunicateResponse(true, "done"), nil
	})

	var lateDone sync.WaitGroup
	completing := make(chan struct{})
	s.attachedTranscript().OnRecorded(func(rec transcript.Record) {
		if rec.Turn.Kind == schema.TurnCompletion {
			close(completing)
		}
	})

	processed := make(chan error, 1)
	go func() {
		_, err := s.ProcessInput(context.Background(), "work", nil)
		processed <- err
	}()
	<-inCall
	if _, err := s.appendDelegateNotificationDurably("delegate:during", "arrived mid-turn"); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-completing
	// Sent while the completion was being recorded: the append lock orders it
	// after the completion.
	lateDone.Go(func() {
		if _, err := s.appendDelegateNotificationDurably("delegate:late", "arrived at the turn's end"); err != nil {
			t.Error(err)
		}
	})
	if err := <-processed; err != nil {
		t.Fatal(err)
	}
	lateDone.Wait()

	var execution string
	byAttention := map[string]schema.Turn{}
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnUserInput {
			execution = turn.TurnID
		}
		if turn.AttentionID != "" {
			byAttention[turn.AttentionID] = turn
		}
	}
	if during := byAttention["delegate:during"]; during.TurnID != execution || during.TurnKind != "" {
		t.Fatalf("mid-turn attention = %q (%q), want the running turn %q", during.TurnID, during.TurnKind, execution)
	}
	if late := byAttention["delegate:late"]; late.TurnID == execution || late.TurnKind != schema.TurnSpanDelivery {
		t.Fatalf("late attention = %q (%q), want a delivery turn of its own", late.TurnID, late.TurnKind)
	}
}

// A transcript written before persisted identity, resumed by this build: its
// lines are never rewritten, today's projection of them is unchanged, and
// every entry the resumed session appends carries identity.
func TestALegacyTranscriptResumesUnchanged(t *testing.T) {
	s, _ := newExecutionSession(t)
	stateDir, id, path := s.stateDir, s.ID(), s.TranscriptPath()
	// Record the original turns verbatim, without assigning execution identity.
	w := s.attachedTranscript()
	for _, turn := range []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("a legacy question")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("a legacy answer")),
		schema.NewTurn(schema.TurnHookCompleted, llm.User("a legacy hook")),
	} {
		if _, err := w.Record(turn, transcript.RecordOptions{Place: transcript.PlaceVerbatim}); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	legacy, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	legacyTurns := projectTranscriptFile(t, path)

	restored := restoreExecutionSession(t, stateDir, id)
	if _, err := restored.ProcessInput(context.Background(), "a new question", nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(after, legacy) {
		t.Fatal("resuming rewrote the legacy lines")
	}
	if got := projectTranscriptFile(t, path)[:len(legacyTurns)]; !reflect.DeepEqual(got, legacyTurns) {
		t.Fatal("the projection of the legacy turns changed")
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) <= 3 {
		t.Fatalf("resumed transcript has %d entries, want new entries after the three legacy turns", len(entries))
	}
	for _, entry := range entries[:3] {
		if entry.Turn.Format == schema.TurnFormatIdentity || entry.Turn.TurnID != "" {
			t.Fatalf("legacy entry has execution identity: %s %+v", entry.Turn.Kind, entry.Turn)
		}
	}
	for _, entry := range entries[3:] {
		if entry.Turn.Format != schema.TurnFormatIdentity || entry.Turn.TurnID == "" {
			t.Fatalf("a resumed entry lacks identity: %s %+v", entry.Turn.Kind, entry.Turn)
		}
	}
}

// A client turn the process died running is reclaimed on restore: it is left
// open, runs again under its reserved id, reopens, and ends with one
// completion — never an interrupted one.
func TestAReclaimedTurnReopensAndCompletesOnce(t *testing.T) {
	s, _ := newExecutionSession(t)
	s.SetClientMutationStartWakeFunc(func() {})
	started, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "reclaimed-start", ExpectedInstanceID: s.ID(),
		Input: []appwire.InputItem{{Type: "text", Text: "interrupted by a crash"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := s.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// The turn starts and records its input; then the process dies.
	s.beginExecution(claimed.StableTurnID)
	if err := s.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, true); err != nil {
		t.Fatal(err)
	}
	stateDir, id := s.stateDir, s.ID()
	s.Close()

	restored := restoreExecutionSession(t, stateDir, id)
	turnID := started.Turn.ID
	if got := completionsOf(transcriptTurnsOf(t, restored), turnID); len(got) != 0 {
		t.Fatalf("restore closed the turn it reclaims: %v", got)
	}
	restored.SetClientMutationStartWakeFunc(func() {})
	if _, _, err := restored.ProcessClientMutationStart(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	turns := transcriptTurnsOf(t, restored)
	if got := completionsOf(turns, turnID); len(got) != 1 || got[0] != schema.TurnCompleted {
		t.Fatalf("completions of the reclaimed turn = %v, want one completed", got)
	}
	reopens, kinds := 0, 0
	for _, turn := range turns {
		if turn.TurnID != turnID {
			continue
		}
		if turn.Kind == schema.TurnReopen {
			reopens++
		}
		if turn.TurnKind != "" {
			kinds++
		}
	}
	if reopens != 1 || kinds != 1 {
		t.Fatalf("reclaimed turn has %d reopen markers and %d TurnKind stamps, want 1 and 1", reopens, kinds)
	}
}
