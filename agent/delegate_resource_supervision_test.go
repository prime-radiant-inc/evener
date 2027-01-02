package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestDelegateResourceSupervision_RestartCancellationNoticeKeysOnTheBatch pins
// the identity of the coalesced restart-cancellation notice.
//
// The notice is coalesced once per receiver, and its row is consumed by the
// generation that presents it. An identity that names only the receiver then
// deduplicates a LATER restart's cancellations against that consumed row: no
// new row, no arm, and the delegate never learns that the watches it registered
// since then are gone. Keying on the cancelled generations tells the two
// batches apart while a retry of the same batch still deduplicates.
func TestDelegateResourceSupervision_RestartCancellationNoticeKeysOnTheBatch(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	jm := sub.sess.jobManager
	if jm == nil || jm.watchAttention == nil {
		t.Fatal("the stable child's job manager has no watch-attention route wired")
	}
	sub.sess.mu.Lock()
	previousNotify := sub.sess.notifyFunc
	sub.sess.mu.Unlock()
	var wakes atomic.Int64
	sub.sess.SetNotifyFunc(func() { wakes.Add(1) })
	t.Cleanup(func() { sub.sess.SetNotifyFunc(previousNotify) })

	first := []*jobstore.WatchRecord{{
		WatchID:           "watch_first_batch",
		Generation:        "1",
		Target:            "job_gone",
		ReceiverSessionID: sub.sess.id,
	}}
	jm.watchesLostAtRestore = first
	if err := jm.notifyRestartCancelledCallbackWatches(); err != nil {
		t.Fatalf("notify the first restart cancellation: %v", err)
	}
	firstID := restartCancelledCallbackWatchAttentionID(sub.sess.id, first)
	if wakes.Load() == 0 {
		t.Fatal("the first cancellation armed no wake")
	}

	// The generation that presents the row consumes it, which is the state a
	// retry and a later batch both have to answer for.
	if err := root.delegateController.forgetDelegateAttention(sub.sess.owningDelegateID, firstID); err != nil {
		t.Fatalf("consume the first cancellation row: %v", err)
	}
	wakesAfterConsume := wakes.Load()

	// A retry of the SAME batch deduplicates: the row is already there and
	// consumed, so nothing new is appended and no wake is published.
	jm.watchesLostAtRestore = first
	if err := jm.notifyRestartCancelledCallbackWatches(); err != nil {
		t.Fatalf("retry the first restart cancellation: %v", err)
	}
	if got := wakes.Load(); got != wakesAfterConsume {
		t.Fatalf("wakes after retrying the same batch = %d, want %d: a duplicate notice was published", got, wakesAfterConsume)
	}

	// A LATER restart cancelling a new generation is a new notice: its own row
	// and its own wake.
	second := []*jobstore.WatchRecord{{
		WatchID:           "watch_second_batch",
		Generation:        "2",
		Target:            "job_gone",
		ReceiverSessionID: sub.sess.id,
	}}
	jm.watchesLostAtRestore = second
	if err := jm.notifyRestartCancelledCallbackWatches(); err != nil {
		t.Fatalf("notify the second restart cancellation: %v", err)
	}
	secondID := restartCancelledCallbackWatchAttentionID(sub.sess.id, second)
	if secondID == firstID {
		t.Fatalf("both batches derived attention identity %q: a later batch would deduplicate against the consumed row", secondID)
	}
	if got := wakes.Load(); got <= wakesAfterConsume {
		t.Fatalf("wakes after the second batch = %d, want more than %d: the new cancellation armed nothing", got, wakesAfterConsume)
	}
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if _, exists := fold.Content[secondID]; !exists {
		t.Fatalf("child attention rows = %v, want the second batch's cancellation under %q", fold.Order, secondID)
	}
	if !slices.Contains(fold.PendingIDs(), secondID) {
		t.Fatalf("pending attention rows = %v, want the second batch's cancellation pending under %q", fold.PendingIDs(), secondID)
	}
}

// queuedJobNotifications snapshots the session's own notification queue without
// draining it, so a test can assert what a turn would actually be offered
// rather than what it did with a batch it already took.
func queuedJobNotifications(t *testing.T, sess *Session) []delivery.JobNotification {
	t.Helper()
	sess.pendingJobNotifsMu.Lock()
	defer sess.pendingJobNotifsMu.Unlock()
	return pendingJobNotifications(&sess.jobNotifs)
}

// queuedWatchNotices counts the watch-typed notices still queued on the
// session's own rail.
func queuedWatchNotices(t *testing.T, sess *Session) int {
	t.Helper()
	var queued int
	for _, n := range queuedJobNotifications(t, sess) {
		if n.IsWatch() {
			queued++
		}
	}
	return queued
}

// queuedOrdinaryNotices counts the non-watch notices still queued on the
// session's own rail.
func queuedOrdinaryNotices(t *testing.T, sess *Session) int {
	t.Helper()
	return len(queuedJobNotifications(t, sess)) - queuedWatchNotices(t, sess)
}

// applyUnleasedWatchSplit runs THE RULE's split over the session's current
// queue exactly as a notification turn does at its opening write, and returns
// the notices the turn would carry. It mirrors acceptNotificationInput's
// filter → awaiting-request → split sequence, so a test drives the same code
// the turn drives.
func applyUnleasedWatchSplit(t *testing.T, sess *Session) []deliverableJobNotification {
	t.Helper()
	jobNotifs, retryJobNotifs, injectedJobNotifs := sess.filterDeliverableJobNotifications(sess.drainJobNotifications())
	jobNotifs, injectedJobNotifs = sess.withoutAwaitingRequest(jobNotifs), sess.withoutAwaitingRequest(injectedJobNotifs)
	sess.requeueJobNotifications(retryJobNotifs)
	sess.requeueJobNotifications(sess.markJobNotificationsDelivered(injectedJobNotifs))
	return sess.deferUnleasedWatchNotices(context.Background(), jobNotifs)
}

// carriedNotificationJobIDs reports which notices in kept the turn would write
// into its reminder.
func carriedNotificationJobIDs(kept []deliverableJobNotification) []string {
	out := make([]string, 0, len(kept))
	for _, d := range kept {
		out = append(out, d.Notification.JobID)
	}
	return out
}

// TestDelegateResourceSupervision_RestartCancelledCallbackWatchBecomesLeasedAttention
// pins the route a restart-CANCELLED callback watch takes to a stable delegate
// receiver. The notice names a watch, and only a leased generation presents a
// watch notice, so an unleased turn must not carry it: the receiver's steering
// queue would present it beside a claim that no watch is behind it and leave no
// durable row for the generation that may present it.
//
// The row under the receiver's identity is the durable half, and the
// controller's committed wake for that identity is the leased half: an arm that
// published a wake is what a generation may drive from.
func TestDelegateResourceSupervision_RestartCancelledCallbackWatchBecomesLeasedAttention(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	jm := sub.sess.jobManager
	if jm == nil || jm.watchAttention == nil {
		t.Fatal("the stable child's job manager has no watch-attention route wired")
	}
	// Hold the wake instead of letting it drive: the arm publishes the wake and
	// then wakes the receiver, and a driving receiver presents the row and
	// resolves it before the assertions below can read the armed state.
	sub.sess.mu.Lock()
	previousNotify := sub.sess.notifyFunc
	sub.sess.mu.Unlock()
	var wakes atomic.Int64
	sub.sess.SetNotifyFunc(func() { wakes.Add(1) })
	t.Cleanup(func() { sub.sess.SetNotifyFunc(previousNotify) })
	// The shape restore leaves: a no-send callback watch whose receiver is the
	// child itself. A send watch is a different rail and is skipped here.
	jm.watchesLostAtRestore = []*jobstore.WatchRecord{{
		WatchID:           "watch_cancelled",
		Generation:        "1",
		Target:            "job_gone",
		ReceiverSessionID: sub.sess.id,
	}}
	if err := jm.notifyRestartCancelledCallbackWatches(); err != nil {
		t.Fatalf("notify restart-cancelled callback watches: %v", err)
	}
	if wakes.Load() == 0 {
		t.Fatal("the cancellation armed no wake: a leased generation would never be driven for the row")
	}

	attentionID := restartCancelledCallbackWatchAttentionID(sub.sess.id, jm.watchesLostAtRestore)
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	_, ok := fold.Content[attentionID]
	if !ok {
		t.Fatalf("child attention rows = %v, want the cancellation under %q", fold.Order, attentionID)
	}
	if !isWatchNoticeAttentionID(attentionID) {
		t.Fatalf("attention identity %q does not read as a watch notice: an unleased projection would present it", attentionID)
	}
	// The leased half: the controller holds a published wake for the row, which
	// is what a generation drives from.
	controller := sub.sess.delegateController
	_, committed := controller.attentionCommittedWakeIDsForTest(fixture.delegateID)[attentionID]
	if !committed {
		t.Fatalf("controller committed no wake for %q: the row would wait for a drive that never comes", attentionID)
	}
	// And it did not ride the steering queue, which is the presentation a leased
	// generation alone may make.
	if got := sub.sess.peekNotifications(); got != 0 {
		t.Fatalf("queued notifications after the cancellation = %d, want 0: the notice is durable attention, not steering", got)
	}
	if sub.sess.hasPendingSteering() {
		t.Fatal("the cancellation landed in the child's steering queue, where an unleased turn would present it")
	}
}

// TestDelegateResourceSupervision_StableAncestorReceiverTakesRestartCancellationAsLeasedAttention
// pins the receiver set a restart's callback-watch cancellation resolves
// against. A callback watch on a DESCENDANT's shell job lives in the
// descendant's job manager and names the ANCESTOR as its receiver, so the
// notice reaches the descendant's route while the receiver sits above it. A
// walk down the descendant's own subtree cannot find that receiver, and the
// fallback it leaves is steering — which an unleased turn presents, beside a
// claim no watch is behind, and with no durable row for the generation that may
// present it.
func TestDelegateResourceSupervision_StableAncestorReceiverTakesRestartCancellationAsLeasedAttention(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	const (
		parentSessionID = "child-dlg_parent"
		childSessionID  = "child-dlg_child"
	)
	parent := newBareStableRuntimeSession(t, c, "dlg_parent", parentSessionID)
	child := newBareStableRuntimeSession(t, c, "dlg_child", childSessionID)
	// A receiver that is no live stable delegate keeps the steering fallback the
	// caller installs; this is the control that proves the positive case below
	// is routing on the receiver's kind rather than on any session id at all.
	if child.routeStableWatchAttention("sess_plain_subagent", "watch:plain:1", callbackWatchesCancelledAtRestartMessage) {
		t.Fatal("a receiver that is not a stable delegate was routed to durable attention, want the steering fallback")
	}

	attentionID := restartCancelledCallbackWatchAttentionID(parentSessionID, []*jobstore.WatchRecord{{
		WatchID:           "watch_descendant_shell",
		Generation:        "1",
		Target:            "job_descendant_shell",
		ReceiverSessionID: parentSessionID,
	}})
	if !child.routeStableWatchAttention(parentSessionID, attentionID, callbackWatchesCancelledAtRestartMessage) {
		t.Fatal("a stable ancestor receiver was not resolved from the descendant's watch sources: the notice falls back to steering an unleased turn presents")
	}

	fold, err := attentionfold.Read(transcriptPath(c.stateDir, parentSessionID), parentSessionID)
	if err != nil {
		t.Fatalf("read the receiver's attention fold: %v", err)
	}
	if !slices.Contains(fold.PendingIDs(), attentionID) {
		t.Fatalf("receiver attention rows = %v, want the cancellation pending under %q", fold.PendingIDs(), attentionID)
	}
	if !isWatchNoticeAttentionID(attentionID) {
		t.Fatalf("attention identity %q does not read as a watch notice: an unleased projection would present it", attentionID)
	}
	// The leased half: the receiver's controller holds a published wake for the
	// row, which is what a generation drives from.
	_, committed := c.attentionCommittedWakeIDsForTest("dlg_parent")[attentionID]
	if !committed {
		t.Fatalf("controller committed no wake for %q: the row would wait for a drive that never comes", attentionID)
	}
	for _, receiver := range []*Session{parent, child} {
		if receiver.hasPendingSteering() {
			t.Fatalf("session %q holds the cancellation in its steering queue, where an unleased turn would present it", receiver.id)
		}
		if got := receiver.peekNotifications(); got != 0 {
			t.Fatalf("session %q queued %d notifications, want the cancellation carried as durable attention alone", receiver.id, got)
		}
	}
}

// newBareStableRuntimeSession is a live stable delegate runtime carrying only
// what this file's routes and the attention fold read: its identity, its
// controller, its owning delegate and a transcript in the controller's state
// directory. It is registered in the controller's live set, which is the set
// the watch-source lookup answers from.
func newBareStableRuntimeSession(t *testing.T, c *delegateTreeController, delegateID, sessionID string) *Session {
	t.Helper()
	writer, err := transcript.NewWriter(transcriptPath(c.stateDir, sessionID), transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("create runtime transcript %q: %v", sessionID, err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	runtime := &Session{
		id:                    sessionID,
		stateDir:              c.stateDir,
		delegateController:    c,
		delegateRootSessionID: c.rootSessionID,
		owningDelegateID:      delegateID,
		state:                 SessionIdle,
	}
	runtime.attachTranscript(writer, nil)
	c.mu.Lock()
	c.live[delegateID] = &delegateLiveState{runtime: runtime}
	c.mu.Unlock()
	return runtime
}

// TestDelegateResourceSupervision_UnleasedProjectionSkipsTheFoldWithoutWatchRows
// pins the cost side of the unleased watch filter: a projection holding no
// watch row at all is answered from the turns in hand, with no attention fold
// read. The fold read is the expensive half (it resumes from a resident cursor
// under attentionMu), and an unleased turn's ordinary history pays it on every
// request otherwise.
//
// The second phase is the guard against a vacuous proof: the SAME session and
// seam must read the fold once a watch row is present, so a zero count above
// can only be the prescan's answer.
func TestDelegateResourceSupervision_UnleasedProjectionSkipsTheFoldWithoutWatchRows(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}

	var reads atomic.Int64
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
			reads.Add(1)
			return attentionfold.Read(path, sessionID)
		}
	})
	defer updateSessionTestConfig(sub.sess, func(cfg *testConfig) { cfg.delegateAttentionReadFold = nil })

	// An unleased snapshot with ordinary history and a settled delegate row, and
	// no watch row of either producer.
	kept, droppedAt := sub.sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("ordinary resident turn")},
		{Kind: schema.TurnSteering, AttentionID: "delegate:settled-report", Message: llm.User("delegate report")},
	})
	if reads.Load() != 0 {
		t.Fatalf("fold reads for a projection with no watch row = %d, want 0: the filter opened the fold it did not need", reads.Load())
	}
	if len(droppedAt) != 0 || len(kept) != 2 {
		t.Fatalf("filtered projection = kept %d turn(s), dropped %v, want the snapshot untouched", len(kept), droppedAt)
	}

	// The same projection with a pending watch row does read the fold, and holds
	// that row back.
	const watchRowID = "watch:prescan-proof-row:1"
	if appended, err := sub.sess.appendDelegateNotificationDurably(watchRowID, "row "+watchRowID); err != nil || !appended {
		t.Fatalf("append attention row %q = appended:%t err:%v", watchRowID, appended, err)
	}
	kept, droppedAt = sub.sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnSteering, AttentionID: watchRowID, Message: llm.User("row " + watchRowID)},
		{Kind: schema.TurnSteering, AttentionID: "delegate:settled-report", Message: llm.User("delegate report")},
	})
	if reads.Load() == 0 {
		t.Fatal("the filter never read the fold for a projection holding a pending watch row: the zero count above proves nothing")
	}
	if !slices.Equal(droppedAt, []int{0}) || len(kept) != 1 || kept[0].AttentionID != "delegate:settled-report" {
		t.Fatalf("filtered projection = kept %#v, dropped %v, want the pending watch row withheld and the settled row kept", kept, droppedAt)
	}
}

// TestDelegateResourceSupervision_IdleStableDelegateTimerRoutesThroughLeasedAttention
// pins the end-to-end timer path on an idle stable delegate with no other
// pending work: a real repeat_seconds timer fires through the parent's real
// wake callback, unleased acceptance defers it to durable attention, and the
// parent re-drives the child under a lease to present the timer note in one
// provider request and settle the row. Mixed-batch ordinary completions are
// covered separately by
// TestDelegateResourceSupervision_MixedBatchCarriesTheCompletionAndDefersTheWatch.
func TestDelegateResourceSupervision_IdleStableDelegateTimerRoutesThroughLeasedAttention(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("leased timer handled") },
	})
	clockAt := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	clk := agenttest.NewFakeClockAt(clockAt)
	root := restoreSupervisionRoot(t, fixture, clk)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}

	// The timer is installed through the production create path on the child's
	// own manager, so its fire is the cadence's own work.
	jm := sub.sess.jobManager
	const timerNote = "timer-note-sentinel"
	if _, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: watch.Caller, RepeatSeconds: 60, Note: timerNote}); err != nil {
		t.Fatalf("create the child's timer watch: %v", err)
	}

	// Fire the timer through the real parent wake callback with no shell
	// completion queued. The idle child's unleased acceptance must defer the
	// tick to durable attention, and the parent must re-drive it under a lease
	// to present the timer note in a single provider request and settle the row.
	preFireRequests := supervisionRequestCount(fixture.adapter)
	clk.Advance(60 * time.Second)
	testwait.Until(t, "the leased generation to present the timer notice", func() bool {
		if supervisionRequestCount(fixture.adapter) <= preFireRequests {
			return false
		}
		return requestsContain(fixture.adapter.Requests()[preFireRequests:], timerNote)
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	if got := supervisionRequestCount(fixture.adapter) - preFireRequests; got != 1 {
		t.Fatalf("provider requests for timer-only wake = %d, want 1", got)
	}
	// The store row is the authority: a presented deferred-watch row is
	// consumed out of the child's queue, with no transcript resolution marker.
	pendingTimer, err := sub.sess.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("read child attention: %v", err)
	}
	settledTimerRow := slices.ContainsFunc(pendingTimer, func(id string) bool {
		return strings.HasPrefix(id, deferredWatchAttentionPrefix)
	})
	if settledTimerRow {
		t.Fatalf("pending child attention = %v, want no %q row", pendingTimer, deferredWatchAttentionPrefix)
	}
}

// TestProgressTicksCarryDistinctDeliveryOrdinals pins the identity half of the
// progress cadence (LIFE-01, #2340). A progress_interval_ms watch is not a
// timer, but every tick is still its own delivery: without an ordinal, two
// ticks of one watch derive one durable attention identity -- same watch, same
// job, same reason -- and the second is dropped as a replay of the first.
func TestProgressTicksCarryDistinctDeliveryOrdinals(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch")
	}
	h.produce(t, "second delivery\n")
	if !h.tick(t, 2) {
		t.Fatal("the tick after new output retired the watch")
	}
	if len(h.notified) != 2 {
		t.Fatalf("delivered ticks = %d, want 2", len(h.notified))
	}
	first, second := h.notified[0], h.notified[1]
	if first.DeliveryOrdinal != 1 || second.DeliveryOrdinal != 2 {
		t.Fatalf("tick ordinals = %d, %d, want 1, 2", first.DeliveryOrdinal, second.DeliveryOrdinal)
	}
	if first.OriginWatchID == "" || first.OriginWatchID != second.OriginWatchID {
		t.Fatalf("tick origin watch ids = %q, %q, want one non-empty watch id", first.OriginWatchID, second.OriginWatchID)
	}
	if deferredWatchAttentionID(first) == deferredWatchAttentionID(second) {
		t.Fatalf("both ticks derive attention identity %q: the second would be dropped as a replay", deferredWatchAttentionID(first))
	}
}

// TestLongRunningRemindersCarryDistinctDeliveryIDs pins the identity rule on
// the long-running shell reminder (LIFE-01, #2340). Every fire says the same
// thing about the same jobs, so each fire carries its own delivery ID and two
// fires derive two durable attention identities.
func TestLongRunningRemindersCarryDistinctDeliveryIDs(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	r.startShell(t)

	r.advance(delivery.LongRunningJobSilenceInterval)
	first := r.reminders()
	if len(first) != 1 {
		t.Fatalf("first reminder count = %d, want 1", len(first))
	}
	r.advance(delivery.LongRunningJobSilenceInterval)
	second := r.reminders()
	if len(second) != 1 {
		t.Fatalf("second reminder count = %d, want 1", len(second))
	}
	if deferredWatchAttentionID(first[0]) == deferredWatchAttentionID(second[0]) {
		t.Fatalf("both reminders derive attention identity %q: the second would be dropped as a replay", deferredWatchAttentionID(first[0]))
	}
}

// TestLongRunningReminderAfterRestoreAppendsBesideThePreRestoreRow pins that
// identity across a restore. A fresh job manager on the same transcript and
// delegate restarts every in-process counter it owns, while the pre-restore
// reminder's durable attention row survives in the transcript. An identity
// derived from such a counter would hand the new reminder the old row's
// identity, and the append would reject it as conflicting content instead of
// presenting the new reminder.
//
// The retry half is pinned with it: the same notice appended twice keeps one
// row, so a retry of a reminder that already landed deduplicates.
func TestLongRunningReminderAfterRestoreAppendsBesideThePreRestoreRow(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// Two managers over ONE job store, each with its own running shell job and
	// each firing the real reminder cadence: that is the restore shape, where
	// the second manager's in-process counters start from zero while the first
	// manager's durable attention row is still in the transcript. The managers
	// live under their own session id so they cannot disturb the child's own
	// job manager; only the attention target is the child.
	reminderManager := identifier.MustNewSessionID()
	const command = "go test ./..."
	fireReminder := func(t *testing.T) delivery.JobNotification {
		t.Helper()
		var fired []delivery.JobNotification
		jm, err := newJobManagerNoSync(sub.sess.stateDir, reminderManager, func(n delivery.JobNotification) {
			fired = append(fired, n)
		})
		if err != nil {
			t.Fatalf("open reminder job manager: %v", err)
		}
		clock := agenttest.NewFakeClock()
		jm.reminderClock = clock
		startAt := clock.Now().Add(-2 * delivery.LongRunningJobSilenceInterval)
		freezeClockAt(jm, startAt)
		if _, err := jm.createShell(createShellOpts{Command: command}); err != nil {
			t.Fatalf("create the long-running shell job: %v", err)
		}
		freezeClockAt(jm, clock.Now())
		jm.armLongRunningReminder()
		clock.Advance(delivery.LongRunningJobSilenceInterval)
		clock.Drain()
		// Crash rather than close: the runtime goes away, the store keeps what
		// it appended, which is what a restart leaves behind.
		crashJobManager(t, jm)
		var reminders []delivery.JobNotification
		for _, n := range fired {
			if n.IsLongRunningJobsReminder() {
				reminders = append(reminders, n)
			}
		}
		if len(reminders) != 1 {
			t.Fatalf("reminders fired = %d, want 1", len(reminders))
		}
		return reminders[0]
	}

	before := fireReminder(t)
	if _, err := sub.sess.persistDeferredWatchNotice(before); err != nil {
		t.Fatalf("persist the pre-restore reminder: %v", err)
	}
	beforeID := deferredWatchAttentionID(before)

	after := fireReminder(t)
	afterID := deferredWatchAttentionID(after)
	if afterID == beforeID {
		t.Fatalf("the post-restore reminder reused attention identity %q: the append would reject it as conflicting content", beforeID)
	}
	if _, err := sub.sess.persistDeferredWatchNotice(after); err != nil {
		t.Fatalf("append the post-restore reminder beside the pre-restore row: %v", err)
	}
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	for _, wantID := range []string{beforeID, afterID} {
		if _, ok := fold.Content[wantID]; !ok {
			t.Fatalf("child attention rows = %v, want %q", fold.Order, wantID)
		}
	}

	// Retrying the SAME notice re-derives the same identity and content, so the
	// append is a no-op: the fold keeps exactly one row for it. A retry that
	// re-derived a fresh identity would add a second row for the same notice.
	if _, err := sub.sess.persistDeferredWatchNotice(after); err != nil {
		t.Fatalf("retry the same reminder: %v", err)
	}
	retried, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold after the retry: %v", err)
	}
	rows := 0
	for _, id := range retried.Order {
		if id == afterID {
			rows++
		}
	}
	if rows != 1 {
		t.Fatalf("rows for the retried reminder = %d, want 1: the retry must deduplicate against its own row", rows)
	}
}

// TestDelegateResourceSupervision_LiveWatchedCommandNoticeReachesTheFinalizingDrain pins the notice
// a finalizing stable delegate must still receive: an output_match match on a
// background command the delegate itself owns, fired while that command is
// still running.
//
// The delegate has ended its own turn and is parked in its owned-job drain
// waiting for that command. The parent's loop-boundary sweep reads the child's
// queue and tries to drive it; the child is finalizing, so the drive is
// refused. Refusing the DRIVE must not consume the NOTICE: the drain the child
// is already parked in runs under the run's lease, and that turn is the reader
// that presents the notice. A sweep that moved the notice off the queue on its
// way past would hand it to the one reader that cannot present it -- no new
// generation can start while this one is finalizing -- and the run would wait
// for a readiness line the model never sees.
//
// The fire and the sweep are placed inside the child's own park, so no drain
// pass can run between them and the ordering under test is exact.
//
// The assertion is the provider request the drain makes: it carries the watch's
// own note while the watched command is still alive. That is the notice arriving
// at the leased generation, not merely still being queued somewhere.
func TestDelegateResourceSupervision_LiveWatchedCommandNoticeReachesTheFinalizingDrain(t *testing.T) {
	t.Parallel()

	const note = "watch delivery under test"
	var fired sync.Once
	var fixture *ownedJobDrainFixture
	parked := func(s *Session, ready, cancelled <-chan struct{}) {
		if s == nil || s.owningDelegateID == "" {
			return
		}
		// The drain parks as soon as the child is finalizing, which is before
		// the fixture exists and before the watch below is installed. Firing
		// then would spend the only fire on a watch that does not exist yet.
		select {
		case <-ready:
		case <-cancelled:
			return
		}
		fired.Do(func() {
			// The command the delegate owns is still alive and prints the
			// readiness line now, which is the fire.
			line := []byte("server ready\n")
			s.jobManager.feedJobOutputWithProvenance(fixture.shellJobID, line, int64(len(line)), nil)
			// The parent's sweep, with the notice queued and the child
			// finalizing.
			fixture.parent.driveChildrenWithUndeliveredAttention()
		})
	}
	fixture = newOwnedJobDrainFixtureWithParkedHook(t, parked)

	// A watch on the delegate's OWN live background command, waiting for the
	// readiness line the command prints from inside the park below.
	if _, err := fixture.child.sess.jobManager.configureWatch(watch.Request{
		Operation:   "create",
		Target:      fixture.shellJobID,
		OutputMatch: "server ready",
		Note:        note,
	}); err != nil {
		t.Fatalf("configure the output_match watch: %v", err)
	}
	// The fixture and the watch are both in place, so the parked hook may fire.
	fixture.releaseParked()

	// The drain's next turn reaches the model with the notice: no other
	// notification in this fixture carries the note, and the leased drain is the
	// only turn that can present it.
	testwait.UntilSeen(t, "the drain's provider request carrying the watch notice", func() (bool, string) {
		requests := fixture.adapter.Requests()
		if requestsContain(requests, note) {
			return true, ""
		}
		return false, fmt.Sprintf("%d provider request(s), %d watch notice(s) queued", len(requests), queuedWatchNotices(t, fixture.child.sess))
	})

	// And it arrived while the watched command was still running: that is the
	// live-command window the finding is about.
	aliveRun, _, _ := fixture.child.sess.jobManager.recordForRead(fixture.shellJobID)
	alive := aliveRun != nil
	if !alive {
		t.Fatal("the watched command had already exited: this proof needs the notice delivered while it was still running")
	}
}

func TestDelegateResourceRuntime_ColdIdleUsesCommittedConfigTemplatesAndToolCeiling(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("cold idle delegate was reported retained")
	}
	defer sub.sess.discardRestoredCandidate()
	if sub.sess.cfg.MaxToolRoundsPerInput != 17 || sub.sess.cfg.ReasoningEffort != "high" {
		t.Fatalf("restored config = rounds:%d effort:%q", sub.sess.cfg.MaxToolRoundsPerInput, sub.sess.cfg.ReasoningEffort)
	}
	if got := sub.sess.reg.RegisteredNames(); len(got) != 1 || !got["communicate"] {
		t.Fatalf("restored tools = %#v, want committed ceiling", got)
	}
	tasks := sub.sess.getOrCreateTaskStore().View()
	if len(tasks) != 1 || tasks[0].Description != "Frozen workflow" || tasks[0].Prompt != "Use committed workflow" {
		t.Fatalf("restored tasks = %#v", tasks)
	}
	if got := len(fixture.adapter.Requests()); got != 0 {
		t.Fatalf("provider requests during cold construction = %d", got)
	}
}

func TestDelegateResourceRuntime_ColdIdleInheritsLiveLifetimeContext(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	owner, cancelOwner := context.WithCancel(context.Background())
	root.cfg.LifetimeContext = owner
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("cold idle delegate was reported retained")
	}
	defer sub.sess.discardRestoredCandidate()

	cancelOwner()
	select {
	case <-sub.sess.sessionCtx.Done():
	default:
		t.Fatal("restored stable delegate outlived the live parent lifetime context")
	}
}

func TestDelegateResourceRuntime_ColdIdleReusesExactSharedRootTaskStore(t *testing.T) {
	fixture := newColdDelegateFixture(t, "root")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	want := root.getOrCreateTaskStore()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	sub, _, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	defer sub.sess.discardRestoredCandidate()
	if got := sub.sess.getOrCreateTaskStore(); got != want {
		t.Fatalf("shared TaskStore pointer = %p, want exact root pointer %p", got, want)
	}
	if !reflect.DeepEqual(sub.sess.getOrCreateTaskStore().View(), want.View()) {
		t.Fatal("shared TaskStore history forked")
	}
}

func TestDelegateResourceRuntime_ColdIdleUnavailableAncestorStoreFailsClosedProviderFree(t *testing.T) {
	fixture := newColdDelegateFixture(t, "missing-owner")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	if _, _, err := (delegateRuntime{owner: root}).restoreIdle(started); err == nil {
		t.Fatal("missing shared task-store owner was accepted")
	}
	if got := len(fixture.adapter.Requests()); got != 0 {
		t.Fatalf("provider requests after failed owner resolution = %d", got)
	}
	if _, err := os.Stat(filepath.Join(fixture.stateDir, "tasks", "missing-owner.json")); !os.IsNotExist(err) {
		t.Fatalf("missing owner task history was forked: %v", err)
	}
}

// closeGraceArmClock signals the instant a job manager arms its closeGrace
// deadline. BlockUntil(n) accepts ANY parked waiter, and this fixture's clock
// is the whole session tree's clock: a child session keeps its own tickers and
// retry AfterFuncs on it (delegate_quiet_watch.go's 30s quiet ticker,
// session_worktree_relock.go's 1s lane ticker, the attention retry chain), so
// waiting for "one more waiter than I sampled" can be satisfied by one of
// those instead of the deadline closeRuntimeState arms. Advancing then moves
// virtual time past a deadline that does not exist yet, and the close parks on
// it forever (#6561). This waits on the arm itself, which no other timer can
// satisfy.
type closeGraceArmClock struct {
	*agenttest.FakeClock
	grace time.Duration
	armed chan struct{}
	once  sync.Once
}

func newCloseGraceArmClock(grace time.Duration) *closeGraceArmClock {
	return &closeGraceArmClock{
		FakeClock: agenttest.NewFakeClock(),
		grace:     grace,
		armed:     make(chan struct{}),
	}
}

func (c *closeGraceArmClock) NewTimer(d time.Duration) clock.Timer {
	// Register the waiter BEFORE signalling: the signal says "the deadline
	// exists", so the test's Advance must find it parked. Signalling first
	// leaves a window where Advance fires against an unarmed clock and the
	// deadline is then armed past the advance, reintroducing the very hang
	// this replaces.
	timer := c.FakeClock.NewTimer(d)
	if d == c.grace {
		c.once.Do(func() { close(c.armed) })
	}
	return timer
}

// errCloseGraceNeverArmed reports a close that neither armed its deadline nor
// settled. It is deliberately not the abandon error: the test's assertion then
// fails on this value rather than the wait parking forever.
var errCloseGraceNeverArmed = errors.New("closeRuntimeState neither armed its closeGrace deadline nor settled")

// awaitCloseSettled arms the deadline and reports the close's result. It
// advances virtual time only once the deadline exists, so the advance can never
// run before there is something to fire. A close that settles without a
// deadline (nothing was still running) reports that result unchanged.
//
// The caller runs this on the fatal-run goroutine, so the stall path returns a
// sentinel error the test's own assertion reports, rather than calling Fatal
// off the test goroutine.
func (c *closeGraceArmClock) awaitCloseSettled(closeResult <-chan error) error {
	select {
	case <-c.armed:
		c.Advance(c.grace)
		return <-closeResult
	case err := <-closeResult:
		return err
	case <-time.After(30 * time.Second):
		return errCloseGraceNeverArmed
	}
}

type asynchronousCleanupStreamingExecutor struct {
	marker         string
	signalReturned chan struct{}
	releaseWait    chan struct{}
	waitReturned   chan struct{}
	signalOnce     sync.Once
	releaseOnce    sync.Once
}

func newAsynchronousCleanupStreamingExecutor(marker string) *asynchronousCleanupStreamingExecutor {
	return &asynchronousCleanupStreamingExecutor{
		marker:         marker,
		signalReturned: make(chan struct{}),
		releaseWait:    make(chan struct{}),
		waitReturned:   make(chan struct{}),
	}
}

func (e *asynchronousCleanupStreamingExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, _ io.Writer) (*execenv.StreamHandle, error) {
	return &execenv.StreamHandle{
		Signal: func() {
			e.signalOnce.Do(func() { close(e.signalReturned) })
		},
		Wait: func() (int, error) {
			<-e.releaseWait
			err := os.WriteFile(e.marker, []byte("cleaned\n"), 0o644)
			close(e.waitReturned)
			return 143, err
		},
	}, nil
}

func (e *asynchronousCleanupStreamingExecutor) release() {
	e.releaseOnce.Do(func() { close(e.releaseWait) })
}

// ownLane gives the fixture's delegate a lane r's session cut under a stand-in
// delegate id: locked under the delegate's own id and root, and recorded in that
// root's state directory, the shape a real spawn leaves.
func (f *coldDelegateFixture) ownLane(t *testing.T, r *wtRepo, lane string) {
	t.Helper()
	wtGit(t, r.mainRoot, "worktree", "unlock", lane)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatDelegateMarker(f.delegateID, f.meta.ID), lane)
	from := r.metaDir(t, r.canonicalMain(t))
	to := filepath.Join(f.stateDir, "worktrees", filepath.Base(filepath.Dir(from)), filepath.Base(from))
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatalf("mkdir records: %v", err)
	}
	if err := os.Rename(from, to); err != nil {
		t.Fatalf("move records: %v", err)
	}
}

func TestDelegateResourceSupervision_FatalNudgeRunStopsOwnedShell(t *testing.T) {
	worktreeRepo := newWorktreeRepo(t)
	lane, _, _, _, _, err := worktreeRepo.s.createDelegateWorktree(context.Background(), "dlg_01TASK7FATALPACKET000001", "dlg_01TASK7FATALPACKET000001")
	if err != nil {
		t.Fatalf("create fatal-evidence worktree: %v", err)
	}
	fatalErr := llm.ErrorFromHTTPStatus("openai", 403, "fatal nudge turn", nil, nil)
	enteredFatalNudge := make(chan struct{})
	releaseFatalNudge := make(chan struct{})
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return agenttest.EmptyResponse(), nil
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.EmptyResponse(), nil
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.EmptyResponse(), nil
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.EmptyResponse(), nil
		},
		func(llm.Request) (llm.Response, error) {
			close(enteredFatalNudge)
			<-releaseFatalNudge
			return llm.Response{}, fatalErr
		},
	})
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Isolation = "worktree"
		descriptor.WorkingDir = lane
	})
	fixture.ownLane(t, worktreeRepo, lane)
	client := llm.NewClient()
	client.Register(adapter)
	fixture.client = client
	finalStatePublished := make(chan struct{})
	restore := RestoreSessionConfig{
		StateDir:    fixture.stateDir,
		ForceRealIO: true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(fixture.workspace),
			subagentAfterFinalStatePublish: func(*subagent) {
				close(finalStatePublished)
			},
		},
	}
	root, err := RestoreSessionFromMetaWithConfig(client, fixture.profile, execenv.NewLocalExecutionEnvironment(fixture.workspace), fixture.meta, restore)
	if err != nil {
		t.Fatalf("restore fatal-nudge root: %v", err)
	}
	t.Cleanup(root.Close)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start fatal nudge run", 0)
	if started.result.Err != nil {
		t.Fatalf("start fatal-nudge delegate: %v", started.result.Err)
	}
	<-enteredFatalNudge
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("stable child %q was not tracked", fixture.childID)
	}
	root.delegateController.mu.Lock()
	descriptor := cloneDelegateStartDescriptor(root.delegateController.durable[fixture.delegateID].Descriptor)
	root.delegateController.mu.Unlock()
	if report := root.descriptorWorktreeReport(descriptor, false); report == nil || report.Dirty {
		t.Fatalf("initial fatal-evidence worktree report = %#v, want clean", report)
	}
	cleanupMarker := filepath.Join(lane, "fatal-shell-cleanup.txt")
	executor := newAsynchronousCleanupStreamingExecutor(cleanupMarker)
	t.Cleanup(executor.release)
	ownedShell := runShell(context.Background(), sub.sess.jobManager, executor, shelltool.Request{
		Command:    "asynchronous fatal cleanup",
		Background: true,
		WorkingDir: lane,
	})
	if ownedShell.JobID == "" || !ownedShell.RunningInBackground {
		t.Fatalf("start fatal owned shell = %#v", ownedShell)
	}
	joinStarted := make(chan struct{})
	var joinOnce sync.Once
	sub.sess.jobManager.stopReceiptBeforeWait = func(jobID string) {
		if jobID == ownedShell.JobID {
			joinOnce.Do(func() { close(joinStarted) })
		}
	}
	close(releaseFatalNudge)
	select {
	case <-joinStarted:
		executor.release()
	case <-finalStatePublished:
		executor.release()
		<-executor.waitReturned
		t.Fatal("fatal stable nudge run sampled terminal evidence before joining its owned shell")
	}
	<-finalStatePublished
	<-executor.waitReturned
	if report := root.descriptorWorktreeReport(descriptor, false); report == nil || !report.Dirty {
		t.Fatalf("post-cleanup worktree report = %#v, want dirty", report)
	}
	events, err := root.delegateController.store.Load()
	if err != nil {
		t.Fatalf("load fatal terminal packet: %v", err)
	}
	var packet *delegatestore.TerminalPacket
	for i := range events {
		if events[i].DelegateID == fixture.delegateID && events[i].TerminalPrepared != nil {
			value := events[i].TerminalPrepared.Packet
			packet = &value
		}
	}
	if packet == nil {
		t.Fatal("fatal stable generation has no terminal packet")
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
		t.Fatalf("decode fatal terminal metadata: %v", err)
	}
	if metadata.Worktree == nil || !metadata.Worktree.Dirty {
		t.Fatalf("fatal packet sampled worktree before shell cleanup: %#v", metadata.Worktree)
	}
}

func TestDelegateResourceSupervision_FatalCleanupFailureIsObservable(t *testing.T) {
	fatalErr := llm.ErrorFromHTTPStatus("openai", 403, "fatal cleanup failure turn", nil, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){func(llm.Request) (llm.Response, error) {
		close(entered)
		<-release
		return llm.Response{}, fatalErr
	}})
	fixture := newColdDelegateFixture(t, "")
	client := llm.NewClient()
	client.Register(adapter)
	fixture.client = client
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start cleanup-failure run", 0)
	if started.result.Err != nil {
		t.Fatalf("start cleanup-failure delegate: %v", started.result.Err)
	}
	<-entered
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil || sub.sess.jobManager == nil {
		t.Fatalf("stable child %q has no managed-work runtime", fixture.childID)
	}
	ownedShell := job.NewRun(&jobstore.JobRecord{
		JobID:          "job_owned_cleanup_failure",
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusRunning,
		OwnerSessionID: sub.sess.ID(),
	}, nil, nil)
	ownedShell.DurableStarted = true
	ownedShell.Signal = func() { ownedShell.CloseDoneAbandoned() }
	cleanupErr := "owned job " + ownedShell.Rec.JobID + " ended without durable completion"
	jm := sub.sess.jobManager
	jm.mu.Lock()
	jm.runs.Put(ownedShell)
	jm.mu.Unlock()
	t.Cleanup(func() {
		jm.mu.Lock()
		jm.runs.Remove(ownedShell.Rec.JobID)
		jm.mu.Unlock()
	})
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	sub.mu.Lock()
	runErr := sub.err
	sub.mu.Unlock()
	if !strings.Contains(runErr.Error(), cleanupErr) {
		t.Fatalf("retained fatal error = %v, want owned cleanup failure", runErr)
	}
	events, err := root.delegateController.store.Load()
	if err != nil {
		t.Fatalf("load cleanup-failure terminal packet: %v", err)
	}
	var packet *delegatestore.TerminalPacket
	for i := range events {
		if events[i].DelegateID == fixture.delegateID && events[i].TerminalPrepared != nil {
			value := events[i].TerminalPrepared.Packet
			packet = &value
		}
	}
	if packet == nil || !strings.Contains(string(packet.Message), cleanupErr) {
		t.Fatalf("cleanup-failure terminal packet = %#v, want observable cleanup error", packet)
	}
}

func TestDelegateResourceSupervision_RootCloseBeforeReceiptCaptureIsCleanupFailure(t *testing.T) {
	const closeGrace = time.Second
	// The child session keeps its own waiters on this clock, so the close is
	// paced by its own deadline arming, not by a count of parked waiters.
	clk := newCloseGraceArmClock(closeGrace)
	fatalErr := llm.ErrorFromHTTPStatus("openai", 403, "fatal close-abandon turn", nil, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){func(llm.Request) (llm.Response, error) {
		close(entered)
		<-release
		return llm.Response{}, fatalErr
	}})
	fixture := newColdDelegateFixture(t, "")
	client := llm.NewClient()
	client.Register(adapter)
	fixture.client = client
	finalStatePublished := make(chan struct{})
	root := restoreSupervisionRoot(t, fixture, clk.FakeClock)
	root.cfg.testOnly.subagentAfterFinalStatePublish = func(*subagent) {
		close(finalStatePublished)
	}
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start close-abandon run", 0)
	if started.result.Err != nil {
		t.Fatalf("start close-abandon delegate: %v", started.result.Err)
	}
	<-entered
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil || sub.sess.jobManager == nil {
		t.Fatalf("stable child %q has no managed-work runtime", fixture.childID)
	}
	cleanupMarker := filepath.Join(fixture.workspace, "close-abandon-cleanup.txt")
	executor := newAsynchronousCleanupStreamingExecutor(cleanupMarker)
	t.Cleanup(executor.release)
	ownedShell := runShell(context.Background(), sub.sess.jobManager, executor, shelltool.Request{
		Command:    "asynchronous close-abandon cleanup",
		Background: true,
		WorkingDir: fixture.workspace,
	})
	if ownedShell.JobID == "" || !ownedShell.RunningInBackground {
		t.Fatalf("start close-abandon owned shell = %#v", ownedShell)
	}
	jm := sub.sess.jobManager
	jm.closeGrace = closeGrace
	// Observe the child manager's own deadline arm on the same virtual time the
	// fixture's sessions already use.
	jm.clock = clk
	var closeErr error
	var closeOnce sync.Once
	jm.stopReceiptsAfterCapture = func() {
		closeOnce.Do(func() {
			closeResult := make(chan error, 1)
			go func() {
				closeResult <- jm.closeRuntimeState(context.Background())
			}()
			closeErr = clk.awaitCloseSettled(closeResult)
		})
	}
	close(release)
	<-finalStatePublished
	if closeErr == nil || !strings.Contains(closeErr.Error(), "timed out waiting for running jobs") {
		t.Fatalf("close runtime result = %v, want bounded running-job timeout", closeErr)
	}
	select {
	case <-executor.waitReturned:
		t.Fatal("blocked executor Wait returned before the test released it")
	default:
	}
	sub.mu.Lock()
	runErr := sub.err
	sub.mu.Unlock()
	if runErr == nil || !strings.Contains(runErr.Error(), ownedShell.JobID) || !strings.Contains(runErr.Error(), "durable completion") {
		t.Fatalf("retained close-abandon error = %v, want exact job and durable-completion failure", runErr)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	events, err := root.delegateController.store.Load()
	if err != nil {
		t.Fatalf("load close-abandon terminal packet: %v", err)
	}
	var packet *delegatestore.TerminalPacket
	for i := range events {
		if events[i].DelegateID == fixture.delegateID && events[i].TerminalPrepared != nil {
			value := events[i].TerminalPrepared.Packet
			packet = &value
		}
	}
	if packet == nil || !strings.Contains(string(packet.Message), ownedShell.JobID) || !strings.Contains(string(packet.Message), "durable completion") {
		t.Fatalf("close-abandon terminal packet = %#v, want exact cleanup failure", packet)
	}
	executor.release()
	<-executor.waitReturned
}

func TestDelegateResourceSupervision_OrdinaryCleanupFailureIsObservable(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("partial ordinary result")}
	}
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(entered)
			<-release
			return bare(llm.Request{})
		},
		bare,
		bare,
		bare,
		bare,
		bare,
		bare,
		bare,
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start ordinary cleanup-failure run", 0)
	if started.result.Err != nil {
		t.Fatalf("start ordinary cleanup-failure delegate: %v", started.result.Err)
	}
	<-entered
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil || sub.sess.jobManager == nil {
		t.Fatalf("stable child %q has no managed-work runtime", fixture.childID)
	}
	ownedShell := job.NewRun(&jobstore.JobRecord{
		JobID:          "job_ordinary_cleanup_failure",
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusRunning,
		OwnerSessionID: sub.sess.ID(),
	}, nil, nil)
	ownedShell.DurableStarted = true
	ownedShell.Signal = func() { ownedShell.CloseDoneAbandoned() }
	cleanupErr := "owned job " + ownedShell.Rec.JobID + " ended without durable completion"
	jm := sub.sess.jobManager
	jm.mu.Lock()
	jm.runs.Put(ownedShell)
	jm.mu.Unlock()
	t.Cleanup(func() {
		jm.mu.Lock()
		jm.runs.Remove(ownedShell.Rec.JobID)
		jm.mu.Unlock()
	})
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	events, err := root.delegateController.store.Load()
	if err != nil {
		t.Fatalf("load ordinary cleanup-failure packet: %v", err)
	}
	var packet *delegatestore.TerminalPacket
	for i := range events {
		if events[i].DelegateID == fixture.delegateID && events[i].TerminalPrepared != nil {
			value := events[i].TerminalPrepared.Packet
			packet = &value
		}
	}
	if packet == nil || !strings.Contains(string(packet.Message), cleanupErr) {
		t.Fatalf("ordinary cleanup-failure packet = %#v, want observable cleanup failure", packet)
	}
}

func TestDelegateResourceSupervision_OrdinaryMissingTerminalCleanupPrecedesPacketEvidence(t *testing.T) {
	worktreeRepo := newWorktreeRepo(t)
	lane, _, _, _, _, err := worktreeRepo.s.createDelegateWorktree(context.Background(), "dlg_01TASK7ORDINARYPACKET001", "dlg_01TASK7ORDINARYPACKET001")
	if err != nil {
		t.Fatalf("create ordinary-evidence worktree: %v", err)
	}
	enteredInitialRequest := make(chan struct{})
	releaseInitialRequest := make(chan struct{})
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare text without communicate")}
	}
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Isolation = "worktree"
		descriptor.WorkingDir = lane
	})
	fixture.ownLane(t, worktreeRepo, lane)
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(enteredInitialRequest)
			<-releaseInitialRequest
			return bare(llm.Request{})
		},
		bare,
		bare,
		bare,
		bare,
		bare,
		bare,
		bare,
	})
	finalStatePublished := make(chan struct{})
	restore := RestoreSessionConfig{
		StateDir:    fixture.stateDir,
		ForceRealIO: true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(fixture.workspace),
			subagentAfterFinalStatePublish: func(*subagent) {
				close(finalStatePublished)
			},
		},
	}
	root, err := RestoreSessionFromMetaWithConfig(fixture.client, fixture.profile, execenv.NewLocalExecutionEnvironment(fixture.workspace), fixture.meta, restore)
	if err != nil {
		t.Fatalf("restore ordinary-evidence root: %v", err)
	}
	t.Cleanup(root.Close)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start ordinary missing-terminal run", 0)
	if started.result.Err != nil {
		t.Fatalf("start ordinary missing-terminal delegate: %v", started.result.Err)
	}
	<-enteredInitialRequest
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("stable child %q was not tracked", fixture.childID)
	}
	root.delegateController.mu.Lock()
	descriptor := cloneDelegateStartDescriptor(root.delegateController.durable[fixture.delegateID].Descriptor)
	root.delegateController.mu.Unlock()
	if report := root.descriptorWorktreeReport(descriptor, false); report == nil || report.Dirty {
		t.Fatalf("initial ordinary-evidence worktree report = %#v, want clean", report)
	}
	cleanupMarker := filepath.Join(lane, "ordinary-shell-cleanup.txt")
	executor := newAsynchronousCleanupStreamingExecutor(cleanupMarker)
	t.Cleanup(executor.release)
	ownedShell := runShell(context.Background(), sub.sess.jobManager, executor, shelltool.Request{
		Command:    "asynchronous ordinary cleanup",
		Background: true,
		WorkingDir: lane,
	})
	if ownedShell.JobID == "" || !ownedShell.RunningInBackground {
		t.Fatalf("start ordinary owned shell = %#v", ownedShell)
	}
	joinStarted := make(chan struct{})
	var joinOnce sync.Once
	sub.sess.jobManager.stopReceiptBeforeWait = func(jobID string) {
		if jobID == ownedShell.JobID {
			joinOnce.Do(func() { close(joinStarted) })
		}
	}
	close(releaseInitialRequest)
	<-executor.signalReturned
	lateSteer := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "steer after ordinary settlement claim", 0)
	if !errors.Is(lateSteer.result.Err, errDelegateTargetBusy) {
		executor.release()
		t.Fatalf("steer after ordinary settlement claim error = %v, want target busy", lateSteer.result.Err)
	}
	select {
	case <-joinStarted:
		executor.release()
	case <-finalStatePublished:
		executor.release()
		<-executor.waitReturned
		t.Fatal("ordinary missing-terminal run sampled terminal evidence before joining its owned shell")
	}
	<-finalStatePublished
	<-executor.waitReturned
	if report := root.descriptorWorktreeReport(descriptor, false); report == nil || !report.Dirty {
		t.Fatalf("post-cleanup ordinary worktree report = %#v, want dirty", report)
	}
	events, err := root.delegateController.store.Load()
	if err != nil {
		t.Fatalf("load ordinary terminal packet: %v", err)
	}
	var packet *delegatestore.TerminalPacket
	for i := range events {
		if events[i].DelegateID == fixture.delegateID && events[i].TerminalPrepared != nil {
			value := events[i].TerminalPrepared.Packet
			packet = &value
		}
	}
	if packet == nil {
		t.Fatal("ordinary missing-terminal generation has no terminal packet")
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
		t.Fatalf("decode ordinary terminal metadata: %v", err)
	}
	if metadata.Worktree == nil || !metadata.Worktree.Dirty {
		t.Fatalf("ordinary packet sampled worktree before shell cleanup: %#v", metadata.Worktree)
	}
}

func TestDelegateResourceSupervision_SubagentStopRunsAfterFinishAndBeforeContinuation(t *testing.T) {
	observation := runStableSubagentStopHook(t, true)
	if !observation.continuationSawHook || observation.providerRequests != 2 || observation.hookRuns != 1 {
		t.Fatalf("blocking SubagentStop ordering = %#v", observation)
	}
}

func TestDelegateResourceSupervision_SubagentStopBlockingStartsOneContinuation(t *testing.T) {
	observation := runStableSubagentStopHook(t, true)
	if observation.providerRequests != 2 || observation.hookRuns != 1 || !strings.Contains(observation.output, "continued after hook") {
		t.Fatalf("blocking SubagentStop continuation = %#v", observation)
	}
}

func TestDelegateResourceSupervision_SubagentStopNonblockingStartsNoContinuation(t *testing.T) {
	observation := runStableSubagentStopHook(t, false)
	if observation.providerRequests != 1 || observation.hookRuns != 1 || !strings.Contains(observation.output, "initial result") {
		t.Fatalf("nonblocking SubagentStop = %#v", observation)
	}
}

func TestDelegateResourceSupervision_SubtreeStopSuppressesSubagentStop(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "subagent-stop-runs")
	pluginDir := writeStableSubagentStopPlugin(t, marker, `{}`)
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.PluginDirs = []string{pluginDir}
		descriptor.ToolNameCeiling = append(descriptor.ToolNameCeiling, "write_file")
	})
	entered := make(chan struct{})
	release := make(chan struct{})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		close(entered)
		<-release
		return agenttest.FinalResponse("would normally run the hook")
	}})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	if _, _, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.delegateRootSessionID), fixture.delegateID); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if raw, err := os.ReadFile(marker); err == nil {
		t.Fatalf("stopped generation ran SubagentStop: %q", raw)
	} else if !os.IsNotExist(err) {
		t.Fatalf("read hook marker: %v", err)
	}
}

func TestDelegateResourceSupervision_BlockingSubagentStopContinuesOnlyOnceWithPendingSteer(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "subagent-stop-runs")
	pluginDir := writeStableSubagentStopPlugin(t, marker, `{"decision":"block","reason":"address hook feedback"}`)
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.PluginDirs = []string{pluginDir}
		// This fixture's SubagentStop hook persistently writes the marker.
		descriptor.ToolNameCeiling = append(descriptor.ToolNameCeiling, "write_file")
	})
	enteredHookContinuation := make(chan struct{})
	releaseHookContinuation := make(chan struct{})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("initial result") },
		func(llm.Request) llm.Response {
			close(enteredHookContinuation)
			<-releaseHookContinuation
			return agenttest.FinalResponse("hook continuation result")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("steering continuation result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("unexpected second hook continuation") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-enteredHookContinuation
	steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "steer during hook continuation", 0)
	if steered.result.Err != nil || steered.result.Action != "steered" {
		t.Fatalf("steer stable delegate = %#v", steered.result)
	}
	close(releaseHookContinuation)
	waitForStableSupervisionRun(t, root, fixture.childID)
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read hook marker: %v", err)
	}
	if got := len(strings.Fields(string(raw))); got != 1 {
		t.Fatalf("SubagentStop hook runs = %d, want one per generation", got)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 3 {
		t.Fatalf("provider requests = %d, want initial + one hook continuation + steering continuation", got)
	}
}

func TestDelegateResourceSupervision_FinalRoundFailedSalvageAddsResumeHint(t *testing.T) {
	t.Parallel()
	child := newTestSession(t)
	child.totalRounds = 1
	if err := child.persistSalvagedTurn("partial final draft", "gpt-5.2", "openai"); err != nil {
		t.Fatalf("persist final salvage: %v", err)
	}
	sub := &subagent{sess: child}
	packet := sub.buildDelegateFinish("", errors.New("provider failed after partial stream"), nil).packet
	if packet == nil || !containsDelegateSalvageWarning(packet.Warnings) {
		t.Fatalf("failed final-round warnings = %#v", packetWarnings(packet))
	}
}

func TestDelegateResourceSupervision_SuccessExhaustionCancellationStopAndStaleSalvageAddNoHint(t *testing.T) {
	t.Parallel()
	final := newTestSession(t)
	final.totalRounds = 1
	if err := final.persistSalvagedTurn("partial final draft", "gpt-5.2", "openai"); err != nil {
		t.Fatalf("persist final salvage: %v", err)
	}
	final.comm.phase = commBoundarySettled
	stale := newTestSession(t)
	stale.totalRounds = 1
	if err := stale.persistSalvagedTurn("stale draft", "gpt-5.2", "openai"); err != nil {
		t.Fatalf("persist stale salvage: %v", err)
	}
	stale.totalRounds = 2

	cases := []struct {
		name string
		sub  *subagent
		err  error
	}{
		{name: "success", sub: &subagent{sess: final}},
		{name: "tool exhaustion", sub: &subagent{sess: final}, err: &budgetExhaustionError{Budget: exhaustedBudgetToolRounds, Limit: 1, Resumable: true}},
		{name: "turn exhaustion", sub: &subagent{sess: final}, err: &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 1, Resumable: false}},
		{name: "cancellation", sub: &subagent{sess: final}, err: context.Canceled},
		{name: "stop", sub: &subagent{sess: final, cancelRequested: true}, err: context.Canceled},
		{name: "stale", sub: &subagent{sess: stale}, err: errors.New("later failure")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			packet := tc.sub.buildDelegateFinish("done", tc.err, nil).packet
			if packet != nil && containsDelegateSalvageWarning(packet.Warnings) {
				t.Fatalf("unexpected salvage hint for %s: %#v", tc.name, packet.Warnings)
			}
		})
	}
}

func TestDelegateResourceSupervision_QuietWatchdogUsesTenMinuteThresholdAndThirtySecondChecks(t *testing.T) {
	root, controller, lease, clock := newStableQuietSupervisionHarness(t)
	cancelWatchdog := root.startDelegateQuietWatchdog(context.Background(), lease)
	if clock.BlockedCount() != 1 {
		t.Errorf("quiet watchdog waiters = %d, want one 30-second ticker", clock.BlockedCount())
	}
	cancelWatchdog()

	clock.Advance(10*time.Minute - time.Second)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("pre-threshold tick: %v", err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 0 {
		t.Fatalf("pre-threshold quiet attention = %#v", got)
	}
	clock.Advance(time.Second)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("threshold tick: %v", err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 || got[0] != delegateQuietAttentionID(lease) {
		t.Fatalf("threshold quiet attention = %#v", got)
	}
	controller.mu.Lock()
	activity := controller.live[lease.delegateID].activityAt
	controller.mu.Unlock()
	if activity.IsZero() {
		t.Fatal("quiet harness lost exact activity")
	}
}

func TestDelegateResourceSupervision_QuietWatchdogSuppressesRepeatWithinWindowAndRearmsOnActivity(t *testing.T) {
	root, controller, lease, clock := newStableQuietSupervisionHarness(t)
	clock.Advance(10 * time.Minute)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatal(err)
	}
	clock.Advance(30 * time.Second)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatal(err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 {
		t.Fatalf("within-window quiet attention = %#v", got)
	}
	if err := controller.ReportActivity(lease, clock.Now()); err != nil {
		t.Fatalf("ReportActivity: %v", err)
	}
	clock.Advance(10 * time.Minute)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatal(err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 2 {
		t.Fatalf("rearmed quiet attention = %#v", got)
	}
}

func TestDelegateResourceSupervision_QuietWatchdogRepeatsEachWindowWhileSilent(t *testing.T) {
	root, controller, lease, clock := newStableQuietSupervisionHarness(t)
	// A permanently silent running delegate wakes once per further quiet
	// window, each under a fresh attention id so the durable fold keeps every
	// repeat instead of replaying the first.
	for i := uint64(1); i <= 3; i++ {
		clock.Advance(delegateQuietWindow)
		if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
			t.Fatalf("window %d tick: %v", i, err)
		}
		// A tick inside the same window must not add a second wake.
		if err := root.runDelegateQuietWatchdogTick(lease, clock.Now().Add(delegateQuietWindow/2)); err != nil {
			t.Fatalf("window %d mid-window tick: %v", i, err)
		}
		got := pendingQuietAttention(t, root)
		if len(got) != int(i) {
			t.Fatalf("after %d quiet window(s) attention = %#v, want %d", i, got, i)
		}
		if want := delegateQuietAttentionIDForStretch(lease, i); got[len(got)-1] != want {
			t.Fatalf("window %d attention id = %q, want %q", i, got[len(got)-1], want)
		}
	}

	// Activity rearms: the next wake is due a full window after the activity,
	// not after the previous wake, and lands under a fresh id again.
	if err := controller.ReportActivity(lease, clock.Now()); err != nil {
		t.Fatalf("ReportActivity: %v", err)
	}
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now().Add(delegateQuietWindow-time.Second)); err != nil {
		t.Fatalf("post-activity pre-window tick: %v", err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 3 {
		t.Fatalf("post-activity pre-window attention = %#v, want 3", got)
	}
	clock.Advance(delegateQuietWindow)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("post-activity window tick: %v", err)
	}
	got := pendingQuietAttention(t, root)
	if len(got) != 4 {
		t.Fatalf("post-activity window attention = %#v, want 4", got)
	}
	if want := delegateQuietAttentionIDForStretch(lease, 5); got[len(got)-1] != want {
		t.Fatalf("post-activity attention id = %q, want %q", got[len(got)-1], want)
	}
}

// quietFrameSilence extracts the duration token a quiet frame carries — the
// same token the shared client parses out of the sentence
// ("quiet for <token>; last activity: <RFC 3339>").
func quietFrameSilence(t *testing.T, frame string) string {
	t.Helper()
	const prefix, suffix = "quiet for ", "; last activity: "
	start := strings.Index(frame, prefix)
	end := strings.Index(frame, suffix)
	if start < 0 || end < 0 || end <= start+len(prefix) {
		t.Fatalf("quiet frame %q carries no silence token", frame)
	}
	return frame[start+len(prefix) : end]
}

// A repeat of one silent stretch must name the silence measured at its due
// boundary — the first wake names the window, each later wake the ongoing
// total — instead of re-stating the window byte-identically, which read in
// the field as stale re-feeds of one stored frame.
func TestDelegateResourceSupervision_QuietWatchdogRepeatFramesNameTheMeasuredSilence(t *testing.T) {
	root, _, lease, clock := newStableQuietSupervisionHarness(t)
	for i := 1; i <= 3; i++ {
		// Window 3's tick lands two minutes past its due boundary: the frame
		// must still name the silence at the boundary ("30m"), not at the
		// admitted tick ("32m"), which is what keeps a deferred or re-admitted
		// claim re-minting identical content under one stretch identity.
		if i == 3 {
			clock.Advance(delegateQuietWindow + 2*time.Minute)
		} else {
			clock.Advance(delegateQuietWindow)
		}
		if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
			t.Fatalf("window %d tick: %v", i, err)
		}
		fold := rootAttentionFold(t, root)
		if len(fold.Order) != i {
			t.Fatalf("after %d quiet window(s) attention = %#v, want %d", i, fold.Order, i)
		}
		attentionID := fold.Order[len(fold.Order)-1]
		if want := delegateQuietAttentionIDForStretch(lease, uint64(i)); attentionID != want {
			t.Fatalf("window %d attention id = %q, want %q", i, attentionID, want)
		}
		frame := fold.Content[attentionID].Text()
		want := fmt.Sprintf("%dm", i*int(delegateQuietWindow/time.Minute))
		if got := quietFrameSilence(t, frame); got != want {
			t.Fatalf("window %d frame silence = %q, want the measured silence %q (frame %q)", i, got, want, frame)
		}
	}
}

// A quiet claim dropped because the receiver is mid-turn re-admits under the
// same stretch identity once the receiver is idle, and the re-admitted frame
// carries the content the dropped claim minted: the silence is measured at
// the wake's due boundary, which no re-admission moves, so receiver-busy time
// cannot shift it. Measuring at the admitted tick instead would re-mint a
// different content under the same attention id on every re-admission, which
// the durable fold rejects as conflicting content — wedging the watchdog on
// that id forever.
func TestDelegateResourceSupervision_QuietWatchdogDeferredClaimReadmitsIdenticalContent(t *testing.T) {
	root, _, lease, clock := newStableQuietSupervisionHarness(t)
	clock.Advance(delegateQuietWindow + 2*time.Minute)

	// The receiver is mid-turn: the tick mints the stretch's first claim and
	// drops it uncommitted, so nothing appends yet.
	root.mu.Lock()
	idle := root.state
	root.state = SessionProcessing
	root.mu.Unlock()
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatal(err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 0 {
		t.Fatalf("deferred quiet attention = %#v, want none appended", got)
	}

	// A later tick, with the receiver idle again, re-admits the same stretch
	// identity. The frame must name the due-boundary silence — the window —
	// not the re-admission tick's later measurement.
	root.mu.Lock()
	root.state = idle
	root.mu.Unlock()
	clock.Advance(3 * time.Minute)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatal(err)
	}
	fold := rootAttentionFold(t, root)
	if len(fold.Order) != 1 {
		t.Fatalf("re-admitted quiet attention = %#v, want exactly one", fold.Order)
	}
	attentionID := fold.Order[0]
	if want := delegateQuietAttentionIDForStretch(lease, 1); attentionID != want {
		t.Fatalf("re-admitted attention id = %q, want %q", attentionID, want)
	}
	want := fmt.Sprintf("%dm", int(delegateQuietWindow/time.Minute))
	if got := quietFrameSilence(t, fold.Content[attentionID].Text()); got != want {
		t.Fatalf("re-admitted frame silence = %q, want the due-boundary silence %q", got, want)
	}
}

// quietSteerHarness is the quiet supervision harness with a steer-capable
// target runtime on the shared fake clock, so a persisted steer's timestamp is
// the exact virtual instant the test chooses.
func quietSteerHarness(t *testing.T) (*Session, *delegateTreeController, delegateLease, *agenttest.FakeClock) {
	t.Helper()
	root, controller, lease, clock := newStableQuietSupervisionHarness(t)
	childWriter, err := transcript.NewWriter(transcriptPath(root.stateDir, "child-"+lease.delegateID), transcript.Header{SessionID: "child-" + lease.delegateID})
	if err != nil {
		t.Fatalf("steer runtime transcript: %v", err)
	}
	t.Cleanup(func() { _ = childWriter.Close() })
	child := &Session{clock: clock, delegateController: controller}
	child.attachTranscript(childWriter, nil)
	controller.mu.Lock()
	controller.live[lease.delegateID].bindFixtureRuntime(child)
	controller.mu.Unlock()
	return root, controller, lease, clock
}

// persistQuietSteer persists one steer through the controller's real begin,
// append, and complete path at the current fake-clock instant.
func persistQuietSteer(t *testing.T, controller *delegateTreeController, lease delegateLease, message string) {
	t.Helper()
	claim, err := controller.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("BeginSteerPersistence: %v", err)
	}
	entry, err := claim.runtime.appendDelegateSteeringDurably(message, claim.entryID)
	if err != nil {
		t.Fatalf("append steering: %v", err)
	}
	if _, err := controller.CompleteSteerPersistence(claim, entry); err != nil {
		t.Fatalf("CompleteSteerPersistence: %v", err)
	}
}

func TestDelegateResourceSupervision_QuietWatchdogRearmsOnSteerActivity(t *testing.T) {
	root, controller, lease, clock := quietSteerHarness(t)

	// First wake at the window boundary.
	clock.Advance(delegateQuietWindow)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("first quiet tick: %v", err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 {
		t.Fatalf("first wake attention = %#v, want 1", got)
	}

	// A steer persisted just before the next boundary is fresh parent-visible
	// activity and must reset the cadence (the steer path advances activityAt
	// directly rather than through ReportActivityPhase).
	clock.Advance(delegateQuietWindow - time.Minute)
	persistQuietSteer(t, controller, lease, "late steer")
	controller.mu.Lock()
	activityAt := controller.live[lease.delegateID].activityAt
	notified := controller.live[lease.delegateID].quietNotified
	controller.mu.Unlock()
	if !activityAt.Equal(clock.Now()) {
		t.Fatalf("steer activityAt = %v, want %v", activityAt, clock.Now())
	}
	if notified {
		t.Fatal("steer left the quiet-notified repeat state set")
	}

	// The boundary that would have fired without the rearm must stay silent:
	// the next wake needs a full window from the steer, not from the last wake.
	clock.Advance(time.Minute)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("post-steer boundary tick: %v", err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 {
		t.Fatalf("post-steer attention = %#v, want still 1", got)
	}
	clock.Advance(delegateQuietWindow - time.Minute)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("post-steer window tick: %v", err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 2 {
		t.Fatalf("post-steer window attention = %#v, want 2", got)
	}
}

func TestDelegateResourceSupervision_QuietWatchdogRetiresInFlightClaimOnSteer(t *testing.T) {
	root, controller, lease, clock := quietSteerHarness(t)
	clock.Advance(delegateQuietWindow)
	// The watchdog admits and durably appends its claim, but has not completed
	// it yet — the append-then-complete window a racing steer can land in.
	claim, err := controller.BeginQuietAttention(root, lease, clock.Now())
	if err != nil {
		t.Fatalf("BeginQuietAttention: %v", err)
	}
	if claim == nil {
		t.Fatal("quiet claim not admitted at the window boundary")
	}
	if _, err := root.appendQuietAttentionAtTurnBoundary(claim.attentionID, claim.content); err != nil {
		t.Fatalf("append quiet attention: %v", err)
	}

	// A steer lands while that claim is in flight.
	clock.Advance(time.Minute)
	persistQuietSteer(t, controller, lease, "in-flight steer")
	controller.mu.Lock()
	sequence := controller.live[lease.delegateID].quietSequence
	controller.mu.Unlock()
	if sequence != 2 {
		t.Fatalf("in-flight steer left quietSequence = %d, want 2 (the consumed id must be retired)", sequence)
	}
	if err := controller.CompleteQuietAttention(claim, true); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("CompleteQuietAttention on steered claim = %v, want stale lease", err)
	}

	// The next wake must append under a fresh id. Reusing the consumed id with
	// the newer activity timestamp folds as permanent conflicting content.
	clock.Advance(delegateQuietWindow)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("post-steer wake: %v", err)
	}
	got := pendingQuietAttention(t, root)
	if len(got) != 2 || got[0] == got[1] {
		t.Fatalf("post-steer wake ids = %#v, want two distinct ids", got)
	}
}

func TestDelegateResourceSupervision_QuietWatchdogArmsStaleDurableAttention(t *testing.T) {
	root, controller, lease, clock := quietSteerHarness(t)
	wake := make(chan struct{}, 4)
	root.SetNotifyFunc(func() { wake <- struct{}{} })

	clock.Advance(delegateQuietWindow)
	claim, err := controller.BeginQuietAttention(root, lease, clock.Now())
	if err != nil {
		t.Fatalf("BeginQuietAttention: %v", err)
	}
	if claim == nil {
		t.Fatal("quiet claim not admitted at the window boundary")
	}
	// The watchdog's durable append succeeds; a steer then retires the claim
	// before the tick completes it, so completion is stale. The durable
	// attention must still be armed or nothing ever delivers it.
	deferred, appendErr := root.appendQuietAttentionAtTurnBoundary(claim.attentionID, claim.content)
	if deferred || appendErr != nil {
		t.Fatalf("append quiet attention: deferred=%t err=%v", deferred, appendErr)
	}
	clock.Advance(time.Minute)
	persistQuietSteer(t, controller, lease, "racing steer")
	if err := root.completeQuietWatchdogClaim(claim, appendErr); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("completeQuietWatchdogClaim = %v, want stale lease", err)
	}
	root.attentionMu.Lock()
	_, armed := root.rootAttentionWakeIDs[claim.attentionID]
	root.attentionMu.Unlock()
	if !armed {
		t.Fatalf("stale durable attention %q was not armed", claim.attentionID)
	}
	testwait.Receive(t, "the wake for the armed stale attention", wake)
}

func TestDelegateResourceSupervision_QuietWatchdogRearmsOnEqualTimestampSteer(t *testing.T) {
	root, controller, lease, clock := quietSteerHarness(t)
	clock.Advance(delegateQuietWindow)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("first quiet tick: %v", err)
	}
	// Seed the equal-instant case: activity already sits at the instant the
	// steer will carry, so its timestamp is not strictly after activityAt.
	controller.mu.Lock()
	controller.live[lease.delegateID].activityAt = clock.Now()
	controller.mu.Unlock()
	persistQuietSteer(t, controller, lease, "equal-instant steer")
	controller.mu.Lock()
	notified := controller.live[lease.delegateID].quietNotified
	controller.mu.Unlock()
	if notified {
		t.Fatal("equal-timestamp steer left the quiet-notified state set")
	}

	// The next window must deliver a distinct repeat rather than a replay.
	clock.Advance(delegateQuietWindow)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("post-steer window tick: %v", err)
	}
	got := pendingQuietAttention(t, root)
	if len(got) != 2 || got[0] == got[1] {
		t.Fatalf("equal-timestamp repeat ids = %#v, want two distinct ids", got)
	}
}

func TestDelegateLiveState_RearmQuietCadencePredicate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		live         delegateLiveState
		wantSequence uint64
		wantNotified bool
	}{
		{name: "no quiet state", live: delegateLiveState{quietSequence: 3}, wantSequence: 3},
		{name: "committed wake", live: delegateLiveState{quietSequence: 3, quietNotified: true, quietNotifiedAt: time.Unix(5, 0)}, wantSequence: 4},
		{name: "in-flight current claim", live: delegateLiveState{quietSequence: 3, quietClaim: &delegateQuietAttentionClaim{sequence: 3}}, wantSequence: 4},
		{name: "in-flight stale claim", live: delegateLiveState{quietSequence: 3, quietClaim: &delegateQuietAttentionClaim{sequence: 2}}, wantSequence: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			live := tc.live
			live.rearmQuietCadenceLocked()
			if live.quietSequence != tc.wantSequence {
				t.Fatalf("quietSequence = %d, want %d", live.quietSequence, tc.wantSequence)
			}
			if live.quietNotified != tc.wantNotified {
				t.Fatalf("quietNotified = %t, want %t", live.quietNotified, tc.wantNotified)
			}
			if !live.quietNotifiedAt.IsZero() {
				t.Fatalf("quietNotifiedAt = %v, want zero", live.quietNotifiedAt)
			}
		})
	}
}

func TestDelegateResourceSupervision_QuietAttentionAppendFailureRetriesSameIdentity(t *testing.T) {
	root, _, lease, clock := newStableQuietSupervisionHarness(t)
	root.mu.Lock()
	writer := root.transcript
	root.mu.Unlock()
	if err := writer.Close(); err != nil {
		t.Fatalf("close receiver writer: %v", err)
	}
	clock.Advance(10 * time.Minute)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err == nil {
		t.Fatal("quiet tick succeeded without a writable receiver transcript")
	}
	path := transcriptPath(root.stateDir, root.id)
	reopened, _, err := transcript.OpenWriterForSession(path, root.id)
	if err != nil {
		t.Fatalf("reopen receiver writer: %v", err)
	}
	root.mu.Lock()
	root.transcript = reopened
	root.recorder.Attach()
	root.mu.Unlock()
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("retry quiet tick: %v", err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 || got[0] != delegateQuietAttentionID(lease) {
		t.Fatalf("retried quiet attention identities = %#v", got)
	}

	controller, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerRunning(t, controller, "dlg_owner", "")
	seedDelegateControllerRunning(t, controller, "dlg_nested", "dlg_owner")
	nestedClock := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC))
	ownerSessionID := controller.durable["dlg_owner"].Descriptor.ChildSessionID
	ownerWriter, err := transcript.NewWriter(transcriptPath(controller.stateDir, ownerSessionID), transcript.Header{SessionID: ownerSessionID})
	if err != nil {
		t.Fatalf("create nested quiet owner transcript: %v", err)
	}
	t.Cleanup(func() { _ = ownerWriter.Close() })
	owner := &Session{
		id:                    ownerSessionID,
		stateDir:              controller.stateDir,
		clock:                 nestedClock,
		delegateController:    controller,
		delegateRootSessionID: "root-session",
		owningDelegateID:      "dlg_owner",
		state:                 SessionIdle,
	}
	owner.attachTranscript(ownerWriter, nil)
	retryWake := make(chan struct{}, 1)
	owner.SetNotifyFunc(func() { retryWake <- struct{}{} })
	controller.mu.Lock()
	controller.rootRuntime = &Session{id: "root-session", delegateController: controller}
	controller.live["dlg_owner"].bindFixtureRuntime(owner)
	controller.live["dlg_nested"].bindFixtureRuntime(&Session{delegateController: controller})
	controller.live["dlg_nested"].activityAt = nestedClock.Now()
	controller.mu.Unlock()
	injected := errors.New("injected nested quiet arm failure")
	owner.cfg.testOnly.delegateAttentionArmFault = func() error { return injected }
	nestedClock.Advance(delegateQuietWindow)
	nestedLease := delegateLease{delegateID: "dlg_nested", generation: 1}
	if err := owner.runDelegateQuietWatchdogTick(nestedLease, nestedClock.Now()); !errors.Is(err, injected) {
		t.Fatalf("nested quiet arm error = %v, want %v", err, injected)
	}
	nestedAttentionID := delegateQuietAttentionID(nestedLease)
	owner.attentionMu.Lock()
	_, retrying := owner.delegateAttentionArmIDs[nestedAttentionID]
	owner.attentionMu.Unlock()
	controller.mu.Lock()
	quietNotified := controller.live["dlg_nested"].quietNotified
	controller.mu.Unlock()
	if !retrying || !quietNotified {
		t.Fatalf("failed nested quiet arm retention = retrying:%t quietNotified:%t", retrying, quietNotified)
	}
	owner.cfg.testOnly.delegateAttentionArmFault = nil
	nestedClock.Advance(backoff.InitialDelay)
	<-retryWake
	// The wake is emitted inside the retry callback before it clears the
	// resolved arm ID. Wait for that callback to finish before inspecting its
	// final bookkeeping state.
	nestedClock.Drain()
	controller.mu.Lock()
	ownerAttention := controller.durable["dlg_owner"].NeedsAttention
	controller.mu.Unlock()
	owner.attentionMu.Lock()
	_, retrying = owner.delegateAttentionArmIDs[nestedAttentionID]
	owner.attentionMu.Unlock()
	if !ownerAttention || retrying {
		t.Fatalf("nested quiet arm retry = attention:%t retrying:%t, want true/false", ownerAttention, retrying)
	}
}

func TestDelegateResourceSupervision_QuietAttentionWaitsForOwnerTurnBoundary(t *testing.T) {
	root, _, lease, clock := newStableQuietSupervisionHarness(t)
	root.mu.Lock()
	root.state = SessionProcessing
	root.mu.Unlock()
	clock.Advance(10 * time.Minute)
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("processing-owner quiet tick: %v", err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 0 {
		t.Fatalf("quiet attention split an active owner turn: %#v", got)
	}

	root.mu.Lock()
	root.state = SessionIdle
	root.mu.Unlock()
	if err := root.runDelegateQuietWatchdogTick(lease, clock.Now()); err != nil {
		t.Fatalf("idle-owner quiet retry: %v", err)
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 || got[0] != delegateQuietAttentionID(lease) {
		t.Fatalf("boundary-retried quiet attention identities = %#v", got)
	}
}

func TestDelegateControllerFinalizationDrainsAdmittedQuietAttention(t *testing.T) {
	tests := []struct {
		name string
		mode delegateSettlementMode
	}{
		{name: "ordinary", mode: delegateSettlementOrdinary},
		{name: "terminal", mode: delegateSettlementTerminal},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, controller, lease, clock := newStableQuietSupervisionHarness(t)
			clock.Advance(delegateQuietWindow)
			quiet, err := controller.BeginQuietAttention(root, lease, clock.Now())
			if err != nil || quiet == nil {
				t.Fatalf("BeginQuietAttention = %#v, %v", quiet, err)
			}
			finalization, continueRun, err := controller.BeginRunFinalization(lease, test.mode, nil)
			if err != nil || continueRun || finalization == nil {
				t.Fatalf("BeginRunFinalization = claim:%#v continue:%t err:%v", finalization, continueRun, err)
			}
			select {
			case <-finalization.ready:
				t.Fatal("finalization became ready before admitted quiet attention completed")
			default:
			}
			if err := controller.CompleteQuietAttention(quiet, false); err != nil {
				t.Fatalf("CompleteQuietAttention: %v", err)
			}
			select {
			case <-finalization.ready:
			default:
				t.Fatal("finalization remained blocked after quiet attention aborted")
			}
		})
	}
}

func TestDelegateResourceSupervision_QuietAttentionFsyncPrecedesFinalization(t *testing.T) {
	tests := []struct {
		name string
		mode delegateSettlementMode
	}{
		{name: "ordinary", mode: delegateSettlementOrdinary},
		{name: "terminal", mode: delegateSettlementTerminal},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, controller, lease, clock := newStableQuietSupervisionHarness(t)
			clock.Advance(delegateQuietWindow)
			quiet, err := controller.BeginQuietAttention(root, lease, clock.Now())
			if err != nil || quiet == nil {
				t.Fatalf("BeginQuietAttention = %#v, %v", quiet, err)
			}
			finalization, continueRun, err := controller.BeginRunFinalization(lease, test.mode, nil)
			if err != nil || continueRun || finalization == nil {
				t.Fatalf("BeginRunFinalization = claim:%#v continue:%t err:%v", finalization, continueRun, err)
			}

			var prematureErr error
			if test.mode == delegateSettlementOrdinary {
				_, prematureErr = controller.CompleteSettlement(finalization, nil)
			} else {
				_, prematureErr = controller.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "provider_failed"})
			}
			if !errors.Is(prematureErr, errDelegateTargetBusy) {
				t.Fatalf("finalization before quiet fsync error = %v, want target busy", prematureErr)
			}

			deferred, err := root.appendQuietAttentionAtTurnBoundary(quiet.attentionID, quiet.content)
			if err != nil || deferred {
				t.Fatalf("appendQuietAttentionAtTurnBoundary = deferred:%t err:%v", deferred, err)
			}
			if err := controller.CompleteQuietAttention(quiet, true); err != nil {
				t.Fatalf("CompleteQuietAttention after fsync: %v", err)
			}
			select {
			case <-finalization.ready:
			default:
				t.Fatal("finalization remained blocked after quiet attention fsync")
			}
			if test.mode == delegateSettlementOrdinary {
				if _, err := controller.CompleteSettlement(finalization, nil); err != nil {
					t.Fatalf("CompleteSettlement after quiet fsync: %v", err)
				}
			}
			if _, err := controller.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "provider_failed"}); err != nil {
				t.Fatalf("FinishGeneration after quiet fsync: %v", err)
			}
			if got := pendingQuietAttention(t, root); len(got) != 1 || got[0] != quiet.attentionID {
				t.Fatalf("durable quiet attention after finalization = %#v, want %q", got, quiet.attentionID)
			}
		})
	}
}

func TestDelegateResourceSupervision_FinalizationRejectsLaterQuietAttention(t *testing.T) {
	tests := []struct {
		name string
		mode delegateSettlementMode
	}{
		{name: "ordinary", mode: delegateSettlementOrdinary},
		{name: "terminal", mode: delegateSettlementTerminal},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, controller, lease, clock := newStableQuietSupervisionHarness(t)
			clock.Advance(delegateQuietWindow)
			finalization, continueRun, err := controller.BeginRunFinalization(lease, test.mode, nil)
			if err != nil || continueRun || finalization == nil {
				t.Fatalf("BeginRunFinalization = claim:%#v continue:%t err:%v", finalization, continueRun, err)
			}
			quiet, err := controller.BeginQuietAttention(root, lease, clock.Now())
			if quiet != nil || !errors.Is(err, errDelegateTargetBusy) {
				t.Fatalf("BeginQuietAttention after finalization = claim:%#v err:%v, want target busy", quiet, err)
			}
		})
	}
}

func TestDelegateResourceSupervision_QuietAttentionClaimDrainsBeforeStopCompletion(t *testing.T) {
	root, controller, lease, clock := newStableQuietSupervisionHarness(t)
	clock.Advance(delegateQuietWindow)
	quiet, err := controller.BeginQuietAttention(root, lease, clock.Now())
	if err != nil || quiet == nil {
		t.Fatalf("BeginQuietAttention = %#v, %v", quiet, err)
	}
	finalization, continueRun, err := controller.BeginRunFinalization(lease, delegateSettlementTerminal, nil)
	if err != nil || continueRun || finalization == nil {
		t.Fatalf("BeginRunFinalization = claim:%#v continue:%t err:%v", finalization, continueRun, err)
	}
	select {
	case <-finalization.ready:
		t.Fatal("finalization became ready before admitted quiet attention completed")
	default:
	}
	result, _, _, err := controller.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := controller.Reconcile(emptyDelegateReconcileEvidence(controller)); err != nil {
		t.Fatalf("Reconcile with quiet claim: %v", err)
	}
	select {
	case <-result.done:
		t.Fatal("stop completed before its pre-admitted quiet claim drained")
	default:
	}
	deferred, err := root.appendQuietAttentionAtTurnBoundary(quiet.attentionID, quiet.content)
	if err != nil || deferred {
		t.Fatalf("appendQuietAttentionAtTurnBoundary = deferred:%t err:%v", deferred, err)
	}
	if err := controller.CompleteQuietAttention(quiet, true); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("CompleteQuietAttention after stop = %v, want stale lease after durable drain", err)
	}
	select {
	case <-finalization.ready:
	default:
		t.Fatal("finalization remained blocked after stopped quiet attention drained")
	}
	if _, err := controller.Reconcile(emptyDelegateReconcileEvidence(controller)); err != nil {
		t.Fatalf("Reconcile while finalization owns generation: %v", err)
	}
	select {
	case <-result.done:
		t.Fatal("stop completed before finalization recorded stopped outcome")
	default:
	}
	if _, err := controller.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration after quiet drain: %v", err)
	}
	if _, err := controller.Reconcile(emptyDelegateReconcileEvidence(controller)); err != nil {
		t.Fatalf("Reconcile after finalization: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop remained pending after quiet drain and stopped finalization")
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 || got[0] != quiet.attentionID {
		t.Fatalf("durable quiet attention after stop = %#v, want %q", got, quiet.attentionID)
	}
}

func TestDelegateControllerOrdinaryFinalizationAdoptsExactCoveringStop(t *testing.T) {
	root, controller, lease, clock := newStableQuietSupervisionHarness(t)
	clock.Advance(delegateQuietWindow)
	quiet, err := controller.BeginQuietAttention(root, lease, clock.Now())
	if err != nil || quiet == nil {
		t.Fatalf("BeginQuietAttention = %#v, %v", quiet, err)
	}
	result, _, _, err := controller.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}

	finalization, continueRun, err := controller.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil || continueRun || finalization == nil {
		t.Fatalf("BeginRunFinalization after covered stop = claim:%#v continue:%t err:%v", finalization, continueRun, err)
	}
	if finalization.mode != delegateSettlementTerminal {
		t.Fatalf("effective finalization mode = %d, want terminal stop", finalization.mode)
	}
	select {
	case <-finalization.ready:
		t.Fatal("stopped finalization became ready before admitted quiet attention completed")
	default:
	}
	if err := controller.CompleteQuietAttention(quiet, false); err != nil {
		t.Fatalf("CompleteQuietAttention: %v", err)
	}
	select {
	case <-finalization.ready:
	default:
		t.Fatal("stopped finalization remained blocked after quiet attention aborted")
	}
	if _, err := controller.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration after quiet drain: %v", err)
	}
	if _, err := controller.Reconcile(emptyDelegateReconcileEvidence(controller)); err != nil {
		t.Fatalf("Reconcile after stopped finalization: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop remained pending after its exact generation finalized")
	}
	controller.mu.Lock()
	aggregate := controller.durable[lease.delegateID]
	live := controller.live[lease.delegateID]
	stop := controller.stop
	controller.mu.Unlock()
	if aggregate == nil || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("durable outcome = %#v, want stopped", aggregate)
	}
	if live == nil || live.binding != nil || stop != nil {
		t.Fatalf("released state = live:%#v stop:%#v, want no binding or active stop", live, stop)
	}
}

func TestDelegateControllerOrdinaryFinalizationRetainsModeWhenItPrecedesStop(t *testing.T) {
	root, controller, lease, clock := newStableQuietSupervisionHarness(t)
	clock.Advance(delegateQuietWindow)
	quiet, err := controller.BeginQuietAttention(root, lease, clock.Now())
	if err != nil || quiet == nil {
		t.Fatalf("BeginQuietAttention = %#v, %v", quiet, err)
	}
	finalization, continueRun, err := controller.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil || continueRun || finalization == nil {
		t.Fatalf("BeginRunFinalization before stop = claim:%#v continue:%t err:%v", finalization, continueRun, err)
	}
	result, _, _, err := controller.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if finalization.mode != delegateSettlementOrdinary {
		t.Fatalf("effective finalization mode = %d, want ordinary winner", finalization.mode)
	}
	if err := controller.CompleteQuietAttention(quiet, false); err != nil {
		t.Fatalf("CompleteQuietAttention: %v", err)
	}
	if _, err := controller.CompleteSettlement(finalization, nil); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("CompleteSettlement after stop = %v, want target busy", err)
	}
	if _, err := controller.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration after quiet drain: %v", err)
	}
	if _, err := controller.Reconcile(emptyDelegateReconcileEvidence(controller)); err != nil {
		t.Fatalf("Reconcile after stopped finalization: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop remained pending after ordinary finalization winner drained")
	}
}

func TestDelegateResourceSupervision_StopBeforeOrdinaryFinalizationDrainsQuietAttention(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		close(entered)
		<-release
		return agenttest.FinalResponse("ordinary result before covered stop")
	}})
	root := restoreSupervisionRoot(t, fixture, nil)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	child := root.subagents.get(fixture.childID)
	if child == nil || child.sess == nil {
		t.Fatalf("stable child %q was not tracked", fixture.childID)
	}
	lease := delegateLease{delegateID: fixture.delegateID, generation: 1}
	type boundaryResult struct {
		quiet *delegateQuietAttentionClaim
		stop  delegateStopResult
		err   error
	}
	boundary := make(chan boundaryResult, 1)
	var boundaryOnce sync.Once
	updateSessionTestConfig(child.sess, func(cfg *testConfig) {
		cfg.subagentBeforeSettlement = func(*subagent) {
			boundaryOnce.Do(func() {
				root.delegateController.mu.Lock()
				live := root.delegateController.live[lease.delegateID]
				activityAt := live.activityAt
				root.delegateController.mu.Unlock()
				quiet, err := root.delegateController.BeginQuietAttention(root, lease, activityAt.Add(delegateQuietWindow))
				if err != nil || quiet == nil {
					boundary <- boundaryResult{err: fmt.Errorf("BeginQuietAttention = %#v, %w", quiet, err)}
					return
				}
				stop, _, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.delegateRootSessionID), lease.delegateID)
				boundary <- boundaryResult{quiet: quiet, stop: stop, err: err}
			})
		}
	})
	close(release)
	observed := <-boundary
	if observed.err != nil {
		t.Fatalf("stop-before-finalization boundary: %v", observed.err)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	root.delegateController.mu.Lock()
	stop := root.delegateController.stop
	root.delegateController.mu.Unlock()
	if stop == nil || stop.requestSeq != observed.stop.requestSeq {
		t.Fatalf("active stop = %#v, want request %d", stop, observed.stop.requestSeq)
	}

	select {
	case <-done:
		root.delegateController.mu.Lock()
		_, active := stop.active[lease]
		live := root.delegateController.live[lease.delegateID]
		bindingRetained := live != nil && live.binding != nil && live.binding.Lease() == lease
		root.delegateController.mu.Unlock()
		if err := root.delegateController.CompleteQuietAttention(observed.quiet, false); err != nil {
			t.Fatalf("cleanup CompleteQuietAttention: %v", err)
		}
		if _, err := root.delegateController.FinishGeneration(lease, delegateFinish{}); err != nil {
			t.Fatalf("cleanup FinishGeneration: %v", err)
		}
		if _, err := root.delegateController.Reconcile(emptyDelegateReconcileEvidence(root.delegateController)); err != nil {
			t.Fatalf("cleanup Reconcile: %v", err)
		}
		t.Fatalf("ordinary runner exited before quiet completion; stop active = %t, binding retained = %t", active, bindingRetained)
	case <-stop.progress:
	}
	select {
	case <-done:
		t.Fatal("ordinary runner exited after claiming the stop but before quiet completion")
	default:
	}
	if err := root.delegateController.CompleteQuietAttention(observed.quiet, false); err != nil {
		t.Fatalf("CompleteQuietAttention: %v", err)
	}
	<-done
	if _, err := root.delegateController.Reconcile(emptyDelegateReconcileEvidence(root.delegateController)); err != nil {
		t.Fatalf("Reconcile after stopped finalization: %v", err)
	}
	select {
	case <-observed.stop.done:
	default:
		t.Fatal("stop remained pending after runner drained quiet attention")
	}
	assertStableSupervisionOutcome(t, root, fixture.delegateID, delegatestore.OutcomeStopped)
}

func TestDelegateResourceSupervision_RestartStartsNoWatchdogOrProvider(t *testing.T) {
	clock := agenttest.NewFakeClock()
	controller, path := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, controller, "dlg_target", "")
	if err := controller.store.Close(); err != nil {
		t.Fatalf("close controller store: %v", err)
	}
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen delegate store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: "root-session",
		now:           clock.Now,
	}); err != nil {
		t.Fatalf("reopen controller: %v", err)
	}
	clock.Advance(24 * time.Hour)
	if clock.BlockedCount() != 0 {
		t.Fatalf("restart armed %d watchdog/provider waiters", clock.BlockedCount())
	}
}

type stableSubagentStopObservation struct {
	providerRequests    int
	hookRuns            int
	continuationSawHook bool
	output              string
}

func runStableSubagentStopHook(t *testing.T, blocking bool) stableSubagentStopObservation {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "subagent-stop-runs")
	decision := `{}`
	if blocking {
		decision = `{"decision":"block","reason":"address hook feedback"}`
	}
	pluginDir := writeStableSubagentStopPlugin(t, marker, decision)
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.PluginDirs = []string{pluginDir}
		// The hook appends to a persistent marker, so this is intentionally a
		// mutating fixture rather than a read-only role.
		descriptor.ToolNameCeiling = append(descriptor.ToolNameCeiling, "write_file")
	})
	continuationSawHook := false
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("initial result") },
	})
	if blocking {
		fixture.adapter.appendSteps(func(llm.Request) llm.Response {
			_, err := os.Stat(marker)
			continuationSawHook = err == nil
			return agenttest.FinalResponse("continued after hook")
		})
	}
	root := restoreSupervisionRoot(t, fixture, nil)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
	abortUnpersistedDelegateOutcome(t, outcome)
	if outcome.result.Err != nil {
		t.Fatalf("stable hook run: %v", outcome.result.Err)
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read hook marker: %v", err)
	}
	return stableSubagentStopObservation{
		providerRequests:    supervisionRequestCount(fixture.adapter),
		hookRuns:            len(strings.Fields(string(raw))),
		continuationSawHook: continuationSawHook,
		output:              outcome.result.Output,
	}
}

func writeStableSubagentStopPlugin(t *testing.T, marker, decision string) string {
	t.Helper()
	pluginDir := makePluginDir(t, "task7-supervision")
	hooksDir := filepath.Join(pluginDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	command := "printf 'run\\n' >> " + shellquote.Literal(marker) + "; printf '%s' " + shellquote.Literal(decision)
	payload := map[string]any{"hooks": map[string]any{"SubagentStop": []any{map[string]any{
		"matcher": "*",
		"hooks":   []any{map[string]any{"type": "command", "command": command}},
	}}}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return pluginDir
}

// configure, when given, adjusts the restore config after its defaults.
func restoreSupervisionRoot(t *testing.T, fixture coldDelegateFixture, clock *agenttest.FakeClock, configure ...func(*RestoreSessionConfig)) *Session {
	t.Helper()
	restore := RestoreSessionConfig{
		StateDir:    fixture.stateDir,
		ForceRealIO: true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(fixture.workspace),
			// The supervision suite's subject is the warm attention-drive
			// machinery itself — a deliberately retained runtime under an
			// explicit in-process mode — not the idle retention policy the
			// default exercises.
			disableDelegateIdleRelease: true,
		},
	}
	for _, change := range configure {
		change(&restore)
	}
	if clock != nil {
		restore.clock = clock
	}
	root, err := RestoreSessionFromMetaWithConfig(
		fixture.client,
		fixture.profile,
		execenv.NewLocalExecutionEnvironment(fixture.workspace),
		fixture.meta,
		restore,
	)
	if err != nil {
		t.Fatalf("restore supervision root: %v", err)
	}
	t.Cleanup(root.Close)
	return root
}

// serveSupervisionRootWakes stands in for the server's input loop on the
// root (serve.go's SetNotifyFunc): a wake is coalesced into a one-slot
// channel, and each one runs the root's stable delegate attention drive, the
// first thing the root's notification turn does (acceptNotificationInput).
// Attention whose child-side drive was refused falls back to that drive
// through two root wakes: the one releaseFinalizationLocked sends when a
// finished generation is released with attention still owed, and the root's
// retry (retryDelegateAttentionLater). A root nothing wakes leaves it undriven
// (TestSupervisionRootDrivesAttentionTheChildDropped). Tests that call
// drivePendingDelegateAttention or run root turns themselves don't call
// this. The loop stops before the root closes, since cleanups run
// last-registered first.
func serveSupervisionRootWakes(t *testing.T, root *Session) {
	t.Helper()
	wakes := make(chan struct{}, 1)
	stop := make(chan struct{})
	stopped := make(chan struct{})
	root.SetNotifyFunc(func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
	})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case <-wakes:
				root.drivePendingDelegateAttention()
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-stopped
	})
}

// waitForStableSupervisionRun blocks until the stable child owes no more
// supervision work: no run, drive turn, or finalization is live, and no
// delegate attention is still waiting for a run to be dispatched.
//
// It cannot simply join the child's completion channel. That channel is
// REPLACED (resetSubagentForRunLocked) at the start of every run, so the
// channel current when this helper is entered can still be the PREVIOUS run's:
// arming attention only notifies, and the drive that notify triggers is
// refused while the prior run is still running or finalizing, and is deferred
// to a retry while the controller still holds the prior generation. Joining
// that stale channel returns while the awaited run is only starting, so a
// caller that then reads the delegate event log sees the PRIOR generation's
// run-finished record.
func waitForStableSupervisionRun(t *testing.T, root *Session, childID string) {
	t.Helper()
	sub := root.subagents.get(childID)
	if sub == nil {
		t.Fatalf("stable child %q was not tracked", childID)
	}
	if refusal := stableSupervisionEntryRefusal(sub, childID); refusal != "" {
		t.Fatalf("%s", refusal)
	}
	desc := fmt.Sprintf("stable child %q supervision to quiesce", childID)
	// why is the last check that refused; a timeout reports it with the state
	// behind it, since the hang this guards against has only shown on CI.
	// Only the wait's own timeout reports: a failure from earlier in the test
	// is not this wait's.
	var why string
	failedBefore := t.Failed()
	defer func() {
		if !failedBefore && t.Failed() {
			t.Logf("last refusal: %s; state: %s", why, stableSupervisionState(root, sub))
		}
	}()
	testwait.Until(t, desc, func() bool {
		why = stableSupervisionRefusal(sub)
		return why == ""
	})
}

// stableSupervisionEntryRefusal is waitForStableSupervisionRun's entry
// precondition: it returns the fatal message when sub positively has no
// completion channel to wait on, or "" when the channel is present or when
// sub.mu is busy.
//
// The read is non-blocking. waitForStableSupervisionRun makes it before it
// enters its 30s bounded poll, so a blocking sub.mu.Lock() here would wait on a
// stall that holds sub.mu, keeping the wait from ever reaching its poll — and
// so from ever firing the bound and the #4513 timeout report that runs only
// after it — the same class #4548 removed from the poll predicate. A busy
// sub.mu observes neither presence nor absence, so it returns "" and falls
// through to the poll, whose predicate re-TryLocks sub.mu and refuses
// ("subagent lock busy") for as long as it stays held; a busy source therefore
// keeps the wait waiting and can never be read as a present channel or as a
// missing one. The fatal is returned only after positively observing
// sub.done == nil under its own lock. sub.done is nil only until the child's
// first run starts — a cold-restored record is built without a runner channel,
// and a run start assigns a fresh one (resetSubagentForRunLocked) — and it is
// never nilled once assigned, so the fatal is reachable only for a child that
// has not run in this process.
func stableSupervisionEntryRefusal(sub *subagent, childID string) string {
	if !sub.mu.TryLock() {
		return ""
	}
	channel := sub.done
	sub.mu.Unlock()
	if channel != nil {
		return ""
	}
	return fmt.Sprintf("stable child %q has no completion channel", childID)
}

// stableSupervisionRefusal is the first stage of stable child supervision
// still holding sub, as waitForStableSupervisionRun reads them, or "" once
// all are quiet.
//
// Every source is read with TryLock: a source production holds is, by
// definition, not quiesced, so a busy lock REFUSES (keeps the wait waiting)
// rather than blocking. testwait.Until calls this inline, so a blocking read
// would keep the wait's bound from ever being reached; a busy read always
// returns before the deadline check is skipped again. The predicate returns ""
// only after positively observing every stage under its own lock, so a busy
// lock can only add a refusal — it can never turn an unquiesced run into a
// quiesced one.
func stableSupervisionRefusal(sub *subagent) string {
	// sub.sess is assigned once, at subagent creation, and never reassigned
	// (delegate_restore_idle.go's cold restore and subagents.go's start), so an
	// unlocked read cannot race a writer; stableSupervisionState reads it the
	// same way.
	sess := sub.sess
	if !sub.mu.TryLock() {
		return "subagent lock busy"
	}
	closed := sub.closed
	sub.mu.Unlock()
	// Dispatching an armed attention hands the work along a chain of
	// states, and no single one of them covers the whole chain: an arm
	// awaiting retry, attention pending with no reservation yet, a
	// reservation that has consumed the pending id but not yet committed,
	// an open generation whose run goroutine has not started, and finally
	// the child's own run flags. Each stage is entered before its
	// predecessor is left, so reading them in dispatch order means work
	// that races past one read is caught by a later one.
	if sess != nil && !closed {
		if refusal := stableSupervisionAttentionRefusal(sess); refusal != "" {
			return refusal
		}
	}
	if !sub.mu.TryLock() {
		return "subagent lock busy"
	}
	done := sub.done
	live := sub.running || sub.driving || sub.finalizing
	sub.mu.Unlock()
	if live || done == nil {
		return fmt.Sprintf("child live=%t completion channel=%t", live, done != nil)
	}
	select {
	case <-done:
	default:
		return "completion channel open"
	}
	if sess != nil {
		// The session namer is the last stage: a run launches it and it
		// can outlive the run, taking the session lock to name and save
		// the session.
		if !sess.mu.TryLock() {
			return "session lock busy"
		}
		naming := sess.naming.Status().Pending
		sess.mu.Unlock()
		if naming != 0 {
			return fmt.Sprintf("%d session namer runs pending", naming)
		}
	}
	return ""
}

// stableSupervisionAttentionRefusal reads sess's attention stages — an arm
// awaiting retry, attention pending in the store queue, a start reservation
// that has picked its row but not yet committed, and the controller's open run
// — without waiting on any lock, refusing when a source is busy. It mirrors what
// the predicate read through the Session helpers
// (hasPendingDelegateAttentionArmRetry, pendingDelegateAttentionIDs) and through
// the controller's reservation records, which take these locks blocking and so
// could hold the predicate past its bound.
func stableSupervisionAttentionRefusal(sess *Session) string {
	// The arm-retry ids and the pending-attention fold are both read under
	// attentionMu (which also guards the fold cursor); reading them together
	// under one TryLock is a snapshot at least as strong as the two separate
	// blocking reads it replaces, so it can never read quiesced where they
	// would have refused.
	if !sess.attentionMu.TryLock() {
		return "attention lock busy"
	}
	if len(sess.delegateAttentionArmIDs) != 0 {
		sess.attentionMu.Unlock()
		return "attention arm retry pending"
	}
	pending, busy, err := stableSupervisionPendingAttentionLocked(sess)
	sess.attentionMu.Unlock()
	if busy {
		return "session lock busy"
	}
	if err != nil || len(pending) != 0 {
		return fmt.Sprintf("pending attention %v (err %v)", pending, err)
	}
	controller, delegateID := sess.delegateController, sess.owningDelegateID
	if controller == nil || delegateID == "" {
		return ""
	}
	if !controller.mu.TryLock() {
		return "controller lock busy"
	}
	reserved := stableSupervisionReservedAttentionIDLocked(controller, sess)
	aggregate := controller.durable[delegateID]
	runOpen := aggregate != nil && aggregate.CurrentRunOpen
	// A finished generation whose finalize tail hasn't reported
	// quiescence still holds the delegate: it takes no start yet.
	live := controller.live[delegateID]
	finalizing := live != nil && live.finalizing != nil
	controller.mu.Unlock()
	if reserved != "" {
		return "attention reserved"
	}
	if runOpen || finalizing {
		return fmt.Sprintf("controller runOpen=%t finalizing=%t", runOpen, finalizing)
	}
	return ""
}

// stableSupervisionPendingAttentionLocked lists sess's durable pending attention
// ids, mirroring pendingDelegateAttentionIDs -> delegateAttentionFoldLocked. The
// caller holds sess.attentionMu, which guards the fold cursor
// (Session.attentionFoldCursor) that attentionfold.Read reads. It keeps
// delegateAttentionFoldLocked's early return: no ready transcript, session id,
// or state dir reads as no pending attention. A busy sess.mu — whose fields the
// fold needs to locate the transcript — is reported busy so the caller refuses
// rather than reading a path it could not observe.
func stableSupervisionPendingAttentionLocked(sess *Session) ([]string, bool, error) {
	if !sess.mu.TryLock() {
		return nil, true, nil
	}
	controller := sess.delegateController
	delegateID := sess.owningDelegateID
	sess.mu.Unlock()
	if controller == nil || delegateID == "" {
		return nil, false, nil
	}
	// The delegatestore queue is the authority for child pending attention:
	// only unheld rows are runnable, so only they can keep supervision
	// waiting. A held row is durable but quiet.
	if !controller.mu.TryLock() {
		return nil, true, nil
	}
	aggregate := controller.durable[delegateID]
	var pending []string
	if aggregate != nil {
		for _, row := range aggregate.PendingAttention {
			if row.HeldThrough == 0 {
				pending = append(pending, row.AttentionID)
			}
		}
	}
	controller.mu.Unlock()
	slices.Sort(pending)
	return pending, false, nil
}

// stableSupervisionReservedAttentionIDLocked reads the controller's start
// reservation while c.mu is held, since the predicate cannot take c.mu
// blocking. It routes through runtimeOwnerLocked and keeps the same three
// guards — the record's delegate id matches, its trigger is TriggerAttention,
// and its runtime is this session — so a reservation of another kind for the
// same delegate does not read as reserved.
func stableSupervisionReservedAttentionIDLocked(c *delegateTreeController, runtime *Session) string {
	delegateID, _, err := c.runtimeOwnerLocked(runtime)
	if err != nil || delegateID == "" {
		return ""
	}
	for _, record := range c.reservations {
		if record != nil && record.delegateID == delegateID && record.trigger == delegatestore.TriggerAttention && record.runtime == runtime {
			return record.attentionID
		}
	}
	return ""
}

// stableSupervisionState renders the controller, root and child state a
// supervision quiescence wait reads, for its timeout report. The report runs
// after the wait's bound has already fired, so it must print whatever it can
// read without waiting: every source is taken with TryLock, a source that is
// busy renders its "<source>_lock_busy" marker in place of the fields behind it,
// and each source is taken once, released before the next. A report that waits
// on the lock it reports on turns a did-not-quiesce failure into a hang, which
// is the opposite of what it exists for.
//
// The trailing childGates{...} line cannot call the live gate accessors —
// childStopGated, childFatalRunGated, childDrainAbandoned, childDrainGracePending
// and childCommittedSendStart — because the first three take c.mu through
// directDelegateForChildSession, and the fatal-run gate takes the subagent
// registry's mu through getSub and then sub.mu. Each gate is instead rendered
// from the TryLocked source that already printed its fields, and each predicate
// names the accessor it mirrors, so a change there shows up here as a drift.
func stableSupervisionState(root *Session, sub *subagent) string {
	// sub.sess is assigned once, at subagent creation (delegate_restore_idle.go's cold
	// restore and subagents.go's start), and never reassigned, so an unlocked read
	// cannot race a writer.
	sess := sub.sess
	if sess == nil || sess.delegateController == nil {
		return "child has no session or controller"
	}
	c := sess.delegateController
	owner := sess.owningDelegateID
	id := sess.id
	stop, drainAbandoned, drainGrace := "controller_lock_busy", "controller_lock_busy", "controller_lock_busy"
	var b strings.Builder
	if c.mu.TryLock() {
		if agg := c.durable[owner]; agg != nil {
			fmt.Fprintf(&b, "aggregate{gen=%d phase=%v open=%v needs=%v} ", agg.Generation, agg.Phase, agg.CurrentRunOpen, agg.NeedsAttention)
		}
		if live := c.live[owner]; live != nil {
			fmt.Fprintf(&b, "live{binding=%v finalizing=%v recovery=%v} ", live.binding != nil, live.finalizing != nil, live.recoveryRequired)
		}
		if st := c.attention[owner]; st != nil {
			fmt.Fprintf(&b, "attention{wake=%v parked=%v restoreFailures=%d turn=%d} ", c.delegateAttentionWakeIDsLocked(owner), st.parked, st.restoreFailures, st.driveTurn)
		}
		fmt.Fprintf(&b, "reservations=%d eligible=%v delivery=%v ", len(c.reservations), c.delegateAttentionWakeEligibleLocked(owner), c.hasDeliveryWorkForOwnerLocked(owner))
		row, ok := stableSupervisionDirectRowLocked(c, root, id)
		c.mu.Unlock()
		// childStopGated: ok && delegateRowStopGated(row).
		stop = strconv.FormatBool(ok && delegateRowStopGated(row))
		if root.delegateDrain.TryLock() {
			abandoned := ok && root.delegateDrain.AbandonedAtGenerationLocked(id, row.generation)
			pending := ok && root.delegateDrain.GracePendingLocked(id, row.drainRow())
			root.delegateDrain.Unlock()
			drainAbandoned = strconv.FormatBool(abandoned)
			drainGrace = strconv.FormatBool(pending)
		} else {
			drainAbandoned, drainGrace = "drain_lock_busy", "drain_lock_busy"
		}
	} else {
		b.WriteString("controller_lock_busy ")
	}
	if root.attentionMu.TryLock() {
		fmt.Fprintf(&b, "rootRetry{active=%v delay=%v} ", root.stableAttentionRetry.Active(), root.stableAttentionRetry.Delay())
		root.attentionMu.Unlock()
	} else {
		b.WriteString("attention_lock_busy ")
	}
	fatalRun := "subagent_lock_busy"
	if sub.mu.TryLock() {
		fmt.Fprintf(&b, "sub{running=%v driving=%v finalizing=%v dispose=%v closed=%v fatal=%v status=%v} ", sub.running, sub.driving, sub.finalizing, sub.disposeGated, sub.closed, sub.fatalRunGated, sub.status)
		// childFatalRunGated: getSub(id).fatalRunGated. The report reads the passed
		// sub, so it never takes the subagent registry's mu.
		fatalRun = strconv.FormatBool(sub.fatalRunGated)
		sub.mu.Unlock()
	} else {
		b.WriteString("subagent_lock_busy ")
	}
	if root.mu.TryLock() {
		fmt.Fprintf(&b, "root{state=%v} ", root.state)
		root.mu.Unlock()
	} else {
		b.WriteString("root_lock_busy ")
	}
	if sess.mu.TryLock() {
		fmt.Fprintf(&b, "child{state=%v} ", sess.state)
		sess.mu.Unlock()
	} else {
		b.WriteString("session_lock_busy ")
	}
	committedSend := "send_start_lock_busy"
	if root.childCommittedSendMu.TryLock() {
		// childCommittedSendStart: childCommittedSendChildren[id] present.
		_, held := root.childCommittedSendChildren[id]
		root.childCommittedSendMu.Unlock()
		committedSend = strconv.FormatBool(held)
	}
	fmt.Fprintf(&b, "childGates{stop=%s fatalRun=%s drainAbandoned=%s drainGrace=%s committedSend=%s}", stop, fatalRun, drainAbandoned, drainGrace, committedSend)
	return b.String()
}

// stableSupervisionDirectRowLocked captures the direct stable delegate row for
// childSessionID while c.mu is held. It mirrors directDelegateForChildSession
// — snapshotsForChildSession's filter over c.durable
// (delegate_tree_controller.go) plus delegateRowVisibleTo's pick — which the
// report cannot call because that accessor would re-take c.mu.
func stableSupervisionDirectRowLocked(c *delegateTreeController, root *Session, childSessionID string) (delegateSnapshot, bool) {
	ids := make([]string, 0)
	for id, agg := range c.durable {
		if agg != nil && agg.Descriptor.ChildSessionID == childSessionID {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, row := range c.captureDelegateSnapshotsLocked(ids) {
		if delegateRowVisibleTo(root, row.parentID, row.descriptor.OwnerSessionID, row.descriptor.VisibleSessionID) {
			return row, true
		}
	}
	return delegateSnapshot{}, false
}

func TestDelegateResourceCreate_IsolationFailurePublishesNothing(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	wantErr := errors.New("injected sandbox isolation failure")
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "sandbox_resolve" {
			return wantErr
		}
		return nil
	}

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "remain unpublished",
		Sandbox:             "workspace-write",
		DelegationAllowance: new(0),
	})
	if !errors.Is(result.Err, wantErr) {
		t.Fatalf("createDelegate error = %v, want isolation failure", result.Err)
	}
	root.delegateController.mu.Lock()
	defer root.delegateController.mu.Unlock()
	if len(root.delegateController.durable) != 0 || len(root.delegateController.live) != 0 || len(root.delegateController.reservations) != 0 {
		t.Fatalf("isolation failure published controller state: durable=%#v live=%#v reservations=%#v", root.delegateController.durable, root.delegateController.live, root.delegateController.reservations)
	}
	if root.delegateController.turnsInUse != 0 {
		t.Fatalf("isolation failure retained turn capacity = %d", root.delegateController.turnsInUse)
	}
}

func TestDelegateResourceCreate_StableIdentityCommitsBeforeRuntimeLaunch(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	wantErr := errors.New("injected child construction failure")
	var committedID string
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point != "new_session" {
			return nil
		}
		root.delegateController.mu.Lock()
		defer root.delegateController.mu.Unlock()
		for id, aggregate := range root.delegateController.durable {
			if aggregate != nil && aggregate.CurrentRunOpen && aggregate.Generation == 1 {
				committedID = id
			}
		}
		return wantErr
	}

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "commit before construction",
		DelegationAllowance: new(0),
	})
	if !errors.Is(result.Err, wantErr) {
		t.Fatalf("createDelegate error = %v, want construction failure", result.Err)
	}
	if committedID == "" {
		t.Fatal("child construction began before a stable delegate generation was durable")
	}
	if result.DelegateID != committedID {
		t.Fatalf("returned delegate ID = %q, want committed stable ID %q", result.DelegateID, committedID)
	}
}

func TestDelegateResourceCreate_CommittedUpdatePrecedesConstruction(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	constructorEntered := make(chan struct{})
	releaseConstructor := make(chan struct{})
	createDone := make(chan delegateResult, 1)
	wantErr := errors.New("injected constructor barrier failure")
	var updatesMu sync.Mutex
	var updates []delegateUpdatePlan
	root.delegateController.mu.Lock()
	root.delegateController.emitUpdate = func(plan delegateUpdatePlan) {
		updatesMu.Lock()
		updates = append(updates, plan)
		updatesMu.Unlock()
	}
	root.delegateController.mu.Unlock()
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point != "new_session" {
			return nil
		}
		close(constructorEntered)
		<-releaseConstructor
		return wantErr
	}

	go func() {
		createDone <- root.createDelegate(context.Background(), delegateArgs{
			Task:                "publish before construction",
			DelegationAllowance: new(0),
		})
	}()
	<-constructorEntered
	updatesMu.Lock()
	var committed delegateUpdatePlan
	if len(updates) != 0 {
		committed = updates[0]
	}
	updatesMu.Unlock()
	close(releaseConstructor)
	result := <-createDone
	if !errors.Is(result.Err, wantErr) {
		t.Fatalf("createDelegate error = %v, want constructor failure", result.Err)
	}
	if len(committed.rows) != 1 {
		t.Fatalf("stable updates before construction = %#v, want one committed row", committed.rows)
	}
	row := committed.rows[0]
	if row.id != result.DelegateID || row.phase != delegatestore.PhaseRunning || row.lifecycle != delegateLifecycleRunning || !row.resumable {
		t.Fatalf("committed update = %#v, want running resumable delegate %q", row, result.DelegateID)
	}
	aggregate := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID)
	if aggregate.Phase != delegatestore.PhaseClosed || aggregate.Resumable {
		t.Fatalf("post-construction-failure aggregate = %#v, want closed and not resumable", aggregate)
	}
	if committed.rows[0].phase != delegatestore.PhaseRunning || !committed.rows[0].resumable {
		t.Fatalf("captured committed update changed after later failure: %#v", committed.rows[0])
	}
}

func TestDelegateResourceCreate_PostCommitConstructionFailureClosesResumability(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	wantErr := errors.New("injected permanent child construction failure")
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "new_session" {
			return wantErr
		}
		return nil
	}

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "fail after commit",
		DelegationAllowance: new(0),
	})
	if !errors.Is(result.Err, wantErr) {
		t.Fatalf("createDelegate error = %v, want construction failure", result.Err)
	}
	aggregate := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID)
	if aggregate.Phase != delegatestore.PhaseClosed || aggregate.CurrentRunOpen || aggregate.Resumable {
		t.Fatalf("post-commit failure aggregate = %#v, want closed and not resumable", aggregate)
	}
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "construction_failed" {
		t.Fatalf("post-commit failure outcome = %#v, want failed/construction_failed", aggregate.LatestOutcome)
	}
	if aggregate.NotResumableReason != "construction_failed" {
		t.Fatalf("not-resumable reason = %q, want construction_failed", aggregate.NotResumableReason)
	}
	journal, err := ReadDelegateFamilyJournal(t.Context(), root.cfg.StateDir, root.ID())
	if err != nil || journal.Torn || len(journal.Edges) != 1 || journal.Edges[0].DelegateID != result.DelegateID || !journal.Edges[0].InitialConstructionFailed {
		t.Fatalf("failed construction on disk: %+v, %v", journal, err)
	}
}

func TestDelegateResourceCreate_RegisteredPostCommitFailureRetainsStableIdentityWithinMinimumLimit(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	root.reg.OverrideLimits(map[string]schema.ToolOutputLimit{
		"delegate": {MaxChars: 1, Strategy: schema.TruncTail},
	})
	enforceJobToolJSONLimits(root.reg)
	registered := root.reg.Get("delegate")
	if registered == nil || registered.Limit.MaxChars != jobToolResultMinJSONChars {
		t.Fatalf("registered delegate output limit = %#v, want enforced minimum %d", registered, jobToolResultMinJSONChars)
	}

	wantErr := errors.New(strings.Repeat("oversized post-commit construction diagnostic ", 200))
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "new_session" {
			return wantErr
		}
		return nil
	}
	raw, err := json.Marshal(map[string]any{"prompt": "retain stable identity after oversized construction failure"})
	if err != nil {
		t.Fatal(err)
	}
	call := root.reg.ExecuteCall(context.Background(), root.currentEnv(), llm.ToolCallData{
		ID:        "task6-bounded-postcommit-failure",
		Name:      "delegate",
		Arguments: raw,
	})
	if call.IsError {
		t.Fatalf("registered post-commit failure returned transport error: %s", call.Output)
	}
	resultJSON := toolResultJSON(call)
	if got := utf8.RuneCount(resultJSON); got > jobToolResultMinJSONChars {
		t.Fatalf("registered post-commit result length = %d, want <= %d", got, jobToolResultMinJSONChars)
	}
	var result delegateCreateResult
	if err := json.Unmarshal(resultJSON, &result); err != nil {
		t.Fatalf("decode registered post-commit result %q: %v", resultJSON, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(resultJSON, &fields); err != nil {
		t.Fatalf("decode registered post-commit result fields: %v", err)
	}
	if _, exists := fields["error"]; exists {
		t.Fatalf("bounded post-commit result retained oversized error diagnostic: %#v", fields)
	}

	aggregate := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID)
	if aggregate.Phase != delegatestore.PhaseClosed || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "construction_failed" || aggregate.Resumable {
		t.Fatalf("durable post-commit failure = %#v, want closed failed/construction_failed/not resumable", aggregate)
	}
	if result.DelegateID == "" || result.DelegateID != aggregate.DelegateID {
		t.Fatalf("registered delegate_id = %q, durable aggregate = %q", result.DelegateID, aggregate.DelegateID)
	}
	if result.ChildSessionID != aggregate.Descriptor.ChildSessionID {
		t.Fatalf("registered child_session_id = %q, durable descriptor = %q", result.ChildSessionID, aggregate.Descriptor.ChildSessionID)
	}
	if result.Type != jobstore.DelegateResourceType {
		t.Fatalf("registered type = %q, want delegate", result.Type)
	}
	if result.Status != string(delegateLifecycleIdle) || result.Reason != aggregate.LatestOutcome.Reason {
		t.Fatalf("registered lifecycle/reason = %q/%q, want idle with durable reason from %#v", result.Status, result.Reason, aggregate.LatestOutcome)
	}
	if result.Resumable == nil || *result.Resumable != aggregate.Resumable {
		t.Fatalf("registered resumability = %#v, durable resumability = %t", result.Resumable, aggregate.Resumable)
	}
	if result.TranscriptRef == "" || result.TranscriptRef != aggregate.Descriptor.TranscriptRef {
		t.Fatalf("registered transcript_ref = %q, durable descriptor = %q", result.TranscriptRef, aggregate.Descriptor.TranscriptRef)
	}
	wantModel := aggregate.Descriptor.ResolvedProfileID + "/" + aggregate.Descriptor.ResolvedModel
	if result.Model != wantModel {
		t.Fatalf("registered bounded model = %q, want retained diagnostic %q", result.Model, wantModel)
	}
}

func TestDelegateResourceCreate_RegisteredResultPreservesWorktreeAndModelFallbackWarning(t *testing.T) {
	cfg := worktreeTestSessionConfig()
	cfg.testOnly.minimalWorktreeToolRegistry = false
	r := newWorktreeRepoWithConfig(t, cfg)
	r.s.plugins.agents = map[string]plugin.Agent{
		"reviewer": {
			Name:       "reviewer",
			Model:      "gpt-4.1-nano",
			PluginName: "test-plugin",
		},
	}
	selection, err := r.s.selectSubagentModel(context.Background(), "", "reviewer")
	if err != nil {
		t.Fatalf("select fallback model: %v", err)
	}
	if selection.warning == nil {
		t.Fatal("fixture did not produce a model fallback warning")
	}

	call := r.s.reg.ExecuteCall(context.Background(), r.s.currentEnv(), llm.ToolCallData{
		ID:   "registered-create-metadata",
		Name: "delegate",
		Arguments: json.RawMessage(`{
			"prompt":"preserve creation metadata",
			"agent_type":"reviewer",
			"isolation":"worktree"
		}`),
	})
	if call.IsError {
		t.Fatalf("registered worktree delegate create: %s", call.Output)
	}
	var state map[string]any
	if err := json.Unmarshal(toolResultJSON(call), &state); err != nil {
		t.Fatalf("decode registered create metadata: %v", err)
	}
	delegateID, _ := state["delegate_id"].(string)
	if delegateID == "" {
		t.Fatalf("registered create omitted delegate_id: %#v", state)
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, delegateID)
	worktree, ok := state["worktree"].(map[string]any)
	if !ok || worktree["path"] != aggregate.Descriptor.WorkingDir || worktree["branch"] != delegateID || worktree["head_sha"] != r.head || worktree["ahead_commits"] != float64(0) || worktree["dirty"] != false {
		t.Fatalf("registered create worktree = %#v, descriptor=%#v base=%q", state["worktree"], aggregate.Descriptor, r.head)
	}
	if got := state["warnings"]; !reflect.DeepEqual(got, []any{selection.warning.Message}) {
		t.Fatalf("registered create warnings = %#v, want [%q]", got, selection.warning.Message)
	}
}
