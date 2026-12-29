package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
)

type drainAbandonedChild struct {
	delegateID string
	generation uint64
}

type drainGraceChild struct {
	delegateID                 string
	generation                 uint64
	latestProductiveActivityAt time.Time
	secondWindowStartedAt      time.Time
}

// delegateDrainPolicy owns the drain's decisions about delegates: per-invocation
// grace windows and per-child-generation abandonment stamps.
//
// Grace windows hold one open generation through two full stall windows. They
// are transient to one DrainJobTree invocation, restart on drain progress that
// only advances the second window, and are cleared when the invocation begins
// or ends. Abandonment stamps outlive an invocation and name one exact child
// generation, so an old stamp never fences a resumed successor. The two
// memories stay separate for those different lifetimes.
//
// LOCK ORDER: mu is a leaf — nothing is acquired under it.
type delegateDrainPolicy struct {
	mu        sync.Mutex
	grace     map[string]drainGraceChild
	abandoned map[string]drainAbandonedChild
}

// drainGraceResult reports what one drain pass did with a child's grace window.
type drainGraceResult uint8

const (
	// drainGraceWalkChild means the child is outside the abandonment policy or
	// its first window has not completed: any phase is cleared and the caller
	// keeps walking the child's subtree this pass.
	drainGraceWalkChild drainGraceResult = iota
	// drainGracePending means window two was just armed or is already running for
	// this generation, so the child remains outstanding.
	drainGracePending
	// drainGraceRestarted means productive progress cleared the phase and
	// restarted window one; this pass does not walk the child's subtree.
	drainGraceRestarted
	// drainGraceAbandoned means a full second window followed the first for this
	// exact generation; the caller records the abandonment stamp.
	drainGraceAbandoned
)

// DrainStallTimeout bounds how long the one-shot drain will keep blocking on a
// subtree that is outstanding but has NO live or deliverable component anywhere
// (a genuine stall — see drainSubtreeIsStalled). It is a defense-in-depth
// backstop for an unknown future stranding class: in a correct build the drain
// self-heals (rematerializeDurablePendings) and this predicate is never true for
// long, so the timeout only bites a regression. It is deliberately GENEROUS —
// a stalled tree owes no live work, so waiting two minutes before giving up
// costs nothing but guarantees an otherwise-forever hang cannot survive it.
// A package var (not a const) so tests override and restore it without wall
// time, matching the close-cascade budget in jobs.go. It is EXPORTED because the
// drain's only end-to-end shape is a whole one-shot `evener run`, which lives
// in another module (cmd/evener) and so cannot reach an unexported var — the
// same reason SessionConfig.LLMRetryPolicy is exported. Nothing in production
// assigns it; the drain is a process-wide policy, so a process-wide var is its
// home and no per-session plumbing is needed for descendants.
var DrainStallTimeout = 2 * time.Minute

// drainRecheckInterval bounds how long DrainJobTree blocks between explicit
// completion wakes. The outstanding count is race-free, so a re-check can never
// return prematurely; this ticker is only a lost-wake backstop and the cadence
// at which the drain re-kicks drive-down for any stranded descendant, so it is
// kept well above the completion-wake rate to avoid re-scanning the durable log
// under jm.mu more often than necessary.
const drainRecheckInterval = 250 * time.Millisecond

// drainIdleBackoffFullRatePasses bounds how many consecutive quiet drain passes
// run the full kick before the loop throttles it. A quiet pass is one that
// consumed its top-of-loop wake edge clear, ran no notification turn, and saw
// no newly-appeared outstanding work; every one of those resets the streak
// (see the loop). The ticker itself is NEVER reset or removed: it stays the
// 250ms lost-wake backstop, every tick is still consumed, and only the
// kickDriveTree fan-out (per-session rematerialize loads, watch-send delivery,
// delegate flushes, subtree recursion) is skipped on throttled passes. All
// clock-driven verdicts — abandonment windows, the stall watchdog, the
// undisposed-background escalation — still run every pass, so their timing is
// unchanged.
//
// The prefix is deliberately generous: deterministic drivers single-step the
// loop with a handful of recheck ticks (the stall/grace drivers send at most
// about half a dozen), and every one of those ticks must still kick, so the
// full-rate window covers them with wide margin. Only a drain that sits quiet
// for seconds — a long build, a wedged delegate — reaches the throttled tiers:
// every 4th pass (~1s cadence), then every 20th (~5s). Any real work (a wake
// edge, a turn, newly-appeared outstanding work) drops back to full rate, so a
// completion never waits out a backoff to be noticed: wakes still wake
// immediately through waitDrainWake.
const drainIdleBackoffFullRatePasses = 16

// drainIdleBackoffSlowEvery is the kick cadence once a drain has been quiet
// past the full-rate prefix: every 4th 250ms pass, about 1s between kicks.
const drainIdleBackoffSlowEvery = 4

// drainIdleBackoffDeepAfter is the quiet-pass count past which the loop drops
// to its slowest kick cadence.
const drainIdleBackoffDeepAfter = 48

// drainIdleBackoffDeepEvery is the slowest kick cadence: every 20th 250ms
// pass, about 5s between kicks. The ticker still fires at 250ms — this only
// spaces out the expensive fan-out while nothing is changing.
const drainIdleBackoffDeepEvery = 20

// isOwnedDrainJob reports whether rec is a managed job owned by sessionID. The
// durable record does not reliably preserve a shell's original execution mode,
// so ownership and job type are the complete drain contract.
func isOwnedDrainJob(rec *jobstore.JobRecord, sessionID string) bool {
	if rec == nil {
		return false
	}
	if rec.OwnerSessionID != "" && rec.OwnerSessionID != sessionID {
		return false
	}
	return rec.Type == jobstore.JobShell
}

// outstandingDrainJobCount reports how many managed jobs still owe this session
// a completion notification turn. A managed job counts while it is either still
// in the running map (not yet finalized) or recorded terminal with an owner
// notification that is pending but not yet delivered. A finalizing job has
// handed its completion to the owner once its record reads NotifyDelivered or
// NotifyConsumed, or, for a stable delegate owner, once its exact completion
// attention is committed or resolved in the delegate store or already presented
// in the owner's active turn. Any of those states means the wake published or
// the receiver already presented it, so the job only waits for
// its running-map delete and no longer counts.
//
// Both halves are needed to be race-free against the finalization sequence
// (jobs.go armFinalizedJob): the running-map membership covers the window from
// EventJobFinished until the durable EventJobNotificationPending is written; the
// NotifyPending record covers the later window after the job is deleted from the
// running map but before its in-memory notification is enqueued. A suppressed
// (watch-origin) notification never reaches NotifyPending, so it correctly stops
// counting once the job leaves the running map — the drain must not wait on a
// notification that will never arrive.
//
// The durable snapshot and the running-map read are taken under the SAME jm.mu
// hold. armFinalizedJob deletes from the running map under jm.mu and appends
// EventJobNotificationPending before that delete, so while this holds jm.mu a
// finalizing managed job is either still in the running map (delete blocked) or its
// NotifyPending record is already durable (delete done, its earlier append
// visible to Load). Loading the store outside the lock would reopen the
// stale-snapshot window. Store never acquires jm.mu, so jm.mu -> store.mu is a
// consistent order with no inverse. The committed-attention probe needs the
// delegate controller's lock, which never nests inside jm.mu: candidates are
// snapshotted under jm.mu and probed only after it is released. The probe state
// is monotonic (uncommitted -> committed -> resolved), so answering it late can
// only stop counting a job whose completion has already published. A store read
// error is returned, never folded into a zero count: an unreadable store is not
// quiescence.
func (jm *jobManager) outstandingDrainJobCount() (int, error) {
	ids, err := jm.outstandingDrainJobIDs()
	return len(ids), err
}

// outstandingDrainJobIDs lists the job ids outstandingDrainJobCount counts: this
// session's own managed jobs still in the running map, plus its own managed jobs
// recorded terminal with a NotifyPending owner notification. The stall watchdog
// uses the ids to name the stuck managed job(s) in its warning; the count is just
// len() of this list, so the two can never disagree.
func (jm *jobManager) outstandingDrainJobIDs() ([]string, error) {
	ids, _, err := jm.outstandingDrainJobIDsByBackground()
	return ids, err
}

// outstandingDrainJobIDsByBackground returns outstandingDrainJobIDs together
// with the subset of them that are LIVE background shells, read from one
// running-map snapshot so the two lists can never disagree.
//
// background is read off the RUNNING MAP's own record. JobRecord.Background is
// json:"-" — no event carries it, it is stamped in memory at launch or
// promotion and nowhere else — so a record folded from the store always reads
// false whatever the job did. That is what isOwnedDrainJob's "does not
// reliably preserve a shell's original execution mode" comment refers to, and
// it is why the durable NotifyPending half below contributes to `all` only: a
// terminal job still owing a notification is deliverable work the drain
// resolves on its own, and calling it background would let the undisposed-job
// announcement fire while real progress was one turn away.
func (jm *jobManager) outstandingDrainJobIDsByBackground() (all, background []string, err error) {
	jm.mu.Lock()
	recs, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		_, running := jm.running[rec.JobID]
		return running || (rec.NotifyState == jobstore.NotifyPending && isOwnedDrainJob(rec, jm.sessionID))
	})
	if err != nil {
		jm.mu.Unlock()
		return nil, nil, err
	}
	stableOwner := jm.stableOwner
	parentDelegateID := jm.parentDelegateID
	counted := make(map[string]bool)
	var ids []string
	finalizing := make(map[string]string)
	for id, run := range jm.running {
		if isOwnedDrainJob(run.rec, jm.sessionID) {
			// The arm that wakes the owner runs while the job is still in the
			// running map. Once the completion has reached the delegate's
			// attention rail, the delegate's un-presented attention row keeps
			// the subtree drainable (subagentHasDrainableWork), so this job must
			// not also read as work the completion wake still owes. Otherwise
			// the woken delegate quietly yields instead of sending its report.
			if rec := recs[id]; rec != nil && run.terminal != nil &&
				rec.TerminalGen == run.terminal.generation &&
				(rec.NotifyState == jobstore.NotifyDelivered || rec.NotifyState == jobstore.NotifyConsumed) {
				continue
			}
			counted[id] = true
			ids = append(ids, id)
			if stableOwner != nil && parentDelegateID != "" && run.terminal != nil &&
				run.rec != nil && run.rec.Type == jobstore.JobShell && run.rec.ParentDelegateID == parentDelegateID {
				finalizing[id] = stableShellAttentionID(id, run.terminal.generation)
			}
			// A job whose terminal record exists is finalizing (armFinalizedJob
			// is between its EventJobFinished and its running-map delete): one
			// wake from delivery, never an undisposed job to announce.
			if run.rec.Background && run.stopStatus == "" && run.terminal == nil {
				background = append(background, id)
			}
		}
	}
	for id, rec := range recs {
		if counted[id] {
			continue
		}
		// Only this session's OWN managed-job notifications hold the drain open. A
		// forwarded descendant copy (OwnerSessionID names a child, not this
		// session) is a drive signal for that child's attention; the child is
		// covered by the recursive tree walk — and skipped there when stop-gated.
		// Counting the forwarded copy here would hang the drain on a stop-gated
		// child that nothing will ever settle (matches the owned-records filter in
		// armPendingTerminalNotifications).
		if isOwnedDrainJob(rec, jm.sessionID) && rec.NotifyState == jobstore.NotifyPending {
			ids = append(ids, id)
			if stableOwner != nil && parentDelegateID != "" && rec.Type == jobstore.JobShell &&
				rec.ParentDelegateID == parentDelegateID && rec.TerminalGen != "" {
				finalizing[id] = stableShellAttentionID(id, rec.TerminalGen)
			}
		}
	}
	jm.mu.Unlock()
	// Probe the delegate store only after releasing jm.mu: the controller lock
	// must never nest inside the job manager's, and a committed attention row
	// already means the wake published (the arm commits before it notifies). A
	// drain recheck can also present an uncommitted row queued by
	// appendDelegateNotificationDurably before the arm commits, so active-turn
	// coverage of that attention ID already hands the completion off too.
	if stableOwner != nil && len(finalizing) > 0 {
		kept := ids[:0]
		for _, id := range ids {
			attentionID, isFinalizingShell := finalizing[id]
			if isFinalizingShell &&
				(stableOwner.delegateController.delegateAttentionCommittedOrResolved(parentDelegateID, attentionID) ||
					stableOwner.hasPresentedAttentionInActiveTurn(attentionID)) {
				continue
			}
			kept = append(kept, id)
		}
		ids = kept
	}
	return ids, background, nil
}

// hasRunningDrainJob reports whether any managed job is still in the running
// map — a managed job that has not finalized is LIVE work (a long build, a slow
// tool), never a stall. The drain stall watchdog treats a running managed job
// anywhere in the subtree as a reason to keep waiting.
func (jm *jobManager) hasRunningDrainJob() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, run := range jm.running {
		if isOwnedDrainJob(run.rec, jm.sessionID) {
			return true
		}
	}
	return false
}

// runningOwnedShellJobs reports how many of this session's own managed shell
// jobs are still in the running map, and when the oldest of them started. It is
// the same set hasRunningDrainJob tests, counted instead of tested, so a row
// that says a delegate waits names exactly the jobs holding it open.
//
// One jm.mu hold covers both answers: a finalizing job leaves the map under the
// same lock, so a caller can never pair a count taken before that delete with a
// start taken after it. An unstated start is skipped rather than reported as
// the zero time — a job with no start cannot claim to be the oldest wait.
func (jm *jobManager) runningOwnedShellJobs() (int, time.Time) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	count := 0
	var oldest time.Time
	for _, run := range jm.running {
		if !isOwnedDrainJob(run.rec, jm.sessionID) {
			continue
		}
		count++
		started := run.rec.StartedAt
		if started.IsZero() {
			continue
		}
		if oldest.IsZero() || started.Before(oldest) {
			oldest = started
		}
	}
	return count, oldest
}

// ManagedJobsFinalizedForTest reports whether none of this session's own
// managed jobs is still inside finalization: the running map is clear of them,
// which — because armFinalizedJob (jobs.go) appends the durable
// EventJobNotificationPending BEFORE it deletes the running entry — means every
// completion this drain owes the model is already recorded as a pending owner
// notification.
//
// Test-only seam. cmd/evener's drain tests hold the drain until the shell they
// launched has left the running map, so their scripted provider steps start
// from the state a real run reaches after the completion wake: the owner
// notification durable and on its way to the queue. A drain that starts
// earlier does not announce a finished shell — a job still in the running map
// with its terminal record written is excluded from the background set
// (outstandingDrainJobIDsByBackground), and after the delete the NotifyPending
// record is deliverable work both the sole-reason test and
// subtreeHasLiveTerminalDrainWork count. What the barrier buys the scripts is
// a fixed step order, the completion as the next turn, instead of a race
// between the drain's first pass and an executor exit the manager cannot see
// until Wait returns.
func (s *Session) ManagedJobsFinalizedForTest() bool {
	if s == nil || s.jobManager == nil {
		return false
	}
	return !s.jobManager.hasRunningDrainJob()
}

// treeHasOutstandingWork reports whether this session or any live descendant in
// its managed-job subtree still owes drain work: an outstanding managed job, a
// pending job notification, a pending caller-targeted watch send, a pending
// delegate delivery, an in-flight stable delegate run, or an in-flight drive
// turn. Close() cancels the whole subtree, so the one-shot drain must settle
// all of it — a root whose direct managed job finished after spawning its own
// fire-and-return managed job or stable delegate is not quiescent until that
// descendant's work drains too.
//
// hasPendingDelegateDeliveries matters here for a straddle PRI-2441's own fix
// does not cover: acceptDelegateDeliveryPlan defers a delivery into that queue
// (instead of delivering it inline) whenever the receiving session is
// SessionProcessing at that instant — e.g. a second, unrelated delegate's
// completion targeting this session while the drain's own notification turn is
// already running one delivery. The defer calls notify() exactly once; nothing
// else about the session's state changes. Without this check, that one wake can
// be consumed by a later pass with the delivery still sitting unflushed, and
// the drain declares quiescence with a real completion undelivered. kickDriveTree
// (below) is what actually resolves a pending delivery once this check keeps the
// drain from quiescing prematurely — the two halves both matter, see kickDriveTreeWith.
//
// A store read error is propagated (not folded into quiescence): the drain must
// neither Close() on an unreadable store nor spin on it forever, so the loop
// surfaces the failure instead.
func (s *Session) treeHasOutstandingWork() (bool, error) {
	if s.jobManager != nil {
		n, err := s.jobManager.outstandingDrainJobCount()
		if err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return s.treeHasOutstandingWorkBesidesOwnJobs()
}

// subagentHasDrainableWork reports whether a subagent has live owned work or an
// unpresented automatic delegate attention row (such as a completed owned shell
// persisted by persistStableShellAttention or a nested delegate update/report)
// that drainForFinalization will run a notification turn for.
//
// treeHasOutstandingWork runs BEFORE reading automatic delegate attention:
// armFinalizedJob persists stable shell attention before deleting the job from
// jm.running, so checking running/pending first and persisted attention second
// closes the handoff window between them. Attention rows already presented in
// the currently active turn's coverage are excluded because the model already
// read them and finishAttentionTurn resolves them on turn exit.
func (s *Session) subagentHasDrainableWork() (bool, error) {
	outstanding, err := s.treeHasOutstandingWork()
	if err != nil || outstanding {
		return outstanding, err
	}
	if s == nil || s.owningDelegateID == "" {
		return false, nil
	}
	ids, err := s.automaticDelegateAttentionIDs()
	if err != nil {
		return false, err
	}
	if len(ids) == 0 {
		return false, nil
	}
	keepAll := !s.communicatedUnblocked()
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	for _, id := range ids {
		if !keepAll && !isDelegateUpdateAttentionID(id) {
			continue
		}
		if s.attentionCov.hasPresented(id) {
			continue
		}
		return true, nil
	}
	return false, nil
}

// treeHasOutstandingWorkBesidesOwnJobs is treeHasOutstandingWork with this
// session's OWN outstanding managed jobs left out — every other signal, at every
// level, including a descendant's managed jobs.
//
// The undisposed-background-job announcement needs exactly this question. It
// fires only when the drain's sole remaining reason to wait is a background
// shell of this session's, and it measures that on this session's own
// outstanding set; but the drain blocks on the whole SUBTREE. A live child
// keeps treeHasOutstandingWork true while this session's own set is just the
// background shell, so without this split the announcement would name a false
// reason to the model.
func (s *Session) treeHasOutstandingWorkBesidesOwnJobs() (bool, error) {
	if s.jobManager != nil && s.jobManager.hasPendingWatchSends() {
		return true, nil
	}
	if s.peekNotifications() > 0 {
		return true, nil
	}
	if s.hasPendingDelegateDeliveries() {
		return true, nil
	}
	// A Stop's park defers pending attention to re-engagement, so it must
	// not hold a drain open either.
	if s.pendingRootDelegateAttention() {
		return true, nil
	}
	if s.hasPendingDelegateAttentionArmRetry() {
		return true, nil
	}
	// Attention a foreign-held lane has quieted is owed and retried, not
	// deliverable: counting it would hold this drain open until its context is
	// cancelled, the same give-up the drain-abandoned child gate below grants.
	if s.hasDeliverableDelegateAttention() {
		return true, nil
	}
	for _, sub := range s.liveDirectSubagents() {
		active, child := s.subagentActive(sub)
		if child != nil && (s.childStopGated(child.id) || s.childDrainAbandoned(child.id)) {
			// A deliberately stopped or drain-abandoned child is never driven —
			// driveChildrenWithUndeliveredAttention skips both gates — so its
			// attention will never be delivered. Counting it (or its subtree) would
			// hang the drain forever, so match the drive gate and skip it.
			//
			// The abandoned gate belongs here as much as in
			// subtreeHasLiveComponent, and #382 item 3 is why: the
			// undisposed-background-job announcement fires only when those jobs
			// are the SOLE reason to wait, and it measures "sole" through this
			// function. With the gate only on the liveness side, one running
			// background shell kept subtreeHasLiveComponent true (so the stall
			// watchdog never armed) while one wedged delegate kept this true (so
			// the announce ladder never armed): each escape suppressed by the
			// other family's work, both dead, forever.
			continue
		}
		if active {
			return true, nil
		}
		if child != nil && s.childFatalRunGated(child.id) {
			// A fatally failed child is never auto-driven after it settles, so its
			// own remaining attention cannot be delivered. Its terminal result is
			// delivered to the parent during finalization, however; active above
			// (including stillFinalizing) keeps the drain waiting until that
			// result is announced. Skip it only after the finalize tail releases it.
			continue
		}
		if child != nil && s.childDrainGracePending(child.id) {
			// Window two is still owed, so this remains outstanding work. Unlike an
			// abandoned child it must keep the undisposed-shell ladder from exiting
			// early in a mixed shell/delegate tree.
			return true, nil
		}
		// A delegate whose finish append failed reads quiet on its own run flags
		// but still holds an open generation behind the controller's recovery
		// latch. Report it outstanding-but-not-live: the drain waits, and the
		// stall watchdog gives up after DrainStallTimeout instead of quiescing on
		// an unsettled generation (finalizationRecoveryHolds; issue #179 item b).
		if s.childDelegateRecoveryHeld(child) {
			return true, nil
		}
		if child != nil {
			outstanding, err := child.treeHasOutstandingWork()
			if err != nil {
				return false, err
			}
			if outstanding {
				return true, nil
			}
		}
	}
	return false, nil
}

// childDelegateRecoveryHeld reports whether child names a stable delegate whose
// last generation failed its finish append and is still held behind the
// controller's recovery latch (see finalizationRecoveryHolds).
func (s *Session) childDelegateRecoveryHeld(child *Session) bool {
	return child != nil && child.owningDelegateID != "" && s.delegateController.finalizationRecoveryHolds(child.owningDelegateID)
}

// undisposedBackgroundDrainJobs reports the background shells that are the
// ONLY remaining reason this drain is still waiting AND that the model has not
// marked awaited with a watch — sorted, so callers can key escalation state on
// the set — and sole=false whenever anything else is outstanding.
//
// The conditions are each load-bearing. Restricting it to BACKGROUND shells
// separates a service the model started from a foreground command still
// finishing, which the drain resolves on its own. Requiring that ALL of this
// session's outstanding jobs are background keeps a live background job from
// suppressing a drain that legitimately owes a completion turn elsewhere.
// Requiring that nothing else in the subtree is outstanding keeps the claim
// honest: a live child is a real reason to wait, and telling the model
// otherwise would announce a false alarm. And an ARMED WATCH excuses a job
// entirely — it is the model's explicit "this terminates and I need its
// result", the one answer that means the drain should wait exactly as it
// always has.
func (s *Session) undisposedBackgroundDrainJobs() ([]string, bool, error) {
	undisposed, _, sole, _, err := s.backgroundDrainState()
	return undisposed, sole, err
}

// backgroundDrainState returns the current undisposed candidates, the sorted
// background set they came from, whether those candidates are the sole reason
// to wait, and whether every job in that set has a live watch. The last value
// lets the drain distinguish a watch-excused episode from an ordinary
// non-candidate pass, so clearing a watch can reset escalation state.
func (s *Session) backgroundDrainState() (undisposed, background []string, sole, allWatched bool, err error) {
	if s.jobManager == nil {
		return nil, nil, false, false, nil
	}
	var all []string
	all, background, err = s.jobManager.outstandingDrainJobIDsByBackground()
	if err != nil {
		return nil, nil, false, false, err
	}
	if len(background) == 0 || len(background) != len(all) {
		return nil, background, false, false, nil
	}
	slices.Sort(background)
	undisposed = make([]string, 0, len(background))
	allWatched = true
	for _, id := range background {
		if !s.jobManager.hasLiveUnfiredWatchOnTarget(id) {
			allWatched = false
			undisposed = append(undisposed, id)
		}
	}
	elsewhere, err := s.treeHasOutstandingWorkBesidesOwnJobs()
	if err != nil {
		return nil, background, false, allWatched, err
	}
	if elsewhere {
		return nil, background, false, allWatched, nil
	}
	if len(undisposed) == 0 {
		return nil, background, false, allWatched, nil
	}
	slices.Sort(undisposed)
	return undisposed, background, true, allWatched, nil
}

func (jm *jobManager) watchHistoryIDs() map[string]struct{} {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	seen := make(map[string]struct{}, len(jm.watchHistory))
	for _, entry := range jm.watchHistory {
		seen[entry.id] = struct{}{}
	}
	return seen
}

func (jm *jobManager) hasNewWatchEndOnTargets(targets []string, seen map[string]struct{}) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	targetSet := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		targetSet[target] = struct{}{}
	}
	newEnd := false
	for _, entry := range jm.watchHistory {
		if _, known := seen[entry.id]; known {
			continue
		}
		seen[entry.id] = struct{}{}
		if _, matches := targetSet[entry.target]; matches {
			newEnd = true
		}
	}
	return newEnd
}

// undisposedBackgroundJobsAnnouncement is the first escalation turn: the run
// cannot finish while these jobs are outstanding, and the model — the only
// party who knows what each job is — must pick one of three dispositions.
// Never a duration question: models are bad at estimating how long their own
// jobs take (the withdrawn max_runtime_ms taught that), and each remedy here
// is a categorical act. job_stop is deliberately framed as the SCRATCH answer,
// never the default: the destructive action must not be the cheap path.
func undisposedBackgroundJobsAnnouncement(jobIDs []string, shellTool string, canDetach bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "This run cannot finish with undisposed background job(s): %s. The process exits once this turn's work is drained; a job still running then is killed and its output lost. Decide what each job is:\n",
		strings.Join(jobIDs, ", "))
	b.WriteString("- Scratch work you no longer need: stop it with job_stop.\n")
	if canDetach {
		fmt.Fprintf(&b, "- A process that must outlive this run (a server, a watcher): stop it with job_stop FIRST, then relaunch the same command with %s mode=\"detached\". Stop first — relaunching without stopping leaves the original running, and anything bound to a port will fail to rebind. A detached process's output is discarded and it sends no completion notification, and it gets no session scratch ($EVENER_SCRATCH_DIR is unset there), so give its command absolute paths for its output and for any file it reads.\n", shellTool)
	} else {
		b.WriteString("- A process that must outlive this run: this environment cannot disown a process, so nothing can outlive it. Stop the job and say so plainly in your final answer.\n")
	}
	b.WriteString("- A command that terminates on its own whose result you need: create job_watch(operation=\"create\", source=\"<job_id>\", progress_interval_ms=120000) and the run will wait for it.\n")
	b.WriteString("If you do nothing, this run will ask once more and then exit, killing the job(s).")
	return b.String()
}

// undisposedBackgroundJobsFinalWarning is the second and last escalation turn.
func undisposedBackgroundJobsFinalWarning(jobIDs []string, canDetach bool) string {
	remedy := "Stop them (job_stop), or mark them awaited (job_watch) and report what happened in THIS turn"
	if canDetach {
		remedy = "Stop them (job_stop), then detach them, or mark them awaited (job_watch) in THIS turn"
	}
	return fmt.Sprintf("Final notice: background job(s) %s are still undisposed. %s; otherwise this run exits now and they are killed, their output lost.",
		strings.Join(jobIDs, ", "), remedy)
}

// detachedShellAvailable reports whether this session could actually relaunch
// a command with mode:"detached". An environment that does not report the
// capability is treated as unable: recommending a call that returns
// ErrDetachUnsupported is worse than not offering it.
func (s *Session) detachedShellAvailable() bool {
	return detachSupportedBy(s.currentEnv())
}

// describeUndisposedJobs renders the killed-jobs report: id, command text,
// runtime, and quiet time per job, off the live record. A bare job id is not
// diagnosable after the process has exited; the command is what tells an
// operator what actually died.
func (jm *jobManager) describeUndisposedJobs(ids []string) string {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	now := jm.clock.Now()
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		run := jm.running[id]
		if run == nil || run.rec == nil {
			parts = append(parts, id)
			continue
		}
		quiet := now.Sub(run.rec.StartedAt)
		if run.rec.LastActivity != nil {
			quiet = now.Sub(*run.rec.LastActivity)
		}
		parts = append(parts, fmt.Sprintf("%s (%q, ran %s, quiet %s)",
			id, run.rec.Command, now.Sub(run.rec.StartedAt).Round(time.Second), quiet.Round(time.Second)))
	}
	return strings.Join(parts, ", ")
}

// drainSubtreeIsStalled reports whether the subtree is GENUINELY WEDGED: it
// still owes drain work (treeHasOutstandingWork) yet contains NO live or
// deliverable component anywhere. This is the only condition under which the
// stall watchdog is allowed to give up, and it is deliberately narrow so it can
// never cut legitimate work.
//
// The six live/deliverable components — any of them anywhere in the subtree
// means NOT stalled — are:
//   - a managed job still in some jm.running (hasRunningDrainJob): live work such
//     as a long build produces no drain progress for minutes yet is not wedged;
//   - a running or finalizing stable delegate: live work that no longer has a
//     delegate JobRecord after the stable-resource cutover;
//   - a driving child (sub.driving): a drive turn is in flight;
//   - a pending caller-targeted watch send (hasPendingWatchSends): deliverable;
//   - a queued notification at any level (peekNotifications > 0): deliverable now;
//   - a pending delegate delivery (hasPendingDelegateDeliveries): deliverable —
//     kickDriveTree flushes it every pass, so it never sits long enough to wedge.
//
// When outstanding is true but none of those exist, the outstanding work is
// composed entirely of terminal-but-undelivered notifications that the
// drive/recheck machinery is not converting — a stranded wedge. It walks the
// same liveDirectSubagents / child gate path treeHasOutstandingWork does,
// skipping stop-gated and fatally failed children identically (they are never
// driven, so their leftover state is not a stall the drain can act on) — plus
// a child this drain has given up on (childDrainAbandoned), which is not live
// work either.
func (s *Session) drainSubtreeIsStalled() (bool, error) {
	outstanding, err := s.treeHasOutstandingWork()
	if err != nil {
		return false, err
	}
	if !outstanding {
		return false, nil
	}
	live, err := s.subtreeHasLiveComponent()
	if err != nil {
		return false, err
	}
	return !live, nil
}

// subagentActive reports whether sub's child is still at work, and returns
// the child. A child is at work while it runs, is driven or finalizes, and
// until its finalize tail releases the delegate: the child stops finalizing
// locally before the tail announces the finished generation, so the result
// may not have reached this session yet.
func (s *Session) subagentActive(sub *subagent) (bool, *Session) {
	sub.mu.Lock()
	active := sub.running || sub.finalizing || sub.driving
	child := sub.sess
	sub.mu.Unlock()
	if !active && child != nil && child.owningDelegateID != "" {
		active = s.delegateController.stillFinalizing(child.owningDelegateID)
	}
	return active, child
}

// subtreeHasLiveComponent reports whether any live or deliverable drain
// component (see drainSubtreeIsStalled) exists in this session or any live,
// non-gated descendant.
func (s *Session) subtreeHasLiveComponent() (bool, error) {
	if s.jobManager != nil {
		if s.jobManager.hasRunningDrainJob() || s.jobManager.hasPendingWatchSends() {
			return true, nil
		}
	}
	if s.peekNotifications() > 0 {
		return true, nil
	}
	if s.hasPendingDelegateDeliveries() {
		return true, nil
	}
	// A Stop's park defers pending attention to re-engagement, so it must
	// not hold a drain open either.
	if s.pendingRootDelegateAttention() {
		return true, nil
	}
	if s.hasPendingDelegateAttentionArmRetry() {
		return true, nil
	}
	// See treeHasOutstandingWorkBesidesOwnJobs: a lane-held row is not live
	// deliverable work, so it must not keep the stall watchdog from arming.
	if s.hasDeliverableDelegateAttention() {
		return true, nil
	}
	for _, sub := range s.liveDirectSubagents() {
		active, child := s.subagentActive(sub)
		if child != nil && (s.childStopGated(child.id) || s.childDrainAbandoned(child.id) || s.childDrainGracePending(child.id)) {
			continue
		}
		if active {
			return true, nil
		}
		if child != nil && s.childFatalRunGated(child.id) {
			continue
		}
		if child != nil {
			live, err := child.subtreeHasLiveComponent()
			if err != nil {
				return false, err
			}
			if live {
				return true, nil
			}
		}
	}
	return false, nil
}

// delegateFirstGraceWindowComplete reports whether ONE delegate has completed
// the first grace window. It does not itself license abandonment: production
// records a generation-scoped second continuous-stall window and abandons only
// after that whole second window also completes.
//
// EXPLICIT STOP: TIME, NOT ACTIVITY. #378 measured silence instead, and could
// not: every producer of a delegate's activity stamp runs through
// admitLeaseLocked, which rejects on PendingStopSeq != 0, so a stop-requested
// delegate CANNOT report activity at all. The honest first-window question for
// that branch is how long the stop has gone unanswered. A never-stopped
// delegate remains able to report productive activity, so its branch
// deliberately reads that clock and restarts window one when it advances.
//
// NO RUN COMPLETION. currentRunOpen is the "with no run-completion" half: a
// delegate whose run has finished is not wedged, it is done, and its terminal
// packet is deliverable work the drain must still resolve — abandoning it would
// drop a real delivery.
//
// WHY drainStartedAt STANDS IN FOR AN ABSENT REQUEST. In a one-shot run the
// drain begins at the instant the root issued its terminal communicate: the
// root has declared the work over. From that instant the whole delegate subtree
// is treated as stop-requested, which is what brings #317's PRIMARY shape — the
// delegates the root never stopped at all (video-processing xXLyvs9,
// count-dataset-tokens MCJx5Pg, filter-js YUcy8do) — inside this predicate. It
// is also the conservative reading of a journal written before PendingStopAt
// existed, whose pending stop folds with a zero timestamp: unknown becomes "no
// earlier than this drain", never "long ago".
//
// For an explicit pending stop, window one starts at the durable request time.
// For a never-stopped delegate it starts at the one-shot drain boundary and any
// later admitted productive activity restarts it. Stop-requested rows cannot
// admit activity (the controller fence above), so those two branches are
// intentionally distinct.
func delegateFirstGraceWindowComplete(row delegateSnapshot, now, drainStartedAt time.Time) bool {
	if !row.currentRunOpen {
		return false
	}
	since := row.pendingStopAt
	if since.IsZero() {
		if drainStartedAt.IsZero() {
			return false
		}
		since = drainStartedAt
		if row.latestProductiveActivityAt.After(since) {
			since = row.latestProductiveActivityAt
		}
	}
	if since.IsZero() {
		return false
	}
	return !now.Before(since.Add(DrainStallTimeout))
}

// drainAbandonmentReference returns the timestamp that arms the drain's
// one-shot unstopped-delegate abandonment clock. A quiet yield means the root
// is waiting for managed work, not declaring it over; leave the reference zero
// so an unstopped delegate is not abandoned while the root waits for it.
func (s *Session) drainAbandonmentReference(now time.Time) time.Time {
	if s.quietlyYielded() {
		return time.Time{}
	}
	return now
}

// markDrainAbandonedDelegates advances the two-window policy across this session
// and every live descendant. First-window completion records a generation-
// scoped grace phase; only a later pass strictly beyond one full second window
// records abandonment and announces it.
//
// It is what makes the verdict a RECORD rather than a repeated computation.
// #378 asked the question per predicate call, which cost a deep-clone
// Snapshot() per child per call at 4 Hz and — worse — let the drain's liveness
// check, its sole-reason check and its drive paths disagree about the same
// child. Marking once per pass gives every reader one answer for the cost of
// one snapshot per session per pass.
//
// The one-shot fallback is gated on TurnEndsProcess. Under serve the session
// outlives the turn, so an unstopped delegate is nobody's shutdown problem; an
// explicit stop request is different, because the caller has already declared
// that delegate's work over and the interactive drain must not wait forever.
// DrainJobTree runs for nested delegates too, so this distinction applies at
// every level without abandoning work a user has not stopped.
//
// A final mark is monotone only for its captured generation. Activity clears an
// armed never-stopped phase, terminal evidence clears every phase, and a resumed
// generation does not inherit either phase or final mark. A terminal packet that
// arrives from an abandoned generation anyway is still delivered — deliveries
// land in the PARENT's own pending set, which this skip never hides.
func (s *Session) markDrainAbandonedDelegates(now, drainStartedAt time.Time) {
	if s == nil {
		return
	}
	rows := make(map[string]delegateSnapshot)
	for _, visible := range delegateRowsForSession(s, false) {
		if childID := visible.snapshot.descriptor.ChildSessionID; childID != "" {
			rows[childID] = visible.snapshot
		}
	}
	for _, sub := range s.liveDirectSubagents() {
		sub.mu.Lock()
		child := sub.sess
		sub.mu.Unlock()
		if child == nil {
			continue
		}
		row, tracked := rows[child.id]
		// Already given up on, or already skipped by every walk: a gated child's
		// subtree is nobody's reason to wait, so announcing an abandonment
		// underneath it would report giving up on something already given up on.
		// The gate is read off the row this pass already holds, not by
		// re-snapshotting the controller for each question.
		if s.childDrainAbandoned(child.id) || s.childFatalRunGated(child.id) || tracked && delegateRowStopGated(row) {
			s.delegateDrain.clearGrace(child.id)
			continue
		}
		if !tracked {
			s.delegateDrain.clearGrace(child.id)
			child.markDrainAbandonedDelegates(now, drainStartedAt)
			continue
		}
		switch s.delegateDrain.advanceGrace(child.id, row, now, drainStartedAt, s.cfg.TurnEndsProcess) {
		case drainGraceWalkChild:
			child.markDrainAbandonedDelegates(now, drainStartedAt)
		case drainGracePending, drainGraceRestarted:
		case drainGraceAbandoned:
			s.recordDrainAbandonedChild(child.id, row.id, row.generation, "two drain grace windows passed with its run still open")
		}
	}
}

// advanceGrace runs one drain pass's grace-window decision for childSessionID
// using row, a snapshot of its current generation. It arms window two when
// window one completes, restarts window one when a never-stopped delegate made
// productive progress, and reports abandonment only after a full second window
// for the exact generation. A phase recorded for another generation is never
// used to fence the successor.
func (p *delegateDrainPolicy) advanceGrace(childSessionID string, row delegateSnapshot, now, drainStartedAt time.Time, turnEndsProcess bool) drainGraceResult {
	if !row.currentRunOpen || (!turnEndsProcess && row.pendingStopSeq == 0) ||
		!delegateFirstGraceWindowComplete(row, now, drainStartedAt) {
		p.clearGrace(childSessionID)
		return drainGraceWalkChild
	}
	phase, armed := p.graceForRow(childSessionID, row)
	if !armed {
		p.recordGrace(childSessionID, row, now)
		return drainGracePending
	}
	if row.latestProductiveActivityAt.After(phase.latestProductiveActivityAt) {
		// A never-stopped delegate made productive progress. Restart window one
		// at that progress stamp rather than carrying a stale phase forward.
		p.clearGrace(childSessionID)
		return drainGraceRestarted
	}
	if now.After(phase.secondWindowStartedAt.Add(DrainStallTimeout)) {
		p.clearGrace(childSessionID)
		return drainGraceAbandoned
	}
	return drainGracePending
}

func (p *delegateDrainPolicy) recordGrace(childSessionID string, row delegateSnapshot, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.grace == nil {
		p.grace = make(map[string]drainGraceChild)
	}
	p.grace[childSessionID] = drainGraceChild{
		delegateID: row.id, generation: row.generation,
		latestProductiveActivityAt: row.latestProductiveActivityAt, secondWindowStartedAt: now,
	}
}

func (p *delegateDrainPolicy) clearGrace(childSessionID string) {
	p.mu.Lock()
	delete(p.grace, childSessionID)
	p.mu.Unlock()
}

func (p *delegateDrainPolicy) graceForRow(childSessionID string, row delegateSnapshot) (drainGraceChild, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	phase, ok := p.grace[childSessionID]
	return phase, ok && phase.delegateID == row.id && phase.generation == row.generation
}

func (s *Session) childDrainGracePending(childSessionID string) bool {
	if s == nil || childSessionID == "" {
		return false
	}
	row, ok := s.directDelegateForChildSession(childSessionID)
	if !ok || !row.currentRunOpen {
		return false
	}
	_, pending := s.delegateDrain.graceForRow(childSessionID, row)
	return pending
}

func (s *Session) treeHasDrainGracePending() bool {
	if s == nil {
		return false
	}
	for _, sub := range s.liveDirectSubagents() {
		sub.mu.Lock()
		child := sub.sess
		sub.mu.Unlock()
		if child == nil {
			continue
		}
		if s.childDrainGracePending(child.id) || child.treeHasDrainGracePending() {
			return true
		}
	}
	return false
}

// restartDrainGraceSecondWindows preserves completed first windows but requires
// a fresh full second window after genuine drain progress (a delivered
// notification turn). Delegate activity is stronger evidence and clears the
// phase entirely in markDrainAbandonedDelegates above.
func (s *Session) restartDrainGraceSecondWindows(now time.Time) {
	if s == nil {
		return
	}
	s.delegateDrain.restartGraceWindows(now)
	for _, sub := range s.liveDirectSubagents() {
		sub.mu.Lock()
		child := sub.sess
		sub.mu.Unlock()
		if child != nil {
			child.restartDrainGraceSecondWindows(now)
		}
	}
}

func (p *delegateDrainPolicy) restartGraceWindows(now time.Time) {
	p.mu.Lock()
	for id, phase := range p.grace {
		phase.secondWindowStartedAt = now
		p.grace[id] = phase
	}
	p.mu.Unlock()
}

func (s *Session) clearDrainGraceTree() {
	if s == nil {
		return
	}
	s.delegateDrain.clearGraceWindows()
	for _, sub := range s.liveDirectSubagents() {
		sub.mu.Lock()
		child := sub.sess
		sub.mu.Unlock()
		if child != nil {
			child.clearDrainGraceTree()
		}
	}
}

func (p *delegateDrainPolicy) clearGraceWindows() {
	p.mu.Lock()
	clear(p.grace)
	p.mu.Unlock()
}

// recordDrainAbandonedChild stamps one abandonment and announces it. The
// announcement is here rather than at the drain's return because the return
// path varies: once the last live component is abandoned the subtree is no
// longer outstanding at all, and the drain quiesces normally instead of
// reaching the stall watchdog's give-up. Warning at the decision point is the
// only placement that reports the abandonment on every path.
func (s *Session) recordDrainAbandonedChild(childSessionID, delegateID string, generation uint64, reason string) {
	if !s.delegateDrain.recordAbandoned(childSessionID, delegateID, generation) {
		return
	}
	if s.delegateController != nil {
		s.delegateController.publishAncestorHoldsAfterAbandonment(delegateID)
	}
	s.emit(events.WarningData{
		Message:    fmt.Sprintf("no longer waiting on delegate %s: %s", delegateID, reason),
		Source:     "drain",
		Code:       events.WarningCodeDelegateAbandonedByDrain,
		DelegateID: delegateID,
	})
}

// recordAbandoned stamps one child generation and reports whether the stamp
// changed. A duplicate stamp for the same child, delegate and generation does
// not announce again.
func (p *delegateDrainPolicy) recordAbandoned(childSessionID, delegateID string, generation uint64) bool {
	p.mu.Lock()
	if p.abandoned == nil {
		p.abandoned = make(map[string]drainAbandonedChild)
	}
	previous, already := p.abandoned[childSessionID]
	p.abandoned[childSessionID] = drainAbandonedChild{delegateID: delegateID, generation: generation}
	p.mu.Unlock()
	return !(already && previous.delegateID == delegateID && previous.generation == generation)
}

// recordDrainAbandonedChildOnLaneRefusal marks the child whose lane failed
// revalidation as given up on, so the drain's liveness walks stop counting
// its pending attention and notifications as deliverable work and every
// drive loop (they all read the same gate) stops paying the revalidation on
// each pass. Without the stamp a refused lane holds the drain open until
// its context is cancelled: the pending can never be delivered while the
// lane is gone, foreign-held, or unverifiable. The stamp is keyed to the
// row's generation, so a relaunch clears it, and a revive path that
// revalidates the lane successfully clears it too
// (reviveValidateIsolationLane) — a lane that comes back is driven again.
func (s *Session) recordDrainAbandonedChildOnLaneRefusal(sub *subagent, reason string) {
	if s == nil || sub == nil || sub.sess == nil {
		return
	}
	row, ok := s.directDelegateForChildSession(sub.sess.id)
	if !ok {
		// Nothing tracks this child as a delegate row, so no drain walk
		// reads a stamp for it anyway; the refusal alone is the signal.
		return
	}
	s.recordDrainAbandonedChild(sub.sess.id, row.id, row.generation, reason)
	// The same refusal leaves any attention this delegate owes behind the
	// foreign lane: it stays owed and the paced retry keeps probing the lane,
	// but the drain's give-up scans must not count it as deliverable work.
	s.delegateController.quietLaneHeldAttention(row.id)
}

// childDrainAbandoned reports whether the one-shot drain has given up waiting on
// the direct child session childSessionID. Every consumer — the liveness check,
// the outstanding-work check the undisposed-job announcement's sole-reason test
// reads, the drive paths, and the give-up warning — asks this one question, so
// the drain can never declare a child dead while still driving it every 250ms.
func (s *Session) childDrainAbandoned(childSessionID string) bool {
	if s == nil || childSessionID == "" {
		return false
	}
	row, ok := s.directDelegateForChildSession(childSessionID)
	if !ok {
		return false
	}
	_, abandoned := s.delegateDrain.abandonedAtGeneration(childSessionID, row.generation)
	return abandoned
}

// abandonedAtGeneration reports whether childSessionID's row was given up on at
// exactly this generation. mu is a leaf, so the
// controller's hold sampler may call this under its own lock.
func (p *delegateDrainPolicy) abandonedAtGeneration(childSessionID string, generation uint64) (drainAbandonedChild, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	abandoned, exists := p.abandoned[childSessionID]
	return abandoned, exists && abandoned.generation == generation
}

func (p *delegateDrainPolicy) abandonedDelegateID(childSessionID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.abandoned[childSessionID].delegateID
}

// clearDrainAbandonedDelegate clears every drain-abandonment stamp recorded
// for delegateID, so a child given up on because its lane failed
// revalidation is driven and waited on again the moment a later revive path
// re-establishes the lane (or finds the delegate needs none).
func (s *Session) clearDrainAbandonedDelegate(delegateID string) {
	if s == nil || delegateID == "" {
		return
	}
	s.delegateDrain.clearAbandonedDelegate(delegateID)
	if s.delegateController != nil {
		s.delegateController.clearLaneHeldAttention(delegateID)
	}
}

func (p *delegateDrainPolicy) clearAbandonedDelegate(delegateID string) {
	p.mu.Lock()
	for childSessionID, abandoned := range p.abandoned {
		if abandoned.delegateID == delegateID {
			delete(p.abandoned, childSessionID)
		}
	}
	p.mu.Unlock()
}

// subtreeUndisposableStoppedDelegates names the delegates this session and its
// live, non-gated descendants have been given up on, so the stall watchdog's
// give-up can say what it abandoned rather than reporting an empty set of stuck
// managed jobs. Sorted, so the warning text is stable.
func (s *Session) subtreeUndisposableStoppedDelegates() []string {
	var ids []string
	for _, sub := range s.liveDirectSubagents() {
		sub.mu.Lock()
		child := sub.sess
		sub.mu.Unlock()
		if child == nil || s.childStopGated(child.id) || s.childFatalRunGated(child.id) {
			continue
		}
		if s.childDrainAbandoned(child.id) {
			ids = append(ids, s.delegateDrain.abandonedDelegateID(child.id))
			continue
		}
		ids = append(ids, child.subtreeUndisposableStoppedDelegates()...)
	}
	slices.Sort(ids)
	return ids
}

// subtreeOutstandingDrainJobIDs collects the outstanding managed job ids across
// this session and every live, non-gated descendant, so a stall warning can
// name the stuck managed job(s). It walks the same path as treeHasOutstandingWork.
func (s *Session) subtreeOutstandingDrainJobIDs() []string {
	var ids []string
	if s.jobManager != nil {
		if got, err := s.jobManager.outstandingDrainJobIDs(); err == nil {
			ids = append(ids, got...)
		}
	}
	for _, sub := range s.liveDirectSubagents() {
		sub.mu.Lock()
		child := sub.sess
		sub.mu.Unlock()
		if child == nil || s.childStopGated(child.id) || s.childFatalRunGated(child.id) || s.childDrainAbandoned(child.id) || s.childDrainGracePending(child.id) {
			continue
		}
		ids = append(ids, child.subtreeOutstandingDrainJobIDs()...)
	}
	return ids
}

// drainStallGiveUpMessage renders the stall watchdog's give-up warning. It
// names both kinds of thing the drain can be left holding — managed jobs the
// machinery never delivered, and delegates that were told to stop and never
// answered — and says "none" for an empty set rather than trailing off after a
// colon, so the warning can never read as if it gave up on nothing.
func drainStallGiveUpMessage(stuckJobs, undisposableDelegates []string) string {
	describe := func(ids []string) string {
		if len(ids) == 0 {
			return "none"
		}
		return strings.Join(ids, ", ")
	}
	return fmt.Sprintf(
		"job-tree drain stalled for %s with no live work; giving up so shutdown can proceed (stuck managed jobs: %s; undisposable stop-requested delegates: %s)",
		DrainStallTimeout, describe(stuckJobs), describe(undisposableDelegates))
}

// DrainJobTree keeps re-driving the coordinator on managed-job completions until no
// managed job anywhere in the subtree still owes a notification turn, then returns
// the last notification turn's result (empty when no drain turn ran). It is the
// one-shot analogue of the serve loop's notification pump: a coordinator that
// fires a fire-and-return managed job (max_wait_ms=0) ends its turn while the child
// is still running, so without this drain the caller's Close() would SIGKILL the
// child (and any descendant) before it finishes (PRI-2441).
//
// The wait is bounded by ctx: a subtree whose managed work never completes
// blocks until the caller's context is cancelled. Individual managed-job turns
// carry their own round/time caps, so a well-formed tree always quiesces on its
// own. Every owned managed job holds the drain open.
func (s *Session) DrainJobTree(ctx context.Context) (string, error) {
	return s.drainJobTreeUsing(ctx, s.ProcessInputKind)
}

// drainJobTreeKeepingReport is DrainJobTree for a delegate that has already
// reported: a drain turn that ends with a terminal communicate replaces the
// report, and a drain turn that ends without one leaves the report standing.
//
// Each turn runs with the delegate row's hold suspended: the drain also runs
// turns for a job completion or its own announcement, and during one the
// delegate is working, so the row must report that work rather than a wait it
// is not in. The parking hold itself is untouched.
func (s *Session) drainJobTreeKeepingReport(ctx context.Context) (string, error) {
	return s.drainJobTreeUsing(ctx, s.drainTurnHidesHold(s.keepingReport(s.ProcessInputKind)))
}

func (s *Session) drainJobTreeUsing(ctx context.Context, process func(context.Context, string, []ImageAttachment, EntryKind) (string, error)) (string, error) {
	if s.jobManager == nil {
		return "", nil
	}
	ticker := s.clock.NewTicker(drainRecheckInterval)
	defer ticker.Stop()
	return s.drainJobTreeWith(ctx, ticker.C(), s.kickDriveTree, process)
}

type keepingDelegateReportKey struct{}

// keepingReport wraps a drain turn. Every input starts with a fresh
// communicate result, so a turn that ends without a terminal communicate would
// erase the report the delegate already gave. That turn restores the latest
// report the session accepted, which may have come from an earlier input of
// the same call. Its bare-text or empty-response
// failure is the reply of a housekeeping turn, not a failure of the run that
// already reported; any other error still propagates.
func (s *Session) keepingReport(process func(context.Context, string, []ImageAttachment, EntryKind) (string, error)) func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
	return func(ctx context.Context, input string, images []ImageAttachment, kind EntryKind) (string, error) {
		reported := s.communicatedSettled()
		if reported {
			ctx = context.WithValue(ctx, keepingDelegateReportKey{}, s)
		}
		res, err := process(ctx, input, images, kind)
		if !reported {
			return res, err
		}
		s.mu.Lock()
		if !s.communicatedSettledLocked() {
			// The restore replaces the report fields, not the fact that this
			// input sent a non-terminal update: keeping it makes a later
			// missing-report reminder acknowledge that update instead of
			// claiming the delegate never communicated (#3734).
			updated := s.comm.updated
			s.comm = s.latestReport
			s.comm.updated = updated
			if res == "" {
				res = s.latestReport.reply
			}
			if isNoReportFailure(err) {
				err = nil
			}
		}
		s.mu.Unlock()
		return res, err
	}
}

// isNoReportFailure reports whether err consists only of the failures of a
// turn that ended without a terminal communicate. errors.Is alone would also
// match a joined error that carries an unrelated failure beside one of them.
func isNoReportFailure(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		parts := joined.Unwrap()
		for _, part := range parts {
			if !isNoReportFailure(part) {
				return false
			}
		}
		return len(parts) > 0
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return isNoReportFailure(wrapped.Unwrap())
	}
	return errors.Is(err, errBareTextWithoutResultTool) || errors.Is(err, errEmptyResponseExhausted)
}

// drainJobTreeWith contains the drain loop behind an injectable recheck channel.
// Production always passes the session clock's ticker; deterministic tests can
// explicitly drive rechecks without depending on wall time or advancing every
// unrelated waiter on a shared fake clock.
func (s *Session) drainJobTreeWith(ctx context.Context, recheck <-chan time.Time, kick func(context.Context) error, process func(context.Context, string, []ImageAttachment, EntryKind) (string, error)) (string, error) {
	s.clearDrainGraceTree()
	defer s.clearDrainGraceTree()
	wake, notify := newDrainWake()
	s.SetNotifyFunc(notify)
	defer s.SetNotifyFunc(nil)
	s.jobTreeDraining.Store(true)
	defer s.jobTreeDraining.Store(false)

	// The pre-drain turn ended with the run's final answer: watch notifications
	// queued before it are stale and are cut here, while a completion queued
	// before it is news the model never heard and drains as always (#865).
	if s.hasAcceptedTerminalCommunicate() {
		s.discardTerminalWatchLeftovers()
	}

	lastResult := ""
	var stallStart time.Time
	// drivenUpdates holds the delegate updates the model has already seen, so
	// an update that stays pending does not run another turn. It starts with
	// what the turn before the drain showed: a delta turn credits nothing and
	// clears that coverage, which would leave an update whose marker failed
	// to repeat turns forever.
	drivenUpdates := make(map[string]struct{})
	s.settlePresentedDelegateUpdates(drivenUpdates)
	// drainStartedAt is the instant the root declared the work over: in a
	// one-shot run this loop starts the moment the coordinator's terminal
	// communicate ended its turn. It is the reference
	// delegateFirstGraceWindowComplete uses for a delegate nobody stopped — see
	// its doc. A quiet yield waits for managed work instead of declaring it
	// over, so it leaves this unarmed.
	drainStartedAt := s.drainAbandonmentReference(s.sclock().Now())
	// bgAnnounced counts undisposed-background-job announcements per job SET
	// (sorted ids joined). Keying on the set, not a bool, is what lets a job
	// started during an announcement turn get its own full escalation instead of
	// inheriting a spent count — and what stops a stop-and-relaunch from being
	// nagged as if it had already been warned.
	//
	// bgArmed is the set observed by the previous pass that went on to block in
	// waitDrainWake: the FIRST announcement fires only when the condition
	// survives one whole park. A park that a wake cut short does not count,
	// whatever raised the wake. A job that is finishing right now — the ordinary
	// launch-background-and-end-turn handoff — finalizes during that park and
	// its completion wake delivers a notification turn instead, so it is never
	// announced; a job that is genuinely not finishing meets the next recheck
	// tick still running. No new constant: the park is the drain's existing
	// wake/recheck cadence.
	bgAnnounced := make(map[string]int)
	bgArmed := ""
	watchSuppressed := ""
	watchHistorySeen := s.jobManager.watchHistoryIDs()
	// quietPasses counts consecutive passes that changed nothing: the wake edge
	// was clear at the top, no notification turn ran, and the outstanding scan
	// found nothing the pass had not already seen. Once the streak passes the
	// full-rate prefix above, the loop skips the kickDriveTree fan-out on idle
	// ticks (the ticker and every verdict below still run every pass). Any sign
	// of work resets the streak: a wake edge (top of loop or mid-pass), a queued
	// turn (notification or announcement), or newly-appeared outstanding work.
	// Abandonment and grace-window verdicts need no reset: they are computed
	// from fresh reads every pass regardless of the kick, so throttling never
	// delays them.
	quietPasses := 0
	// prevOutstanding remembers the previous pass's outstanding verdict so the
	// loop can tell "still waiting on the same stalled set" (streak grows) from
	// "new work appeared" (streak resets). It tracks only the boolean — a flap
	// between two non-empty sets still shows outstanding on both passes, and
	// re-kicking a flap is exactly the backstop behavior to keep.
	prevOutstanding := false
	// wakePending carries a wake edge that waitDrainWake consumed at the bottom
	// of the previous pass into this pass's skip decision. Without it the edge
	// would vanish inside waitDrainWake and the next pass could read woke==false
	// and skip the kick the wake arrived to trigger. It is consumed once, at the
	// top of the loop, so a single wake buys exactly one full-rate pass.
	wakePending := false
	// rekick runs the one unthrottled kick owed by a pass that skipped its own
	// kick and is about to trust a verdict assembled without it. Such a verdict
	// reads pre-flush state (pending delegate deliveries, durable pendings,
	// forwarded records for unreachable children, watch sends) that the kick
	// would have made deliverable, so the caller re-runs the pass after it
	// instead of returning. It fires at most once per verdict: the confirming
	// pass kicks at full rate, then returns or runs a turn, so verdict timing
	// for abandonment, grace, and stall paths is unchanged.
	rekick := func() error {
		quietPasses = 0
		return kick(ctx)
	}
	// treeMoved takes the wake edge raised since this pass took its own. A
	// verdict is assembled across sequential reads rather than a snapshot, so a
	// wake raised meanwhile means the tree moved under it: the caller re-runs
	// the pass at full kick rate instead of letting Close() cancel work that
	// armed while the scan ran. This terminates because a wake is only raised by
	// a real state change, and a quiescent or wedged subtree raises none.
	treeMoved := func() bool {
		if !takeDrainWake(wake) {
			return false
		}
		quietPasses = 0
		return true
	}
	for {
		// Take this pass's wake edge before it reads any state. treeHasOutstandingWork
		// consults eight independent signals in sequence, so it is not a snapshot, and
		// a completion that hands work UP the tree moves two of them in turn:
		// deliverDelegatePacket arms the coordinator's root attention and only THEN
		// does runSubagent clear the delegating subagent's finalizing flag. The pass
		// reads the attention early and the flag late, so a pass that straddles the
		// hand-off sees both false though at no instant were they both false — and
		// returns "" while an armed delegate notification waits, leaving Close() to
		// SIGKILL it (the PRI-2441 B1 flake).
		//
		// Every producer of drain-relevant work raises this wake, so it is the one
		// signal that survives the straddle. Consuming the edge here and re-checking
		// it below turns "I looked and saw nothing" into "I looked and saw nothing,
		// and nothing moved while I looked" — the only claim that justifies letting
		// Close() cancel the subtree.
		woke := takeDrainWake(wake) || wakePending
		wakePending = false
		if woke {
			quietPasses = 0
		}
		// A quiet yield enters the drain unarmed because the root is waiting on
		// managed work, not declaring it over. A later notification turn can
		// accept a terminal communicate, and from that point the root HAS
		// declared the work over: arm the reference once so an unstopped
		// delegate reaches its grace windows instead of holding the drain open
		// forever. An explicit stop still measures from its durable request
		// time; this only supplies the absent-request reference.
		if drainStartedAt.IsZero() && s.hasAcceptedTerminalCommunicate() {
			drainStartedAt = s.sclock().Now()
		}
		// Take this pass's abandonment verdict BEFORE the kick below, so a
		// child this pass gives up on is not also driven by this same pass.
		// One snapshot per session per pass serves every reader after it.
		s.markDrainAbandonedDelegates(s.sclock().Now(), drainStartedAt)
		// Deliver pending watch sends and kick drive-down at EVERY level of the
		// subtree, not just direct children: outstanding work isolated in a
		// grandchild (e.g. a restored or lost-wake watch send whose signal never
		// reached the mid-level rail) must still be driven, or the drain hangs.
		// Caller sends render as a token on the owning session's own rail, so this
		// converts them into queued notifications the loop then drains — a one-shot
		// run must not Close() before that delivery.
		// Idle backoff: after a long quiet streak, skip the expensive fan-out on
		// most passes. The ticker still fires every 250ms, every tick is still
		// consumed by waitDrainWake below, and the abandonment/staleness verdicts
		// after this gate run every pass — only the kick is throttled. A skipped
		// kick is always followed by verdicts assembled from fresh reads that
		// same pass, but the quiescence scan below deliberately excludes
		// forwarded terminal/watch records for unreachable children — those
		// surface only via renderUnreachableChildPendings inside the kick — so
		// a pass that would return quiescent re-kicks once before trusting the
		// verdict. The abandonment returns below (terminal residue,
		// double-declined background jobs, stall give-up) carry the same guard:
		// each re-kicks once when its pass skipped, then re-evaluates, so no
		// return trusts a verdict assembled without this pass's kick. Skipping
		// otherwise only delays drive-down of already-known stranded work.
		skipKick := false
		if !woke && quietPasses >= drainIdleBackoffFullRatePasses {
			every := drainIdleBackoffSlowEvery
			if quietPasses >= drainIdleBackoffDeepAfter {
				every = drainIdleBackoffDeepEvery
			}
			skipKick = quietPasses%every != 0
		}
		if !skipKick {
			if err := kick(ctx); err != nil {
				return lastResult, err
			}
		}
		// A steer admitted while this delegate's run is parked here must not
		// wait for the drain to end on its own (#2796): an owned background job
		// can hold the drain open indefinitely, and when nothing else is queued
		// no notification turn will carry the admission, so the caller's
		// "steered" would be a silent no-op. Stop draining and let the run take
		// its steering continuation, whose model request binds and drains the
		// admission. The steer is consumed before the run re-enters this drain,
		// so the early return does not spin.
		//
		// A queued notification (or root attention, or a delegate's update)
		// already runs a turn whose model request binds the steering with the
		// lease context, so the gate below consumes it and the long-standing
		// notification/steering merge is preserved; only the no-other-driver
		// case returns early.
		//
		// Parked attention does not drive the rung: a Stop's park defers it,
		// and the notification turn would only stand down at the admission
		// gate and spin the drain loop at full rate. A delegate's update to
		// this delegate does drive it (hasPendingDelegateUpdateAttention), and
		// the turn that presents it consumes it. The drain runs under the
		// run's lease, so the admission gate (coversPresentedAttention) and
		// this predicate agree. A successful leased turn credits what its
		// requests presented as consumed, so the predicate falls quiet; an
		// update stays pending only if no request presented it or its marker
		// write failed (retried after the turn), and a turn that fails first
		// returns its error from the process call below rather than looping.
		// Compaction does not hide a pending update from that turn: it retains
		// unresolved attention turns in the history (retainDelegateAttentionTurn,
		// and resume restores them; see
		// TestRootDelegateAttention_PendingContentSurvivesCompactionRestart),
		// so a request after a compaction or a failed turn still presents it.
		// An update the last turn showed whose journal resolution failed is
		// withheld from the predicate below until the retry lands, or the
		// drain would run a second turn for a message the model already read.
		if flushErr := s.flushAwaitingDelegateAttentionResolutions(); flushErr != nil {
			s.warnDelegateAttentionFailed(delegateAttentionResolveLabel, s.owningDelegateID, flushErr)
		}
		notificationTurnOwed := s.peekNotifications() > 0 || s.pendingRootDelegateAttention() || s.hasUndrivenDelegateUpdate(drivenUpdates)
		if s.hasPendingStableSteering() && !notificationTurnOwed {
			return lastResult, nil
		}
		if notificationTurnOwed {
			// A completion is queued on this (root) rail: run a notification turn so
			// the coordinator's model receives it and can dispatch more work or wrap
			// up. The turn's boundary also drives any idle descendant that has
			// undelivered attention. The turn's internal loop drains any further
			// already-pending notifications. After a terminal communicate the
			// queue holds only completions and frames armed during the drain;
			// frames queued before the pre-drain final answer were cut at entry
			// (discardTerminalWatchLeftovers).
			res, err := process(ctx, "", nil, EntryNotification)
			if err != nil {
				return lastResult, err
			}
			if res != "" {
				lastResult = res
			}
			s.settlePresentedDelegateUpdates(drivenUpdates)
			s.restartDrainGraceSecondWindows(s.sclock().Now())
			// A delivered notification is real drain progress: reset the stall
			// clock so the watchdog measures only continuous stall, never a stall
			// episode punctuated by deliveries.
			stallStart = time.Time{}
			// A turn ran: real work, back to full kick rate.
			quietPasses = 0
			prevOutstanding = true
			continue
		}
		if hook := s.cfg.testOnly.jobTreeDrainBeforeOutstanding; hook != nil {
			hook(s)
		}
		outstanding, err := s.treeHasOutstandingWork()
		if err != nil {
			return lastResult, err
		}
		if !outstanding {
			// This pass saw nothing outstanding: forget the previous verdict
			// so a set that appears later reads as newly-appeared and resets
			// the streak below instead of extending it.
			prevOutstanding = false
			// Nothing pending and nothing outstanding anywhere in the subtree — but the
			// scan above is not a snapshot: if the tree moved while it ran, re-run the
			// pass instead of trusting the verdict.
			//
			// The scan is also not the turn gate above: a completion can commit its
			// delegate attention between that gate and this verdict, making the
			// finalizing job stop counting before the wake that will drive its
			// notification turn is raised. Re-read the gate's attention predicate
			// here so that completion cannot end the drain quiescent.
			if treeMoved() || s.hasUndrivenDelegateUpdate(drivenUpdates) {
				continue
			}
			// The outstanding scan deliberately excludes forwarded records for
			// unreachable children (see outstandingDrainJobIDsByBackground):
			// those surface only via renderUnreachableChildPendings inside the
			// kick, so a pass that skipped its kick must not return quiescent.
			if skipKick {
				if err := rekick(); err != nil {
					return lastResult, err
				}
				continue
			}
			return lastResult, nil
		}
		// Outstanding work remains but this pass queued no turn. A newly-appeared
		// set resets the streak; the same set waiting quietly extends it.
		if !prevOutstanding {
			quietPasses = 0
		}
		prevOutstanding = true
		quietPasses++
		// Terminal disposition (issue #329): the model has explicitly ended the
		// process-ending turn, and nothing in the subtree can still PRODUCE a
		// deliverable — the outstanding work is residue (pending watch sends,
		// stale delegate attention, a child's undeliverable leftovers) with no
		// future model turn to be delivered to. Waiting on it held the process
		// open until an external kill; abandon it instead so Close() can run.
		// Live work — a running managed job (including the undisposed-background
		// escalation below), an owed owner notification, an active child — keeps
		// the drain waiting exactly as before, and anything deliverable right
		// now was already converted by this pass's turn gate above. The same
		// wake-edge confirm as every other return guards the verdict, which was
		// assembled across sequential reads.
		if s.hasAcceptedTerminalCommunicate() {
			live, err := s.subtreeHasLiveTerminalDrainWork()
			if err != nil {
				return lastResult, err
			}
			if !live {
				if treeMoved() {
					continue
				}
				if skipKick {
					if err := rekick(); err != nil {
						return lastResult, err
					}
					continue
				}
				s.emit(events.WarningData{Message: "terminal communicate already ended this run; abandoning undeliverable drain residue so shutdown can proceed"})
				return lastResult, nil
			}
		}
		// A one-shot run cannot finish with an undisposed background job: the
		// process exits when this drain returns, so a job still running dies
		// with it, unreported. When such jobs are the drain's SOLE remaining
		// reason to wait, tell the model — the only party who knows whether
		// each job is scratch (stop it), a service (detach it), or bounded
		// work whose result the answer needs (watch it). The escalation is
		// paced by the model's own turns, never a clock: each announcement IS
		// a turn, and the count advances only when a turn completes with the
		// set still undisposed. Announce; announce again naming the
		// consequence; then stop waiting so Close()'s kill path can run.
		//
		// The announcement turns are housekeeping, so their replies do not fold
		// into lastResult (a run's printed answer must not become "I stopped
		// job_2"), and their errors never fail the drain — a provider error on
		// a housekeeping turn must not convert a successful run into a failed
		// one. A failed turn still advances the escalation: the alternative is
		// retrying a broken provider forever with the process held open.
		//
		// One exception, decided per turn: a job that finishes between this
		// pass's queue gate above and the turn's own queue drain
		// (acceptNotificationInput) has its completion queued in time to ride
		// the announcement request. The model then answers the completion, and
		// that reply is the run's answer exactly as a notification turn's is —
		// discarding it printed the pre-drain answer and lost the real one.
		// The delivered-notification count tells the two apart: the reply is
		// kept only when the count grew during the turn.
		//
		// Under serve the session outlives the turn, background jobs genuinely
		// report later, and none of this fires (TurnEndsProcess is the gate).
		if s.cfg.TurnEndsProcess {
			undisposed, background, sole, allWatched, err := s.backgroundDrainState()
			if err != nil {
				return lastResult, err
			}
			backgroundSetKey := strings.Join(background, ",")
			watchCleared := len(background) > 0 && s.jobManager.hasNewWatchEndOnTargets(background, watchHistorySeen)
			if watchCleared {
				if watchSuppressed != "" {
					delete(bgAnnounced, watchSuppressed)
					if bgArmed == watchSuppressed {
						bgArmed = ""
					}
				} else {
					delete(bgAnnounced, backgroundSetKey)
					if bgArmed == backgroundSetKey {
						bgArmed = ""
					}
				}
				watchSuppressed = ""
			}
			// A live watch excuses a background set for an entire escalation
			// episode. Once any watch in that set is cleared, forget the old
			// escalation so the next episode starts with the first warning.
			if watchSuppressed != "" && (backgroundSetKey != watchSuppressed || !allWatched) {
				delete(bgAnnounced, watchSuppressed)
				if bgArmed == watchSuppressed {
					bgArmed = ""
				}
				watchSuppressed = ""
			}
			if allWatched {
				watchSuppressed = backgroundSetKey
			}
			if !sole {
				bgArmed = ""
			} else if setKey := strings.Join(undisposed, ","); bgArmed != setKey && bgAnnounced[setKey] == 0 {
				// First sighting of this set: arm, and let the pass fall through
				// to waitDrainWake. A completion in flight beats the recheck tick
				// and is delivered instead of announced.
				bgArmed = setKey
			} else {
				switch bgAnnounced[setKey] {
				case 0, 1:
					// The verdict above was assembled across sequential reads. A
					// wake raised since this pass took its edge means a completion
					// finalized meanwhile and is deliverable now: re-run the pass
					// so it is delivered instead of announced.
					if treeMoved() {
						continue
					}
					canDetach := s.detachedShellAvailable()
					var text string
					if bgAnnounced[setKey] == 0 {
						text = undisposedBackgroundJobsAnnouncement(
							undisposed, s.providerVisibleToolName("shell"), canDetach)
					} else {
						text = undisposedBackgroundJobsFinalWarning(undisposed, canDetach)
					}
					bgAnnounced[setKey]++
					// EntryNotification, not the steering carrier: Steer enqueues
					// DAEMON-sourced steering, and the carrier's entry gate counts
					// only user-sourced steering, so a carrier turn stands down
					// before any model call — which is exactly how an earlier
					// attempt at this shipped inert.
					if err := s.steerKind(text, events.SteeringKindNotification); err != nil {
						bgAnnounced[setKey]--
						s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("job announcement admission failed: %v", err)})
						return lastResult, err
					}
					deliveredBefore := s.jobNotificationsDelivered()
					res, perr := process(ctx, "", nil, EntryNotification)
					if perr != nil {
						s.emit(events.WarningData{Message: fmt.Sprintf(
							"undisposed-background-job announcement turn failed: %v", perr)})
					} else if res != "" && s.jobNotificationsDelivered() != deliveredBefore {
						// A completion rode this request: the model answered it,
						// so this reply is the run's answer (see above).
						lastResult = res
					}
					stallStart = time.Time{}
					// A housekeeping turn ran: real work, back to full kick rate.
					quietPasses = 0
					continue
				default:
					// Told twice, declined twice. Same wake-edge protocol as every
					// other return that lets Close() cancel the subtree: a wake
					// raised mid-scan means the tree moved, so re-run the pass
					// rather than killing work that armed while this pass looked.
					if treeMoved() {
						continue
					}
					if skipKick {
						if err := rekick(); err != nil {
							return lastResult, err
						}
						continue
					}
					s.emit(events.WarningData{Message: fmt.Sprintf(
						"exiting with %d undisposed background job(s) after two declined announcements; they die with the process: %s",
						len(undisposed), s.jobManager.describeUndisposedJobs(undisposed))})
					return lastResult, nil
				}
			}
		}
		// Defense-in-depth stall watchdog. Outstanding work with NO live or
		// deliverable component anywhere is a genuine wedge (drainSubtreeIsStalled);
		// track how long that condition holds continuously on the injected clock and
		// give up once it exceeds DrainStallTimeout so Close() can proceed. Live work
		// (a running managed job, a driving child, a pending watch send, a queued
		// notification) resets the stall clock, so legitimate long work is never cut.
		stalled, err := s.drainSubtreeIsStalled()
		if err != nil {
			return lastResult, err
		}
		if !stalled || s.treeHasDrainGracePending() {
			// A delegate's explicit second window owns this interval. Do not let
			// the generic stranded-work watchdog return at its inclusive boundary
			// without recording the structured delegate abandonment.
			stallStart = time.Time{}
		} else {
			now := s.sclock().Now()
			if stallStart.IsZero() {
				stallStart = now
			} else if now.Sub(stallStart) >= DrainStallTimeout {
				if treeMoved() {
					continue
				}
				if skipKick {
					if err := rekick(); err != nil {
						return lastResult, err
					}
					continue
				}
				// The drain is wedged on undelivered work the machinery is not
				// converting. Warn (naming the stuck managed job(s) and any delegate
				// abandoned as undisposable) and return the last result with nil error
				// so cmd/evener/run.go prints the coordinator's last answer and
				// proceeds to Close(), rather than aborting the run.
				s.emit(events.WarningData{Message: drainStallGiveUpMessage(
					s.subtreeOutstandingDrainJobIDs(), s.subtreeUndisposableStoppedDelegates())})
				return lastResult, nil
			}
		}
		// Work is still in flight in the subtree but this rail has not been
		// signalled yet. Block until a completion wakes us, the periodic re-check
		// fires, or the caller's context is cancelled; the next iteration re-kicks.
		// A wake that releases the wait below is consumed by it, so take the
		// edge back before parking: the next pass must treat the wake as its
		// own and kick at full rate instead of skipping on a stale streak.
		if hook := s.cfg.testOnly.jobTreeDrainParked; hook != nil {
			hook(s)
		}
		wokeByWait, err := waitDrainWake(ctx, wake, recheck)
		if err != nil {
			return lastResult, err
		}
		wakePending = wokeByWait
		if wokeByWait {
			bgArmed = ""
		}
	}
}

// rematerializeDurablePendings re-enqueues this session's OWN durable terminal
// notifications that are NotifyPending but absent from the in-memory queue, so
// the next notification/drive turn can deliver and settle them.
//
// It closes a gap between the drain's two signals: quiescence is measured on the
// durable ledger (outstandingDrainJobCount reads NotifyPending records) while
// delivery is driven off the in-memory queue (the loop's peekNotifications gate,
// and driveChildrenWithUndeliveredAttention only drives a child whose queue is
// non-empty). A pending that survives only in the durable store — a revived
// managed job whose deferred restore side effects were interrupted before
// arm_notifications ran, or a finalize whose in-memory enqueue never landed —
// would otherwise hold the drain open forever: counted as outstanding, but never
// materialized for any turn to deliver.
//
// It re-enqueues exactly the records outstandingDrainJobCount holds the drain
// open on (same owned-record filter), so counted == re-materializable and no
// stranded pending is left behind. Like armPendingTerminalNotifications it does
// NOT skip an already-injected record: an owned pending whose <job-notification>
// block is already in history but was never marked Delivered (e.g. a crash
// between appendSteeringTurnDurablyForOwner and markJobNotificationsDelivered, or an interrupted
// deferred restore) still counts as outstanding, and re-enqueuing it settles it —
// the delivery path routes an already-injected record to injectedJobNotifs, which
// marks it Delivered WITHOUT re-appending to history. Unlike arm it appends no
// event, and the empty-queue guard keeps repeated drain kicks idempotent: once a
// re-enqueued notification is delivered the record is Delivered and no longer
// re-materializes.
func (s *Session) rematerializeDurablePendings() error {
	if s == nil || s.jobManager == nil {
		return nil
	}
	// A non-empty queue is already on the delivery path; only a stranded durable
	// pending (nothing queued to deliver it) needs re-materializing.
	if s.peekNotifications() > 0 {
		return nil
	}
	jm := s.jobManager
	// A job still in the running map is mid-finalization in armFinalizedJob:
	// its NotifyPending record is the transient state between the
	// EventJobNotificationPending append and the NotifyPending→NotifyDelivered
	// transition (persistStableShellAttention) or the plain owner enqueue, both
	// of which run before the job is deleted from the running map. Re-enqueuing
	// such a record during that window double-delivers (issue #140):
	// armFinalizedJob still owns its notification. rematerialize is for pendings
	// that survive ONLY in the durable store after the run is gone, so skip any
	// record whose run is still live.
	//
	// The durable load and the running-map snapshot are taken under the SAME
	// jm.mu hold, for the reason documented on outstandingDrainJobIDs: a
	// finalizing job is either still in the running map (its delete under jm.mu
	// is blocked) or its NotifyDelivered append — which precedes that delete —
	// is already visible to Load. Loading outside the lock would let a
	// finalization complete between the load and the snapshot, and the stale
	// NotifyPending record would be re-enqueued after its delivery — the same
	// extra finalization turn through a narrower window. jm.mu -> store.mu is
	// the established order; the store never acquires jm.mu.
	jm.mu.Lock()
	recs, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return rec.NotifyState == jobstore.NotifyPending && rec.TerminalGen != "" && isOwnedDrainJob(rec, jm.sessionID)
	})
	if err != nil {
		jm.mu.Unlock()
		return err
	}
	liveRunning := make(map[string]struct{}, len(jm.running))
	for id := range jm.running {
		liveRunning[id] = struct{}{}
	}
	hook := jm.testOnlyAfterRematerializeDurableLoad
	jm.mu.Unlock()
	if hook != nil {
		hook()
	}
	for _, rec := range recs {
		if _, live := liveRunning[rec.JobID]; live {
			continue
		}
		if jm.enqueue != nil {
			jm.enqueue(jobNotificationFromRecord(rec))
		}
	}
	return nil
}

func newDrainWake() (chan struct{}, func()) {
	wake := make(chan struct{}, 1)
	return wake, func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// takeDrainWake consumes a pending wake edge without blocking and reports
// whether one was there. The wake channel holds a single coalesced edge, so this
// is "has anything signalled since I last asked", never a count.
func takeDrainWake(wake <-chan struct{}) bool {
	select {
	case <-wake:
		return true
	default:
		return false
	}
}

// waitDrainWake blocks until a completion wakes us, the periodic re-check
// fires, or the caller's context is cancelled. It reports whether the wake
// rail released the wait, so the caller can carry that consumed edge forward
// (via wakePending) instead of letting it vanish inside the select.
func waitDrainWake(ctx context.Context, wake <-chan struct{}, recheck <-chan time.Time) (bool, error) {
	select {
	case <-wake:
		return true, nil
	case <-recheck:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// kickDriveTree delivers pending watch sends, flushes pending delegate
// deliveries, and kicks drive-down at every level of the live managed-job
// subtree, skipping stop-gated children (which are never driven).
// drainPendingWatchSends already drives THIS session's direct children (its
// trailing driveChildrenWithUndeliveredAttention pass), and recursing into
// each child repeats that at every level — so outstanding work isolated in a
// grandchild subtree makes progress even when the intervening session's own rail
// carries no immediate signal. All the underlying operations are idempotent and
// self-terminating, so repeated kicks are safe.
//
// Flushing delegate deliveries here matters specifically for the drain: a
// delivery deferred by acceptDelegateDeliveryPlan (because the receiving
// session was SessionProcessing at that instant) sits in pendingDelegateDeliveries
// until something calls flushPendingDelegateDeliveries, and outside a live turn
// nothing else will — the drain loop's own notification turns only run when
// treeHasOutstandingWork already sees something to report, which a merely
// PENDING delivery does not become until it is flushed. Without this call the
// wake treeHasOutstandingWork now waits on (see its doc) would never resolve:
// the drain would sit correctly refusing to quiesce, but nothing would ever
// convert the pending delivery into the notification/attention state that lets
// it quiesce for real. Calling it here, every pass, before the outstanding
// check, closes that gap the same way rematerializeDurablePendings closes the
// durable/in-memory job-notification gap just below.
//
// flushPendingDelegateDeliveries carries no s.state check of its own — its four
// other call sites are all safe only because each runs ON the owning session's
// own turn goroutine. This recursion instead calls it from the ANCESTOR's drain
// goroutine, so a child that is actively running/driving/finalizing must be
// skipped (see the busy check in the loop below), matching the gate
// driveSubagentNotificationTurn already applies before touching a child's own
// turn machinery: flushing into a busy child's history at a point its own round
// loop did not choose can splice a delivery between an in-flight tool call and
// its result. Only the flush is skipped, not the rest of the kick (watch-send
// delivery and recursion into grandchildren still run) — the child's own
// pending count still holds the ancestor's drain open via treeHasOutstandingWork
// (which reads it recursively too), and the child's own turn flushes it at its
// next natural boundary once it stops being busy.
func (s *Session) kickDriveTree(ctx context.Context) error {
	return s.kickDriveTreeWith(ctx, func(sess *Session, ctx context.Context) error {
		return sess.drainPendingWatchSends(ctx)
	})
}

func (s *Session) kickDriveTreeWith(ctx context.Context, drain func(*Session, context.Context) error) error {
	return s.kickDriveTreeWithFlush(ctx, drain, true)
}

// kickDriveTreeWithFlush is kickDriveTreeWith's recursive body. flushDeliveries
// gates only this session's own flushPendingDelegateDeliveries call — see
// kickDriveTree's doc for why a busy child must not have it called on its
// behalf from the ancestor's goroutine. The root/direct caller always passes
// true: DrainJobTree only ever starts once the caller's own turn has already
// ended (PRI-2441's premise), so the top-level session is never mid-turn here.
func (s *Session) kickDriveTreeWithFlush(ctx context.Context, drain func(*Session, context.Context) error, flushDeliveries bool) error {
	s.drivePendingDelegateAttention()
	if flushDeliveries {
		if err := s.flushPendingDelegateDeliveries(); err != nil {
			return err
		}
	}
	if err := s.rematerializeDurablePendings(); err != nil {
		return err
	}
	if err := drain(s, ctx); err != nil {
		return err
	}
	for _, sub := range s.liveDirectSubagents() {
		sub.mu.Lock()
		childBusy := sub.running || sub.driving || sub.finalizing
		child := sub.sess
		sub.mu.Unlock()
		if child == nil || s.childStopGated(child.id) || s.childFatalRunGated(child.id) || s.childDrainAbandoned(child.id) {
			continue
		}
		if err := child.kickDriveTreeWithFlush(ctx, drain, !childBusy); err != nil {
			return err
		}
	}
	return nil
}

// hasUndrivenDelegateUpdate reports whether an update from this session's own
// delegates is pending that the drain has not yet run a turn for.
func (s *Session) hasUndrivenDelegateUpdate(driven map[string]struct{}) bool {
	return slices.ContainsFunc(s.pendingDelegateUpdateAttentionIDs(), func(id string) bool {
		_, done := driven[id]
		return !done
	})
}

// settlePresentedDelegateUpdates records the updates the last turn showed the
// model in driven and retries the consumed marker of any still pending. A
// failed marker write leaves an update the model already saw pending. The
// turn's coverage survives until the next turn starts, so only the marker is
// retried; if that fails too, the update stays pending for the generation's
// end and this drain runs no more turns for it.
func (s *Session) settlePresentedDelegateUpdates(driven map[string]struct{}) {
	for _, id := range s.presentedDelegateUpdateAttentionIDs() {
		driven[id] = struct{}{}
	}
	if s.hasPendingDelegateUpdateAttention() {
		if err := s.finishAttentionTurn(nil, nil); err != nil {
			s.emit(warningDataFromError("delegate update consumption failed; left pending for its next generation", err))
		}
	}
}
