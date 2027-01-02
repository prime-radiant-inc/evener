package agent

import (
	"fmt"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Every producer that manufactures machinery notification content for a
// persisted message must set the part's Machinery flag at construction:
// display-side filtering (apptranscript.UserFacingTextForTurn) matches the flag
// alone, so an unflagged machinery note would leak into reloaded bubbles —
// and an unflagged exact-block part is indistinguishable from a user pasting
// the same block verbatim. These tests pin each producer site.

// TestSteeringMessageToLLMFlagsNotificationText: notification-kind steering
// (e.g. the cancelled-callback-watches restart notice) is session machinery;
// human steering text is the user's own words and must stay unflagged.
func TestSteeringMessageToLLMFlagsNotificationText(t *testing.T) {
	t.Parallel()
	notice := steeringMessage{
		Text: jobmgr.CallbackWatchesCancelledAtRestartMessage,
		Kind: events.SteeringKindNotification,
	}
	msg := (&Session{}).steeringMessageToLLM(notice)
	if len(msg.Content) != 1 || msg.Content[0].Kind != llm.ContentText {
		t.Fatalf("notification steering parts=%+v, want one text part", msg.Content)
	}
	if !msg.Content[0].Machinery {
		t.Fatalf("notification steering text must be flagged as machinery: %+v", msg.Content[0])
	}

	human := steeringMessage{Text: "look at this", Source: "user"}
	humanMsg := (&Session{}).steeringMessageToLLM(human)
	if len(humanMsg.Content) != 1 {
		t.Fatalf("human steering parts=%+v", humanMsg.Content)
	}
	if humanMsg.Content[0].Machinery {
		t.Fatal("human steering text must not be flagged as machinery")
	}
}

// TestSkillDeliveryMessageKeepsNoteAndBodyInOneFlaggedPart: the
// changed-on-disk carrier is one machinery-flagged part carrying the note
// and the body concatenated exactly as before, so the wire text stays
// byte-identical on every adapter — including chatcompletions'
// textFromParts, which joins separate text parts with an extra newline.
func TestSkillDeliveryMessageKeepsNoteAndBodyInOneFlaggedPart(t *testing.T) {
	t.Parallel()
	note := sysmsg.Notification(fmt.Sprintf("Skill %q changed on disk since its earlier activation; the complete current instructions follow.", "brioche"))
	body := "# Brioche skill\nButter the pan."
	msg := skillDeliveryMessage(note, body)
	if len(msg.Content) != 1 {
		t.Fatalf("parts=%+v, want the note and body in one part", msg.Content)
	}
	if msg.Content[0].Text != note+"\n\n"+body || !msg.Content[0].Machinery {
		t.Fatalf("carrier part=%+v, want the flagged concatenation note+\\n\\n+body", msg.Content[0])
	}
	if got, want := msg.Text(), note+"\n\n"+body; got != want {
		t.Fatalf("model-facing text changed: got %q, want %q", got, want)
	}

	plain := skillDeliveryMessage("", body)
	if len(plain.Content) != 1 || plain.Content[0].Text != body || plain.Content[0].Machinery {
		t.Fatalf("empty-note parts=%+v, want one ordinary unflagged body part", plain.Content)
	}
	if plain.Text() != body {
		t.Fatalf("empty-note text=%q, want the body verbatim", plain.Text())
	}
}

// TestRecordSkillReloadNotificationFlagsNotice: the reload explanations
// (failure, reuse, context-budget) are block-wrapped machinery; the
// recorded turn must flag its part.
func TestRecordSkillReloadNotificationFlagsNotice(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	notice := skillReloadReuseNotification("brioche")
	outcome := schema.SkillActivationOutcome{Status: "failed"}
	if err := s.recordSkillReloadNotification(notice, outcome, nil); err != nil {
		t.Fatalf("recordSkillReloadNotification: %v", err)
	}
	s.mu.Lock()
	last := s.history[len(s.history)-1]
	s.mu.Unlock()
	if len(last.Message.Content) != 1 || !last.Message.Content[0].Machinery {
		t.Fatalf("recorded reload notice part=%+v, want one flagged machinery part", last.Message.Content)
	}
	if last.Message.Text() != notice {
		t.Fatalf("recorded text=%q, want the notice verbatim", last.Message.Text())
	}
}
