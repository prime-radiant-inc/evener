package agent

import (
	"encoding/json"
	"reflect"
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// turnHistory holds the model-visible turns under Session.mu. Their messages
// may include private evidence the persisted projection deliberately omits.
type turnHistory []schema.Turn

// A stored range permits evicting the live message and reading it back.
// A different projection on disk must never receive that permission.
func (history turnHistory) stampStored(index int, persistedMessage llm.Message, record recordedOrdinal) {
	if !record.recorded || index < 0 || index >= len(history) {
		return
	}
	if !reflect.DeepEqual(history[index].Message, persistedMessage) {
		return
	}
	history[index].Stored = &schema.TurnStored{Offset: record.offset, Length: record.length}
}

func isTrailingSteeringTurn(turn schema.Turn) bool {
	return turn.Kind == schema.TurnSteering
}

// insertBeforeTrailingSteering places the environment turn before the
// history's trailing steering turns, reporting the index it landed at so the
// append can stamp that turn's transcript range there.
func (history turnHistory) insertBeforeTrailingSteering(turn schema.Turn) (turnHistory, int, bool) {
	idx := len(history)
	for i, h := range slices.Backward(history) {
		if isTrailingSteeringTurn(h) {
			idx = i
			continue
		}
		if h.Kind != schema.TurnModelSwitch {
			break
		}
	}
	if idx == len(history) {
		return append(history, turn), len(history), false
	}
	return slices.Insert(history, idx, turn), idx, true
}

// assistantHistoryMessage makes malformed tool arguments replayable in semantic
// history without changing the provider response used for tool validation: the
// raw bytes are kept in RawArguments so the durable record still shows what
// the model actually sent, while Arguments carries the {} form every provider
// round-trip needs.
func assistantHistoryMessage(message llm.Message) llm.Message {
	var content []llm.ContentPart
	for i, part := range message.Content {
		if part.ToolCall == nil || len(part.ToolCall.Arguments) == 0 || json.Valid(part.ToolCall.Arguments) {
			continue
		}
		if content == nil {
			content = append([]llm.ContentPart(nil), message.Content...)
		}
		call := *part.ToolCall
		call.RawArguments = string(call.Arguments)
		call.Arguments = json.RawMessage(`{}`)
		content[i].ToolCall = &call
	}
	if content != nil {
		message.Content = content
	}
	return message
}
