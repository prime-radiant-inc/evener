package replay

import (
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// AssistantToolCalls returns the tool calls an assistant message carries, by their IDs.
func AssistantToolCalls(msg llm.Message) []llm.ToolCallData {
	var calls []llm.ToolCallData
	for _, part := range msg.Content {
		if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.ID != "" {
			calls = append(calls, *part.ToolCall)
		}
	}
	return calls
}

// LatestContextBoundaryIndex returns the index of the most recent checkpoint or
// summary turn in history, or -1 when history holds none.
func LatestContextBoundaryIndex(history []schema.Turn) int {
	for i := range slices.Backward(history) {
		switch history[i].Kind {
		case schema.TurnCheckpoint, schema.TurnSummary:
			return i
		}
	}
	return -1
}
