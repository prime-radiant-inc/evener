package agent

import (
	"maps"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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
// on foreground shell and >6 KiB grep results without mutating res.Output (so
// saved transcripts and direct tool callers retain the exact registry output).
func (s *Session) stageToolOutputFold(call llm.ToolCallData, res *tool.ExecResult, outputRef string) string {
	if s == nil || res == nil || res.IsError || res.Rejected || len(res.ImageData) > 0 {
		return outputRef
	}
	if s.hasExplicitToolOutputLimit(call.Name) {
		res.UncachedTurnOutput = ""
		return outputRef
	}

	if call.Name == "grep" {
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
				res.EphemeralPostFold = shellInlineDigestWithinWithRef(raw, int64(len(raw)), 0, 0, shellToolResultDefaultMaxChars, navRef) + "\n" + footer
				res.UncachedTurnOutput = formatOneTurnPreview(raw, int64(len(raw)), 0, navRef, footer)
			}
		}
	}
	return outputRef
}

// stageLiveToolResultParts builds the live model-history ContentPart slice for
// a tool round (replacing >6 KiB grep outputs with their compact digest in
// s.history while leaving persistedParts untouched) and records up to 48 KiB of
// one-turn previews in s.pendingToolPreviews in natural calls[i] order.
func (s *Session) stageLiveToolResultParts(results []tool.ExecResult, parts []llm.ContentPart) []llm.ContentPart {
	if s == nil || len(parts) == 0 {
		return parts
	}
	var live []llm.ContentPart
	var staged map[string]string
	usedBytes := 0
	for i := range parts {
		p := parts[i]
		if p.Kind != llm.ContentToolResult || p.ToolResult == nil || i >= len(results) {
			continue
		}
		r := results[i]
		if r.IsError {
			continue
		}
		if r.EphemeralPostFold != "" {
			if live == nil {
				live = slices.Clone(parts)
			}
			tr := *p.ToolResult
			tr.Content = r.EphemeralPostFold
			live[i].ToolResult = &tr
		}
		if r.UncachedTurnOutput != "" && p.ToolResult.ToolCallID != "" {
			if usedBytes+len(r.UncachedTurnOutput) <= oneTurnPreviewBatchMaxBytes || usedBytes == 0 {
				if staged == nil {
					staged = make(map[string]string)
				}
				staged[p.ToolResult.ToolCallID] = r.UncachedTurnOutput
				usedBytes += len(r.UncachedTurnOutput)
			}
		}
	}
	if len(staged) > 0 {
		s.mu.Lock()
		if s.pendingToolPreviews == nil {
			s.pendingToolPreviews = staged
		} else {
			maps.Copy(s.pendingToolPreviews, staged)
		}
		s.mu.Unlock()
	}
	if live != nil {
		return live
	}
	return parts
}

func (s *Session) snapshotPendingToolPreviewsLocked() map[string]string {
	if len(s.pendingToolPreviews) == 0 {
		return nil
	}
	return maps.Clone(s.pendingToolPreviews)
}

func (s *Session) clearPendingToolPreviewsLocked() {
	if len(s.pendingToolPreviews) == 0 {
		return
	}
	clear(s.pendingToolPreviews)
	if s.contextMgr != nil {
		s.contextMgr.ClearInputMeasurement()
	}
}

func (s *Session) prunePendingToolPreviewsLocked() {
	if len(s.pendingToolPreviews) == 0 {
		return
	}
	surviving := make(map[string]struct{}, len(s.pendingToolPreviews))
	for i := range s.history {
		t := &s.history[i]
		if t.Kind != schema.TurnToolResults {
			continue
		}
		for _, p := range t.Message.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID != "" {
				if _, tracked := s.pendingToolPreviews[p.ToolResult.ToolCallID]; tracked {
					surviving[p.ToolResult.ToolCallID] = struct{}{}
				}
			}
		}
	}
	for id := range s.pendingToolPreviews {
		if _, ok := surviving[id]; !ok {
			delete(s.pendingToolPreviews, id)
		}
	}
}

func (s *Session) clearPendingToolPreviews() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingToolPreviews) == 0 {
		return false
	}
	s.clearPendingToolPreviewsLocked()
	return true
}

func previewNeedsDigestRetry(profile *provider.Profile, req llm.Request, budget llm.TokenBudget, admitErr error) bool {
	if req.UncachedTailMessages <= 0 {
		return false
	}
	if admitErr != nil {
		return isLocalContextCompactionError(admitErr)
	}
	if !budget.LimitedOutput || req.MaxTokens == nil || *req.MaxTokens > llm.MinimumThinkingBudgetTokens || profile == nil {
		return false
	}
	res := profile.Resolved()
	if res.Protocol != registry.ProtocolAnthropic || req.ReasoningEffort == nil || *req.ReasoningEffort == "" || *req.ReasoningEffort == llm.ReasoningEffortNone {
		return false
	}
	shape := registry.StringValue(res.Caps.ThinkingShape)
	return (shape == "budget" || shape == "budget+effort") && llm.ReasoningBudget(*req.ReasoningEffort) > 0
}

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
