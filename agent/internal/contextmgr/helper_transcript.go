package contextmgr

import "strings"

// helperEntry renders one entry of the conversation a helper model's prompt
// carries (the compaction summarizer, its partner-message condenser, and the
// session-log fork summarizer): a "### label" heading over the body in a fence
// the body cannot close. Only the harness writes the heading, and the label is
// flattened to one line, so no body text or model-chosen label can start an
// entry of its own and read as the person's message.
func helperEntry(label, body string) string {
	var b strings.Builder
	b.WriteString("### ")
	b.WriteString(strings.Join(strings.Fields(label), " "))
	b.WriteString("\n\n")
	writeMarkdownFence(&b, body)
	return b.String()
}
