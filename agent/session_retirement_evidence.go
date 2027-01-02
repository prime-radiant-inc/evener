package agent

import (
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/retirement"
)

// ExternalChildRetirementBlocked reports a host's local obligations, including jobs and
// watches. The external owner fences admission and checks each host separately.
func ExternalChildRetirementBlocked(s *Session) bool {
	blockers, err := s.retirementEvidence()
	return err != nil || len(blockers) != 0
}

// retirementEvidence reads only this Session's owners. The shared delegate
// controller invokes it once per exact resident, outside its mutex and before
// revalidating the captured tree version and pointers. It never scans that tree.
func (s *Session) retirementEvidence() ([]RetirementBlocker, error) {
	blockers := s.retirementLocalBlockers()
	blockers = append(blockers, s.retirementDelegateBlockers()...)
	// Root attention cached behind a Stop's park or a permanent provider
	// failure's pause is not work this process can do: it waits for the user,
	// and both the attention (transcript fold) and the park (the durable
	// queue/steering holds) are restored by the next resume. A fresh delegate
	// wake or a paced retry is still work. This is pendingRootDelegateAttention's
	// rule, applied inside the one attentionMu section below rather than
	// through it: an arm-retry callback moves IDs from delegateAttentionArmIDs
	// to rootAttentionWakeIDs under attentionMu, and only a single section sees
	// that handoff atomically. The park is read first, the lock order
	// rootAttentionRailParked documents.
	if s.retirementAttentionBlocked(s.rootAttentionRailParked()) {
		blockers = append(blockers, RetirementBlocker{Category: "notification", SessionID: s.id})
	}
	if state, ok := s.getOrCreateGoalStore().Snapshot(); ok && state.Status == goal.StatusActive {
		blockers = append(blockers, RetirementBlocker{Category: "autonomous", SessionID: s.id})
	}
	if s.jobManager != nil {
		jobs := s.jobManager.retirementObservation(false)
		if s.cfg.ToolsOnlyChild {
			s.pendingJobNotifsMu.Lock()
			jobs.ChildCompletions = s.jobNotifs.QueuedCompletions()
			if len(jobs.ChildCompletions) != s.jobNotifs.Owed() {
				blockers = append(blockers, RetirementBlocker{Category: "notification", SessionID: s.id})
			}
			s.pendingJobNotifsMu.Unlock()
		}
		local, err := jobs.Evidence(s.id)
		for _, blocker := range local {
			blockers = append(blockers, RetirementBlocker(blocker))
		}
		if err != nil {
			return blockers, err
		}
	}
	return blockers, nil
}

// retirementNonBlockingEvidenceWithNaming reads this Session's obligations
// whose owner locks cannot be held across admitted durable I/O, so a claim
// attempt may call it while work is admitted without ever waiting on one of
// those locks. It may do a bounded read of the job journal. It is the subset
// of retirementEvidence that omits retirementDelegateBlockers (the delivery and
// child-manager locks) and the shared tree's durable-member validation; the
// attention registry and the job manager's counters are read through their own
// non-blocking forms.
//
// It is deliberately partial, not a claim that the omitted work is always covered
// by a live lease: retirementDelegateBlockers (delegate delivery residue and the
// child-manager locks) and the tree's durable-only member validation can each
// outlive the lease that created them. An early return that takes this read can
// therefore under-report those; it does not invent an obligation it did not read
// (a busy owner lock yields silence in the pre-check), and the full read that
// gates the actual retire/refuse decision runs only once nothing is admitted.
//
// includeNaming keeps this Session's namer's own naming.pending contribution
// (#4055): the claim snapshot passes true; the manual retire's wait pre-check
// passes false, because it waits for a namer and nothing else, and naming.pending
// reports the same "autonomous" category as an active goal, so the namer's
// contribution has to be dropped by identity rather than filtered by category.
// It is also the snapshot/pre-check split for the fail-closed cautions: true
// lets an unreadable source add a shape-honest placeholder to a diagnostic
// snapshot, false keeps the wait pre-check silent on it.
func (s *Session) retirementNonBlockingEvidenceWithNaming(includeNaming bool) []RetirementBlocker {
	blockers := s.retirementLocalBlockersWithNaming(includeNaming)
	blockers = append(blockers, s.retirementNonBlockingAttention(includeNaming)...)
	if state, ok := s.getOrCreateGoalStore().Snapshot(); ok && state.Status == goal.StatusActive {
		blockers = append(blockers, RetirementBlocker{Category: "autonomous", SessionID: s.id})
	}
	if s.jobManager != nil {
		jobs := s.jobManager.retirementObservation(true)
		for _, blocker := range jobs.NonBlockingEvidence(s.id, includeNaming) {
			blockers = append(blockers, RetirementBlocker(blocker))
		}
	}
	return blockers
}

// retirementAttentionBlocked reports whether the attention registry holds an
// obligation. parked is rootAttentionRailParked's answer, read before
// attentionMu per the lock order that function documents. It takes attentionMu.
func (s *Session) retirementAttentionBlocked(parked bool) bool {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	return s.retirementAttentionBlockedLocked(parked)
}

// retirementAttentionBlockedLocked is the one attention predicate shared by the
// full and non-blocking reads, so the two cannot drift. Callers hold
// attentionMu; parked is the durable rail hold, read before the lock. It never
// calls rootAttentionRailParked itself, so it cannot invert that lock order.
// stableAttentionRetry is deliberately absent: the full read does not count it,
// so counting it here would change the decision read.
func (s *Session) retirementAttentionBlockedLocked(parked bool) bool {
	deferred := s.rootAttentionPaused && !s.rootAttentionWake && !s.rootAttentionRetry.Active()
	rootAttentionPending := len(s.rootAttentionWakeIDs) != 0 && !parked && !deferred
	return rootAttentionPending || s.rootAttentionRetry.Active() || s.attentionCallbacks != 0 || len(s.delegateAttentionArmIDs) != 0 || s.delegateAttentionArmRetry.Active()
}

// retirementNonBlockingAttention reads the attention registry without waiting
// on admitted transcript work. attentionMu is held across a durable transcript
// fold (rearmRootDelegateAttentionFromTranscript), so the read uses TryLock,
// mirroring the tree read's owner TryLock branch (#4055). A busy lock reports
// nothing for the manual retire's wait pre-check, so the retire keeps waiting
// rather than treating contention as clear; reportUnreadable adds the
// shape-honest "notification" caution the diagnostic snapshot uses. parked is
// read before the lock, the order rootAttentionRailParked documents.
func (s *Session) retirementNonBlockingAttention(reportUnreadable bool) []RetirementBlocker {
	if s == nil {
		return nil
	}
	parked := s.rootAttentionRailParked()
	if !s.attentionMu.TryLock() {
		if !reportUnreadable {
			return nil
		}
		return []RetirementBlocker{{Category: "notification", SessionID: s.id}}
	}
	blocked := s.retirementAttentionBlockedLocked(parked)
	s.attentionMu.Unlock()
	if !blocked {
		return nil
	}
	return []RetirementBlocker{{Category: "notification", SessionID: s.id}}
}

// retirementLocalBlockers reads this Session's lease-free in-memory obligations.
// Every lock it takes (s.mu, clientMutationsInitMu, the committed-generation
// stateMu, pendingJobNotifsMu, the goal store) is held only for an in-memory read
// and never across durable I/O, so a caller may invoke it while work is admitted.
func (s *Session) retirementLocalBlockers() []RetirementBlocker {
	return s.retirementLocalBlockersWithNaming(true)
}

// retirementLocalBlockersWithNaming is retirementLocalBlockers with the
// naming.pending contribution optionally omitted; see
// RetirementController.nonBlockingEvidenceRead for why the manual retire's
// pre-check omits it.
func (s *Session) retirementLocalBlockersWithNaming(includeNaming bool) []RetirementBlocker {
	blockers := s.retirementInputBlockers()
	s.mu.Lock()
	if len(s.envWork) != 0 || len(s.disposeRetirement) != 0 || len(s.pendingReLock) != 0 {
		blockers = append(blockers, RetirementBlocker{Category: "environment", SessionID: s.id})
	}
	if s.questions.HasPendingAskOrAnswer() {
		blockers = append(blockers, RetirementBlocker{Category: "question", SessionID: s.id})
	}
	if includeNaming && s.naming.Status().Pending != 0 {
		blockers = append(blockers, RetirementBlocker{Category: "autonomous", SessionID: s.id})
	}
	s.mu.Unlock()
	s.pendingJobNotifsMu.Lock()
	retry := s.jobNotifs.RetryState()
	// The full check matches child notices against their durable generations.
	if (!s.cfg.ToolsOnlyChild && s.jobNotifs.Owed() != 0) || retry.Active() || s.jobNotifyCallbacks != 0 {
		blockers = append(blockers, RetirementBlocker{Category: "notification", SessionID: s.id})
	}
	s.pendingJobNotifsMu.Unlock()
	return blockers
}

// rematerializeDurablePendings can hold jm.mu across a store load, so a
// non-blocking read must try the lock. The journal directory is immutable;
// retirement can check it independently after the live observation returns.
func (jm *jobManager) retirementObservation(nonBlocking bool) retirement.JobObservation {
	if nonBlocking {
		if !jm.mu.TryLock() {
			return retirement.JobObservation{Dir: jm.dir, Busy: true}
		}
	} else {
		jm.mu.Lock()
	}
	defer jm.mu.Unlock()
	return retirement.JobObservation{
		Dir:          jm.dir,
		Running:      jm.runs.Len() != 0,
		WatchPending: jm.watchRetirementPendingLocked(),
	}
}

// watchRetirementPendingLocked reports whether this manager holds watch work
// retirement must refuse over. Caller holds jm.mu.
func (jm *jobManager) watchRetirementPendingLocked() bool {
	watchPending := jm.watches.Len() != 0
	for cfg := range jm.watches.Detached() {
		watchPending = watchPending || len(cfg.pending) != 0
	}
	// Claimed stable deliveries (receipts awaiting commit) and retained
	// settlement retries are process-only owner state; the session pending-work
	// inventory already treats them as outstanding, so evidence must too.
	return watchPending || jm.watchSends.HasReceipts() || jm.watchSends.HasPendingRetries()
}
