package admission

import (
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TurnOwner identifies the turn that added turn-owned steering, so that turn
// alone can take its entries back.
type TurnOwner struct {
	_ byte
}

// NewTurnOwner mints the owner handle a turn holds for the steering it adds.
func NewTurnOwner() *TurnOwner {
	return &TurnOwner{}
}

// Steering is one entry on the steering queue. Text carries the
// system-reminder body; Images optionally carries attachments that flow
// alongside the text as additional ContentImage parts when the steering
// turn is appended to history (kata t5j6). Provenance carries the causal
// watch origin (nil for human/system-authored steering) so consuming the
// message folds its watch keys into the turn's active provenance.
type Steering[Image any] struct {
	VoicePresentation *appwire.VoicePresentationContext `json:"voice_presentation,omitempty"`
	Actor             schema.SessionActor               `json:"actor,omitzero"`
	Text              string                            `json:"text,omitempty"`
	Images            []Image                           `json:"images,omitempty"`
	// Files are the steering input's materialized attachments, carried so a
	// steering turn records them beside its text.
	Files []schema.AttachedFile `json:"files,omitempty"`
	// SkillNames carries the canonical skill identities a durable client
	// steering input selected. Identities only, never bodies: the complete
	// instructions load from the recorded sources at consumption.
	SkillNames       []string           `json:"skill_names,omitempty"`
	CommandNames     []string           `json:"command_names,omitempty"`
	Provenance       *provenance.Causal `json:"provenance,omitempty"`
	ClientMutationID string             `json:"client_mutation_id,omitempty"`
	StableTurnID     string             `json:"stable_turn_id,omitempty"`
	// Source marks who sent the steering: events.SteeringSourceUser for
	// human-sent steering (the UI steer action, or queued user input
	// drained as steering), empty for daemon/system nudges. Surfaced on the
	// SteeringInjectedData event and persisted on the transcript turn so
	// UIs render user steering as a user message (issue #24).
	Source string `json:"source,omitempty"`
	// Kind names what the daemon injected (events.SteeringKind*), empty when
	// the caller did not say. Surfaced on SteeringInjectedData and persisted on
	// the turn so reload labels a steer the way the live path did.
	Kind string `json:"kind,omitempty"`
	// TaskCompletion carries typed dependency state for tasks-done steering so
	// consumers do not need to parse the system-reminder prose.
	TaskCompletion *events.TaskCompletionSteeringData `json:"task_completion,omitempty"`
	// SchemaDisclosureKeys identifies the complete deferred-tool schema items
	// this daemon steering carries. It rides the queue snapshot so a restart
	// does not enqueue the same definition twice, and moves onto the steering
	// turn when the entry reaches model history.
	SchemaDisclosureKeys []string   `json:"schema_disclosure_keys,omitempty"`
	turnOwner            *TurnOwner `json:"-"`
}

// HasContent counts the same input parts before and after promotion to steering.
func (entry Steering[Image]) HasContent() bool {
	return hasContent(entry.Text, entry.Images, entry.Files, entry.SkillNames, entry.CommandNames)
}

// Holds names the queued steering that waits for the user. A drain takes
// everything else and leaves the held entries queued in their order.
type Holds struct {
	// peers: other sessions' messages wait.
	peers bool
	// sent: a Stop parked the steers a person sent.
	sent bool
}

// HoldsFor holds other sessions' messages when peers is set and the steers a
// person sent when sent is set.
func HoldsFor(peers, sent bool) Holds {
	return Holds{peers: peers, sent: sent}
}

// Keep reports whether msg stays queued. The daemon's own steering and
// human-note edits always go with the turn that runs.
func (h Holds) Keep[Image any](msg Steering[Image]) bool {
	if msg.Source == events.SteeringSourcePeer {
		return h.peers
	}
	return h.sent && msg.ClientMutationID != "" && msg.Kind != events.SteeringKindHumanNote
}

// DaemonSourced keeps the steering entries a restart restores from the
// persisted queue: everything except user and peer steering, which the
// client-mutation journal restores, and SessionStart hook context, which has
// a dedicated matcher-aware resume path that persisting would make inject a
// second time.
func DaemonSourced[Image any](queue []Steering[Image]) []Steering[Image] {
	var out []Steering[Image]
	for _, m := range queue {
		if m.Source != events.SteeringSourceUser && m.Source != events.SteeringSourcePeer && m.Kind != events.SteeringKindHookContext {
			out = append(out, m)
		}
	}
	return out
}
