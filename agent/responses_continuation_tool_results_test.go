package agent

import (
	"testing"

	"primeradiant.com/evener/llm"
)

// A continuation may only replay tool results that answer a call from the
// anchor turn, and only text ones: an image result or a result with no call to
// answer would be sent to the provider without the context it needs.
func TestResponsesContinuationToolResultsIneligibleReason(t *testing.T) {
	t.Parallel()
	anchorCalls := map[string]struct{}{"call-1": {}}
	result := func(r llm.ToolResultData) llm.Message {
		return llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "note"},
			{Kind: llm.ContentToolResult, ToolResult: &r},
		}}
	}
	for _, tc := range []struct {
		name string
		msg  llm.Message
		want string
	}{
		{"text result for an anchor call", result(llm.ToolResultData{ToolCallID: "call-1", Content: "ok"}), ""},
		{"image data", result(llm.ToolResultData{ToolCallID: "call-1", ImageData: []byte{1}}), "continuation_delta_unsafe_content"},
		{"image media type", result(llm.ToolResultData{ToolCallID: "call-1", ImageMediaType: "image/png"}), "continuation_delta_unsafe_content"},
		{"blank call id", result(llm.ToolResultData{ToolCallID: "  ", Content: "ok"}), "continuation_delta_orphaned_tool_result"},
		{"call id outside the anchor", result(llm.ToolResultData{ToolCallID: "call-2", Content: "ok"}), "continuation_delta_orphaned_tool_result"},
		{"no tool result parts", llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "hi"}}}, ""},
	} {
		if got := responsesContinuationToolResultsIneligibleReason(tc.msg, anchorCalls); got != tc.want {
			t.Errorf("%s: reason = %q, want %q", tc.name, got, tc.want)
		}
	}
}
