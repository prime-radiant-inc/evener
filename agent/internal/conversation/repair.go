package conversation

import (
	"fmt"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/invariant"
	"primeradiant.com/evener/llm"
)

// RepairOrphanedToolResults returns the corrected history, the number of
// missing tool results, and the positions of the synthetic turns in ascending
// post-repair coordinates. It borrows the original slice only if unchanged.
func RepairOrphanedToolResults(history []schema.Turn) ([]schema.Turn, int, []int) {
	if len(history) == 0 {
		return history, 0, nil
	}

	var out []schema.Turn
	copiedThrough := 0
	var pending []llm.ToolCallData
	repairs := 0
	var insertedAt []int

	flushPending := func(at int) {
		if len(pending) == 0 {
			return
		}
		// An already-valid history needs no copy. On repair, copy each
		// untouched span once into a new slice, never into the source history.
		if out == nil {
			out = make([]schema.Turn, 0, len(history)+1)
		}
		out = append(out, history[copiedThrough:at]...)
		copiedThrough = at
		insertedAt = append(insertedAt, len(out))
		out = append(out, SyntheticToolResultsTurn(pending))
		repairs += len(pending)
		pending = nil
	}

	removePending := func(callID string) {
		if callID == "" || len(pending) == 0 {
			return
		}
		dst := pending[:0]
		for _, call := range pending {
			if call.ID != callID {
				dst = append(dst, call)
			}
		}
		pending = dst
	}

	for i, turn := range history {
		switch turn.Kind {
		case schema.TurnAssistant:
			flushPending(i)
			pending = AssistantToolCalls(turn.Message)
		case schema.TurnTool, schema.TurnToolResults:
			for _, part := range turn.Message.Content {
				if part.Kind == llm.ContentToolResult && part.ToolResult != nil {
					removePending(part.ToolResult.ToolCallID)
				}
			}
		default:
			if !KeepsToolRoundOpen(turn.Kind) {
				flushPending(i)
			}
		}
	}
	flushPending(len(history))

	if repairs == 0 {
		return history, 0, nil
	}
	out = append(out, history[copiedThrough:]...)
	// Repair must produce well-formed history: every assistant tool call now has a
	// matching tool result, so a second pass finds nothing left to repair. If this
	// trips, the synthetic-result insertion missed a call and a downstream provider
	// would reject the transcript. The re-scan is a full pass, so it is gated out of
	// production builds.
	if invariant.Enabled {
		_, again, _ := RepairOrphanedToolResults(out)
		invariant.Hold(again == 0, "repairOrphanedToolResults left %d orphaned tool call(s) after repair", again)
	}
	return out, repairs, insertedAt
}

// KeepsToolRoundOpen reports whether a turn of this kind can stand between a
// tool call and its result in history.
func KeepsToolRoundOpen(kind schema.TurnKind) bool {
	switch kind {
	case schema.TurnHookCompleted, schema.TurnAttentionResolution, schema.TurnSteering:
		// Presentational markers and client steering can legally be recorded
		// while a tool is still running. Preserve their chronological order
		// without treating the pending call as interrupted. replay.Expand
		// keeps model-visible steering after the matching result on the wire.
		return true
	default:
		// Never model history; resume keeps these out. One that got here
		// keeps its place and interrupts no tool round.
		return kind.TranscriptOnly()
	}
}

func SyntheticToolResultsTurn(calls []llm.ToolCallData) schema.Turn {
	parts := make([]llm.ContentPart, 0, len(calls))
	for _, call := range calls {
		content := fmt.Sprintf(
			"Tool result unavailable: Evener was interrupted before recording output for tool call %s (%s). The tool was not rerun during recovery; do not assume it ran successfully. Inspect current state before continuing.",
			call.ID,
			call.Name,
		)
		parts = append(parts, llm.ContentPart{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: call.ID,
				Name:       call.Name,
				Content:    content,
				IsError:    true,
			},
		})
	}
	return schema.Turn{
		Kind:      schema.TurnToolResults,
		Message:   llm.Message{Role: llm.RoleTool, Content: parts},
		Timestamp: time.Now().UTC(),
	}
}
