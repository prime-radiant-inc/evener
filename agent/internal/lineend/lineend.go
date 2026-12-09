// Package lineend normalizes text line endings, so every reader in the agent
// agrees on what a line is.
package lineend

import "strings"

// Normalize turns each CRLF and lone CR line ending in text into LF. Text with
// no carriage return comes back unchanged, without a copy. Use it for
// authored text, where any CR form may be a line ending.
func Normalize(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

// NormalizeCRLF folds each CRLF pair into LF and leaves every other carriage
// return alone. Use it for command output, where the emitter owns the line
// structure: a lone CR is content (git allows the byte in paths and commit
// subjects), so counts and spans parsed from the stream stay indexed against
// the emitter's lines.
func NormalizeCRLF(text string) string {
	return strings.ReplaceAll(text, "\r\n", "\n")
}
