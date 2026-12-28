package agent

import (
	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/schema"
)

type internalTranscriptInputKey struct{}

func humanTranscriptAuthorship() *schema.TranscriptAuthorship {
	return &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorHuman}}
}

func turnActor(actor schema.SessionActor) *schema.SessionActor {
	if actor == (schema.SessionActor{}) {
		return nil
	}
	return new(actor)
}

func setInputAuthor(turn *schema.Turn, actor schema.SessionActor) {
	turn.Actor = turnActor(actor)
	if actor.Kind == "agent" {
		turn.Authorship = &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{
			Kind: schema.TranscriptAuthorAgent, SessionID: actor.AgentSessionID,
		}}
		return
	}
	turn.Authorship = humanTranscriptAuthorship()
}

func inheritedTranscriptAuthorship(a *schema.TranscriptAuthorship) *schema.TranscriptAuthorship {
	cloned := a.Clone()
	if cloned == nil {
		cloned = &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}}
	}
	cloned.Inherited = true
	return cloned
}

// isAgentAuthoredInput reports whether turn is an input recorded as written by
// an agent rather than by the person: a delegate's first assignment, a fork's
// carried input, an input relayed from an agent session. Absent authorship
// means the author is unknown, not an agent, and a fork copies an unstamped
// turn as unknown and inherited ("Original transcript authors",
// docs/product/history-content.md), so neither counts. A nil authorship and an
// unknown one are therefore the person's input on both surfaces that read
// this: replay keeps the bytes as written, and an ask boundary settles on the
// turn as a reply.
func isAgentAuthoredInput(turn schema.Turn) bool {
	return turn.Authorship != nil && turn.Authorship.Author.Kind == schema.TranscriptAuthorAgent
}

// Call before session/transcript leaf locks. The descriptor's physical store
// owner is not necessarily the delegate's logical parent.
func (s *Session) transcriptAuthor() schema.TranscriptAuthor {
	if s.delegateController != nil && s.owningDelegateID != "" {
		c := s.delegateController
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.transcriptDelegateAuthorLocked(s.owningDelegateID)
	}
	if s.id == "" {
		return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}
	}
	return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: s.id}
}

func (c *delegateTreeController) transcriptDelegateAuthorLocked(id string) schema.TranscriptAuthor {
	unknown := schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}
	a := c.durable[id]
	if a == nil {
		return unknown
	}
	d := a.Descriptor
	owner := c.rootSessionID
	if d.ParentDelegateID != "" {
		parent := c.durable[d.ParentDelegateID]
		if parent == nil {
			return unknown
		}
		owner = parent.Descriptor.ChildSessionID
	}
	return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: d.ChildSessionID, OwnerSessionID: owner, DelegateID: id, DelegateName: activitybound.Truncate(d.Name, activitybound.MaxLabelRunes)}
}

func (c *delegateTreeController) transcriptActorAuthorLocked(actor delegateActor) schema.TranscriptAuthor {
	if actor.lease != nil {
		return c.transcriptDelegateAuthorLocked(actor.lease.delegateID)
	}
	return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: actor.rootSessionID}
}

func (s *Session) roundTranscriptAuthorship() *schema.TranscriptAuthorship {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.roundAuthorship.Clone()
}
