package contextmgr

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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
