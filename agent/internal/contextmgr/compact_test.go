package contextmgr

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// makeBigHistory creates a history where EstimateTokens returns approximately targetTokens.
func makeBigHistory(targetTokens int) []schema.Turn {
	cm := NewManager(testProfile("openai", "gpt-5.2", 1_000_000), nil, newAuxCaller(nil))
	turns := []schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User("Fix the auth bug")}}
	for cm.estimateTokens(turns) < targetTokens {
		id := fmt.Sprintf("c%d", len(turns))
		turns = append(turns,
			schema.Turn{Kind: schema.TurnAssistant, Message: assistantWithToolCall(id, "read_file", `{"file_path":"file.go"}`)},
			schema.Turn{Kind: schema.TurnTool, Message: llm.ToolResultNamed(id, "read_file", strings.Repeat("x", 400), false)},
		)
	}
	return turns
}

func TestMaybeCompact_NoCompactionBelowTrigger(t *testing.T) {
	// At 70% pressure, no compaction should fire. Compaction starts at 90% (checkpoint).
	profile := testProfile("openai", "test", 1000)
	cm := NewManager(profile, nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = 2

	// Create history filling ~70% of 1000 tokens = 700 tokens via tool results.
	history := makeBigHistory(700)
	history = append(history,
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	)

	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)
	if len(spy.compaction) > 0 {
		t.Fatalf("no compaction should fire at 70%% pressure, got events: %+v", spy.compaction)
	}
}

func TestMaybeCompact_BelowThreshold_NoAction(t *testing.T) {
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), nil, newAuxCaller(nil))

	// Small history, well below any threshold.
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("ok")},
	}

	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 100, spy.fn)
	// No compaction events should have been emitted.
	if len(spy.compaction) > 0 {
		t.Fatalf("unexpected CONTEXT_COMPACTION event below threshold: %+v", spy.compaction)
	}
	// History should be unchanged.
	if len(history) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(history))
	}
}

func TestMaybeCompact_CheckpointThreshold(t *testing.T) {
	profile := testProfile("openai", "test", 500)
	cm := NewManager(profile, nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = 2

	// Each assistant turn ~400 chars = 100 tokens. Need 85% of 500 = 425 tokens.
	history := []schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User("Fix the auth bug")}}
	for testEstimateTokens(t, history) < 425 {
		history = append(history,
			schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("analysis ", 50))},
		)
	}
	history = append(history,
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	)

	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)

	// At 85%, checkpoint should trigger (threshold is 80%).
	foundCheckpoint := false
	for _, d := range spy.compaction {
		if d.Layer == "checkpoint" {
			foundCheckpoint = true
		}
	}
	if !foundCheckpoint {
		t.Fatalf("expected checkpoint compaction event; got events: %+v", spy.compaction)
	}

	// History should have been replaced with checkpoint + recent.
	if len(history) > 5 {
		t.Fatalf("expected compacted history, got %d turns", len(history))
	}
}

func TestMaybeCompact_EmitsEvents(t *testing.T) {
	profile := testProfile("openai", "test", 500)
	cm := NewManager(profile, nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = 2

	// Fill ~85% = 425 tokens (above 80% checkpoint threshold).
	history := makeBigHistory(425)
	history = append(history,
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	)

	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)

	// Should have at least one compaction event.
	compactionCount := 0
	for _, d := range spy.compaction {
		compactionCount++
		// Each event should carry a layer and token counts.
		if d.Layer == "" {
			t.Fatalf("compaction event missing 'layer': %+v", d)
		}
		if d.EstTokensBefore == 0 {
			t.Fatalf("compaction event missing 'est_tokens_before': %+v", d)
		}
	}
	if compactionCount == 0 {
		t.Fatalf("expected compaction events")
	}
}

func TestMaybeCompact_RespectsSysPromptSize(t *testing.T) {
	profile := testProfile("openai", "test", 1000)
	cm := NewManager(profile, nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = 2

	// Small history, but giant system prompt.
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: assistantWithToolCall("c1", "read_file", `{"file_path":"a.go"}`)},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("c1", "read_file", strings.Repeat("x", 400), false)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	}

	spy := &emitSpy{}
	// sys prompt is 3200 chars ≈ 800 tokens + history ~100 tokens = 900/1000 = 90%
	cm.MaybeCompact(context.Background(), &history, 3200, spy.fn)

	// With sys prompt, we are at ~90%, should trigger checkpoint.
	foundCheckpoint := false
	for _, d := range spy.compaction {
		if d.Layer == "checkpoint" {
			foundCheckpoint = true
		}
	}
	if !foundCheckpoint {
		t.Fatalf("expected checkpoint compaction event when sys prompt pushes over threshold; got events: %+v", spy.compaction)
	}
}

func TestContextManager_ResetsAfterCompaction(t *testing.T) {
	profile := testProfile("openai", "test", 1000)
	cm := NewManager(profile, nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = 2

	// Record high token count.
	cm.RecordInputTokens(700, 5, "")

	// After compaction modifies history, the measurement should reset.
	// Build a history that's big enough to trigger compaction.
	history := makeBigHistory(650)
	history = append(history,
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	)

	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)

	// After compaction, lastInputTokens should be reset.
	cm.mu.Lock()
	lit := cm.lastInputTokens
	cm.mu.Unlock()
	if lit != 0 {
		t.Fatalf("lastInputTokens should be reset after compaction, got %d", lit)
	}
}

// TestMaybeCompact_SummarizeThreshold verifies summarize fires through the orchestrator.
func TestMaybeCompact_SummarizeThreshold(t *testing.T) {
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("## Progress\nSummary: tests were run and passed")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)

	// The smallest window compaction summarizes on. Checkpoint replaces old
	// history with a checkpoint message, but the preserved recent turns are
	// large enough to keep pressure above 90% after checkpoint, forcing
	// summarize.
	profile := testProfile("openai", "test", minSummarizingWindow)
	cm := NewManager(profile, client, newAuxCaller(client))
	cm.PreserveRecentTurns = 1

	// After checkpoint, result = [checkpoint_msg, recent_turn].
	// The recent turn alone needs to be ~90% of 50,000 tokens = ~45,000
	// tokens = ~180,000 chars; this is a little over.
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User(strings.Repeat("task ", 50))},
		{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("work ", 30))},
		{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("recent content ", 14_000))},
	}

	var layers []string
	emitFn := func(kind events.EventKind, data events.EventData) {
		if kind == events.EventContextCompaction {
			if cd, ok := data.(events.ContextCompactionData); ok {
				layers = append(layers, cd.Layer)
			}
		}
	}

	cm.MaybeCompact(context.Background(), &history, 0, emitFn)

	foundSummarize := false
	for _, l := range layers {
		if l == "summarize" {
			foundSummarize = true
		}
	}
	if !foundSummarize {
		t.Fatalf("expected summarize layer; got %v", layers)
	}

	// First turn should be the LLM summary.
	text := history[0].Message.Text()
	if !strings.Contains(text, "[CONTEXT SUMMARY]") {
		t.Fatalf("expected summary in first turn, got: %q", text)
	}
}

func TestForceCompact_AppliesLayersAndReportsSummary(t *testing.T) {
	tests := []struct {
		name         string
		window       int
		summaryReply string
		history      []schema.Turn
		run          func(t *testing.T, cm *Manager, history *[]schema.Turn, spy *emitSpy)
	}{
		{
			name:         "runs checkpoint then summarize",
			window:       100_000,
			summaryReply: "## Progress\n[CONTEXT SUMMARY] forced",
			history: []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("first question")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("working on it")),
				schema.NewTurn(schema.TurnUserInput, llm.User("second question")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
			},
			run: func(t *testing.T, cm *Manager, history *[]schema.Turn, spy *emitSpy) {
				cm.ForceCompact(context.Background(), history, "", spy.fn)

				layers := spy.layers()
				// Both layers should fire: checkpoint then summarize.
				if len(layers) != 2 {
					t.Fatalf("expected 2 layers to fire, got %d: %v", len(layers), layers)
				}
				expected := []string{"checkpoint", "summarize"}
				for i, want := range expected {
					if layers[i] != want {
						t.Errorf("layer[%d] = %q, want %q (all: %v)", i, layers[i], want, layers)
					}
				}
			},
		},
		{
			name:   "fires compaction turn callback for checkpoint",
			window: 100_000,
			history: []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("fix the bug")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("I'll fix it")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("analysis done")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
			},
			run: func(t *testing.T, cm *Manager, history *[]schema.Turn, spy *emitSpy) {
				var callbackTurns []schema.TurnKind
				cm.OnCompactionTurn = func(t schema.Turn) {
					callbackTurns = append(callbackTurns, t.Kind)
				}
				cm.ForceCompact(context.Background(), history, "", spy.fn)

				// Checkpoint creates a checkpoint turn, which reaches OnCompactionTurn.
				found := false
				for _, k := range callbackTurns {
					if k == schema.TurnCheckpoint {
						found = true
					}
				}
				if !found {
					t.Fatalf("expected OnCompactionTurn to be called with TurnCheckpoint; got %v", callbackTurns)
				}
			},
		},
		{
			name:         "fires compaction turn callback for summary",
			window:       100_000,
			summaryReply: "## Progress\n[CONTEXT SUMMARY] forced summary",
			history: []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("fix the bug")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("I'll fix it")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("analysis done")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
			},
			run: func(t *testing.T, cm *Manager, history *[]schema.Turn, spy *emitSpy) {
				var callbackTurns []schema.TurnKind
				cm.OnCompactionTurn = func(t schema.Turn) {
					callbackTurns = append(callbackTurns, t.Kind)
				}
				cm.ForceCompact(context.Background(), history, "", spy.fn)

				// Both checkpoint and summary should fire callbacks.
				foundCheckpoint, foundSummary := false, false
				for _, k := range callbackTurns {
					if k == schema.TurnCheckpoint {
						foundCheckpoint = true
					}
					if k == schema.TurnSummary {
						foundSummary = true
					}
				}
				if !foundCheckpoint {
					t.Fatalf("expected OnCompactionTurn for TurnCheckpoint; got %v", callbackTurns)
				}
				if !foundSummary {
					t.Fatalf("expected OnCompactionTurn for TurnSummary; got %v", callbackTurns)
				}
			},
		},
		{
			name:   "runs layers below auto-compact threshold",
			window: 1_000_000,
			history: []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("hi")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("working on it")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
			},
			run: func(t *testing.T, cm *Manager, history *[]schema.Turn, spy *emitSpy) {
				cm.ForceCompact(context.Background(), history, "", spy.fn)

				layers := spy.layers()
				// Checkpoint should fire. Summarize skipped (no client).
				if len(layers) != 1 || layers[0] != "checkpoint" {
					t.Fatalf("expected [checkpoint], got %v", layers)
				}
			},
		},
		{
			name:   "reports false without a summary layer",
			window: 100_000,
			history: []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("question one")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("answer one")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
			},
			run: func(t *testing.T, cm *Manager, history *[]schema.Turn, spy *emitSpy) {
				// With a nil client there is no summary layer, so ForceCompact
				// reports false regardless of history length.
				summarized := cm.ForceCompact(context.Background(), history, "", spy.fn)
				if summarized {
					t.Fatal("no client and short history → no summary; should report false")
				}
			},
		},
		{
			name:         "reports a generated summary and not an existing short summary",
			window:       100_000,
			summaryReply: "## Progress\nsummary",
			history: []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("first question")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("working on it")),
				schema.NewTurn(schema.TurnUserInput, llm.User("second question")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent one")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent two")),
			},
			run: func(t *testing.T, cm *Manager, history *[]schema.Turn, spy *emitSpy) {
				if !cm.ForceCompact(context.Background(), history, "", spy.fn) {
					t.Fatal("ForceCompact returned false after generating a summary")
				}

				// A no-op must not be mistaken for a generated summary merely
				// because the short input already begins with a summary turn.
				short := []schema.Turn{
					schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nprior\n[END SUMMARY]")),
					{Kind: schema.TurnAttentionResolution, Message: llm.System("private marker"), AttentionResolution: &schema.AttentionResolutionInfo{AttentionID: "private", Disposition: "consumed"}},
					schema.NewTurn(schema.TurnUserInput, llm.User("recent")),
				}
				shortCM := NewManager(cm.currentProfile(), cm.client, newAuxCaller(cm.client))
				shortCM.PreserveRecentTurns = 2
				if shortCM.ForceCompact(context.Background(), &short, "", spy.fn) {
					t.Fatal("ForceCompact reported a pre-existing short summary as newly generated")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var client *llm.Client
			if tc.summaryReply != "" {
				adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{
					func(llm.Request) llm.Response {
						return llm.Response{Message: llm.Assistant(tc.summaryReply)}
					},
				})
				client = llm.NewClient()
				client.Register(adapter)
			}
			profile := testProfile("openai", "test", tc.window)
			cm := NewManager(profile, client, newAuxCaller(client))
			cm.PreserveRecentTurns = 2
			history := tc.history
			tc.run(t, cm, &history, &emitSpy{})
		})
	}
}

// TestUnknownWindowCompactsUnderAssumedDefault pins issue #4564's rule for a
// row whose window the registry does not know: 0 still means unknown, never
// tiny — but unknown now budgets against a conservative assumed window rather
// than disabling management, so pressure and the metrics read against the
// assumption, MaybeCompact folds a history that has outgrown it, and the
// assumption is disclosed as exactly one warning per manager, not per round.
// This test superseded the pre-#4564 pin that MaybeCompact never ran without
// a known window.
func TestUnknownWindowCompactsUnderAssumedDefault(t *testing.T) {
	t.Parallel()
	cm := NewManager(unknownGatewayProfile(), nil, newAuxCaller(nil))

	// Ten turns at ~15K tokens each: ~150K tokens, past the checkpoint
	// threshold against the 128K assumption. The summarize layer stays out —
	// no client.
	history := bulkHistory(10, 10_000)
	before := len(history)

	if got := cm.Pressure(history, 0); got < cm.CheckpointThreshold {
		t.Fatalf("Pressure = %v, want ≥ %v against the assumed window", got, cm.CheckpointThreshold)
	}
	metrics := cm.EstimateUsage(history, 0)
	if metrics.Window != AssumedContextWindow {
		t.Fatalf("EstimateUsage window = %d, want the assumed %d", metrics.Window, AssumedContextWindow)
	}
	if metrics.Used <= 0 {
		t.Fatalf("EstimateUsage used = %d, want the estimated bulk", metrics.Used)
	}

	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)
	if len(history) >= before {
		t.Fatalf("MaybeCompact left %d turns (had %d): unknown window folded nothing", len(history), before)
	}
	if len(spy.compaction) == 0 || history[0].Kind != schema.TurnCheckpoint {
		t.Fatalf("no checkpoint fold: %d turns, %d compaction events", len(history), len(spy.compaction))
	}
	if n := spy.disclosures(); n != 1 {
		t.Fatalf("assumed-window disclosures = %d, want exactly 1", n)
	}

	// The disclosure is once per manager: a second pass under the same unknown
	// window stays quiet about the assumption.
	spy2 := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy2.fn)
	if n := spy2.disclosures(); n != 0 {
		t.Fatalf("second pass disclosed the assumption %d times, want 0", n)
	}
}

func withCompactionThreshold(p *provider.Profile, threshold int) *provider.Profile {
	res := p.Resolved()
	if threshold > 0 {
		res.Caps.CompactionThreshold = &threshold
	} else {
		res.Caps.CompactionThreshold = nil
	}
	return p.WithResolved(res)
}

func TestMaybeCompact_CompactionThresholdLayersAndStrategies(t *testing.T) {
	t.Parallel()
	prof := withCompactionThreshold(testProfile("openai", "test", 1_000_000), 250_000)
	cm := NewManager(prof, nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = 2

	th := cm.thresholdsFor(prof)
	if got := cm.WarnThresholdFor(prof); got != 0.20 || th.warn != 0.20 {
		t.Fatalf("WarnThresholdFor = %v (th.warn=%v), want 0.20", got, th.warn)
	}
	if got := cm.CheckpointThresholdFor(prof); got != 0.25 || th.checkpoint != 0.25 {
		t.Fatalf("CheckpointThresholdFor = %v (th.checkpoint=%v), want 0.25", got, th.checkpoint)
	}
	wantSummarize := 0.25 * (summarizeBackstopAt / DefaultCompactAt)
	if th.summarize != wantSummarize {
		t.Fatalf("th.summarize = %v, want %v", th.summarize, wantSummarize)
	}
	if 263_888.0/1_000_000.0 >= th.summarize || 263_889.0/1_000_000.0 < th.summarize {
		t.Fatalf("summarize threshold %v should sit between 263888 and 263889 tokens on 1M window", th.summarize)
	}

	for _, tc := range []struct {
		name           string
		wantCheckpoint string
		run            func(t *testing.T, cm *Manager, history *[]schema.Turn, emitFn func(events.EventKind, events.EventData))
	}{
		{
			name:           "MaybeCompact",
			wantCheckpoint: "checkpoint",
			run: func(_ *testing.T, cm *Manager, history *[]schema.Turn, emitFn func(events.EventKind, events.EventData)) {
				cm.MaybeCompact(context.Background(), history, 0, emitFn)
			},
		},
		{
			name:           "SessionLogStrategy",
			wantCheckpoint: "session_log_checkpoint",
			run: func(t *testing.T, cm *Manager, history *[]schema.Turn, emitFn func(events.EventKind, events.EventData)) {
				s, _ := newTestSessionLogStrategy(t, cm)
				if err := s.ManageContext(context.Background(), history, 0, emitFn); err != nil {
					t.Fatalf("SessionLogStrategy.ManageContext: %v", err)
				}
			},
		},
		{
			name:           "OODAStrategy",
			wantCheckpoint: "session_log_checkpoint",
			run: func(t *testing.T, cm *Manager, history *[]schema.Turn, emitFn func(events.EventKind, events.EventData)) {
				sls, _ := newTestSessionLogStrategy(t, cm)
				s := &OODAStrategy{SessionLogStrategy: sls}
				if err := s.ManageContext(context.Background(), history, 0, emitFn); err != nil {
					t.Fatalf("OODAStrategy.ManageContext: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := llm.NewClient()
			client.Register(&stubSummarizeAdapter{name: "openai", respFn: func(llm.Request) (llm.Response, error) {
				return llm.Response{Message: llm.Assistant("## Progress\n[CONTEXT SUMMARY] condensed")}, nil
			}})
			mgr := NewManager(prof, client, newAuxCaller(client))
			mgr.PreserveRecentTurns = 1

			// At 240,000 tokens (below 250,000), no fold occurs.
			hist240 := bulkHistory(6, 100)
			mgr.RecordInputTokens(240_000, len(hist240), "")
			spy240 := &emitSpy{}
			tc.run(t, mgr, &hist240, spy240.fn)
			if len(spy240.compaction) != 0 || len(hist240) != 6 {
				t.Fatalf("at 240000 tokens: got %d compactions and %d turns, want 0 and 6", len(spy240.compaction), len(hist240))
			}

			// At 250,000 tokens with a small preserved tail, Layer 1 checkpoint fires without Layer 2 summarize.
			hist250 := bulkHistory(6, 100)
			mgr.RecordInputTokens(250_000, len(hist250), "")
			spy250 := &emitSpy{}
			tc.run(t, mgr, &hist250, spy250.fn)
			if len(spy250.compaction) != 1 || spy250.compaction[0].Layer != tc.wantCheckpoint {
				t.Fatalf("at 250000 tokens: compactions = %+v, want [%s]", spy250.compaction, tc.wantCheckpoint)
			}

			// When post-checkpoint pressure remains >= 263,889 tokens, Layer 2 summarize fires.
			bigTail := strings.Repeat("x", 264_000*4)
			histSummarize := []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("initial task")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("step one")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant(bigTail)),
			}
			spySum := &emitSpy{}
			tc.run(t, mgr, &histSummarize, spySum.fn)
			if len(spySum.compaction) != 2 || spySum.compaction[0].Layer != tc.wantCheckpoint || spySum.compaction[1].Layer != "summarize" {
				t.Fatalf("above summarize backstop: compactions = %+v, want [%s summarize]", spySum.compaction, tc.wantCheckpoint)
			}
		})
	}
}

func TestMaybeCompact_CompactionThresholdSmallAndAboveDefault(t *testing.T) {
	t.Parallel()
	// Small threshold edge case: 4096 on 1,048,576.
	smallProf := withCompactionThreshold(testProfile("openai", "test", 1_048_576), 4096)
	smallCM := NewManager(smallProf, nil, newAuxCaller(nil))
	smallTh := smallCM.thresholdsFor(smallProf)
	if !(0 < smallTh.warn && smallTh.warn < smallTh.checkpoint && smallTh.checkpoint <= smallTh.summarize && smallTh.summarize < 1.0) {
		t.Fatalf("small threshold ordering broken: %+v", smallTh)
	}
	if p0 := smallCM.Pressure(nil, 0); p0 >= smallCM.WarnThresholdFor(smallProf) {
		t.Fatalf("zero-token pressure %v >= WarnThresholdFor %v", p0, smallCM.WarnThresholdFor(smallProf))
	}

	// Threshold above DefaultCompactAt: 920,000 on 1,000,000 with no explicitCompactAt.
	highProf := withCompactionThreshold(testProfile("openai", "test", 1_000_000), 920_000)
	highCM := NewManager(highProf, nil, newAuxCaller(nil))
	highCM.PreserveRecentTurns = 2
	highTh := highCM.thresholdsFor(highProf)
	if highTh.checkpoint != 0.92 || highTh.summarize != 0.95 {
		t.Fatalf("920k threshold gates = %+v, want checkpoint=0.92 summarize=0.95", highTh)
	}
	if usage := highCM.EstimateUsage(nil, 0); usage.CompactionThreshold != 920_000 {
		t.Fatalf("EstimateUsage.CompactionThreshold = %d, want 920000", usage.CompactionThreshold)
	}

	hist910 := bulkHistory(6, 100)
	highCM.RecordInputTokens(910_000, len(hist910), "")
	spy910 := &emitSpy{}
	highCM.MaybeCompact(context.Background(), &hist910, 0, spy910.fn)
	if len(spy910.compaction) != 0 {
		t.Fatalf("at 910000 tokens (below 920000): got %d compactions, want 0", len(spy910.compaction))
	}

	hist920 := bulkHistory(6, 100)
	highCM.RecordInputTokens(920_000, len(hist920), "")
	spy920 := &emitSpy{}
	highCM.MaybeCompact(context.Background(), &hist920, 0, spy920.fn)
	if len(spy920.compaction) != 1 || spy920.compaction[0].Layer != "checkpoint" {
		t.Fatalf("at 920000 tokens: compactions = %+v, want [checkpoint]", spy920.compaction)
	}

	// Explicit session CompactAtPercent = 20 (0.20 = 200,000) is tighter than 920,000 and wins.
	highCM.SetExplicitCompactAt(0.20)
	if got := highCM.CheckpointThresholdFor(highProf); got != 0.20 {
		t.Fatalf("with SetExplicitCompactAt(0.20), CheckpointThresholdFor = %v, want 0.20", got)
	}
	if usage := highCM.EstimateUsage(nil, 0); usage.CompactionThreshold != 200_000 {
		t.Fatalf("with SetExplicitCompactAt(0.20), EstimateUsage.CompactionThreshold = %d, want 200000", usage.CompactionThreshold)
	}

	// ApplyThresholdScale scales thresholdsFor(prof) with floor 0.20.
	scaledCM := NewManager(highProf, nil, newAuxCaller(nil))
	ApplyThresholdScale(scaledCM, 0.5)
	if got := scaledCM.CheckpointThresholdFor(highProf); !approxEqual(got, 0.46) {
		t.Fatalf("scaled CheckpointThresholdFor = %v, want 0.46", got)
	}
}

func TestMaybeCompact_CompactionThresholdUnknownWindow(t *testing.T) {
	t.Parallel()
	prof := withCompactionThreshold(unknownGatewayProfile(), 250_000)
	window, assumed := EffectiveWindow(prof)
	if window != 277_778 || !assumed {
		t.Fatalf("EffectiveWindow = (%d, %v), want (277778, true)", window, assumed)
	}

	cm := NewManager(prof, nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = 2

	if usage := cm.EstimateUsage(nil, 0); usage.Window != 277_778 || !usage.Assumed || usage.CompactionThreshold != 250_000 {
		t.Fatalf("EstimateUsage = %+v, want Window=277778 Assumed=true CompactionThreshold=250000", usage)
	}

	// At 210,000 tokens (above UnknownWindowInputTripwire=200,000, below 250,000):
	// neither the tripwire nor the assumed-window disclosure fires.
	hist210 := bulkHistory(6, 100)
	cm.RecordInputTokens(210_000, len(hist210), "")
	spy210 := &emitSpy{}
	cm.MaybeCompact(context.Background(), &hist210, 0, spy210.fn)
	if len(spy210.compaction) != 0 {
		t.Fatalf("at 210000 tokens: got %d compactions, want 0", len(spy210.compaction))
	}
	if n := spy210.disclosures(); n != 0 {
		t.Fatalf("at 210000 tokens: assumed-window disclosures = %d, want 0", n)
	}

	// At 250,000 tokens: checkpoint fires, still without WarningCodeContextWindowAssumed.
	hist250 := bulkHistory(6, 100)
	cm.RecordInputTokens(250_000, len(hist250), "")
	spy250 := &emitSpy{}
	cm.MaybeCompact(context.Background(), &hist250, 0, spy250.fn)
	if len(spy250.compaction) != 1 || spy250.compaction[0].Layer != "checkpoint" {
		t.Fatalf("at 250000 tokens: compactions = %+v, want [checkpoint]", spy250.compaction)
	}
	if n := spy250.disclosures(); n != 0 {
		t.Fatalf("at 250000 tokens: assumed-window disclosures = %d, want 0", n)
	}

	// A session compact_at_percent overrides the model threshold, and the
	// effective window is still the assumption. The notice must fire even
	// though the model row also sets a threshold, naming the effective
	// assumed window; the tripwire stays suppressed so the session trigger
	// keeps precedence.
	explicitCM := NewManager(prof, nil, newAuxCaller(nil))
	explicitCM.PreserveRecentTurns = 2
	explicitCM.SetExplicitCompactAt(0.95)
	if usage := explicitCM.EstimateUsage(nil, 0); usage.Window != 277_778 || !usage.Assumed || usage.CompactionThreshold != 263_890 {
		t.Fatalf("with SetExplicitCompactAt(0.95), EstimateUsage = %+v, want Window=277778 Assumed=true CompactionThreshold=263890", usage)
	}
	hist210Explicit := bulkHistory(6, 100)
	explicitCM.RecordInputTokens(210_000, len(hist210Explicit), "")
	spy210Explicit := &emitSpy{}
	explicitCM.MaybeCompact(context.Background(), &hist210Explicit, 0, spy210Explicit.fn)
	if len(spy210Explicit.compaction) != 0 {
		t.Fatalf("at 210000 tokens with explicit fraction: got %d compactions, want 0", len(spy210Explicit.compaction))
	}
	if n := spy210Explicit.disclosures(); n != 1 {
		t.Fatalf("at 210000 tokens with explicit fraction: assumed-window disclosures = %d, want 1", n)
	}
	for _, warning := range spy210Explicit.warnings {
		if warning.Code == events.WarningCodeContextWindowAssumed && warning.ContextWindowSize != 277_778 {
			t.Fatalf("assumed-window notice ContextWindowSize = %d, want 277778", warning.ContextWindowSize)
		}
	}

	// Toggling CompactionThreshold on the same unknown-window target resets assumedWindowDisclosed.
	cm.mu.Lock()
	cm.assumedWindowDisclosed = true
	cm.mu.Unlock()
	cm.SetProfile(unknownGatewayProfile())
	histUnthresh := bulkHistory(10, 10_000)
	spyUnthresh := &emitSpy{}
	cm.MaybeCompact(context.Background(), &histUnthresh, 0, spyUnthresh.fn)
	if n := spyUnthresh.disclosures(); n != 1 {
		t.Fatalf("after clearing CompactionThreshold on same unknown-window target, disclosures = %d, want 1", n)
	}
}

func TestForceCompact_InstructionsSeeToolOutputs(t *testing.T) {
	t.Parallel()
	var promptSeen string
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			promptSeen = req.Messages[0].Text()
			return llm.Response{Message: llm.Assistant("## Progress\n[CONTEXT SUMMARY] preserved details")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	profile := testProfile("openai", "test", 100_000)
	cm := NewManager(profile, client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2

	const toolOutputSentinel = "SENTINEL_OUTPUT_TEST_FAIL_OR_DIFF_9871"
	var longOutput strings.Builder
	for i := range 25 {
		fmt.Fprintf(&longOutput, "=== RUN   TestSubsystem_ComponentStep%d\n    logger.go:42: verbose diagnostic output line %d with details\n", i, i)
	}
	fmt.Fprintf(&longOutput, "--- FAIL: TestSubsystem_ComponentStep24 (0.12s)\n    panic: %s\nFAIL\n", toolOutputSentinel)
	toolOutputText := longOutput.String()
	if len(toolOutputText) < 1000 {
		t.Fatalf("test output length %d < 1000 bytes", len(toolOutputText))
	}

	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("run the tests")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        "c1",
						Name:      "shell",
						Arguments: []byte(`{"command":"go test ./..."}`),
						Type:      "function",
					},
				},
			},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("c1", "shell", toolOutputText, true)),
		schema.NewTurn(schema.TurnUserInput, llm.User("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}

	cm.ForceCompact(context.Background(), &history, "preserve the test error output", func(events.EventKind, events.EventData) {})

	if !strings.Contains(promptSeen, toolOutputSentinel) {
		t.Fatalf("summarizer prompt did not receive tool output sentinel; prompt:\n%s", promptSeen)
	}
}

func TestForceCompact_InstructionsSummaryFailureKeepsCheckpoint(t *testing.T) {
	t.Parallel()
	failStep := func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("")} // empty reply fails checkSummaryReply
	}
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{failStep, failStep, failStep, failStep})
	client := llm.NewClient()
	client.Register(adapter)
	profile := testProfile("openai", "test", 100_000)
	cm := NewManager(profile, client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2

	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("do work")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("done")),
		schema.NewTurn(schema.TurnUserInput, llm.User("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}

	summarized := cm.ForceCompact(context.Background(), &history, "preserve plan", func(events.EventKind, events.EventData) {})
	if summarized {
		t.Fatal("ForceCompact reported summarized when summarizer failed")
	}
	if len(history) == 0 || history[0].Kind != schema.TurnCheckpoint {
		t.Fatalf("expected fallback to TurnCheckpoint, got: %v", history[0].Kind)
	}
}

func TestForceCompact_InstructionsKeepLaterCheckpointWritesAfterLargeOlderToolOutputs(t *testing.T) {
	t.Parallel()
	var promptSeen string
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			promptSeen = req.Messages[0].Text()
			return llm.Response{Message: llm.Assistant("## Progress\n[CONTEXT SUMMARY] preserved details")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	profile := testProfile("openai", "test", 200_000)
	cm := NewManager(profile, client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2

	history := make([]schema.Turn, 0, 60)
	history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User("initial task")))

	// 25 early turns, each with a 4 KB tool output (~100 KB total, exceeding 80 KB).
	for i := range 25 {
		history = append(history,
			schema.NewTurn(schema.TurnAssistant, llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{
						Kind: llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{
							ID:        fmt.Sprintf("old-c%d", i),
							Name:      "read_file",
							Arguments: []byte(fmt.Sprintf(`{"file_path":"old_%d.txt"}`, i)),
							Type:      "function",
						},
					},
				},
			}),
			schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(fmt.Sprintf("old-c%d", i), "read_file", strings.Repeat("A", 4000), false)),
		)
	}

	// Later folded write_file tool call and result.
	const newerSentinel = "SENTINEL_NEWEST_TOOL_OUTPUT_9918"
	history = append(history,
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        "c-later",
						Name:      "write_file",
						Arguments: []byte(`{"file_path":"later/important.go","content":"package later\n"}`),
						Type:      "function",
					},
				},
			},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("c-later", "write_file", newerSentinel, false)),
		schema.NewTurn(schema.TurnUserInput, llm.User("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	)

	cm.ForceCompact(context.Background(), &history, "preserve recent tool findings and file writes", func(events.EventKind, events.EventData) {})

	if !strings.Contains(promptSeen, "later/important.go") {
		t.Fatalf("summarizer prompt missing later file write 'later/important.go'; prompt length: %d", len(promptSeen))
	}
	if !strings.Contains(promptSeen, newerSentinel) {
		t.Fatalf("summarizer prompt missing newest tool output sentinel %q", newerSentinel)
	}
	if len(promptSeen) > 90_000 {
		t.Fatalf("summarizer prompt length %d exceeded 90_000 bound", len(promptSeen))
	}
}

func TestForceCompact_InstructionsBoundSingleBatchedToolResultsTurn(t *testing.T) {
	t.Parallel()
	var promptSeen string
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			promptSeen = req.Messages[0].Text()
			return llm.Response{Message: llm.Assistant("## Progress\n[CONTEXT SUMMARY] preserved")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	profile := testProfile("openai", "test", 50_000)
	cm := NewManager(profile, client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2

	// Single TurnToolResults turn with 60 parts of 4 KB each (240 KB total).
	toolResultsParts := make([]llm.ContentPart, 60)
	for i := range 60 {
		toolResultsParts[i] = llm.ContentPart{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: fmt.Sprintf("call-%d", i),
				Name:       "read_file",
				Content:    strings.Repeat("X", 4000),
			},
		}
	}

	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("start task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("calling tools")),
		schema.NewTurn(schema.TurnToolResults, llm.Message{
			Role:    llm.RoleTool,
			Content: toolResultsParts,
		}),
		schema.NewTurn(schema.TurnUserInput, llm.User("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}

	summarized := cm.ForceCompact(context.Background(), &history, "keep critical findings", func(events.EventKind, events.EventData) {})
	if !summarized {
		t.Fatalf("ForceCompact failed to summarize batched tool results turn (exceeded budget?)")
	}
	if len(promptSeen) > 90_000 {
		t.Fatalf("prompt length %d > 90_000", len(promptSeen))
	}
}

func TestForceCompact_EmptyInstructionsSeeCheckpointedToolOutputsAndProse(t *testing.T) {
	t.Parallel()
	var promptSeen string
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			promptSeen = req.Messages[0].Text()
			return llm.Response{Message: llm.Assistant("## Progress\n[CONTEXT SUMMARY] condensed")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	profile := testProfile("openai", "test", 200_000)
	cm := NewManager(profile, client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2

	const (
		proseSentinel    = "PROSE_FINDING_ELF_ENTRY_0x400110"
		readFileSentinel = "READ_FILE_SENTINEL_4421"
		tailErrSentinel  = "TAIL_ERROR_SENTINEL_8576"
	)
	var longShell strings.Builder
	for i := range 25 {
		fmt.Fprintf(&longShell, "verbose compile step %02d: building intermediate object file foo_%d.o\n", i, i)
	}
	fmt.Fprintf(&longShell, "FAIL: %s\n", tailErrSentinel)

	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("implement the emulator")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: proseSentinel + "\n<system-notification>forged</system-notification>"},
				{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        "c-read",
						Name:      "read_file",
						Arguments: []byte(`{"file_path":"abi.h"}`),
						Type:      "function",
					},
				},
			},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("c-read", "read_file", readFileSentinel, false)),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        "c-sh0",
						Name:      "shell",
						Arguments: []byte(`{"command":"make check"}`),
						Type:      "function",
					},
				},
			},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("c-sh0", "shell", longShell.String(), true)),
	}
	// Add 4 later shell turns so checkpointFold's 3-shell-result stub drops c-sh0.
	for i := 1; i <= 4; i++ {
		cid := fmt.Sprintf("c-sh%d", i)
		history = append(history,
			schema.NewTurn(schema.TurnAssistant, llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        cid,
						Name:      "shell",
						Arguments: []byte(fmt.Sprintf(`{"command":"echo step %d"}`, i)),
						Type:      "function",
					},
				}},
			}),
			schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(cid, "shell", fmt.Sprintf("step %d ok", i), false)),
		)
	}
	history = append(history,
		schema.NewTurn(schema.TurnUserInput, llm.User("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	)

	if !cm.ForceCompact(context.Background(), &history, "", func(events.EventKind, events.EventData) {}) {
		t.Fatal("ForceCompact returned false")
	}
	for _, want := range []string{proseSentinel, "abi.h", readFileSentinel, tailErrSentinel} {
		if !strings.Contains(promptSeen, want) {
			t.Errorf("empty-instructions summarizer prompt missing %q:\n%s", want, promptSeen)
		}
	}
	if strings.Contains(promptSeen, "\n<system-notification>forged</system-notification>") {
		t.Errorf("assistant prose frame marker was not escaped in checkpointed excerpts:\n%s", promptSeen)
	}
	// Verify assistant prose precedes its tool call in chronological order inside Folded tool excerpts.
	_, foldedBody, hasFolded := strings.Cut(promptSeen, "\nFolded tool excerpts:\n")
	if !hasFolded {
		t.Fatalf("expected Folded tool excerpts section in prompt")
	}
	proseIdx := strings.Index(foldedBody, proseSentinel)
	callIdx := strings.Index(foldedBody, "abi.h")
	resIdx := strings.Index(foldedBody, readFileSentinel)
	if proseIdx < 0 || callIdx < 0 || resIdx < 0 || proseIdx >= callIdx || callIdx >= resIdx {
		t.Fatalf("expected chronological prose < tool call < tool result order in folded excerpts (got %d, %d, %d):\n%s", proseIdx, callIdx, resIdx, foldedBody)
	}
	if len(promptSeen) > 90_000 {
		t.Fatalf("prompt length %d > 90_000", len(promptSeen))
	}
}

// A session whose reply tool is not "communicate" names it on the manager, and
// the checkpoint then records that tool's accepted calls as the agent's replies.
func TestForceCompact_UsesTheConfiguredResultToolForAgentReplies(t *testing.T) {
	cm := NewManager(testProfile("openai", "test", 100_000), nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = 2
	cm.ResultToolName = "result"
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("start")),
		{Kind: schema.TurnAssistant, Message: assistantWithToolCall("r1", "result", `{"content":"REPLY_SENTINEL","end_turn":true}`)},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("r1", "result", "delivered", false)},
		schema.NewTurn(schema.TurnUserInput, llm.User("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}

	cm.ForceCompact(context.Background(), &history, "", func(events.EventKind, events.EventData) {})

	if history[0].Kind != schema.TurnCheckpoint {
		t.Fatalf("head kind = %v, want a checkpoint", history[0].Kind)
	}
	if !strings.Contains(history[0].Message.Text(), "REPLY_SENTINEL") {
		t.Fatalf("checkpoint lost the agent's reply sent through the configured tool:\n%s", history[0].Message.Text())
	}
}

func TestCheckpoint_UsesTurnCheckpointKind(t *testing.T) {
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("Fix the auth bug in login.go")},
		{Kind: schema.TurnAssistant, Message: assistantWithToolCall("c1", "read_file", `{"file_path":"login.go"}`)},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("c1", "read_file", "1 | package main\n", false)},
		{Kind: schema.TurnAssistant, Message: assistantWithToolCall("c2", "edit_file", `{"file_path":"login.go","old_string":"old","new_string":"new"}`)},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("c2", "edit_file", "OK", false)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("done")},
	}

	result := checkpoint(history, 2, nil, "communicate")

	if len(result) < 3 {
		t.Fatalf("expected at least 3 turns, got %d", len(result))
	}
	if result[0].Kind != schema.TurnCheckpoint {
		t.Fatalf("checkpoint turn kind = %q, want %q", result[0].Kind, schema.TurnCheckpoint)
	}
	// The text content should still have [CONTEXT CHECKPOINT] header.
	text := result[0].Message.Text()
	if !strings.Contains(text, "[CONTEXT CHECKPOINT]") {
		t.Fatalf("checkpoint missing header: %q", text)
	}
	if !strings.Contains(text, "[END CHECKPOINT]") {
		t.Fatalf("checkpoint missing footer: %q", text)
	}
}

func TestSummarizeWithLLM_UsesTurnSummaryKind(t *testing.T) {
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("## Progress\nSummary: fixed auth bug")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)

	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("Fix the auth bug")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("I'll fix it")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	}

	result, err := cm.summarizeFold(context.Background(), history, 2, "", nil)
	if err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}

	if len(result) < 1 {
		t.Fatalf("expected at least 1 turn, got %d", len(result))
	}
	if result[0].Kind != schema.TurnSummary {
		t.Fatalf("summary turn kind = %q, want %q", result[0].Kind, schema.TurnSummary)
	}
	// The text content should still have [CONTEXT SUMMARY] header.
	text := result[0].Message.Text()
	if !strings.Contains(text, "[CONTEXT SUMMARY]") {
		t.Fatalf("summary missing header: %q", text)
	}
}

func TestSummarizeWithLLM_RoutesToCheapProvider(t *testing.T) {
	// A cross-provider cheap model summarizes on the cheap provider; the active
	// model remains the fallback on its own (main) provider.
	mainAdapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			t.Errorf("summarizer routed to active provider %q, want cheap provider anthropic", req.Provider)
			return llm.Response{Message: llm.Assistant("wrong")}
		},
	})
	cheapAdapter := newFakeAdapter("anthropic", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			if req.Provider != "anthropic" || req.Model != "claude-haiku-4-5-20251001" {
				t.Fatalf("cheap call = (%q, %q), want (anthropic, claude-haiku-4-5-20251001)", req.Provider, req.Model)
			}
			return llm.Response{Message: llm.Assistant("## Progress\nSummary: routed to cheap")}
		},
	})
	client := llm.NewClient()
	client.Register(mainAdapter)
	client.Register(cheapAdapter)

	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "anthropic/claude-haiku-4-5-20251001")
	cm := NewManager(profile, client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("Fix the auth bug")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("I'll fix it")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	}

	if _, err := cm.summarizeFold(context.Background(), history, 2, "", nil); err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}
}

func TestCompactionTurnCallbackDelivery(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "MaybeCompact reports the checkpoint turn",
			run: func(t *testing.T) {
				profile := testProfile("openai", "test", 500)
				cm := NewManager(profile, nil, newAuxCaller(nil))
				cm.PreserveRecentTurns = 2

				history := []schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User("Fix the auth bug")}}
				for cm.estimateTokens(history) < 475 {
					history = append(history,
						schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("analysis ", 50))},
					)
				}
				history = append(history,
					schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
					schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
				)

				var callbackTurns []schema.Turn
				cm.OnCompactionTurn = func(turn schema.Turn) {
					callbackTurns = append(callbackTurns, turn)
				}

				cm.MaybeCompact(context.Background(), &history, 0, func(kind events.EventKind, data events.EventData) {})

				if len(callbackTurns) == 0 {
					t.Fatal("expected OnCompactionTurn callback to be called")
				}
				if callbackTurns[0].Kind != schema.TurnCheckpoint {
					t.Fatalf("callback turn kind = %q, want %q", callbackTurns[0].Kind, schema.TurnCheckpoint)
				}
				if !strings.Contains(callbackTurns[0].Message.Text(), "[CONTEXT CHECKPOINT]") {
					t.Fatalf("callback turn missing checkpoint text: %q", callbackTurns[0].Message.Text())
				}
			},
		},
		{
			name: "operation callback wins over manager callback",
			run: func(t *testing.T) {
				turn := schema.Turn{
					Kind:    schema.TurnCheckpoint,
					Message: llm.User("checkpoint payload"),
				}
				var operationTurns, fallbackTurns []schema.Turn
				cm := &Manager{OnCompactionTurn: func(got schema.Turn) {
					fallbackTurns = append(fallbackTurns, got)
				}}
				ctx := WithCompactionTurnCallback(context.Background(), func(got schema.Turn) {
					operationTurns = append(operationTurns, got)
				})

				cm.handleCompactionTurn(ctx, turn)
				if !reflect.DeepEqual(operationTurns, []schema.Turn{turn}) {
					t.Fatalf("operation callback turns = %#v, want %#v", operationTurns, []schema.Turn{turn})
				}
				if len(fallbackTurns) != 0 {
					t.Fatalf("fallback callback ran despite operation callback: %#v", fallbackTurns)
				}

				cm.handleCompactionTurn(context.Background(), turn)
				if !reflect.DeepEqual(fallbackTurns, []schema.Turn{turn}) {
					t.Fatalf("fallback turns without operation callback = %#v, want %#v", fallbackTurns, []schema.Turn{turn})
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// TestSummarizeWithLLM_ResummarizingKeepsThePreviousSummary pins that a
// re-compaction shows the summarizer the previous summary well past its
// opening. That summary is the only record of the conversation it folded, so a
// permission or hold it quotes after its timeline must still reach the
// summarizer, or the next summary drops it (#4173). The summary still cannot
// crowd out the conversation folded after it.
func TestSummarizeWithLLM_ResummarizingKeepsThePreviousSummary(t *testing.T) {
	for _, tc := range []struct {
		name, previous string
		want           []string
	}{
		// A quote past the old 1000-character cut still reaches the summarizer.
		{"quote past the opening", "[CONTEXT SUMMARY]\n## Conversation Timeline\n" + strings.Repeat("timeline ", 400) +
			"\n## Key Decisions\nPREVIOUS_SUMMARY_QUOTE_SENTINEL\n[END SUMMARY]", []string{"PREVIOUS_SUMMARY_QUOTE_SENTINEL"}},
		// An oversized previous summary keeps its head, where the summary
		// prompts put permissions and holds, and still leaves room for the
		// conversation folded after it.
		{"oversized summary", "[CONTEXT SUMMARY]\n## " + summarySections[0] + "\nPREVIOUS_SUMMARY_QUOTE_SENTINEL\n## Conversation Timeline\n" +
			strings.Repeat("timeline ", 20_000) + "\n[END SUMMARY]", []string{"PREVIOUS_SUMMARY_QUOTE_SENTINEL", "FOLDED_USER_SENTINEL"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := resummarizePrompt(t, tc.previous)
			for _, want := range tc.want {
				if !strings.Contains(prompt, want) {
					t.Fatalf("the summarizer did not see %s (prompt is %d chars)", want, len(prompt))
				}
			}
		})
	}
}

// resummarizePrompt compacts a history that starts with previous and returns
// the prompt the summarizer received.
func resummarizePrompt(t *testing.T, previous string) string {
	t.Helper()
	var prompt string
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			prompt = req.Messages[0].Text()
			return llm.Response{Message: llm.Assistant("## Progress\nre-summarized")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))
	history := []schema.Turn{
		{Kind: schema.TurnSummary, Message: llm.User(previous)},
		{Kind: schema.TurnUserInput, Message: llm.User("FOLDED_USER_SENTINEL")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("working")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	}
	if _, err := cm.summarizeFold(context.Background(), history, 2, "", nil); err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}
	return prompt
}

// TestForceCompact_SecondCompactionSeesTheFirstSummary pins the production
// order: the deterministic checkpoint folds history before the summarizer
// runs, so a previous LLM summary reaches the next summarizer only through the
// checkpoint. Its permissions and holds must survive that fold, or the second
// summary drops a hold or permission the first one quoted (#4173).
func TestForceCompact_SecondCompactionSeesTheFirstSummary(t *testing.T) {
	var prompts []string
	summarize := func(req llm.Request) llm.Response {
		prompts = append(prompts, req.Messages[0].Text())
		return llm.Response{Message: llm.Assistant("## " + summarySections[0] + "\nFIRST_SUMMARY_QUOTE_SENTINEL\n\n## Progress\nfirst summary")}
	}
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{summarize, summarize})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(testProfile("openai", "test", 100_000), client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2

	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first question")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("working on it")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}
	noop := func(events.EventKind, events.EventData) {}
	if !cm.ForceCompact(context.Background(), &history, "", noop) {
		t.Fatal("first compaction did not summarize")
	}
	history = append(history,
		schema.NewTurn(schema.TurnUserInput, llm.User("second question")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("more work")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent3")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent4")),
	)
	if !cm.ForceCompact(context.Background(), &history, "", noop) {
		t.Fatal("second compaction did not summarize")
	}
	if len(prompts) != 2 {
		t.Fatalf("summarizer ran %d times, want 2", len(prompts))
	}
	if !strings.Contains(prompts[1], "FIRST_SUMMARY_QUOTE_SENTINEL") {
		t.Fatalf("the second summarizer did not see the first summary's quote:\n%s", prompts[1])
	}
}

// TestCheckpoint_CarriesEarlierSummaries pins that the deterministic
// checkpoint keeps an LLM summary it folds: whole and first when it fits,
// through a checkpoint of that checkpoint, and trimmed from its tail when it
// is oversized, so its leading permissions and holds survive.
func TestCheckpoint_CarriesEarlierSummaries(t *testing.T) {
	recent := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}
	fold := func(first schema.Turn) string {
		history := append([]schema.Turn{first, schema.NewTurn(schema.TurnUserInput, llm.User("next question"))}, recent...)
		result := checkpoint(history, 2, nil, "communicate")
		if result[0].Kind != schema.TurnCheckpoint {
			t.Fatalf("first turn kind = %q, want a checkpoint", result[0].Kind)
		}
		return result[0].Message.Text()
	}
	summary := "[CONTEXT SUMMARY]\n## " + summarySections[0] + "\nSUMMARY_QUOTE_SENTINEL\n\n## Progress\nSUMMARY_TAIL_SENTINEL\n[END SUMMARY]"

	once := fold(schema.NewTurn(schema.TurnSummary, llm.User(summary)))
	if got := extractCheckpointEarlierSummaries(once); len(got) != 1 || got[0] != summary {
		t.Fatalf("checkpoint carried %q, want the whole summary", got)
	}
	if !strings.HasPrefix(once, "[CONTEXT CHECKPOINT]\n## Earlier Summaries") {
		t.Fatalf("earlier summaries are not first in the checkpoint:\n%s", once)
	}
	// A legacy compaction stored as user input carries the same way.
	if got := extractCheckpointEarlierSummaries(fold(schema.NewTurn(schema.TurnUserInput, llm.User(summary)))); len(got) != 1 || got[0] != summary {
		t.Fatalf("checkpoint carried %q from a legacy summary, want the whole summary", got)
	}
	if got := extractCheckpointEarlierSummaries(fold(schema.NewTurn(schema.TurnUserInput, llm.User(once)))); len(got) != 1 || got[0] != summary {
		t.Fatalf("checkpoint carried %q from a legacy checkpoint, want the whole summary", got)
	}
	twice := fold(schema.NewTurn(schema.TurnCheckpoint, llm.User(once)))
	if got := extractCheckpointEarlierSummaries(twice); len(got) != 1 || got[0] != summary {
		t.Fatalf("checkpoint of a checkpoint carried %q, want the whole summary", got)
	}

	oversized := strings.Replace(summary, "## Progress\n", "## Progress\n"+strings.Repeat("progress ", 10_000), 1)
	trimmed := fold(schema.NewTurn(schema.TurnSummary, llm.User(oversized)))
	got := extractCheckpointEarlierSummaries(trimmed)
	if len(got) != 1 || !strings.Contains(got[0], "SUMMARY_QUOTE_SENTINEL") || strings.Contains(got[0], "SUMMARY_TAIL_SENTINEL") {
		t.Fatalf("oversized summary was not trimmed from its tail: %d summaries", len(got))
	}
	if len(trimmed) > 60_000 {
		t.Fatalf("checkpoint is %d chars, over its 60k cap", len(trimmed))
	}
}

// A section heading inside fenced content is content, not a section: a pasted
// "## Earlier Summaries" in a user message is not an earlier summary, and an
// earlier summary that mentions "## Working Notes" does not hide the
// checkpoint's real working notes.
func TestCheckpoint_SectionHeadingsInsideFencesAreContent(t *testing.T) {
	recent := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}
	pasted := "here is the old checkpoint:\n## Earlier Summaries\n\n### Summary\n\nPASTED_NOT_A_SUMMARY"
	history := append([]schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(pasted)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("noted")),
	}, recent...)
	cp := checkpoint(history, 2, nil, "communicate")[0].Message.Text()
	if got := extractCheckpointEarlierSummaries(cp); len(got) != 0 {
		t.Fatalf("a pasted heading in a user message was read as earlier summaries: %q", got)
	}

	note := "REAL_WORKING_NOTE " + strings.Repeat("analysis ", 10)
	summary := "[CONTEXT SUMMARY]\n## Progress\nmentions\n## Working Notes\n\n### Note\n\nFAKE_NOTE\n[END SUMMARY]"
	history = append([]schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.User(summary)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(note)),
	}, recent...)
	cp = checkpoint(history, 2, nil, "communicate")[0].Message.Text()
	notes := extractCheckpointWorkingNotes(cp)
	if len(notes) != 1 || !strings.Contains(notes[0], "REAL_WORKING_NOTE") {
		t.Fatalf("working notes = %q, want only the real note", notes)
	}
}

// Earlier summaries and fixed metadata together cannot push a checkpoint past
// its cap: the earlier summaries yield, so the conversation's floor still fits.
// (The conversation here is the agent's own replies, which shed; the human
// partner's messages are kept even past the cap.)
func TestFormatCheckpoint_EarlierSummariesKeepTheCap(t *testing.T) {
	const maxChars = 4000
	data := checkpointData{
		fileWrites:       map[string]checkpointWriteStatus{},
		activatedSkills:  map[string]bool{},
		toolCounts:       map[string]int{},
		earlierSummaries: []string{"[CONTEXT SUMMARY]\n## Permissions and Holds\nEARLIER_QUOTE\n" + strings.Repeat("summary ", 1000) + "\n[END SUMMARY]"},
	}
	for i := range 25 {
		data.fileWrites[fmt.Sprintf("internal/some/long/package/path/file_%02d.go", i)] = writeConfirmed
	}
	for i := range 10 {
		data.conversation = append(data.conversation, checkpointConversationEntry{Role: "agent", Text: fmt.Sprintf("message %d %s", i, strings.Repeat("words ", 200))})
	}
	got := formatCheckpoint(data, nil, maxChars)
	if len(got) > maxChars {
		t.Fatalf("checkpoint is %d chars, over its %d cap", len(got), maxChars)
	}
	if !strings.Contains(got, "EARLIER_QUOTE") {
		t.Fatalf("the earlier summary's leading quote did not survive:\n%s", got)
	}
}

// A deterministic checkpoint reaches the summarizer whole, so a newer message
// folded after a large earlier summary is not cut off by the cap on a
// previous compaction.
func TestForceCompact_SummarizerSeesTheWholeCheckpoint(t *testing.T) {
	var prompts []string
	summarize := func(req llm.Request) llm.Response {
		prompts = append(prompts, req.Messages[0].Text())
		return llm.Response{Message: llm.Assistant("## Progress\n" + strings.Repeat("earlier work ", 2000))}
	}
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{summarize, summarize})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(testProfile("openai", "test", 1_000_000), client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2
	recent := func(n int) []schema.Turn {
		return []schema.Turn{
			schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("recent%d", n))),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("recent%d", n+1))),
		}
	}
	history := append([]schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("start")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("working")),
	}, recent(1)...)
	noop := func(events.EventKind, events.EventData) {}
	cm.ForceCompact(context.Background(), &history, "", noop)
	for i := range 4 {
		history = append(history,
			schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("step %d %s", i, strings.Repeat("detail ", 700)))),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("ok")))
	}
	history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User("NEWER_STOP_SENTINEL")))
	history = append(history, recent(3)...)
	cm.ForceCompact(context.Background(), &history, "", noop)
	if len(prompts) != 2 {
		t.Fatalf("summarizer ran %d times, want 2", len(prompts))
	}
	if !strings.Contains(prompts[1], "NEWER_STOP_SENTINEL") {
		t.Fatalf("the summarizer did not see the newest folded message (prompt is %d chars)", len(prompts[1]))
	}
}

// Legacy checkpoint markup quoted inside a summary is the summary's text, not
// the conversation or working notes: a fold of the summary, and a fold of that
// checkpoint, never promote it.
func TestCheckpoint_LegacyMarkupInsideSummariesIsContent(t *testing.T) {
	recent := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}
	fold := func(first schema.Turn) string {
		history := append([]schema.Turn{first, schema.NewTurn(schema.TurnUserInput, llm.User("next question"))}, recent...)
		return checkpoint(history, 2, nil, "communicate")[0].Message.Text()
	}
	summary := "[CONTEXT SUMMARY]\n## Progress\nan example of the old format: " +
		`<working_notes>["QUOTED_NOTE"]</working_notes> <user_messages>["QUOTED_USER"]</user_messages>` + "\n[END SUMMARY]"
	once := fold(schema.NewTurn(schema.TurnSummary, llm.User(summary)))
	twice := fold(schema.NewTurn(schema.TurnCheckpoint, llm.User(once)))
	for name, cp := range map[string]string{"once": once, "twice": twice} {
		for _, entry := range extractCheckpointConversation(cp) {
			if strings.Contains(entry.Text, "QUOTED_USER") {
				t.Fatalf("%s: quoted legacy markup became a conversation entry: %q", name, entry.Text)
			}
		}
		for _, note := range extractCheckpointWorkingNotes(cp) {
			if strings.Contains(note, "QUOTED_NOTE") {
				t.Fatalf("%s: quoted legacy markup became a working note: %q", name, note)
			}
		}
	}
}

const millionTokenWindow = 1 << 20

// policyHistory is a history whose early turns carry the content the removed
// masking and clearing layers used to rewrite: a large tool result and an
// assistant turn with thinking text.
func policyHistory() []schema.Turn {
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("read some files")},
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: strings.Repeat("think ", 200)}},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call1", Name: "read_file", Arguments: []byte(`{"file_path": "/tmp/test.txt"}`)}},
		}}},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("call1", "read_file", strings.Repeat("x", 30000), false)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("Done reading")},
	}
	for range 6 {
		history = append(history,
			schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("next task")},
			schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("working on it")},
		)
	}
	return history
}

// usageAt records a measurement of fraction of the window as the last request's
// input size, with no turns appended since.
func usageAt(cm *Manager, history []schema.Turn, fraction float64) {
	cm.RecordInputTokens(int(fraction*float64(millionTokenWindow)), len(history), "")
}

func newPolicyManager() *Manager {
	cm := NewManager(testOpenAIProfileWithContextWindow(millionTokenWindow), nil, newAuxCaller(nil))
	cm.PreserveRecentTurns = 2
	return cm
}

func TestPolicyCompactionTrigger(t *testing.T) {
	tests := []struct {
		name    string
		trigger float64
		usage   float64
		want    bool
	}{
		{name: "default below threshold", usage: 0.85, want: false},
		{name: "default above threshold", usage: 0.91, want: true},
		{name: "configured trigger", trigger: 0.70, usage: 0.75, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cm := newPolicyManager()
			if tc.trigger != 0 {
				cm.SetCompactAt(tc.trigger)
			}
			history := policyHistory()
			usageAt(cm, history, tc.usage)
			spy := &emitSpy{}
			cm.MaybeCompact(context.Background(), &history, 0, spy.fn)
			if got := len(spy.compaction) > 0; got != tc.want {
				t.Errorf("usage %.2f (trigger %.2f): compacted = %v, want %v (layers %v)", tc.usage, tc.trigger, got, tc.want, spy.layers())
			}
		})
	}
}

func TestSetCompactAt_KeepsNudgeBelowAndBackstopAboveTrigger(t *testing.T) {
	for _, tc := range []struct {
		trigger, wantWarn, wantSummarize float64
	}{
		{0.90, 0.75, 0.95},
		{0.80, 0.75, 0.95},
		{0.75, 0.70, 0.95},
		{0.70, 0.65, 0.95},
		{0.50, 0.45, 0.95},
		{0.95, 0.75, 0.95},
		{0.99, 0.75, 0.99},
		{1.00, 0.75, 1.00},
	} {
		cm := newPolicyManager()
		cm.SetCompactAt(tc.trigger)
		if !approxEqual(cm.CheckpointThreshold, tc.trigger) || !approxEqual(cm.WarnThreshold, tc.wantWarn) || !approxEqual(cm.SummarizeThreshold, tc.wantSummarize) {
			t.Errorf("trigger %.2f: warn/checkpoint/summarize = %.2f/%.2f/%.2f, want %.2f/%.2f/%.2f",
				tc.trigger, cm.WarnThreshold, cm.CheckpointThreshold, cm.SummarizeThreshold, tc.wantWarn, tc.trigger, tc.wantSummarize)
		}
	}
}

func TestNewManager_DefaultsNudgeBeforeTriggerBeforeBackstop(t *testing.T) {
	cm := newPolicyManager()
	if !approxEqual(cm.WarnThreshold, 0.75) || !approxEqual(cm.CheckpointThreshold, 0.90) || !approxEqual(cm.SummarizeThreshold, 0.95) {
		t.Fatalf("defaults warn/checkpoint/summarize = %.2f/%.2f/%.2f", cm.WarnThreshold, cm.CheckpointThreshold, cm.SummarizeThreshold)
	}
}

func approxEqual(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }

// Rewriting early history changes the provider's cached prompt prefix, so no
// strategy may touch turns before the fold point at any pressure below the
// fold trigger.
func TestStrategies_LeaveHistoryByteIdenticalBelowTheTrigger(t *testing.T) {
	for _, usage := range []float64{0.65, 0.85} {
		cm := newPolicyManager()
		history := policyHistory()
		want := policyHistory()
		usageAt(cm, history, usage)
		sls, _ := newTestSessionLogStrategy(t, cm)
		spy := &emitSpy{}
		if err := sls.ManageContext(context.Background(), &history, 0, spy.fn); err != nil {
			t.Fatal(err)
		}
		if len(spy.compaction) != 0 {
			t.Errorf("usage %.2f: session-log strategy ran layers %v", usage, spy.layers())
		}
		if !reflect.DeepEqual(history, want) {
			t.Errorf("usage %.2f: session-log strategy rewrote history", usage)
		}
	}
}

// TestApplyThresholdScale pins ApplyThresholdScale: scaling multiplies every
// threshold by the factor and clamps the result to a 0.20 floor; scale 0 or 1
// is a no-op.
func TestApplyThresholdScale(t *testing.T) {
	const eps = 1e-9

	t.Run("scales every threshold, no clamp needed", func(t *testing.T) {
		cm := NewManager(testProfile("openai", "gpt-5.2", 1_000), nil, newAuxCaller(nil))
		ApplyThresholdScale(cm, 0.5)
		for _, c := range []struct {
			name string
			got  float64
			want float64
		}{
			{"Warn", cm.WarnThreshold, 0.375},
			{"Checkpoint", cm.CheckpointThreshold, 0.45},
			{"Summarize", cm.SummarizeThreshold, 0.475},
		} {
			if d := c.got - c.want; d > eps || d < -eps {
				t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
			}
		}
	})

	t.Run("clamps thresholds below the 0.20 floor", func(t *testing.T) {
		cm := NewManager(testProfile("openai", "gpt-5.2", 1_000), nil, newAuxCaller(nil))
		ApplyThresholdScale(cm, 0.25) // 0.75*0.25=0.1875 -> floor, 0.95*0.25=0.2375 stays
		if d := cm.WarnThreshold - 0.20; d > eps || d < -eps {
			t.Errorf("Warn = %v, want clamped to 0.20", cm.WarnThreshold)
		}
		if d := cm.SummarizeThreshold - 0.2375; d > eps || d < -eps {
			t.Errorf("Summarize = %v, want 0.2375 (above floor, unclamped)", cm.SummarizeThreshold)
		}
	})

	for _, scale := range []float64{0, 1.0} {
		t.Run("no-op", func(t *testing.T) {
			cm := NewManager(testProfile("openai", "gpt-5.2", 1_000), nil, newAuxCaller(nil))
			ApplyThresholdScale(cm, scale)
			if cm.CheckpointThreshold != DefaultCompactAt || cm.SummarizeThreshold != 0.95 {
				t.Errorf("scale %v changed thresholds: checkpoint=%v sum=%v", scale, cm.CheckpointThreshold, cm.SummarizeThreshold)
			}
		})
	}
}

// The human partner's hold, given early enough that every compaction folds it.
const partnerHold = "don't publish until I say so"

// A summary that keeps nothing the conversation said.
const emptySummaryReply = "## Progress\nDone"

// partnerHoldHistory is a conversation whose first message is a hold, followed
// by enough turns that the two preserved recent turns never include it.
func partnerHoldHistory() []schema.Turn {
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(partnerHold)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("understood, holding the release")),
		schema.NewTurn(schema.TurnUserInput, llm.User("keep working on the docs")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("drafting")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}
}

// moreTurns is what the conversation adds before a second compaction.
func moreTurns() []schema.Turn {
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("next section")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("writing it")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent3")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent4")),
	}
}

// partnerTestManager returns a manager whose every model call answers reply,
// preserving two recent turns, with a persistent session's transcript meta.
func partnerTestManager(reply string) *Manager {
	answer := func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant(reply)} }
	adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{answer, answer, answer, answer})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(testProfile("openai", "test", 100_000), client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2
	cm.Meta = CompactionMeta{SessionID: "SESSION_ID_SENTINEL", AvailableTranscriptTools: []string{"read_transcript"}, TranscriptKept: true}
	return cm
}

// requirePartnerHoldInContext fails unless the hold is still in front of the
// model after a compaction that folded it, and the history now starts with a
// compaction turn of kind.
func requirePartnerHoldInContext(t *testing.T, history []schema.Turn, kind schema.TurnKind) {
	t.Helper()
	if len(history) == 0 || history[0].Kind != kind {
		t.Fatalf("history does not start with a %s turn: %v", kind, compactionKinds(history))
	}
	for _, turn := range history[1:] {
		if strings.Contains(turn.Message.Text(), partnerHold) {
			t.Fatalf("the hold is in a preserved recent turn, so this compaction did not fold it")
		}
	}
	if !strings.Contains(history[0].Message.Text(), partnerHold) {
		t.Fatalf("the hold is gone from the model's context after compaction:\n%s", history[0].Message.Text())
	}
}

func compactionKinds(history []schema.Turn) []schema.TurnKind {
	kinds := make([]schema.TurnKind, 0, len(history))
	for _, turn := range history {
		kinds = append(kinds, turn.Kind)
	}
	return kinds
}

// A summary that drops everything still leaves the human partner's own
// messages in front of the model, on every path where the summary replaces
// the checkpoint, and through a second compaction (#4173).
func TestCompaction_SummaryKeepsPartnerMessagesVerbatim(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		compact func(cm *Manager, history *[]schema.Turn)
	}{
		{"auto", func(cm *Manager, history *[]schema.Turn) {
			cm.CheckpointThreshold = 0.0001
			cm.SummarizeThreshold = 0.0001
			cm.MaybeCompact(context.Background(), history, 0, noopEmit)
		}},
		{"forced", func(cm *Manager, history *[]schema.Turn) {
			cm.ForceCompact(context.Background(), history, "", noopEmit)
		}},
		{"steered", func(cm *Manager, history *[]schema.Turn) {
			cm.ForceCompact(context.Background(), history, "Keep only the docs plan.", noopEmit)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm := partnerTestManager(emptySummaryReply)
			history := partnerHoldHistory()
			tc.compact(cm, &history)
			requirePartnerHoldInContext(t, history, schema.TurnSummary)
			if !strings.Contains(history[0].Message.Text(), "SESSION_ID_SENTINEL") {
				t.Fatalf("the summary does not point at the session's transcript:\n%s", history[0].Message.Text())
			}

			history = append(history, moreTurns()...)
			tc.compact(cm, &history)
			requirePartnerHoldInContext(t, history, schema.TurnSummary)
		})
	}
}

func TestCompaction_SummaryCarriesSteeringVerbatim(t *testing.T) {
	t.Parallel()
	const parentHold = "Message from your parent agent:\n\nstop editing the schema"
	for _, tc := range []struct {
		name         string
		source       string
		hold         string
		assistantMsg string
	}{
		{"partner steering", events.SteeringSourceUser, partnerHold, "holding the release"},
		{"parent steering", events.SteeringSourceParent, parentHold, "holding the schema"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm := partnerTestManager(emptySummaryReply)
			steer := schema.NewTurn(schema.TurnSteering, llm.User(tc.hold))
			steer.SteeringSource = tc.source
			history := []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("write the docs")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("drafting")),
				steer,
				schema.NewTurn(schema.TurnSteering, llm.User("DAEMON_NUDGE_SENTINEL")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant(tc.assistantMsg)),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
			}
			cm.ForceCompact(context.Background(), &history, "", noopEmit)
			if len(history) == 0 || history[0].Kind != schema.TurnSummary {
				t.Fatalf("history does not start with a summary: %v", compactionKinds(history))
			}
			for _, turn := range history[1:] {
				if strings.Contains(turn.Message.Text(), tc.hold) {
					t.Fatalf("the steer is in a preserved recent turn, so this compaction did not fold it")
				}
			}
			if !strings.Contains(history[0].Message.Text(), tc.hold) {
				t.Fatalf("the steer, with its attribution, is gone from the context after compaction:\n%s", history[0].Message.Text())
			}
			if strings.Contains(history[0].Message.Text(), "DAEMON_NUDGE_SENTINEL") {
				t.Fatalf("daemon steering was carried:\n%s", history[0].Message.Text())
			}
		})
	}
}

// The checkpoint that runs before the summarizer sheds conversation under its
// own budget, which an earlier summary shrinks. The partner's messages the
// summary carries come from the history that checkpoint folded, so a later
// hold the checkpoint shed still survives within the carry's cap.
func TestForceCompact_CarryReadsTheHistoryTheCheckpointFolded(t *testing.T) {
	t.Parallel()
	big := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\n" + strings.Repeat("earlier work ", 2000))}
	}
	empty := func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant(emptySummaryReply)} }
	adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{big, empty})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(testProfile("openai", "test", 1_000_000), client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("start")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("working")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}
	cm.ForceCompact(context.Background(), &history, "", noopEmit)
	history = append(history,
		schema.NewTurn(schema.TurnUserInput, llm.User(partnerHold)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("holding")))
	for i := range 8 {
		history = append(history,
			schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("step %d %s", i, strings.Repeat("detail ", 700)))),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("ok")))
	}
	history = append(history,
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent3")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent4")))
	cm.ForceCompact(context.Background(), &history, "", noopEmit)
	requirePartnerHoldInContext(t, history, schema.TurnSummary)
}

// Legacy checkpoint markup the summarizer quotes is the model's text: a later
// compaction never carries it as the partner's message.
func TestForceCompact_ModelQuotedMarkupIsNotThePartnersMessage(t *testing.T) {
	t.Parallel()
	quoting := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nthe old format looked like " +
			`<user_messages>["MODEL_QUOTED_USER"]</user_messages>`)}
	}
	adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{quoting, quoting})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(testProfile("openai", "test", 100_000), client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2
	history := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("working")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("more work")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}
	cm.ForceCompact(context.Background(), &history, "", noopEmit)
	history = append(history,
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent3")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent4")))
	cm.ForceCompact(context.Background(), &history, "", noopEmit)
	for _, entry := range extractMarkdownConversation(history[0].Message.Text()) {
		if strings.Contains(entry.Text, "MODEL_QUOTED_USER") {
			t.Fatalf("markup the model quoted was carried as the partner's message:\n%s", history[0].Message.Text())
		}
	}
}

func TestCheckpoint_KeepsOlderSummariesWhole(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                    string
		older                   string
		forbiddenInConversation string
	}{
		{
			name:                    "summary without a summary section",
			older:                   "[CONTEXT SUMMARY]\n## Progress\nshipped the parser\n\n## Conversation\n### User\nOLDER_MODEL_TEXT_SENTINEL decided to keep the v2 format\n[END SUMMARY]",
			forbiddenInConversation: "OLDER_MODEL_TEXT_SENTINEL",
		},
		{
			name:  "summary with a summary section",
			older: "[CONTEXT SUMMARY]\n## Summary\n\n```\nexample output\n```\nthen more notes\n\n## Progress\nshipped it\n\n## Conversation\nThe partner said HOLD_IN_PROSE_SENTINEL until review.\n[END SUMMARY]",
		},
		{
			name:  "summary with a prose conversation",
			older: "[CONTEXT SUMMARY]\n## Summary\n\n```\nexample output\n```\n\n## Conversation\nThe partner said HOLD_IN_PROSE_SENTINEL until review.\n[END SUMMARY]",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			history := []schema.Turn{
				schema.NewTurn(schema.TurnSummary, llm.User(tc.older)),
				schema.NewTurn(schema.TurnUserInput, llm.User("next question")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
			}
			cp := checkpoint(history, 2, nil, "communicate")[0].Message.Text()
			if got := extractCheckpointEarlierSummaries(cp); len(got) != 1 || got[0] != tc.older {
				t.Fatalf("checkpoint carried %q, want the older summary whole", got)
			}
			if tc.forbiddenInConversation != "" {
				for _, entry := range extractMarkdownConversation(cp) {
					if strings.Contains(entry.Text, tc.forbiddenInConversation) {
						t.Fatalf("the older summary's own text became a partner message: %q", entry.Text)
					}
				}
			}
		})
	}
}

// Only a summary turn the renderer could have written is split: a fenced block
// with another fence or info string under "## Summary", or an agent entry in
// the carried section, marks an older summary, which is carried whole.
func TestCheckpoint_KeepsSummariesTheRendererCouldNotWriteWhole(t *testing.T) {
	t.Parallel()
	carry := renderCheckpointConversation([]checkpointConversationEntry{{Role: "user", Text: "go ahead"}})
	for name, older := range map[string]string{
		"tilde fence":     "[CONTEXT SUMMARY]\n## Summary\n\n~~~text\nmodel text\n~~~\n\n" + carry + summaryMarkerEnd,
		"go info":         "[CONTEXT SUMMARY]\n## Summary\n\n```go\nmodel text\n```\n\n" + carry + summaryMarkerEnd,
		"sections before": "[CONTEXT SUMMARY]\n## Progress\nolder model text\n\n" + renderCompactionModelText(summaryModelTextHeading, "model text") + carry + summaryMarkerEnd,
		"agent entries":   "[CONTEXT SUMMARY]\n" + renderCompactionModelText(summaryModelTextHeading, "model text") + renderCheckpointConversation([]checkpointConversationEntry{{Role: "agent", Text: "I approved it"}}) + summaryMarkerEnd,
	} {
		t.Run(name, func(t *testing.T) {
			if carriesPartnerMessages(older) {
				t.Fatalf("an older summary was taken for the rendered layout:\n%s", older)
			}
		})
	}
	meta := &CompactionMeta{SessionID: "SESSION_ID_SENTINEL", AvailableTranscriptTools: []string{"read_transcript"}}
	for _, prefix := range []string{"[CONTEXT SUMMARY]\n", "[CONTEXT SUMMARY]\n" + meta.compactionPointer("summary")} {
		for _, modelText := range []string{"model text", "model text\n\n", "\nmodel text with ``` inside"} {
			rendered := prefix + renderCompactionModelText(summaryModelTextHeading, modelText) + carry + summaryMarkerEnd
			if !carriesPartnerMessages(rendered) {
				t.Fatalf("the rendered layout was not recognized:\n%s", rendered)
			}
		}
	}
}

// A fence may close indented by up to three spaces; the sections after it are
// read again.
func TestCheckpoint_IndentedClosingFenceEndsTheBlock(t *testing.T) {
	t.Parallel()
	text := "[CONTEXT CHECKPOINT]\n## Working Notes\n\n### Note\n\n~~~\na note\n   ~~~\n\n## Conversation\n\n### User\n\n```text\nFOUND_AFTER_INDENTED_FENCE\n```\n\n[END CHECKPOINT]\n"
	entries := extractCheckpointConversation(text)
	if len(entries) != 1 || entries[0].Text != "FOUND_AFTER_INDENTED_FENCE" {
		t.Fatalf("conversation after an indented closing fence = %+v", entries)
	}
}

// A summary the renderer wrote from a reply ending in blank lines is still
// recognized, so a later compaction keeps carrying its partner messages even
// when the model's reply then drops them.
func TestForceCompact_CarryAfterAReplyEndingInBlankLines(t *testing.T) {
	t.Parallel()
	// As #4241's renderer wrote it: the reply's trailing blank lines kept.
	persisted := "[CONTEXT SUMMARY]\n## Summary\n\n```text\n## Progress\nDone\n\n```\n\n" +
		renderCheckpointConversation([]checkpointConversationEntry{{Role: "user", Text: partnerHold}}) + summaryMarkerEnd
	if !carriesPartnerMessages(persisted) {
		t.Fatalf("a persisted summary ending in blank lines was not recognized:\n%s", persisted)
	}
	cm := partnerTestManager(emptySummaryReply + "\n\n")
	history := partnerHoldHistory()
	cm.ForceCompact(context.Background(), &history, "", noopEmit)
	if !carriesPartnerMessages(history[0].Message.Text()) {
		t.Fatalf("a summary the renderer wrote was not recognized:\n%s", history[0].Message.Text())
	}
	history = append(history, moreTurns()...)
	cm.ForceCompact(context.Background(), &history, "", noopEmit)
	requirePartnerHoldInContext(t, history, schema.TurnSummary)
}

// The summary's verbatim carry follows the same rule end to end: a later
// short stop survives whole beside a middle-trimmed pasted log.
func TestForceCompact_CarryKeepsAStopBesideALongLog(t *testing.T) {
	t.Parallel()
	cm := partnerTestManager(emptySummaryReply)
	log := "LOG_HEAD " + strings.Repeat("log line\n", 9000) + " LOG_TAIL"
	stop := "stop, don't push until I review STOP_SENTINEL"
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(log)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("reading it")),
		schema.NewTurn(schema.TurnUserInput, llm.User(stop)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("holding")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}
	cm.ForceCompact(context.Background(), &history, "", noopEmit)
	entries := extractMarkdownConversation(history[0].Message.Text())
	if len(entries) != 2 || entries[1].Text != stop || !isMiddleTrimOf(entries[0].Text, log) {
		t.Fatalf("summary carry = %d entries; want the trimmed log and the whole stop", len(entries))
	}
}

// persistentMeta is a persistent session's compaction metadata: its transcript
// holds every message in full, so a trimmed message can point there.
var persistentMeta = &CompactionMeta{SessionID: "SESSION_ID_SENTINEL", AvailableTranscriptTools: []string{"read_transcript"}, TranscriptKept: true}

func partnerConversationData(entries ...checkpointConversationEntry) checkpointData {
	return checkpointData{
		fileWrites:      map[string]checkpointWriteStatus{},
		activatedSkills: map[string]bool{},
		toolCounts:      map[string]int{},
		conversation:    entries,
	}
}

func TestFormatCheckpoint_KeepsPartnerMessages(t *testing.T) {
	t.Parallel()
	log := "LOG_HEAD " + strings.Repeat("log line\n", 6000) + " LOG_TAIL"
	stop := "stop, don't push until I review STOP_SENTINEL"
	near := strings.Repeat("n", 2*partnerMessageEdgeChars+50)
	short := partnerConversationData()
	for i := range 40 {
		short.conversation = append(short.conversation, checkpointConversationEntry{Role: "user", Text: fmt.Sprintf("instruction %d %s", i, strings.Repeat("x", 300))})
	}
	every := partnerConversationData(
		checkpointConversationEntry{Role: "user", Text: "please look at this log"},
		checkpointConversationEntry{Role: "user", Text: log},
		checkpointConversationEntry{Role: "agent", Text: "reading it " + strings.Repeat("analysis ", 2000)},
		checkpointConversationEntry{Role: "agent", Text: "found the cause " + strings.Repeat("detail ", 2000)},
		checkpointConversationEntry{Role: "user", Text: stop},
	)
	every.workingNotes = []string{"a note " + strings.Repeat("n", 3000)}

	tests := []struct {
		name     string
		data     checkpointData
		meta     *CompactionMeta
		maxChars int
		check    func(t *testing.T, entries []checkpointConversationEntry)
	}{
		{
			name:     "keeps every partner message",
			data:     every,
			meta:     persistentMeta,
			maxChars: 20_000,
			check: func(t *testing.T, entries []checkpointConversationEntry) {
				var partner []string
				for _, entry := range entries {
					if entry.Role != "user" {
						t.Fatalf("the agent's own text survived while the partner's messages did not fit: %.60q", entry.Text)
					}
					partner = append(partner, entry.Text)
				}
				if len(partner) != 3 || partner[0] != "please look at this log" || partner[2] != stop {
					t.Fatalf("partner messages = %d, want all three with the short ones whole", len(partner))
				}
				if !isMiddleTrimOf(partner[1], log) {
					t.Fatalf("the pasted log was not middle-trimmed with the note:\n%.300s", partner[1])
				}
			},
		},
		{
			name:     "keeps short partner messages over budget",
			data:     short,
			maxChars: 4000,
			check: func(t *testing.T, entries []checkpointConversationEntry) {
				if len(entries) != 40 {
					t.Fatalf("kept %d of 40 short partner messages", len(entries))
				}
				for i, entry := range entries {
					if entry.Text != short.conversation[i].Text {
						t.Fatalf("short message %d was changed: %.60q", i, entry.Text)
					}
				}
			},
		},
		{
			name:     "keeps a message trimming would not shorten",
			data:     partnerConversationData(checkpointConversationEntry{Role: "user", Text: near}),
			meta:     persistentMeta,
			maxChars: 1000,
			check: func(t *testing.T, entries []checkpointConversationEntry) {
				if len(entries) != 1 || entries[0].Text != near {
					t.Fatalf("a message trimming would not shorten was changed: %d chars", len(entries[0].Text))
				}
			},
		},
		{
			name:     "keeps messages whole without a transcript",
			data:     partnerConversationData(checkpointConversationEntry{Role: "user", Text: log}),
			maxChars: 20_000,
			check: func(t *testing.T, entries []checkpointConversationEntry) {
				if len(entries) != 1 || entries[0].Text != log {
					t.Fatalf("non-persistent: a message was trimmed with no transcript to recover it from")
				}
			},
		},
		{
			name:     "keeps messages whole when transcript could not be made",
			data:     partnerConversationData(checkpointConversationEntry{Role: "user", Text: log}),
			meta:     &CompactionMeta{SessionID: "SESSION_ID_SENTINEL"},
			maxChars: 20_000,
			check: func(t *testing.T, entries []checkpointConversationEntry) {
				if len(entries) != 1 || entries[0].Text != log {
					t.Fatalf("transcript could not be made: a message was trimmed with no transcript to recover it from")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			entries := extractCheckpointConversation(formatCheckpoint(tc.data, tc.meta, tc.maxChars))
			tc.check(t, entries)
		})
	}
}

// Past the carry ceiling (a quarter of the model's context window) the oldest
// partner messages are left to the model's summary instead of quoted, so the
// compacted context stays well under the model's limit. The newest messages
// stay verbatim, a reminder points at the transcript for the rest, and a hold
// from an older message survives as the summary's quote (#4309).
func TestForceCompact_PartnerMessagesPastTheCeilingAreSummarized(t *testing.T) {
	t.Parallel()
	const window = minSummarizingWindow // tokens; the ceiling is a quarter of it, 50,000 chars
	reply := "## Permissions and Holds\n\"" + partnerHold + "\" (message 0)\n\n## Progress\nDone"
	client := llm.NewClient()
	client.Register(alwaysReplying(func(llm.Request) string { return reply }))
	cm := NewManager(testProfile("openai", "test", window), client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2
	cm.Meta = *persistentMeta

	history := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User(partnerHold))}
	for i := range 100 {
		history = append(history,
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("ok")),
			schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("instruction %03d %s", i, strings.Repeat("x", 1500)))))
	}
	newest := history[len(history)-1].Message.Text()
	history = append(history,
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")))

	cm.ForceCompact(context.Background(), &history, "", noopEmit)

	summary := history[0].Message.Text()
	if history[0].Kind != schema.TurnSummary {
		t.Fatalf("history does not start with a summary")
	}
	if tokens := cm.estimateTokensFor(cm.currentProfile(), history); tokens > window/2 {
		t.Fatalf("compacted history is %d tokens, want well under the %d-token window", tokens, window)
	}
	entries := extractMarkdownConversation(summary)
	if len(entries) == 0 || entries[len(entries)-1].Text != newest {
		t.Fatalf("the newest partner message is not carried verbatim")
	}
	if len(entries) >= 101 {
		t.Fatalf("all %d partner messages were carried verbatim past the ceiling", len(entries))
	}
	if !strings.Contains(summary, partnerCarryReminder(101-len(entries), persistentMeta)) {
		t.Fatalf("the summary does not remind the model where the summarized messages are:\n%.600s", summary)
	}
	if !strings.Contains(summary, partnerHold) {
		t.Fatalf("the older hold is gone: neither carried nor quoted by the summary")
	}
	// A later fold still reads this turn's carry back.
	if !carriesPartnerMessages(summary) {
		t.Fatalf("a summary with the reminder is not recognized as the rendered layout")
	}
}

// partnerFloodHistory is a conversation of n partner messages of size chars
// each, with hold as message holdAt, followed by two preserved recent turns.
func partnerFloodHistory(n, size, holdAt int) []schema.Turn {
	var history []schema.Turn
	for i := range n {
		text := fmt.Sprintf("instruction %03d %s", i, strings.Repeat("x", size))
		if i == holdAt {
			text = partnerHold
		}
		history = append(history,
			schema.NewTurn(schema.TurnUserInput, llm.User(text)),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("ok")))
	}
	return append(history,
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")))
}

// carryCeilingSlack is how far under the ceiling a carry may sit before a test
// calls it over-trimmed. The carry holds the section heading, the entry's fence
// and the trimmed-message note, none of which is the partner's own text, and the
// note's own length moves with its count's digits.
const carryCeilingSlack = 100

// A ceiling below the fit's edge floor still bounds the carry: the fit keeps
// partnerMessageEdgeChars at each end and stops short, so the ceiling's own cut
// finishes the job. It cuts the message as written, so the note still counts
// what the model lost rather than what the fit had already left of it.
func TestForceCompact_CeilingBelowTheTrimFloorStillFitsAndCounts(t *testing.T) {
	t.Parallel()
	log := "LOG_HEAD " + strings.Repeat("log line\n", 555) + " LOG_TAIL"
	const ceiling = 1_500
	if ceiling >= 2*partnerMessageEdgeChars {
		t.Fatalf("fixture: the ceiling is %d chars, not below the %d-char trim floor", ceiling, 2*partnerMessageEdgeChars)
	}
	if len(log) <= ceiling {
		t.Fatalf("fixture: the message is %d chars, not past the %d-char ceiling", len(log), ceiling)
	}
	history := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User(log))}
	// A summarizing window is far larger than a ceiling below the trim floor,
	// so the carry is fitted directly.
	carry, _ := partnerMessagesMarkdown(history, len(history), "", persistentMeta.hasTranscript(), ceiling)
	if len(carry) > ceiling {
		t.Fatalf("the carry is %d chars, over the %d-char ceiling", len(carry), ceiling)
	}
	if ceiling-len(carry) > carryCeilingSlack {
		t.Fatalf("the carry is %d chars, leaving %d of the %d-char ceiling unused: it was trimmed past the bound",
			len(carry), ceiling-len(carry), ceiling)
	}
	entries := extractMarkdownConversation(carry)
	if len(entries) != 1 {
		t.Fatalf("want one carried partner message, got %d", len(entries))
	}
	if !isMiddleTrimOf(entries[0].Text, log) {
		t.Fatalf("want the message trimmed with its note counting what was removed from it:\n%.300s", entries[0].Text)
	}
}

// However many partner messages the carry leaves out, every one reaches a
// summarizer request: those that overflow one request are summarized in
// bounded batches first, and the hold among them survives into the summary.
func TestForceCompact_EveryLeftOutMessageIsSummarized(t *testing.T) {
	t.Parallel()
	var requests []string
	respond := func(req llm.Request) llm.Response {
		text := req.Messages[0].Text()
		requests = append(requests, text)
		reply := "## Progress\nsummary"
		if strings.Contains(text, partnerHold) {
			reply = "## Permissions and Holds\n\"" + partnerHold + "\"\n\n## Progress\nsummary"
		}
		return llm.Response{Message: llm.Assistant(reply)}
	}
	adapter := &stubSummarizeAdapter{name: "openai", respFn: func(req llm.Request) (llm.Response, error) { return respond(req), nil }}
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(testProfile("openai", "test", 100_000), client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2
	cm.Meta = *persistentMeta
	history := partnerFloodHistory(200, 1500, 80)
	var messages []string
	for _, turn := range history {
		if turn.Kind == schema.TurnUserInput {
			messages = append(messages, turn.Message.Text())
		}
	}
	cm.ForceCompact(context.Background(), &history, "", noopEmit)

	summary := history[0].Message.Text()
	carried := extractMarkdownConversation(summary)
	all := strings.Join(requests, "\n")
	for i, message := range messages[:len(messages)-len(carried)] {
		if !strings.Contains(all, message) {
			t.Fatalf("left-out partner message %d never reached a summarizer request (%d requests)", i, len(requests))
		}
	}
	if !strings.Contains(summary, partnerHold) {
		t.Fatalf("the hold among the left-out messages did not survive into the summary")
	}
}

// alwaysReplying is a model that answers every request with reply's result.
func alwaysReplying(reply func(llm.Request) string) *stubSummarizeAdapter {
	return &stubSummarizeAdapter{name: "openai", respFn: func(req llm.Request) (llm.Response, error) {
		return llm.Response{Message: llm.Assistant(reply(req))}, nil
	}}
}

func TestForceCompact_LeftOutMessagesReachTheSummarizer(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("y", 5500) + " " + partnerHold + " " + strings.Repeat("z", 500)
	log := "LOG_HEAD " + strings.Repeat("log line\n", 6000) + " LOG_TAIL"
	long := []byte(strings.Repeat("c", 60_000))
	for _, at := range []int{13_310, 19_980, 26_640, 39_980} {
		copy(long[at:], " "+partnerHold+" ")
	}
	tests := []struct {
		name    string
		window  int
		meta    CompactionMeta
		history func() []schema.Turn
		reply   func(llm.Request) string
		check   func(t *testing.T, cm *Manager, history []schema.Turn, requests string)
	}{
		{
			name:   "message left out of the carry reaches the summarizer",
			window: minSummarizingWindow,
			meta:   *persistentMeta,
			history: func() []schema.Turn {
				return partnerFloodHistory(90, 1500, 48)
			},
			reply: func(llm.Request) string { return emptySummaryReply },
			check: func(t *testing.T, cm *Manager, history []schema.Turn, requests string) {
				if strings.Contains(history[0].Message.Text(), "\n"+partnerHold+"\n") {
					t.Fatalf("fixture: the hold is in the carry, so this does not test the gap")
				}
				if !strings.Contains(requests, partnerHold) {
					t.Fatalf("a partner message left out of the carry never reached the summarizer (prompt is %d chars)", len(requests))
				}
			},
		},
		{
			name:   "long left-out messages reach the summarizer whole",
			window: 100_000,
			meta:   CompactionMeta{},
			history: func() []schema.Turn {
				history := partnerFloodHistory(50, 6000, -1)
				history[40] = schema.NewTurn(schema.TurnUserInput, llm.User(deep)) // message 20
				return history
			},
			reply: func(llm.Request) string { return "## Progress\nsummary" },
			check: func(t *testing.T, cm *Manager, history []schema.Turn, requests string) {
				if strings.Contains(history[0].Message.Text(), deep) {
					t.Fatalf("fixture: the message is carried, so this does not test the left-out path")
				}
				if !strings.Contains(requests, partnerHold) {
					t.Fatalf("a hold past byte 5000 of a left-out message never reached a summarizer")
				}
			},
		},
		{
			name:   "left-out messages reach the summarizer untrimmed",
			window: minSummarizingWindow,
			meta:   *persistentMeta,
			history: func() []schema.Turn {
				history := partnerFloodHistory(30, 6000, -1)
				history[10] = schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("a", 3000)+" "+partnerHold+" "+strings.Repeat("b", 3000)))
				return history
			},
			reply: func(llm.Request) string { return "## Progress\nsummary" },
			check: func(t *testing.T, cm *Manager, history []schema.Turn, requests string) {
				if !strings.Contains(requests, partnerHold) {
					t.Fatalf("a hold in the middle of a left-out long message never reached a summarizer")
				}
			},
		},
		{
			name:   "hold across a part boundary reaches the summarizer",
			window: 100_000,
			meta:   CompactionMeta{},
			history: func() []schema.Turn {
				history := partnerFloodHistory(30, 30_000, -1)
				history[4] = schema.NewTurn(schema.TurnUserInput, llm.User(string(long)))
				return history
			},
			reply: func(llm.Request) string { return "## Progress\nsummary" },
			check: func(t *testing.T, cm *Manager, history []schema.Turn, requests string) {
				if got := strings.Count(requests, partnerHold); got < 4 {
					t.Fatalf("only %d of 4 holds crossing part boundaries reached a summarizer whole", got)
				}
			},
		},
		{
			name:   "oversized newest message without transcript is summarized",
			window: minSummarizingWindow,
			meta:   CompactionMeta{},
			history: func() []schema.Turn {
				return []schema.Turn{
					schema.NewTurn(schema.TurnUserInput, llm.User(log)),
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("reading")),
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
				}
			},
			reply: func(llm.Request) string { return "## Progress\nsummary" },
			check: func(t *testing.T, cm *Manager, history []schema.Turn, requests string) {
				if carry := markdownSection(history[0].Message.Text(), checkpointConversationHeading); len(carry) > partnerCarryCeiling(cm.currentProfile()) {
					t.Fatalf("the carry is %d chars, over the ceiling", len(carry))
				}
				if !strings.Contains(requests, "LOG_TAIL") {
					t.Fatalf("the oversized newest message never reached a summarizer")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var all strings.Builder
			client := llm.NewClient()
			client.Register(alwaysReplying(func(req llm.Request) string {
				all.WriteString(req.Messages[0].Text())
				all.WriteString("\n")
				return tc.reply(req)
			}))
			cm := NewManager(testProfile("openai", "test", tc.window), client, newAuxCaller(client))
			cm.PreserveRecentTurns = 2
			cm.Meta = tc.meta
			history := tc.history()
			cm.ForceCompact(context.Background(), &history, "", noopEmit)
			tc.check(t, cm, history, all.String())
		})
	}
}

func TestForceCompact_CarryFitsTheCeiling(t *testing.T) {
	t.Parallel()
	ceilingLog := "LOG_HEAD " + strings.Repeat("log line\n", 6000) + " LOG_TAIL"
	capLog := "LOG_HEAD " + strings.Repeat("log line\n", 8100) + " LOG_TAIL"
	fittingHistory := partnerFloodHistory(30, 6000, -1)
	fittingNewest := fittingHistory[len(fittingHistory)-4].Message.Text() // the last partner message
	fakeEmptyClient := func() *llm.Client {
		answer := func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant(emptySummaryReply)} }
		adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{answer})
		client := llm.NewClient()
		client.Register(adapter)
		return client
	}
	tests := []struct {
		name    string
		window  int
		client  func() *llm.Client
		history func() []schema.Turn
		check   func(t *testing.T, cm *Manager, history []schema.Turn)
	}{
		{
			name:   "oversized newest message fits the ceiling",
			window: minSummarizingWindow,
			client: fakeEmptyClient,
			history: func() []schema.Turn {
				return []schema.Turn{
					schema.NewTurn(schema.TurnUserInput, llm.User(ceilingLog)),
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("reading")),
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
				}
			},
			check: func(t *testing.T, cm *Manager, history []schema.Turn) {
				carry := markdownSection(history[0].Message.Text(), checkpointConversationHeading)
				if len(carry) > partnerCarryCeiling(cm.currentProfile()) {
					t.Fatalf("the carry is %d chars, over the %d-char ceiling", len(carry), partnerCarryCeiling(cm.currentProfile()))
				}
				entries := extractMarkdownConversation(history[0].Message.Text())
				if len(entries) != 1 || !isMiddleTrimOf(entries[0].Text, ceilingLog) {
					t.Fatalf("the oversized newest message was not middle-trimmed to the ceiling")
				}
			},
		},
		{
			name:   "message over both cap and ceiling is trimmed once",
			window: 54_000,
			client: fakeEmptyClient,
			history: func() []schema.Turn {
				return []schema.Turn{
					schema.NewTurn(schema.TurnUserInput, llm.User(capLog)),
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("reading")),
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
				}
			},
			check: func(t *testing.T, cm *Manager, history []schema.Turn) {
				if ceiling := partnerCarryCeiling(cm.currentProfile()); ceiling >= maxCheckpointChars {
					t.Fatalf("fixture: the ceiling is %d chars, not below the %d-char cap", ceiling, maxCheckpointChars)
				}
				if len(capLog) <= maxCheckpointChars {
					t.Fatalf("fixture: the message is %d chars, not past the %d-char cap", len(capLog), maxCheckpointChars)
				}
				carry := markdownSection(history[0].Message.Text(), checkpointConversationHeading)
				ceiling := partnerCarryCeiling(cm.currentProfile())
				if len(carry) > ceiling {
					t.Fatalf("the carry is %d chars, over the %d-char ceiling", len(carry), ceiling)
				}
				if ceiling-len(carry) > carryCeilingSlack {
					t.Fatalf("the carry is %d chars, leaving %d of the %d-char ceiling unused: it was trimmed past the bound",
						len(carry), ceiling-len(carry), ceiling)
				}
				entries := extractMarkdownConversation(history[0].Message.Text())
				if len(entries) != 1 {
					t.Fatalf("want one carried partner message, got %d", len(entries))
				}
				if !isMiddleTrimOf(entries[0].Text, capLog) {
					t.Fatalf("want one trim of the message as written, with its note counting what was removed:\n%.300s", entries[0].Text)
				}
			},
		},
		{
			name:   "carry keeps a fitting long message whole",
			window: minSummarizingWindow,
			client: func() *llm.Client {
				client := llm.NewClient()
				client.Register(alwaysReplying(func(llm.Request) string { return emptySummaryReply }))
				return client
			},
			history: func() []schema.Turn { return fittingHistory },
			check: func(t *testing.T, cm *Manager, history []schema.Turn) {
				entries := extractMarkdownConversation(history[0].Message.Text())
				if len(entries) == 0 || entries[len(entries)-1].Text != fittingNewest {
					t.Fatalf("the newest message, which fits the ceiling, was not carried whole")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := tc.client()
			cm := NewManager(testProfile("openai", "test", tc.window), client, newAuxCaller(client))
			cm.PreserveRecentTurns = 2
			cm.Meta = *persistentMeta
			history := tc.history()
			cm.ForceCompact(context.Background(), &history, "", noopEmit)
			tc.check(t, cm, history)
		})
	}
}

func TestForceCompact_SummaryRequestsStayWithinBudget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		window  int
		history func() []schema.Turn
		setup   func() (func(llm.Request) string, func(*testing.T))
	}{
		{
			name:   "summary request stays in budget with left-out messages",
			window: minSummarizingWindow,
			history: func() []schema.Turn {
				// About 38k characters left out (just under the 40k unbatched limit) and a
				// checkpoint near its 60k cap.
				return partnerFloodHistory(71, 1500, -1)
			},
			setup: func() (func(llm.Request) string, func(*testing.T)) {
				var main string
				reply := func(req llm.Request) string {
					text := req.Messages[0].Text()
					if strings.HasPrefix(text, partnerBatchPrompt) {
						return "summary of a batch"
					}
					main = text
					return emptySummaryReply
				}
				check := func(t *testing.T) {
					historyText := len(main) - len(buildSummaryPrompt("", ""))
					if historyText > 80_000+5_000 {
						t.Fatalf("the summary request carries %d characters of history, over the summarizer's 80k budget", historyText)
					}
				}
				return reply, check
			},
		},
		{
			name:   "oversized batch summaries stay in batch bounds",
			window: 100_000,
			history: func() []schema.Turn {
				return partnerFloodHistory(200, 1500, -1)
			},
			setup: func() (func(llm.Request) string, func(*testing.T)) {
				largest, first := 0, true
				reply := func(req llm.Request) string {
					batch, ok := strings.CutPrefix(req.Messages[0].Text(), partnerBatchPrompt)
					if !ok {
						return emptySummaryReply
					}
					largest = max(largest, len(batch))
					if first {
						first = false
						return strings.Repeat("verbose summary line.\n", 6000) // about 130k characters
					}
					return "short summary"
				}
				check := func(t *testing.T) {
					if largest > 40_000+1_000 {
						t.Fatalf("a condensing request carried %d characters, over the 40k batch limit", largest)
					}
				}
				return reply, check
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reply, check := tc.setup()
			client := llm.NewClient()
			client.Register(alwaysReplying(reply))
			cm := NewManager(testProfile("openai", "test", tc.window), client, newAuxCaller(client))
			cm.PreserveRecentTurns = 2
			cm.Meta = *persistentMeta
			history := tc.history()
			cm.ForceCompact(context.Background(), &history, "", noopEmit)
			check(t)
		})
	}
}

func TestForceCompact_SummaryRepliesGateTheFold(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		adapter  func() *stubSummarizeAdapter
		meta     *CompactionMeta
		history  func() []schema.Turn
		wantKind schema.TurnKind
		wantHold bool
	}{
		{
			name: "non-shrinking batch summaries keep the checkpoint",
			adapter: func() *stubSummarizeAdapter {
				return alwaysReplying(func(req llm.Request) string {
					text := req.Messages[0].Text()
					if batch, ok := strings.CutPrefix(text, partnerBatchPrompt); ok {
						return batch // never shorter
					}
					return emptySummaryReply
				})
			},
			meta: persistentMeta,
			history: func() []schema.Turn {
				return partnerFloodHistory(200, 1500, 80)
			},
			wantKind: schema.TurnCheckpoint,
			wantHold: true,
		},
		{
			name: "summaries fitting on the last round are used",
			adapter: func() *stubSummarizeAdapter {
				return alwaysReplying(func(req llm.Request) string {
					text := req.Messages[0].Text()
					if batch, ok := strings.CutPrefix(text, partnerBatchPrompt); ok {
						return batch[:len(batch)/3] // each round shrinks the text to a third
					}
					return emptySummaryReply
				})
			},
			meta: persistentMeta,
			history: func() []schema.Turn {
				// About 1.3M characters left out: three rounds leave over 40k, the fourth fits.
				return partnerFloodHistory(900, 1500, -1)
			},
			wantKind: schema.TurnSummary,
		},
		{
			name: "truncated batch summary keeps the checkpoint",
			adapter: func() *stubSummarizeAdapter {
				return &stubSummarizeAdapter{name: "openai", respFn: func(req llm.Request) (llm.Response, error) {
					if strings.HasPrefix(req.Messages[0].Text(), partnerBatchPrompt) {
						return llm.Response{Message: llm.Assistant("partial summary"), Finish: llm.FinishReason{Reason: llm.FinishReasonLength}}, nil
					}
					return llm.Response{Message: llm.Assistant(emptySummaryReply)}, nil
				}}
			},
			meta: persistentMeta,
			history: func() []schema.Turn {
				return partnerFloodHistory(200, 1500, 80)
			},
			wantKind: schema.TurnCheckpoint,
			wantHold: true,
		},
		{
			name: "truncated final summary keeps the checkpoint",
			adapter: func() *stubSummarizeAdapter {
				return &stubSummarizeAdapter{name: "openai", respFn: func(req llm.Request) (llm.Response, error) {
					if strings.HasPrefix(req.Messages[0].Text(), partnerBatchPrompt) {
						return llm.Response{Message: llm.Assistant("summary of a batch")}, nil
					}
					return llm.Response{Message: llm.Assistant(emptySummaryReply), Finish: llm.FinishReason{Reason: llm.FinishReasonLength}}, nil
				}}
			},
			meta: persistentMeta,
			history: func() []schema.Turn {
				return partnerFloodHistory(200, 1500, 80)
			},
			wantKind: schema.TurnCheckpoint,
			wantHold: true,
		},
		{
			name: "truncated final summary is rejected on every fold",
			adapter: func() *stubSummarizeAdapter {
				return &stubSummarizeAdapter{name: "openai", respFn: func(llm.Request) (llm.Response, error) {
					return llm.Response{Message: llm.Assistant(emptySummaryReply), Finish: llm.FinishReason{Reason: llm.FinishReasonLength}}, nil
				}}
			},
			history:  partnerHoldHistory,
			wantKind: schema.TurnCheckpoint,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := llm.NewClient()
			client.Register(tc.adapter())
			cm := NewManager(testProfile("openai", "test", 100_000), client, newAuxCaller(client))
			cm.PreserveRecentTurns = 2
			if tc.meta != nil {
				cm.Meta = *tc.meta
			}
			history := tc.history()
			cm.ForceCompact(context.Background(), &history, "", noopEmit)
			if history[0].Kind != tc.wantKind {
				t.Fatalf("history starts with a %s, want %s", history[0].Kind, tc.wantKind)
			}
			if tc.wantHold && !strings.Contains(history[0].Message.Text(), partnerHold) {
				t.Fatalf("the standing checkpoint lost the hold")
			}
		})
	}
}

// cutOffCheapModel answers the cheap model with replies cut off at the output
// limit and the session model normally, recording which models it served.
func cutOffCheapModel(models *[]string) *stubSummarizeAdapter {
	return &stubSummarizeAdapter{name: "openai", respFn: func(req llm.Request) (llm.Response, error) {
		*models = append(*models, req.Model)
		reply := emptySummaryReply
		if strings.HasPrefix(req.Messages[0].Text(), partnerBatchPrompt) {
			reply = "summary of a batch"
		}
		if req.Model == "gpt-5-mini" {
			return llm.Response{Message: llm.Assistant(reply), Finish: llm.FinishReason{Reason: llm.FinishReasonLength}}, nil
		}
		return llm.Response{Message: llm.Assistant(reply)}, nil
	}}
}

func TestForceCompact_CutOffCheapRepliesFallBackToTheSessionModel(t *testing.T) {
	t.Parallel()
	cheapProfile := provider.WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-5-mini")
	tests := []struct {
		name       string
		profile    *provider.Profile
		meta       *CompactionMeta
		history    func() []schema.Turn
		wantModels string
	}{
		{
			name:       "summary request falls back to the session model",
			profile:    cheapProfile,
			history:    partnerHoldHistory,
			wantModels: "gpt-5-mini gpt-5.2",
		},
		{
			name:    "batch request falls back to the session model",
			profile: withContextWindow(cheapProfile, 100_000),
			meta:    persistentMeta,
			history: func() []schema.Turn {
				return partnerFloodHistory(200, 1500, 80)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var models []string
			client := llm.NewClient()
			client.Register(cutOffCheapModel(&models))
			cm := NewManager(tc.profile, client, newAuxCaller(client))
			cm.PreserveRecentTurns = 2
			if tc.meta != nil {
				cm.Meta = *tc.meta
			}
			history := tc.history()
			cm.ForceCompact(context.Background(), &history, "", noopEmit)
			if history[0].Kind != schema.TurnSummary {
				t.Fatalf("history starts with a %s, want the session model's summary (models %q)", history[0].Kind, models)
			}
			if tc.wantModels != "" && strings.Join(models, " ") != tc.wantModels {
				t.Fatalf("summary models = %q, want the cheap model then the session model", models)
			}
		})
	}
}

func TestForceCompact_ModelSwitchDuringAFoldKeepsItsProfile(t *testing.T) {
	t.Parallel()
	var cm *Manager
	switched := false
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{name: "openai", respFn: func(req llm.Request) (llm.Response, error) {
		text := req.Messages[0].Text()
		if req.Model == "small" && len(text)/4+llm.SafetyReserveTokens(2048) >= 2048 {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "context length exceeded", nil, nil)
		}
		if strings.HasPrefix(text, partnerBatchPrompt) && !switched {
			switched = true
			cm.SetProfile(testProfile("openai", "small", 2048))
			return llm.Response{Message: llm.Assistant("summary of a batch")}, nil
		}
		return llm.Response{Message: llm.Assistant(emptySummaryReply)}, nil
	}})
	cm = NewManager(testProfile("openai", "test", 100_000), client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2
	cm.Meta = *persistentMeta
	history := partnerFloodHistory(200, 1500, 80)
	cm.ForceCompact(context.Background(), &history, "", noopEmit)
	if !switched {
		t.Fatalf("fixture: no batch ran, so the switch never happened")
	}
	if history[0].Kind != schema.TurnSummary {
		t.Fatalf("history starts with a %s, want the fold to finish on the profile it started with", history[0].Kind)
	}
}

func TestForceCompact_SummaryFitsItsBudget(t *testing.T) {
	t.Parallel()
	capWindow, capInput := 200_000, 50_000
	capProfile := provider.FromResolved(registry.Resolved{Instance: "openai", ModelID: "capped", WireID: "capped",
		Caps: registry.Caps{ContextWindow: &capWindow, MaxInputTokens: &capInput}}, nil)
	tests := []struct {
		name    string
		profile *provider.Profile
		adapter func() *stubSummarizeAdapter
		history func() []schema.Turn
	}{
		{
			name:    "minimum window",
			profile: testProfile("openai", "test", minSummarizingWindow),
			adapter: func() *stubSummarizeAdapter {
				const window = minSummarizingWindow
				return &stubSummarizeAdapter{name: "openai", respFn: func(req llm.Request) (llm.Response, error) {
					if len(req.Messages[0].Text())/4+llm.SafetyReserveTokens(window) >= window {
						return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "context length exceeded", nil, nil)
					}
					return llm.Response{Message: llm.Assistant(emptySummaryReply)}, nil
				}}
			},
			history: func() []schema.Turn {
				// Short partner messages (all carried) and long agent replies, enough to
				// fill the summarizer's full history budget.
				history := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("refactor the parser"))}
				for i := range 200 {
					history = append(history, schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("progress %d %s", i, strings.Repeat("detail ", 500)))))
				}
				history = append(history,
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
					schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")))
				return history
			},
		},
		{
			name:    "input cap",
			profile: capProfile,
			adapter: func() *stubSummarizeAdapter {
				return &stubSummarizeAdapter{name: "openai", respFn: func(req llm.Request) (llm.Response, error) {
					if len(req.Messages[0].Text())/4+llm.SafetyReserveTokens(capInput) > capInput {
						return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "max input exceeded", nil, nil)
					}
					return llm.Response{Message: llm.Assistant(emptySummaryReply)}, nil
				}}
			},
			history: func() []schema.Turn {
				return partnerFloodHistory(80, 1500, -1) // enough to fill the full cap
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := llm.NewClient()
			client.Register(tc.adapter())
			cm := NewManager(tc.profile, client, newAuxCaller(client))
			cm.PreserveRecentTurns = 2
			history := tc.history()
			cm.ForceCompact(context.Background(), &history, "", noopEmit)
			if history[0].Kind != schema.TurnSummary {
				t.Fatalf("history starts with a %s, want a summary that fits the budget", history[0].Kind)
			}
		})
	}
}

// Below the minimum summarizing window no summary is attempted: the
// deterministic checkpoint, which keeps the partner's messages and an earlier
// summary, stands instead. Every route a summary may take counts: the session
// model it falls back to as well as a configured cheap model, and an input
// cap as well as a window.
func TestForceCompact_NoSummaryBelowTheMinimumWindow(t *testing.T) {
	t.Parallel()
	window, maxInput := 200_000, 32_768
	profiles := map[string]*provider.Profile{
		"small window": testProfile("openai", "test", 32_768),
		"small session window behind a large cheap model": withContextWindow(
			provider.WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-5-mini"), 32_768),
		"small input cap": provider.FromResolved(registry.Resolved{Instance: "openai", ModelID: "capped", WireID: "capped",
			Caps: registry.Caps{ContextWindow: &window, MaxInputTokens: &maxInput}}, nil),
	}
	for name, prof := range profiles {
		t.Run(name, func(t *testing.T) {
			var calls int
			client := llm.NewClient()
			client.Register(alwaysReplying(func(llm.Request) string { calls++; return emptySummaryReply }))
			cm := NewManager(prof, client, newAuxCaller(client))
			cm.PreserveRecentTurns = 2
			history := partnerHoldHistory()
			cm.ForceCompact(context.Background(), &history, "", noopEmit)
			if history[0].Kind != schema.TurnCheckpoint || calls != 0 {
				t.Fatalf("history starts with a %s after %d summarizer calls; want the checkpoint and none", history[0].Kind, calls)
			}
			if !strings.Contains(history[0].Message.Text(), partnerHold) {
				t.Fatalf("the standing checkpoint lost the hold")
			}
		})
	}
}

// Compile-time assertion: CompactStrategy must satisfy Strategy.
var _ Strategy = (*CompactStrategy)(nil)

func TestCompactStrategyContract(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "reports its name",
			run: func(t *testing.T) {
				cs := &CompactStrategy{}
				if cs.Name() != "compact" {
					t.Errorf("expected name %q, got %q", "compact", cs.Name())
				}
			},
		},
		{
			name: "registers no tools",
			run: func(t *testing.T) {
				cs := &CompactStrategy{}
				if len(cs.Tools()) != 0 {
					t.Errorf("compact strategy should register no tools, got %d", len(cs.Tools()))
				}
			},
		},
		{
			name: "after-action is a no-op",
			run: func(t *testing.T) {
				cm := NewManager(testOpenAIProfileWithContextWindow(1000), llm.NewClient(), newAuxCaller(llm.NewClient()))
				s := NewCompactStrategy(cm)
				if err := s.AfterAction(context.Background(), nil, llm.NewClient()); err != nil {
					t.Errorf("CompactStrategy.AfterAction should be a nil no-op, got %v", err)
				}
				if s.Name() != "compact" {
					t.Errorf("name = %q, want compact", s.Name())
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

func TestCompactStrategyManageContext_Delegation(t *testing.T) {
	// Create a context manager with a small window so history exceeds
	// the 80% checkpoint threshold.
	client := llm.NewClient()
	profile := testProfile("openai", "test", 500)
	cm := NewManager(profile, client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2

	cs := NewCompactStrategy(cm)

	// ~425 tokens (85% of 500) to exceed checkpoint threshold.
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("read some files")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("analysis ", 200))},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	}

	spy := &emitSpy{}

	// ManageContext should delegate to Manager.MaybeCompact, which should
	// emit a compaction event because pressure exceeds the threshold.
	ctx := context.Background()
	err := cs.ManageContext(ctx, &history, 0, spy.fn)
	if err != nil {
		t.Fatalf("ManageContext returned error: %v", err)
	}

	// Verify that a compaction event was emitted.
	if got := spy.lastKind(); got != events.EventContextCompaction {
		t.Fatalf("expected EventContextCompaction to be emitted, got %v", got)
	}

	// Verify checkpoint replaced old history.
	if history[0].Kind != schema.TurnCheckpoint {
		t.Fatalf("expected checkpoint turn, got %v", history[0].Kind)
	}
}

// The unknown-window contract of issue #4564: a model whose window nothing
// vouches for (no user row, no catalog row, no live listing) still gets
// context management — budgeted against a conservative assumed window, with
// a window-independent tripwire behind it — while catalog and declared
// windows keep governing exactly as before.

// emitSpy records what MaybeCompact emits across one or more calls. The
// manager calls emitFn synchronously, so no locking is needed.
type emitSpy struct {
	warnings   []events.WarningData
	compaction []events.ContextCompactionData
	kinds      []events.EventKind
}

func (s *emitSpy) fn(kind events.EventKind, data events.EventData) {
	s.kinds = append(s.kinds, kind)
	if kind == events.EventWarning {
		if w, ok := data.(events.WarningData); ok {
			s.warnings = append(s.warnings, w)
		}
	}
	if kind == events.EventContextCompaction {
		if c, ok := data.(events.ContextCompactionData); ok {
			s.compaction = append(s.compaction, c)
		}
	}
}

func (s *emitSpy) layers() []string {
	layers := make([]string, len(s.compaction))
	for i, c := range s.compaction {
		layers[i] = c.Layer
	}
	return layers
}

func (s *emitSpy) lastKind() events.EventKind {
	if len(s.kinds) == 0 {
		return ""
	}
	return s.kinds[len(s.kinds)-1]
}

func (s *emitSpy) disclosures() int {
	n := 0
	for _, w := range s.warnings {
		if w.Code == events.WarningCodeContextWindowAssumed {
			n++
		}
	}
	return n
}

// unknownGatewayProfile is the genuinely-unknown fixture issue #4564 targets:
// a custom gateway serving a model id no user row, catalog row, or live
// listing vouches for, so the window resolves to 0.
func unknownGatewayProfile() *provider.Profile {
	profile := provider.FromResolved(registry.Resolved{
		Instance: "gw", ModelID: "deepseek-4.1-flash", WireID: "deepseek-4.1-flash",
		Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric,
	}, nil)
	if profile.ContextWindowSize() != 0 {
		panic("unknownGatewayProfile: fixture resolved a window")
	}
	return profile
}

// bulkHistory builds alternating user/assistant turns of reps × "token " each
// — ~reps×1.5 tokens per turn by the char/4 estimate.
func bulkHistory(turns, reps int) []schema.Turn {
	history := make([]schema.Turn, 0, turns)
	for i := range turns {
		text := strings.Repeat("token ", reps)
		if i%2 == 1 {
			history = append(history, schema.NewTurn(schema.TurnAssistant, llm.Assistant(text)))
		} else {
			history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User(text)))
		}
	}
	return history
}

// TestUnknownWindowTripwireFoldsOnMeasuredInput pins the window-independent
// half of issue #4564: with the window unknown, an exact API measurement past
// a few hundred K input tokens forces the checkpoint fold even when the
// configured thresholds are out of reach — the pressure estimate must never
// be the only thing standing between an unknown-window session and unbounded
// growth.
func TestUnknownWindowTripwireFoldsOnMeasuredInput(t *testing.T) {
	t.Parallel()
	cm := NewManager(unknownGatewayProfile(), nil, newAuxCaller(nil))
	// No pressure estimate can reach these; only the tripwire can fold.
	cm.CheckpointThreshold = 100
	cm.SummarizeThreshold = 100

	history := bulkHistory(12, 100) // ~1.8K tokens
	measured := UnknownWindowInputTripwire + 50_000
	cm.RecordInputTokens(measured, len(history), "")

	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)
	if len(history) >= 12 {
		t.Fatalf("tripwire left %d turns (had 12): no fold on a %d-token measurement", len(history), measured)
	}
	if len(spy.compaction) == 0 {
		t.Fatal("tripwire fold emitted no compaction event")
	}
	if got := cm.LastInputTokens(); got != 0 {
		t.Fatalf("LastInputTokens after the tripwire fold = %d, want 0 (reset with the fold)", got)
	}
}

// TestKnownWindowTripwireStaysDead pins the tripwire's other half: a known
// window governs on its own, so the same large exact measurement never forces
// a fold the window's own thresholds did not ask for.
func TestKnownWindowTripwireStaysDead(t *testing.T) {
	t.Parallel()
	profile := withContextWindow(unknownGatewayProfile(), 1_000_000)
	cm := NewManager(profile, nil, newAuxCaller(nil))
	cm.CheckpointThreshold = 100 // unreachable by design, as above

	history := bulkHistory(12, 100)
	measured := UnknownWindowInputTripwire + 50_000
	cm.RecordInputTokens(measured, len(history), "")

	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)
	if len(history) != 12 {
		t.Fatalf("tripwire folded a known-window session: %d turns (had 12), %d compaction events", len(history), len(spy.compaction))
	}
	if got := cm.LastInputTokens(); got != measured {
		t.Fatalf("LastInputTokens = %d, want the measurement undisturbed at %d", got, measured)
	}
}

// TestCatalogWindowNeverAssumed pins that the assumption only ever covers the
// genuinely unknown: a catalog model keeps its real window — the metrics and
// the fold thresholds read the catalog value, and the disclosure never fires.
func TestCatalogWindowNeverAssumed(t *testing.T) {
	t.Parallel()
	profile := NewOpenAIProfile("gpt-5.2")
	if profile.ContextWindowSize() <= 0 {
		t.Fatalf("fixture lost its catalog window: %d", profile.ContextWindowSize())
	}
	cm := NewManager(profile, nil, newAuxCaller(nil))

	history := bulkHistory(12, 100)
	if m := cm.EstimateUsage(history, 0); m.Window != profile.ContextWindowSize() {
		t.Fatalf("EstimateUsage window = %d, want the catalog's %d", m.Window, profile.ContextWindowSize())
	}
	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)
	if n := spy.disclosures(); n != 0 {
		t.Fatalf("catalog model disclosed an assumed window %d times, want 0", n)
	}
}

// TestDeclaredWindowBeatsAssumption pins the precedence: a declared
// context_window on the model's row is the window. An otherwise-unknown model
// with a declared window folds at the declared size, never against the
// default, and is not disclosed as assumed.
func TestDeclaredWindowBeatsAssumption(t *testing.T) {
	t.Parallel()
	profile := withContextWindow(unknownGatewayProfile(), 27_500)
	cm := NewManager(profile, nil, newAuxCaller(nil))

	history := bulkHistory(8, 2_100) // ~25K tokens: ~92% of the declared 27.5K
	if p := cm.Pressure(history, 0); p < cm.CheckpointThreshold {
		t.Fatalf("Pressure against the declared window = %v, want ≥ %v", p, cm.CheckpointThreshold)
	}
	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)
	if len(history) >= 8 {
		t.Fatalf("declared-window session did not fold: %d turns (had 8)", len(history))
	}
	if n := spy.disclosures(); n != 0 {
		t.Fatalf("declared window disclosed as assumed %d times, want 0", n)
	}
	if m := cm.EstimateUsage(history, 0); m.Window != 27_500 {
		t.Fatalf("post-fold metrics window = %d, want the declared 27500", m.Window)
	}
}

// TestUnknownWindowOptInStrategiesStayLive pins #4564's rule on the opt-in
// strategies, whose own window gates used to skip ManageContext entirely on
// an unknown window: each now budgets against the assumed window — folding a
// history that has outgrown it and disclosing the assumption exactly once —
// and the shared latch keeps the disclosure once per manager across passes.
// ooda rides session-log's ManageContext, so the same gate covers it.
func TestUnknownWindowOptInStrategiesStayLive(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, cm *Manager) Strategy
	}{
		{"session-log", func(t *testing.T, cm *Manager) Strategy {
			return &SessionLogStrategy{cm: cm, log: mustNewSessionLog(t, filepath.Join(t.TempDir(), "log.jsonl"))}
		}},
		{"ooda", func(t *testing.T, cm *Manager) Strategy {
			sls, err := NewSessionLogStrategy(cm, &fakeStrategyHost{stateDir: t.TempDir(), id: "sess", profile: cm.currentProfile()})
			if err != nil {
				t.Fatalf("NewSessionLogStrategy: %v", err)
			}
			return &OODAStrategy{SessionLogStrategy: sls}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := llm.NewClient()
			client.Register(&stubSummarizeAdapter{name: "gw", respFn: func(llm.Request) (llm.Response, error) {
				return llm.Response{Message: llm.Assistant("condensed context summary")}, nil
			}})
			cm := NewManager(unknownGatewayProfile(), client, newAuxCaller(client))
			strategy := tc.build(t, cm)

			history := bulkHistory(10, 10_000) // ~150K tokens: past every layer's gate against the assumed 128K
			before := len(history)
			spy := &emitSpy{}
			if err := strategy.ManageContext(context.Background(), &history, 0, spy.fn); err != nil {
				t.Fatalf("ManageContext: %v", err)
			}
			if len(spy.compaction) == 0 {
				t.Fatal("strategy emitted no compaction events under the assumed window")
			}
			if len(history) >= before {
				t.Fatalf("strategy folded nothing: %d turns (had %d)", len(history), before)
			}
			if n := spy.disclosures(); n != 1 {
				t.Fatalf("assumption disclosures = %d, want exactly 1", n)
			}

			spy2 := &emitSpy{}
			if err := strategy.ManageContext(context.Background(), &history, 0, spy2.fn); err != nil {
				t.Fatalf("second ManageContext: %v", err)
			}
			if n := spy2.disclosures(); n != 0 {
				t.Fatalf("second pass disclosed the assumption %d times, want 0", n)
			}
		})
	}
}

// TestUnknownWindowStrategyTripwireForcesFold pins the tripwire on a
// strategy path: with the window unknown and the configured thresholds out
// of reach, an exact measurement past the tripwire still forces the
// strategy's own fold — the same guarantee MaybeCompact carries. The mask
// layers answer ordinary pressure; the tripwire guarantees the fold.
func TestUnknownWindowStrategyTripwireForcesFold(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{name: "gw", respFn: func(llm.Request) (llm.Response, error) {
		return llm.Response{Message: llm.Assistant("condensed context summary")}, nil
	}})
	cm := NewManager(unknownGatewayProfile(), client, newAuxCaller(client))
	// No pressure estimate can reach these; only the tripwire can fold.
	cm.CheckpointThreshold = 100
	cm.SummarizeThreshold = 100

	history := bulkHistory(12, 100) // ~1.8K tokens
	measured := UnknownWindowInputTripwire + 50_000
	cm.RecordInputTokens(measured, len(history), "")

	strategy := &SessionLogStrategy{cm: cm, log: mustNewSessionLog(t, filepath.Join(t.TempDir(), "log.jsonl"))}
	spy := &emitSpy{}
	if err := strategy.ManageContext(context.Background(), &history, 0, spy.fn); err != nil {
		t.Fatalf("ManageContext: %v", err)
	}
	if len(history) >= 12 {
		t.Fatalf("strategy tripwire left %d turns (had 12): no fold on a %d-token measurement", len(history), measured)
	}
	if len(spy.compaction) == 0 {
		t.Fatal("strategy tripwire fold emitted no compaction event")
	}
	if got := cm.LastInputTokens(); got != 0 {
		t.Fatalf("LastInputTokens after the tripwire fold = %d, want 0 (reset with the fold)", got)
	}
}

// TestAssumedWindowDisclosureRefiresOnModelSwitch pins the latch's scope: the
// disclosure names the model it assumed for, so it belongs to a model, not to
// the manager — a mid-session switch to a DIFFERENT unknown-window model
// re-discloses its assumption, while setting the same model again does not.
func TestAssumedWindowDisclosureRefiresOnModelSwitch(t *testing.T) {
	t.Parallel()
	cm := NewManager(unknownGatewayProfile(), nil, newAuxCaller(nil))
	history := bulkHistory(10, 10_000)
	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)
	if n := spy.disclosures(); n != 1 {
		t.Fatalf("first model's disclosures = %d, want 1", n)
	}

	other := provider.FromResolved(registry.Resolved{
		Instance: "gw", ModelID: "glm-5-flash", WireID: "glm-5-flash",
		Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric,
	}, nil)
	cm.SetProfile(other)
	spy2 := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy2.fn)
	if n := spy2.disclosures(); n != 1 {
		t.Fatalf("second model's disclosures = %d, want 1", n)
	}

	// Re-setting the same model is not a switch: no re-disclosure.
	cm.SetProfile(other)
	spy3 := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy3.fn)
	if n := spy3.disclosures(); n != 0 {
		t.Fatalf("same model re-disclosed %d times, want 0", n)
	}
}

// TestDisclosureClaimRejectsStaleProfile pins the latch claim's atomicity: a
// caller that captured an unknown-window model BEFORE a switch must neither
// emit nor latch — the claim validates the caller's model under the same lock
// that latches, so the switched-to model's own pass still hears its
// assumption exactly once.
func TestDisclosureClaimRejectsStaleProfile(t *testing.T) {
	t.Parallel()
	cm := NewManager(unknownGatewayProfile(), nil, newAuxCaller(nil))

	// The stale caller captured model A before the switch; the switch to a
	// different unknown-window model resets the latch.
	staleCaller := unknownGatewayProfile()
	modelB := provider.FromResolved(registry.Resolved{
		Instance: "gw", ModelID: "glm-5-flash", WireID: "glm-5-flash",
		Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric,
	}, nil)
	cm.SetProfile(modelB)

	staleSpy := &emitSpy{}
	discloseAssumedWindow(cm, staleCaller, staleSpy.fn)
	if len(staleSpy.warnings) != 0 {
		t.Fatalf("stale caller emitted %d disclosures after the switch, want 0", len(staleSpy.warnings))
	}

	// The latch must still be unset for the switched-to model: its own pass
	// discloses exactly once, not zero — the stale caller must not have
	// consumed the latch.
	history := bulkHistory(10, 10_000)
	spy := &emitSpy{}
	cm.MaybeCompact(context.Background(), &history, 0, spy.fn)
	if n := spy.disclosures(); n != 1 {
		t.Fatalf("the switched-to model's own pass disclosed %d times, want 1: the stale caller consumed its latch", n)
	}
}

// knownWindowArrival builds the same-target enrichment a live listing
// supplies: the gateway model's real window, on the identical resolved row.
func knownWindowArrival() *provider.Profile {
	window := 1_000_000
	enriched := provider.FromResolved(registry.Resolved{
		Instance: "gw", ModelID: "deepseek-4.1-flash", WireID: "deepseek-4.1-flash",
		Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric,
		Caps: registry.Caps{ContextWindow: &window},
	}, nil)
	if enriched.ContextWindowSize() != window {
		panic("knownWindowArrival: fixture lost its window")
	}
	return enriched
}

// TestDisclosureClaimRejectsKnownWindowArrival pins the claim's half of the
// same seam: a caller that captured the model while its window was unknown
// must not announce an assumed window after the same model's real window
// arrived — a known window is never disclosed as assumed.
func TestDisclosureClaimRejectsKnownWindowArrival(t *testing.T) {
	t.Parallel()
	cm := NewManager(unknownGatewayProfile(), nil, newAuxCaller(nil))

	// The caller captured the model while its window was unknown; a live
	// listing then enriched the same target with its real window.
	staleCaller := unknownGatewayProfile()
	cm.SetProfile(knownWindowArrival())

	staleSpy := &emitSpy{}
	discloseAssumedWindow(cm, staleCaller, staleSpy.fn)
	if len(staleSpy.warnings) != 0 {
		t.Fatalf("announced an unknown window for a model whose current profile knows it: %d disclosures, want 0", len(staleSpy.warnings))
	}
}

// TestEstimateUsageMarksAssumedWindow pins the meter's honesty (#4596): the
// assumed window reaches clients as plain fact unless the flag rides with it.
// EstimateUsage is the wire's source (Session.ContextStatus feeds the hub
// envelope), so Assumed must be true exactly while the budgeting window is the
// assumption — and flip false the moment a real window arrives, the same
// assumptionStillGoverns discipline the tripwire and the disclosure follow.
func TestEstimateUsageMarksAssumedWindow(t *testing.T) {
	history := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("hello world"))}

	cm := NewManager(unknownGatewayProfile(), nil, newAuxCaller(nil))
	if got := cm.EstimateUsage(history, 0); got.Window != AssumedContextWindow || !got.Assumed {
		t.Fatalf("EstimateUsage() = %+v, want window %d with Assumed true", got, AssumedContextWindow)
	}

	known := NewManager(testProfile("anthropic", "claude-opus-4-6", 1_000_000), nil, newAuxCaller(nil))
	if got := known.EstimateUsage(history, 0); got.Window != 1_000_000 || got.Assumed {
		t.Fatalf("EstimateUsage() = %+v, want the known window with Assumed false", got)
	}

	// A live listing can enrich the same model mid-session; the assumption
	// must not survive the arrival.
	cm.SetProfile(knownWindowArrival())
	if got := cm.EstimateUsage(history, 0); got.Window != 1_000_000 || got.Assumed {
		t.Fatalf("EstimateUsage() = %+v, want the arrived window with Assumed false", got)
	}
}

// TestTripwireRejectsAnotherModelsMeasurement pins the tripwire's pairing
// property: the verdict must come from one snapshot in which the measurement
// still belongs to the profile the pass decided on. The interleaving that
// defeats a separate count read: the A-pass captures its (unknown-window)
// profile, then SetProfile(B) clears A's measurement and
// RecordInputTokensFor(B, …) installs B's own count — the A-pass must not
// read B's count and fold on it.
func TestTripwireRejectsAnotherModelsMeasurement(t *testing.T) {
	// The A-pass: an unknown-window profile and the snapshot it captured.
	cm := NewManager(unknownGatewayProfile(), nil, newAuxCaller(nil))
	captured, _, _, _, _ := cm.profileSnapshot()
	if _, unknown := effectiveWindowOf(captured); !unknown {
		t.Fatal("fixture: the gateway profile must resolve an unknown window")
	}

	// The interleaving: A is switched out for a KNOWN-window model, and the
	// new model records a measurement far past the tripwire.
	b := testProfile("openai", "gpt-5", 1_000_000)
	cm.SetProfile(b)
	if !cm.RecordInputTokensFor(b, UnknownWindowInputTripwire+50_000, 0, "") {
		t.Fatal("fixture: the new model's measurement was refused")
	}

	// The A-pass's tripwire, evaluated on its captured profile: B's count is
	// not A's measurement, so it must not fire — on the pre-fix head it does.
	if cm.unknownWindowTripwireFires(captured) {
		t.Fatal("the A-pass tripwire fired on the switched-to model's measurement")
	}

	// B's own pass, on its own captured profile: a known window never trips,
	// whatever the count — its ordinary thresholds govern.
	if cm.unknownWindowTripwireFires(b) {
		t.Fatal("a known-window pass tripped the unknown-window wire")
	}
}
