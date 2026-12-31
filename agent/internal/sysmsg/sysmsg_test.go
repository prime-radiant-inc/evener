package sysmsg

import (
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func TestSystemNotification(t *testing.T) {
	t.Parallel()
	got := Notification("hello")
	want := "<system-notification>hello</system-notification>"
	if got != want {
		t.Fatalf("Notification = %q, want %q", got, want)
	}
	if got, want := Notification(""), "<system-notification></system-notification>"; got != want {
		t.Fatalf("Notification(empty) = %q, want %q", got, want)
	}
	if got, want := Notification(`<x a="b">&`), `<system-notification><x a="b">&</system-notification>`; got != want {
		t.Fatalf("Notification(raw) = %q, want %q", got, want)
	}
}

func TestSystemNotificationf(t *testing.T) {
	t.Parallel()
	got := Notification(fmt.Sprintf("dir: %q", "/tmp/skill"))
	want := `<system-notification>dir: "/tmp/skill"</system-notification>`
	if got != want {
		t.Fatalf("Notification(Sprintf) = %q, want %q", got, want)
	}
}

// TestSystemNotificationFilteredByApptranscriptRoundTrip pins the
// producer-to-filter contract observably: a machinery-flagged part built
// from the same tags the producer writes is classified as machinery by
// apptranscript's reload projection (filtered out) while the user's own
// prose in the same message survives — and an UNFLAGGED part carrying the
// same block verbatim survives too, because it is indistinguishable from a
// user pasting the block, which is exactly why filtering matches the flag,
// not the text. The shared constants (llm) make tag drift a compile error,
// and IsMachineryNotificationText keeps the producer's blocks recognizable
// to the transcript migration for entries written before the flag existed.
func TestSystemNotificationFilteredByApptranscriptRoundTrip(t *testing.T) {
	t.Parallel()
	notification := Notification(fmt.Sprintf("stored at %q", "/state/attachments/shot.png"))
	if !llm.IsMachineryNotificationText(notification) {
		t.Fatalf("Notification output %q must stay recognizable machinery text for the pre-flag transcript migration", notification)
	}
	prose := "check this screenshot"
	msg := llm.Message{Content: []llm.ContentPart{
		llm.MachineryText(notification),
		{Kind: llm.ContentText, Text: prose},
	}}
	if got := apptranscript.UserFacingTextForTurn(msg, false); got != prose {
		t.Fatalf("UserFacingTextForTurn round trip = %q, want the prose to survive with the flagged machinery part filtered out", got)
	}
	pasted := llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentText, Text: notification}}}
	if got := apptranscript.UserFacingTextForTurn(pasted, false); got != notification {
		t.Fatalf("UserFacingTextForTurn on a verbatim paste = %q, want the user's own block to survive", got)
	}
}

func TestSystemReminder(t *testing.T) {
	t.Parallel()
	got := Reminder("nudge")
	want := "<system-reminder>nudge</system-reminder>"
	if got != want {
		t.Fatalf("Reminder = %q, want %q", got, want)
	}
	if got, want := Reminder(""), "<system-reminder></system-reminder>"; got != want {
		t.Fatalf("Reminder(empty) = %q, want %q", got, want)
	}
	if got, want := Reminder(`<x a="b">&`), `<system-reminder><x a="b">&</system-reminder>`; got != want {
		t.Fatalf("Reminder(raw) = %q, want %q", got, want)
	}
}

func TestSystemReminderf(t *testing.T) {
	t.Parallel()
	got := Reminder(fmt.Sprintf("depth ~%d", 3))
	want := "<system-reminder>depth ~3</system-reminder>"
	if got != want {
		t.Fatalf("Reminder(Sprintf) = %q, want %q", got, want)
	}
}

func TestSystemReminderBlock(t *testing.T) {
	t.Parallel()
	got := ReminderBlock("inner content")
	if !strings.HasPrefix(got, ReminderOpen) {
		t.Fatalf("missing opening tag+newline: %q", got)
	}
	if !strings.HasSuffix(got, ReminderClose) {
		t.Fatalf("missing closing tag: %q", got)
	}
	if !strings.Contains(got, "inner content") {
		t.Fatalf("missing inner content: %q", got)
	}
	if got, want := ReminderBlock(""), "<SYSTEM-REMINDER>\n\n</SYSTEM-REMINDER>"; got != want {
		t.Fatalf("ReminderBlock(empty) = %q, want %q", got, want)
	}
	if got, want := ReminderBlock(`<x a="b">&`), "<SYSTEM-REMINDER>\n<x a=\"b\">&\n</SYSTEM-REMINDER>"; got != want {
		t.Fatalf("ReminderBlock(raw) = %q, want %q", got, want)
	}
}

func TestSystemReminderBlock_TrailingNewline(t *testing.T) {
	t.Parallel()
	// Inner content that already ends with \n should not get a doubled newline.
	got := ReminderBlock("line1\n")
	want := "<SYSTEM-REMINDER>\nline1\n</SYSTEM-REMINDER>"
	if got != want {
		t.Fatalf("ReminderBlock = %q, want %q", got, want)
	}
}

func TestSystemReminderBlockBuilder(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString(ReminderOpen)
	b.WriteString("task: do thing\n")
	b.WriteString(ReminderClose)
	got := b.String()
	want := "<SYSTEM-REMINDER>\ntask: do thing\n</SYSTEM-REMINDER>"
	if got != want {
		t.Fatalf("builder result = %q, want %q", got, want)
	}
	// Closing a builder adds no newline; ReminderBlock is the helper that
	// ensures one before the closing tag.
	b.Reset()
	b.WriteString(ReminderOpen)
	b.WriteString("task: do thing")
	b.WriteString(ReminderClose)
	if got, want := b.String(), "<SYSTEM-REMINDER>\ntask: do thing</SYSTEM-REMINDER>"; got != want {
		t.Fatalf("builder without trailing newline = %q, want %q", got, want)
	}
	if got, want := ReminderBlock("task: do thing"), "<SYSTEM-REMINDER>\ntask: do thing\n</SYSTEM-REMINDER>"; got != want {
		t.Fatalf("ReminderBlock(no trailing newline) = %q, want %q", got, want)
	}
}
