package jobview

import (
	"bytes"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/runetrim"
)

// assembleOutputDigest renders a head+tail line digest: the head slice, an
// elision marker describing what sits between, then the tail slice. total is the
// lifetime output byte count and dropped is the bytes permanently evicted past
// the retention cap, which is also the lifetime offset where the retained output
// starts. The marker states the EXACT elided byte count, the omitted lifetime
// byte range, and the offset_bytes continuation — never a line estimate: the
// store is byte-oriented and does not track total lines, and estimating from the
// shown lines' average length is unreliable (the head/tail sample is biased
// toward short lines, so a guess can exceed the true total). When transcriptRef
// is known, the marker includes it in the read_transcript call.
func assembleOutputDigest(head, tail []byte, total, dropped int64, transcriptRef string) string {
	total = max(total, 0)
	retainedStart := min(max(dropped, 0), total)
	// The head slice is a prefix of the retained output and the tail slice is a
	// suffix, so these are the lifetime offsets of the first and last bytes the
	// digest omits.
	omitStart := total
	if total-retainedStart >= int64(len(head)) {
		omitStart = retainedStart + int64(len(head))
	}
	omitEnd := max(total-int64(len(tail)), omitStart)
	elidedBytes := omitEnd - omitStart
	var b strings.Builder
	b.Write(head)
	if len(head) > 0 && head[len(head)-1] != '\n' {
		b.WriteByte('\n')
	}
	droppedNote := ""
	if dropped > 0 {
		droppedNote = fmt.Sprintf("; %s permanently dropped", humanBytes(dropped))
	}
	readHint := fmt.Sprintf("call read_transcript(transcript_ref=<ref>, offset_bytes=%d)", omitStart)
	if transcriptRef != "" {
		readHint = fmt.Sprintf("call read_transcript(transcript_ref=%q, offset_bytes=%d)", transcriptRef, omitStart)
	}
	fmt.Fprintf(&b, "…[%s elided%s; omitted [%d,%d); %s]…\n",
		humanBytes(elidedBytes), droppedNote, omitStart, omitEnd, readHint)
	b.Write(tail)
	return b.String()
}

// assembleTranscriptTurnDigest renders a head+tail digest backed by a saved
// session transcript turn, using read_transcript(transcript_ref="current",
// expand_turn=N) as the sole recovery instruction without raw byte offsets.
func assembleTranscriptTurnDigest(head, tail []byte, total int64, expandTurn int) string {
	total = max(total, 0)
	omitStart := min(int64(len(head)), total)
	omitEnd := max(total-int64(len(tail)), omitStart)
	var b strings.Builder
	b.Write(head)
	if len(head) > 0 && head[len(head)-1] != '\n' {
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "…[%s elided; call read_transcript(transcript_ref=\"current\", expand_turn=%d)]…\n",
		humanBytes(omitEnd-omitStart), expandTurn)
	b.Write(tail)
	return b.String()
}

// humanBytes formats a byte count as a short human-readable string. Counts past
// the largest named unit (TB) stay in TB rather than overflowing the unit table,
// so an extreme int64 renders honestly instead of panicking.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	const units = "KMGT"
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < len(units)-1; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), units[exp])
}

// shellDigestHalfBytes bounds the bytes taken from each end for the inline shell
// digest; shellDigestLines caps the lines per end (the byte budget usually binds
// first). Net inline footprint stays ~1 KiB, split head/tail.
const (
	shellDigestHalfBytes = 512
	shellDigestLines     = 120
)

// InlineDigest renders both ends of retained output with a continuation into
// its transcript. lineBudget counts the digest plus its one-line footer
// (0 = unbounded), and charBudget bounds the digest's runes (0 = unbounded).
// It first allocates head and tail whole-line slots inside lineBudget (reserving
// one line each for the omission marker and job footer, preferring the final
// line when only one preview line fits), then trims whole lines from the inner
// edges until charBudget fits (dropping head before tail if each end is down to
// a single oversized line). Each candidate computes the omitted lifetime range
// from the slices actually shown.
func InlineDigest(full string, total, dropped int64, lineBudget, charBudget int, transcriptRef string) string {
	headBudget, tailBudget := shellDigestHalfBytes, shellDigestHalfBytes
	if transcriptRef != "" {
		headBudget = max(shellDigestHalfBytes-(len(transcriptRef)+32), 192)
	}
	return shellInlineDigestCustom(full, headBudget, tailBudget, lineBudget, charBudget, func(head, tail []byte) string {
		return assembleOutputDigest(head, tail, total, dropped, transcriptRef)
	})
}

// TranscriptTurnDigest points to a saved turn when no artifact is available.
func TranscriptTurnDigest(full string, expandTurn, charBudget int) string {
	if idx := strings.LastIndex(full, "\nFull output: artifact:"); idx >= 0 {
		full = full[:idx]
	}
	headBudget := max(shellDigestHalfBytes-48, 192)
	return shellInlineDigestCustom(full, headBudget, shellDigestHalfBytes, 0, charBudget, func(head, tail []byte) string {
		return assembleTranscriptTurnDigest(head, tail, int64(len(full)), expandTurn)
	})
}

func shellInlineDigestCustom(full string, headBudget, tailBudget, lineBudget, charBudget int, assemble func(head, tail []byte) string) string {
	headLines, tailLines := shellDigestLines, shellDigestLines
	if lineBudget > 0 {
		// The digest path always renders a job footer line. Keep at least one
		// line at each end when the allowance holds two; when only one preview
		// line fits, prefer the final line.
		switch avail := lineBudget - 2; {
		case avail <= 0:
			headLines, tailLines = 0, 0
		case avail == 1:
			headLines, tailLines = 0, 1
		default:
			headLines, tailLines = min(avail/2, shellDigestLines), min(avail-avail/2, shellDigestLines)
		}
	}
	head, headCount, tail, tailCount := shellInlineDigestSlices(full, headBudget, tailBudget, headLines, tailLines)
	for {
		digest := assemble(head, tail)
		if charBudget <= 0 || len([]rune(digest)) <= charBudget {
			return digest
		}
		switch {
		case headCount > 1 && (tailCount <= 1 || len(head) >= len(tail)):
			head, headCount, _ = firstLineBytes(head, headCount-1)
		case tailCount > 1:
			tail, tailCount, _ = lastLineBytes(tail, tailCount-1)
		case headCount > 0:
			head, headCount = nil, 0
		case tailCount > 0:
			tail, tailCount = nil, 0
		default:
			return digest
		}
	}
}

// shellInlineDigestSlices selects the initial head and tail byte slices and
// their line counts for one pair of preview byte and line budgets.
func shellInlineDigestSlices(full string, headBudget, tailBudget, headLines, tailLines int) (head []byte, headCount int, tail []byte, tailCount int) {
	var headRaw []byte
	if headBudget > 0 && headLines > 0 {
		if len(full) <= headBudget {
			headRaw = []byte(full)
		} else {
			headRaw = []byte(full[:headBudget])
			// Drop a trailing partial line so the head ends on a line boundary and no
			// mid-line fragment is shown before the elision marker.
			if i := bytes.LastIndexByte(headRaw, '\n'); i >= 0 {
				headRaw = headRaw[:i+1]
			}
			// A single long line with no newline before the cut leaves the byte slice
			// ending mid-rune; drop the dangling partial rune so the head is valid UTF-8.
			headRaw = runetrim.TrimTrailingPartial(headRaw)
		}
	}
	var tailRaw []byte
	if tailBudget > 0 && tailLines > 0 {
		if len(full) <= tailBudget {
			tailRaw = []byte(full)
		} else {
			tailRaw = []byte(full[len(full)-tailBudget:])
			// Drop a leading partial line so the tail starts on a line boundary.
			if i := bytes.IndexByte(tailRaw, '\n'); i >= 0 {
				tailRaw = tailRaw[i+1:]
			}
			// Likewise drop a dangling partial rune at the cut so the tail is valid UTF-8.
			tailRaw = runetrim.TrimLeadingPartial(tailRaw)
		}
	}
	head, headCount, _ = firstLineBytes(headRaw, headLines)
	tail, tailCount, _ = lastLineBytes(tailRaw, tailLines)
	return head, headCount, tail, tailCount
}

// firstLineBytes returns the first n lines of b (each line including its trailing
// newline; a final line without a newline still counts), the number of lines
// returned, and whether b held more lines than were returned.
func firstLineBytes(b []byte, n int) (slice []byte, lines int, more bool) {
	if n <= 0 || len(b) == 0 {
		return nil, 0, len(b) > 0
	}
	end := 0
	for lines < n {
		nl := bytes.IndexByte(b[end:], '\n')
		if nl < 0 {
			// Trailing partial line (no newline) — the last line.
			return b, lines + 1, false
		}
		end += nl + 1
		lines++
		if end >= len(b) {
			return b[:end], lines, false
		}
	}
	return b[:end], lines, true
}

// lastLineBytes returns the last n lines of b, the number returned, and whether
// b held more lines before them.
func lastLineBytes(b []byte, n int) (slice []byte, lines int, more bool) {
	if n <= 0 || len(b) == 0 {
		return nil, 0, len(b) > 0
	}
	// Walk backward counting line starts. A trailing newline terminates the last
	// line; ignore it when locating boundaries.
	end := len(b)
	scan := end
	if b[scan-1] == '\n' {
		scan--
	}
	for {
		nl := bytes.LastIndexByte(b[:scan], '\n')
		lines++
		if nl < 0 {
			// Reached the start: b begins on a line boundary.
			return b, lines, false
		}
		scan = nl
		if lines == n {
			return b[nl+1:], lines, true
		}
	}
}

const oneTurnPreviewItemMaxBytes = 32 << 10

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
		assembled := assembleOutputDigest(head, tail, effTotal, dropped, transcriptRef)
		if len(assembled) <= maxBytes {
			return assembled
		}
		markerSlack += (len(assembled) - maxBytes) + 64
	}
	return runetrim.Cut(raw, maxBytes)
}

// OneTurnPreview reserves space for the caller's footer in the preview byte budget.
func OneTurnPreview(raw string, total, dropped int64, transcriptRef, footer string) string {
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
