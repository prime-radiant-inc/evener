package agent

import (
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// releaseSupersededEntry returns the restore scan's treatment of an entry a
// later compaction replaced. Restore reads such an entry for the facts that
// outlive a compaction, and reads its message for these only:
//   - Steering and user input can answer a question the session asked.
//   - A delegate's attention is delivered again from its turn.
//   - The communicate tool's state says whether the session still awaits an answer.
//   - A delegate delivery names the tool result that carried it.
//
// The rest of the message goes, and with the model's own turns what the response
// cost and came from. The scan is the only reader of how each tool call ended,
// so failures observes the entry first.
func releaseSupersededEntry(resultToolName string, failures *transcript.FailureCounter) func(*transcript.Entry) {
	return func(entry *transcript.Entry) {
		turn := &entry.Turn
		failures.Observe(*turn)
		if turn.Kind == schema.TurnSteering || turn.Kind == schema.TurnUserInput || turn.AttentionID != "" {
			return
		}
		var kept []llm.ContentPart
		for _, part := range turn.Message.Content {
			if part.Kind != llm.ContentToolResult || part.ToolResult == nil {
				continue
			}
			result := &llm.ToolResultData{ToolCallID: part.ToolResult.ToolCallID, Name: part.ToolResult.Name, IsError: part.ToolResult.IsError}
			communicate := apptranscript.IsCommunicateTool(result.Name, resultToolName)
			if communicate {
				result.ToolState = part.ToolResult.ToolState
			}
			if communicate || len(turn.DelegateDeliveryCommits) != 0 {
				kept = append(kept, llm.ContentPart{Kind: part.Kind, ToolResult: result})
			}
		}
		turn.Message.Content = kept
		if turn.Kind != schema.TurnAssistant && turn.Kind != schema.TurnToolResults {
			return
		}
		turn.Timestamp = time.Time{}
		turn.Usage = llm.Usage{}
		turn.Authorship = nil
		turn.Model, turn.ResultToolName, turn.RoundID, turn.AttemptGroupID = "", "", "", ""
		turn.ResponseContextBoundary, turn.ResponseContextMarker = "", ""
		turn.ResponseEndpoint, turn.ResponseEndpointFamily = "", ""
		turn.ResponseID, turn.ResponseIDHash = "", ""
		turn.ResponseModel, turn.ResponseProtocol, turn.ResponseProvider = "", "", ""
		turn.ResponseRequestFingerprint, turn.ResponseRequestModel = "", ""
		turn.ResponseStorageScopeFingerprint = ""
	}
}
