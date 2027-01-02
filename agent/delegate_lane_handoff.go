package agent

// A worktree-lane handoff unlocks and removes a delegate's isolation lane.
// Everything that can put a runtime into that lane must be excluded for the
// whole critical section, not only at the point-in-time quiescence read:
//
//   - the target's descendants share the lane when they are non-isolated, and
//   - a cold attention restore commits without writing a durable event, so a
//     durable subtree check cannot see its commit-to-install window.
//
// The fence below is process-local controller state under mu. A handoff is a
// map entry held logically across the teardown; no mutex is held across git,
// filesystem, session or job-manager work.

// laneHandoffAdmission is the outcome of beginSubtreeLaneHandoff.
type laneHandoffAdmission uint8

const (
	// laneHandoffAcquired: the caller owns the fence and must release it.
	laneHandoffAcquired laneHandoffAdmission = iota
	// laneHandoffAlreadyCovered: the controller is closing or a strict ancestor's
	// handoff already excludes admissions into this subtree. Nothing was recorded;
	// a close-time disposal may proceed under that existing coverage.
	laneHandoffAlreadyCovered
	// laneHandoffBusy: work is in flight in this lane's own subtree. The caller
	// must not proceed.
	laneHandoffBusy
)

// beginSubtreeLaneHandoff fences delegateID and every delegate beneath it for
// the duration of a lane handoff. It returns laneHandoffBusy when the subtree
// already has a start reservation, an active durable generation, a cold-restore
// window or attention-restore hold, or a handoff rooted inside it.
// laneHandoffAlreadyCovered means closing or an ancestor handoff already fences
// the subtree, so the caller needs no fence of its own. A laneHandoffAcquired
// return MUST be paired with endSubtreeLaneHandoff.
func (c *delegateTreeController) beginSubtreeLaneHandoff(delegateID string) laneHandoffAdmission {
	if c == nil || delegateID == "" {
		return laneHandoffBusy
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return laneHandoffAlreadyCovered
	}
	members := c.subtreeMembersLocked(delegateID)
	for id := range members {
		if c.releasing[id] != nil {
			// A non-terminal release has unhooked its runtime and cleared the
			// pointers, but its teardown is still winding down in the lane.
			// Handing the lane over now would put a new occupant beside it.
			// A reclamation claim (c.reclaiming) is deliberately not refused
			// here: a session close racing the claim must still run its own
			// lane cleanup and be able to unlock/remove its child lanes.
			// Independent handoffs still see the reclamation as active in the
			// quiescence snapshot and refuse there.
			return laneHandoffBusy
		}
	}
	if _, self := c.laneHandoffs[delegateID]; self {
		return laneHandoffBusy
	}
	if c.laneHandoffCoveredByAncestorLocked(delegateID) {
		return laneHandoffAlreadyCovered
	}
	// A handoff rooted inside this subtree would be torn down by this one.
	for root := range c.laneHandoffs {
		if _, covered := members[root]; covered {
			return laneHandoffBusy
		}
	}
	// A committed start is durable before its runtime attaches, so an active
	// generation closes the commit-to-attach half of the send path. The
	// reservation scan below covers the pre-commit half.
	if c.stableWorktreeSubtreeActiveLocked(members) {
		return laneHandoffBusy
	}
	// A reservation for an existing member can install after its commit. A
	// create reservation's new delegate is not durable yet, so it is not a
	// subtree member; the descriptor names the parent that makes it one.
	for _, record := range c.reservations {
		if record == nil {
			continue
		}
		if delegateIDInSet(record.delegateID, members) {
			return laneHandoffBusy
		}
		if !record.create || record.descriptor.ParentDelegateID == "" {
			continue
		}
		if delegateIDInSet(record.descriptor.ParentDelegateID, members) {
			return laneHandoffBusy
		}
	}
	// A cold restore window covers the commit-to-install gap, which leaves no
	// durable trace the checks above could see. A wake pass that restored a
	// runtime and has not yet decided its reservation owns it until it does;
	// reclamation already honors the same hold for the same reason.
	for id := range members {
		if c.laneRestores[id] > 0 || c.attentionRestoreHeldLocked(id) {
			return laneHandoffBusy
		}
	}
	if c.laneHandoffs == nil {
		c.laneHandoffs = make(map[string]struct{})
	}
	c.laneHandoffs[delegateID] = struct{}{}
	return laneHandoffAcquired
}

// endSubtreeLaneHandoff reverses beginSubtreeLaneHandoff. Releasing an
// unheld id is a no-op, so a refusal path cannot clear another handoff.
func (c *delegateTreeController) endSubtreeLaneHandoff(delegateID string) {
	if c == nil || delegateID == "" {
		return
	}
	c.mu.Lock()
	delete(c.laneHandoffs, delegateID)
	c.mu.Unlock()
}

// beginRuntimeReleaseInFlight records the entries of a non-terminal runtime
// release whose teardown is about to run outside the reclamation claim. The
// release path unhooks the subagent record and clears the resident pointer
// before teardown, so without this window a lane handoff cannot tell a
// discontinued member from a settled one. It MUST be paired with
// endRuntimeReleaseInFlight.
func (c *delegateTreeController) beginRuntimeReleaseInFlight(entries []delegateRuntimeReclamationEntry) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.releasing == nil {
		c.releasing = make(map[string]*Session)
	}
	for _, entry := range entries {
		if entry.delegateID != "" && entry.runtime != nil {
			c.releasing[entry.delegateID] = entry.runtime
		}
	}
	c.evidenceVersion++
}

// endRuntimeReleaseInFlight clears the exact release entries
// beginRuntimeReleaseInFlight recorded. A newer release of a replacement
// runtime survives an older release's completion.
func (c *delegateTreeController) endRuntimeReleaseInFlight(entries []delegateRuntimeReclamationEntry) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range entries {
		if c.releasing[entry.delegateID] == entry.runtime {
			delete(c.releasing, entry.delegateID)
		}
	}
	c.evidenceVersion++
}

// laneHandoffCoveredByAncestorLocked reports whether an in-flight handoff
// rooted at a strict ancestor already fences delegateID. Callers must hold c.mu.
func (c *delegateTreeController) laneHandoffCoveredByAncestorLocked(delegateID string) bool {
	if c == nil || delegateID == "" || len(c.laneHandoffs) == 0 {
		return false
	}
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		return false
	}
	return c.laneHandoffCoversLocked(aggregate.Descriptor.ParentDelegateID)
}

// laneHandoffCoversLocked reports whether delegateID or any of its ancestors
// is the root of an in-flight lane handoff. Callers must hold c.mu.
func (c *delegateTreeController) laneHandoffCoversLocked(delegateID string) bool {
	if c == nil || delegateID == "" {
		return false
	}
	if len(c.laneHandoffs) == 0 {
		return false
	}
	if _, covered := c.laneHandoffs[delegateID]; covered {
		return true
	}
	return c.laneHandoffCoveredByAncestorLocked(delegateID)
}

// beginLaneRestore opens a counted cold-restore window for delegateID before
// its commit. The window spans runtime installation so a lane handoff either
// sees it and refuses, or cannot start until it closes. It MUST be paired with
// endLaneRestore.
func (c *delegateTreeController) beginLaneRestore(delegateID string) error {
	if c == nil || delegateID == "" {
		return errDelegateTargetBusy
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing || c.laneHandoffCoversLocked(delegateID) {
		return errDelegateTargetBusy
	}
	if c.laneRestores == nil {
		c.laneRestores = make(map[string]int)
	}
	c.laneRestores[delegateID]++
	return nil
}

// endLaneRestore closes one cold-restore window opened by beginLaneRestore.
func (c *delegateTreeController) endLaneRestore(delegateID string) {
	if c == nil || delegateID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	releaseCountedLocked(c.laneRestores, delegateID)
}

// releaseCountedLocked drops one reference from a counted map and deletes the
// entry when the last reference leaves. Callers must hold c.mu.
func releaseCountedLocked(counts map[string]int, delegateID string) {
	if counts[delegateID] <= 1 {
		delete(counts, delegateID)
		return
	}
	counts[delegateID]--
}

// delegateHasResidentDescendants reports whether any strict descendant of
// delegateID still has a resident runtime. Unlock evicts only the delegate's
// own runtime: a descendant would stay in the released runtime's registry and
// an AttachRuntime for it would later be rejected, so the operation refuses
// until the whole subtree is quiet.
func (c *delegateTreeController) delegateHasResidentDescendants(delegateID string) bool {
	if c == nil || delegateID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.subtreeMembersLocked(delegateID) {
		if id == delegateID || c.residentDelegateRuntimeLocked(id) == nil {
			continue
		}
		return true
	}
	return false
}

// detachReleasedLaneRuntime clears the controller's pointers to runtime after
// its non-terminal release, but only where they still name that exact runtime.
// A replacement installed after the release is left alone. The delegate stays
// durable and resumable; a later send cold-restores a fresh runtime, so a
// stale pointer here would collide with that restore in AttachRuntime.
func (c *delegateTreeController) detachReleasedLaneRuntime(delegateID string, runtime *Session) {
	if c == nil || delegateID == "" || runtime == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clearResidentRuntimeIfExactLocked(delegateID, runtime) {
		c.evidenceVersion++
	}
}
