package agent

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/backoff"
)

// inboxCompletion is a durable completion whose reminder is in the transcript.
func inboxCompletion(jobID string) deliverableJobNotification {
	return deliverableJobNotification{
		notification: jobNotification{Kind: jobNotificationKindTerminal, JobID: jobID},
		terminalGen:  "gen-" + jobID,
	}
}

func inboxJobIDs(notifs []deliverableJobNotification) []string {
	ids := make([]string, 0, len(notifs))
	for _, n := range notifs {
		ids = append(ids, n.notification.JobID)
	}
	return ids
}

func inboxQueuedJobIDs(notifs []jobNotification) []string {
	ids := make([]string, 0, len(notifs))
	for _, n := range notifs {
		ids = append(ids, n.JobID)
	}
	return ids
}

func inboxQueuedWatchIDs(notifs []jobNotification) []string {
	ids := make([]string, 0, len(notifs))
	for _, n := range notifs {
		ids = append(ids, n.WatchID)
	}
	return ids
}

// A requeued batch and the queue it rejoins rebuild through one transition:
// every notice in the rebuilt queue is news for its job, so the job_status poll
// evidence recorded for the pending entry after the drain is dropped too, and
// prefolded repeats in the returned batch fold again.
func TestJobNotificationInboxRequeueResetsPollsAndFoldsTheWholeRebuiltQueue(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{}))
	sess.enqueueJobNotification(jobNotification{Kind: jobNotificationKindWatch, JobID: "job-pending", WatchID: "timer-pending"})
	sess.jobStatusPolls.repeatsWithoutNews("job-pending", "running")
	sess.jobStatusPolls.repeatsWithoutNews("job-back", "running")
	sess.requeueJobNotifications([]jobNotification{
		{Kind: jobNotificationKindWatch, JobID: "job-back", WatchID: "timer-back", Fires: 1},
		{Kind: jobNotificationKindWatch, JobID: "job-back", WatchID: "timer-back", Fires: 1},
	})
	if sess.jobStatusPolls.repeatsWithoutNews("job-pending", "running") || sess.jobStatusPolls.repeatsWithoutNews("job-back", "running") {
		t.Fatal("a job_status poll after the requeue was refused as a repeat: the requeue did not reset the poll evidence of every notice in the rebuilt queue")
	}
	queued := sess.drainJobNotifications()
	if got := inboxQueuedWatchIDs(queued); !slices.Equal(got, []string{"timer-back", "timer-pending"}) {
		t.Fatalf("rebuilt queue = %v, want the returned ticks folded ahead of the pending entry", got)
	}
	if queued[0].Fires != 2 {
		t.Fatalf("returned timer-back ticks folded to %d fires, want 2", queued[0].Fires)
	}
}

// A notice a producer enqueues while a completion is awaiting its request is
// owed beside that completion: a drain takes only the queued notice, and the
// carried completion stays outstanding for the dispatch that settles it.
func TestJobNotificationInboxLateArrivalStaysQueuedBesideACarriedCompletion(t *testing.T) {
	t.Parallel()
	var inbox jobNotificationInbox
	settleNow := inbox.carry([]deliverableJobNotification{inboxCompletion("job-carried")})
	if len(settleNow) != 0 {
		t.Fatalf("a durable completion settled before any request carried it: %v", inboxJobIDs(settleNow))
	}
	inbox.enqueue(jobNotification{Kind: jobNotificationKindTerminal, JobID: "job-late"})
	if got := inbox.owed(); got != 2 {
		t.Fatalf("owed = %d, want the queued late arrival and the carried completion", got)
	}
	if drained := inbox.drain(); !slices.Equal(inboxQueuedJobIDs(drained), []string{"job-late"}) {
		t.Fatalf("drain took %v, want only the queued late arrival", inboxQueuedJobIDs(drained))
	}
	if got := inbox.owed(); got != 1 {
		t.Fatalf("owed after drain = %d, want the carried completion to stay outstanding", got)
	}
	if got := inboxJobIDs(inbox.carriedCompletions()); !slices.Equal(got, []string{"job-carried"}) {
		t.Fatalf("carried = %v, want the carried completion", got)
	}
}

// Only the batch a dispatched request carried settles; a wake that re-queues
// one of them offers nothing new, and a completion queued after the dispatch
// is a fresh delivery.
func TestJobNotificationInboxSettlesOnlyTheCarriedBatchWhenARequestIsDispatched(t *testing.T) {
	t.Parallel()
	var inbox jobNotificationInbox
	inbox.carry([]deliverableJobNotification{inboxCompletion("job-a"), inboxCompletion("job-b")})
	inbox.carry([]deliverableJobNotification{inboxCompletion("job-c")})
	reoffered := []deliverableJobNotification{inboxCompletion("job-b"), inboxCompletion("job-d")}
	awaited := inbox.awaitedKeys()
	if got := inboxJobIDs(withoutAwaiting(slices.Clone(reoffered), awaited)); !slices.Equal(got, []string{"job-d"}) {
		t.Fatalf("withoutAwaiting = %v, want only the completion no carried request holds", got)
	}
	carried := inbox.takeCarried()
	if got := inboxJobIDs(carried); !slices.Equal(got, []string{"job-a", "job-b", "job-c"}) {
		t.Fatalf("carried = %v, want the whole batch awaiting the request in order", got)
	}
	// A key snapshot is taken under the lock and filtered outside it, so it
	// keeps answering for the completions it captured after they settled.
	if got := inboxJobIDs(withoutAwaiting(slices.Clone(reoffered), awaited)); !slices.Equal(got, []string{"job-d"}) {
		t.Fatalf("a snapshot taken before the dispatch filtered %v, want it to still hold the completions it captured", got)
	}
	if got := inboxJobIDs(withoutAwaiting(slices.Clone(reoffered), inbox.awaitedKeys())); !slices.Equal(got, []string{"job-b", "job-d"}) {
		t.Fatalf("a snapshot taken after the dispatch filtered %v, want nothing held", got)
	}
	if got := inbox.takeCarried(); len(got) != 0 {
		t.Fatalf("a second dispatch carried %v, want nothing", inboxJobIDs(got))
	}
}

// A watch frame has no replay detection, so it settles before the request is
// prepared while the durable completions beside it wait for the dispatch.
func TestJobNotificationInboxWatchFramesSettleBeforeTheRequest(t *testing.T) {
	t.Parallel()
	var inbox jobNotificationInbox
	watch := deliverableJobNotification{notification: jobNotification{Kind: jobNotificationKindWatch, JobID: "job-watched"}}
	settleNow := inbox.carry([]deliverableJobNotification{watch, inboxCompletion("job-done")})
	if got := inboxJobIDs(settleNow); !slices.Equal(got, []string{"job-watched"}) {
		t.Fatalf("settled before the request = %v, want only the watch frame", got)
	}
	if got := inboxJobIDs(inbox.carriedCompletions()); !slices.Equal(got, []string{"job-done"}) {
		t.Fatalf("carried = %v, want only the durable completion", got)
	}
}

// The undispatched cap counts only turns admitted to their round loop: a wake
// that stood down before admission spends none of the allowance and keeps the
// completion owed, and the second admitted turn without a dispatch settles it.
func TestJobNotificationInboxUndispatchedCapCountsOnlyAdmittedTurns(t *testing.T) {
	t.Parallel()
	var inbox jobNotificationInbox
	inbox.carry([]deliverableJobNotification{inboxCompletion("job-owed")})
	for range maxUndispatchedNotificationTurns + 1 {
		exhausted, owed := inbox.endTurn(false)
		if len(exhausted) != 0 || !owed {
			t.Fatalf("a turn that stood down before admission exhausted %v (owed=%t), want the completion kept owed", inboxJobIDs(exhausted), owed)
		}
	}
	exhausted, owed := inbox.endTurn(true)
	if len(exhausted) != 0 || !owed {
		t.Fatalf("the first admitted undispatched turn exhausted %v (owed=%t), want the completion still owed", inboxJobIDs(exhausted), owed)
	}
	exhausted, owed = inbox.endTurn(true)
	if got := inboxJobIDs(exhausted); !slices.Equal(got, []string{"job-owed"}) || owed {
		t.Fatalf("the second admitted undispatched turn exhausted %v (owed=%t), want the completion settled", got, owed)
	}
	if got := inbox.owed(); got != 0 {
		t.Fatalf("owed after exhaustion = %d, want 0", got)
	}
}

// The retry rail keeps its backoff while anything is owed: a firing that finds
// work doubles its delay and a reset changes nothing until the debt clears. A
// firing superseded by a newer arming fires nothing.
func TestJobNotificationInboxRetryKeepsBackingOffWhileAnythingIsOwed(t *testing.T) {
	t.Parallel()
	var inbox jobNotificationInbox
	delay, generation, armed := inbox.armRetry()
	if !armed {
		t.Fatal("the retry rail was already armed on a fresh inbox")
	}
	if !inbox.retryActive() {
		t.Fatal("retryActive reported an armed rail as inactive")
	}
	inbox.carry([]deliverableJobNotification{inboxCompletion("job-owed")})
	if _, _, againArmed := inbox.armRetry(); againArmed {
		t.Fatal("an armed rail armed a second time, want the standing generation untouched")
	}
	if !inbox.fireRetry(generation, delay) {
		t.Fatal("fireRetry woke nothing, want the standing generation to fire on the owed completion")
	}
	if got := inbox.retry.Delay(); got != delay*2 {
		t.Fatalf("delay after a firing with work owed = %s, want %s", got, delay*2)
	}
	if inbox.retryActive() {
		t.Fatal("the rail stayed armed after its firing")
	}
	inbox.resetRetry()
	if got := inbox.retry.Delay(); got != delay*2 {
		t.Fatalf("reset while owed changed the delay to %s, want the backoff kept at %s", got, delay*2)
	}
	inbox.takeCarried()
	inbox.resetRetry()
	if got := inbox.retry.Delay(); got != backoff.InitialDelay {
		t.Fatalf("delay after a reset with nothing owed = %s, want the rail started over at %s", got, backoff.InitialDelay)
	}

	newDelay, newGeneration, _ := inbox.armRetry()
	if inbox.retrySuperseded(newGeneration) {
		t.Fatal("the standing generation reported itself superseded")
	}
	if !inbox.rearmRetryAfterRefusal(newGeneration) || inbox.retryActive() {
		t.Fatal("a refused firing did not release the armed flag of its own current generation")
	}
	_, staleGeneration, _ := inbox.armRetry()
	if inbox.rearmRetryAfterRefusal(generation) {
		t.Fatal("a superseded firing re-armed the rail over a newer arming")
	}
	if !inbox.retrySuperseded(staleGeneration - 1) {
		t.Fatal("an older generation was not reported superseded")
	}
	if inbox.fireRetry(generation, delay) {
		t.Fatal("a superseded firing woke the session")
	}
	if !inbox.retryActive() {
		t.Fatal("a superseded firing disarmed the newer arming")
	}
	if got := inbox.retry.Delay(); got != newDelay {
		t.Fatalf("a superseded firing moved the delay to %s, want %s", got, newDelay)
	}
}

// The queue folds a timer tick into the pending tick of the same watch, leads
// with requeued notices, drops a consumed completion and the watch leftovers
// a terminal run discards, and keeps the completions beside them.
func TestJobNotificationInboxQueueFoldsTicksAndKeepsCompletionsThroughCuts(t *testing.T) {
	t.Parallel()
	var inbox jobNotificationInbox
	inbox.enqueue(jobNotification{Kind: jobNotificationKindWatch, JobID: "timer-a", WatchID: "timer-a"})
	inbox.enqueue(jobNotification{Kind: jobNotificationKindWatch, JobID: "timer-a", WatchID: "timer-a", Fires: 1})
	inbox.enqueue(jobNotification{Kind: jobNotificationKindWatch, JobID: "timer-b", WatchID: "timer-b", Fires: 1, Terminal: true})
	if got := len(inbox.queued); got != 2 {
		t.Fatalf("queued = %d entries, want the timer-a ticks folded into one", got)
	}
	if inbox.queued[0].Fires != 1 || inbox.queued[0].WatchID != "timer-a" {
		t.Fatalf("folded tick = %+v, want timer-a carrying the later tick's fires", inbox.queued[0])
	}
	if inbox.has(jobNotificationKindTerminal) {
		t.Fatal("has reported a terminal completion among watch ticks")
	}
	var reported []string
	inbox.requeue([]jobNotification{{Kind: jobNotificationKindTerminal, JobID: "job-back"}}, func(n jobNotification) { reported = append(reported, n.JobID) })
	if got := reported; !slices.Equal(got, []string{"job-back", "timer-a", "timer-b"}) {
		t.Fatalf("requeue reported %v, want the returned notice ahead of every pending entry", got)
	}
	inbox.enqueue(jobNotification{Kind: jobNotificationKindTerminal, JobID: "job-new"})
	if !inbox.has(jobNotificationKindTerminal) {
		t.Fatal("has missed the queued terminal completion")
	}
	dropped := inbox.dropQueuedWatch()
	if got := inboxQueuedWatchIDs(dropped); !slices.Equal(got, []string{"timer-a", "timer-b"}) {
		t.Fatalf("dropped watch leftovers = %v, want both timers", got)
	}
	if got := inboxQueuedJobIDs(inbox.drain()); !slices.Equal(got, []string{"job-back", "job-new"}) {
		t.Fatalf("drain after the watch cut = %v, want the requeued notice ahead of the newer one", got)
	}
	inbox.enqueue(jobNotification{Kind: jobNotificationKindTerminal, JobID: "job-eaten"})
	inbox.enqueue(jobNotification{Kind: jobNotificationKindTerminal, JobID: "job-kept"})
	inbox.consume("job-eaten")
	if got := inboxQueuedJobIDs(inbox.drain()); !slices.Equal(got, []string{"job-kept"}) {
		t.Fatalf("consume left %v, want only the untouched notice", got)
	}
	inbox.countDelivered(2)
	if got := inbox.deliveredCount(); got != 2 {
		t.Fatalf("delivered = %d, want 2", got)
	}
}
