package contextmgr

import (
	"encoding/json"
	"sync"
	"testing"

	"primeradiant.com/evener/llm"
)

func TestContextManager_AddUsage_Accumulates(t *testing.T) {
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), nil, newAuxCaller(nil))
	cm.AddUsage(llm.Usage{InputTokens: 100, OutputTokens: 50, TotalTokens: 150})
	cm.AddUsage(llm.Usage{InputTokens: 200, OutputTokens: 100, TotalTokens: 300})

	got := cm.CumulativeUsage()
	if got.InputTokens != 300 {
		t.Fatalf("InputTokens = %d, want 300", got.InputTokens)
	}
	if got.OutputTokens != 150 {
		t.Fatalf("OutputTokens = %d, want 150", got.OutputTokens)
	}
	if got.TotalTokens != 450 {
		t.Fatalf("TotalTokens = %d, want 450", got.TotalTokens)
	}
}

func TestContextManager_CumulativeUsage_ThreadSafe(t *testing.T) {
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), nil, newAuxCaller(nil))

	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			cm.AddUsage(llm.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2})
			_ = cm.CumulativeUsage()
		})
	}
	wg.Wait()

	got := cm.CumulativeUsage()
	if got.InputTokens != 100 {
		t.Fatalf("InputTokens = %d, want 100", got.InputTokens)
	}
}

func assistantWithToolCall(id, name, argsJSON string) llm.Message {
	return llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
				ID:        id,
				Name:      name,
				Arguments: json.RawMessage(argsJSON),
			}},
		},
	}
}

func TestLastInputTokensReportsMeasurement(t *testing.T) {
	cm := NewManager(testOpenAIProfileWithContextWindow(1000), llm.NewClient(), newAuxCaller(llm.NewClient()))
	if got := cm.LastInputTokens(); got != 0 {
		t.Errorf("fresh manager LastInputTokens = %d, want 0", got)
	}
	cm.RecordInputTokens(1234, 3, "")
	if got := cm.LastInputTokens(); got != 1234 {
		t.Errorf("LastInputTokens = %d, want 1234", got)
	}
}

// TestSetCumulativeUsage pins the invariant that SetCumulativeUsage seeds the running
// total (used on restore to re-hydrate persisted per-session token counts),
// and a subsequent AddUsage accumulates on top of the seed rather than
// replacing it.
func TestSetCumulativeUsage(t *testing.T) {
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), nil, newAuxCaller(nil))

	cm.SetCumulativeUsage(llm.Usage{InputTokens: 10, OutputTokens: 20})
	got := cm.CumulativeUsage()
	if got.InputTokens != 10 || got.OutputTokens != 20 {
		t.Fatalf("CumulativeUsage after seed = %+v, want InputTokens=10 OutputTokens=20", got)
	}

	cm.AddUsage(llm.Usage{InputTokens: 5})
	got = cm.CumulativeUsage()
	if got.InputTokens != 15 {
		t.Fatalf("CumulativeUsage after AddUsage = %+v, want InputTokens=15 (seed 10 + added 5)", got)
	}
}

// TestHasClient pins the HasClient predicate.
func TestHasClient(t *testing.T) {
	if NewManager(testProfile("openai", "gpt-5.2", 1_000), nil, newAuxCaller(nil)).HasClient() {
		t.Error("HasClient() = true for a nil client, want false")
	}
	if !NewManager(testProfile("openai", "gpt-5.2", 1_000), llm.NewClient(), newAuxCaller(llm.NewClient())).HasClient() {
		t.Error("HasClient() = false with a client, want true")
	}
}
