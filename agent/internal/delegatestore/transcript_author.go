package delegatestore

import (
	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/schema"
)

// TranscriptAuthor projects the transcript author for a delegate's durable
// child session. Its owner is the logical parent delegate's child session, or
// rootSessionID for a root-level delegate; the descriptor's physical store
// owner does not decide it. A missing delegate or logical parent records the
// unknown author. Callers hold the delegate controller lock when reading live
// state.
func (state State) TranscriptAuthor(delegateID, rootSessionID string) schema.TranscriptAuthor {
	unknown := schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}
	a := state[delegateID]
	if a == nil {
		return unknown
	}
	d := a.Descriptor
	owner := rootSessionID
	if d.ParentDelegateID != "" {
		parent := state[d.ParentDelegateID]
		if parent == nil {
			return unknown
		}
		owner = parent.Descriptor.ChildSessionID
	}
	return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: d.ChildSessionID, OwnerSessionID: owner, DelegateID: delegateID, DelegateName: activitybound.Truncate(d.Name, activitybound.MaxLabelRunes)}
}
