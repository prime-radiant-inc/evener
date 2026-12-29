package transcriptview

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/turnwindow"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func renderTranscript(header transcript.Header, entries []transcript.Entry, rangeSpec string, opt renderOpts) (string, readMeta) {
	if opt.callNames == nil {
		opt.callNames = collectToolCallNames(entries)
	}
	total := len(entries)
	start, end := parseRange(rangeSpec, total)
	opt.evidence = nil // Budget probes do not contribute retained evidence.
	var anyTruncated bool
	opt.anyTruncated = &anyTruncated

	renderedStart, renderedEnd := start, end
	frontAnchored := isFrontAnchored(rangeSpec)
	if frontAnchored {
		renderedEnd = budgetedEnd(header, entries, start, end, opt)
	} else {
		renderedStart = budgetedStart(header, entries, start, end, opt)
	}

	var evidence transcriptEvidence
	opt.evidence = &evidence
	var content string
	switch {
	case renderedEnd < renderedStart:
		content = renderMarkdown(header, nil, renderedStart, opt)
	case frontAnchored:
		content = renderRangeWithTailMarker(header, entries, renderedStart, renderedEnd, end, opt)
	default:
		content = renderRangeWithMarker(header, entries, renderedStart, renderedEnd, opt)
	}

	content += renderOutOfRangePin(entries, renderedStart, renderedEnd, opt)
	originalSize := len(content)
	truncated, content := applyHardCap(content)
	completeEvidence := true
	if truncated {
		completeEvidence = evidence.retain(len(content)-len(hardCapNote), originalSize, originalSize, len(content))
	}

	rendered := 0
	firstShown, lastShown := 0, -1
	if renderedEnd >= renderedStart {
		rendered = renderedEnd - renderedStart + 1
		firstShown, lastShown = renderedStart, renderedEnd
	}
	elided := total - rendered
	meta := readMeta{
		TurnsTotal:    total,
		TurnsRendered: rendered,
		Range:         normalizeRange(rangeSpec),
		ElidedTurns:   elided,
		Truncated:     truncated || rendered < total || anyTruncated,
		FirstRendered: firstShown,
		LastRendered:  lastShown,
		Evidence:      evidence,
	}
	var document strings.Builder
	writeDocumentHeader(&document, header, opt)
	userBytes := document.Len()
	for seq := start; seq <= end; seq++ {
		if entries[seq].Turn.Kind != schema.TurnUserInput {
			continue
		}
		if !completeEvidence || !meta.Evidence.hasCompleteUser(seq) {
			return renderUserPrioritizedRange(header, entries, start, end, rangeSpec, opt)
		}
		var evidence strings.Builder
		writeEntry(&evidence, seq, entries[seq], "", nil, renderOpts{})
		userBytes += evidence.Len()
		if userBytes > ConvBudgetChars {
			return renderUserPrioritizedRange(header, entries, start, end, rangeSpec, opt)
		}
	}
	if opt.fullResultFor == nil && len(content) > ConvBudgetChars {
		return renderUserPrioritizedRange(header, entries, start, end, rangeSpec, opt)
	}
	if renderedStart > start || renderedEnd < end {
		for seq := start; seq <= end; seq++ {
			if seq >= renderedStart && seq <= renderedEnd {
				continue
			}
			if entries[seq].Turn.Kind == schema.TurnAssistant {
				for _, rs := range inRangePairedResults(entries, seq, start, end) {
					if rs >= renderedStart && rs <= renderedEnd {
						return renderUserPrioritizedRange(header, entries, start, end, rangeSpec, opt)
					}
				}
			}
			if entries[seq].Turn.Kind == schema.TurnToolResults {
				for _, id := range toolResultCallIDs(entries[seq].Turn) {
					if as, found := callOwnerSeq(entries, id); found && as >= start && as <= end && as >= renderedStart && as <= renderedEnd {
						return renderUserPrioritizedRange(header, entries, start, end, rangeSpec, opt)
					}
				}
			}
		}
	}
	return content, meta
}

const userRangeTooLarge = "requested range could not be delivered with complete user evidence and exact omission addresses within the output limit, use a narrower range"

// renderUserPrioritizedRange reserves complete user turns before considering
// non-user entries. Unlike anchor-only trimming, an oversized candidate does not
// stop selection of smaller turns farther into the requested range.
func renderUserPrioritizedRange(header transcript.Header, entries []transcript.Entry, start, end int, rangeSpec string, opt renderOpts) (string, readMeta) {
	selected := make([]bool, len(entries))
	if opt.proseBudget == nil {
		opt.proseBudget = make(map[int]int)
	}
	if opt.entryBudget == nil {
		opt.entryBudget = make(map[int]int)
	}

	content, evidence := renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
	priority := rangePriority(start, end, rangeSpec)
	meta := readMeta{TurnsTotal: len(entries), Range: normalizeRange(rangeSpec), LastRendered: -1, SelectedTurns: []int{}}
	if len(content) > ConvBudgetChars {
		meta.ElidedTurns = len(entries)
		meta.Truncated = true
		meta.RangeError = userRangeTooLarge
		return "", meta
	}
	// Pass 1: complete user turns.
	for _, seq := range priority {
		if selected[seq] || entries[seq].Turn.Kind != schema.TurnUserInput {
			continue
		}
		selected[seq] = true
		candidate, candidateEvidence := renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
		if len(candidate) <= ConvBudgetChars {
			content, evidence = candidate, candidateEvidence
		} else {
			selected[seq] = false
		}
	}

	// Pass 2: non-user turns.
	for _, seq := range priority {
		if selected[seq] || entries[seq].Turn.Kind == schema.TurnUserInput {
			continue
		}

		if entries[seq].Turn.Kind == schema.TurnToolResults {
			if _, hasAssistant := inRangeOwningAssistant(entries, seq, start, end); hasAssistant {
				// Paired with an in-range assistant turn; selected/omitted together with it.
				continue
			}
			// Orphan tool result: evaluate on its own.
			selected[seq] = true
			delete(opt.entryBudget, seq)
			candidate, candidateEvidence := renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
			if len(candidate) <= ConvBudgetChars {
				content, evidence = candidate, candidateEvidence
				continue
			}
			avail := ConvBudgetChars - len(content)
			if avail > 300 {
				opt.entryBudget[seq] = avail
				candidate, candidateEvidence = renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
				for opt.entryBudget[seq] > 100 && len(candidate) > ConvBudgetChars {
					overshoot := len(candidate) - ConvBudgetChars
					opt.entryBudget[seq] -= max(1, overshoot)
					candidate, candidateEvidence = renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
				}
				if len(candidate) <= ConvBudgetChars {
					content, evidence = candidate, candidateEvidence
					continue
				}
			}
			selected[seq] = false
			delete(opt.entryBudget, seq)
			continue
		}

		if entries[seq].Turn.Kind == schema.TurnAssistant {
			var turnBody strings.Builder
			writeTextContent(&turnBody, entries[seq].Turn)
			if turnBody.Len() > HardCapChars {
				selected[seq] = false
				delete(opt.proseBudget, seq)
				delete(opt.entryBudget, seq)
				continue
			}
			pairedResults := inRangePairedResults(entries, seq, start, end)
			var newlySelected []int
			for _, rs := range pairedResults {
				if !selected[rs] {
					selected[rs] = true
					newlySelected = append(newlySelected, rs)
				}
			}
			selected[seq] = true
			delete(opt.proseBudget, seq)
			delete(opt.entryBudget, seq)

			// Try whole (untruncated) first.
			candidate, candidateEvidence := renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
			if len(candidate) <= ConvBudgetChars {
				content, evidence = candidate, candidateEvidence
				continue
			}

			// Try inline truncation of prose.
			opt.proseBudget[seq] = 0
			candMin, _ := renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
			if len(candMin) <= ConvBudgetChars {
				extraBytes := ConvBudgetChars - len(candMin)
				hint := fmt.Sprintf("read_transcript(transcript_ref, expand_turn=%d)", seq)
				markerLen := len(fmt.Sprintf("\n\n_… 0 characters elided from this oversized turn; %s …_\n\n", hint))
				opt.proseBudget[seq] = markerLen + extraBytes

				candidate, candidateEvidence = renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
				for opt.proseBudget[seq] > 0 && len(candidate) > ConvBudgetChars {
					overshoot := len(candidate) - ConvBudgetChars
					opt.proseBudget[seq] -= max(1, overshoot)
					if opt.proseBudget[seq] < 0 {
						opt.proseBudget[seq] = 0
					}
					candidate, candidateEvidence = renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
				}

				if len(candidate) <= ConvBudgetChars {
					content, evidence = candidate, candidateEvidence
					continue
				}
			}

			// If proseBudget == 0 still exceeds ConvBudgetChars (Probe 1: tool cards/results exceed budget):
			avail := ConvBudgetChars - len(content)
			if avail > 300 {
				opt.proseBudget[seq] = 0
				opt.entryBudget[seq] = avail
				candidate, candidateEvidence = renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
				for opt.entryBudget[seq] > 100 && len(candidate) > ConvBudgetChars {
					overshoot := len(candidate) - ConvBudgetChars
					opt.entryBudget[seq] -= max(1, overshoot)
					candidate, candidateEvidence = renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
				}
				if len(candidate) <= ConvBudgetChars {
					content, evidence = candidate, candidateEvidence
					continue
				}
			}

			// Could not fit: rollback seq and ONLY newlySelected!
			selected[seq] = false
			for _, rs := range newlySelected {
				selected[rs] = false
			}
			delete(opt.proseBudget, seq)
			delete(opt.entryBudget, seq)
			continue
		}

		selected[seq] = true
		candidate, candidateEvidence := renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
		if len(candidate) <= ConvBudgetChars {
			content, evidence = candidate, candidateEvidence
		} else {
			selected[seq] = false
		}
	}
	meta.Evidence = evidence
	// Preserve useful head/tail context for individually oversized users without
	// claiming that a partial preview is a rendered turn. Exact addresses above
	// remain authoritative, and complete users always get the budget first.
	for _, seq := range priority {
		if selected[seq] || entries[seq].Turn.Kind != schema.TurnUserInput {
			continue
		}
		var body strings.Builder
		writeTextContent(&body, entries[seq].Turn)
		if body.Len() <= ConvBudgetChars {
			continue
		}
		label := fmt.Sprintf("\n_Incomplete user turn %d preview, recover the complete turn at the address above._\n", seq)
		remaining := ConvBudgetChars - len(content) - len(label)
		if remaining <= 0 {
			continue
		}
		preview := boundOversizedTurnEvidenceTo(body.String(), remaining/utf8.UTFMax)
		if len(preview) <= remaining {
			content += label + preview
		}
	}

	hasSelected := false
	for seq := start; seq <= end; seq++ {
		if selected[seq] {
			hasSelected = true
			break
		}
	}

	// Guarantee at least the anchor non-user turn is rendered (never return 0 turns rendered).
	if !hasSelected && end >= start {
		anchor := end
		if isFrontAnchored(rangeSpec) {
			anchor = start
		}
		if as, hasOwner := inRangeOwningAssistant(entries, anchor, start, end); hasOwner {
			anchor = as
		}
		if entries[anchor].Turn.Kind != schema.TurnUserInput {
			selected[anchor] = true
			pairedResults := inRangePairedResults(entries, anchor, start, end)
			for _, rs := range pairedResults {
				selected[rs] = true
			}
			if entries[anchor].Turn.Kind == schema.TurnAssistant {
				opt.proseBudget[anchor] = 0
			}
			budget := max(0, ConvBudgetChars-400)
			opt.entryBudget[anchor] = budget
			for _, rs := range pairedResults {
				opt.entryBudget[rs] = budget
			}
			candidate, candidateEvidence := renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
			for len(candidate) > ConvBudgetChars && budget > 0 {
				overshoot := len(candidate) - ConvBudgetChars
				budget = max(0, budget-max(1, overshoot))
				opt.entryBudget[anchor] = budget
				for _, rs := range pairedResults {
					opt.entryBudget[rs] = budget
				}
				candidate, candidateEvidence = renderSelectedRange(header, entries, start, end, selected, rangeSpec, opt)
			}
			content = candidate
			meta.Evidence = candidateEvidence
		}
	}

	for seq := start; seq <= end; seq++ {
		if selected[seq] {
			meta.SelectedTurns = append(meta.SelectedTurns, seq)
		}
	}
	meta.TurnsRendered = len(meta.SelectedTurns)
	meta.ElidedTurns = meta.TurnsTotal - meta.TurnsRendered
	if meta.TurnsRendered > 0 {
		meta.FirstRendered = meta.SelectedTurns[0]
		meta.LastRendered = meta.SelectedTurns[len(meta.SelectedTurns)-1]
	}
	// The exact expansion span remains supplemental when it does not fit the
	// primary selection. Its bytes must not crowd requested user evidence out.
	if opt.fullResultFor != nil {
		first, last, ok := resolvePinnedSpan(entries, *opt.fullResultFor)
		if ok {
			complete := true
			for seq := first; seq <= last; seq++ {
				complete = complete && selected[seq]
			}
			if !complete {
				content += renderOutOfRangePin(entries, 0, -1, opt)
			}
		}
	}
	truncated, content := applyHardCap(content)
	meta.Truncated = truncated || meta.ElidedTurns > 0 || (opt.anyTruncated != nil && *opt.anyTruncated)
	return content, meta
}

func rangePriority(start, end int, rangeSpec string) []int {
	seqs := make([]int, 0, max(0, end-start+1))
	for seq := start; seq <= end; seq++ {
		seqs = append(seqs, seq)
	}
	if !isFrontAnchored(rangeSpec) {
		slices.Reverse(seqs)
	}
	return seqs
}

// renderSelectedRange pairs results only within the selected entries and marks
// each omitted span at its actual address. Notices precede bulky evidence.
func renderSelectedRange(header transcript.Header, entries []transcript.Entry, start, end int, selected []bool, rangeSpec string, opt renderOpts) (string, transcriptEvidence) {
	var b, omissions strings.Builder
	writeDocumentHeader(&b, header, opt)
	count := 0
	for seq := start; seq <= end; seq++ {
		if selected[seq] {
			count++
		} else if entries[seq].Turn.Kind == schema.TurnUserInput {
			fmt.Fprintf(&omissions, "- read_transcript(transcript_ref, expand_turn=%d)\n", seq)
		}
	}
	fmt.Fprintf(&b, "\n_Showing %d selected turns from requested range %s of %d, gaps are marked below._\n", count, normalizeRange(rangeSpec), len(entries))
	var protected transcriptEvidence
	if omissions.Len() > 0 {
		notice := "\n_User turns omitted for size, recover each complete turn with:_\n" + omissions.String()
		first := b.Len()
		b.WriteString(notice)
		protected.spans = append(protected.spans, transcriptEvidenceSpan{-1, first, b.Len(), true})
	}
	idx := buildResultIndex(entries[start:end+1], start)
	for id, paired := range idx.byCallID {
		if !selected[paired.ownerSeq] {
			delete(idx.byCallID, id)
			continue
		}
		if as, found := callOwnerSeq(entries, id); found && as >= start && as <= end && !selected[as] {
			delete(idx.byCallID, id)
		}
	}
	for seq := start; seq <= end; seq++ {
		if !selected[seq] {
			first := seq
			for seq < end && !selected[seq+1] {
				seq++
			}
			fmt.Fprintf(&b, "\n_… turns %d–%d omitted, read_transcript(transcript_ref, range=\"%d-%d\") …_\n", first, seq, first, seq)
			continue
		}
		var evidence strings.Builder
		writeEntry(&evidence, seq, entries[seq], effectiveResultToolName(opt), &idx, opt)
		body := evidence.String()
		if entries[seq].Turn.Kind == schema.TurnUserInput {
			protected.spans = append(protected.spans, transcriptEvidenceSpan{seq, b.Len(), b.Len() + len(body), true})
		} else if opt.headTailEvidenceFor != nil && *opt.headTailEvidenceFor == seq {
			body = boundOversizedTurnEvidence(body)
			if opt.anyTruncated != nil {
				*opt.anyTruncated = true
			}
		} else if opt.entryBudget != nil {
			if limit, hasBudget := opt.entryBudget[seq]; hasBudget {
				limit = max(0, limit)
				hint := fmt.Sprintf("read_transcript(transcript_ref, expand_turn=%d)", seq)
				bounded, _, _ := boundTurnEvidenceBytes(body, limit, hint)
				if bounded != body {
					body = bounded
					if opt.anyTruncated != nil {
						*opt.anyTruncated = true
					}
				}
			}
		}
		b.WriteString(body)
	}
	writeUnpairedResults(&b, &idx, opt)
	return b.String(), protected
}

// renderOutOfRangePin returns the supplemental pinned-turn section, or "" when no
// pin is set or the resolved pin already falls within the rendered window
// [renderedStart, renderedEnd]. Paired assistant/results resolve to their shared
// span; other semantic turns resolve to themselves.
func renderOutOfRangePin(entries []transcript.Entry, renderedStart, renderedEnd int, opt renderOpts) string {
	if opt.fullResultFor == nil {
		return ""
	}
	pin := *opt.fullResultFor
	if pin >= renderedStart && pin <= renderedEnd {
		return "" // already in the rendered window; the in-range path expanded it
	}

	firstSeq, lastSeq, ok := resolvePinnedSpan(entries, pin)
	if !ok {
		return "" // pin out of bounds or names no renderable turn
	}

	// Render the minimal resolved span at its real seqs with its first entry
	// pinned for exact output.
	pinOpt := opt
	pinOpt.fullResultFor = &firstSeq
	pinOpt.evidence = nil // Supplemental turns do not replace primary evidence.

	var b strings.Builder
	fmt.Fprintf(&b, "\n_… pinned turn %d (full result, outside range) …_\n", firstSeq)
	writeEntriesBody(&b, entries[firstSeq:lastSeq+1], firstSeq, pinOpt)
	return b.String()
}

// resolvePinnedSpan resolves every semantic turn to the minimal contiguous span
// needed for exact rendering. Assistant turns and their paired TOOL_RESULTS use
// the owning assistant/result span. Every other turn, including orphan tool
// results, resolves to itself. Only an out-of-range selector is invalid.
func resolvePinnedSpan(entries []transcript.Entry, pin int) (firstSeq, lastSeq int, ok bool) {
	if pin < 0 || pin >= len(entries) {
		return 0, 0, false
	}

	assistantSeq, hasAssistant := OwningAssistantSeq(entries, pin)
	if !hasAssistant {
		return pin, pin, true
	}

	// The span must reach the entry carrying the assistant's furthest-away result,
	// so buildResultIndex over the slice can pair every call. Results almost always
	// sit in the immediately following TOOL_RESULTS turn, making this a 2-entry
	// span; we compute it generally to stay correct if they are spread.
	lastSeq = assistantSeq
	for _, id := range toolCallIDs(entries[assistantSeq].Turn) {
		if rs, found := resultSeqForCall(entries, id); found && rs > lastSeq {
			lastSeq = rs
		}
	}
	return assistantSeq, lastSeq, true
}

// OwningAssistantSeq maps a pin seq to the seq of the ASSISTANT turn it refers
// to. When entries[pin] is itself an ASSISTANT turn, that is the answer. When it
// is a TOOL_RESULTS turn, the owning assistant is the turn whose tool call any of
// those results answer (found by call ID). It reports false otherwise.
// OwningAssistantSeq maps a pin seq to the seq of the ASSISTANT turn it refers to.
func OwningAssistantSeq(entries []transcript.Entry, pin int) (int, bool) {
	t := entries[pin].Turn
	if t.Kind == schema.TurnAssistant {
		return pin, true
	}
	if t.Kind == schema.TurnToolResults {
		for _, id := range toolResultCallIDs(t) {
			if as, found := callOwnerSeq(entries, id); found {
				return as, true
			}
		}
	}
	return 0, false
}

// toolCallIDs returns the call IDs of every tool call in turn t.
func toolCallIDs(t schema.Turn) []string {
	var ids []string
	for i := range t.Message.Content {
		p := &t.Message.Content[i]
		if p.Kind == llm.ContentToolCall && p.ToolCall != nil && p.ToolCall.ID != "" {
			ids = append(ids, p.ToolCall.ID)
		}
	}
	return ids
}

// toolResultCallIDs returns the call IDs answered by every tool result in turn t.
func toolResultCallIDs(t schema.Turn) []string {
	var ids []string
	for i := range t.Message.Content {
		p := &t.Message.Content[i]
		if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID != "" {
			ids = append(ids, p.ToolResult.ToolCallID)
		}
	}
	return ids
}

// resultSeqForCall returns the seq of the entry holding the tool result that
// answers call id, or false if none does. First match wins (matching
// buildResultIndex's first-result-wins rule).
func resultSeqForCall(entries []transcript.Entry, id string) (int, bool) {
	for seq := range entries {
		if slices.Contains(toolResultCallIDs(entries[seq].Turn), id) {
			return seq, true
		}
	}
	return 0, false
}

// callOwnerSeq returns the seq of the ASSISTANT turn that issued the tool call
// with the given id, or false if none does.
func callOwnerSeq(entries []transcript.Entry, id string) (int, bool) {
	for seq := range entries {
		if slices.Contains(toolCallIDs(entries[seq].Turn), id) {
			return seq, true
		}
	}
	return 0, false
}

func inRangeOwningAssistant(entries []transcript.Entry, seq, start, end int) (int, bool) {
	if entries[seq].Turn.Kind != schema.TurnToolResults {
		return 0, false
	}
	for _, id := range toolResultCallIDs(entries[seq].Turn) {
		if as, found := callOwnerSeq(entries, id); found && as >= start && as <= end {
			return as, true
		}
	}
	return 0, false
}

func inRangePairedResults(entries []transcript.Entry, assistantSeq, start, end int) []int {
	var res []int
	for _, id := range toolCallIDs(entries[assistantSeq].Turn) {
		if rs, found := resultSeqForCall(entries, id); found && rs >= start && rs <= end {
			if !slices.Contains(res, rs) {
				res = append(res, rs)
			}
		}
	}
	return res
}

// isFrontAnchored reports whether a range keeps its front (start:N or N-M) vs
// its tail ("" default / last:N).
func isFrontAnchored(spec string) bool {
	if strings.HasPrefix(spec, "start:") {
		return true
	}
	if spec == "" || strings.HasPrefix(spec, "last:") {
		return false
	}
	_, _, ok := turnwindow.ParseDash(spec)
	return ok
}

// budgetedEnd drops the newest turns from the tail to fit the budget, never below
// start nor below a pinned turn's result span when that WHOLE span fits the window
// (so expand_turn's result is never cut off). The guard requires lastSeq <= end, not
// just as <= end: when the pin's result spills past end (e.g. range "0-5" pinning
// turn 5 whose result lands at seq 6), pinning the floor would both suppress trimming
// AND lose the result (it sits outside the window and renderOutOfRangePin would treat
// the in-window pin as already shown). Leaving pinFloor unset lets trimming proceed,
// and renderOutOfRangePin then appends the pin's full span as a labeled section.
func budgetedEnd(header transcript.Header, entries []transcript.Entry, start, end int, opt renderOpts) int {
	pinFloor := -1
	if opt.fullResultFor != nil {
		if as, lastSeq, ok := resolvePinnedSpan(entries, *opt.fullResultFor); ok && as >= start && lastSeq <= end {
			pinFloor = lastSeq
		}
	}
	last := end
	for last > start {
		if renderMarkdownFits(header, entries[start:last+1], start, opt, ConvBudgetChars) {
			break
		}
		if last <= pinFloor {
			break
		}
		last--
	}
	return last
}

// renderRangeWithTailMarker renders [renderedStart, renderedEnd] and, when the
// tail was trimmed (renderedEnd < requestedEnd), appends a bottom
// continue-pointer.
func renderRangeWithTailMarker(header transcript.Header, entries []transcript.Entry, renderedStart, renderedEnd, requestedEnd int, opt renderOpts) string {
	body := renderMarkdown(header, entries[renderedStart:renderedEnd+1], renderedStart, opt)
	if renderedEnd >= requestedEnd {
		return body
	}
	dropped := requestedEnd - renderedEnd
	marker := fmt.Sprintf("\n_… showing turns %d–%d of your requested %d–%d; %d later turns elided. Continue with read_transcript(transcript_ref, range=\"%d-%d\"). …_\n",
		renderedStart, renderedEnd, renderedStart, requestedEnd, dropped, renderedEnd+1, requestedEnd)
	return body + marker
}

// budgetedStart returns the effective first-rendered index after dropping the
// oldest turns to fit the conversation budget. It never advances past the pinned
// turn (opt.fullResultFor) nor past end (at least one turn always survives).
func budgetedStart(header transcript.Header, entries []transcript.Entry, start, end int, opt renderOpts) int {
	first := start
	for first < end {
		if renderMarkdownFits(header, entries[first:end+1], first, opt, ConvBudgetChars) {
			break
		}
		if opt.fullResultFor != nil && *opt.fullResultFor == first {
			// The oldest remaining turn is pinned: it is never dropped and its full
			// body is exempt from the conversation budget. Stop here.
			break
		}
		first++
	}
	return first
}

// renderRangeWithMarker renders entries[firstRendered:end+1] and, when front
// turns were elided (firstRendered > 0), splices a single top marker between the
// document header and the first turn.
func renderRangeWithMarker(header transcript.Header, entries []transcript.Entry, firstRendered, end int, opt renderOpts) string {
	body := renderMarkdown(header, entries[firstRendered:end+1], firstRendered, opt)
	if firstRendered <= 0 {
		return body
	}
	marker := fmt.Sprintf("\n_… %d earlier turns elided. Use read_transcript(transcript_ref, format=\"outline\") for a turn map, then range=\"A-B\" for the parts you need. …_\n", firstRendered)
	return spliceAfterHeader(body, marker, opt.evidence)
}

// writeDocumentHeader emits the mandatory document header block per spec
// §Markdown Rendering — Document Header.
