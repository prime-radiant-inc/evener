package transcriptview

import (
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/mdfence"
	"primeradiant.com/evener/agent/internal/runetrim"
)

// writeResultBody renders a tool result body verbatim inside a fenced code block,
// with the standard head+tail truncation. It is the plain path used for "call not
// shown" results; writeToolResultBody adds the legible JSON/job forms on top.
func writeResultBody(b *strings.Builder, content any, full bool) {
	writeFencedBody(b, fmt.Sprint(content), full)
}

// writeFencedBody truncates body (head+tail unless full) and writes it inside an
// adaptive backtick fence. When full is false and the body exceeds
// resultBodyWholeMax non-empty lines, it is head+tail truncated with an exact
// elision marker. Spec §Tool Result Truncation.
//
// The wrapping fence length adapts to the body (CommonMark fenced-code rule): a
// result body can itself contain a ``` fence (e.g. read_file/shell output of
// Markdown or fenced source). A fixed three-backtick wrapper would be closed
// early by the inner fence, truncating the rendered evidence. We therefore use a
// fence at least one backtick longer than the longest backtick run in the body.
func writeFencedBody(b *strings.Builder, body string, full bool) {
	body = truncateBody(body, full)
	fence := mdfence.Pick(body)
	fmt.Fprintf(b, "  %s\n", fence)
	b.WriteString(body)
	fmt.Fprintf(b, "  %s\n", fence)
}

// truncateBody returns the indented body text for a result code block. Empty
// lines are dropped (the truncation unit is the non-empty line, so head/tail
// selection and the elided count stay self-consistent). When full is false,
// every line is width-clamped to resultLineMaxRunes before head+tail selection.
// When there are more than resultBodyWholeMax non-empty lines (after clamping),
// the middle is elided with an exact "... [N lines elided] ..." marker
// (N = total − shown). Each emitted line is indented two spaces to sit under
// the "- [status]" card line. Full renders are verbatim (no clamping, no elision).
func truncateBody(body string, full bool) string {
	lines := nonEmptyLines(body)
	total := len(lines)
	if full {
		return indentLines(lines)
	}
	lines = clampLineWidths(lines)
	if total <= resultBodyWholeMax {
		return indentLines(lines)
	}
	head := lines[:resultHeadLines]
	tail := lines[total-resultTailLines:]
	elided := total - resultHeadLines - resultTailLines
	var b strings.Builder
	b.WriteString(indentLines(head))
	fmt.Fprintf(&b, "  ... [%d lines elided] ...\n", elided)
	b.WriteString(indentLines(tail))
	return b.String()
}

// clampLineWidths returns a copy of lines where each line is truncated to at
// most resultLineMaxRunes runes. Lines that fit are passed through unchanged.
func clampLineWidths(lines []string) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = runetrim.TruncRunes(line, resultLineMaxRunes)
	}
	return out
}

// nonEmptyLines splits s into its non-empty (after trimming) lines.
func nonEmptyLines(s string) []string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// indentLines joins lines with a two-space prefix and trailing newline each.
func indentLines(lines []string) string {
	var b strings.Builder
	for _, line := range lines {
		b.WriteString("  ")
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}
