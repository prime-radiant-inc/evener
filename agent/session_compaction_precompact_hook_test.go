package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// preCompactHookAdapter answers every hook prompt with output.
func preCompactHookAdapter(output string) *fakeAdapter {
	return newFakeAdapter("openai", agenttest.RepeatSteps(func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(output)}
	}, 8)...)
}

func sessionWithPreCompactHook(t *testing.T, matcher string, adapter *fakeAdapter) *Session {
	t.Helper()
	s := newTestSession(t)
	hookClient := llm.NewClient()
	hookClient.Register(adapter)
	runner := hooks.NewRunner(hookClient, "gpt-5.2")
	runner.Add(plugin.HookPreCompact, plugin.RegisteredHook{Matcher: matcher, Type: "prompt", Prompt: "compact"})
	s.hookRunner = runner
	return s
}

// A hook's user-facing message is a side effect of the fold winning
// publication, so it is delivered by the returned commit and by nothing else.
func TestPreCompactHookUserMessageIsDeliveredOnlyByCommit(t *testing.T) {
	const output = `{"systemMessage":"user-visible hook message","hookSpecificOutput":{"additionalContext":"model context"}}`
	hookWarnings := func(t *testing.T, commit bool) int {
		t.Helper()
		s := sessionWithPreCompactHook(t, "*", preCompactHookAdapter(output))
		collect := drainEventsLossless(s)
		history := makeSteeringSeed(2)
		records, run := s.runPreCompactHook(context.Background(), &history, triggerAuto, "")
		if len(records) != 1 || records[0].kind != events.SteeringKindPrecompactHook {
			t.Fatalf("records = %#v, want the hook's model context as one steering record", records)
		}
		if run == nil {
			t.Fatal("a hook user message produced no commit")
		}
		if commit {
			run()
		}
		s.Close()
		n := 0
		for _, ev := range collect() {
			if w, ok := ev.Data.(events.WarningData); ok && w.Message == "user-visible hook message" {
				n++
			}
		}
		return n
	}
	if got := hookWarnings(t, false); got != 0 {
		t.Fatalf("hook user message was delivered %d times before commit, want 0", got)
	}
	if got := hookWarnings(t, true); got != 1 {
		t.Fatalf("hook user message was delivered %d times by commit, want 1", got)
	}
}

// A hook's user-facing message from a compaction that wins publication is
// delivered once, when the fold lands.
func TestCompactDeliversThePreCompactHookUserMessageOnce(t *testing.T) {
	s := sessionWithPreCompactHook(t, "*", preCompactHookAdapter(`{"systemMessage":"user-visible hook message"}`))
	collect := drainEventsLossless(s)
	seedSessionHistory(t, s, 14)
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	n := 0
	for _, ev := range collect() {
		if w, ok := ev.Data.(events.WarningData); ok && w.Message == "user-visible hook message" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("hook user message delivered %d times by a winning compaction, want 1", n)
	}
}

// A fold reports one context-compaction event per layer, but its PreCompact
// hook runs once, and events that are not compactions pass straight through.
func TestFoldRunsThePreCompactHookOnceAndPassesOtherEventsThrough(t *testing.T) {
	adapter := preCompactHookAdapter(`{}`)
	s := sessionWithPreCompactHook(t, "*", adapter)
	collect := drainEventsLossless(s)
	history := makeSteeringSeed(2)
	_, emit, flush, _ := s.compactionEmitFunc(context.Background(), &history)
	emit(events.EventWarning, events.WarningData{Message: "unrelated-warning"})
	emit(events.EventContextCompaction, events.ContextCompactionData{})
	emit(events.EventContextCompaction, events.ContextCompactionData{})
	flush()
	s.Close()
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("PreCompact hook ran %d times for one fold, want 1", got)
	}
	passedThrough := 0
	for _, ev := range collect() {
		if w, ok := ev.Data.(events.WarningData); ok && w.Message == "unrelated-warning" {
			passedThrough++
		}
	}
	if passedThrough != 1 {
		t.Fatalf("unrelated warning emitted %d times, want 1", passedThrough)
	}
}

// indexOfSteering returns the index of the first TurnSteering turn whose text
// contains substr, or -1 if not found.
func indexOfSteering(history []schema.Turn, substr string) int {
	for i, t := range history {
		if t.Kind == schema.TurnSteering && strings.Contains(t.Message.Text(), substr) {
			return i
		}
	}
	return -1
}

// kindOfSteeringRecord returns the kind of the first record whose text
// contains substr, or "" if none match.
func kindOfSteeringRecord(records []steeringTurnRecord, substr string) string {
	for _, r := range records {
		if strings.Contains(r.text, substr) {
			return r.kind
		}
	}
	return ""
}

const (
	preCompactNote = "REMEMBER: do X"
	preCompactGoal = "Ship the feature"
)

func preCompactNoteAndGoal(t *testing.T) (*Session, []schema.Turn) {
	t.Helper()
	s := newTestSession(t)
	s.setPinnedNote(preCompactNote)
	s.getOrCreateGoalStore().Set(preCompactGoal, time.Now())
	return s, makeSteeringSeed(4)
}

// TestRunPreCompactHook_HandsOffNoteBeforeObjective verifies that when both a
// pinned note and an active goal are set, runPreCompactHook appends a note
// steering turn that (a) is present, and (b) precedes the goal objective turn
// so the objective stays in the trailing/strongest-recency position. The
// note's actual clearing is staged into the returned commit (a losing fold
// must not have already consumed it) rather than happening eagerly inside
// the hook call — this asserts BOTH that the note survives until commit
// runs, and that it's gone once commit does.
func TestRunPreCompactHook_HandsOffNoteBeforeObjective(t *testing.T) {
	t.Parallel()
	s, hist := preCompactNoteAndGoal(t)
	_, commit := s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")

	noteIdx := indexOfSteering(hist, preCompactNote)
	goalIdx := indexOfSteering(hist, preCompactGoal)
	if noteIdx < 0 {
		t.Fatal("note not handed off")
	}
	if goalIdx < 0 {
		t.Fatal("goal objective not injected by runPreCompactHook")
	}
	if noteIdx >= goalIdx {
		t.Fatal("note must precede the goal objective (objective stays trailing)")
	}
	if s.pinnedNote() == "" {
		t.Fatal("note must NOT be cleared before commit runs — a losing fold must be able to leave it intact")
	}
	if commit == nil {
		t.Fatal("expected a non-nil commit: the hook consumed a pinned note, so there's a deferred side effect to commit")
	}
	commit()
	if s.pinnedNote() != "" {
		t.Fatalf("note must be cleared once commit runs (the one-shot handoff), still have %q", s.pinnedNote())
	}
}

// TestRunPreCompactHook_HandoffIsOneShot verifies the note is consumed by the
// compaction it rides on: once a hook pass's commit runs (simulating that
// fold winning publication), a second hook pass (no new note set) injects
// nothing, leaving exactly one handoff turn.
func TestRunPreCompactHook_HandoffIsOneShot(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.setPinnedNote(preCompactNote)
	hist := makeSteeringSeed(4)
	_, commit := s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")
	if commit == nil {
		t.Fatal("expected a non-nil commit from the first pass")
	}
	commit()
	_, commit = s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")
	if commit != nil {
		t.Fatal("second pass found no pinned note (already committed-cleared) — expected a nil commit, nothing to defer")
	}
	requireNoteHandoffs(t, hist, preCompactNote, 1)
}

// TestRunPreCompactHook_StampsEachSourceItsOwnKind is the plugin-less case
// (no hookRunner): runPreCompactHook merges the pinned-note handoff and the
// goal objective into one messages slice, and each record must carry the kind
// of the source that produced it.
func TestRunPreCompactHook_StampsEachSourceItsOwnKind(t *testing.T) {
	t.Parallel()
	s, hist := preCompactNoteAndGoal(t)
	records, _ := s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")

	if got := kindOfSteeringRecord(records, preCompactNote); got != events.SteeringKindNoteHandoff {
		t.Errorf("note handoff kind = %q, want %q", got, events.SteeringKindNoteHandoff)
	}
	if got := kindOfSteeringRecord(records, preCompactGoal); got != events.SteeringKindGoalObjective {
		t.Errorf("goal objective kind = %q, want %q", got, events.SteeringKindGoalObjective)
	}
	for _, r := range records {
		if r.kind == events.SteeringKindPrecompactHook {
			t.Errorf("no plugin ran, but record %q was stamped %q", r.text, events.SteeringKindPrecompactHook)
		}
	}
}

// TestRunPreCompactHook_PersistsKindOnTheTurn verifies runPreCompactHook sets
// schema.Turn.SteeringKind on the turns it appends directly to hist — not
// only on the steeringTurnRecord.kind used for the live emit — so a reload
// labels a pre-compact steering turn the same way the live transcript did
// (this direct-append site bypasses the
// steerKind/consumeSteeringMessage queue path that already persisted its
// kind).
func TestRunPreCompactHook_PersistsKindOnTheTurn(t *testing.T) {
	t.Parallel()
	s, hist := preCompactNoteAndGoal(t)
	s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")

	noteIdx := indexOfSteering(hist, preCompactNote)
	goalIdx := indexOfSteering(hist, preCompactGoal)
	if noteIdx < 0 || goalIdx < 0 {
		t.Fatal("expected both note and goal steering turns in history")
	}
	if got := hist[noteIdx].SteeringKind; got != events.SteeringKindNoteHandoff {
		t.Errorf("note turn SteeringKind = %q, want %q", got, events.SteeringKindNoteHandoff)
	}
	if got := hist[goalIdx].SteeringKind; got != events.SteeringKindGoalObjective {
		t.Errorf("goal turn SteeringKind = %q, want %q", got, events.SteeringKindGoalObjective)
	}
}

// TestRunPreCompactHook_PluginModelContextKeepsPrecompactHookKind verifies
// the one source of the three that legitimately keeps the precompact-hook
// kind: a plugin PreCompact hook's ModelContext output.
func TestRunPreCompactHook_PluginModelContextKeepsPrecompactHookKind(t *testing.T) {
	t.Parallel()
	s := sessionWithPreCompactHook(t, "*", newFakeAdapter("openai", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"hookSpecificOutput":{"additionalContext":"plugin context"}}`)}
	}))

	hist := makeSteeringSeed(2)
	records, _ := s.runPreCompactHook(context.Background(), &hist, triggerAuto, "")

	if got := kindOfSteeringRecord(records, "plugin context"); got != events.SteeringKindPrecompactHook {
		t.Errorf("plugin ModelContext kind = %q, want %q", got, events.SteeringKindPrecompactHook)
	}
}

// TestEmitSteeringTurnRecords_EmitsPerRecordKind pins the mechanism:
// emitSteeringTurnRecords must emit each record's OWN kind, not one constant
// shared across the whole batch. Uses
// collectEvents (session_parity_test.go) rather than reading s.Events()
// directly since NewSession itself emits onto the channel (SESSION_START)
// before this test's own sends, so a fixed read-order assumption would pick
// up the wrong event.
func TestEmitSteeringTurnRecords_EmitsPerRecordKind(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	evs, mu, doneCh := collectEvents(s)

	hist := []schema.Turn{}
	records := appendSteeringMessagesToHistory(&hist, []preCompactMessage{
		{text: "hook context", kind: events.SteeringKindPrecompactHook},
		{text: "note handoff", kind: events.SteeringKindNoteHandoff},
		{text: "goal objective", kind: events.SteeringKindGoalObjective},
	})
	if len(records) != 3 {
		t.Fatalf("records = %d, want 3", len(records))
	}
	s.emitSteeringTurnRecords(records)
	s.Close()
	<-doneCh

	mu.Lock()
	defer mu.Unlock()
	got := map[string]string{}
	for _, ev := range *evs {
		if data, ok := ev.Data.(events.SteeringInjectedData); ok {
			got[data.Text] = data.Kind
		}
	}
	want := map[string]string{
		"hook context":   events.SteeringKindPrecompactHook,
		"note handoff":   events.SteeringKindNoteHandoff,
		"goal objective": events.SteeringKindGoalObjective,
	}
	for text, wantKind := range want {
		if got[text] != wantKind {
			t.Errorf("emitted kind for %q = %q, want %q", text, got[text], wantKind)
		}
	}
}

// The pre-compact hook appends steering (here the pinned note's handoff) after
// the checkpoint folds and before the summarizer runs, so the summarizer folds
// turns the checkpoint left in its preserved tail. A hold among those turns is
// the human partner's message too: the summary carries it verbatim even when
// the model's reply drops it (#4173).
func TestCompact_SummaryCarriesPartnerMessagesTheHookPushedIntoTheFold(t *testing.T) {
	t.Parallel()
	const hold = "don't publish until I say so"
	s := newScriptedSummaryCompactSession(t, "hook-fold-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nDone")}
	})
	seedNumberedSessionHistory(t, s, 12)
	s.mu.Lock()
	s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(hold)))
	for i := range 5 {
		s.history = append(s.history, schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("work %d", i))))
	}
	s.mu.Unlock()
	s.setPinnedNote("REMEMBER: the release checklist")

	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	history := currentHistory(t, s)
	if len(history) == 0 || history[0].Kind != schema.TurnSummary {
		t.Fatalf("history does not start with a summary: %d turns", len(history))
	}
	for _, turn := range history[1:] {
		if turn.Message.Text() == hold {
			t.Fatalf("the hold stayed a raw preserved turn, so the summarizer did not fold it")
		}
	}
	if !strings.Contains(history[0].Message.Text(), hold) {
		t.Fatalf("the hold is gone from the model's context after compaction:\n%s", history[0].Message.Text())
	}
}
