package agent

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

const (
	oneTurnPreviewItemMaxBytes  = 32 << 10
	oneTurnPreviewBatchMaxBytes = 48 << 10
	oneTurnGrepFoldMinBytes     = 6 * 1024
)

func boundOneTurnPreview(raw string, total, dropped int64, transcriptRef string, maxBytes int) string {
	if len(raw) <= maxBytes {
		return raw
	}
	headBudget := (maxBytes * 3) / 10
	tailBudget := max(maxBytes-headBudget-240, 256)
	head, _, tail, _ := shellInlineDigestSlices(raw, headBudget, tailBudget, 1000, 1500)
	effTotal := max(total, int64(len(raw)))
	return assembleOutputDigestWithRef(head, tail, effTotal, dropped, transcriptRef)
}

func formatShellOneTurnPreview(raw string, total, dropped int64, transcriptRef, footer string) string {
	budget := max(oneTurnPreviewItemMaxBytes-len(footer)-4, 1024)
	body := strings.TrimRight(boundOneTurnPreview(raw, total, dropped, transcriptRef, budget), "\n")
	if footer != "" {
		return body + "\n" + footer
	}
	return body
}

// stageToolOutputFold prepares a bounded one-turn uncached full-output preview
// on foreground shell and >6 KiB grep results (paired with their compact ~1 KiB
// post-fold digest and concrete read_transcript handle), and auto-discloses the
// deferred read_transcript schema once on the first navigable handle.
func (s *Session) stageToolOutputFold(call llm.ToolCallData, res *tool.ExecResult, outputRef string) string {
	if s == nil || res == nil || res.IsError || res.Rejected || len(res.ImageData) > 0 {
		return outputRef
	}

	navRef := outputRef
	switch call.Name {
	case "shell":
		if res.UncachedTurnOutput != "" {
			postFold := res.Output
			res.Output = res.UncachedTurnOutput
			res.EphemeralPostFold = postFold
			if navRef == "" && len(res.ToolState) > 0 {
				var st shellToolResult
				if json.Unmarshal(res.ToolState, &st) == nil && st.JobID != "" {
					navRef = "job:" + st.JobID
				}
			}
		}

	case "grep":
		raw := res.RecoverableOutput
		if raw == "" {
			raw = res.Output
		}
		if len(raw) > oneTurnGrepFoldMinBytes {
			if navRef == "" {
				if minted, err := s.putArtifact(raw); err == nil {
					navRef = minted
					outputRef = minted
				}
			}
			if navRef != "" {
				refFooter := fmt.Sprintf("\nFull output: %s\nRead with: read_transcript(transcript_ref=%q)", navRef, navRef)
				postFold := shellInlineDigestWithinWithRef(raw, int64(len(raw)), 0, 0, shellToolResultDefaultMaxChars, navRef) + refFooter
				budget := max(oneTurnPreviewItemMaxBytes-len(refFooter)-4, 1024)
				turnK := strings.TrimRight(boundOneTurnPreview(raw, int64(len(raw)), 0, navRef, budget), "\n") + refFooter
				res.Output = turnK
				res.EphemeralPostFold = postFold
			}
		}
	}

	if navRef == "" && call.Name == "shell" && len(res.ToolState) > 0 {
		var st shellToolResult
		if json.Unmarshal(res.ToolState, &st) == nil && st.JobID != "" {
			navRef = "job:" + st.JobID
		}
	}

	if navRef != "" && s.isDeferredTool("read_transcript") {
		if schemaNotice := s.discloseDeferredToolsNotification("", []string{"read_transcript"}); schemaNotice != "" {
			res.Output += "\n" + schemaNotice
			if res.EphemeralPostFold != "" {
				res.EphemeralPostFold += "\n" + schemaNotice
			}
		}
	}
	return outputRef
}

// finalizeToolOutputFolds enforces the 48 KiB per-round preview cap in natural
// calls[i] order, falling back immediately to the compact post-fold digest for
// overflow items while keeping 1:1 positional alignment with calls.
func finalizeToolOutputFolds(results []tool.ExecResult, parts []llm.ContentPart) {
	usedBytes := 0
	for i := range parts {
		p := &parts[i]
		if p.Kind != llm.ContentToolResult || p.ToolResult == nil || i >= len(results) {
			continue
		}
		r := &results[i]
		if r.IsError || r.EphemeralPostFold == "" {
			continue
		}
		contentStr, _ := p.ToolResult.Content.(string)
		if usedBytes+len(contentStr) > oneTurnPreviewBatchMaxBytes && usedBytes > 0 {
			p.ToolResult.Content = r.EphemeralPostFold
			r.Output = r.EphemeralPostFold
			continue
		}
		usedBytes += len(contentStr)
		p.ToolResult.PostFold = r.EphemeralPostFold
	}
}

// foldConsumedToolOutputsLocked folds pending ToolResult.PostFold entries in
// s.history in place once a non-pause_turn assistant response has consumed them.
// Caller holds s.mu.
func (s *Session) foldConsumedToolOutputsLocked() {
	foldedAny := false
	for i := range s.history {
		t := &s.history[i]
		if t.Kind != schema.TurnToolResults && t.Kind != schema.TurnTool {
			continue
		}
		var cloned []llm.ContentPart
		for idx, p := range t.Message.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.PostFold != "" {
				if cloned == nil {
					cloned = slices.Clone(t.Message.Content)
				}
				tr := *p.ToolResult
				tr.Content = tr.PostFold
				tr.PostFold = ""
				cloned[idx].ToolResult = &tr
				foldedAny = true
			}
		}
		if cloned != nil {
			t.Message.Content = cloned
		}
	}
	if foldedAny && s.contextMgr != nil {
		s.contextMgr.ClearInputMeasurement()
	}
}

// hasConsumingAssistantAfter reports whether a non-empty assistant turn or an
// accepted communicate turn already landed after historyTurns[idx].
func hasConsumingAssistantAfter(turns []schema.Turn, idx int) bool {
	for j := idx + 1; j < len(turns); j++ {
		if turns[j].Kind == schema.TurnCommunicate {
			return true
		}
		if turns[j].Kind == schema.TurnAssistant {
			for _, p := range turns[j].Message.Content {
				if (p.Kind == llm.ContentToolCall && p.ToolCall != nil) ||
					(p.Kind == llm.ContentText && strings.TrimSpace(p.Text) != "") {
					return true
				}
			}
		}
	}
	return false
}
