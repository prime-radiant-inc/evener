package asktest

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool/askargs"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// CanonicalAskToolState builds the ToolState the live ask_user exec records,
// so a restored ask keeps its call identity instead of degrading to the
// legacy text-only path (questionsFromAskCalls only mints TurnID/CallID pairs
// from the canonical state).
func CanonicalAskToolState(t *testing.T, args map[string]any) []byte {
	t.Helper()
	normalized, err := askargs.NormalizeAskUserArgs(args)
	if err != nil {
		t.Fatalf("normalize ask args: %v", err)
	}
	parsed, err := admission.ParseAskQuestions(normalized)
	if err != nil {
		t.Fatalf("parse ask questions: %v", err)
	}
	state, err := json.Marshal(schema.AskUserState{Version: 1, Questions: admission.ProjectAskUserQuestions(normalized, parsed)})
	if err != nil {
		t.Fatalf("marshal ask state: %v", err)
	}
	return state
}

func FenceAskRound(t *testing.T, turnID string, canonical bool, callIDs ...string) []schema.Turn {
	t.Helper()
	assistant := schema.Turn{Kind: schema.TurnAssistant, TurnID: turnID, Message: llm.Message{Role: llm.RoleAssistant}}
	results := schema.Turn{Kind: schema.TurnToolResults, TurnID: turnID, Message: llm.Message{Role: llm.RoleTool}}
	for _, id := range callIDs {
		call := agenttest.AskUserCall(id, agenttest.AskUserArgsValid())
		assistant.Message.Content = append(assistant.Message.Content, llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &call})
		result := &llm.ToolResultData{Name: "ask_user", ToolCallID: id}
		if canonical {
			result.ToolState = CanonicalAskToolState(t, agenttest.AskUserArgsValid())
		}
		results.Message.Content = append(results.Message.Content, llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: result})
	}
	return []schema.Turn{assistant, results}
}
