package agent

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
// toward short lines, so a guess can exceed the true total).
func assembleOutputDigest(head, tail []byte, total, dropped int64) string {
	return assembleOutputDigestWithRef(head, tail, total, dropped, "")
}

// assembleOutputDigestWithRef renders a head+tail digest whose elision marker
// embeds a copy-pasteable read_transcript call when transcriptRef is known.
func assembleOutputDigestWithRef(head, tail []byte, total, dropped int64, transcriptRef string) string {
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
	switch {
	case transcriptRef == "" && dropped > 0:
		fmt.Fprintf(&b, "…[%s elided; %s permanently dropped; omitted [%d,%d); call read_transcript(transcript_ref=<ref>, offset_bytes=%d)]…\n",
			humanBytes(elidedBytes), humanBytes(dropped), omitStart, omitEnd, omitStart)
	case transcriptRef == "":
		fmt.Fprintf(&b, "…[%s elided; omitted [%d,%d); call read_transcript(transcript_ref=<ref>, offset_bytes=%d)]…\n",
			humanBytes(elidedBytes), omitStart, omitEnd, omitStart)
	case dropped > 0:
		fmt.Fprintf(&b, "…[%s elided; %s permanently dropped; omitted [%d,%d); call read_transcript(transcript_ref=%q, offset_bytes=%d) to page or read_transcript(transcript_ref=%q, output_match=\"<regex>\", context_lines=4) to search]…\n",
			humanBytes(elidedBytes), humanBytes(dropped), omitStart, omitEnd, transcriptRef, omitStart, transcriptRef)
	default:
		fmt.Fprintf(&b, "…[%s elided; omitted [%d,%d); call read_transcript(transcript_ref=%q, offset_bytes=%d) to page or read_transcript(transcript_ref=%q, output_match=\"<regex>\", context_lines=4) to search]…\n",
			humanBytes(elidedBytes), omitStart, omitEnd, transcriptRef, omitStart, transcriptRef)
	}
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

// shellInlineDigest renders a compact head+tail digest of a completed command's
// full output for the inline shell result: whole lines from the first and last
// ~shellDigestHalfBytes with the middle elided. The full output stays in the
// OutputStore, reachable via the job transcript_ref.
func shellInlineDigest(full string, total, dropped int64) string {
	return shellInlineDigestWithin(full, total, dropped, 0, 0)
}

// shellInlineDigestWithin is shellInlineDigest bounded by the registry's
// rendered limits: lineBudget counts the digest plus its one-line footer
// (0 = unbounded), and charBudget bounds the digest's runes (0 = unbounded).
// It first allocates head and tail whole-line slots inside lineBudget (reserving
// one line each for the omission marker and job footer, preferring the final
// line when only one preview line fits), then trims whole lines from the inner
// edges until charBudget fits (dropping head before tail if each end is down to
// a single oversized line). Each candidate computes the omitted lifetime range
// from the slices actually shown.
func shellInlineDigestWithin(full string, total, dropped int64, lineBudget, charBudget int) string {
	return shellInlineDigestWithinWithRef(full, total, dropped, lineBudget, charBudget, "")
}

func shellInlineDigestWithinWithRef(full string, total, dropped int64, lineBudget, charBudget int, transcriptRef string) string {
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
	head, headCount, tail, tailCount := shellInlineDigestSlices(full, shellDigestHalfBytes, shellDigestHalfBytes, headLines, tailLines)
	for {
		digest := assembleOutputDigestWithRef(head, tail, total, dropped, transcriptRef)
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
	b := []byte(full)
	var headRaw []byte
	if headBudget > 0 && headLines > 0 {
		headRaw = b
		if len(headRaw) > headBudget {
			headRaw = headRaw[:headBudget]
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
		tailRaw = b
		if len(tailRaw) > tailBudget {
			tailRaw = tailRaw[len(tailRaw)-tailBudget:]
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
