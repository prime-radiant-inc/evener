package agent

import (
	"primeradiant.com/evener/agent/schema"
)

type internalTranscriptInputKey struct{}

// Call before session/transcript leaf locks. The descriptor's physical store
// owner is not necessarily the delegate's logical parent.
func (s *Session) transcriptAuthor() schema.TranscriptAuthor {
	if s.delegateController != nil && s.owningDelegateID != "" {
		c := s.delegateController
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.durable.TranscriptAuthor(s.owningDelegateID, c.rootSessionID)
	}
	if s.id == "" {
		return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}
	}
	return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: s.id}
}

func (c *delegateTreeController) transcriptActorAuthorLocked(actor delegateActor) schema.TranscriptAuthor {
	if actor.lease != nil {
		return c.durable.TranscriptAuthor(actor.lease.delegateID, c.rootSessionID)
	}
	return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: actor.rootSessionID}
}

func (s *Session) roundTranscriptAuthorship() *schema.TranscriptAuthorship {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.roundAuthorship.Clone()
}
