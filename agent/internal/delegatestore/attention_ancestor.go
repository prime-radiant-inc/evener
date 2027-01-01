package delegatestore

// NearestReachableAttentionAncestor returns the nearest ancestor of parentID
// that can still receive attention: resumable, idle, and without a pending
// stop. Ineligible ancestors are skipped, while a missing ancestor stops the
// walk.
func (state State) NearestReachableAttentionAncestor(parentID string) string {
	for parentID != "" {
		parent := state[parentID]
		if parent == nil {
			return ""
		}
		if parent.Resumable && parent.Phase == PhaseIdle && parent.PendingStopSeq == 0 {
			return parentID
		}
		parentID = parent.Descriptor.ParentDelegateID
	}
	return ""
}
