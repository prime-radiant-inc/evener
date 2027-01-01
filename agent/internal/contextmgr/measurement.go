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

// Advance extends the capture to include later turns sent with this request.
// If the revision or prefix changed, Settle must still see the stale capture.
// The caller serializes the snapshot with history publication.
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
// appended turns as a delta. Without a capture, callers outside the round
// loop measure the resident history. The caller serializes this check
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

// EffectiveRecordedInputTokens includes cache reads and writes and uses the
// full-history estimate as a floor for continuation requests. Non-positive
// counts and inflated server-side web search counts leave the previous
// measurement intact.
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
