// Package readhistory holds a session's record of the files it has read: the
// read-before-write markers, the last observed stamp of each path, and the
// ranges already read from each path in the current uncompacted window.
//
// History takes no locks and touches no files. Callers resolve paths to the
// keys used here, stat files into Stamps, and hold their own lock around every
// call. The zero value is ready to use.
package readhistory

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Stamp identifies the state of a file at the moment it was read or written.
type Stamp struct {
	Size    int64
	ModTime time.Time
}

// SameStamp reports whether a and b describe the same file state.
func SameStamp(a, b Stamp) bool {
	return a.Size == b.Size && a.ModTime.Equal(b.ModTime)
}

// Read is the range one successful read_file call returned: a line range
// (StartLine 1-based inclusive, 0 for a media read), the PDF page selector
// Pages, and Content hashing the bytes the read returned so an atomic
// same-size, same-mtime rewrite still reads as changed when its exact range
// is read again.
type Read struct {
	StartLine int
	EndLine   int
	Pages     string
	Content   [sha256.Size]byte
}

// span is one line range (or one media payload) a session has read, with the
// file's state at that read and the turn of the first read of the span in the
// current, uncompacted window.
type span struct {
	startLine   int
	endLine     int
	pages       string
	stamp       Stamp
	content     [sha256.Size]byte
	turn        int
	repeatCount int
}

// maxSpansPerPath caps the spans kept per path; the oldest are dropped.
const maxSpansPerPath = 32

// History owns the read markers, stamps and prior spans, keyed by the
// resolved path each caller supplies.
type History struct {
	read   map[string]bool
	stamps map[string]Stamp
	spans  map[string][]span
}

// RecordRead keeps the read marker even if the file could not be statted.
// Only a successful stat can supply evidence for a later patch.
func (h *History) RecordRead(path string, stamp Stamp, hasStamp bool) {
	if h.read == nil {
		h.read = map[string]bool{}
	}
	h.read[path] = true
	if hasStamp {
		h.SetStamp(path, stamp)
	} else {
		delete(h.stamps, path)
	}
}

// RecordWrite counts the new contents as seen and invalidates every old range.
func (h *History) RecordWrite(path string, stamp Stamp, hasStamp bool) {
	delete(h.spans, path)
	h.RecordRead(path, stamp, hasStamp)
}

// RecordDelete keeps the read marker across a patch deletion. The stamp and
// ranges belonged to the deleted file and cannot describe a replacement.
func (h *History) RecordDelete(path string) {
	delete(h.stamps, path)
	delete(h.spans, path)
}

// WasRead reports whether the session has seen path.
func (h *History) WasRead(path string) bool { return h.read[path] }

// SetStamp records stamp as path's last observed state.
func (h *History) SetStamp(path string, stamp Stamp) {
	if h.stamps == nil {
		h.stamps = map[string]Stamp{}
	}
	h.stamps[path] = stamp
}

// Stamp returns path's last observed state, or false when none is recorded.
func (h *History) Stamp(path string) (Stamp, bool) {
	stamp, ok := h.stamps[path]
	return stamp, ok
}

// DropSubtree forgets the path and its descendants on removal or rename.
// A sibling whose name merely shares the path's prefix survives.
func (h *History) DropSubtree(dir string) {
	delete(h.read, dir)
	h.RecordDelete(dir)
	prefix := dir
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	for k := range h.read {
		if strings.HasPrefix(k, prefix) {
			delete(h.read, k)
		}
	}
	for k := range h.stamps {
		if strings.HasPrefix(k, prefix) {
			delete(h.stamps, k)
		}
	}
	for k := range h.spans {
		if strings.HasPrefix(k, prefix) {
			delete(h.spans, k)
		}
	}
}

// ClearSpans forgets every repeat range, because the earlier reads left the
// context. It keeps the read markers and stamps: whether the session has seen
// a file is independent of what its context still holds.
func (h *History) ClearSpans() { h.spans = nil }

// NoteRead records read at turn against before, the file's stamp taken ahead
// of read, and reports whether an earlier read already covers it. A covered
// read returns the turn of the first read of the covering span and a note to
// append to the read's output; a fresh read records its span and returns nil.
func (h *History) NoteRead(path string, before Stamp, turn int, read Read) (*int, string) {
	h.SetStamp(path, before)
	if h.spans == nil {
		h.spans = map[string][]span{}
	}
	spans := h.spans[path]
	// A different size or mtime means the file changed on disk: every span
	// recorded against the old state is stale and is dropped.
	for _, s := range spans {
		if !SameStamp(s.stamp, before) {
			spans = nil
			break
		}
	}
	for i := range spans {
		s := &spans[i]
		if !s.covers(read) {
			continue
		}
		s.repeatCount++
		unchangedTurn := s.turn
		h.spans[path] = spans
		return &unchangedTurn, repeatNote(*s, read)
	}

	added := span{stamp: before, content: read.Content, turn: turn}
	if read.StartLine > 0 && read.EndLine >= read.StartLine {
		added.startLine, added.endLine = read.StartLine, read.EndLine
		spans = coalesceSpans(append(spans, added))
	} else {
		added.pages = read.Pages
		spans = append(spans, added)
	}
	if len(spans) > maxSpansPerPath {
		spans = spans[len(spans)-maxSpansPerPath:]
	}
	h.spans[path] = spans
	return nil, ""
}

// covers reports whether the span already includes the range read returned.
// A covered read always keeps its full content: the note is a hint that the
// content is already in context, never a refusal to return it.
func (s *span) covers(read Read) bool {
	textRead := read.StartLine > 0 && read.EndLine >= read.StartLine
	switch {
	case textRead:
		return s.startLine > 0 && s.startLine <= read.StartLine && s.endLine >= read.EndLine &&
			(s.startLine != read.StartLine || s.endLine != read.EndLine || s.content == read.Content)
	case read.Pages != "":
		// Sliced PDFs carry fresh trailer IDs per extraction, so an unchanged
		// file stamp plus the same page selector is the match.
		return s.startLine == 0 && s.pages == read.Pages
	default:
		return s.startLine == 0 && s.pages == read.Pages && s.content == read.Content
	}
}

// repeatNote is the hint appended to a covered repeat read. The first two
// repeats state what is covered; from the third repeat the note names the
// repeat count and tells the model to use the text it already has.
func repeatNote(s span, read Read) string {
	if s.startLine > 0 && read.EndLine >= read.StartLine {
		if s.repeatCount < 3 {
			return fmt.Sprintf("\n[Unchanged since turn %d: lines %d-%d already read]",
				s.turn, read.StartLine, read.EndLine)
		}
		return fmt.Sprintf("\n[Unchanged since turn %d (%dx): lines %d-%d already in context]",
			s.turn, s.repeatCount, read.StartLine, read.EndLine)
	}
	if s.repeatCount < 3 {
		return fmt.Sprintf("\n[Unchanged since turn %d: already read]", s.turn)
	}
	return fmt.Sprintf("\n[Unchanged since turn %d (%dx): already in context]",
		s.turn, s.repeatCount)
}

// coalesceSpans merges overlapping or adjacent text spans into their union,
// keeping the earliest turn. The union of two different reads has no single
// read whose content it matches, so its content hash is cleared; when the
// union is exactly one of the two ranges, that read's hash is kept.
func coalesceSpans(spans []span) []span {
	if len(spans) == 0 {
		return spans
	}
	// Media spans (startLine == 0) never merge and keep their place.
	textIndexes := make([]int, 0, len(spans))
	for i, s := range spans {
		if s.startLine > 0 {
			textIndexes = append(textIndexes, i)
		}
	}
	slices.SortStableFunc(textIndexes, func(a, b int) int {
		x, y := spans[a], spans[b]
		if c := cmp.Compare(x.startLine, y.startLine); c != 0 {
			return c
		}
		return cmp.Compare(x.endLine, y.endLine)
	})

	var (
		merged     []span
		groupFirst []int // original index of each merged span's earliest member
		groupOf    = make([]int, len(spans))
	)
	for i := range groupOf {
		groupOf[i] = -1
	}
	for _, idx := range textIndexes {
		s := spans[idx]
		if n := len(merged); n > 0 && merged[n-1].endLine+1 >= s.startLine {
			merged[n-1] = mergeSpans(merged[n-1], s)
			groupFirst[n-1] = min(groupFirst[n-1], idx)
			groupOf[idx] = n - 1
			continue
		}
		merged = append(merged, s)
		groupFirst = append(groupFirst, idx)
		groupOf[idx] = len(merged) - 1
	}
	// A merged span keeps the record of its earliest member.
	for g, first := range groupFirst {
		merged[g].stamp = spans[first].stamp
		merged[g].pages = spans[first].pages
	}

	// Restore the original interleaving with media spans: each merged span
	// sits where its earliest member was.
	out := make([]span, 0, len(merged)+len(spans)-len(textIndexes))
	for i, s := range spans {
		if s.startLine == 0 {
			out = append(out, s)
		} else if g := groupOf[i]; g >= 0 && groupFirst[g] == i {
			out = append(out, merged[g])
		}
	}
	return out
}

// mergeSpans merges b into a, keeping the earliest turn, the highest repeat
// count, and a's content only when a's range still covers the union.
func mergeSpans(a, b span) span {
	m := a
	m.startLine = min(a.startLine, b.startLine)
	m.endLine = max(a.endLine, b.endLine)
	m.turn = min(a.turn, b.turn)
	m.repeatCount = max(a.repeatCount, b.repeatCount)
	switch {
	case m.startLine == b.startLine && m.endLine == b.endLine:
		m.content = b.content
	case m.startLine == a.startLine && m.endLine == a.endLine:
		// a's own read still covers the union.
	default:
		m.content = [sha256.Size]byte{}
	}
	return m
}
