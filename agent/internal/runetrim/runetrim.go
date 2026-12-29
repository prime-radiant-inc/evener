// Package runetrim realigns byte slices that were cut at an arbitrary offset so
// the cut edge does not fall inside a UTF-8 rune. Job output is windowed by raw
// byte offset — the live and closed-file tail/head readers, the retention
// pruner — and a window whose edge lands mid-rune renders as a replacement
// character.
//
// Job output is not required to be UTF-8 (binary logs are legal), so both trims
// are conservative: they drop only the bytes a cut could have orphaned. The
// caller applies them to ITS OWN cuts alone; an edge that is the file's own
// first or last byte passes through untouched.
package runetrim

import (
	"strings"
	"unicode/utf8"
)

// TrimTrailingPartial drops an incomplete UTF-8 sequence left dangling at the
// END of a byte slice cut at an arbitrary offset, so slicing valid UTF-8 output
// never yields an invalid tail fragment. The final sequence goes whenever it
// does not decode as one whole rune — an orphaned prefix like 0xF0 0x9F, and
// equally a byte that could never open a rune at all.
func TrimTrailingPartial(b []byte) []byte {
	i := len(b) - 1
	for i >= 0 && !utf8.RuneStart(b[i]) {
		i--
	}
	if i < 0 {
		return b
	}
	if r, size := utf8.DecodeRune(b[i:]); r == utf8.RuneError && size == 1 {
		return b[:i]
	}
	return b
}

func trimLeadingPartial[S ~string | ~[]byte](s S) S {
	i := 0
	for i < len(s) && i < utf8.UTFMax-1 && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

// TrimLeadingPartial drops UTF-8 continuation bytes left dangling at the START
// of a byte slice cut at an arbitrary offset. It drops at most three: that is the
// longest continuation run a 4-byte rune can leave behind a cut, so output that
// is not UTF-8 at all keeps every byte past that bound instead of having a whole
// run of 0x80-0xBF bytes eaten.
func TrimLeadingPartial(b []byte) []byte {
	return trimLeadingPartial(b)
}

// TrimLeadingPartialString is TrimLeadingPartial for a string slice, avoiding a
// round-trip through []byte.
func TrimLeadingPartialString(s string) string {
	return trimLeadingPartial(s)
}

// cutAtMost bounds s to at most maxBytes bytes without splitting a rune: when
// the limit lands inside a rune, the cut walks back to that rune's start. A
// stray continuation run — bytes that decode as no rune's tail, as in
// non-UTF-8 output — is dropped whole, but a rune that fits before it is kept.
func cutAtMost[S ~string | ~[]byte](s S, maxBytes int) S {
	if len(s) <= maxBytes {
		return s
	}
	at := max(maxBytes, 0)
	for at > 0 && !utf8.RuneStart(s[at]) {
		at--
	}
	// The walk can stop on a rune that still fits: when the budget edge lands
	// in a stray continuation run (no lead byte precedes those bytes to stop
	// it earlier), the rune before the run is complete inside the budget and
	// belongs in the output, ASCII or multi-byte alike. Keep it when it
	// decodes whole. A straddling rune fails that decode inside the budget and
	// is dropped as before.
	if at < maxBytes {
		// DecodeRuneInString takes a concrete type, and only the first UTFMax
		// bytes of the candidate rune can be inside the budget anyway.
		end := min(at+utf8.UTFMax, maxBytes)
		if r, size := utf8.DecodeRuneInString(string(s[at:end])); r != utf8.RuneError || size > 1 {
			at += size
		}
	}
	return s[:at]
}

// Cut bounds s to at most maxBytes bytes without splitting a rune: when the
// limit lands inside a rune, the cut walks back to that rune's start.
func Cut(s string, maxBytes int) string {
	return cutAtMost(s, maxBytes)
}

// CutBytes is Cut for byte slices, so byte-oriented callers share one set of
// boundary semantics. maxBytes <= 0 yields nil rather than an empty slice: a
// zero budget reads as no content, never an empty token, at the call sites
// that display it.
func CutBytes(raw []byte, maxBytes int) []byte {
	if maxBytes <= 0 {
		return nil
	}
	return cutAtMost(raw, maxBytes)
}

// OneLine turns newlines into spaces and drops carriage returns so a summary
// never breaks its one-line card.
func OneLine(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", "")
}

// TruncRunes truncates s to at most limit runes, appending an ellipsis when
// truncated.
func TruncRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "…"
}

// FirstLineClamp returns the first non-empty line of s with internal whitespace
// flattened, then clamps it to limit runes with a trailing ellipsis.
func FirstLineClamp(s string, limit int) string {
	firstLine := ""
	for line := range strings.SplitSeq(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			firstLine = strings.Join(fields, " ")
			break
		}
	}
	if firstLine == "" {
		return ""
	}
	runes := []rune(firstLine)
	if len(runes) <= limit {
		return firstLine
	}
	return string(runes[:limit]) + "…"
}
