package delivery

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/backoff"
)

// inboxCompletion is a durable completion whose reminder is in the transcript.
func inboxCompletion(jobID string) Deliverable[struct{}] {
	return Deliverable[struct{}]{
		Notification: JobNotification{Kind: JobNotificationKindTerminal, JobID: jobID},
		TerminalGen:  "gen-" + jobID,
	}
}

func inboxJobIDs(notifs []Deliverable[struct{}]) []string {
	ids := make([]string, 0, len(notifs))
	for _, n := range notifs {
		ids = append(ids, n.Notification.JobID)
	}
	return ids
}

func inboxQueuedJobIDs(notifs []JobNotification) []string {
	ids := make([]string, 0, len(notifs))
	for _, n := range notifs {
		ids = append(ids, n.JobID)
	}
	return ids
}

func inboxQueuedWatchIDs(notifs []JobNotification) []string {
	ids := make([]string, 0, len(notifs))
	for _, n := range notifs {
		ids = append(ids, n.WatchID)
	}
	return ids
}

// A notice a producer enqueues while a completion is awaiting its request is
// owed beside that completion: a drain takes only the queued notice, and the
// carried completion stays outstanding for the dispatch that settles it.
func TestJobNotificationInboxLateArrivalStaysQueuedBesideACarriedCompletion(t *testing.T) {
	t.Parallel()
	var inbox Inbox[struct{}]
	settleNow := inbox.Carry([]Deliverable[struct{}]{inboxCompletion("job-carried")})
	if len(settleNow) != 0 {
		t.Fatalf("a durable completion settled before any request carried it: %v", inboxJobIDs(settleNow))
	}
	inbox.Enqueue(JobNotification{Kind: JobNotificationKindTerminal, JobID: "job-late"})
	if got := inbox.Owed(); got != 2 {
		t.Fatalf("owed = %d, want the queued late arrival and the carried completion", got)
	}
	if drained := inbox.Drain(); !slices.Equal(inboxQueuedJobIDs(drained), []string{"job-late"}) {
		t.Fatalf("drain took %v, want only the queued late arrival", inboxQueuedJobIDs(drained))
	}
	if got := inbox.Owed(); got != 1 {
		t.Fatalf("owed after drain = %d, want the carried completion to stay outstanding", got)
	}
	if got := inboxJobIDs(inbox.CarriedCompletions()); !slices.Equal(got, []string{"job-carried"}) {
		t.Fatalf("carried = %v, want the carried completion", got)
	}
}

// Only the batch a dispatched request carried settles; a wake that re-queues
// one of them offers nothing new, and a completion queued after the dispatch
// is a fresh delivery.
func TestJobNotificationInboxSettlesOnlyTheCarriedBatchWhenARequestIsDispatched(t *testing.T) {
	t.Parallel()
	var inbox Inbox[struct{}]
	inbox.Carry([]Deliverable[struct{}]{inboxCompletion("job-a"), inboxCompletion("job-b")})
	inbox.Carry([]Deliverable[struct{}]{inboxCompletion("job-c")})
	reoffered := []Deliverable[struct{}]{inboxCompletion("job-b"), inboxCompletion("job-d")}
	awaited := inbox.AwaitedKeys()
	if got := inboxJobIDs(WithoutAwaiting(slices.Clone(reoffered), awaited)); !slices.Equal(got, []string{"job-d"}) {
		t.Fatalf("WithoutAwaiting = %v, want only the completion no carried request holds", got)
	}
	carried := inbox.TakeCarried()
	if got := inboxJobIDs(carried); !slices.Equal(got, []string{"job-a", "job-b", "job-c"}) {
		t.Fatalf("carried = %v, want the whole batch awaiting the request in order", got)
	}
	// A key snapshot is taken under the lock and filtered outside it, so it
	// keeps answering for the completions it captured after they settled.
	if got := inboxJobIDs(WithoutAwaiting(slices.Clone(reoffered), awaited)); !slices.Equal(got, []string{"job-d"}) {
		t.Fatalf("a snapshot taken before the dispatch filtered %v, want it to still hold the completions it captured", got)
	}
	if got := inboxJobIDs(WithoutAwaiting(slices.Clone(reoffered), inbox.AwaitedKeys())); !slices.Equal(got, []string{"job-b", "job-d"}) {
		t.Fatalf("a snapshot taken after the dispatch filtered %v, want nothing held", got)
	}
	if got := inbox.TakeCarried(); len(got) != 0 {
		t.Fatalf("a second dispatch carried %v, want nothing", inboxJobIDs(got))
	}
}

// A watch frame has no replay detection, so it settles before the request is
// prepared while the durable completions beside it wait for the dispatch.
func TestJobNotificationInboxWatchFramesSettleBeforeTheRequest(t *testing.T) {
	t.Parallel()
	var inbox Inbox[struct{}]
	watch := Deliverable[struct{}]{Notification: JobNotification{Kind: JobNotificationKindWatch, JobID: "job-watched"}}
	settleNow := inbox.Carry([]Deliverable[struct{}]{watch, inboxCompletion("job-done")})
	if got := inboxJobIDs(settleNow); !slices.Equal(got, []string{"job-watched"}) {
		t.Fatalf("settled before the request = %v, want only the watch frame", got)
	}
	if got := inboxJobIDs(inbox.CarriedCompletions()); !slices.Equal(got, []string{"job-done"}) {
		t.Fatalf("carried = %v, want only the durable completion", got)
	}
}

// The undispatched cap counts only turns admitted to their round loop: a wake
// that stood down before admission spends none of the allowance and keeps the
// completion owed, and the second admitted turn without a dispatch settles it.
func TestJobNotificationInboxUndispatchedCapCountsOnlyAdmittedTurns(t *testing.T) {
	t.Parallel()
	var inbox Inbox[struct{}]
	inbox.Carry([]Deliverable[struct{}]{inboxCompletion("job-owed")})
	for range MaxUndispatchedNotificationTurns + 1 {
		exhausted, owed := inbox.EndTurn(false)
		if len(exhausted) != 0 || !owed {
			t.Fatalf("a turn that stood down before admission exhausted %v (owed=%t), want the completion kept owed", inboxJobIDs(exhausted), owed)
		}
	}
	exhausted, owed := inbox.EndTurn(true)
	if len(exhausted) != 0 || !owed {
		t.Fatalf("the first admitted undispatched turn exhausted %v (owed=%t), want the completion still owed", inboxJobIDs(exhausted), owed)
	}
	exhausted, owed = inbox.EndTurn(true)
	if got := inboxJobIDs(exhausted); !slices.Equal(got, []string{"job-owed"}) || owed {
		t.Fatalf("the second admitted undispatched turn exhausted %v (owed=%t), want the completion settled", got, owed)
	}
	if got := inbox.Owed(); got != 0 {
		t.Fatalf("owed after exhaustion = %d, want 0", got)
	}
}

// The retry rail keeps its backoff while anything is owed: a firing that finds
// work doubles its delay and a reset changes nothing until the debt clears. A
// firing superseded by a newer arming fires nothing.
func TestJobNotificationInboxRetryKeepsBackingOffWhileAnythingIsOwed(t *testing.T) {
	t.Parallel()
	var inbox Inbox[struct{}]
	delay, generation, armed := inbox.ArmRetry()
	if !armed {
		t.Fatal("the retry rail was already armed on a fresh inbox")
	}
	if !inbox.retry.Active() {
		t.Fatal("RetryActive reported an armed rail as inactive")
	}
	inbox.Carry([]Deliverable[struct{}]{inboxCompletion("job-owed")})
	if _, _, againArmed := inbox.ArmRetry(); againArmed {
		t.Fatal("an armed rail armed a second time, want the standing generation untouched")
	}
	if !inbox.FireRetry(generation, delay) {
		t.Fatal("FireRetry woke nothing, want the standing generation to fire on the owed completion")
	}
	if got := inbox.retry.Delay(); got != delay*2 {
		t.Fatalf("delay after a firing with work owed = %s, want %s", got, delay*2)
	}
	if inbox.retry.Active() {
		t.Fatal("the rail stayed armed after its firing")
	}
	inbox.ResetRetry()
	if got := inbox.retry.Delay(); got != delay*2 {
		t.Fatalf("reset while owed changed the delay to %s, want the backoff kept at %s", got, delay*2)
	}
	inbox.TakeCarried()
	inbox.ResetRetry()
	if got := inbox.retry.Delay(); got != backoff.InitialDelay {
		t.Fatalf("delay after a reset with nothing owed = %s, want the rail started over at %s", got, backoff.InitialDelay)
	}

	newDelay, newGeneration, _ := inbox.ArmRetry()
	if inbox.retry.Superseded(newGeneration) {
		t.Fatal("the standing generation reported itself superseded")
	}
	if !inbox.RearmRetryAfterRefusal(newGeneration) || inbox.retry.Active() {
		t.Fatal("a refused firing did not release the armed flag of its own current generation")
	}
	_, staleGeneration, _ := inbox.ArmRetry()
	if inbox.RearmRetryAfterRefusal(generation) {
		t.Fatal("a superseded firing re-armed the rail over a newer arming")
	}
	if !inbox.retry.Superseded(staleGeneration - 1) {
		t.Fatal("an older generation was not reported superseded")
	}
	if inbox.FireRetry(generation, delay) {
		t.Fatal("a superseded firing woke the session")
	}
	if !inbox.retry.Active() {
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
	var inbox Inbox[struct{}]
	inbox.Enqueue(JobNotification{Kind: JobNotificationKindWatch, JobID: "timer-a", WatchID: "timer-a"})
	inbox.Enqueue(JobNotification{Kind: JobNotificationKindWatch, JobID: "timer-a", WatchID: "timer-a", Fires: 1})
	inbox.Enqueue(JobNotification{Kind: JobNotificationKindWatch, JobID: "timer-b", WatchID: "timer-b", Fires: 1, Terminal: true})
	if got := len(inbox.queued); got != 2 {
		t.Fatalf("queued = %d entries, want the timer-a ticks folded into one", got)
	}
	if inbox.queued[0].Fires != 1 || inbox.queued[0].WatchID != "timer-a" {
		t.Fatalf("folded tick = %+v, want timer-a carrying the later tick's fires", inbox.queued[0])
	}
	if inbox.Has(JobNotificationKindTerminal) {
		t.Fatal("Has reported a terminal completion among watch ticks")
	}
	var reported []string
	inbox.Requeue([]JobNotification{{Kind: JobNotificationKindTerminal, JobID: "job-back"}}, func(n JobNotification) { reported = append(reported, n.JobID) })
	if got := reported; !slices.Equal(got, []string{"job-back", "timer-a", "timer-b"}) {
		t.Fatalf("requeue reported %v, want the returned notice ahead of every pending entry", got)
	}
	inbox.Enqueue(JobNotification{Kind: JobNotificationKindTerminal, JobID: "job-new"})
	if !inbox.Has(JobNotificationKindTerminal) {
		t.Fatal("Has missed the queued terminal completion")
	}
	dropped := inbox.DropQueuedWatch()
	if got := inboxQueuedWatchIDs(dropped); !slices.Equal(got, []string{"timer-a", "timer-b"}) {
		t.Fatalf("dropped watch leftovers = %v, want both timers", got)
	}
	if got := inboxQueuedJobIDs(inbox.Drain()); !slices.Equal(got, []string{"job-back", "job-new"}) {
		t.Fatalf("drain after the watch cut = %v, want the requeued notice ahead of the newer one", got)
	}
	inbox.Enqueue(JobNotification{Kind: JobNotificationKindTerminal, JobID: "job-eaten"})
	inbox.Enqueue(JobNotification{Kind: JobNotificationKindTerminal, JobID: "job-kept"})
	inbox.Consume("job-eaten")
	if got := inboxQueuedJobIDs(inbox.Drain()); !slices.Equal(got, []string{"job-kept"}) {
		t.Fatalf("Consume left %v, want only the untouched notice", got)
	}
	inbox.CountDelivered(2)
	if got := inbox.DeliveredCount(); got != 2 {
		t.Fatalf("delivered = %d, want 2", got)
	}
}
