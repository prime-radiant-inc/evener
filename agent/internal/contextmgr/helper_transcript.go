package contextmgr

import "strings"

// helperEntry renders one entry of the conversation a helper model's prompt
// carries (the compaction summarizer, its partner-message condenser, the note
// elicitor, and the session-log fork summarizer): a "### label" heading over the body in a fence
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

// inputEntryLabel is the heading of an input entry in a helper prompt: the
// person's own message reads as "User", which the summary prompts quote
// permissions from, and an input an agent wrote reads under the agent-message
// heading the checkpoint uses for it.
func inputEntryLabel(agentAuthored bool) string {
	if agentAuthored {
		return checkpointAgentAuthoredHeading
	}
	return "User"
}
