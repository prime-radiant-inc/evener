package activityquery

import (
	"cmp"
	"slices"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/appwire"
)

// SubtreeDelegateIDs lists, in id order, the delegates in sessionID's
// subtree: for a root its whole tree, for a subagent the delegates its own
// delegation chain reaches.
func SubtreeDelegateIDs(state delegatestore.State, sessionID string) []string {
	owners := SubtreeOwners(state, sessionID)
	var ids []string
	for id, row := range state {
		if row != nil && owners[DelegateOwner(state, row)] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// ContextFromDelegates publishes ancestry only when immutable Created
// descriptors prove the entire chain, independently of status history.
// rootTitle names the root row; an empty one leaves its session id.
func ContextFromDelegates(result *appwire.SessionActivityContext, rootID string, state delegatestore.State, rootTitle string) bool {
	if result.SessionID == rootID {
		return true
	}
	proven := *result
	child := result.SessionID
	seen := make(map[string]bool)
	var chain []appwire.SessionActivityAncestor
	for child != rootID {
		if seen[child] {
			return false
		}
		seen[child] = true
		var aggregate *delegatestore.Aggregate
		for _, candidate := range state {
			if candidate != nil && candidate.Descriptor.ChildSessionID == child {
				aggregate = candidate
				break
			}
		}
		if aggregate == nil {
			return false
		}
		d := &aggregate.Descriptor
		owner := DelegateOwner(state, aggregate)
		if owner == "" {
			return false
		}
		ref := bucketref.RefFor("", owner)
		if proven.DelegateID == "" {
			proven.DelegateID = aggregate.DelegateID
			proven.DelegateName = activitybound.Truncate(d.Name, activitybound.MaxLabelRunes)
			proven.ParentRef = ref
		}
		parentDelegateID := d.ParentDelegateID
		ancestor := appwire.SessionActivityAncestor{Ref: ref, SessionID: owner, DelegateID: parentDelegateID, Title: activitybound.Truncate(owner, activitybound.MaxLabelRunes)}
		if parentDelegateID != "" {
			parent := state[parentDelegateID]
			if parent == nil || parent.Descriptor.ChildSessionID != owner {
				return false
			}
			// An ancestor is titled from the parent descriptor's
			// Description, or its Task when none was recorded; an empty
			// title would push the display back onto the opaque session ref.
			ancestor.Title = activitybound.Truncate(cmp.Or(parent.Descriptor.Description, parent.Descriptor.Task), activitybound.MaxLabelRunes)
			ancestor.DelegateName = activitybound.Truncate(parent.Descriptor.Name, activitybound.MaxLabelRunes)
		} else if owner != rootID {
			return false
		}
		chain = append(chain, ancestor)
		child = owner
	}
	slices.Reverse(chain)
	if rootTitle != "" {
		chain[0].Title = activitybound.Truncate(rootTitle, activitybound.MaxLabelRunes)
	}
	proven.Ancestors = chain
	*result = proven
	return true
}

// SummarizeDelegates counts the scoped rows and records how far the reader
// must page in activity order to see the last active delegate.
func SummarizeDelegates(result *appwire.SessionActivitySummary, state delegatestore.State, keys []Key, owners map[string]bool) {
	result.Delegates.Known = true
	prefix := 0
	for _, key := range slices.Backward(keys) {
		row := state[key.ID]
		if row == nil || !owners[DelegateOwner(state, row)] {
			continue
		}
		result.Delegates.Total++
		if !appwire.DelegateRunTerminal(row.LatestOutcome != nil, row.CurrentRunOpen) {
			result.Delegates.Active++
			prefix = result.Delegates.Total
		} else if appwire.DelegateOutcomeRollup(appwire.DelegateOutcome(row.LatestOutcome.Status)) == "failure" {
			result.Delegates.Failed++
		} else {
			result.Delegates.Completed++
		}
	}
	result.ActiveDelegatePrefix = &prefix
}
