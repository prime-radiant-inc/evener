package transcriptview

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// ConvBudgetChars bounds markdown conversation selection in bytes. Anchor
	// trimming falls back to user-priority selection when it would hide a user.
	ConvBudgetChars = 24000
	// HardCapChars is the larger last-resort cap on total content, used when the
	// escape hatches (full_result_for / transcript_jsonl) legitimately exceed the
	// conversation budget. Content past this is truncated rune-safe with an honest
	// note. Spec §"Size Budgets" (~200k).
	HardCapChars = 200000
	// oversizedTurnEvidenceChars leaves room for an exact expansion page and the
	// structured envelope while preserving both ends of every oversized turn.
	oversizedTurnEvidenceChars = 32 << 10
)

func boundOversizedTurnEvidence(content string) string {
	return boundOversizedTurnEvidenceTo(content, oversizedTurnEvidenceChars)
}

func boundOversizedTurnEvidenceTo(content string, maxChars int) string {
	return boundOversizedTurnEvidenceWithHint(content, maxChars, transcriptExpansionReadHint)
}

func boundOversizedTurnEvidenceWithHint(content string, maxChars int, exactReadHint string) string {
	bounded, _, _ := boundTurnEvidenceIntervals(content, maxChars, exactReadHint)
	return bounded
}

// boundTurnEvidenceIntervals also identifies the original byte intervals that
// survive, so quotes in another turn cannot masquerade as retained evidence.
func boundTurnEvidenceIntervals(content string, maxChars int, exactReadHint string) (string, int, int) {
	runes := []rune(content)
	if len(runes) <= maxChars {
		return content, len(content), len(content)
	}
	removed := len(runes) - maxChars
	var marker string
	available := 0
	for {
		marker = fmt.Sprintf("\n\n_… %d characters elided from this oversized turn; %s …_\n\n", removed, exactReadHint)
		available = maxChars - len([]rune(marker))
		exactRemoved := len(runes) - available
		if exactRemoved == removed {
			break
		}
		removed = exactRemoved
	}
	if available < 2 {
		return marker, 0, len(content)
	}
	head := available / 2
	tail := available - head
	headText, tailText := string(runes[:head]), string(runes[len(runes)-tail:])
	return headText + marker + tailText, len(headText), len(content) - len(tailText)
}

// boundTurnEvidenceBytes bounds content to at most maxBytes in length, ensuring
// truncation cuts only at valid UTF-8 rune boundaries and placing the exact elision
// notice with exactReadHint between the retained head and tail excerpts.
func boundTurnEvidenceBytes(content string, maxBytes int, exactReadHint string) (string, int, int) {
	if len(content) <= maxBytes {
		return content, len(content), len(content)
	}
	runes := []rune(content)
	totalRunes := len(runes)
	marker := fmt.Sprintf("\n\n_… %d characters elided from this oversized turn; %s …_\n\n", totalRunes, exactReadHint)
	if len(marker) >= maxBytes {
		return marker, 0, len(content)
	}

	availBytes := maxBytes - len(marker)
	headBytes := availBytes / 2
	tailBytes := availBytes - headBytes

	headEnd := 0
	for headEnd < len(content) {
		_, size := utf8.DecodeRuneInString(content[headEnd:])
		if headEnd+size > headBytes {
			break
		}
		headEnd += size
	}

	tailStart := len(content)
	for tailStart > headEnd {
		_, size := utf8.DecodeLastRuneInString(content[:tailStart])
		if (len(content) - (tailStart - size)) > tailBytes {
			break
		}
		tailStart -= size
	}

	removedRunes := utf8.RuneCountInString(content[headEnd:tailStart])
	marker = fmt.Sprintf("\n\n_… %d characters elided from this oversized turn; %s …_\n\n", removedRunes, exactReadHint)
	for len(content[:headEnd])+len(marker)+len(content[tailStart:]) > maxBytes {
		if headEnd > 0 {
			_, size := utf8.DecodeLastRuneInString(content[:headEnd])
			headEnd -= size
		} else if tailStart < len(content) {
			_, size := utf8.DecodeRuneInString(content[tailStart:])
			tailStart += size
		} else {
			break
		}
		removedRunes = utf8.RuneCountInString(content[headEnd:tailStart])
		marker = fmt.Sprintf("\n\n_… %d characters elided from this oversized turn; %s …_\n\n", removedRunes, exactReadHint)
	}

	return content[:headEnd] + marker + content[tailStart:], headEnd, tailStart
}

type transcriptEvidenceSpan struct {
	seq, start, end int
	complete        bool
}

// transcriptEvidence follows actual rendered intervals, never their text. A
// complete user turn or omission notice must survive every later clipping step.
type transcriptEvidence struct {
	spans []transcriptEvidenceSpan
}

func (e *transcriptEvidence) insert(offset, size int) {
	for i := range e.spans {
		if e.spans[i].start >= offset {
			e.spans[i].start += size
			e.spans[i].end += size
		}
	}
}

func (e *transcriptEvidence) hasCompleteUser(seq int) bool {
	for _, span := range e.spans {
		if span.seq == seq && span.complete {
			return true
		}
	}
	return false
}

// retain validates a head/tail cut before shifting retained tail intervals.
// Failed probes leave the evidence unchanged for a subsequent budget attempt.
func (e *transcriptEvidence) retain(headEnd, tailStart, originalSize, boundedSize int) bool {
	for _, span := range e.spans {
		if !span.complete || (span.end > headEnd && span.start < tailStart) {
			return false
		}
	}
	for i := range e.spans {
		if e.spans[i].start >= tailStart {
			e.spans[i].start += boundedSize - originalSize
			e.spans[i].end += boundedSize - originalSize
		}
	}
	return true
}

// readMeta carries the honest, exact provenance counts for a budgeted render.
// The invariant TurnsRendered + ElidedTurns == TurnsTotal always holds.
//
// FirstRendered and LastRendered bound the selected entries. SelectedTurns names
// the actual addresses when that selection may be sparse. The bounds are 0 and
// -1 (an empty span) when nothing was rendered.
type readMeta struct {
	TurnsTotal    int
	TurnsRendered int
	Range         string
	Truncated     bool
	ElidedTurns   int
	FirstRendered int
	LastRendered  int
	// SelectedTurns is non-nil for a user-prioritized, potentially sparse range.
	SelectedTurns []int
	Evidence      transcriptEvidence
	RangeError    string
}

var encodeTranscriptJSON = func(v any) (string, error) {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

// spliceAfterHeader inserts marker immediately after the document header block.
// The header is the leading run of non-"## Turn" lines written by
// writeDocumentHeader; the first turn begins at the first "\n## Turn " sequence.
// When no turn heading is present (e.g. only omitted-kind notes), the marker is
// appended after the header lines.
func spliceAfterHeader(body, marker string, evidence ...*transcriptEvidence) string {
	const turnSep = "\n## Turn "
	if idx := strings.Index(body, turnSep); idx >= 0 {
		for _, e := range evidence {
			if e != nil {
				e.insert(idx, len(marker))
			}
		}
		return body[:idx] + marker + body[idx:]
	}
	return body + marker
}

// applyHardCap truncates content rune-safe to HardCapChars when it exceeds the
// cap, appending an honest note. It reports whether truncation occurred. The cap
// is measured in runes (characters); byte length is an upper bound on rune count,
// so a body within HardCapChars bytes is trivially within the rune cap and skips
// the rune scan.
const hardCapNote = "\n\n_… content truncated at the 200,000-character hard cap; use range or expand_turn to narrow …_\n"

func applyHardCap(content string) (bool, string) {
	if len(content) <= HardCapChars {
		return false, content
	}
	runes := []rune(content)
	if len(runes) <= HardCapChars {
		return false, content
	}
	keep := HardCapChars - len([]rune(hardCapNote))
	return true, string(runes[:keep]) + hardCapNote
}
