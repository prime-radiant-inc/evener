package replay

import (
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
)

// HumanNoteSteerPrefix opens the steering text a shared-notes update carries.
// It is the last-resort marker for a record that persisted neither a
// SteeringKind nor a mutation method -- see SteeringOrigin.isHumanNoteSteer.
const HumanNoteSteerPrefix = "human updated their whiteboard:"

// SteeringOrigin names the durable provenance of a steering entry. kind is the
// recorded SteeringKind, and method is the persisted client-mutation method that
// wrote the entry; both survive on the journal record a restored session rebuilds
// from. An empty field means the record predates that provenance.
type SteeringOrigin struct {
	Kind   string
	Method string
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
// decides when there is one; otherwise the same evidence isHumanNoteSteer reads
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
