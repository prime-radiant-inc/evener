package agent

import (
	"errors"
	"os"
	"slices"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
)

// The root runtime is immutable for the lifetime of a delegate controller.
// Its atomic process pointer may be published later by AttachRoot.
func (c *delegateTreeController) beginRetirementMutation() (func(), error) {
	if c != nil && c.rootRuntime != nil {
		return c.rootRuntime.beginRetirementMutation("delegate")
	}
	return func() {}, nil
}

func (c *delegateTreeController) retirementChanged() {
	if c != nil && c.rootRuntime != nil {
		if outer := c.rootRuntime.retirementController.Load(); outer != nil {
			outer.Changed()
		}
	}
}

// setRetirementFence is called only after the outer controller has closed
// admission. The exact claim, not a durable phase, owns this process fence.
func (c *delegateTreeController) setRetirementFence(claim *RetirementClaim) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retirementClaim != nil && c.retirementClaim != claim {
		return ErrRetirementUnavailable
	}
	c.retirementClaim = claim
	return nil
}

func (c *delegateTreeController) clearRetirementFence(claim *RetirementClaim) {
	c.mu.Lock()
	if c.retirementClaim == claim {
		c.retirementClaim = nil
	}
	c.mu.Unlock()
}

// retirementEvidence scans the shared owner once, including durable-only
// members. Session and filesystem evidence is deliberately read after mu drops.
func (c *delegateTreeController) retirementEvidence() ([]RetirementBlocker, []*Session, error) {
	if c == nil {
		return nil, nil, errors.New("delegate controller is unavailable")
	}
	c.mu.Lock()
	version, fence := c.evidenceVersion, c.retirementClaim
	members := make(map[string]struct{}, len(c.durable))
	for id := range c.durable {
		members[id] = struct{}{}
	}
	blockers, sessions, exact, descriptors, ids := c.retirementOwnerScanLocked(members)
	// The store queue is durable state FinishGeneration mutates under c.mu:
	// snapshot which members still owe unheld attention before the lock drops.
	unheldAttention := make(map[string]bool, len(ids))
	for _, id := range ids {
		unheldAttention[id] = c.delegateOwesUnheldAttentionLocked(id)
	}
	unavailable := make(map[string]bool, len(ids))
	for _, id := range ids {
		unavailable[id] = c.storageBlockLocked(id) != nil
	}
	c.mu.Unlock()
	for _, id := range ids {
		d, ok := descriptors[id]
		if !ok {
			continue
		}
		if d.ChildSessionID == "" || d.TranscriptRef == "" || d.OwnerSessionID != c.rootSessionID {
			blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
			continue
		}
		// An unavailable delegate and those below it do no work in this process,
		// and what they owe is in the files the next bootstrap reads, so they
		// hold nothing here.
		if unavailable[id] {
			continue
		}
		path, sessionID, refErr := delegateTranscriptPathFromRef(c.stateDir, d.TranscriptRef)
		if refErr != nil || sessionID != d.ChildSessionID {
			blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
			continue
		}
		// Resident or cold, the delegate's store queue decides whether
		// attention is still owed: only an unheld row can be presented, and a
		// stop-held row must never block retirement.
		if unheldAttention[id] {
			blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
		}
		if exact[id] == nil {
			meta, err := schema.LoadSessionMeta(c.stateDir, d.ChildSessionID)
			info, statErr := os.Stat(path)
			if err != nil || meta.ID != d.ChildSessionID || statErr != nil || !info.Mode().IsRegular() {
				blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
				continue
			}
			// The store queue no longer proves the transcript readable, and a
			// present-but-corrupt transcript cannot be restored: block here
			// rather than fail the next restore.
			if _, foldErr := readExistingDelegateAttentionFold(path, d.ChildSessionID); foldErr != nil {
				blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
				continue
			}
			if meta.Goal != nil && meta.Goal.Status == "active" {
				blockers = append(blockers, RetirementBlocker{Category: "autonomous", SessionID: d.ChildSessionID, DelegateID: id})
			}
			local, err := retirementColdEvidence(c.stateDir, d.ChildSessionID, id, c.coldWatchSendWaits)
			blockers = append(blockers, local...)
			if err != nil {
				return blockers, nil, err
			}
		}
	}
	for _, s := range sessions {
		local, err := s.retirementEvidence()
		blockers = append(blockers, local...)
		if err != nil {
			return blockers, nil, err
		}
	}
	if c.rootRuntime != nil {
		local, err := c.rootRuntime.retirementEvidence()
		blockers = append(blockers, local...)
		if err != nil {
			return blockers, nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evidenceVersion != version || c.retirementClaim != fence {
		return blockers, nil, errDelegateTargetBusy
	}
	for id, s := range exact {
		if live := c.live[id]; live == nil || live.runtime != s {
			return blockers, nil, errDelegateTargetBusy
		}
	}
	return blockers, sessions, nil
}

// retirementOwnerScanLocked performs the in-memory owner scan shared by the full
// and non-blocking reads. The caller must hold c.mu; it does no filesystem or
// per-Session work. It returns the owner blockers, the live sessions for members
// with a resident runtime, the exact runtime pointer per member (the full read
// revalidates these after dropping mu), the durable descriptors, and the sorted
// member ids. Noted wakes are not part of this scan: the full read decides
// attention from each member's transcript fold, and the non-blocking read adds
// retirementWakeBlockersLocked as its in-memory proxy.
func (c *delegateTreeController) retirementOwnerScanLocked(members map[string]struct{}) (
	blockers []RetirementBlocker,
	sessions []*Session,
	exact map[string]*Session,
	descriptors map[string]delegatestore.Descriptor,
	ids []string,
) {
	block := func(id string) {
		blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
	}
	// Root-owned and not-yet-durable registrations must also block an empty tree.
	if c.closing || c.stop != nil || len(c.reclamations) != 0 || len(c.reclaiming) != 0 || len(c.reservations) != 0 || len(c.inputClaims) != 0 || len(c.steeringClaims) != 0 || len(c.modelClaims) != 0 || len(c.settlementClaims) != 0 || len(c.work) != 0 || len(c.deliveries) != 0 || len(c.deliveryClaims) != 0 || len(c.quietClaims) != 0 || len(c.watchEnqueues) != 0 || len(c.watchDeliveries) != 0 || len(c.reconcileOrder) != 0 || c.owedAdmission || c.turnsInUse != 0 || c.drivesInUse != 0 || c.runtimeReclamationIntersectsProcessWorkLocked(members) {
		block("")
	}
	if c.stopDriver != nil {
		select {
		case <-c.stopDriver.done:
		default:
			block("")
		}
	}
	ids = make([]string, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	// Validate ancestry before using postorder; corrupt cycles must not loop.
	ordered := make([]string, 0, len(ids))
	visited := make(map[string]bool)
	visiting := make(map[string]bool)
	var visit func(string)
	visit = func(id string) {
		if visiting[id] {
			block(id)
			return
		}
		if visited[id] {
			return
		}
		visiting[id] = true
		if a := c.durable[id]; a != nil && a.Descriptor.ParentDelegateID != "" {
			if _, ok := members[a.Descriptor.ParentDelegateID]; !ok {
				block(id)
			} else {
				visit(a.Descriptor.ParentDelegateID)
			}
		}
		visiting[id] = false
		visited[id] = true
		ordered = append(ordered, id)
	}
	for _, id := range ids {
		visit(id)
	}
	exact = make(map[string]*Session)
	descriptors = make(map[string]delegatestore.Descriptor)
	for _, id := range slices.Backward(ordered) {
		a := c.durable[id]
		if a == nil {
			block(id)
			continue
		}
		descriptors[id] = a.Descriptor
		if a.CurrentRunOpen || a.Phase != delegatestore.PhaseIdle && a.Phase != delegatestore.PhaseClosed || c.hasDeliverableReportLocked(a) || a.PendingStopSeq != 0 || a.PreparedTerminal != nil {
			block(id)
		}
		if live := c.live[id]; live != nil {
			if live.binding != nil || live.recoveryRequired || live.finalizationRecoveryRequired || live.recoveryRunnerPending || liveGenerationOwesSteering(live) || len(live.waiters) != 0 || live.quietClaim != nil || len(live.attentionIDs) != 0 {
				block(id)
			}
			if live.runtime != nil {
				exact[id] = live.runtime
				sessions = append(sessions, live.runtime)
			}
		}
	}
	for id := range c.live {
		if _, ok := members[id]; !ok {
			block(id)
		}
	}
	return blockers, sessions, exact, descriptors, ids
}

// hasDeliverableReportLocked reports whether aggregate holds a delivery this
// process can make. One for an unavailable owner waits for the owner's return or
// the next bootstrap. Callers must hold c.mu.
func (c *delegateTreeController) hasDeliverableReportLocked(aggregate *delegatestore.Aggregate) bool {
	return slices.ContainsFunc(aggregate.PendingDeliveries, func(delivery delegatestore.PendingDelivery) bool {
		return c.storageBlockLocked(delivery.OwnerDelegateID) == nil
	})
}

// delegateOwesUnheldAttentionLocked reports whether the delegate's durable
// queue still holds a row a generation could present. A stop-held row is
// deliberately quiet: it must neither re-drive the delegate nor block its
// tree's retirement until a fresh wake or an explicit send releases it.
// Callers must hold c.mu.
func (c *delegateTreeController) delegateOwesUnheldAttentionLocked(delegateID string) bool {
	return len(c.delegateAttentionUnheldIDsLocked(delegateID)) != 0
}

// retirementWakeBlockersLocked is the non-blocking read's in-memory proxy for
// noted attention. That read deliberately skips the transcript folds the full
// read performs, so a resumable delegate's wake stays a cautious blocker even
// when its transcript already resolved the item. The full read never uses this.
// Resumable alone excludes a closed delegate: every fold transition into
// PhaseClosed requires !Resumable. Callers must hold c.mu.
func (c *delegateTreeController) retirementWakeBlockersLocked() []RetirementBlocker {
	var blockers []RetirementBlocker
	for id, aggregate := range c.durable {
		if aggregate == nil || !aggregate.Resumable || c.storageBlockLocked(id) != nil {
			continue
		}
		if c.delegateOwesUnheldAttentionLocked(id) {
			blockers = append(blockers, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID, DelegateID: id})
		}
	}
	return blockers
}

// retirementNonBlockingEvidenceRead reads the shared tree's in-memory owner state and
// every live member's non-blocking Session obligations. It deliberately skips the
// durable-only member validation the full read performs after dropping mu:
// schema.LoadSessionMeta, os.Stat, readExistingDelegateAttentionFold and
// retirementColdEvidence (including its background-context jobs.jsonl scan) all do
// unbounded filesystem I/O, which an attempt may not wait on while work is
// admitted. The in-memory owner state is kept because it carries obligations that
// are not lease-backed (reconciliation, stop, owed admission, in-use turns and
// drives, claimed deliveries); the full read re-checks the cold members once
// nothing is admitted, which is the only time the complete set is required.
//
// The owner scan is taken with TryLock, not Lock: c.mu is itself held across a
// durable delegate-store append (appendResumabilityClosureLocked ->
// appendLocked -> store.AppendBatch, delegate_tree_controller.go:830,303,309),
// so blocking on it would wait on admitted work. When the owner is mid-append the
// in-memory owner state cannot be read, and it carries obligations that are not
// lease-backed, so returning nothing would silently under-report a possible
// blocker. This fails closed with a placeholder rather than asserting the tree is
// clear.
//
// includeNaming keeps every member's own naming.pending contribution (#4055):
// true for the claim snapshot; false for the manual retire's wait pre-check.
// When c.mu is busy the owner scan and the members cannot be read, but the root
// runtime is read without c.mu and still counts; the unread part must not
// fabricate a reason to skip a wait, so the pre-check keeps today's wait on it
// and the snapshot keeps the fail-closed placeholder.
func (c *delegateTreeController) retirementNonBlockingEvidenceRead(includeNaming bool) []RetirementBlocker {
	if c == nil {
		return nil
	}
	if !c.mu.TryLock() {
		// The owner scan needs c.mu, so the tree's own owner state and every
		// member are unreadable now. The root runtime is read without c.mu, so its
		// obligations stay readable and still count. The wait pre-check must not
		// skip a wait on the unread part, so it returns only the root's evidence
		// and otherwise keeps today's wait; the decision snapshot also adds the
		// fail-closed placeholder below.
		var root []RetirementBlocker
		if c.rootRuntime != nil {
			root = c.rootRuntime.retirementNonBlockingEvidenceWithNaming(includeNaming)
		}
		if !includeNaming {
			return root
		}
		// The placeholder is deliberately shape-honest: an empty DelegateID names
		// no specific delegate, because none was read. It states that root-owned
		// tree state exists and could not be inspected, not that a particular
		// delegate is blocked. It never gates the retire/refuse decision, which
		// uses retirementEvidence (blocks for c.mu); it can only add a caution to
		// an already-refusing diagnostic snapshot.
		return append(root, RetirementBlocker{Category: "delegate", SessionID: c.rootSessionID})
	}
	members := make(map[string]struct{}, len(c.durable))
	for id := range c.durable {
		members[id] = struct{}{}
	}
	blockers, sessions, _, _, _ := c.retirementOwnerScanLocked(members)
	blockers = append(blockers, c.retirementWakeBlockersLocked()...)
	c.mu.Unlock()
	for _, s := range sessions {
		blockers = append(blockers, s.retirementNonBlockingEvidenceWithNaming(includeNaming)...)
	}
	if c.rootRuntime != nil {
		blockers = append(blockers, c.rootRuntime.retirementNonBlockingEvidenceWithNaming(includeNaming)...)
	}
	return blockers
}

// releaseRetiredRuntimes changes only exact process pointers after their owner
// reports release. It never closes resumability or appends durable events.
func (c *delegateTreeController) releaseRetiredRuntimes(exact map[string]*Session) error {
	defer c.retirementChanged()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retirementClaim == nil {
		return ErrRetirementUnavailable
	}
	for id, s := range exact {
		c.clearResidentRuntimeIfExactLocked(id, s)
	}
	c.evidenceVersion++
	return nil
}
