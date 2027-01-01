package turn

import (
	"slices"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// classifyGoogleFinish identifies Google's non-authorizing finishes. A
// content filter suppresses tools without settling the interaction, so it
// falls through to the ordinary no-tool-calls path.
func classifyGoogleFinish(protocol string, finish llm.FinishReason) (nonAuthorizingStatus, terminalSettlement bool) {
	if protocol != registry.ProtocolGoogle {
		return false, false
	}
	terminal := false
	switch finish.Reason {
	case llm.FinishReasonLength:
		terminal = finish.Raw == "incomplete" || finish.Raw == "budget_exceeded" || finish.Raw == "requires_continuation"
	case llm.FinishReasonOther:
		terminal = finish.Raw == "cancelled"
	}
	return terminal || finish.Reason == llm.FinishReasonContentFilter, terminal
}

// stripToolCallsFromMessage returns msg without its client tool calls. It
// allocates a new part slice so callers retaining the original message keep
// its tool slots unchanged.
func stripToolCallsFromMessage(msg llm.Message) llm.Message {
	if !slices.ContainsFunc(msg.Content, func(p llm.ContentPart) bool { return p.Kind == llm.ContentToolCall }) {
		return msg
	}
	filtered := make([]llm.ContentPart, 0, len(msg.Content))
	for _, p := range msg.Content {
		if p.Kind == llm.ContentToolCall {
			continue
		}
		filtered = append(filtered, p)
	}
	msg.Content = filtered
	return msg
}
