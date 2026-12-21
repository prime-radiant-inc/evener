package execenv

import (
	"fmt"
	"iter"
	"strings"
	"unicode"
	"unicode/utf8"
)

// byteSpan is an exact [start,end) byte range within a file's content.
type byteSpan struct {
	start, end int
}

// maxAmbiguousLines caps the candidate line numbers findFuzzyMatchSpans
// reports for an ambiguous single match.
const maxAmbiguousLines = 10

// maxBlankReconcileCells caps the interior LCS DP table (om*nm) used to align
// unchanged non-blank lines on blank-line-tolerant edit_file matches.
const maxBlankReconcileCells = 16384

// findFuzzyMatchSpans scans the file content for exact byte ranges that match
// oldString when whitespace is normalized. replaceAll collects every
// non-overlapping match; otherwise the single match is returned, or its
// candidate 1-based lines in ambigLines when the needle is ambiguous. An
// accepted match past the maxSpans budget reports limitExceeded and discards
// the spans; ambiguity does not consume the budget, so a distinct second match
// reports ambigLines even at maxSpans == 1. The content is scanned segment by
// segment: a line-heavy file at the whole-file read cap would otherwise
// allocate ~16 bytes of slice header per line for every line in it
// (issue #4556).
func findFuzzyMatchSpans(content, oldString string, replaceAll bool, maxSpans int) (spans []byteSpan, ambigLines []int, limitExceeded, blankTolerant bool) {
	normOld := normalizeWS(oldString)
	if normOld == "" {
		return nil, nil, false, false
	}
	oldLines := splitEditLines(oldString, "\n")
	wSize := len(oldLines)
	var (
		windowSpans []byteSpan
		windowLines []string
		nonEmptyWin int
		scanOffset  int
		lineNo      int
		firstLine   int
		lastEnd     int
		overflow    bool
	)
	accept := func(span byteSpan, atLine int) (stop bool) {
		if span.end <= span.start {
			return false
		}
		// A candidate that covers bytes a match already claimed is not a
		// distinct occurrence: a matched line or window must not be re-reported
		// by a window sliding over it.
		if len(spans) > 0 && span.start < lastEnd {
			return false
		}
		if replaceAll || len(spans) == 0 {
			if len(spans) >= maxSpans {
				overflow = true
				return true
			}
			if len(spans) == 0 {
				firstLine = atLine
			}
			spans = append(spans, span)
			lastEnd = span.end
			return false
		}
		// A distinct second match in single-match mode: report the candidate
		// lines, the first match included, and keep scanning up to the cap.
		if len(ambigLines) == 0 {
			ambigLines = append(ambigLines, firstLine)
		}
		if len(ambigLines) < maxAmbiguousLines {
			ambigLines = append(ambigLines, atLine)
		}
		return len(ambigLines) >= maxAmbiguousLines
	}

	eachLine(content, func(line string) bool {
		lineStart := scanOffset
		lineEnd := lineStart + len(line)
		scanOffset = lineEnd + 1 // the '\n' eachLine consumed before the next segment
		thisLine := lineNo + 1
		lineNo++

		// A multi-line needle can still match within one line once whitespace
		// is normalized (old "a\nb" against a line "a b"), so the single-line
		// check runs for every needle size.
		if normalizeWS(line) == normOld {
			if accept(byteSpan{start: lineStart, end: lineEnd}, thisLine) {
				return true
			}
		}
		if wSize < 2 {
			return false
		}
		if line != "" {
			nonEmptyWin++
		}
		if len(windowSpans) < wSize {
			windowSpans = append(windowSpans, byteSpan{start: lineStart, end: lineEnd})
			windowLines = append(windowLines, line)
		} else {
			if windowLines[0] != "" {
				nonEmptyWin--
			}
			copy(windowSpans, windowSpans[1:])
			windowSpans[wSize-1] = byteSpan{start: lineStart, end: lineEnd}
			copy(windowLines, windowLines[1:])
			windowLines[wSize-1] = line
		}
		if len(windowSpans) < wSize || nonEmptyWin == 0 || normalizeWS(strings.Join(windowLines, "\n")) != normOld {
			return false
		}
		stop := accept(byteSpan{start: windowSpans[0].start, end: windowSpans[wSize-1].end}, thisLine-wSize+1)
		if replaceAll {
			// Consume the matched window so the next sliding windows cannot
			// re-report bytes this match already covers.
			windowSpans = windowSpans[:0]
			windowLines = windowLines[:0]
			nonEmptyWin = 0
		}
		return stop
	})

	if overflow {
		return nil, nil, true, false
	}
	if len(ambigLines) > 0 {
		return nil, ambigLines, false, false
	}
	if len(spans) == 0 && !replaceAll {
		spans, ambigLines, limitExceeded = findBlankTolerantMatchSpan(content, oldLines, maxSpans)
		return spans, ambigLines, limitExceeded, len(spans) > 0
	}
	return spans, nil, false, false
}

// findBlankTolerantMatchSpan is the last-resort unique-match fallback when
// exact and fixed-window fuzzy matching find nothing. It streams content in
// O(len(patNonBlank)) memory, skipping blank lines between non-blank lines;
// boundary blank lines in oldLines disable it. A single trailing line
// terminator is not a boundary blank line: it is matched (and required in the
// file) as part of the span. It runs only in single-match mode and returns at
// most one span.
func findBlankTolerantMatchSpan(content string, oldLines []string, maxSpans int) (spans []byteSpan, ambigLines []int, limitExceeded bool) {
	terminator := false
	if n := len(oldLines); n > 1 && oldLines[n-1] == "" {
		terminator = true
		oldLines = oldLines[:n-1]
	}
	if len(oldLines) < 2 || normalizeWS(oldLines[0]) == "" || normalizeWS(oldLines[len(oldLines)-1]) == "" {
		return nil, nil, false
	}
	patNonBlank := make([]string, 0, len(oldLines))
	for _, l := range oldLines {
		if norm := normalizeWS(l); norm != "" {
			patNonBlank = append(patNonBlank, norm)
		}
	}
	type nonBlankLine struct {
		norm               string
		start, end, lineNo int
	}
	m := len(patNonBlank)
	ring := make([]nonBlankLine, m)
	var head, count, scanOffset, lineNo, firstLine int
	eachLine(content, func(line string) bool {
		lineStart, lineEnd := scanOffset, scanOffset+len(line)
		scanOffset = lineEnd + 1
		lineNo++
		norm := normalizeWS(line)
		if norm == "" {
			return false
		}
		ring[(head+count)%m] = nonBlankLine{norm: norm, start: lineStart, end: lineEnd, lineNo: lineNo}
		if count < m {
			if count++; count < m {
				return false
			}
		} else {
			head = (head + 1) % m
		}
		for i, want := range patNonBlank {
			if ring[(head+i)%m].norm != want {
				return false
			}
		}
		first, last := ring[head], ring[(head+m-1)%m]
		if terminator && (last.end >= len(content) || content[last.end] != '\n') {
			return false
		}
		if len(spans) == 0 {
			if maxSpans < 1 {
				limitExceeded = true
				return true
			}
			firstLine = first.lineNo
			end := last.end
			if terminator {
				end++
			}
			spans = []byteSpan{{start: first.start, end: end}}
			return false
		}
		if len(ambigLines) == 0 {
			ambigLines = append(ambigLines, firstLine)
		}
		ambigLines = append(ambigLines, first.lineNo)
		return len(ambigLines) >= maxAmbiguousLines
	})
	if limitExceeded || len(ambigLines) > 0 {
		return nil, ambigLines, limitExceeded
	}
	return spans, nil, false
}

// splitNonBlank partitions s into non-blank lines and the blank-line slices
// around them: gaps[0] is leading blanks, gaps[i] sits between lines[i-1] and
// lines[i], and gaps[len(lines)] is trailing blanks.
func splitNonBlank(s string) (lines []string, gaps [][]string) {
	var blanks []string
	for _, l := range splitEditLines(s, "\n") {
		if normalizeWS(l) == "" {
			blanks = append(blanks, l)
			continue
		}
		gaps = append(gaps, blanks)
		blanks = nil
		lines = append(lines, l)
	}
	return lines, append(gaps, blanks)
}

// alignUnchangedLines returns matched (oldIdx, newIdx) anchor pairs via common
// prefix/suffix trimming plus bounded LCS DP over the interior. It reports
// ok=false when the unaligned interior exceeds maxBlankReconcileCells.
func alignUnchangedLines(matchedLines, oldLines, newLines []string) ([][2]int, bool) {
	m, k := len(oldLines), len(newLines)
	same := func(i, j int) bool { return oldLines[i] == newLines[j] || matchedLines[i] == newLines[j] }
	p, s := 0, 0
	for p < m && p < k && same(p, p) {
		p++
	}
	for p+s < m && p+s < k && same(m-1-s, k-1-s) {
		s++
	}
	om, nm := m-p-s, k-p-s
	if om > 0 && nm > 0 && om > maxBlankReconcileCells/nm {
		return nil, false
	}
	anchors := make([][2]int, 0, p+s)
	for i := range p {
		anchors = append(anchors, [2]int{i, i})
	}
	if om > 0 && nm > 0 {
		w := nm + 1
		dp := make([]int, (om+1)*w)
		for i := om - 1; i >= 0; i-- {
			for j := nm - 1; j >= 0; j-- {
				if same(p+i, p+j) {
					dp[i*w+j] = dp[(i+1)*w+j+1] + 1
				} else {
					dp[i*w+j] = max(dp[(i+1)*w+j], dp[i*w+j+1])
				}
			}
		}
		for i, j := 0, 0; i < om && j < nm; {
			if same(p+i, p+j) {
				anchors = append(anchors, [2]int{p + i, p + j})
				i, j = i+1, j+1
			} else if dp[(i+1)*w+j] >= dp[i*w+j+1] {
				i++
			} else {
				j++
			}
		}
	}
	for i := range s {
		anchors = append(anchors, [2]int{m - s + i, k - s + i})
	}
	return anchors, true
}

// reconcileBlankTolerantReplacement aligns unchanged non-blank lines between
// oldString and newString and preserves real file lines and untouched blank
// gaps from matched while honoring explicit blank-line edits in newString. It
// returns ok=false when the unaligned interior exceeds maxBlankReconcileCells.
func reconcileBlankTolerantReplacement(matched, oldString, newString string) (string, bool) {
	mLines, fGaps := splitNonBlank(matched)
	oLines, oGaps := splitNonBlank(oldString)
	nLines, nGaps := splitNonBlank(newString)
	m, k := len(mLines), len(nLines)
	if m != len(oLines) || k == 0 {
		return newString, true
	}
	anchors, ok := alignUnchangedLines(mLines, oLines, nLines)
	if !ok {
		return "", false
	}
	if len(anchors) == 0 {
		return newString, true
	}
	var out []string
	pickGap := func(oi, nj int, preserve bool) []string {
		if preserve && len(oGaps[oi]) == len(nGaps[nj]) {
			return fGaps[oi]
		}
		return nGaps[nj]
	}
	emitNew := func(lo, hi int) {
		for j := lo; j < hi; j++ {
			if j > lo {
				out = append(out, nGaps[j]...)
			}
			out = append(out, nLines[j])
		}
	}
	first, last := anchors[0], anchors[len(anchors)-1]
	out = append(out, nGaps[0]...)
	if first[1] > 0 {
		emitNew(0, first[1])
		out = append(out, pickGap(first[0], first[1], first[0] > 0)...)
	}
	out = append(out, mLines[first[0]])
	for i := 1; i < len(anchors); i++ {
		prevO, prevN := anchors[i-1][0], anchors[i-1][1]
		curO, curN := anchors[i][0], anchors[i][1]
		delCount, insCount := curO-prevO-1, curN-prevN-1
		switch {
		case delCount == 0 && insCount == 0:
			out = append(out, pickGap(curO, curN, true)...)
		case delCount == 0:
			leadGap, trailGap := nGaps[prevN+1], nGaps[curN]
			if len(leadGap) == len(oGaps[curO]) && len(trailGap) == 0 {
				if len(oGaps[curO]) == 0 {
					trailGap = fGaps[curO]
				} else {
					leadGap = fGaps[curO]
				}
			} else if len(trailGap) == len(oGaps[curO]) && len(leadGap) == 0 {
				trailGap = fGaps[curO]
			}
			out = append(out, leadGap...)
			emitNew(prevN+1, curN)
			out = append(out, trailGap...)
		case insCount == 0:
			if len(nGaps[curN]) > 0 || len(oGaps[prevO+1]) > 0 || len(oGaps[curO]) > 0 {
				out = append(out, nGaps[curN]...)
			} else if len(fGaps[prevO+1]) > 0 {
				out = append(out, fGaps[prevO+1]...)
			} else {
				out = append(out, fGaps[curO]...)
			}
		default:
			out = append(out, pickGap(prevO+1, prevN+1, true)...)
			emitNew(prevN+1, curN)
			out = append(out, pickGap(curO, curN, true)...)
		}
		out = append(out, mLines[curO])
	}
	if last[1]+1 < k {
		out = append(out, pickGap(last[0]+1, last[1]+1, last[0]+1 < m)...)
		emitNew(last[1]+1, k)
	}
	out = append(out, nGaps[k]...)
	return strings.Join(out, "\n"), true
}

// normalizeWS collapses all whitespace runs to single spaces and trims ends.
func normalizeWS(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

const (
	nearestRegionMaxLines = 8
	nearestRegionMaxBytes = 2048
	nearestScoreTolerance = 1e-9
)

// NearestEditLine returns the one-based line in lines that best aligns with
// old, or 0 when no candidate is useful. It compares at most the first three
// old lines against a streaming three-line window, folding whitespace and
// punctuation for comparison only. A candidate needs either a first-line
// score of at least 0.5 or a later exact normalized line with a letter or
// digit. The earliest start wins ties, which are reported through tied.
func NearestEditLine(lines iter.Seq[string], old []string) (line int, tied bool) {
	limit := min(len(old), 3)
	if limit == 0 {
		return 0, false
	}
	folded := make([]string, limit)
	blank := make([]bool, limit)
	rescue := make([]bool, limit)
	useful := false
	for i := range limit {
		folded[i] = foldEditLine(old[i])
		if folded[i] == "" {
			blank[i] = true
			continue
		}
		useful = true
		rescue[i] = i > 0 && hasLetterOrDigit(folded[i])
	}
	if !useful {
		return 0, false
	}
	best, bestScore, tied := 0, -1.0, false
	firstBest, firstBestScore, firstTied := 0, -1.0, false
	trailingBestScore := -1.0
	hasExact := false
	evaluate := func(start int, window []string) {
		score, first := 0.0, 0.0
		eligible := false
		firstExact := false
		for j := 0; j < limit && j < len(window); j++ {
			if blank[j] {
				continue
			}
			cur := foldEditLine(window[j])
			if cur == "" {
				continue
			}
			sim := lineSimilarity(cur, folded[j])
			exact := cur == folded[j]
			if j == 0 {
				first = sim
				firstExact = exact
			}
			score += sim
			if exact {
				score++ // exact normalized context outranks substring-only matches
				if rescue[j] {
					eligible = true
				}
			}
		}
		if first < 0.5 && !eligible {
			return
		}
		if firstExact {
			hasExact = true
		}
		if first > 0 {
			switch {
			case score > firstBestScore+nearestScoreTolerance:
				firstBest, firstBestScore, firstTied = start+1, score, false
			case score >= firstBestScore-nearestScoreTolerance:
				firstTied = true
			}
		} else if score > trailingBestScore {
			trailingBestScore = score
		}
		switch {
		case score > bestScore+nearestScoreTolerance:
			best, bestScore, tied = start+1, score, false
		case score >= bestScore-nearestScoreTolerance:
			tied = true
		}
	}
	var ring [3]string
	ringLen, ringStart := 0, 0
	for lineText := range lines {
		if ringLen < 3 {
			ring[ringLen] = lineText
			ringLen++
			if ringLen == 3 {
				evaluate(ringStart, ring[:3])
			}
			continue
		}
		copy(ring[:2], ring[1:])
		ring[2] = lineText
		ringStart++
		evaluate(ringStart, ring[:3])
	}
	first := 0
	if ringLen == 3 {
		first = 1
	}
	for i := first; i < ringLen; i++ {
		evaluate(ringStart+i, ring[i:ringLen])
	}
	if hasExact && firstBest != 0 {
		if trailingBestScore >= firstBestScore-nearestScoreTolerance &&
			trailingBestScore <= firstBestScore+nearestScoreTolerance {
			firstTied = true
		}
		return firstBest, firstTied
	}
	return best, tied
}

// nearestFileRegion returns the bounded file region most similar to
// oldString's aligned lines and, separately, their first positional
// difference. The region is prefixed with the 1-based line number (`L<n>:`)
// so the caller can locate it in the file. Both strings are empty when nothing
// is similar enough to help.
func nearestFileRegion(content, oldString string) (region, detail string) {
	oldLines := splitEditLines(strings.TrimSuffix(oldString, "\n"), "\n")
	wantNewline := strings.HasSuffix(oldString, "\n")
	lineBreakAfter := len(oldLines) > 1 || wantNewline
	if len(oldLines) == 0 {
		return "", ""
	}
	start, tied := NearestEditLine(strings.SplitSeq(content, "\n"), oldLines)
	if start == 0 {
		return "", ""
	}
	displayLimit := min(len(oldLines), nearestRegionMaxLines)
	window := make([]string, 0, displayLimit)
	bytesUsed := 0
	lineNo := 0
	clipped := false
	suppressDetail := false
	byteOffset := 0
	eachLine(content, func(line string) bool {
		lineEnd := byteOffset + len(line)
		byteOffset = lineEnd + 1
		if lineNo < start-1 {
			lineNo++
			return false
		}
		if lineNo >= start-1+displayLimit {
			return true
		}
		size := len(line)
		if len(window) > 0 {
			size++
		}
		if bytesUsed+size > nearestRegionMaxBytes {
			clipped = true
			return true
		}
		lineTerminated := lineEnd < len(content)
		eofSegment := line == "" && !lineTerminated && lineEnd > 0 && content[lineEnd-1] == '\n'
		offset := lineNo - (start - 1)
		if detail == "" && !suppressDetail && offset < len(oldLines) {
			// A requested block can begin at a suffix of the selected line.
			firstLineSuffix := offset == 0 && lineBreakAfter && strings.HasSuffix(line, oldLines[0])
			if !firstLineSuffix {
				usedFold := false
				if offset == 0 && oldLines[0] != "" && line != "" {
					startCol, found, ambiguous := foldedSubstringColumn(line, oldLines[0], lineBreakAfter)
					if ambiguous {
						suppressDetail = true
					} else if found {
						detail = firstDifferenceDetailFrom(lineNo+1, oldLines[0], line, startCol-1, false)
						usedFold = true
					}
				}
				if !usedFold && !suppressDetail {
					if eofSegment && oldLines[offset] != "" {
						detail = firstDifferenceDetail(lineNo+1, oldLines[offset], "", true)
					} else {
						detail = firstDifferenceDetail(lineNo+1, oldLines[offset], line, false)
					}
				}
			}
			if !suppressDetail && detail == "" && (offset < len(oldLines)-1 || wantNewline) && !lineTerminated {
				detail = fmt.Sprintf("first difference at L%d, column %d: wanted %+q, got EOF",
					lineNo+1, utf8.RuneCountInString(line)+1, '\n')
			}
		}
		window = append(window, line)
		bytesUsed += size
		lineNo++
		return false
	})
	if len(window) == displayLimit && len(oldLines) > displayLimit {
		clipped = true
	}
	region = fmt.Sprintf("L%d:", start)
	if len(window) > 0 {
		region += "\n" + strings.Join(window, "\n")
	}
	if clipped {
		region += "\nnearest region clipped; inspect the target in the file instead of copying it"
	}
	if tied {
		region += "\nnearest region tied with another location; inspect the target in the file instead of copying it"
	}
	return region, detail
}

// firstDifferenceDetail compares original lines without folding and reports
// the first differing rune one-based. It distinguishes an end of line from a
// missing line at end of file.
func firstDifferenceDetail(lineNo int, want, got string, eof bool) string {
	return firstDifferenceDetailFrom(lineNo, want, got, 0, eof)
}

func firstDifferenceDetailFrom(lineNo int, want, got string, start int, eof bool) string {
	wantRunes, gotRunes := []rune(want), []rune(got)
	if start > 0 {
		if start < len(gotRunes) {
			gotRunes = gotRunes[start:]
		} else {
			gotRunes = nil
		}
	}
	n := min(len(wantRunes), len(gotRunes))
	for i := range n {
		if wantRunes[i] != gotRunes[i] {
			return fmt.Sprintf("first difference at L%d, column %d: wanted %+q, got %+q", lineNo, start+i+1, wantRunes[i], gotRunes[i])
		}
	}
	column := start + n + 1
	if eof {
		if len(wantRunes) > n {
			return fmt.Sprintf("first difference at L%d, column %d: wanted %+q, got EOF", lineNo, column, wantRunes[n])
		}
		return ""
	}
	if len(wantRunes) > n {
		return fmt.Sprintf("first difference at L%d, column %d: wanted %+q, got end of line", lineNo, column, wantRunes[n])
	}
	if len(gotRunes) > n {
		return fmt.Sprintf("first difference at L%d, column %d: wanted end of line, got %+q", lineNo, column, gotRunes[n])
	}
	return ""
}

// foldEditLine normalizes whitespace and folds punctuation for diagnostic
// comparison only.
func foldEditLine(s string) string {
	norm := normalizeWS(s)
	if norm == "" {
		return ""
	}
	return NormalizeEditPunctuation(norm)
}

func foldLineWithColumns(s string) (string, []int) {
	var b strings.Builder
	var cols []int
	col := 0
	inField := false
	for _, r := range s {
		col++
		if unicode.IsSpace(r) {
			inField = false
			continue
		}
		if !inField {
			if b.Len() > 0 {
				b.WriteByte(' ')
				cols = append(cols, col)
			}
			inField = true
		}
		folded := NormalizeEditPunctuation(string(r))
		b.WriteString(folded)
		for range folded {
			cols = append(cols, col)
		}
	}
	return b.String(), cols
}

func foldedSubstringColumn(line, want string, atLineEnd bool) (int, bool, bool) {
	fWant := foldEditLine(want)
	if fWant == "" {
		return 0, false, false
	}
	fLine, cols := foldLineWithColumns(line)
	if fLine == "" {
		return 0, false, false
	}
	var runes int
	if atLineEnd && strings.HasSuffix(fLine, fWant) {
		runes = utf8.RuneCountInString(fLine[:len(fLine)-len(fWant)])
	} else {
		count := strings.Count(fLine, fWant)
		switch {
		case count == 1:
			idx := strings.Index(fLine, fWant)
			runes = utf8.RuneCountInString(fLine[:idx])
		case count > 1:
			return 0, false, true
		default:
			start, ok := foldedPrefixStart(fLine, fWant)
			if !ok {
				return 0, false, true
			}
			runes = start
		}
	}
	wantHasLeading := leadingWhitespace(want) != ""
	if runes == 0 {
		if wantHasLeading || leadingWhitespace(line) == leadingWhitespace(want) {
			return 1, true, false
		}
	} else if wantHasLeading {
		return 0, false, true
	}
	if runes >= len(cols) {
		return 0, false, false
	}
	return cols[runes], true, false
}

// foldedPrefixStart finds the rune offset of the longest surviving prefix of
// fWant in fLine when that prefix identifies a unique start. A match at the
// line beginning is accepted as an established column-one comparison.
func foldedPrefixStart(fLine, fWant string) (int, bool) {
	wantRunes, lineRunes := []rune(fWant), []rune(fLine)
	startLCP := 0
	for startLCP < len(wantRunes) && startLCP < len(lineRunes) && wantRunes[startLCP] == lineRunes[startLCP] {
		startLCP++
	}
	lo, hi, best := 1, len(wantRunes), 0
	for lo <= hi {
		mid := (lo + hi) / 2
		if strings.Contains(fLine, string(wantRunes[:mid])) {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if startLCP > 0 && startLCP >= best {
		return 0, true
	}
	if best < 2 {
		return 0, false
	}
	prefix := string(wantRunes[:best])
	if strings.Count(fLine, prefix) != 1 {
		return 0, false
	}
	idx := strings.Index(fLine, prefix)
	return utf8.RuneCountInString(fLine[:idx]), true
}

func leadingWhitespace(s string) string {
	rest := strings.TrimLeftFunc(s, unicode.IsSpace)
	return s[:len(s)-len(rest)]
}

func hasLetterOrDigit(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	})
}

var editPunctuationReplacer = strings.NewReplacer(
	"\u2018", "'", "\u2019", "'", // left/right single quote
	"\u201C", "\"", "\u201D", "\"", // left/right double quote
	"\u2013", "-", "\u2014", "-", // en-dash, em-dash
	"\u2026", "...", // ellipsis
	"\u00A0", " ", // non-breaking space
)

// NormalizeEditPunctuation folds common typographic punctuation to ASCII for
// diagnostic comparison and existing patch matching, never for stored text.
func NormalizeEditPunctuation(s string) string {
	return editPunctuationReplacer.Replace(s)
}

// lineSimilarity scores two whitespace-normalized lines in [0,1]: 1.0 when one
// contains the other (the partial-line case), otherwise the Jaccard overlap of
// their space-separated tokens.
func lineSimilarity(a, b string) float64 {
	if a == "" || b == "" {
		return 0
	}
	if strings.Contains(a, b) || strings.Contains(b, a) {
		return 1
	}
	sa, sb := wordSet(a), wordSet(b)
	inter := 0
	for w := range sa {
		if sb[w] {
			inter++
		}
	}
	union := len(sa) + len(sb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// wordSet returns the set of space-separated tokens in s.
func wordSet(s string) map[string]bool {
	m := make(map[string]bool)
	for w := range strings.FieldsSeq(s) {
		m[w] = true
	}
	return m
}
