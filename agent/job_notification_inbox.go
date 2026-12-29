package agent

import (
	"slices"
	"time"

	"primeradiant.com/evener/agent/provenance"
)

// jobNotificationInbox owns the job notifications a session owes its model:
// the queued notices, the durable completions whose reminder is in the
// transcript but which no dispatched request has carried yet, the lifetime
// delivered count and the paced retry rail's accounting. Every queue
// transition and settlement decision lives here; Session holds
// pendingJobNotifsMu around each call, schedules the retry timer, wakes the
// drain and writes the delivery records for the batches this owner hands back.
type jobNotificationInbox struct {
	// queued is the durable per-parent queue of pending job notifications,
	// drained by a notification turn exactly once. Timer ticks fold into the
	// pending tick of the same watch and a newer long-running-jobs reminder
	// replaces an undelivered one.
	queued []jobNotification
	// carried holds the durable completions whose reminder is in the
	// transcript but which no dispatched model request has carried yet. They
	// settle as delivered when one is dispatched; until then they stay owed,
	// so a turn that ends first leaves them to the next wake, which carries
	// them without writing their reminder again.
	carried []awaitedJobNotification
	// delivered counts the job notifications the session has delivered to the
	// model over its lifetime.
	delivered uint64
	// retry is the paced re-wake rail for owed notifications. Session arms the
	// clock timer; this owner decides when it is armed, when a firing still
	// counts and how its delay grows.
	retry backoffTimer
}

// maxUndispatchedNotificationTurns bounds how many turns may end without
// dispatching a request after writing a completion's reminder. A turn that
// stopped or spent its rounds early is followed by one more; when that one
// cannot dispatch either (local context admission keeps refusing), the
// completion settles with that turn's failure visible rather than waking the
// session forever. Its reminder stays in the transcript for the next request.
const maxUndispatchedNotificationTurns = 2

// awaitedJobNotification is a completion whose reminder is in the transcript
// but which no dispatched request has carried yet.
type awaitedJobNotification struct {
	deliverable       deliverableJobNotification
	undispatchedTurns int
}

type awaitedNotificationKey struct{ jobID, terminalGen string }

// enqueue adds n to the queue, or, for a timer tick whose watch already has a
// pending non-terminal entry, adds its fires to that entry instead.
func (in *jobNotificationInbox) enqueue(n jobNotification) {
	in.queued = in.foldOrAppend(in.queued, n)
}

// foldOrAppend returns queue with n appended, folded into the pending tick of
// the same watch or merged with an undelivered long-running-jobs reminder.
func (in *jobNotificationInbox) foldOrAppend(queue []jobNotification, n jobNotification) []jobNotification {
	if n.WatchID != "" && !n.Terminal {
		for i := range queue {
			p := &queue[i]
			if p.WatchID == n.WatchID && !p.Terminal {
				p.Fires += n.Fires
				// The folded entry takes the UNION of both lineages: the
				// notification turn stamps the union of what it delivers, so
				// keeping only the survivor's provenance would narrow the
				// turn's lineage every time a tick folded.
				p.Provenance = provenance.Union(p.Provenance, n.Provenance)
				return queue
			}
		}
	}
	// A long-running-jobs reminder is a snapshot of the due silent jobs when
	// it was built, so a newer one replaces any still undelivered rather than
	// queueing behind it, carrying forward any earlier-listed jobs that are
	// still running in the same silent stretch (including their cap notice).
	if n.isLongRunningJobsReminder() {
		for _, existing := range queue {
			if existing.isLongRunningJobsReminder() {
				n = mergeLongRunningJobsReminder(existing, n)
			}
		}
		queue = slices.DeleteFunc(queue, jobNotification.isLongRunningJobsReminder)
	}
	return append(queue, n)
}

// requeue rebuilds the queue with notifs first and the entries queued since
// they were drained behind them, every one through the same fold, so a retry
// offers the returned notices first and prefolded repeats fold again. forget
// runs for each notice in that order: a notice in the rebuilt queue is news
// for its job, whatever state an earlier poll of it recorded.
func (in *jobNotificationInbox) requeue(notifs []jobNotification, forget func(jobNotification)) {
	var queue []jobNotification
	for _, n := range notifs {
		forget(n)
		queue = in.foldOrAppend(queue, n)
	}
	for _, n := range in.queued {
		forget(n)
		queue = in.foldOrAppend(queue, n)
	}
	in.queued = queue
}

// drain takes the whole queue; the caller delivers or requeues it.
func (in *jobNotificationInbox) drain() []jobNotification {
	drained := in.queued
	in.queued = nil
	return drained
}

// consume drops the non-watch notices queued for jobID, whose news a tool
// result already carried.
func (in *jobNotificationInbox) consume(jobID string) {
	kept := in.queued[:0]
	for _, n := range in.queued {
		if n.JobID == jobID && !n.isWatch() {
			continue
		}
		kept = append(kept, n)
	}
	in.queued = kept
}

// dropQueuedWatch removes every queued watch notice and returns them, for a
// run the model ended with a terminal reply. Completions stay queued.
func (in *jobNotificationInbox) dropQueuedWatch() []jobNotification {
	kept := in.queued[:0]
	var dropped []jobNotification
	for _, n := range in.queued {
		if !n.isWatch() {
			kept = append(kept, n)
			continue
		}
		dropped = append(dropped, n)
	}
	in.queued = kept
	return dropped
}

// has reports whether a queued notice or a carried completion is of kind.
func (in *jobNotificationInbox) has(kind jobNotificationKind) bool {
	for _, n := range in.queued {
		if n.Kind == kind {
			return true
		}
	}
	for _, a := range in.carried {
		if a.deliverable.notification.Kind == kind {
			return true
		}
	}
	return false
}

// owed counts the notifications a notification wake still has to bring to
// the model: those queued, and those whose reminder no dispatched request has
// carried yet.
func (in *jobNotificationInbox) owed() int {
	return len(in.queued) + len(in.carried)
}

// carry takes the batch whose reminder is now durable in the transcript. A
// durable completion stays owed until a dispatched request carries it; a watch
// frame has no replay detection, so it is handed back to settle now.
func (in *jobNotificationInbox) carry(jobNotifs []deliverableJobNotification) (settleNow []deliverableJobNotification) {
	for _, d := range jobNotifs {
		if d.terminalGen == "" {
			settleNow = append(settleNow, d)
			continue
		}
		in.carried = append(in.carried, awaitedJobNotification{deliverable: d})
	}
	return settleNow
}

// awaitedKeys snapshots the identities of the carried completions. The caller
// takes it under the lock and filters candidates outside it.
func (in *jobNotificationInbox) awaitedKeys() map[awaitedNotificationKey]bool {
	awaited := make(map[awaitedNotificationKey]bool, len(in.carried))
	for _, a := range in.carried {
		awaited[awaitedNotificationKey{a.deliverable.notification.JobID, a.deliverable.terminalGen}] = true
	}
	return awaited
}

// withoutAwaiting drops the completions whose reminder is already in the
// transcript, carried by a request not dispatched yet, so a wake that
// re-queues one cannot write their reminder again or settle them before that
// request. awaited is an awaitedKeys snapshot.
func withoutAwaiting(notifs []deliverableJobNotification, awaited map[awaitedNotificationKey]bool) []deliverableJobNotification {
	if len(awaited) == 0 {
		return notifs
	}
	return slices.DeleteFunc(notifs, func(d deliverableJobNotification) bool {
		return d.terminalGen != "" && awaited[awaitedNotificationKey{d.notification.JobID, d.terminalGen}]
	})
}

// carriedCompletions returns the completions whose reminder no dispatched
// request has carried yet.
func (in *jobNotificationInbox) carriedCompletions() []deliverableJobNotification {
	out := make([]deliverableJobNotification, 0, len(in.carried))
	for _, a := range in.carried {
		out = append(out, a.deliverable)
	}
	return out
}

// takeCarried hands back every completion awaiting a request once a request
// built from the transcript holding their reminders has been dispatched, and
// forgets them: that request settled the whole batch.
func (in *jobNotificationInbox) takeCarried() []deliverableJobNotification {
	carried := in.carriedCompletions()
	in.carried = nil
	return carried
}

// endTurn runs when an input ends. Completions the turn left without a
// dispatched request are still owed to the paced retry wake. Only a turn that
// was admitted to its round loop counts against each completion's allowance,
// and one that has now ended maxUndispatchedNotificationTurns admitted turns
// undispatched settles instead; those are handed back as exhausted. owed
// reports whether any completion remains owed.
func (in *jobNotificationInbox) endTurn(admitted bool) (exhausted []deliverableJobNotification, owed bool) {
	remaining := in.carried[:0]
	for _, a := range in.carried {
		if admitted {
			a.undispatchedTurns++
		}
		if a.undispatchedTurns >= maxUndispatchedNotificationTurns {
			exhausted = append(exhausted, a.deliverable)
			continue
		}
		remaining = append(remaining, a)
	}
	in.carried = remaining
	return exhausted, len(remaining) > 0
}

// countDelivered records a positive count of job notifications delivered to
// the model.
func (in *jobNotificationInbox) countDelivered(n int) {
	in.delivered += uint64(n)
}

// deliveredCount reports the lifetime count of job notifications delivered to
// the model.
func (in *jobNotificationInbox) deliveredCount() uint64 {
	return in.delivered
}

// armRetry arms the paced retry unless it is already armed, returning the
// delay to schedule and the generation the firing must still own.
func (in *jobNotificationInbox) armRetry() (delay time.Duration, generation int, armed bool) {
	if in.retry.active {
		return 0, 0, false
	}
	delay, generation = in.retry.arm()
	return delay, generation, true
}

// retryActive reports whether a scheduled retry firing may still wake the
// session.
func (in *jobNotificationInbox) retryActive() bool {
	return in.retry.active
}

// retrySuperseded reports whether a reset or a newer arming invalidated the
// firing that captured generation.
func (in *jobNotificationInbox) retrySuperseded(generation int) bool {
	return in.retry.superseded(generation)
}

// fireRetry settles the firing that captured generation, when it still owns
// the rail: the rail is no longer armed and its next delay doubles while any
// notification is owed. It reports whether the session should be woken; a
// superseded firing wakes nothing and moves nothing.
func (in *jobNotificationInbox) fireRetry(generation int, delay time.Duration) (shouldWake bool) {
	if !in.retry.fire(generation) {
		return false
	}
	shouldWake = in.owed() > 0
	in.retry.settle(shouldWake, delay, jobNotificationRetryMaxDelay)
	return shouldWake
}

// rearmRetryAfterRefusal clears the armed flag of a firing that admission
// refused, so its caller schedules it again and the backoff chain survives.
// A firing a reset or newer arming superseded owns nothing and is left alone.
func (in *jobNotificationInbox) rearmRetryAfterRefusal(generation int) bool {
	if in.retry.superseded(generation) {
		return false
	}
	in.retry.active = false
	return true
}

// resetRetry starts the rail's delay over once nothing is owed; anything still
// owed keeps the backoff where it is.
func (in *jobNotificationInbox) resetRetry() {
	if in.owed() > 0 {
		return
	}
	in.retry.reset()
}
