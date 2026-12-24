package agent

import (
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// releaseSupersededPayload returns the restore scan's treatment of an entry a
// later compaction replaced. Restore reads such an entry for the facts that
// outlive a compaction and never for what the model said, a tool returned or
// the provider reported, so an assistant or tool-results turn keeps its own
// fields but usage and, of its message, only which tools ran and how they ended. A communicate result also keeps its
// tool state, which says whether the session still awaits an answer. Every
// other kind keeps its message: attention and steering text decide restore
// questions, and those turns are small.
func releaseSupersededPayload(resultToolName string) func(*transcript.Entry) {
	return func(entry *transcript.Entry) {
		turn := &entry.Turn
		if turn.Kind != schema.TurnAssistant && turn.Kind != schema.TurnToolResults {
			return
		}
		var kept []llm.ContentPart
		for _, part := range turn.Message.Content {
			switch {
			case part.Kind == llm.ContentToolCall && part.ToolCall != nil:
				kept = append(kept, llm.ContentPart{Kind: part.Kind, ToolCall: &llm.ToolCallData{ID: part.ToolCall.ID, Name: part.ToolCall.Name}})
			case part.Kind == llm.ContentToolResult && part.ToolResult != nil:
				result := &llm.ToolResultData{ToolCallID: part.ToolResult.ToolCallID, Name: part.ToolResult.Name, IsError: part.ToolResult.IsError}
				if apptranscript.IsCommunicateTool(result.Name, resultToolName) {
					result.ToolState = part.ToolResult.ToolState
				}
				kept = append(kept, llm.ContentPart{Kind: part.Kind, ToolResult: result})
			}
		}
		turn.Message.Content = kept
		turn.Usage = llm.Usage{}
	}
}
