package replay

import (
	"slices"

	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// OverlayPendingToolPreviewsMessages returns a cloned message slice with
// unconsumed pending tool-output previews applied and the resulting uncached
// tail count (0 when nothing is overlaid).
func OverlayPendingToolPreviewsMessages(messages []llm.Message, turns []schema.Turn, previews map[string]string) ([]llm.Message, int) {
	if len(messages) == 0 || len(turns) == 0 || len(previews) == 0 {
		return messages, 0
	}
	lastConsuming := contextmgr.LastConsumingTurnIndex(turns)
	eligible := make(map[string]string, len(previews))
	for i := lastConsuming + 1; i < len(turns); i++ {
		t := turns[i]
		if t.Kind != schema.TurnToolResults {
			continue
		}
		for _, p := range t.Message.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || p.ToolResult.IsError || len(p.ToolResult.ImageData) > 0 || p.ToolResult.Name == "web_search" {
				continue
			}
			if preview, ok := previews[p.ToolResult.ToolCallID]; ok && preview != "" {
				eligible[p.ToolResult.ToolCallID] = preview
			}
		}
	}
	if len(eligible) == 0 {
		return messages, 0
	}

	type partLoc struct{ msgIdx, partIdx int }
	targets := make(map[string]partLoc, len(eligible))
	for mi := range messages {
		if messages[mi].Role != llm.RoleTool {
			continue
		}
		for pi, p := range messages[mi].Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) > 0 {
				continue
			}
			if s, ok := p.ToolResult.Content.(string); ok && s == OmittedWebSearchToolOutputText {
				continue
			}
			if _, ok := eligible[p.ToolResult.ToolCallID]; ok {
				targets[p.ToolResult.ToolCallID] = partLoc{msgIdx: mi, partIdx: pi}
			}
		}
	}
	if len(targets) == 0 {
		return messages, 0
	}

	out := slices.Clone(messages)
	clonedMsg := make(map[int]bool, len(targets))
	firstUncachedIdx := len(out)
	for callID, loc := range targets {
		if !clonedMsg[loc.msgIdx] {
			m := out[loc.msgIdx]
			m.Content = slices.Clone(m.Content)
			out[loc.msgIdx] = m
			clonedMsg[loc.msgIdx] = true
		}
		tr := *out[loc.msgIdx].Content[loc.partIdx].ToolResult
		tr.Content = eligible[callID]
		out[loc.msgIdx].Content[loc.partIdx].ToolResult = &tr
		if loc.msgIdx < firstUncachedIdx {
			firstUncachedIdx = loc.msgIdx
		}
	}
	return out, len(out) - firstUncachedIdx
}
