package agent

import (
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/runetrim"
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
	effTotal := max(total, int64(len(raw)))
	// Reserve generous space for the rendered elision marker, and shrink the tail
	// slice if a long job/artifact ref pushes the assembled preview past maxBytes.
	markerSlack := 320
	for range 3 {
		avail := max(maxBytes-markerSlack, 512)
		headBudget := (avail * 3) / 10
		tailBudget := max(avail-headBudget, 256)
		head, _, tail, _ := shellInlineDigestSlices(raw, headBudget, tailBudget, 1000, 1500)
		assembled := assembleOutputDigestWithRef(head, tail, effTotal, dropped, transcriptRef)
		if len(assembled) <= maxBytes {
			return assembled
		}
		markerSlack += (len(assembled) - maxBytes) + 64
	}
	return runetrim.Cut(raw, maxBytes)
}

func formatOneTurnPreview(raw string, total, dropped int64, transcriptRef, footer string) string {
	footerBytes := 0
	if footer != "" {
		footerBytes = len(footer) + 1
	}
	budget := max(oneTurnPreviewItemMaxBytes-footerBytes, 512)
	body := strings.TrimRight(boundOneTurnPreview(raw, total, dropped, transcriptRef, budget), "\n")
	if footer != "" {
		out := body + "\n" + footer
		if len(out) <= oneTurnPreviewItemMaxBytes {
			return out
		}
		trimBudget := max(oneTurnPreviewItemMaxBytes-footerBytes, 0)
		return strings.TrimRight(runetrim.Cut(body, trimBudget), "\n") + "\n" + footer
	}
	return body
}

func (s *Session) hasExplicitToolOutputLimit(toolName string) bool {
	if s == nil || len(s.cfg.ToolOutputLimits) == 0 {
		return false
	}
	lim, ok := s.cfg.ToolOutputLimits[toolName]
	return ok && (lim.MaxChars > 0 || lim.MaxLines > 0)
}

// stageToolOutputFold prepares a bounded one-turn uncached full-output preview
// on foreground shell and >6 KiB grep results (paired with their compact ~1 KiB
// post-fold digest and concrete read_transcript handle). Post-round steering
// owns deferred read_transcript schema disclosure.
func (s *Session) stageToolOutputFold(call llm.ToolCallData, res *tool.ExecResult, outputRef string) string {
	if s == nil || res == nil || res.IsError || res.Rejected || len(res.ImageData) > 0 {
		return outputRef
	}
	if s.hasExplicitToolOutputLimit(call.Name) {
		return outputRef
	}

	switch call.Name {
	case "shell":
		if res.UncachedTurnOutput != "" {
			postFold := res.Output
			res.Output = res.UncachedTurnOutput
			res.EphemeralPostFold = postFold
		}

	case "grep":
		raw := res.RecoverableOutput
		if raw == "" {
			raw = res.Output
		}
		if len(raw) > oneTurnGrepFoldMinBytes {
			navRef := outputRef
			if navRef == "" {
				if minted, err := s.putArtifact(raw); err == nil {
					navRef = minted
					outputRef = minted
				}
			}
			if navRef != "" {
				var interventionSuffix string
				if res.RecoverableOutput != "" && strings.HasPrefix(res.FullOutput, res.RecoverableOutput) && len(res.FullOutput) > len(res.RecoverableOutput) {
					interventionSuffix = res.FullOutput[len(res.RecoverableOutput):]
				}
				footer := artifactTranscriptFooter(navRef) + interventionSuffix
				postFold := shellInlineDigestWithinWithRef(raw, int64(len(raw)), 0, 0, shellToolResultDefaultMaxChars, navRef) + "\n" + footer
				res.Output = formatOneTurnPreview(raw, int64(len(raw)), 0, navRef, footer)
				res.EphemeralPostFold = postFold
			}
		}
	}
	if res.EphemeralPostFold != "" {
		s.mu.Lock()
		s.hasPendingToolOutputFold = true
		s.mu.Unlock()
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
			continue
		}
		usedBytes += len(contentStr)
		p.ToolResult.PostFold = r.EphemeralPostFold
	}
}

// foldConsumedToolOutputsLocked folds pending ToolResult.PostFold entries in
// s.history in place once a consuming assistant response has landed, bumping
// historyRevision and clearing contextMgr's input measurement when bytes shrink.
// Caller holds s.mu.
func (s *Session) foldConsumedToolOutputsLocked() {
	if !s.hasPendingToolOutputFold {
		return
	}
	s.hasPendingToolOutputFold = false
	foldedAny := false
	for i := range slices.Backward(s.history) {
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
	if foldedAny {
		s.bumpHistoryRevisionLocked()
		if s.contextMgr != nil {
			s.contextMgr.ClearInputMeasurement()
		}
	}
}

func (s *Session) foldAllPendingToolOutputs() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prevRev := s.historyRevision
	s.hasPendingToolOutputFold = true
	s.foldConsumedToolOutputsLocked()
	return s.historyRevision != prevRev
}

func foldConsumedTurnsInSlice(turns []schema.Turn) {
	lastConsuming := lastConsumingTurnIndex(turns)
	if lastConsuming < 0 {
		return
	}
	for i := range lastConsuming {
		t := &turns[i]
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
			}
		}
		if cloned != nil {
			t.Message.Content = cloned
		}
	}
}

// isConsumingHistoryTurn reports whether t settled a model turn that consumed
// any preceding one-turn tool-output previews (excluding pause_turn and
// unaccepted/interrupted bare-text drafts).
func isConsumingHistoryTurn(t schema.Turn) bool {
	if t.Kind == schema.TurnCommunicate {
		return true
	}
	if t.Kind != schema.TurnAssistant || t.ResponseFinishReason == llm.FinishReasonPauseTurn {
		return false
	}
	if t.AcceptedReply || t.QuietYield {
		return true
	}
	return len(assistantToolCalls(t.Message)) > 0
}

func lastConsumingTurnIndex(turns []schema.Turn) int {
	for i, t := range slices.Backward(turns) {
		if isConsumingHistoryTurn(t) {
			return i
		}
	}
	return -1
}
