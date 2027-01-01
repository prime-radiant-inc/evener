package conversation

import (
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
)

// HumanNoteSteerPrefix opens the steering text a shared-notes update carries.
// It is the last-resort marker for a record that persisted neither a
// SteeringKind nor a mutation method -- see SteeringOrigin.IsHumanNoteSteer.
const HumanNoteSteerPrefix = "human updated their whiteboard:"

// SteeringOrigin names the durable provenance of a steering entry. Kind is the
// recorded SteeringKind, and Method is the persisted client-mutation method that
// wrote the entry; both survive on the journal record a restored session rebuilds
// from. An empty field means the record predates that provenance.
type SteeringOrigin struct {
	Kind   string
	Method string
}

// SteeringOriginFromJournal returns the durable provenance of one journal
// record: its recorded kind, else the method that wrote it. A record that kept
// only the steer method is ordinary steering, whatever its id spells, and one
// that kept no provenance at all leaves the caller's own rule to decide.
func SteeringOriginFromJournal(journal map[string]mutationstore.Record, id string) SteeringOrigin {
	record := journal[id]
	return SteeringOrigin{Kind: record.SteeringKind, Method: record.Method}
}

// ClientMutationSteeringOrigins reports the persisted steering provenance of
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
func ClientMutationSteeringOrigins(store *mutationstore.Store) map[string]SteeringOrigin {
	if store == nil {
		return nil
	}
	var origins map[string]SteeringOrigin
	store.Read(func(snapshot *mutationstore.Snapshot) {
		for id := range snapshot.Journal {
			origin := SteeringOriginFromJournal(snapshot.Journal, id)
			if origin.Kind == "" && origin.Method == "" {
				continue
			}
			if origins == nil {
				origins = make(map[string]SteeringOrigin, len(snapshot.Journal))
			}
			origins[id] = origin
		}
	})
	return origins
}

// Source names who a journaled steering entry speaks for. Another session's
// message is journaled beside the user's steering but never speaks for them.
func (o SteeringOrigin) Source() string {
	if o.Method == mutationstore.MethodSessionMessage {
		return events.SteeringSourcePeer
	}
	return events.SteeringSourceUser
}

// IsHumanNoteSteer reports whether steering text came from a shared-notes update.
// A recorded kind decides. Otherwise the persisted mutation method decides:
// notes/human/set is the note write, and any other named method (turn/steer, a
// drain or a promote) is ordinary steering, so a kindless steer whose text merely
// imitates the prefix keeps its bytes. Only when neither field was persisted --
// a record older than both, or a turn carrying neither -- does the write-path
// text shape remain the sole marker. Only note-origin steering is normalized:
// ordinary steering keeps the bytes the user typed, which is what the live path
// and the persisted transcript already show.
func (o SteeringOrigin) IsHumanNoteSteer(text string) bool {
	if o.Kind != "" {
		// A recorded kind decides. Only the human-note kind is note-origin, so a
		// user's steering keeps its bytes even when it quotes the words back.
		return o.Kind == events.SteeringKindHumanNote
	}
	if o.Method != "" {
		// The mutation journal's method distinguishes the note write from
		// ordinary steering even when no kind was recorded.
		return o.Method == mutationstore.MethodNotesHumanSet
	}
	// Neither provenance was persisted, so the exact shape the write path emits
	// is the only marker left: the prefix followed by the space the note text
	// always comes after. A user text imitating that shape exactly is
	// indistinguishable and stays a documented ambiguity for these records alone.
	return strings.HasPrefix(text, HumanNoteSteerPrefix+" ")
}

// SteeringKind returns the kind a rebuilt entry carries. The recorded kind
// decides when there is one; otherwise the same evidence IsHumanNoteSteer reads
// for the text decides it, so a kindless notes/human/set record rebuilds with the
// note label instead of no label at all.
func (o SteeringOrigin) SteeringKind() string {
	if o.Kind != "" {
		return o.Kind
	}
	if o.Method == mutationstore.MethodNotesHumanSet {
		return events.SteeringKindHumanNote
	}
	return ""
}

// SteeringOriginForTurn merges a history turn's own provenance with the
// provenance its journal record persisted. They normally agree -- the turn's kind
// is a copy of the record's -- and when they do not, note-origin evidence decides:
// the strip exists to keep note text out of the model copy, so a turn the write
// path already marked note-origin is not demoted by a record that kept no kind,
// and a record that proves note origin -- by kind, or by the kindless
// notes/human/set method its own rule reads -- is not overruled by an unrelated
// kind on the turn.
func SteeringOriginForTurn(turn schema.Turn, origins map[string]SteeringOrigin) SteeringOrigin {
	origin := SteeringOrigin{Kind: turn.SteeringKind}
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
