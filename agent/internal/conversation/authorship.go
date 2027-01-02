package conversation

import (
	"primeradiant.com/evener/agent/schema"
)

// TurnActor returns a copy of actor to persist on a turn, or nil for the zero
// actor.
func TurnActor(actor schema.SessionActor) *schema.SessionActor {
	if actor == (schema.SessionActor{}) {
		return nil
	}
	return new(actor)
}

// SetInputAuthor stamps a turn with its actor and the authorship that actor
// carries. An agent actor records that agent session as the author; every
// other actor records human authorship.
func SetInputAuthor(turn *schema.Turn, actor schema.SessionActor) {
	turn.Actor = TurnActor(actor)
	if actor.Kind == "agent" {
		turn.Authorship = &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{
			Kind: schema.TranscriptAuthorAgent, SessionID: actor.AgentSessionID,
		}}
		return
	}
	turn.Authorship = HumanTranscriptAuthorship()
}

// HumanTranscriptAuthorship marks a turn the person wrote.
func HumanTranscriptAuthorship() *schema.TranscriptAuthorship {
	return &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorHuman}}
}

// InheritedTranscriptAuthorship copies the authorship a turn was recorded
// with and marks the copy inherited. A turn recorded without authorship is
// copied as an unknown author, never as the person's.
func InheritedTranscriptAuthorship(a *schema.TranscriptAuthorship) *schema.TranscriptAuthorship {
	cloned := a.Clone()
	if cloned == nil {
		cloned = &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}}
	}
	cloned.Inherited = true
	return cloned
}
