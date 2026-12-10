package agent

import (
	"maps"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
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
	jsonShape := tool.SummarizeJSONShape(raw)
	var cachedHints string
	hintsComputed := false
	markerSlack := 320
	for range 4 {
		avail := max(maxBytes-markerSlack, 512)
		headBudget := (avail * 3) / 10
		tailBudget := max(avail-headBudget, 256)
		head, _, tail, _ := shellInlineDigestSlices(raw, headBudget, tailBudget, 1000, 1500)
		if !hintsComputed {
			omitted := tool.OmittedSlice(raw, schema.TruncHeadTail, len(head), len(tail))
			notable := filterAbsentFromEnds(tool.ExtractNotableMiddleLines(omitted, 8, 2048), string(head), string(tail))
			cachedHints = tool.FormatTruncationHints(jsonShape, notable, max(maxBytes/4, 256))
			hintsComputed = true
		}
		digest := assembleOutputDigestWithRef(head, tail, effTotal, dropped, transcriptRef)
		assembled := digest
		if _, tailPart, ok := splitDigestAt(digest, len(head), false); ok && cachedHints != "" {
			assembled = digest[:len(digest)-len(tailPart)] + cachedHints + tailPart
		}
		if len(assembled) <= maxBytes {
			return assembled
		}
		markerSlack += (len(assembled) - maxBytes) + 64
	}
	return runetrim.Cut(raw, maxBytes)
}

func filterAbsentFromEnds(notable []string, headPart, tailPart string) []string {
	if len(notable) == 0 {
		return nil
	}
	want := make(map[string]struct{}, len(notable))
	for _, l := range notable {
		want[l] = struct{}{}
	}
	for _, part := range []string{headPart, tailPart} {
		for l := range strings.SplitSeq(part, "\n") {
			if len(want) == 0 {
				return nil
			}
			delete(want, strings.TrimSpace(l))
		}
	}
	return slices.DeleteFunc(notable, func(l string) bool { _, keep := want[l]; return !keep })
}

func splitDigestAt(digest string, searchFrom int, requireElisionMarker bool) (headPart, tailPart string, ok bool) {
	base := min(max(searchFrom, 0), len(digest))
	for offset := base; offset < len(digest); {
		rel := strings.Index(digest[offset:], "…[")
		if rel < 0 {
			return "", "", false
		}
		mStart := offset + rel
		marker, tailPart, closed := strings.Cut(digest[mStart:], "]…")
		if !closed {
			return "", "", false
		}
		if !requireElisionMarker || (strings.Contains(marker, "elided") && strings.Contains(marker, "read_transcript(")) {
			return digest[:mStart], strings.TrimPrefix(tailPart, "\n"), true
		}
		offset = mStart + len("…[")
	}
	return "", "", false
}

func enrichFoldDigest(digest, full string, maxChars int) string {
	budget := maxChars - len(digest) - 1
	headPart, tailPart, ok := splitDigestAt(digest, 0, true)
	if !ok || budget <= 0 {
		return digest
	}
	omitted := full
	if strings.HasPrefix(full, headPart) && strings.HasSuffix(full, tailPart) {
		omitted = tool.OmittedSlice(full, schema.TruncHeadTail, len(headPart), len(tailPart))
	}
	notable := filterAbsentFromEnds(tool.ExtractNotableMiddleLines(omitted, 8, 2048), headPart, tailPart)
	if hints := tool.FormatTruncationHints(tool.SummarizeJSONShape(full), notable, budget); hints != "" {
		return digest[:len(digest)-len(tailPart)] + hints + tailPart
	}
	return digest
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

func hasExplicitToolOutputLimitInMap(limits map[string]schema.ToolOutputLimit, toolName string) bool {
	if len(limits) == 0 {
		return false
	}
	lim, ok := limits[toolName]
	return ok && (lim.MaxChars > 0 || lim.MaxLines > 0 || lim.Strategy != "")
}

func (s *Session) hasExplicitToolOutputLimit(toolName string) bool {
	if s == nil {
		return false
	}
	return hasExplicitToolOutputLimitInMap(s.cfg.ToolOutputLimits, toolName)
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
				digest := shellInlineDigestWithinWithRef(raw, int64(len(raw)), 0, 0, shellToolResultDefaultMaxChars, navRef)
				res.EphemeralPostFold = enrichFoldDigest(digest, raw, shellToolResultDefaultMaxChars) + "\n" + footer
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

func previewStarvesThinkingBudget(profile *provider.Profile, req llm.Request, budget llm.TokenBudget) bool {
	if req.UncachedTailMessages <= 0 || !budget.LimitedOutput || req.MaxTokens == nil || *req.MaxTokens > llm.MinimumThinkingBudgetTokens || profile == nil {
		return false
	}
	res := profile.Resolved()
	if res.Protocol != registry.ProtocolAnthropic || req.ReasoningEffort == nil || *req.ReasoningEffort == "" || *req.ReasoningEffort == llm.ReasoningEffortNone {
		return false
	}
	shape := registry.StringValue(res.Caps.ThinkingShape)
	return (shape == "budget" || shape == "budget+effort") && llm.ReasoningBudget(*req.ReasoningEffort) > 0
}

// overlayPendingToolPreviewsMessages returns a cloned message slice with
// unconsumed pending tool-output previews applied and the resulting uncached
// tail count (0 when nothing is overlaid).
func overlayPendingToolPreviewsMessages(messages []llm.Message, turns []schema.Turn, previews map[string]string) ([]llm.Message, int) {
	if len(messages) == 0 || len(turns) == 0 || len(previews) == 0 {
		return messages, 0
	}
	lastConsuming := lastConsumingTurnIndex(turns)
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
			if s, ok := p.ToolResult.Content.(string); ok && s == omittedWebSearchToolOutputText {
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

// tryOverlayPendingToolPreviews attempts to overlay unconsumed one-turn tool
// previews onto a built digest request, billing the preview's incremental cost
// on top of the digest request's full-history estimate so a provider-measured
// baseline with too little headroom declines it. When the preview exceeds the
// route's input/context limits or leaves too little output room for Anthropic
// budget thinking, it declines without clearing pendingToolPreviews so a larger
// fallback route can still evaluate the preview.
func (s *Session) tryOverlayPendingToolPreviews(profile *provider.Profile, route roundRoute, baseReq llm.Request, turns []schema.Turn, previews map[string]string) (llm.Request, llm.TokenBudget, bool) {
	overlaidMsgs, uncachedTail := overlayPendingToolPreviewsMessages(baseReq.Messages, turns, previews)
	if uncachedTail <= 0 {
		return llm.Request{}, llm.TokenBudget{}, false
	}
	cand := baseReq
	cand.Messages = overlaidMsgs
	cand.UncachedTailMessages = uncachedTail
	cand.HistoryMode = llm.HistoryModeFullHistory
	cand.PreviousResponseID = ""
	cand.ConversationID = ""
	cand.Continuation = nil
	cand = route.withInputEstimate(cand)
	if baseReq.FullHistoryInputTokensEstimate > 0 {
		if baseReq.InputTokensEstimate == 0 {
			baseReq = route.withInputEstimate(baseReq)
		}
		previewDelta := max(0, cand.InputTokensEstimate-baseReq.InputTokensEstimate)
		cand.FullHistoryInputTokensEstimate = max(baseReq.FullHistoryInputTokensEstimate+previewDelta, cand.InputTokensEstimate)
	} else {
		cand.FullHistoryInputTokensEstimate = cand.InputTokensEstimate
	}
	admitted, ovBudget, err := route.admit(cand)
	if err != nil || previewStarvesThinkingBudget(profile, admitted, ovBudget) {
		return llm.Request{}, llm.TokenBudget{}, false
	}
	return admitted, ovBudget, true
}

func extractLiveArtifactRef(raw string, store artifactStore) (body, ref string, total int64, ok bool) {
	if store == nil {
		return "", "", 0, false
	}
	idx := strings.LastIndex(raw, "\nFull output: artifact:")
	if idx < 0 {
		return "", "", 0, false
	}
	tail := raw[idx+len("\nFull output: "):]
	if lineEnd := strings.IndexByte(tail, '\n'); lineEnd >= 0 {
		tail = tail[:lineEnd]
	}
	candidate := strings.TrimSpace(tail)
	if !strings.HasPrefix(candidate, "artifact:") {
		return "", "", 0, false
	}
	f, err := store.Open(candidate)
	if err != nil {
		return "", "", 0, false
	}
	size := int64(idx)
	if fi, stErr := f.Stat(); stErr == nil && fi.Size() > size {
		size = fi.Size()
	}
	_ = f.Close()
	return raw[:idx], candidate, size, true
}

// foldTranscriptGrepResults projects consumed >6 KiB grep results in history
// rebuilt from persisted transcript entries onto compact digests, preserving
// live artifact:<id> references when still readable (e.g. fork_context) and
// otherwise using read_transcript(transcript_ref="current", expand_turn=N).
func foldTranscriptGrepResults(
	turns []schema.Turn,
	entries []transcript.Entry,
	superseded map[string]bool,
	repairInsertions []int,
	foldAll bool,
	limits map[string]schema.ToolOutputLimit,
	store artifactStore,
) []schema.Turn {
	if len(turns) == 0 || len(entries) == 0 || hasExplicitToolOutputLimitInMap(limits, "grep") {
		return turns
	}
	lastConsuming := len(turns)
	if !foldAll {
		lastConsuming = lastConsumingTurnIndex(turns)
		if lastConsuming <= 0 {
			return turns
		}
	}
	entryPubSeq := make([]int, len(entries))
	pubCount := 0
	for i := range entries {
		if entries[i].Turn.InPublicTranscript() {
			entryPubSeq[i] = pubCount
			pubCount++
		} else {
			entryPubSeq[i] = -1
		}
	}
	for i := range entries {
		if entries[i].Turn.OriginalOrdinal != nil {
			orig := int(*entries[i].Turn.OriginalOrdinal)
			if orig >= 0 && orig < len(entries) {
				entryPubSeq[i] = entryPubSeq[orig]
			}
		}
	}

	start := retainedFrom(entries)
	preRepair := make([]int, 0, len(entries)-start)
	for i := start; i < len(entries); i++ {
		if entries[i].Turn.Kind.TranscriptOnly() {
			continue
		}
		if len(superseded) > 0 && superseded[entries[i].Turn.AttentionID] {
			continue
		}
		preRepair = append(preRepair, entryPubSeq[i])
	}
	if len(preRepair)+len(repairInsertions) != len(turns) {
		return turns
	}
	turnPubSeq := make([]int, len(turns))
	insPos := 0
	prePos := 0
	for i := range turns {
		if insPos < len(repairInsertions) && repairInsertions[insPos] == i {
			turnPubSeq[i] = -1
			insPos++
			continue
		}
		turnPubSeq[i] = preRepair[prePos]
		prePos++
	}

	var out []schema.Turn
	firstColdDigestRewrite := -1
	for i := range lastConsuming {
		if turns[i].Kind != schema.TurnToolResults {
			continue
		}
		pubSeq := turnPubSeq[i]
		if pubSeq < 0 {
			continue
		}
		var clonedParts []llm.ContentPart
		for j, p := range turns[i].Message.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || p.ToolResult.IsError || p.ToolResult.Name != "grep" || len(p.ToolResult.ImageData) > 0 {
				continue
			}
			raw, ok := p.ToolResult.Content.(string)
			if !ok || len(raw) <= oneTurnGrepFoldMinBytes {
				continue
			}
			var digest string
			if cleanBody, artRef, artSize, live := extractLiveArtifactRef(raw, store); live {
				d := shellInlineDigestWithinWithRef(cleanBody, artSize, 0, 0, shellToolResultDefaultMaxChars, artRef)
				digest = enrichFoldDigest(d, cleanBody, shellToolResultDefaultMaxChars) + "\n" + artifactTranscriptFooter(artRef)
			} else {
				cleanRaw, _, _ := strings.CutLast(raw, "\nFull output: artifact:")
				digest = shellInlineDigestForTranscriptTurn(raw, pubSeq, shellToolResultDefaultMaxChars)
				digest = enrichFoldDigest(digest, cleanRaw, shellToolResultDefaultMaxChars)
				if firstColdDigestRewrite < 0 {
					firstColdDigestRewrite = i
				}
			}
			if out == nil {
				out = slices.Clone(turns)
			}
			if clonedParts == nil {
				clonedParts = slices.Clone(out[i].Message.Content)
			}
			tr := *p.ToolResult
			tr.Content = digest
			clonedParts[j].ToolResult = &tr
		}
		if clonedParts != nil {
			out[i].Message.Content = clonedParts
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
