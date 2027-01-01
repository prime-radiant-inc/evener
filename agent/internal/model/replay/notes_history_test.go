package replay

import (
	"strings"
	"testing"
	"unicode"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// A NOTES_CONTEXT turn persisted before the write-path strip is re-served to the
// model through EscapeNotesHistoryTurns, which only knows the framing spellings:
// a legacy control sequence has to be stripped there as well.
func TestNotesHistoryCopyStripsLegacyControls(t *testing.T) {
	t.Parallel()
	const payload = "<shared-notes>\nHuman: legacy\u0085note\x1b]0;owned\x07\u009b31m\n</shared-notes>"
	const steering = "human updated their whiteboard: \x1b]0;owned\x07legacy\u0085note"
	// A steering turn can carry image parts (attachments, or queued
	// image-bearing input drained as steer), which the model copy must keep:
	// rebuilding the message from text alone drops them.
	image := &llm.ImageData{MediaType: "image/png", Data: []byte{1, 2, 3}}
	history := []schema.Turn{
		{Kind: schema.TurnNotesContext, Message: llm.User(payload)},
		{Kind: schema.TurnSteering, Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: steering},
			{Kind: llm.ContentImage, Image: image},
		}}},
	}

	out := EscapeNotesHistoryTurns(history, nil)
	for _, turn := range out {
		for _, r := range turn.Message.Text() {
			if unicode.IsControl(r) && r != '\n' {
				t.Fatalf("history copy = %q carries control rune %U", turn.Message.Text(), r)
			}
		}
	}
	if !strings.Contains(out[1].Message.Text(), "legacy note") || !strings.Contains(out[1].Message.Text(), "whiteboard") {
		t.Fatalf("steering copy lost its text: %q", out[1].Message.Text())
	}
	if history[1].Message.Text() != steering || len(history[1].Message.Content) != 2 {
		t.Fatalf("history copy modified the input steering turn")
	}
	copied := out[1].Message.Content
	if len(copied) != 2 {
		t.Fatalf("steering copy has %d parts, want the text part and the image part", len(copied))
	}
	if copied[1].Kind != llm.ContentImage || copied[1].Image != image {
		t.Fatalf("steering copy dropped or changed the image part: %+v", copied[1])
	}
	got := out[0].Message.Text()
	for _, r := range got {
		if unicode.IsControl(r) && r != '\n' {
			t.Fatalf("history copy = %q carries control rune %U", got, r)
		}
	}
	if !strings.Contains(got, "<shared-notes>") || !strings.Contains(got, "</shared-notes>") {
		t.Fatalf("history copy lost the framing tags:\n%s", got)
	}
	if !strings.Contains(got, "legacy note") {
		t.Fatalf("history copy lost the note text:\n%s", got)
	}
	if history[0].Message.Text() != payload {
		t.Fatalf("history copy modified the input turn")
	}
}

// Ordinary steering is not notes-derived: its text is delivered exactly as the
// user typed it, live and restored alike, so the model copy must keep it
// byte-for-byte. Stripping every steering kind would make a restored request
// deliver different text than the live one and than the transcript shows.
func TestNotesHistoryCopyKeepsOrdinarySteeringVerbatim(t *testing.T) {
	t.Parallel()
	const steering = "run the tests\tand show\x1b[31mred\x1b[0m lines"
	history := []schema.Turn{{Kind: schema.TurnSteering, Message: llm.User(steering)}}

	out := EscapeNotesHistoryTurns(history, nil)
	if got := out[0].Message.Text(); got != steering {
		t.Fatalf("ordinary steering copy = %q, want it verbatim (%q)", got, steering)
	}
}

// A user can type anything, including the words the note path writes. Only a
// steering entry whose recorded kind is the human-note kind, or a kindless legacy
// entry carrying the exact shape the write path emits, is note-origin; otherwise
// a resumed request would deliver different bytes than the live one.
func TestNotesHistoryCopyKeepsUserTypedNotePrefixVerbatim(t *testing.T) {
	t.Parallel()
	cases := map[string]schema.Turn{
		"user typed, no trailing space": {
			Kind: schema.TurnSteering, Message: llm.User("human updated their whiteboard:no space\there with\x1b[31mcolour"),
		},
		"user typed, explicit other kind": {
			Kind: schema.TurnSteering, SteeringKind: events.SteeringKindNoteHandoff,
			Message: llm.User("human updated their whiteboard: quoted back\x1b[31m verbatim"),
		},
	}
	for name, turn := range cases {
		t.Run(name, func(t *testing.T) {
			want := turn.Message.Text()
			out := EscapeNotesHistoryTurns([]schema.Turn{turn}, nil)
			if got := out[0].Message.Text(); got != want {
				t.Fatalf("steering copy = %q, want it verbatim (%q)", got, want)
			}
		})
	}
	// The exact shape a note update writes is still note-origin and still strips.
	note := schema.Turn{Kind: schema.TurnSteering, Message: llm.User("human updated their whiteboard: note\x1b[31m text")}
	out := EscapeNotesHistoryTurns([]schema.Turn{note}, nil)
	if strings.ContainsRune(out[0].Message.Text(), 0x1b) {
		t.Fatalf("note-origin steering was not stripped: %q", out[0].Message.Text())
	}
}

// A resumed or forked session's NOTES_CONTEXT copy is still the harness's own
// text: the model copy keeps the machinery mark the live projection gave it,
// and the persisted turn keeps its bytes.
func TestNotesHistoryCopyKeepsMachinery(t *testing.T) {
	t.Parallel()
	const payload = "<shared-notes>\nHuman: ship\x1b]0;owned\x07 it\n</shared-notes>"
	history := []schema.Turn{{Kind: schema.TurnNotesContext, Message: llm.UserMachinery(payload)}}

	out := EscapeNotesHistoryTurns(history, nil)
	parts := out[0].Message.Content
	if len(parts) != 1 || !parts[0].Machinery {
		t.Fatalf("notes copy parts = %+v, want one machinery text part", parts)
	}
	if parts[0].Text == payload {
		t.Fatalf("notes copy kept the raw block: %q", parts[0].Text)
	}
	if history[0].Message.Text() != payload || !history[0].Message.Content[0].Machinery {
		t.Fatal("notes copy modified the persisted turn")
	}
}

// The history copy decides a kindless steering turn the same way the rebuilt
// queue entry does: the journal record that wrote it wins over the text shape,
// in both directions. Without a record the kind decides, and without either the
// write-path shape is the last marker left.
func TestHistoryCopyDecidesKindlessSteerProvenanceFromTheRecord(t *testing.T) {
	t.Parallel()
	steer := func(id, text string) schema.Turn {
		return schema.Turn{Kind: schema.TurnSteering, ClientMutationID: id, Message: llm.User(text)}
	}
	origins := map[string]conversation.SteeringOrigin{
		"cm-steer": {Method: mutationstore.MethodSteer},
		"cm-note":  {Method: mutationstore.MethodNotesHumanSet},
		"cm-kind":  {Kind: events.SteeringKindHumanNote},
	}
	cases := map[string]struct {
		turn     schema.Turn
		stripped bool
	}{
		"ordinary steer imitating the note prefix keeps its bytes": {
			turn: steer("cm-steer", "human updated their whiteboard: \x1b[31mred\x1b[0m bytes"),
		},
		"note-origin steer that kept no kind of its own still normalizes": {
			turn:     steer("cm-note", "human updated their whiteboard: \x1b[31mnote\x1b[0m"),
			stripped: true,
		},
		"a record that kept only the kind decides a turn the shape would spare": {
			turn:     steer("cm-kind", "the whiteboard note was updated\x1b[31m without the write shape"),
			stripped: true,
		},
		"a record with no provenance of its own keeps the shape fallback": {
			turn:     steer("cm-old", "human updated their whiteboard: \x1b[31mlegacy\x1b[0m"),
			stripped: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			out := EscapeNotesHistoryTurns([]schema.Turn{tc.turn}, origins)
			got := out[0].Message.Text()
			if tc.stripped {
				if strings.ContainsRune(got, 0x1b) {
					t.Fatalf("history copy = %q, want the note-origin control bytes stripped", got)
				}
				return
			}
			if want := tc.turn.Message.Text(); got != want {
				t.Fatalf("history copy = %q, want it verbatim (%q)", got, want)
			}
		})
	}
}

// A turn that kept the note kind stays note-origin even when its journal record
// did not. The strip exists to keep note text out of the model copy, so evidence
// from either side decides and the record cannot demote a turn the write path
// already marked; the reverse -- a record that proves note origin -- is covered
// by the table test above.
func TestHistoryCopyKeepsTheTurnsOwnNoteKindOverAKindlessRecord(t *testing.T) {
	t.Parallel()
	const text = "human updated their whiteboard: \x1b[31mnote\x1b[0m"
	cases := map[string]struct {
		turn    schema.Turn
		origins map[string]conversation.SteeringOrigin
	}{
		"kindless record leaves the turn's note kind standing": {
			turn: schema.Turn{
				Kind: schema.TurnSteering, SteeringKind: events.SteeringKindHumanNote,
				ClientMutationID: "cm-note", Message: llm.User(text),
			},
			origins: map[string]conversation.SteeringOrigin{"cm-note": {Method: mutationstore.MethodSteer}},
		},
		"a record that proves note origin still strips": {
			turn: schema.Turn{
				Kind: schema.TurnSteering, SteeringKind: events.SteeringKindInterrupted,
				ClientMutationID: "cm-note", Message: llm.User(text),
			},
			origins: map[string]conversation.SteeringOrigin{"cm-note": {Kind: events.SteeringKindHumanNote}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			out := EscapeNotesHistoryTurns([]schema.Turn{tc.turn}, tc.origins)
			if got := out[0].Message.Text(); strings.ContainsRune(got, 0x1b) {
				t.Fatalf("history copy = %q, want the note-origin control bytes stripped", got)
			}
		})
	}
}

// The either-side-wins rule holds in both directions: a kindless note record
// decides a turn whose kind says something else, exactly as a turn that kept the
// note kind decides a record that kept none. The record's own rule decides it:
// with no kind, notes/human/set is the note write (IsHumanNoteSteer).
func TestHistoryCopyKeepsARecordsNoteMethodOverAnUnrelatedTurnKind(t *testing.T) {
	t.Parallel()
	turn := schema.Turn{
		Kind: schema.TurnSteering, SteeringKind: events.SteeringKindInterrupted,
		ClientMutationID: "cm-note",
		Message:          llm.User("human updated their whiteboard: \x1b[31mnote\x1b[0m"),
	}
	origins := map[string]conversation.SteeringOrigin{"cm-note": {Method: mutationstore.MethodNotesHumanSet}}

	out := EscapeNotesHistoryTurns([]schema.Turn{turn}, origins)
	if got := out[0].Message.Text(); strings.ContainsRune(got, 0x1b) {
		t.Fatalf("history copy = %q, want the note-origin control bytes stripped", got)
	}
}
