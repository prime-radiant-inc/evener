package contextmgr

import (
	"slices"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// OneTurnGrepFoldMinBytes is the smallest persisted grep result the transcript
// fold compacts; the session stages a one-turn preview at the same threshold.
const OneTurnGrepFoldMinBytes = 6 * 1024

// isConsumingHistoryTurn reports whether t settled a model turn that consumed
// any preceding one-turn tool-output previews (excluding pause_turn and
// unaccepted/interrupted bare-text drafts).
func isConsumingHistoryTurn(t schema.Turn) bool {
	if t.Kind == schema.TurnCommunicate {
		return true
	}
	if t.Kind != schema.TurnAssistant {
		return false
	}
	if t.AcceptedReply || t.QuietYield {
		return true
	}
	return len(conversation.AssistantToolCalls(t.Message)) > 0
}

// LastConsumingTurnIndex returns the index of the most recent consuming turn
// in turns, or -1 when turns holds none.
func LastConsumingTurnIndex(turns []schema.Turn) int {
	for i, t := range slices.Backward(turns) {
		if isConsumingHistoryTurn(t) {
			return i
		}
	}
	return -1
}

// FoldTranscriptGrepResults projects consumed >6 KiB grep results in history
// rebuilt from persisted transcript entries onto compact digests, preserving
// live artifact:<id> references when still readable (e.g. fork_context) and
// otherwise using read_transcript(transcript_ref="current", expand_turn=N).
// lastConsuming is the exclusive end of history eligible to fold: len(turns)
// when folding all history, otherwise the index of the last consuming turn.
// digest renders one oversized grep result's replacement text and reports
// whether it lost its live artifact link.
func FoldTranscriptGrepResults(
	turns []schema.Turn,
	publicOrdinals []int,
	lastConsuming int,
	digest func(raw string, publicOrdinal int) (replacement string, cold bool),
) []schema.Turn {
	if len(turns) == 0 || lastConsuming <= 0 {
		return turns
	}
	if len(publicOrdinals) != len(turns) {
		return turns
	}
	var out []schema.Turn
	firstColdDigestRewrite := -1
	for i := range min(lastConsuming, len(turns)) {
		if turns[i].Kind != schema.TurnToolResults {
			continue
		}
		pubSeq := publicOrdinals[i]
		if pubSeq < 0 {
			continue
		}
		var clonedParts []llm.ContentPart
		for j, p := range turns[i].Message.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || p.ToolResult.IsError || p.ToolResult.Name != "grep" || len(p.ToolResult.ImageData) > 0 {
				continue
			}
			raw, ok := p.ToolResult.Content.(string)
			if !ok || len(raw) <= OneTurnGrepFoldMinBytes {
				continue
			}
			replacement, cold := digest(raw, pubSeq)
			if cold && firstColdDigestRewrite < 0 {
				firstColdDigestRewrite = i
			}
			if out == nil {
				out = slices.Clone(turns)
			}
			if clonedParts == nil {
				clonedParts = slices.Clone(out[i].Message.Content)
			}
			tr := *p.ToolResult
			tr.Content = replacement
			clonedParts[j].ToolResult = &tr
		}
		if clonedParts != nil {
			out[i].Message.Content = clonedParts
			// The folded digest is not the line the seed wrote, so the
			// range (if any) cannot restore this turn.
			out[i].Stored = nil
		}
	}
	if firstColdDigestRewrite >= 0 {
		// A stored Responses anchor predating this rewrite would continue the
		// provider's prefix, which still holds the prior process's expired
		// artifact link; drop anchors after it so the first request replays
		// full history once with the expand_turn digest.
		for i := firstColdDigestRewrite + 1; i < len(out); i++ {
			if out[i].Kind != schema.TurnAssistant {
				continue
			}
			t := out[i]
			t.ResponseID = ""
			t.ResponseIDHash = ""
			out[i] = t
		}
	}
	if out != nil {
		return out
	}
	return turns
}
