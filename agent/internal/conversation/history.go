// Package conversation owns the ordered history a session shows the model,
// the recorder that pairs each turn with its transcript entry, and recovery
// of that history and its fork boundaries from durable entries.
// The live history and the persisted transcript are two projections of one
// conversation: a live turn may carry private evidence the persisted form
// replaces, so only a write that recorded the very message the model saw may
// let the transcript evict the live copy.
package conversation

import (
	"encoding/json"
	"iter"
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// History holds the model-visible turns. Their messages may include private
// evidence the persisted projection deliberately omits.
type History []schema.Turn

// LatestCommittedWorkspace scans ALL raw decoded transcript entries
// (including pre-compaction entries that ResumeHistory discards) to recover
// the latest committed code_workspace generation ID and its compact L2
// variable manifest from Turn.CodeCalls.
func LatestCommittedWorkspace(entries iter.Seq2[int, transcript.Entry]) (genID, manifest string) {
	for _, entry := range entries {
		for _, cc := range entry.Turn.CodeCalls.Slice() {
			if cc.WorkspaceGenID != "" {
				genID = cc.WorkspaceGenID
				if cc.WorkspaceManifest != "" {
					manifest = cc.WorkspaceManifest
				}
			}
		}
	}
	return genID, manifest
}

func isTrailingSteeringTurn(turn schema.Turn) bool {
	return turn.Kind == schema.TurnSteering
}

// InsertBeforeTrailingSteering places the environment turn before the
// history's trailing steering turns, reporting the index it landed at so the
// append can stamp that turn's transcript range there.
func (h History) InsertBeforeTrailingSteering(turn schema.Turn) (History, int, bool) {
	idx := len(h)
	for i, turn := range slices.Backward(h) {
		if isTrailingSteeringTurn(turn) {
			idx = i
			continue
		}
		if turn.Kind != schema.TurnModelSwitch {
			break
		}
	}
	if idx == len(h) {
		return append(h, turn), len(h), false
	}
	return slices.Insert(h, idx, turn), idx, true
}

// AssistantHistoryMessage makes malformed tool arguments replayable in semantic
// history without changing the provider response used for tool validation: the
// raw bytes are kept in RawArguments so the durable record still shows what
// the model actually sent, while Arguments carries the {} form every provider
// round-trip needs.
func AssistantHistoryMessage(message llm.Message) llm.Message {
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

// IsAgentAuthoredInput reports whether turn is an input recorded as written by
// an agent rather than by the person: a delegate's first assignment, a fork's
// carried input, an input relayed from an agent session. Absent authorship
// means the author is unknown, not an agent, and a fork copies an unstamped
// turn as unknown and inherited ("Original transcript authors",
// docs/product/history-content.md), so neither counts. A nil authorship and an
// unknown one are therefore the person's input on both surfaces that read
// this: replay keeps the bytes as written, and an ask boundary settles on the
// turn as a reply.
func IsAgentAuthoredInput(turn schema.Turn) bool {
	return turn.Authorship != nil && turn.Authorship.Author.Kind == schema.TranscriptAuthorAgent
}
