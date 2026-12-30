package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func newExecutionSession(t *testing.T, pluginDirs ...string) (*Session, *agenttest.ExecutionAdapter) {
	t.Helper()
	adapter := &agenttest.ExecutionAdapter{}
	client := llm.NewClient()
	client.Register(adapter)
	s := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		LLMRetryPolicy:   &llm.RetryPolicy{MaxRetries: 2},
		LLMSleep:         func(context.Context, time.Duration) error { return nil },
		PluginDirs:       pluginDirs,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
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
	s := newSession(t, withClient(client), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		LLMRetryPolicy:   &llm.RetryPolicy{MaxRetries: 2},
		LLMSleep:         func(context.Context, time.Duration) error { return nil },
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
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
