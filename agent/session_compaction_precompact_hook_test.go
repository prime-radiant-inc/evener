package agent

import (
	"context"
	"testing"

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

func TestCompactRefusesWithoutAContextManager(t *testing.T) {
	s := newTestSession(t)
	s.contextMgr = nil
	before := len(sessionHistory(s))
	if err := s.Compact(context.Background()); err == nil {
		t.Fatal("Compact without a context manager succeeded")
	}
	if after := len(sessionHistory(s)); after != before {
		t.Fatalf("a refused Compact changed history length from %d to %d", before, after)
	}
}

func TestAppendSteeringMessagesToHistorySkipsBlankMessages(t *testing.T) {
	var history []schema.Turn
	records := appendSteeringMessagesToHistory(&history, []preCompactMessage{
		{text: ""},
		{text: "  "},
		{text: "kept", kind: events.SteeringKindPrecompactHook},
	})
	if len(records) != 1 || records[0].text != "kept" || records[0].kind != events.SteeringKindPrecompactHook {
		t.Fatalf("records = %#v, want only the non-blank message", records)
	}
	if len(history) != 1 || history[0].Kind != schema.TurnSteering || history[0].SteeringKind != events.SteeringKindPrecompactHook {
		t.Fatalf("history = %#v, want one steering turn for the non-blank message", history)
	}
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
