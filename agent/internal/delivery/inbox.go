package delivery

import (
	"slices"
	"time"

	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/provenance"
)

// MaxUndispatchedNotificationTurns bounds how many turns may end without
// dispatching a request after writing a completion's reminder. A turn that
// stopped or spent its rounds early is followed by one more; when that one
// cannot dispatch either (local context admission keeps refusing), the
// completion settles with that turn's failure visible rather than waking the
// session forever. Its reminder stays in the transcript for the next request.
const MaxUndispatchedNotificationTurns = 2

// Deliverable is one notification on its way to the model: the notice itself,
// the durable terminal generation a completion settles under (empty for a
// watch frame), and Watch, the caller's own live bundle for settling a watch
// frame once its reminder is durable. A durable completion carries the zero
// Watch; delivery stores the bundle and never reads it.
type Deliverable[W any] struct {
	Notification JobNotification
	TerminalGen  string
	Watch        W
}

// AwaitedNotificationKey identifies a carried completion by its job and the
// terminal generation the reminder in the transcript names.
type AwaitedNotificationKey struct{ JobID, TerminalGen string }

// awaited is a completion whose reminder is in the transcript but which no
// dispatched request has carried yet.
type awaited[W any] struct {
	deliverable       Deliverable[W]
	undispatchedTurns int
}

// Inbox owns the job notifications a session owes its model: the queued
// notices, the durable completions whose reminder is in the transcript but
// which no dispatched request has carried yet, the lifetime delivered count
// and the paced retry rail's accounting. Every queue transition and
// settlement decision lives here; the caller serializes every call, holds its
// lock only around AwaitedKeys, schedules the retry timer, wakes the drain and
// writes the delivery records for the batches this owner hands back.
type Inbox[W any] struct {
	// queued is the durable per-parent queue of pending job notifications,
	// drained by a notification turn exactly once. Timer ticks fold into the
	// pending tick of the same watch and a newer long-running-jobs reminder
	// replaces an undelivered one.
	queued []JobNotification
	// carried holds the durable completions whose reminder is in the
	// transcript but which no dispatched model request has carried yet. They
	// settle as delivered when one is dispatched; until then they stay owed,
	// so a turn that ends first leaves them to the next wake, which carries
	// them without writing their reminder again.
	carried []awaited[W]
	// delivered counts the job notifications the session has delivered to
	// the model over its lifetime.
	delivered uint64
	// retry is the paced re-wake rail for owed notifications. The caller arms
	// the clock timer; this owner decides when it is armed, when a firing still
	// counts and how its delay grows.
	retry backoff.Timer
}

// Enqueue adds n to the queue, or, for a timer tick whose watch already has a
// pending non-terminal entry, adds its fires to that entry instead.
func (in *Inbox[W]) Enqueue(n JobNotification) {
	in.queued = in.foldOrAppend(in.queued, n)
}

// foldOrAppend returns queue with n appended, folded into the pending tick of
// the same watch or merged with an undelivered long-running-jobs reminder.
func (in *Inbox[W]) foldOrAppend(queue []JobNotification, n JobNotification) []JobNotification {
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
	if n.IsLongRunningJobsReminder() {
		for _, existing := range queue {
			if existing.IsLongRunningJobsReminder() {
				n = mergeLongRunningJobsReminder(existing, n)
			}
		}
		queue = slices.DeleteFunc(queue, JobNotification.IsLongRunningJobsReminder)
	}
	return append(queue, n)
}

// Requeue rebuilds the queue with notifs first and the entries queued since
// they were drained behind them, every one through the same fold, so a retry
// offers the returned notices first and prefolded repeats fold again. forget
// runs for each notice in that order: a notice in the rebuilt queue is news
// for its job, whatever state an earlier poll of it recorded.
func (in *Inbox[W]) Requeue(notifs []JobNotification, forget func(JobNotification)) {
	var queue []JobNotification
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

// Drain takes the whole queue; the caller delivers or requeues it.
func (in *Inbox[W]) Drain() []JobNotification {
	drained := in.queued
	in.queued = nil
	return drained
}

// Consume drops the non-watch notices queued for jobID, whose news a tool
// result already carried.
func (in *Inbox[W]) Consume(jobID string) {
	kept := in.queued[:0]
	for _, n := range in.queued {
		if n.JobID == jobID && !n.IsWatch() {
			continue
		}
		kept = append(kept, n)
	}
	in.queued = kept
}

// DropQueuedWatch removes every queued watch notice and returns them, for a
// run the model ended with a terminal reply. Completions stay queued.
func (in *Inbox[W]) DropQueuedWatch() []JobNotification {
	kept := in.queued[:0]
	var dropped []JobNotification
	for _, n := range in.queued {
		if !n.IsWatch() {
			kept = append(kept, n)
			continue
		}
		dropped = append(dropped, n)
	}
	in.queued = kept
	return dropped
}

// Has reports whether a queued notice or a carried completion is of kind.
func (in *Inbox[W]) Has(kind JobNotificationKind) bool {
	for _, n := range in.queued {
		if n.Kind == kind {
			return true
		}
	}
	for _, a := range in.carried {
		if a.deliverable.Notification.Kind == kind {
			return true
		}
	}
	return false
}

// Owed counts the notifications a notification wake still has to bring to
// the model: those queued, and those whose reminder no dispatched request has
// carried yet.
func (in *Inbox[W]) Owed() int {
	return len(in.queued) + len(in.carried)
}

// QueuedCompletions snapshots the generations a parent-driven child needs
// to recover on its next run. Watches and carried reminders are not replayable.
func (in *Inbox[W]) QueuedCompletions() []AwaitedNotificationKey {
	keys := make([]AwaitedNotificationKey, 0, len(in.queued))
	for _, n := range in.queued {
		if !n.IsWatch() {
			keys = append(keys, AwaitedNotificationKey{JobID: n.JobID, TerminalGen: n.TerminalGen})
		}
	}
	return keys
}

// Carry takes the batch whose reminder is now durable in the transcript. A
// durable completion stays owed until a dispatched request carries it; a watch
// frame has no replay detection, so it is handed back to settle now.
func (in *Inbox[W]) Carry(jobNotifs []Deliverable[W]) (settleNow []Deliverable[W]) {
	for _, d := range jobNotifs {
		if d.TerminalGen == "" {
			settleNow = append(settleNow, d)
			continue
		}
		in.carried = append(in.carried, awaited[W]{deliverable: d})
	}
	return settleNow
}

// AwaitedKeys snapshots the identities of the carried completions. The caller
// takes it under the lock and filters candidates outside it.
func (in *Inbox[W]) AwaitedKeys() map[AwaitedNotificationKey]bool {
	awaitedKeys := make(map[AwaitedNotificationKey]bool, len(in.carried))
	for _, a := range in.carried {
		awaitedKeys[AwaitedNotificationKey{a.deliverable.Notification.JobID, a.deliverable.TerminalGen}] = true
	}
	return awaitedKeys
}

// WithoutAwaiting drops the completions whose reminder is already in the
// transcript, carried by a request not dispatched yet, so a wake that
// re-queues one cannot write their reminder again or settle them before that
// request. awaited is an AwaitedKeys snapshot.
func WithoutAwaiting[W any](notifs []Deliverable[W], awaited map[AwaitedNotificationKey]bool) []Deliverable[W] {
	if len(awaited) == 0 {
		return notifs
	}
	return slices.DeleteFunc(notifs, func(d Deliverable[W]) bool {
		return d.TerminalGen != "" && awaited[AwaitedNotificationKey{d.Notification.JobID, d.TerminalGen}]
	})
}

// CarriedCompletions returns the completions whose reminder no dispatched
// request has carried yet.
func (in *Inbox[W]) CarriedCompletions() []Deliverable[W] {
	out := make([]Deliverable[W], 0, len(in.carried))
	for _, a := range in.carried {
		out = append(out, a.deliverable)
	}
	return out
}

// TakeCarried hands back every completion awaiting a request once a request
// built from the transcript holding their reminders has been dispatched, and
// forgets them: that request settled the whole batch.
func (in *Inbox[W]) TakeCarried() []Deliverable[W] {
	carried := in.CarriedCompletions()
	in.carried = nil
	return carried
}

// EndTurn runs when an input ends. Completions the turn left without a
// dispatched request are still owed to the paced retry wake. Only a turn that
// was admitted to its round loop counts against each completion's allowance,
// and one that has now ended MaxUndispatchedNotificationTurns admitted turns
// undispatched settles instead; those are handed back as exhausted. owed
// reports whether any completion remains owed.
func (in *Inbox[W]) EndTurn(admitted bool) (exhausted []Deliverable[W], owed bool) {
	remaining := in.carried[:0]
	for _, a := range in.carried {
		if admitted {
			a.undispatchedTurns++
		}
		if a.undispatchedTurns >= MaxUndispatchedNotificationTurns {
			exhausted = append(exhausted, a.deliverable)
			continue
		}
		remaining = append(remaining, a)
	}
	in.carried = remaining
	return exhausted, len(remaining) > 0
}

// CountDelivered records a positive count of job notifications delivered to
// the model.
func (in *Inbox[W]) CountDelivered(n int) {
	in.delivered += uint64(n)
}

// DeliveredCount reports the lifetime count of job notifications delivered to
// the model.
func (in *Inbox[W]) DeliveredCount() uint64 {
	return in.delivered
}

// ArmRetry arms the paced retry unless it is already armed, returning the
// delay to schedule and the generation the firing must still own.
func (in *Inbox[W]) ArmRetry() (delay time.Duration, generation int, armed bool) {
	if in.retry.Active() {
		return 0, 0, false
	}
	delay, generation = in.retry.Arm()
	return delay, generation, true
}

// RetryState returns a value copy of the retry rail, so a caller can read
// whether a scheduled firing may still wake the session, whether a reset or a
// newer arming superseded the generation it captured, and the current delay
// without being able to move the live rail.
func (in *Inbox[W]) RetryState() backoff.Timer {
	return in.retry
}

// FireRetry settles the firing that captured generation, when it still owns
// the rail: the rail is no longer armed and its next delay doubles while any
// notification is owed. It reports whether the session should be woken; a
// superseded firing wakes nothing and moves nothing.
func (in *Inbox[W]) FireRetry(generation int, delay time.Duration) (shouldWake bool) {
	if !in.retry.Fire(generation) {
		return false
	}
	shouldWake = in.Owed() > 0
	in.retry.Settle(shouldWake, delay, backoff.MaxDelay)
	return shouldWake
}

// RearmRetryAfterRefusal clears the armed flag of a firing that admission
// refused, so its caller schedules it again and the backoff chain survives.
// A firing a reset or newer arming superseded owns nothing and is left alone.
func (in *Inbox[W]) RearmRetryAfterRefusal(generation int) bool {
	return in.retry.Fire(generation)
}

// ResetRetry starts the rail's delay over once nothing is owed; anything still
// owed keeps the backoff where it is.
func (in *Inbox[W]) ResetRetry() {
	if in.Owed() > 0 {
		return
	}
	in.retry.Reset()
}

// Notifications returns the notices behind a batch of deliverables, for a
// caller requeueing a batch whose delivery record failed.
func Notifications[W any](notifs []Deliverable[W]) []JobNotification {
	if len(notifs) == 0 {
		return nil
	}
	out := make([]JobNotification, 0, len(notifs))
	for _, n := range notifs {
		out = append(out, n.Notification)
	}
	return out
}
