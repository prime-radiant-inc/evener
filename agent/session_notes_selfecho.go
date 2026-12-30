package agent

import (
	"primeradiant.com/evener/agent/internal/model/replay"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// steeringOriginFromJournal returns the durable provenance of one journal
// record: its recorded kind, else the method that wrote it. A record that kept
// only the steer method is ordinary steering, whatever its id spells, and one
// that kept no provenance at all leaves the caller's own rule to decide.
func steeringOriginFromJournal(journal map[string]mutationstore.Record, id string) replay.SteeringOrigin {
	record := journal[id]
	return replay.SteeringOrigin{Kind: record.SteeringKind, Method: record.Method}
}

// clientMutationSteeringOrigins reports the persisted steering provenance of
// every journal record that keeps one, keyed by client mutation id. A steering
// turn's own provenance is its kind, but a turn written before kinds were
// stamped kept none, and only the record of the mutation that wrote it can
// still say whether it was a notes update or an ordinary steer. The reader
// takes only stateMu and does not clone the journal: history escaping runs once
// per restore over every restored steering turn, and the journal can outgrow
// the rest of the snapshot. A record that kept neither field cannot decide
// anything and is left out, so the caller falls back to the turn's own kind and
// then the write-path text shape. Only the record stored under the client
// mutation id decides, and the id's spelling is not evidence of anything.
func clientMutationSteeringOrigins(store *mutationstore.Store) map[string]replay.SteeringOrigin {
	if store == nil {
		return nil
	}
	var origins map[string]replay.SteeringOrigin
	store.Read(func(snapshot *mutationstore.Snapshot) {
		for id := range snapshot.Journal {
			origin := steeringOriginFromJournal(snapshot.Journal, id)
			if origin.Kind == "" && origin.Method == "" {
				continue
			}
			if origins == nil {
				origins = make(map[string]replay.SteeringOrigin, len(snapshot.Journal))
			}
			origins[id] = origin
		}
	})
	return origins
}

// rebuiltSteeringText returns a rebuilt steering entry's text: note-origin text is
// stripped like every other load path, and ordinary steering keeps its bytes.
func rebuiltSteeringText(origin replay.SteeringOrigin, text string) string {
	if !origin.IsHumanNoteSteer(text) {
		return text
	}
	return runetrim.StripTextControls(text)
}

// steeringOriginForTurn merges a history turn's own provenance with the
// provenance its journal record persisted. They normally agree -- the turn's kind
// is a copy of the record's -- and when they do not, note-origin evidence decides:
// the strip exists to keep note text out of the model copy, so a turn the write
// path already marked note-origin is not demoted by a record that kept no kind,
// and a record that proves note origin -- by kind, or by the kindless
// notes/human/set method its own rule reads -- is not overruled by an unrelated
// kind on the turn.
func steeringOriginForTurn(turn schema.Turn, origins map[string]replay.SteeringOrigin) replay.SteeringOrigin {
	origin := replay.SteeringOrigin{Kind: turn.SteeringKind}
	if origin.Kind == events.SteeringKindHumanNote || turn.ClientMutationID == "" {
		return origin
	}
	recorded, ok := origins[turn.ClientMutationID]
	if !ok {
		return origin
	}
	if recorded.Kind == events.SteeringKindHumanNote ||
		(recorded.Kind == "" && recorded.Method == mutationstore.MethodNotesHumanSet) {
		return recorded
	}
	if origin.Kind != "" {
		return origin
	}
	return recorded
}

// escapeNotesHistoryTurns returns history with every NOTES_CONTEXT turn replaced
// by its model-facing escaped copy. A history built from a persisted source — a
// resumed transcript, or a forked delegate's inherited prefix — carries the raw
// block, which is only safe for display there: the raw block is what the
// transcript must keep so renderers and tool output show the user's real text,
// but model context must receive the escaped copy (see replay.EscapeNotesContextBlock),
// or a note carrying the closing tag regains the harness framing on every
// request the session serves. origins is the journal's steering provenance by
// client mutation id, which decides a steering turn that keeps no kind of its
// own (see steeringOrigins); nil means no record is in reach, and every steering
// turn is then decided by its own kind and the write-path text shape. The input
// is not modified.
func escapeNotesHistoryTurns(history []schema.Turn, origins map[string]replay.SteeringOrigin) []schema.Turn {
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
			out[i].Message, _ = replay.RewriteTextParts(out[i].Message, func(p llm.ContentPart) string {
				return replay.EscapeNotesContextBlock(runetrim.StripTextControls(p.Text))
			})
			// The model copy's bytes no longer match the persisted raw block,
			// so the seed range (if any) cannot restore this turn.
			out[i].Stored = nil
		case schema.TurnSteering:
			// The turn's own kind and the record that wrote it decide together
			// (see steeringOriginForTurn): a turn written before kinds were
			// stamped otherwise leaves the text shape to guess from, and a normal
			// steer whose text imitates the note prefix would lose its bytes on
			// every restart. Daemon steering carries no mutation id, and an
			// inherited prefix belongs to another session's journal, so both keep
			// the kind-then-shape decision.
			origin := steeringOriginForTurn(out[i], origins)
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
			if rewritten, changed := replay.RewriteTextParts(out[i].Message, func(p llm.ContentPart) string {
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
