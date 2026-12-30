// Package replay projects captured conversation history into the messages a
// model request sends: it decides which captured turns, thinking blocks,
// tool results, media and steering text survive for a given provider protocol,
// while the session keeps owning capture and storage.
package replay

import (
	"slices"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Expand flattens conversation turns into the per-message slice sent to
// the model: steering/checkpoint/summary turns pass through as-is, aggregated
// tool-result turns are expanded into individual tool-result messages, and
// TurnModelSwitch markers are dropped (presentational only, never sent).
// Steering recorded while a tool is running remains chronological in semantic
// history, but is deferred here until all results for that assistant turn have
// been projected. Providers require tool results to immediately follow the
// assistant message that requested them.
// scope enforces the N4 cross-model replay-provenance rules: after a switch,
// thinking and web_search blocks a target cannot accept are stripped from the
// outgoing request while staying untouched in the stored transcript.
func Expand(historyTurns []schema.Turn, scope Scope) []llm.Message {
	history := make([]llm.Message, 0, len(historyTurns))
	pendingToolCalls := map[string]struct{}{}
	var omittedWebSearchCallIDs map[string]struct{}
	var deferredSteering []llm.Message

	flushDeferredSteering := func() {
		history = append(history, deferredSteering...)
		deferredSteering = nil
	}
	startToolRound := func(message llm.Message) {
		clear(pendingToolCalls)
		for _, call := range conversation.AssistantToolCalls(message) {
			pendingToolCalls[call.ID] = struct{}{}
		}
	}
	resolveToolResults := func(message llm.Message) {
		for _, part := range message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil {
				delete(pendingToolCalls, part.ToolResult.ToolCallID)
			}
		}
		if len(pendingToolCalls) == 0 {
			flushDeferredSteering()
		}
	}
	endToolRound := func() {
		flushDeferredSteering()
		clear(pendingToolCalls)
	}

	for i, t := range historyTurns {
		if t.Kind.TranscriptOnly() {
			// Never sent to the model, and interrupts no tool round.
			continue
		}
		inFlightTurn := scope.Active() && i >= scope.Boundaries.InFlight
		if t.Kind == schema.TurnNotesContext && !scope.NotesSelfEchoFiltered && IsNotesSelfEchoTurn(historyTurns, i) {
			continue
		}
		if t.Kind.HarnessContext() {
			// Turn-boundary context only ever lands at a turn boundary, so no
			// mid-tool-round deferral: pass the message straight through.
			history = append(history, t.Message)
			continue
		}
		switch t.Kind {
		case schema.TurnSteering:
			if len(pendingToolCalls) > 0 {
				deferredSteering = append(deferredSteering, scope.ProjectTurnMessage(t, inFlightTurn))
			} else {
				history = append(history, scope.ProjectTurnMessage(t, inFlightTurn))
			}
		case schema.TurnToolResults:
			// Expand aggregated tool results into individual messages.
			for _, p := range t.Message.Content {
				if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
					tr := *p.ToolResult
					_, pairedWebSearch := omittedWebSearchCallIDs[tr.ToolCallID]
					if scope.OmitsLegacyWebSearchTool(inFlightTurn) && (tr.Name == "web_search" || pairedWebSearch) {
						tr.Content = OmittedWebSearchToolOutputText
					}
					droppedDocument := len(tr.ImageData) > 0 && scope.DropsToolResult != nil && scope.DropsToolResult(p.ToolResult)
					evictedImage := len(tr.ImageData) > 0 && scope.EvictsToolResultImage != nil && scope.EvictsToolResultImage(p.ToolResult)
					if len(tr.ImageData) > 0 && (droppedDocument || evictedImage || scope.DropsMedia(tr.ImageMediaType)) {
						// The target cannot see this payload (or the provider
						// rejected its document bytes / Evener evicted older
						// images to fit a per-request image cap), so the bytes
						// are dropped rather than sent and rejected (#4217,
						// #4465, #8569). The text form of the result stays; a
						// switch that orphans earlier images says so in its
						// persisted marker.
						tr.ImageData, tr.ImageMediaType = nil, ""
					}
					if droppedDocument && scope.AnnotateDroppedToolResult {
						annotateSuppressedToolResult(&tr)
					}
					history = append(history, llm.Message{
						Role:       llm.RoleTool,
						ToolCallID: tr.ToolCallID,
						Content:    []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &tr}},
					})
				}
			}
			resolveToolResults(t.Message)
		case schema.TurnTool:
			msg := scope.StripToolResultMedia(scope.ProjectToolResultMedia(scope.ProjectTurnMessage(t, inFlightTurn)))
			if scope.OmitsLegacyWebSearchTool(inFlightTurn) && len(omittedWebSearchCallIDs) > 0 {
				var cloned []llm.ContentPart
				for idx, p := range msg.Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
						if _, paired := omittedWebSearchCallIDs[p.ToolResult.ToolCallID]; paired {
							if cloned == nil {
								cloned = slices.Clone(msg.Content)
								msg.Content = cloned
							}
							tr := *p.ToolResult
							tr.Content = OmittedWebSearchToolOutputText
							cloned[idx].ToolResult = &tr
						}
					}
				}
			}
			history = append(history, msg)
			resolveToolResults(t.Message)
		case schema.TurnAssistant:
			endToolRound()
			if scope.OmitsLegacyWebSearchTool(inFlightTurn) {
				for _, p := range t.Message.Content {
					if p.Kind == llm.ContentToolCall && p.ToolCall != nil && p.ToolCall.Name == "web_search" && p.ToolCall.ID != "" {
						if omittedWebSearchCallIDs == nil {
							omittedWebSearchCallIDs = map[string]struct{}{}
						}
						omittedWebSearchCallIDs[p.ToolCall.ID] = struct{}{}
					}
				}
			}
			message := scope.ProjectTurnMessage(t, inFlightTurn)
			history = append(history, message)
			startToolRound(message)
		case schema.TurnCheckpoint, schema.TurnSummary:
			// Compaction turns carry user-role messages; include as-is.
			endToolRound()
			history = append(history, scope.ProjectTurnMessage(t, inFlightTurn))
		case schema.TurnHookCompleted, schema.TurnAttentionResolution:
			// Presentational telemetry and attention resolution can appear inside
			// a tool round without interrupting it.
		case schema.TurnModelSwitch, schema.TurnFailure:
			// Persisted switch/failure markers are presentational only and are
			// never sent to the model.
			endToolRound()
		default:
			endToolRound()
			history = append(history, scope.ProjectTurnMessage(t, inFlightTurn))
		}
	}
	flushDeferredSteering()
	return history
}
