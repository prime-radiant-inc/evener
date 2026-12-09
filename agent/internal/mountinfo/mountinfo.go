// Package mountinfo decodes the escape format /proc/self/mountinfo applies to
// path fields.
package mountinfo

import "strings"

// fieldEscapes is the kernel's path-field escape table: mountinfo stores
// space, tab, newline, and backslash as the three-digit octal escapes \040,
// \011, \012, and \134, and escapes nothing else.
var fieldEscapes = strings.NewReplacer(
	`\040`, " ",
	`\011`, "\t",
	`\012`, "\n",
	`\134`, `\`,
)

// Unescape decodes one escaped mountinfo path field. Any backslash sequence
// the kernel does not emit is literal data and passes through untouched. A
// replacer works in a single left-to-right pass and never re-reads its own
// output, so a decoded backslash cannot be mistaken for the start of another
// escape: a path storing the literal text "\040" arrives as "\134040" and
// keeps its tail.
func Unescape(value string) string {
	return fieldEscapes.Replace(value)
}
