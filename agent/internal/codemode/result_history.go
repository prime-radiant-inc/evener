package codemode

import "slices"

const (
	// ResultHistoryEntryCap is the maximum number of settled outer tool calls
	// retained for artifacts.* access.
	ResultHistoryEntryCap = 64
	// ResultHistoryInlineBytes caps the inline output bytes held by the
	// history; recording evicts oldest entries until both bounds hold.
	ResultHistoryInlineBytes = 8 << 20
	// ResultEntryInlineCap is the largest output a single captured call keeps
	// inline; larger successful outputs are offloaded as artifact handles.
	ResultEntryInlineCap = 256 << 10
)

// ResultEntry retains one settled outer tool call for artifacts.* access.
// Excluded entries tombstone private evidence and API-log calls: they keep the
// call identity for policy decisions but never retain output or a handle.
type ResultEntry struct {
	CallID   string
	Tool     string
	IsError  bool
	Excluded bool
	Ref      string
	Output   string
	Bytes    int
}

// ResultHistory is the bounded newest-last window of settled outer tool calls
// visible to artifacts.*. It owns eviction, by-call, last and list selection.
// It takes no locks; callers hold their session lock around every call. The
// zero value is ready to use.
type ResultHistory struct {
	entries     []ResultEntry
	inlineBytes int
}

// Record appends entry as the newest result, evicting the oldest entries until
// the count and inline-byte bounds hold. An excluded entry always discards its
// payload and handle.
func (h *ResultHistory) Record(entry ResultEntry) {
	if entry.Excluded {
		entry.Output = ""
		entry.Ref = ""
	}
	h.entries = append(h.entries, entry)
	h.inlineBytes += len(entry.Output)
	for len(h.entries) > ResultHistoryEntryCap ||
		(h.inlineBytes > ResultHistoryInlineBytes && len(h.entries) > 1) {
		h.inlineBytes -= len(h.entries[0].Output)
		h.entries[0] = ResultEntry{}
		h.entries = h.entries[1:]
	}
}

// ByCall returns the captured entry with the exact call ID. An excluded call
// is found as a tombstone so callers can deny access to it.
func (h *ResultHistory) ByCall(id string) (ResultEntry, bool) {
	for _, e := range slices.Backward(h.entries) {
		if e.CallID == id {
			return e, true
		}
	}
	return ResultEntry{}, false
}

// Last returns the newest visible successful entry for toolFilter, skipping
// excluded entries, errors, run_code and resultTool. An empty toolFilter
// matches any tool.
func (h *ResultHistory) Last(toolFilter, resultTool string) (ResultEntry, bool) {
	for _, e := range slices.Backward(h.entries) {
		if e.Excluded || e.IsError || e.Tool == "run_code" || e.Tool == resultTool {
			continue
		}
		if toolFilter != "" && e.Tool != toolFilter {
			continue
		}
		return e, true
	}
	return ResultEntry{}, false
}

// List returns visible entries newest-first up to limit, defaulting to 20 when
// limit is not positive, plus the total visible count. Excluded entries are
// never listed.
func (h *ResultHistory) List(limit int) ([]ResultEntry, int) {
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, ResultHistoryEntryCap)
	var out []ResultEntry
	visible := 0
	for _, e := range slices.Backward(h.entries) {
		if e.Excluded {
			continue
		}
		visible++
		if len(out) < limit {
			out = append(out, e)
		}
	}
	return out, visible
}

// Clear drops every entry and its inline-byte accounting.
func (h *ResultHistory) Clear() {
	*h = ResultHistory{}
}
