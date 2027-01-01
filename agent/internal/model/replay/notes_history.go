package replay

import (
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// RebuiltSteeringText returns a rebuilt steering entry's text: note-origin text
// is stripped like every other load path, and ordinary steering keeps its bytes.
func RebuiltSteeringText(origin conversation.SteeringOrigin, text string) string {
	if !origin.IsHumanNoteSteer(text) {
		return text
	}
	return runetrim.StripTextControls(text)
}

// EscapeNotesHistoryTurns returns history with every NOTES_CONTEXT turn replaced
// by its model-facing escaped copy. A history built from a persisted source — a
// resumed transcript, or a forked delegate's inherited prefix — carries the raw
// block, which is only safe for display there: the raw block is what the
// transcript must keep so renderers and tool output show the user's real text,
// but model context must receive the escaped copy (see EscapeNotesContextBlock),
// or a note carrying the closing tag regains the harness framing on every
// request the session serves. origins is the journal's steering provenance by
// client mutation id, which decides a steering turn that keeps no kind of its
// own (see conversation.SteeringOriginForTurn); nil means no record is in
// reach, and every steering turn is then decided by its own kind and the
// write-path text shape. The input is not modified.
func EscapeNotesHistoryTurns(history []schema.Turn, origins map[string]conversation.SteeringOrigin) []schema.Turn {
	out := make([]schema.Turn, len(history))
	copy(out, history)
	for i := range out {
		text := out[i].Message.Text()
		if text == "" {
			continue
		}
		switch out[i].Kind {
		case schema.TurnNotesContext:
			// A turn persisted before the write-path strip can still carry
			// controls, and the framing escape only knows the framing spellings:
			// strip the other controls as well before the model copy is built.
			// The copy is still the harness's machinery text, as the live
			// projection's is, so only the text parts are rewritten.
			out[i].Message, _ = RewriteTextParts(out[i].Message, func(p llm.ContentPart) string {
				return EscapeNotesContextBlock(runetrim.StripTextControls(p.Text))
			})
			// The model copy's bytes no longer match the persisted raw block,
			// so the seed range (if any) cannot restore this turn.
			out[i].Stored = nil
		case schema.TurnSteering:
			// The turn's own kind and the record that wrote it decide together
			// (see conversation.SteeringOriginForTurn): a turn written before kinds were
			// stamped otherwise leaves the text shape to guess from, and a normal
			// steer whose text imitates the note prefix would lose its bytes on
			// every restart. Daemon steering carries no mutation id, and an
			// inherited prefix belongs to another session's journal, so both keep
			// the kind-then-shape decision.
			origin := conversation.SteeringOriginForTurn(out[i], origins)
			if !origin.IsHumanNoteSteer(text) {
				// Ordinary steering is delivered exactly as the user typed it, live
				// and restored alike; only notes-derived text is normalized, so this
				// copy keeps its bytes.
				continue
			}
			// A human-note update rides a steering turn, and this copy is what
			// resumed requests and inherited prefixes hand to the model, so the
			// text parts are stripped as well. Only the text parts change:
			// rebuilding the message from its text would drop the image parts a
			// steering turn can legitimately carry (attachments, or queued
			// image-bearing input drained as steer), which is data loss on
			// restore or fork. The stored turn keeps its bytes.
			if rewritten, changed := RewriteTextParts(out[i].Message, func(p llm.ContentPart) string {
				return runetrim.StripTextControls(p.Text)
			}); changed {
				out[i].Message = rewritten
				// The text parts no longer match the persisted turn, so the
				// seed range (if any) cannot restore this turn.
				out[i].Stored = nil
			}
		}
	}
	return out
}
