package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// installCallerCommunicateWatch arms a caller-send communicate watch on a fresh
// session. Frames carry the Communicate message, so a test tells fires apart by
// the sentinel it sends.

func installCallerCommunicateWatch(t *testing.T) (*Session, *jobmgr.Manager, string) {
	t.Helper()
	s := newTestSession(t)
	jm := s.jobManager
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	var watchID string
	matches := 0
	for _, row := range jm.WatchStatusSnapshots() {
		if row.Cfg.Target == watch.Caller && row.Cfg.SendTo == watch.Caller {
			watchID = row.Cfg.ID
			matches++
		}
	}
	if matches != 1 {
		watchID = ""
	}
	return s, jm, watchID
}

// watchFrameTurns returns the steering turns the model received that mention
// sentinel, in transcript order.
func watchFrameTurns(s *Session, sentinel string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && strings.Contains(turn.Message.Text(), sentinel) {
			out = append(out, turn.Message.Text())
		}
	}
	return out
}

// A watch token that names a child session with no live session behind it
// resolves to no manager.
func TestJobManagerForTokenWithAChildThatHasNoSession(t *testing.T) {
	parent := &Session{jobManager: newTestJM(t), subagents: newSubagentManager(nil)}
	parent.subagents.track(&subagent{id: "child-empty"})
	_, _, key, id, _ := installCallerSendWatchWithCurrentFrame(t, parent.jobManager, "parent")
	tok := &delivery.WatchSendToken{ChildSessionID: "child-empty", Key: key, UpdateSeq: 2, DeliveryID: id}
	if got := parent.jobManagerForToken(tok); got != nil {
		t.Fatalf("manager for a child without a session = %p, want none", got)
	}
	got, retry, injected := parent.filterDeliverableJobNotifications([]delivery.JobNotification{{WatchSend: tok}})
	if len(got)+len(retry)+len(injected) != 0 || !parent.jobManager.HasPendingWatchSends() {
		t.Fatal("child token must be ignored without consuming the parent's matching frame")
	}
}

// jobManagerForToken resolves which jobManager owns a token's pending state:
// nil token -> nil; own-session token (empty child id) -> the session's manager;
// child token with no subagent manager -> nil; child token whose subagent exists
// -> that child's manager; child token with no matching subagent -> nil.
func TestW2Watch_jobManagerForToken(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No subagent manager: a child-scoped token cannot resolve.
	noSub := &Session{id: "S1", jobManager: jm}
	if got := noSub.jobManagerForToken(nil); got != nil {
		t.Fatalf("nil token -> %v, want nil", got)
	}
	if got := noSub.jobManagerForToken(&delivery.WatchSendToken{}); got != jm {
		t.Fatalf("own-session token -> %v, want the session manager", got)
	}
	if got := noSub.jobManagerForToken(&delivery.WatchSendToken{ChildSessionID: "C1"}); got != nil {
		t.Fatalf("child token with no subagent manager -> %v, want nil", got)
	}

	// With a subagent manager holding one child session.
	sm := newSubagentManager(nil)
	parent := &Session{id: "S1", jobManager: jm, subagents: sm}
	child := newSession(t)
	sm.track(&subagent{id: "C1", sess: child})

	if got := parent.jobManagerForToken(&delivery.WatchSendToken{ChildSessionID: "C1"}); got != child.jobManager {
		t.Fatalf("child token -> %v, want the child's manager", got)
	}
	if got := parent.jobManagerForToken(&delivery.WatchSendToken{ChildSessionID: "MISSING"}); got != nil {
		t.Fatalf("child token with no matching subagent -> %v, want nil", got)
	}
}

// TestCovJobManagerForToken covers jobManagerForToken.
func TestCovJobManagerForToken(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	own, err := sessionJobManager(s)
	if err != nil {
		t.Fatalf("sessionJobManager: %v", err)
	}

	// nil token — returns nil.
	if s.jobManagerForToken(nil) != nil {
		t.Fatal("nil token should return nil")
	}

	// Token with empty ChildSessionID — returns the session's own jm.
	tok := &delivery.WatchSendToken{ChildSessionID: ""}
	if s.jobManagerForToken(tok) != own {
		t.Fatal("empty child session should return session's own jm")
	}

	// Token with non-existent child session — returns nil.
	tok.ChildSessionID = "nonexistent"
	if s.jobManagerForToken(tok) != nil {
		t.Fatal("non-existent child should return nil")
	}

	// nil subagents — returns nil.
	s2 := &Session{}
	tok2 := &delivery.WatchSendToken{ChildSessionID: "child_1"}
	if s2.jobManagerForToken(tok2) != nil {
		t.Fatal("nil subagents should return nil")
	}
}

// takeWatchNotices empties the source's stream and returns how many watches
// invalidations for the receiver it held.
func takeWatchNotices(f *stableWatchRuntimeFixture) int {
	notices := 0
	for {
		select {
		case event := <-f.source.Events():
			payload, ok := event.Data.(events.SessionActivityChangedData)
			if ok && payload.ThreadID == f.root.ID() && payload.SessionID == f.root.ID() &&
				slices.Contains(payload.Resources, appwire.SessionActivityResourceWatches) {
				notices++
			}
		default:
			return notices
		}
	}
}

func TestWatchSendDeliveryPublishesOneNoticeAfterItIsCounted(t *testing.T) {
	t.Parallel()
	fixture := newWatchNoticeFixture(t)
	jm := fixture.sourceJM
	_ = fixture.onlyWatchID(t)
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "delivery"})
	state := fixture.requireOnePending(t).State

	// counts holds the delivery count a reader saw as each notice arrived.
	var counts []int
	readOnNotice := func() {
		for range takeWatchNotices(fixture) {
			page, err := fixture.root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", fixture.root.ID())})
			if err != nil || len(page.Watches) != 1 {
				t.Errorf("activity read on notice = %+v, error = %v", page, err)
				return
			}
			counts = append(counts, page.Watches[0].Watch.Deliveries)
		}
	}
	flushedInWindow := false
	jm.SetTestHooks(jobmgr.TestHooks{WatchReceiptBoundary: func() {
		journaled := countExactWatchSendEvents(loadJobStoreEvents(t, jm), jobstore.EventWatchSendDelivered, state) == 1
		snap := jm.TestSnapshot().Watches[state.Key.WatchID]
		counted := snap.Accounting.Deliveries()
		if journaled && counted == 0 {
			flushedInWindow = true
		}
		jm.PublishWatchActivity()
		readOnNotice()
	}})
	if _, err := jm.DrainWatchSends(""); err != nil {
		t.Fatalf("deliver watch frame: %v", err)
	}
	readOnNotice()

	if !flushedInWindow {
		t.Fatal("no flush ran between the journaled delivery and its count")
	}
	if !slices.Equal(counts, []int{1}) {
		t.Fatalf("delivery count seen at each notice = %v, want one notice showing 1", counts)
	}
}

// TestWatchCadencesDeriveNextFireFromTheClockFireNotAnyDelivery pins the
// derivation's anchor. A watch may legally combine output_match with
// progress_interval_ms, and both fires count a delivery, so the newest entry in
// the delivery ring is not necessarily a clock fire. The progress cadence's
// derived next fire must advance from the newest CLOCK fire; reading the ring
// would shift it to an unrelated output match (or suppress the label when the
// match instant is recent). Before the fix this test fails: the newest ring
// entry is the match, so the derived instant lands one interval after the match
// instead of one interval after the tick.
func TestWatchCadencesDeriveNextFireFromTheClockFireNotAnyDelivery(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	start := time.Unix(1_700_000_000, 0).UTC()
	// The fake clock leaves the watch's background progress timer inert; the
	// tick below is driven synchronously, doing exactly that goroutine's work.
	jm.SetTestHooks(jobmgr.TestHooks{Clock: agenttest.NewFakeClockAt(start)})
	freezeClockAt(jm, start)

	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	res, err := jm.ConfigureWatch(watch.Request{
		Operation:          "create",
		Source:             rec.JobID,
		Target:             rec.JobID,
		OutputMatch:        "ready",
		ProgressIntervalMS: watch.MinProgressIntervalMS,
	})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	// One clock tick at +60s: the progress cadence's newest real fire.
	tick := start.Add(60 * time.Second)
	freezeClockAt(jm, tick)
	if keep, ok := jm.TestFireProgressTick(res.WatchID); !ok || !keep {
		t.Fatal("the progress tick ended the watch")
	}

	// An output match lands later, at +90s. Both deliveries are real, but only
	// the tick is a clock fire, so only the tick may anchor the cadence.
	match := start.Add(90 * time.Second)
	freezeClockAt(jm, match)
	chunk := []byte("ready\n")
	jm.FeedJobOutputWithProvenance(rec.JobID, chunk, int64(len(chunk)), nil)

	snapshot, _ := jm.ObserveWatchByID(res.WatchID)
	if snapshot == nil {
		t.Fatalf("watch %s is not observable after its deliveries", res.WatchID)
	}
	release := jm.TestHoldState()
	release()
	ring := snapshot.Accounting.DeliveryTimes()
	interval := time.Duration(watch.MinProgressIntervalMS) * time.Millisecond
	next, scheduled := snapshot.Clock.NextFire(snapshot.CreatedAt, interval, snapshot.OneShot, len(ring) > 0)
	cadences := watchStatusInfo(snapshot).Cadence
	// The scenario under test: the newest ring entry is the MATCH, not the tick.
	if len(ring) < 2 || ring[len(ring)-1] != match.Format(time.RFC3339Nano) {
		t.Fatalf("delivery ring = %v, want the output match at %v as the newest entry", ring, match)
	}
	// The tick stamped the clock's own history, and the match did not move it.
	if !scheduled || !next.Equal(tick.Add(interval)) {
		t.Fatalf("clock next fire = %v, %t; want one interval after %v", next, scheduled, tick)
	}

	var got string
	for _, cadence := range cadences {
		if cadence.Kind == "progress" {
			got = cadence.DerivedNextFireAt
		}
	}
	want := tick.Add(interval).Format(time.RFC3339Nano)
	if got != want {
		t.Fatalf("progress derived next fire = %q, want %q (the tick at %v, not the match at %v)", got, want, tick, match)
	}
}

// newWatchNoticeFixture is a stable watch whose source publishes activity on a
// buffered stream, with the registration's own notice already flushed and
// discarded.
func newWatchNoticeFixture(t *testing.T) *stableWatchRuntimeFixture {
	t.Helper()
	fixture := newStableWatchRuntimeFixture(t, nil)
	fixture.bindWatchActivity(64)
	fixture.sourceJM.PublishWatchActivity()
	if got := takeWatchNotices(fixture); got != 1 {
		t.Fatalf("watch registration notices = %d, want 1", got)
	}
	return fixture
}

func TestWatchSurvivesBeyondFiftyDeliveries(t *testing.T) {
	t.Parallel()
	s, jm, watchID := installCallerCommunicateWatch(t)
	const fires = 60
	for i := range fires {
		fireCommunicate(jm, fmt.Sprintf("survive-%03d", i))
		drainAndAccept(t, s)
	}
	delivered := 0
	for i := range fires {
		delivered += len(watchFrameTurns(s, fmt.Sprintf("survive-%03d", i)))
	}
	live := managerWatchActive(jm, watchID)
	if delivered != fires || !live {
		t.Fatalf("after %d fires: delivered=%d live=%t, want every fire delivered and the watch still armed", fires, delivered, live)
	}
	if jm.HasPendingWatchSends() {
		t.Fatal("every frame settled, so nothing may remain pending")
	}
}

// A frame that reached the transcript but whose delivered record failed to
// persist is settled on the retry, never rendered to the model again.

func TestWatchSettleIsIdempotentAcrossRetry(t *testing.T) {
	t.Parallel()
	s, jm, _ := installCallerCommunicateWatch(t)
	const sentinel = "settle-retry-sentinel"
	attempts := failAppendN(jm, jobstore.EventWatchSendDelivered, 1)

	fireCommunicate(jm, sentinel)
	drainAndAccept(t, s) // the frame reaches the transcript, then settle fails
	if attempts.Load() != 1 {
		t.Fatalf("settle attempts = %d, want the injected failure to have been hit once", attempts.Load())
	}
	if !jm.HasPendingWatchSends() {
		t.Fatal("a failed settle leaves the frame pending")
	}
	drainAndAccept(t, s) // the rail retries
	drainAndAccept(t, s)

	if got := len(watchFrameTurns(s, sentinel)); got != 1 {
		t.Fatalf("frame delivered to the transcript %d times, want exactly once", got)
	}
	if jm.HasPendingWatchSends() {
		t.Fatal("the retry must settle the frame it already delivered")
	}
}

// A no-send self watch on communicate can feed itself: each notification turn
// that replies through communicate stamps the notification's lineage on that
// event (acceptNotificationInput adopts it), which fires the watch again. The
// runaway guard stops that chain at jobmgr.RunawaySelfInfluenceDepth fires and keeps
// the watch armed: a communicate from outside the chain still fires it.

func TestTranscribedFrameWithFailingSettleStopsRetrying(t *testing.T) {
	t.Parallel()
	s, jm, _ := installCallerCommunicateWatch(t)
	const sentinel = "settle-always-fails"
	attempts := failAppendN(jm, jobstore.EventWatchSendDelivered, 1000)

	fireCommunicate(jm, sentinel)
	const passes = 20
	for range passes {
		drainAndAccept(t, s)
	}
	if got := attempts.Load(); got >= passes {
		t.Fatalf("delivered-record attempts = %d over %d passes, want a bounded number", got, passes)
	}
	if jm.HasPendingWatchSends() {
		t.Fatal("the transcribed frame is still pending, so every boundary re-enqueues it")
	}
	if got := len(watchFrameTurns(s, sentinel)); got != 1 {
		t.Fatalf("frame reached the model %d times, want exactly once", got)
	}
}

// A caller frame that reached the transcript, whose delivered record then
// failed, is retried by the notification pass that still holds its token. A
// later fire replaces the frame, so that token resolves stale and the retry can
// never run again. The replacement must not leave the old frame's transcript
// entry behind: a stranded entry never counts as a delivered fire, so a loop
// that delivers every frame stays under the runaway depth.

func TestReplacedTranscribedFrameStillCountsAsDelivered(t *testing.T) {
	t.Parallel()
	s, jm, _ := installCallerCommunicateWatch(t)
	failAppendN(jm, jobstore.EventWatchSendDelivered, 1)
	// The frame reaches the model, then its delivered record fails, which is
	// what marks it transcribed with a settle still owed.
	fireCommunicate(jm, "first")
	drainAndAccept(t, s)
	pending := jm.PendingWatchSendDeliveries()
	if len(pending) == 0 {
		t.Fatal("setup: no pending frame")
	}
	first := pending[0].State.DeliveryID
	if first == "" {
		t.Fatal("setup: no pending frame")
	}
	if !jm.TestWatchSendTranscribed(first) {
		t.Fatalf("setup: frame %s is not marked transcribed", first)
	}
	// A later fire replaces the transcribed frame before its settle succeeded.
	fireCommunicate(jm, "second")
	for range jobmgr.TranscribedWatchSendSettleRetries + 2 {
		drainAndAccept(t, s)
	}
	stranded := jm.TestWatchSendTranscribed(first)
	delivered := jm.TestWatchSendDelivered(first)
	// Both halves matter and neither stands in for the other: clearing the
	// marker stops the leak, but the fuse counts deliveries, so a frame the
	// receiver already holds has to be recorded as one.
	if stranded {
		t.Fatalf("the replaced frame %s kept a transcript entry that nothing retries", first)
	}
	if !delivered {
		t.Fatalf("the replaced frame %s reached the receiver's transcript but never counts as delivered", first)
	}
}

// The runaway notice is not a fire of the watch: it adds nothing to the
// lineage, and a back-and-forth that carries the notice's lineage on — even one
// long enough to truncate that lineage — stays stopped instead of raising a
// notice per hop. A fire from outside the chain still delivers.

func TestWatchSendDeliveryConcurrentExecutorsClaimOnce(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "concurrent delivery"})
	_ = fixture.onlyWatchID(t)
	state := fixture.requireOnePending(t).State

	deliveredAppended := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	var pendingAppends atomic.Int32
	var originalAppend func(jobstore.Event) error
	fixture.sourceJM.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(orig func(jobstore.Event) error) func(jobstore.Event) error {
		originalAppend = orig
		return func(event jobstore.Event) error {
			if exactWatchSendEvent(event, jobstore.EventWatchSendPending, state) {
				pendingAppends.Add(1)
			}
			err := originalAppend(event)
			if err == nil && exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, state) {
				deliveredAppended <- struct{}{}
				<-releaseA
			}
			return err
		}
	}})
	released := false
	defer func() {
		if !released {
			close(releaseA)
		}
		fixture.sourceJM.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(func(jobstore.Event) error) func(jobstore.Event) error { return originalAppend }})
	}()

	aDone := make(chan error, 1)
	go func() {
		_, err := fixture.sourceJM.TestDeliverPendingWatchSend(state.Key.WatchID, state, true)
		aDone <- err
	}()
	<-deliveredAppended

	// A's Delivered event is durable but A is still parked before removing the
	// in-memory pending, so B observes the same current pending. Reset the append
	// counter so it isolates only what B appends.
	pendingAppends.Store(0)
	deliveredB, errB := fixture.sourceJM.TestDeliverPendingWatchSend(state.Key.WatchID, state, true)
	if errB != nil {
		close(releaseA)
		released = true
		<-aDone
		t.Fatalf("second deliverer error = %v, want stand-down without error", errB)
	}
	if deliveredB {
		close(releaseA)
		released = true
		<-aDone
		t.Fatal("second deliverer reported a delivery")
	}
	if got := pendingAppends.Load(); got != 0 {
		close(releaseA)
		released = true
		<-aDone
		t.Fatalf("second deliverer appended %d pending events, want 0", got)
	}

	close(releaseA)
	released = true
	if err := <-aDone; err != nil {
		t.Fatalf("first deliverer: %v", err)
	}

	eventsLog := loadJobStoreEvents(t, fixture.sourceJM)
	if got := countExactWatchSendEvents(eventsLog, jobstore.EventWatchSendDelivered, state); got != 1 {
		t.Fatalf("durable delivered events = %d, want exactly 1", got)
	}
	if fixture.sourceJM.TestHasStableWatchReceipt(state.DeliveryID) {
		t.Fatal("delivery receipt held after the first deliverer settled")
	}
}

// TestWatchSendDeliverySettledRerunStandsDown isolates the durable-head belt and
// braces independently of the executor claim. The claim is free (no executor is
// running), but the delivery has already settled durably; a rerun that still sees
// the in-memory pending must consult the delivered set and stand down instead of
// raising the hard "not the durable pending head" error.

func TestWatchSendDeliverySettledRerunStandsDown(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "settled rerun"})
	_ = fixture.onlyWatchID(t)
	state := fixture.requireOnePending(t).State

	if err := fixture.sourceJM.TestSettleWatchSendDelivered(state.Key.WatchID, state); err != nil {
		t.Fatalf("settle delivery: %v", err)
	}
	// Re-materialize the in-memory pending so the rerun passes the entry read
	// while the durable pending head is already gone.
	fixture.sourceJM.TestRememberUnpersistedTerminalPendingWatchSend(state.Key.WatchID, state)

	delivered, err := fixture.sourceJM.TestDeliverPendingWatchSend(state.Key.WatchID, state, false)
	if err != nil {
		t.Fatalf("settled delivery rerun error = %v, want stand-down", err)
	}
	if delivered {
		t.Fatal("settled delivery rerun reported a delivery")
	}
	if fixture.sourceJM.TestHasStableWatchReceipt(state.DeliveryID) {
		t.Fatal("settled delivery rerun leaked a delivery receipt")
	}
}

// A send to the watched identity of a watch whose target is a session has no
// identity to resolve to. The fire is dropped durably and nothing stays pending
// or is delivered.

func (f *stableWatchRuntimeFixture) bindWatchActivity(buffer int) {
	f.source.stream = newEventStream(buffer)
	f.sourceJM.SetTestHooks(jobmgr.TestHooks{EmitWatchActivity: f.source.emitWatchActivity})
}

func TestWatchActivityRetriesCancelledReceiverOnce(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	f.bindWatchActivity(1)
	f.source.stream.authoritativeConsumer = true
	f.source.stream.queue <- events.New(events.HookStartData{})
	budget := publishCloseBudgetForTest(t, f.source, 30*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f.sourceJM.TestPublishWatchActivityContext(ctx)
	if budget.Err() != nil {
		t.Fatal("watch publication waited for the close budget despite caller cancellation")
	}
	if got := takeWatchNotices(f); got != 0 {
		t.Fatalf("notices before the receiver drained = %d, want 0", got)
	}
	f.sourceJM.PublishWatchActivity()
	if got := takeWatchNotices(f); got != 1 {
		t.Fatalf("notices after retry = %d, want 1", got)
	}
	f.sourceJM.PublishWatchActivity()
	if got := takeWatchNotices(f); got != 0 {
		t.Fatalf("notices after successful retry = %d, want 0", got)
	}
}

// TestAppendWatchSendEventsBatchesMultiEventGroups pins the AppendBatch seam
// added for perf(watch-batch): a co-generated multi-event group (pending +
// cap-overflow evictions, as planned by planWatchSendPending) must go through
// jm.appendEvents in ONE call — one fsync, all-or-nothing — while single-event
// appends stay on the appendEvent seam so fault-injection harnesses stubbing
// only appendEvent keep intercepting them.

// TestPersistPendingWatchSendPersistsEachEvictionOnce guards the batch path
// against persisting an eviction's terminal events twice: once in the group
// write and again in a per-eviction loop. A duplicated EventWatchSendEvicted
// collapses invisibly in the durable fold (a map keyed by watch), so this
// counts the raw journal records instead: exactly one eviction event per
// overflow.

func TestStableWatchFireWakesOwnerWhenReadingTheJournalBackFails(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	jm := fixture.sourceJM
	journal := filepath.Join(jm.Dir(), "jobs.jsonl")
	aside := journal + ".aside"

	// The first boundary admits the enqueue before the append; the second
	// completes it between the append and the read.
	boundaries := 0
	jm.SetTestHooks(jobmgr.TestHooks{WatchReceiptBoundary: func() {
		boundaries++
		if boundaries == 2 {
			if err := os.Rename(journal, aside); err != nil {
				t.Fatalf("move the journal aside: %v", err)
			}
		}
	}})
	var diagnostics, kicks int
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(delivery.JobNotification) { diagnostics++ }
	}})
	jm.SetTestHooks(jobmgr.TestHooks{Wake: func() { kicks++ }})
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "hello"})
	if err := os.Rename(aside, journal); err != nil {
		t.Fatalf("restore the journal: %v", err)
	}

	if diagnostics != 1 {
		t.Fatalf("failed journal read queued %d diagnostics, want 1", diagnostics)
	}
	if kicks != 1 {
		t.Fatalf("journaled frame kicked the owner %d times, want 1", kicks)
	}
	held := fixture.requireOnePending(t).State
	durable := loadWatchSendRecord(t, jm).Pending
	if len(durable) != 1 || durable[held.Key] == nil || durable[held.Key].DeliveryID != held.DeliveryID {
		t.Fatalf("durable pending frames = %#v, want only delivery %s", durable, held.DeliveryID)
	}
}

// Every live watch row is projected onto AppWire for the hub, which clones and
// fingerprints the rows and only then caps what it displays. An unbounded live
// set therefore carried an unbounded watch payload on every roster probe, so
// registration refuses a key that would grow the set past the cap, the same way
// the timer path already refuses its ninth timer.

func TestPersistPendingWatchSendEvictsBeforeStableVerification(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	jm := fixture.sourceJM
	watchID := fixture.onlyWatchID(t)
	const defaultWatchSendPendingCap = 32

	for i := range defaultWatchSendPendingCap {
		if _, ok, err := jm.TestRecordWatchSend(watchID, fmt.Sprintf("target_%d", i), "test", events.SessionEvent{SessionID: jm.SessionID()}); err != nil || !ok {
			t.Fatalf("fill send %d: ok=%v err=%v", i, ok, err)
		}
	}
	pending := jm.PendingWatchSendDeliveries()
	if len(pending) != defaultWatchSendPendingCap {
		t.Fatalf("pending entries = %d, want %d", len(pending), defaultWatchSendPendingCap)
	}
	oldestKey := pending[0].State.Key

	var boundaries int
	batchLanded := make(chan struct{})
	releaseCompletion := make(chan struct{})
	jm.SetTestHooks(jobmgr.TestHooks{
		WatchReceiptBoundary: func() {
			boundaries++
			if boundaries == 2 {
				<-batchLanded
				fixture.controller.mu.Lock()
				for token := range fixture.controller.watchEnqueues {
					delete(fixture.controller.watchEnqueues, token)
				}
				fixture.controller.mu.Unlock()
				<-releaseCompletion
			}
		},
		WrapAppendEvents: func(origBatch func([]jobstore.Event) error) func([]jobstore.Event) error {
			return func(evts []jobstore.Event) error {
				err := origBatch(evts)
				if err == nil && len(evts) == 2 {
					close(batchLanded)
				}
				return err
			}
		},
	})
	type overflowResult struct {
		state   jobstore.WatchSendState
		persist bool
		err     error
	}
	done := make(chan overflowResult, 1)
	go func() {
		state, ok, err := jm.TestRecordWatchSend(watchID, "target_overflow", "test", events.SessionEvent{SessionID: jm.SessionID()})
		done <- overflowResult{state: state, persist: ok, err: err}
	}()
	<-batchLanded
	close(releaseCompletion)
	res := <-done
	jm.SetTestHooks(jobmgr.TestHooks{})
	if res.err == nil || !res.persist {
		t.Fatalf("overflow with failed verification: ok=%v err=%v, want persisted=true + the completion failure", res.persist, res.err)
	}

	folded := loadWatchSendRecord(t, jm).Pending
	if folded[res.state.Key] == nil {
		t.Fatal("overflow send missing from durable pending fold")
	}
	if folded[oldestKey] != nil {
		t.Fatal("evicted oldest key still in durable pending fold")
	}
	evictedStillHeld, newcomerHeld := false, false
	for _, p := range jm.PendingWatchSendDeliveries() {
		if p.State.Key == oldestKey {
			evictedStillHeld = true
		}
		if p.State.Key == res.state.Key {
			newcomerHeld = true
		}
	}
	if evictedStillHeld {
		t.Fatal("evicted oldest key still in runtime pending map after failed verification")
	}
	if !newcomerHeld {
		t.Fatal("overflow send missing from runtime pending map after failed verification")
	}
}
