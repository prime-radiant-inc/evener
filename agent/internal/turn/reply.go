package turn

import (
	"slices"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// GoogleFinish classifies how a settled Google reply affects tool calls and
// continuation. NonAuthorizingStatus suppresses client tool calls in the
// reply; TerminalSettlement ends the turn instead of continuing it.
type GoogleFinish struct {
	NonAuthorizingStatus bool
	TerminalSettlement   bool
}

// ClassifyGoogleFinish identifies Google's non-authorizing finishes. A
// content filter suppresses tools without settling the interaction, so it
// falls through to the ordinary no-tool-calls path.
func ClassifyGoogleFinish(protocol string, finish llm.FinishReason) GoogleFinish {
	if protocol != registry.ProtocolGoogle {
		return GoogleFinish{}
	}
	terminal := false
	switch finish.Reason {
	case llm.FinishReasonLength:
		terminal = finish.Raw == "incomplete" || finish.Raw == "budget_exceeded" || finish.Raw == "requires_continuation"
	case llm.FinishReasonOther:
		terminal = finish.Raw == "cancelled"
	}
	return GoogleFinish{
		NonAuthorizingStatus: terminal || finish.Reason == llm.FinishReasonContentFilter,
		TerminalSettlement:   terminal,
	}
}

// StripToolCallsFromMessage returns msg without its client tool calls.
func StripToolCallsFromMessage(msg llm.Message) llm.Message {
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
