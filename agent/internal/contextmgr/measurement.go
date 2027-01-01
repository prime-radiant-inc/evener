package contextmgr

import (
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// RequestMeasurement is the history and request shape a model request was built
// from. length and anchor name the resident prefix the provider's input count
// covers, revision is the historyRevision at that snapshot (an ordinary append
// never bumps it), and systemPrompt/toolDefsGen name the non-history overhead
// the builder sent.
type RequestMeasurement struct {
	ok           bool
	length       int
	anchor       string
	revision     int
	systemPrompt string
	toolDefsGen  int
}

// Capture records the history and request shape a model request is built from.
// The caller serializes the snapshot with history publication so the capture
// and its history snapshot cannot diverge.
func (m *RequestMeasurement) Capture(history []schema.Turn, revision int, systemPrompt string, toolDefsGen int) {
	length := len(history)
	*m = RequestMeasurement{
		ok:           true,
		length:       length,
		anchor:       PrefixAnchor(history, length),
		revision:     revision,
		systemPrompt: systemPrompt,
		toolDefsGen:  toolDefsGen,
	}
}

// Advance moves the pending capture forward to a later resident prefix the
// request now presents, whose turns the provider's count will cover. It
// refuses unless the captured history is still the one it captured — the
// revision is unchanged and the captured prefix still holds at its length —
// leaving the stale capture for settlement to drop. The caller serializes the
// snapshot with history publication.
func (m *RequestMeasurement) Advance(history []schema.Turn, revision, to int) {
	if !m.ok || to < m.length || to > len(history) || !m.holds(history, revision) {
		return
	}
	m.length = to
	m.anchor = PrefixAnchor(history, to)
}

// holds reports whether the captured history is still the one the capture
// describes: no rewrite since it was taken (same revision) and the captured
// prefix still holds at its length. The caller serializes the snapshot with
// history publication.
func (m RequestMeasurement) holds(history []schema.Turn, revision int) bool {
	if m.revision != revision || len(history) < m.length {
		return false
	}
	return m.length == 0 || PrefixAnchor(history, m.length) == m.anchor
}

// Settle returns the prefix a response's input count may be recorded against
// and clears the pending capture. A rewrite while the reply streamed (the
// revision changed, history shrank below the captured prefix, or the prefix
// itself was rewritten) or a request shape that changed under it (system
// prompt, tool list) means the count describes a request this session no
// longer sends, so it is dropped instead of being paired with the new shape.
// History that only grew keeps the captured prefix, and the reader prices the
// appended turns as a delta. A session with no capture — a caller outside the
// round loop — measures what is resident now. The caller serializes this check
// and the recording with history publication, so a publication cannot
// interleave between them.
func (m *RequestMeasurement) Settle(history []schema.Turn, revision int, systemPrompt string, toolDefsGen int) (length int, anchor string, ok bool) {
	captured := *m
	*m = RequestMeasurement{}
	if !captured.ok {
		length = len(history)
		return length, PrefixAnchor(history, length), true
	}
	if !captured.holds(history, revision) {
		return 0, "", false
	}
	if captured.systemPrompt != systemPrompt || captured.toolDefsGen != toolDefsGen {
		return 0, "", false
	}
	return captured.length, captured.anchor, true
}

// EffectiveRecordedInputTokens is the pure decision core lifted out of
// recordResponseUsage: it computes the input token count to record for pressure
// (real input + cache reads/writes, floored by the full-history shadow estimate for
// continuation delta requests) and whether to record it at all. A response carrying
// server-side web search is never recorded (its inflated baseline would corrupt the
// previous value), and a non-positive count is not recorded.
func EffectiveRecordedInputTokens(usage llm.Usage, fullHistoryEstimate int, hasServerWebSearch bool) (tokens int, record bool) {
	if hasServerWebSearch {
		return 0, false
	}
	totalInput := usage.InputTokens
	if usage.CacheReadTokens != nil {
		totalInput += *usage.CacheReadTokens
	}
	if usage.CacheWriteTokens != nil {
		totalInput += *usage.CacheWriteTokens
	}
	if fullHistoryEstimate > totalInput {
		totalInput = fullHistoryEstimate
	}
	return totalInput, totalInput > 0
}
