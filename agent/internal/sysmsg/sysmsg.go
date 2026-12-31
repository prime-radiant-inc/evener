// Package sysmsg formats the system direction the session writes into the
// model's context, so the agent package and the compaction it delegates to
// write it the same way.
package sysmsg

import (
	"fmt"
	"strings"

	"primeradiant.com/evener/llm"
)

// PluralizedUnit formats a count for a model notice, adding an s unless n is 1.
func PluralizedUnit(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// Notification wraps msg in a <system-notification> faux-XML block for
// one-way notifications to the model that are not steering messages —
// e.g. tool-output context like a skill's directory path, or a
// callback-cancellation notice. The tags come from llm's exported
// constants — the same spelling the transcript migration recognizes for
// entries written before part flags existed — so the producer and the
// migration cannot drift apart. Parts manufactured from these blocks for
// persisted messages must also carry the Machinery flag; apptranscript's
// reloaded-bubble filter matches the flag alone.
func Notification(msg string) string {
	return llm.SystemNotificationOpenTag + msg + llm.SystemNotificationCloseTag
}

// Reminder wraps msg in a <system-reminder> faux-XML block for terse,
// single-line notices delivered as tool output — e.g. the self-influence
// breaker's disengagement nudge. This is distinct from ReminderBlock, which
// wraps multi-line steering content in uppercase <SYSTEM-REMINDER> tags.
func Reminder(msg string) string {
	return "<system-reminder>" + msg + "</system-reminder>"
}

// ReminderBlock wraps inner content in a multi-line <SYSTEM-REMINDER>
// faux-XML block, for direction the model treats as coming from the system
// rather than the conversation: task reminders, the interrupt marker, and
// compaction's note on partner messages it summarized.
func ReminderBlock(inner string) string {
	var b strings.Builder
	b.WriteString(reminderOpen)
	b.WriteString(inner)
	if !strings.HasSuffix(inner, "\n") {
		b.WriteString("\n")
	}
	b.WriteString(reminderClose)
	return b.String()
}

// The tags around a ReminderBlock, the opening one with its newline.
const (
	reminderOpen  = "<SYSTEM-REMINDER>\n"
	reminderClose = "</SYSTEM-REMINDER>"
)

// IsReminderBlock reports whether text is exactly one ReminderBlock.
func IsReminderBlock(text string) bool {
	return strings.HasPrefix(text, reminderOpen) && strings.HasSuffix(text, reminderClose) &&
		strings.Count(text, reminderClose) == 1
}
