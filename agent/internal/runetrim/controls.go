package runetrim

import (
	"strings"
	"unicode"
)

// StripTextControls removes every control character except the newline that
// gives paragraph structure from text bound for a terminal or a display
// surface.
func StripTextControls(text string) string {
	if !strings.ContainsFunc(text, isTextControl) {
		return text
	}
	var stripped strings.Builder
	stripped.Grow(len(text))
	for _, r := range text {
		switch {
		case r == '\n':
			stripped.WriteRune(r)
		case r == '\r':
			// Dropped rather than spaced: a CRLF pair must not leave a trailing
			// space behind on the line.
		case unicode.IsControl(r) && unicode.IsSpace(r):
			// A whitespace control (tab, NEL (U+0085), vertical tab) keeps words
			// apart as a space instead of gluing them together.
			stripped.WriteByte(' ')
		case unicode.IsControl(r):
			// Every other control goes.
		default:
			stripped.WriteRune(r)
		}
	}
	return stripped.String()
}

// isTextControl reports whether r is a control character that must not survive
// into re-served text: every control except the newline.
func isTextControl(r rune) bool {
	return unicode.IsControl(r) && r != '\n'
}
