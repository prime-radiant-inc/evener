package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// Slice 2 of #5681/#7467: the delegatestore queue is the single authority for
// child-delegate pending attention, the row is consumed only when a settled
// request presents it, and a stop that lands before presentation leaves a
// durable hold rather than a transcript mirror.

func pendingAttentionRowsForTest(t *testing.T, c *delegateTreeController, delegateID string) []delegatestore.PendingAttention {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		t.Fatalf("delegate %q is absent from the durable state", delegateID)
	}
	return append([]delegatestore.PendingAttention(nil), aggregate.PendingAttention...)
}

func needsAttentionForTest(t *testing.T, c *delegateTreeController, delegateID string) bool {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		t.Fatalf("delegate %q is absent from the durable state", delegateID)
	}
	return aggregate.NeedsAttention
}

// presentAttentionIDsForTest settles one full-history request carrying all ids.
func presentAttentionIDsForTest(sess *Session, ids ...string) {
	turns := make([]schema.Turn, len(ids))
	for i, id := range ids {
		turns[i] = schema.NewTurn(schema.TurnSteering, llm.User(id))
		turns[i].AttentionID = id
	}
	sess.attentionMu.Lock()
	sess.attentionCov.Stage(turns, nil)
	sess.attentionMu.Unlock()
	sess.promoteStagedAttentionCoverage(llm.Request{})
}

// presentAttentionForTest drives the exact production promotion step: the
// accepted latch rides one settled non-delta request, which marks it covered
// and clears the accepted latch.
func presentAttentionForTest(t *testing.T, sess *Session, attentionID string) {
	t.Helper()
	sess.holdAcceptedTrigger(attentionID)
	presentAttentionIDsForTest(sess, attentionID)
	if !slices.Contains(rootCoveredAttention(sess), attentionID) {
		t.Fatalf("attention %q was not marked covered by its settled request", attentionID)
	}
	if got := sess.acceptedDelegateAttentionTriggerID(); got != "" {
		t.Fatalf("accepted latch = %q after presentation, want empty", got)
	}
}

func reopenDelegateControllerForTest(t *testing.T, journalPath string) *delegateTreeController {
	t.Helper()
	store, err := delegatestore.Open(journalPath)
	if err != nil {
		t.Fatalf("reopen delegatestore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	c, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: "root-session",
		stateDir:      filepath.Dir(journalPath),
		worktreeRoot:  filepath.Join(filepath.Dir(journalPath), "worktrees"),
		turnLimit:     1,
		driveLimit:    1,
		now:           func() time.Time { return time.Unix(100, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("reopen delegate controller: %v", err)
	}
	return c
}

// #5681 regression, through the real stop admission: a job_stop that lands
// between ReserveAttention and CommitStart must admit immediately and cancel
// the uncommitted reservation through the stop's start claim. It must not park
// on the reservation until the generation commits ahead of it. The row was
// never consumed, so it stays durably queued, no reservation survives to pin
// later drives, no generation launches, and a fresh wake starts normally.
func TestDelegateAttentionReserveCommitGapStopAbortsWithoutLeaking(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_gap"
		delegateID  = "dlg_target"
		attentionID = "attention-gap"
		freshID     = "delegate:fresh-after-stop"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	runtime.owningDelegateID = delegateID
	root := newAttentionRepairRoot(c.stateDir, nil)
	root.delegateController = c
	c.rootRuntime = root
	reservation, err := c.ReserveAttention(runtime, attentionID)
	if err != nil {
		t.Fatalf("ReserveAttention: %v", err)
	}
	// Before the fix the job_stop waited on this reservation's done channel and
	// never returned while the start stayed in the reserve-to-commit gap.
	result, cancelPlan, _, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor("root-session"), delegateID)
	if err != nil {
		t.Fatalf("job_stop in the reserve-to-commit gap: %v", err)
	}
	if result.id != delegateID {
		t.Fatalf("job_stop target = %q, want %q", result.id, delegateID)
	}
	executeDelegateCancelPlan(cancelPlan)

	// While the reservation still blocks stop cleanup, nothing has consumed the
	// row: it is durably queued and unheld, and no generation has launched.
	c.mu.Lock()
	reservations := len(c.reservations)
	blocker := c.attentionStartBlockerLocked(delegateID)
	stillQueued := false
	for _, row := range c.durable[delegateID].PendingAttention {
		if row.AttentionID == attentionID && row.HeldThrough == 0 {
			stillQueued = true
		}
	}
	generation := c.durable[delegateID].Generation
	c.mu.Unlock()
	if reservations != 1 || blocker == nil {
		t.Fatalf("gap reservations = %d blocker=%v, want the start still blocking stop cleanup", reservations, blocker)
	}
	if !stillQueued {
		t.Fatal("the discarded row left the durable queue before the reservation was released")
	}
	if generation != 0 {
		t.Fatalf("delegate committed generation %d in the reserve-to-commit gap, want none", generation)
	}

	// The canceled reservation makes the commit refuse and release itself; the
	// drive's failure path aborts it again as a no-op.
	if _, err := c.CommitStart(reservation); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("CommitStart after the stop = %v, want target busy", err)
	}
	if err := c.AbortStart(reservation); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("AbortStart after the refused commit = %v, want a released no-op", err)
	}

	// Join the stop's reconcile driver before reading the post-discard state:
	// only then is the discard final and the queue stable.
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	if driver == nil {
		t.Fatal("the admitted stop started no reconcile driver")
	}
	select {
	case <-driver.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the gap stop's reconcile driver did not drain")
	}

	// The stop discarded the never-consumed row in the journal alone, with no
	// generation behind it and nothing left runnable.
	c.mu.Lock()
	aggregate := c.durable[delegateID]
	_, resolved := aggregate.ResolvedAttention[attentionID]
	pending := aggregateHasPendingAttention(aggregate, attentionID)
	needsAttention := aggregate.NeedsAttention
	generation = aggregate.Generation
	c.mu.Unlock()
	if !resolved {
		t.Fatalf("discarded gap row %q was not resolved in the journal", attentionID)
	}
	if pending {
		t.Fatalf("discarded gap row %q is still pending", attentionID)
	}
	if needsAttention {
		t.Fatal("NeedsAttention stayed true after the only row was discarded")
	}
	if generation != 0 {
		t.Fatalf("delegate committed generation %d, want the gap stop to launch none", generation)
	}
	if got := runtime.acceptedDelegateAttentionTriggerID(); got != "" {
		t.Fatalf("accepted latch = %q after the aborted commit, want empty", got)
	}

	// Nothing pins the queue once the stop settles, and the discarded ID cannot
	// be reserved again: it is no longer an unheld pending row.
	if stale, err := c.ReserveAttention(runtime, attentionID); !errors.Is(err, errDelegateTargetBusy) || stale != nil {
		t.Fatalf("stale reserve of the discarded row = %#v, %v; want target busy", stale, err)
	}

	// A report queued after the stop reserves and starts normally.
	c.mu.Lock()
	_, err = c.appendLocked(attentionQueuedEvent(delegateID, freshID, true))
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("queue the fresh report: %v", err)
	}
	fresh, err := c.ReserveAttention(runtime, freshID)
	if err != nil {
		t.Fatalf("fresh wake after the gap stop: %v", err)
	}
	started, err := c.CommitStart(fresh)
	if err != nil {
		t.Fatalf("commit the fresh wake: %v", err)
	}
	if started.lease.generation != 1 {
		t.Fatalf("fresh wake generation = %d, want 1", started.lease.generation)
	}
	if rows := pendingAttentionRowsForTest(t, c, delegateID); len(rows) != 1 || rows[0].AttentionID != freshID || rows[0].HeldThrough != 0 {
		t.Fatalf("pending rows after the fresh start = %#v, want only the unheld fresh report", rows)
	}
}

// All four #7484 scenarios that used to need transcript reopen mirrors, pinned
// on the single-store architecture.

// A mid-round user stop after the first settled request presented the trigger
// consumes exactly that row: no successor duplicate appears, and the in-memory
// presented slot is spent.
func TestDelegateAttentionPresentedUserStopConsumesOnlyThePresentedRow(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_presented_stop"
		delegateID  = "dlg_target"
		attentionID = "attention-presented-stop"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	runtime.owningDelegateID = delegateID
	acceptAttentionForTest(t, runtime, mustReserveAttentionForTest(t, c, runtime, attentionID))
	presentAttentionForTest(t, runtime, attentionID)
	if err := runtime.finishAttentionTurn(nil, errors.New("user stop")); err != nil {
		t.Fatalf("finishAttentionTurn after a presented stop: %v", err)
	}
	if rows := pendingAttentionRowsForTest(t, c, delegateID); len(rows) != 0 {
		t.Fatalf("pending rows after the presented stop = %#v, want the presented row consumed", rows)
	}
	if needsAttentionForTest(t, c, delegateID) {
		t.Fatal("NeedsAttention stayed true after the last presented row was consumed")
	}
	if got := runtime.acceptedDelegateAttentionTriggerID(); got != "" {
		t.Fatalf("accepted latch = %q after the stop consumed the presented row, want empty", got)
	}
}

// A mid-round stop after presentation with an earlier stop-held row: the
// presented row is consumed, the earlier row stays held in the durable queue,
// NeedsAttention is false so the root wires idle, and a transient resolution
// failure cannot strand NeedsAttention true.
func TestDelegateAttentionPresentedStopKeepsEarlierHeldRowQuiet(t *testing.T) {
	t.Parallel()
	const (
		sessionID  = "child-dlg_held_quiet"
		delegateID = "dlg_target"
		heldID     = "attention-earlier-held"
		presented  = "attention-presented"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, heldID, presented)
	runtime.owningDelegateID = delegateID
	if err := c.holdDelegateAttention(delegateID, heldID, 1); err != nil {
		t.Fatalf("hold the earlier row: %v", err)
	}
	acceptAttentionForTest(t, runtime, mustReserveAttentionForTest(t, c, runtime, presented))
	presentAttentionForTest(t, runtime, presented)

	// A transient append failure leaves the presented row pending, so the
	// projection still counts it and nothing silently disappears.
	c.mu.Lock()
	c.appendFault = func(events []delegatestore.Event) error {
		for _, event := range events {
			if event.Kind == delegatestore.EventDelegateAttentionResolved {
				return errors.New("test: transient resolution failure")
			}
		}
		return nil
	}
	c.mu.Unlock()
	if err := runtime.finishAttentionTurn(nil, errors.New("user stop")); err != nil {
		t.Fatalf("finishAttentionTurn under a transient failure: %v", err)
	}
	if rows := pendingAttentionRowsForTest(t, c, delegateID); len(rows) != 2 {
		t.Fatalf("pending rows after the failed resolution = %#v, want both rows retained", rows)
	}
	if !needsAttentionForTest(t, c, delegateID) {
		t.Fatal("NeedsAttention dropped although the presented row could not be resolved")
	}

	// The retry succeeds and the projection settles to the held row alone.
	c.mu.Lock()
	c.appendFault = nil
	c.mu.Unlock()
	if err := c.forgetDelegateAttention(delegateID, presented); err != nil {
		t.Fatalf("retry the presented row resolution: %v", err)
	}
	rows := pendingAttentionRowsForTest(t, c, delegateID)
	if len(rows) != 1 || rows[0].AttentionID != heldID || rows[0].HeldThrough != 1 {
		t.Fatalf("pending rows after the retry = %#v, want the earlier row held at generation 1", rows)
	}
	if needsAttentionForTest(t, c, delegateID) {
		t.Fatal("NeedsAttention stayed true with only a held row queued")
	}
	root := newSession(t)
	root.delegateController = c
	c.mu.Lock()
	c.rootRuntime = root
	c.mu.Unlock()
	t.Cleanup(func() {
		c.mu.Lock()
		c.rootRuntime = nil
		c.mu.Unlock()
		root.delegateController = nil
	})
	if got := root.WireState(); got != "idle" {
		t.Fatalf("root WireState with only a held child row = %q, want idle so the stopped delegate retires", got)
	}
}

// Tool-round exhaustion after a settled request presented the trigger consumes
// the presented row exactly once.
func TestDelegateAttentionPresentedToolRoundExhaustionConsumesTrigger(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_rounds"
		delegateID  = "dlg_target"
		attentionID = "attention-tool-rounds"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	runtime.owningDelegateID = delegateID
	acceptAttentionForTest(t, runtime, mustReserveAttentionForTest(t, c, runtime, attentionID))
	presentAttentionForTest(t, runtime, attentionID)
	if err := runtime.finishAttentionTurn(nil, errToolRoundExhaustedForTest()); err != nil {
		t.Fatalf("finishAttentionTurn after tool-round exhaustion: %v", err)
	}
	if rows := pendingAttentionRowsForTest(t, c, delegateID); len(rows) != 0 {
		t.Fatalf("pending rows after tool-round exhaustion = %#v, want the presented row consumed", rows)
	}
	if needsAttentionForTest(t, c, delegateID) {
		t.Fatal("NeedsAttention stayed true after the presented row was consumed")
	}
}

func errToolRoundExhaustedForTest() error { return errors.New("tool-round exhaustion") }

// A mid-round provider failure after the settled request presented the trigger
// consumes the presented row and returns root idle; a first-request failure
// before presentation keeps the row unheld and pending for the next drive.
func TestDelegateAttentionPresentedProviderFailureConsumesTrigger(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_provider"
		delegateID  = "dlg_target"
		attentionID = "attention-provider-failure"
	)
	t.Run("after presentation", func(t *testing.T) {
		c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
		runtime.owningDelegateID = delegateID
		acceptAttentionForTest(t, runtime, mustReserveAttentionForTest(t, c, runtime, attentionID))
		presentAttentionForTest(t, runtime, attentionID)
		if err := runtime.finishAttentionTurn(nil, errors.New("provider failure")); err != nil {
			t.Fatalf("finishAttentionTurn after a presented provider failure: %v", err)
		}
		if rows := pendingAttentionRowsForTest(t, c, delegateID); len(rows) != 0 {
			t.Fatalf("pending rows after the presented failure = %#v, want the presented row consumed", rows)
		}
		if needsAttentionForTest(t, c, delegateID) {
			t.Fatal("NeedsAttention stayed true after the presented row was consumed")
		}
	})
	t.Run("before presentation", func(t *testing.T) {
		c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
		runtime.owningDelegateID = delegateID
		acceptAttentionForTest(t, runtime, mustReserveAttentionForTest(t, c, runtime, attentionID))
		runtime.settleUnpresentedDelegateTrigger(0, "", true)
		rows := pendingAttentionRowsForTest(t, c, delegateID)
		if len(rows) != 1 || rows[0].AttentionID != attentionID || rows[0].HeldThrough != 0 {
			t.Fatalf("pending rows after an unpresented transient failure = %#v, want the row unheld for retry", rows)
		}
		if !needsAttentionForTest(t, c, delegateID) {
			t.Fatal("NeedsAttention dropped although the unpresented row must retry")
		}
	})
}

// A stop on an unpresented trigger stamps a durable hold that survives a cold
// restore of the store, and a fresh committed wake clears it.
func TestDelegateAttentionHeldRowSurvivesColdRestoreAndReleases(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_cold_hold"
		delegateID  = "dlg_target"
		attentionID = "attention-cold-hold"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	journalPath := filepath.Join(c.stateDir, "delegate-events.jsonl")
	runtime.owningDelegateID = delegateID
	acceptAttentionForTest(t, runtime, mustReserveAttentionForTest(t, c, runtime, attentionID))
	runtime.settleUnpresentedDelegateTrigger(1, "", true)
	rows := pendingAttentionRowsForTest(t, c, delegateID)
	if len(rows) != 1 || rows[0].HeldThrough != 1 {
		t.Fatalf("pending rows after the stop = %#v, want the row held at generation 1", rows)
	}
	if needsAttentionForTest(t, c, delegateID) {
		t.Fatal("NeedsAttention stayed true after the only row was held")
	}

	restored := reopenDelegateControllerForTest(t, journalPath)
	rows = pendingAttentionRowsForTest(t, restored, delegateID)
	if len(rows) != 1 || rows[0].AttentionID != attentionID || rows[0].HeldThrough != 1 {
		t.Fatalf("restored pending rows = %#v, want the held row read straight from the store", rows)
	}
	if needsAttentionForTest(t, restored, delegateID) {
		t.Fatal("restored NeedsAttention = true with only a held row")
	}

	var fresh []delegatestore.Event
	c.mu.Lock()
	c.appendFault = nil
	c.mu.Unlock()
	fresh = append(fresh, delegatestore.Event{
		Kind:       delegatestore.EventDelegateAttentionQueued,
		DelegateID: delegateID,
		AttentionQueued: &delegatestore.AttentionQueued{
			AttentionID: "attention-fresh-wake",
			Committed:   true,
		},
	})
	restored.mu.Lock()
	if _, err := restored.appendLocked(fresh...); err != nil {
		restored.mu.Unlock()
		t.Fatalf("append the fresh wake: %v", err)
	}
	restored.mu.Unlock()
	rows = pendingAttentionRowsForTest(t, restored, delegateID)
	if len(rows) != 2 {
		t.Fatalf("pending rows after the fresh wake = %#v, want both rows", rows)
	}
	for _, row := range rows {
		if row.HeldThrough != 0 {
			t.Fatalf("row %q held through %d after a fresh committed wake, want the hold cleared", row.AttentionID, row.HeldThrough)
		}
	}
	if !needsAttentionForTest(t, restored, delegateID) {
		t.Fatal("NeedsAttention was not raised by the fresh wake")
	}
}

// A stop holds a coordinator's report in delegatestore, and a compaction that
// runs while the hold stands keeps only unheld rows, cutting the report's turn
// from resident history. A committed send clears the holds, so its generation
// must present the report: the send restores the missing turn from the
// transcript, in arrival order, before its first request is built.
func TestCommittedSendRestoresAHeldReportCompactedOutOfResidentHistory(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	var requests atomic.Int32
	var sawReport, reportFirst, firstRequest atomic.Bool
	handle := func(req llm.Request) llm.Response {
		if !requestMessagesContainText(req.Messages, "new instruction") {
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
		}
		requests.Add(1)
		if !firstRequest.CompareAndSwap(false, true) {
			return agenttest.FinalResponse("send report")
		}
		reportAt, instructionAt := -1, -1
		for i, message := range req.Messages {
			switch {
			case strings.Contains(message.Text(), "HELD_REPORT"):
				reportAt = i
			case strings.Contains(message.Text(), "new instruction"):
				instructionAt = i
			}
		}
		sawReport.Store(reportAt >= 0)
		reportFirst.Store(reportAt >= 0 && instructionAt >= 0 && reportAt < instructionAt)
		return agenttest.FinalResponse("send report")
	}
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		handle, handle, handle,
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	const attentionID = "delegate:dlg_held/report/1"
	if appended, err := sub.sess.appendDelegateNotificationDurably(attentionID, "HELD_REPORT: the drain cursor is in the jobs journal"); err != nil || !appended {
		t.Fatalf("append the held report = appended:%t err:%v", appended, err)
	}
	// The finalize tail of a generation a user stop interrupted before its
	// first settled request leaves exactly this state: the accepted trigger
	// latched, then held at the stop's generation and released from the latch.
	sub.sess.holdAcceptedTrigger(attentionID)
	sub.sess.settleUnpresentedDelegateTrigger(2, "", true)
	if rows := pendingAttentionRowsForTest(t, root.delegateController, fixture.delegateID); len(rows) != 1 || rows[0].HeldThrough != 2 {
		t.Fatalf("pending rows after the stop = %#v, want the report held", rows)
	}
	// A compaction while the hold stands keeps only unheld rows, so it cuts the
	// held report's steering turn from the resident history.
	compactAfterAttention(t, sub.sess)
	sub.sess.mu.Lock()
	resident := false
	for _, turn := range sub.sess.history {
		if turn.AttentionID == attentionID {
			resident = true
		}
	}
	sub.sess.mu.Unlock()
	if resident {
		t.Fatal("the held report's turn survived compaction, so the restore path is untested")
	}

	sendAndAcknowledge(t, root, fixture.delegateID, "new instruction: continue")
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sawReport.Load() {
		t.Fatal("the send's first model request omitted the held report its commit released")
	}
	if !reportFirst.Load() {
		t.Fatal("the send's first model request presented the restored report after the new instruction")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("the send made %d model requests, want exactly one", got)
	}
	if rows := pendingAttentionRowsForTest(t, root.delegateController, fixture.delegateID); len(rows) != 0 {
		t.Fatalf("pending rows after the send = %#v, want the report consumed", rows)
	}
}

// A presented row whose journal resolution append failed must not trigger a
// second model request: the drive and the finalization drain withhold it while
// the retry is outstanding, and one successful retry removes it from the store.
// Rows the model never saw stay selectable throughout.
func TestDelegateAttentionAwaitingResolutionRetryRemovesOnlyThePresentedRow(t *testing.T) {
	t.Parallel()
	const (
		sessionID  = "child-dlg_awaiting_resolution"
		delegateID = "dlg_target"
	)
	presented := delegateAttentionID(delegatestore.UpdateDeliveryID(delegateID, 1))
	unpresented := "attention-never-presented"
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, presented, unpresented)
	runtime.owningDelegateID = delegateID
	acceptAttentionForTest(t, runtime, mustReserveAttentionForTest(t, c, runtime, presented))
	presentAttentionForTest(t, runtime, presented)

	c.mu.Lock()
	c.appendFault = func(events []delegatestore.Event) error {
		for _, event := range events {
			if event.Kind == delegatestore.EventDelegateAttentionResolved {
				return errors.New("test: journal resolution failure")
			}
		}
		return nil
	}
	c.mu.Unlock()
	if err := runtime.finishAttentionTurn(nil, nil); err != nil {
		t.Fatalf("finishAttentionTurn with a failing resolution append: %v", err)
	}
	if rows := pendingAttentionRowsForTest(t, c, delegateID); len(rows) != 2 {
		t.Fatalf("pending rows after the failed resolution = %#v, want both rows retained", rows)
	}
	if !needsAttentionForTest(t, c, delegateID) {
		t.Fatal("NeedsAttention dropped although the presented row could not be resolved")
	}
	// The model already read the presented update, so neither the attention
	// drive nor the finalization drain may make a request for it.
	if ids, err := runtime.automaticDelegateAttentionIDs(); err != nil || !slices.Equal(ids, []string{unpresented}) {
		t.Fatalf("drive candidates while awaiting the retry = %v (%v), want only %q", ids, err, unpresented)
	}
	// A coordinator parked at a quiet yield drains every pending row, so the
	// unpresented one stays owed while the presented one is withheld.
	if ids := runtime.pendingDelegateUpdateAttentionIDs(); !slices.Equal(ids, []string{unpresented}) {
		t.Fatalf("drain ids while awaiting the retry = %v, want only %q", ids, unpresented)
	}

	// The journal recovers: the retry removes the presented row and leaves the
	// unpresented one selectable.
	c.mu.Lock()
	c.appendFault = nil
	c.mu.Unlock()
	if err := runtime.flushAwaitingDelegateAttentionResolutions(); err != nil {
		t.Fatalf("flushAwaitingDelegateAttentionResolutions: %v", err)
	}
	rows := pendingAttentionRowsForTest(t, c, delegateID)
	if len(rows) != 1 || rows[0].AttentionID != unpresented {
		t.Fatalf("pending rows after the retry = %#v, want only %q", rows, unpresented)
	}
	if ids, err := runtime.automaticDelegateAttentionIDs(); err != nil || !slices.Equal(ids, []string{unpresented}) {
		t.Fatalf("drive candidates after the retry = %v (%v), want only %q", ids, err, unpresented)
	}
	if err := runtime.flushAwaitingDelegateAttentionResolutions(); err != nil {
		t.Fatalf("second flush after the retry: %v", err)
	}
	if rows := pendingAttentionRowsForTest(t, c, delegateID); len(rows) != 1 || rows[0].AttentionID != unpresented {
		t.Fatalf("pending rows after a second flush = %#v, want the retry to be a no-op", rows)
	}
}

// Pending attention turns reach a request in transcript arrival order, so an
// update that arrived before a later report is presented first even though the
// report's id sorts before the update's.
func TestPendingAttentionTurnsKeepTranscriptArrivalOrder(t *testing.T) {
	t.Parallel()
	const (
		sessionID  = "child-dlg_arrival_order"
		delegateID = "dlg_target"
	)
	updateID := delegateAttentionID(delegatestore.UpdateDeliveryID(delegateID, 1))
	reportID := delegateAttentionID(delegatetree.DeliveryID(delegateID, 1))
	if !slices.IsSorted([]string{reportID, updateID}) {
		t.Fatalf("test setup: %q should sort before %q, so sorted selection cannot prove arrival order", reportID, updateID)
	}
	_, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, updateID, reportID)
	runtime.owningDelegateID = delegateID
	runtime.attentionMu.Lock()
	turns, err := runtime.pendingAttentionTurnsLocked()
	runtime.attentionMu.Unlock()
	if err != nil {
		t.Fatalf("pendingAttentionTurnsLocked: %v", err)
	}
	got := make([]string, 0, len(turns))
	for _, turn := range turns {
		got = append(got, turn.AttentionID)
	}
	if !slices.Equal(got, []string{updateID, reportID}) {
		t.Fatalf("pending attention turns = %v, want the update %q before the report %q", got, updateID, reportID)
	}
}

// The restore of compacted-out attention turns keeps transcript arrival order
// too: the caller's ids are id-sorted, so the delivery sorts before the earlier
// update, yet the update must be restored before the resident delivery.
func TestRetainPendingAttentionTurnsKeepTranscriptArrivalOrder(t *testing.T) {
	t.Parallel()
	const (
		sessionID  = "child-dlg_retain_order"
		delegateID = "dlg_target"
	)
	updateID := delegateAttentionID(delegatestore.UpdateDeliveryID(delegateID, 1))
	reportID := delegateAttentionID(delegatetree.DeliveryID(delegateID, 1))
	ids := []string{reportID, updateID}
	if !slices.IsSorted(ids) {
		t.Fatalf("test setup: %v is not the drive's id-sorted selection", ids)
	}
	_, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, updateID, reportID)
	runtime.owningDelegateID = delegateID
	runtime.attentionMu.Lock()
	fold, err := runtime.delegateAttentionFoldLocked()
	runtime.attentionMu.Unlock()
	if err != nil {
		t.Fatalf("delegateAttentionFoldLocked: %v", err)
	}
	// A compaction kept the later delivery resident and cut the earlier update.
	if err := runtime.retainDelegateAttentionTurn(fold.Turns[reportID]); err != nil {
		t.Fatalf("retain the resident delivery: %v", err)
	}
	runtime.attentionMu.Lock()
	err = runtime.retainPendingAttentionTurnsLocked(fold, ids)
	runtime.attentionMu.Unlock()
	if err != nil {
		t.Fatalf("retainPendingAttentionTurnsLocked: %v", err)
	}
	runtime.mu.Lock()
	got := make([]string, 0, len(runtime.history))
	for _, turn := range runtime.history {
		if turn.AttentionID != "" {
			got = append(got, turn.AttentionID)
		}
	}
	runtime.mu.Unlock()
	if !slices.Equal(got, []string{updateID, reportID}) {
		t.Fatalf("restored resident turns = %v, want the update %q before the report %q", got, updateID, reportID)
	}
}

// A stop that settles an attention generation before its first request
// presented carries the unpresented trigger's hold in the same durable batch as
// the stopped outcome. A journal that accepted the outcome therefore cannot
// leave the row unheld and runnable for the ordinary drive.
func TestStopFinishCarriesTheUnpresentedHoldAtomically(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_atomic_hold"
		delegateID  = "dlg_target"
		attentionID = "attention-atomic-hold"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	runtime.owningDelegateID = delegateID
	reservation := mustReserveAttentionForTest(t, c, runtime, attentionID)
	acceptAttentionForTest(t, runtime, reservation)
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	var sawOutcomeAndHold atomic.Bool
	c.mu.Lock()
	c.appendFault = func(events []delegatestore.Event) error {
		outcome, hold := false, false
		for _, event := range events {
			if event.RunFinished != nil {
				outcome = true
			}
			if event.AttentionHeld != nil && event.AttentionHeld.AttentionID == attentionID {
				hold = true
			}
		}
		if outcome && hold {
			sawOutcomeAndHold.Store(true)
		}
		return nil
	}
	c.mu.Unlock()
	t.Cleanup(func() {
		c.mu.Lock()
		c.appendFault = nil
		c.mu.Unlock()
	})
	if _, err := c.FinishGeneration(started.lease, delegateFinish{
		outcome:         delegatestore.OutcomeStopped,
		disposition:     delegatestore.DispositionTerminalError,
		holdAttentionID: attentionID,
	}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if !sawOutcomeAndHold.Load() {
		t.Fatal("the stop finish batch did not carry the held trigger with its outcome")
	}
	rows := pendingAttentionRowsForTest(t, c, delegateID)
	if len(rows) != 1 || rows[0].AttentionID != attentionID || rows[0].HeldThrough != started.lease.generation {
		t.Fatalf("pending rows after the stop finish = %#v, want the trigger held at generation %d", rows, started.lease.generation)
	}
	if needsAttentionForTest(t, c, delegateID) {
		t.Fatal("NeedsAttention stayed true after the finish batch held its only row")
	}
}

// A SubagentStart hook stops an attention launch before it reaches the model,
// so the run finishes Completed while its accepted trigger was never presented.
// The hold must ride that finish too, or the drive relaunches the row into the
// same hook forever.
func TestCompletedFinishStillCarriesAnUnpresentedHold(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_completed_hold"
		delegateID  = "dlg_target"
		attentionID = "attention-completed-hold"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	runtime.owningDelegateID = delegateID
	reservation := mustReserveAttentionForTest(t, c, runtime, attentionID)
	acceptAttentionForTest(t, runtime, reservation)
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if _, err := c.FinishGeneration(started.lease, delegateFinish{
		outcome:     delegatestore.OutcomeCompleted,
		disposition: delegatestore.DispositionReported,
		packet: &delegatestore.TerminalPacket{
			Kind:    delegatestore.PacketReported,
			Message: json.RawMessage(`"done"`),
		},
		holdAttentionID: attentionID,
	}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	rows := pendingAttentionRowsForTest(t, c, delegateID)
	if len(rows) != 1 || rows[0].AttentionID != attentionID || rows[0].HeldThrough != started.lease.generation {
		t.Fatalf("pending rows after the completed finish = %#v, want the trigger held at generation %d", rows, started.lease.generation)
	}
	if needsAttentionForTest(t, c, delegateID) {
		t.Fatal("NeedsAttention stayed true after the completed finish batch held its only row")
	}
}

// When the finish batch itself fails, the accepted trigger stays latched: the
// ordinary drive must not accept the stopped row again before settlement
// recovery retries the batch that carries the hold. Other unheld rows remain
// eligible, so the failure withholds only this trigger.
func TestFailedStopFinishBatchKeepsTheAcceptedTriggerLatched(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_failed_stop_batch"
		delegateID  = "dlg_target"
		attentionID = "attention-failed-stop-batch"
		otherID     = "attention-other-pending"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	runtime.owningDelegateID = delegateID
	acceptAttentionForTest(t, runtime, mustReserveAttentionForTest(t, c, runtime, attentionID))
	c.mu.Lock()
	if _, err := c.appendLocked(attentionQueuedEvent(delegateID, otherID, true)); err != nil {
		c.mu.Unlock()
		t.Fatalf("queue the other pending row: %v", err)
	}
	c.mu.Unlock()

	runtime.settleUnpresentedDelegateTrigger(1, attentionID, false)
	if got := runtime.acceptedDelegateAttentionTriggerID(); got != attentionID {
		t.Fatalf("accepted trigger after a failed finish batch = %q, want %q kept latched", got, attentionID)
	}
	pending, err := runtime.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("pending attention ids: %v", err)
	}
	if !slices.Contains(pending, otherID) {
		t.Fatalf("pending attention = %v, want the unrelated unheld row %q still eligible", pending, otherID)
	}

	runtime.settleUnpresentedDelegateTrigger(1, attentionID, true)
	if got := runtime.acceptedDelegateAttentionTriggerID(); got != "" {
		t.Fatalf("accepted trigger after the finish batch landed = %q, want cleared", got)
	}
}

func mustReserveAttentionForTest(t *testing.T, c *delegateTreeController, sess *Session, attentionID string) *delegateStartReservation {
	t.Helper()
	reservation, err := c.ReserveAttention(sess, attentionID)
	if err != nil {
		t.Fatalf("ReserveAttention(%q): %v", attentionID, err)
	}
	return reservation
}

// A stop-held update row must stay out of the finalization drain's predicates.
// The drain runs a leased notification turn for every update it reads as owed,
// but a leased request filters held rows out, so a held row it admitted would
// neither be presented nor consumed and the drain would burn model calls
// forever. Held rows leave the queue predicates entirely.
func TestHeldDelegateAttentionStaysOutOfTheFinalizationDrain(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_drain_hold"
		delegateID  = "dlg_target"
		updateIDTip = 1
	)
	attentionID := delegatestore.UpdateDeliveryID(delegateID, updateIDTip)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
	runtime.owningDelegateID = delegateID
	acceptAttentionForTest(t, runtime, mustReserveAttentionForTest(t, c, runtime, attentionID))
	runtime.settleUnpresentedDelegateTrigger(1, "", true)

	if rows := pendingAttentionRowsForTest(t, c, delegateID); len(rows) != 1 || rows[0].HeldThrough == 0 {
		t.Fatalf("pending rows after the stop = %#v, want one held row", rows)
	}
	if needsAttentionForTest(t, c, delegateID) {
		t.Fatal("NeedsAttention stayed true for a stop-held update")
	}
	if pending, err := runtime.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending attention = %v (%v), want the held row filtered out", pending, err)
	}
	if runtime.hasPendingDelegateUpdateAttention() {
		t.Fatal("the finalization drain still reads the held update as owed")
	}
	if ids := runtime.pendingDelegateUpdateAttentionIDs(); len(ids) != 0 {
		t.Fatalf("drain update ids = %v, want none for a held row", ids)
	}
}

// Legacy read-only compatibility: a delegates.jsonl written before Slice 2
// still opens and folds, and a transcript holding a child TurnAttentionResolution
// still loads.
func TestLegacyDelegateAttentionJournalAndTranscriptStillRead(t *testing.T) {
	t.Parallel()
	t.Run("legacy journal", func(t *testing.T) {
		dir := t.TempDir()
		journalPath := filepath.Join(dir, "delegates.jsonl")
		store, err := delegatestore.Open(journalPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		state := delegatestore.State{}
		created := delegateControllerCreatedEvent("dlg_legacy", "")
		created.Created.Descriptor.OwnerSessionID = "root-session"
		started := delegateControllerRunStartedEvent("dlg_legacy", 1, delegatestore.TriggerAttention, time.Unix(100, 0).UTC())
		finished := delegatestore.Event{
			Kind:       delegatestore.EventDelegateRunFinished,
			DelegateID: "dlg_legacy",
			RunFinished: &delegatestore.RunFinished{
				Generation:  1,
				Outcome:     delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, EndedAt: time.Unix(101, 0).UTC()},
				Disposition: delegatestore.DispositionCompletedNoAction,
			},
		}
		for _, event := range []delegatestore.Event{
			created,
			started,
			finished,
			{
				Kind:       delegatestore.EventDelegateAttentionChanged,
				DelegateID: "dlg_legacy",
				AttentionChanged: &delegatestore.DelegateAttentionChanged{
					NeedsAttention: true,
				},
			},
			{
				Kind:       delegatestore.EventDelegateAttentionHoldReleased,
				DelegateID: "dlg_legacy",
				AttentionHoldReleased: &delegatestore.AttentionHoldReleased{
					Generation: 1,
				},
			},
		} {
			_, state, err = store.Append(state, event)
			if err != nil {
				t.Fatalf("append legacy %q: %v", event.Kind, err)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reopened := reopenDelegateControllerForTest(t, journalPath)
		if !needsAttentionForTest(t, reopened, "dlg_legacy") {
			t.Fatal("legacy EventDelegateAttentionChanged no longer folds NeedsAttention true")
		}
	})

	t.Run("legacy transcript resolution", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "legacy-child.jsonl")
		const sessionID = "child-legacy"
		writer, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
		if err != nil {
			t.Fatalf("NewWriter: %v", err)
		}
		steering := schema.NewTurn(schema.TurnSteering, llm.User("legacy attention"))
		steering.AttentionID = "legacy-attention"
		if _, err := writer.Record(steering, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			t.Fatalf("append legacy steering: %v", err)
		}
		resolution := schema.NewTurn(schema.TurnAttentionResolution, llm.System("Attention resolved."))
		resolution.AttentionID = ""
		resolution.AttentionResolution = &schema.AttentionResolutionInfo{
			AttentionID:      "legacy-attention",
			Disposition:      "consumed",
			ResumeGeneration: 1,
		}
		if _, err := writer.Record(resolution, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			t.Fatalf("append legacy resolution: %v", err)
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		fold, err := attentionfold.Read(path, sessionID)
		if err != nil {
			t.Fatalf("read legacy attention fold: %v", err)
		}
		if got := fold.Resolutions["legacy-attention"]; got != attentionfold.Consumed {
			t.Fatalf("legacy resolution = %q, want consumed", got)
		}
		if fold.ResumeGenerations["legacy-attention"] != 1 {
			t.Fatalf("legacy resume generation = %d, want 1", fold.ResumeGenerations["legacy-attention"])
		}
	})
}

// A delivery that writes its transcript message and then fails to journal the
// queue row must not ack. Its retry has to repair the row, because the message
// being present says nothing about what the delegate still owes; the repair
// still refuses to resurrect a row the journal already resolved.
func TestDelegateAttentionRetryRepairsAMissingQueueRow(t *testing.T) {
	t.Parallel()
	const (
		sessionID   = "child-dlg_repair"
		delegateID  = "dlg_target"
		attentionID = "delegate:repair"
	)
	c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil)
	runtime.owningDelegateID = delegateID
	c.mu.Lock()
	c.appendFault = func(events []delegatestore.Event) error {
		for _, event := range events {
			if event.Kind == delegatestore.EventDelegateAttentionQueued {
				return errors.New("test: transient queue append failure")
			}
		}
		return nil
	}
	c.mu.Unlock()
	if _, err := runtime.appendDelegateNotificationDurably(attentionID, "repair sentinel"); err == nil {
		t.Fatal("the delivery acknowledged a message whose queue row never landed")
	}
	if rows := pendingAttentionRowsForTest(t, c, delegateID); len(rows) != 0 {
		t.Fatalf("queue rows after the failed journal append = %#v, want none", rows)
	}

	c.mu.Lock()
	c.appendFault = nil
	c.mu.Unlock()
	appended, err := runtime.appendDelegateNotificationDurably(attentionID, "repair sentinel")
	if err != nil {
		t.Fatalf("retry after journal recovery: %v", err)
	}
	if appended {
		t.Fatal("the retry re-appended a message the transcript already held")
	}
	rows := pendingAttentionRowsForTest(t, c, delegateID)
	if len(rows) != 1 || rows[0].AttentionID != attentionID {
		t.Fatalf("queue rows after the repair = %#v, want the repaired row", rows)
	}
	if !needsAttentionForTest(t, c, delegateID) {
		t.Fatal("the repaired row raised no NeedsAttention")
	}
	c.mu.Lock()
	selected, selectedID, pending := c.nextIdleDelegateAttentionLocked()
	c.mu.Unlock()
	if !pending || selected != delegateID || selectedID != attentionID {
		t.Fatalf("drive selection after the repair = (%q, %q, %t), want the repaired row", selected, selectedID, pending)
	}

	// The same route after a resolution must stay a no-op: a presented and
	// answered report is never re-queued by a repeated delivery.
	if err := c.forgetDelegateAttention(delegateID, attentionID); err != nil {
		t.Fatalf("resolve the repaired row: %v", err)
	}
	if _, err := runtime.appendDelegateNotificationDurably(attentionID, "repair sentinel"); err != nil {
		t.Fatalf("repeat route after resolution: %v", err)
	}
	if rows := pendingAttentionRowsForTest(t, c, delegateID); len(rows) != 0 {
		t.Fatalf("queue rows after a repeat route of a resolved message = %#v, want none", rows)
	}
}

// Regression test for the live attention-wake leak observed in production: a
// live controller (not a restore/bootstrap) with attention armed for a
// delegate that is then deliberately stopped (subtree stop settling
// stopped_by_parent) must discard the bound attention at settlement, exactly
// the way bootstrap discards restored stop-bound attention. Before the fix,
// an attention wake noted after the stop drain's final evidence collection
// but before the stop-completion append survived the completed stop: the
// in-memory wake ID leaked, hasPendingDelegateAttention stayed true forever,
// and the attention drive retried the stop-gated delegate every cycle.
//
// The race is modelled deterministically: the reconcile evidence is the
// pre-arm snapshot (empty attention) while the controller already holds the
// wake ID, which is exactly the window between collectDelegateReconcileEvidence
// and Reconcile's completion append. The transcript open is durable before
// the wake is noted, mirroring the arm path's append-then-note order.
func TestDelegateAttention_LiveStopCompletionDiscardsLateBoundWake(t *testing.T) {
	const (
		delegateID     = "dlg_target"
		childSessionID = "child-dlg_target"
		attentionID    = "attention-armed-during-stop-drain"
	)
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, delegateID, "")
	writeDelegateAttentionTranscript(t, c.stateDir, childSessionID, attentionID)

	result, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	// The cancelled run loop settles its generation through the controller's
	// own finish path, committing OutcomeStopped/stopped_by_parent.
	lease := delegateLease{delegateID: delegateID, generation: 1}
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCancelled, reason: "cancelled"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}

	// A shell/watch notification arms attention in the gap between the drain's
	// last evidence collection and its stop-completion append.
	c.noteDelegateAttention(delegateID, attentionID)
	evidence := emptyDelegateReconcileEvidence(c)

	// Drive the stop reconcile to completion the way drainStop does, executing
	// any attention cleanup the controller asks for.
	for range 4 {
		plans, err := c.Reconcile(evidence)
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		for _, plan := range plans.attention {
			if plan.disposition != attentionfold.Discarded {
				t.Fatalf("stop-bound attention disposition = %q, want %q", plan.disposition, attentionfold.Discarded)
			}
			if err := c.executeDelegateAttentionCleanup(plan); err != nil {
				t.Fatalf("executeDelegateAttentionCleanup: %v", err)
			}
		}
		if delegateStopDone(c.stop) {
			break
		}
		evidence = emptyDelegateReconcileEvidence(c)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop did not complete")
	}

	aggregate := c.durable[delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || aggregate.PendingStopSeq != 0 ||
		aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped ||
		aggregate.LatestOutcome.Reason != "stopped_by_parent" {
		t.Fatalf("settled stop aggregate = %#v", aggregate)
	}
	if got := len(attentionWakeIDsOf(c, delegateID)); got != 0 {
		t.Fatalf("stop-gated delegate retained %d attention wake IDs", got)
	}
	if c.hasPendingDelegateAttention() {
		t.Fatal("hasPendingDelegateAttention is true for a deliberately stopped delegate")
	}
	if nextID, _, pending := c.nextIdleDelegateAttention(); pending {
		t.Fatalf("attention drive would resurrect stop-gated delegate %q", nextID)
	}
	// A live stop resolves the row in delegatestore; no child transcript marker
	// is written, so the journal resolution is the durable record.
	c.mu.Lock()
	_, resolved := c.durable[delegateID].ResolvedAttention[attentionID]
	c.mu.Unlock()
	if !resolved {
		t.Fatalf("stop-bound attention %q was not resolved in the journal", attentionID)
	}
}

// Companion end-to-end check: when the bound attention is already visible to
// the drain's evidence collection, the live stop drain discards it before
// completing the stop.
func TestDelegateAttention_LiveStopSettlementDiscardsBoundAttention(t *testing.T) {
	const (
		delegateID     = "dlg_target"
		childSessionID = "child-dlg_target"
		attentionID    = "attention-armed-before-live-stop"
	)
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, delegateID, "")
	writeDelegateAttentionTranscript(t, c.stateDir, childSessionID, attentionID)
	c.noteDelegateAttention(delegateID, attentionID)
	if !c.hasPendingDelegateAttention() {
		t.Fatal("armed attention is not pending before the stop")
	}

	result, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	lease := delegateLease{delegateID: delegateID, generation: 1}
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCancelled, reason: "cancelled"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}

	c.mu.Lock()
	stop := c.stop
	c.mu.Unlock()
	if stop == nil {
		t.Fatal("stop state missing after admission")
	}
	if err := c.drainStop(context.Background(), stop, nil); err != nil {
		t.Fatalf("drainStop: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop did not complete after drain")
	}

	aggregate := c.durable[delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || aggregate.PendingStopSeq != 0 ||
		aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped ||
		aggregate.LatestOutcome.Reason != "stopped_by_parent" {
		t.Fatalf("settled stop aggregate = %#v", aggregate)
	}

	if got := len(attentionWakeIDsOf(c, delegateID)); got != 0 {
		t.Fatalf("stop-gated delegate retained %d attention wake IDs", got)
	}
	if c.hasPendingDelegateAttention() {
		t.Fatal("hasPendingDelegateAttention is true for a deliberately stopped delegate")
	}
	c.mu.Lock()
	_, resolved := c.durable[delegateID].ResolvedAttention[attentionID]
	c.mu.Unlock()
	if !resolved {
		t.Fatalf("live stop attention %q was not resolved in the journal", attentionID)
	}
}

// Two owner drives may select the same transcript attention before either has
// claimed the child. The delayed drive must revalidate after taking the claim:
// by then the other drive may have consumed and completed that attention run.
// Reserving the consumed ID again conflicts with its generation-bound marker
// and leaves an uncommittable reservation blocking all future owner work.
func TestDelegateAttentionDriveStaleSelectionPreservesNextOwnerRun(t *testing.T) {
	t.Parallel()
	var root *Session
	var fixture coldDelegateFixture
	bare := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("bare without communicate")}
	}
	steps := []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			if err := root.subagents.get(fixture.childID).sess.Enqueue(context.Background(), "queued follow-up work"); err != nil {
				t.Errorf("queue attention follow-up: %v", err)
			}
			return quietYieldResponse("attention-no-action", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	}
	for range 4 {
		steps = append(steps, bare)
	}
	steps = append(steps,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("follow-up report") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("next owner report") },
	)
	fixture, root = newAttentionDriveFixture(t, steps...)
	sub := warmAttentionDelegate(t, root, fixture)

	selected, resume := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	var resumeOnce sync.Once
	release := func() { resumeOnce.Do(func() { close(resume) }) }
	t.Cleanup(release)
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionBeforeDriveClaim = func(*subagent) {
			if held.CompareAndSwap(false, true) {
				close(selected)
				<-resume
			}
		}
	})
	const attentionID = "attention:stale-selection"
	if appended, err := sub.sess.appendDelegateNotificationDurably(attentionID, "inspect before follow-up"); err != nil || !appended {
		t.Fatalf("append attention = appended:%t err:%v", appended, err)
	}
	if _, err := root.delegateController.openDelegateAttention(fixture.delegateID, attentionID); err != nil {
		t.Fatalf("open attention: %v", err)
	}
	// Pin the first drive after its real transcript read. The second drive
	// then owns the attention's real generation and scripted provider turns.
	delayedDone := make(chan struct{})
	go func() {
		defer close(delayedDone)
		root.driveDelegateAttention(sub)
	}()
	select {
	case <-selected:
	case <-time.After(30 * time.Second):
		t.Fatal("attention drive did not select the pending ID")
	}
	if !root.driveDelegateAttention(sub) {
		t.Fatal("second drive did not accept the pending attention")
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 2 || finished.Disposition != delegatestore.DispositionReported || finished.DeliveryID == "" {
		t.Fatalf("attention follow-up finish = %#v, want generation 2 reported delivery", finished)
	}

	release()
	select {
	case <-delayedDone:
	case <-time.After(30 * time.Second):
		t.Fatal("delayed attention drive did not return")
	}
	if got := len(root.delegateController.reservations); got != 0 {
		t.Fatalf("completed attention left %d stale reservations blocking future work", got)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 7 {
		t.Fatalf("provider requests = %d, want warm, attention, four follow-up attempts, and recovery report", got)
	}
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "next owner work", 60_000)
	abortUnpersistedDelegateOutcome(t, outcome)
	if outcome.result.Err != nil {
		t.Fatalf("next owner run after consumed attention: %v", outcome.result.Err)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	finished = latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 3 || finished.Disposition != delegatestore.DispositionReported {
		t.Fatalf("next owner finish = %#v, want generation 3 reported", finished)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 8 {
		t.Fatalf("provider requests = %d, want one additional owner report", got)
	}
}

// A daemon's shutdown cancels the context its whole tree lives under and marks
// the sessions closing only afterwards. News that reaches a helper in between
// starts no run: one would end unread at once and its end would start the next.
func TestDelegateAttentionStartsNoRunOnceTheTreesLifetimeIsOver(t *testing.T) {
	t.Parallel()
	fixture, root := newAttentionDriveFixture(t,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	)
	lifetime, end := context.WithCancel(context.Background())
	defer end()
	root.cfg.LifetimeContext = lifetime
	sub := warmAttentionDelegate(t, root, fixture)

	started := make(chan struct{}, 1)
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) {
			select {
			case started <- struct{}{}:
			default:
			}
		}
	})
	end()
	const attentionID = "attention:after-the-end"
	armStableSupervisionAttention(t, sub, attentionID, "news")
	if !root.driveDelegateAttention(sub) {
		t.Error("the drive left the news to a notification turn")
	}
	select {
	case <-started:
		t.Error("news started a run whose context had ended")
	default:
	}
	// Its failure on the ended context would count as the helper's own and stop
	// the work below it for good.
	if root.driveSubagentNotificationTurn(sub) {
		t.Error("a notification turn started on a context that had ended")
	}
	rows := pendingAttentionRowsForTest(t, root.delegateController, fixture.delegateID)
	if len(rows) != 1 || rows[0].AttentionID != attentionID {
		t.Errorf("pending news = %#v, want it left for the close", rows)
	}
}

// A wake can start a cold delegate's next generation as soon as the root's
// restore has admitted the child. The child then belongs to that generation:
// under the restore's idle lease the controller would refuse the shells it
// starts and drop what it reports.
func TestColdDelegateRestoreLeavesTheChildToTheGenerationAWakeStarted(t *testing.T) {
	t.Parallel()
	var root *Session
	var fixture coldDelegateFixture
	restoreDone := make(chan struct{})
	shellErr := make(chan error, 1)
	fixture, root = newAttentionDriveFixture(t, func(llm.Request) llm.Response {
		<-restoreDone
		jm := root.subagents.get(fixture.childID).sess.jobManager
		run, err := jm.newDelayedShell(shelltool.Request{Command: "true"})
		if err == nil {
			if run.DelegateShell == nil {
				t.Error("cold shell started without a reservation")
			}
			jm.discardDelayedShell(run)
		}
		shellErr <- err
		return agenttest.FinalResponse("attention handled")
	})
	root.delegateRestoreBeforeSideEffects = func(*Session) {
		root.driveChildIfNotStopGated(root.subagents.get(fixture.childID))
	}
	const attentionID = "attention:cold-restore"
	appendColdAttentionRow(t, transcriptPath(fixture.stateDir, fixture.childID), fixture.childID, attentionID, "job finished")
	if err := root.delegateController.armColdDelegateAttention(fixture.delegateID, attentionID); err != nil {
		t.Fatalf("arm cold attention: %v", err)
	}

	root.drivePendingDelegateAttention()
	close(restoreDone)
	if err := <-shellErr; err != nil {
		t.Fatalf("shell admission of the generation the wake started = %v, want admitted", err)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
}

// The root's restore can also find the child resident, with a wake's
// generation started between the restore's check that the delegate is idle and
// its return. The generation bound here stands for that one.
func TestDelegateRestoreLeavesAResidentChildsBinding(t *testing.T) {
	t.Parallel()
	fixture, root := newAttentionDriveFixture(t,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	started := delegateLease{delegateID: fixture.delegateID, generation: 2}
	bindDelegateActivity(sub.sess, root.delegateController, started)

	if _, _, err := root.restoreColdDelegateAttentionRuntime(fixture.delegateID); err != nil {
		t.Fatalf("restore the idle delegate: %v", err)
	}
	// Only the generation bound before the restore can admit this shell.
	lease := startHarnessDelegateGeneration(t, root.delegateController, rootDelegateActor(root.ID()), fixture.delegateID, sub.sess)
	defer finishDelegateDeliveryGeneration(t, root.delegateController, lease, "complete")
	jm := sub.sess.jobManager
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	defer jm.discardDelayedShell(run)
	if run.DelegateShell == nil || run.Rec.ParentDelegateID != lease.delegateID {
		t.Fatal("resident shell started without a reservation for its parent")
	}
}

func TestCovRestoreColdDelegateOwnerRuntime_EmptyParentID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Empty parentID — returns s itself.
	got, err := s.restoreColdDelegateOwnerRuntime("")
	if err != nil {
		t.Fatalf("empty parentID: %v", err)
	}
	if got != s {
		t.Fatal("empty parentID should return the same session")
	}
}

func TestCovDriveDelegateAttention_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.driveDelegateAttention(nil) {
		t.Fatal("nil session should return false")
	}
}

func TestCovDriveDelegateAttention_NilSub(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.driveDelegateAttention(nil) {
		t.Fatal("nil sub should return false")
	}
}

func TestCovDriveDelegateAttention_NilSubSession(t *testing.T) {
	t.Parallel()
	s := &Session{}
	sub := &subagent{}
	if s.driveDelegateAttention(sub) {
		t.Fatal("nil sub.sess should return false")
	}
}

func TestCovRestoreColdDelegateAttentionRuntime_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	_, _, err := s.restoreColdDelegateAttentionRuntime("dlg_1")
	if err == nil {
		t.Fatal("nil session should return error")
	}
}

func TestCovRestoreColdDelegateAttentionRuntime_EmptyDelegateID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	_, _, err := s.restoreColdDelegateAttentionRuntime("")
	if err == nil {
		t.Fatal("empty delegateID should return error")
	}
}

// newAttentionSelectionController builds the delegate controller the head-of-line
// selection tests share, with turn budget for several delegates to take turns.
func newAttentionSelectionController(t *testing.T) *delegateTreeController {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	return c
}

// pickDelegateAttention runs one drive selection and releases its restore
// hold, returning the delegate picked.
func pickDelegateAttention(t *testing.T, c *delegateTreeController) string {
	t.Helper()
	id, _, pending := c.selectDelegateAttentionWake()
	if !pending {
		t.Fatal("no delegate selected")
	}
	c.releaseAttentionRestoreHold(id)
	return id
}

// Delegates owing attention take turns: the drive picks one it has not
// picked yet, else the one it picked longest ago, so a delegate whose
// restore keeps failing cannot hold every sibling's attention behind it.
func TestAFailingDelegateDoesNotStarveItsSiblings(t *testing.T) {
	t.Parallel()
	c := newAttentionSelectionController(t)
	for _, id := range []string{"dlg_a", "dlg_b", "dlg_c"} {
		seedDelegateControllerIdle(t, c, id, "")
		if !c.noteDelegateAttention(id, "delegate:"+id) {
			t.Fatalf("note %s attention", id)
		}
	}
	var picks []string
	for range 5 {
		picks = append(picks, pickDelegateAttention(t, c))
	}
	if want := []string{"dlg_a", "dlg_b", "dlg_c", "dlg_a", "dlg_b"}; !slices.Equal(picks, want) {
		t.Fatalf("picks = %v, want each delegate in turn %v", picks, want)
	}
	// A delegate that stops owing attention leaves the line; owing again, it
	// is new and goes first.
	c.forgetDelegateAttention("dlg_a", "delegate:dlg_a")
	if !c.noteDelegateAttention("dlg_a", "delegate:dlg_a-again") {
		t.Fatal("note dlg_a attention again")
	}
	if id, _, _ := c.nextIdleDelegateAttention(); id != "dlg_a" {
		t.Fatalf("after dlg_a owes afresh, next = %s, want dlg_a", id)
	}
}

// The drive's selection takes the delegate's turn, failed restore or not.
func TestAFailedRestoreTakesTheDelegatesTurn(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	if err := os.Remove(schema.SessionMetaPath(fixture.stateDir, fenced.grandchildSessionID)); err != nil {
		t.Fatalf("remove grandchild session meta: %v", err)
	}
	root.drivePendingDelegateAttention()
	c := root.delegateController
	c.mu.Lock()
	state := c.attention[fenced.grandchildDelegateID]
	taken := state != nil && state.driveTurn != 0
	c.mu.Unlock()
	if !taken {
		t.Fatal("a failed restore left the delegate at the front of the line")
	}
}

// Fairness can't depend on how a pass ends. A delegate whose restore
// succeeds but whose attention stays owed (its drive declined: the child was
// busy) would, if success put it back at the front, be picked every pass
// and starve a sibling whose restore failed, which then never reaches the
// give-up limit either. Every selection moves the picked delegate to the back
// of the line, so eligible delegates take turns whatever each pass did.
func TestEverySelectionTakesItsTurnSoNoDelegateMonopolizesTheDrive(t *testing.T) {
	t.Parallel()
	c := newAttentionSelectionController(t)
	for _, id := range []string{"dlg_a", "dlg_b"} {
		seedDelegateControllerIdle(t, c, id, "")
		if !c.noteDelegateAttention(id, "delegate:"+id) {
			t.Fatalf("note %s attention", id)
		}
	}
	var picks []string
	for range 4 {
		id := pickDelegateAttention(t, c)
		if id == "dlg_b" {
			// dlg_b restores fine but its attention stays owed.
			c.delegateAttentionRestored(id)
		}
		picks = append(picks, id)
	}
	if want := []string{"dlg_a", "dlg_b", "dlg_a", "dlg_b"}; !slices.Equal(picks, want) {
		t.Fatalf("picks = %v, want the two to alternate %v", picks, want)
	}
}

// A child's cold restore first makes each non-resident ancestor resident, and
// it can do that only for an idle one (idleDelegateRestoreCommit). A parent
// that is running without a resident runtime (after a restart, until its
// generation is recovered) makes every restore of the child fail target_busy.
// So a child whose chain can't be made resident waits, neither selected nor
// runnable but still pending, until its parent is resident or idle.
func TestAChildWaitsWhileItsParentIsRunningWithoutARuntime(t *testing.T) {
	t.Parallel()
	c := newAttentionSelectionController(t)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	if !c.noteDelegateAttention("dlg_child", "delegate:dlg_child") {
		t.Fatal("note child attention")
	}

	if delegateID, _, pending := c.nextIdleDelegateAttention(); pending {
		t.Fatalf("selected %s while its parent runs with no resident runtime; its restore can only fail", delegateID)
	}
	if c.hasRunnableDelegateAttention() {
		t.Fatal("attention under a non-resident running parent reads as runnable, so the drive keeps attempting it")
	}
	if !c.hasPendingDelegateAttention() {
		t.Fatal("the child's attention stopped reading as pending; the retry must keep waiting for the parent")
	}

	// Once the parent's runtime is resident, the child restores under it.
	c.mu.Lock()
	c.live["dlg_parent"].runtime = &Session{}
	c.mu.Unlock()
	if delegateID, _, pending := c.nextIdleDelegateAttention(); !pending || delegateID != "dlg_child" {
		t.Fatalf("with the parent resident: selected %q pending=%t, want dlg_child", delegateID, pending)
	}
}

// An idle, non-resident parent is no obstacle: the child's restore restores it
// first.
func TestAChildUnderAnIdleColdParentIsSelected(t *testing.T) {
	t.Parallel()
	c := newAttentionSelectionController(t)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	if !c.noteDelegateAttention("dlg_child", "delegate:dlg_child") {
		t.Fatal("note child attention")
	}
	if delegateID, _, pending := c.nextIdleDelegateAttention(); !pending || delegateID != "dlg_child" {
		t.Fatalf("under an idle cold parent: selected %q pending=%t, want dlg_child", delegateID, pending)
	}
}

// The walk continues past an idle ancestor: an idle parent can be restored,
// but not under a grandparent that is running without a resident runtime, so
// the grandchild waits for the grandparent the same way. Once the
// grandparent is resident, the chain restores and the grandchild is selected.
func TestAGrandchildWaitsWhileItsGrandparentIsRunningWithoutARuntime(t *testing.T) {
	t.Parallel()
	c := newAttentionSelectionController(t)
	seedDelegateControllerRunning(t, c, "dlg_grandparent", "")
	seedDelegateControllerIdle(t, c, "dlg_parent", "dlg_grandparent")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	if !c.noteDelegateAttention("dlg_child", "delegate:dlg_child") {
		t.Fatal("note child attention")
	}

	if delegateID, _, pending := c.nextIdleDelegateAttention(); pending {
		t.Fatalf("selected %s under a grandparent running with no resident runtime; its restore can only fail", delegateID)
	}
	if c.hasRunnableDelegateAttention() {
		t.Fatal("attention under a non-resident running grandparent reads as runnable")
	}
	if !c.hasPendingDelegateAttention() {
		t.Fatal("the child's attention stopped reading as pending; the retry must keep waiting")
	}

	c.mu.Lock()
	c.live["dlg_grandparent"].runtime = &Session{}
	c.mu.Unlock()
	if delegateID, _, pending := c.nextIdleDelegateAttention(); !pending || delegateID != "dlg_child" {
		t.Fatalf("with the grandparent resident: selected %q pending=%t, want dlg_child", delegateID, pending)
	}
}

// #3725: attention that reaches a running delegate and is shown to its model
// in a settled request of that same generation is consumed with it. The
// delegate does not start another generation for it, so it never repeats
// its handoff, and its parent's next message still resumes it.
func TestDelegatePresentedAttentionDoesNotEarnSuccessorGeneration(t *testing.T) {
	var root *Session
	var fixture coldDelegateFixture
	fixture, root = newAttentionDriveFixture(t,
		func(llm.Request) llm.Response {
			sub := root.subagents.get(fixture.childID)
			armStableSupervisionAttention(t, sub, "attention:mid-run", "gate job finished: exit 0")
			return agenttest.CommunicateResponse(false, "running gates")
		},
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "gate job finished") {
				t.Errorf("second request did not present the mid-run attention")
			}
			return agenttest.FinalResponse("handoff: committed, waiting for review")
		},
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "FOLLOW-UP: also check the migration") {
				t.Errorf("third request is not the parent's follow-up")
			}
			return agenttest.FinalResponse("migration checked")
		},
	)
	sub := warmAttentionDelegate(t, root, fixture)
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want 2 (a successor generation re-ran the delegate)", got)
	}
	if got := attentionRunStarts(t, fixture); got != 0 {
		t.Fatalf("attention generations = %d, want 0", got)
	}
	if present, _ := childAttentionRow(t, sub, "attention:mid-run"); present {
		t.Fatal("mid-run attention is still queued: the generation that presented it must consume it")
	}
	// The delegate does not stay marked as needing attention it consumed.
	waitForDelegateNeedsAttentionClear(t, root.delegateController, fixture.delegateID, "the delegate's needs-attention mark to clear")

	// The parent's next message still resumes the same delegate.
	sendAndAcknowledge(t, root, fixture.delegateID, "FOLLOW-UP: also check the migration")
	waitForStableSupervisionRun(t, root, fixture.childID)
	if got := supervisionRequestCount(fixture.adapter); got != 3 {
		t.Fatalf("provider requests after the follow-up = %d, want 3", got)
	}
	if got := attentionRunStarts(t, fixture); got != 0 {
		t.Fatalf("attention generations after the follow-up = %d, want 0", got)
	}
}

// Attention appended after the generation's last request was built has not
// been shown to the model, so it still wakes the delegate: one attention
// generation, whose request presents it.
func TestDelegateAttentionAfterLastRequestStillWakesTheDelegate(t *testing.T) {
	var root *Session
	var fixture coldDelegateFixture
	fixture, root = newAttentionDriveFixture(t,
		func(llm.Request) llm.Response {
			// This request is already built: the attention lands after the
			// generation's last model boundary.
			sub := root.subagents.get(fixture.childID)
			armStableSupervisionAttention(t, sub, "attention:late", "late gate job finished: exit 1")
			return agenttest.FinalResponse("handoff: committed, waiting for review")
		},
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "late gate job finished") {
				t.Errorf("the attention generation's request did not present the late attention")
			}
			return agenttest.FinalResponse("the late gate run failed; looking into it")
		},
	)
	sub := warmAttentionDelegate(t, root, fixture)
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want 2 (the late attention must start one generation)", got)
	}
	if got := attentionRunStarts(t, fixture); got != 1 {
		t.Fatalf("attention generations = %d, want 1", got)
	}
	if present, _ := childAttentionRow(t, sub, "attention:late"); present {
		t.Fatal("late attention is still queued: its own attention generation must consume it")
	}
}

// Attention that lands after the round snapshots its history but before the
// delegate's leased request takes its own snapshot is in the request the
// model sees, so the generation consumes it like any other presented item and
// starts no successor for it.
func TestDelegateAttentionLandingBetweenRequestSnapshotsIsConsumed(t *testing.T) {
	fixture, root := newAttentionDriveFixture(t,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm") },
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "review finished: approved") {
				t.Errorf("the send's request did not present the attention that landed between snapshots")
			}
			return agenttest.FinalResponse("merged")
		},
	)
	sub := warmAttentionDelegate(t, root, fixture)

	var landOnce sync.Once
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() {
			landOnce.Do(func() {
				armStableSupervisionAttention(t, sub, "attention:between-snapshots", "review finished: approved")
			})
		}
	})
	sendAndAcknowledge(t, root, fixture.delegateID, "FOLLOW-UP: merge it")
	waitForStableSupervisionRun(t, root, fixture.childID)

	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want 2 (an attention generation re-ran the delegate)", got)
	}
	if got := attentionRunStarts(t, fixture); got != 0 {
		t.Fatalf("attention generations = %d, want 0", got)
	}
	if present, _ := childAttentionRow(t, sub, "attention:between-snapshots"); present {
		t.Fatal("attention is still queued: the send generation that presented it must consume it")
	}
}

// A generation that consumed the attention it presented lowers the
// delegate's needs-attention mark itself when it lets go: no attention
// reservation ran to report the consumption, and the parent may never drive
// the child again to reconcile it. Nothing on this root drives the child.
func TestDelegateConsumingPresentedAttentionClearsNeedsAttentionWithoutAParentDrive(t *testing.T) {
	var root *Session
	var fixture coldDelegateFixture
	fixture, root = newAttentionDriveFixture(t,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm") },
		func(llm.Request) llm.Response {
			armStableSupervisionAttention(t, root.subagents.get(fixture.childID), "attention:unserved", "gate job finished: exit 0")
			return agenttest.CommunicateResponse(false, "running gates")
		},
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "gate job finished") {
				t.Errorf("second request of the turn did not present the attention")
			}
			return agenttest.FinalResponse("gates passed")
		},
	)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	sendAndAcknowledge(t, root, fixture.delegateID, "run the gates")
	waitForStableSupervisionRun(t, root, fixture.childID)

	if got := supervisionRequestCount(fixture.adapter); got != 3 {
		t.Fatalf("provider requests = %d, want 3", got)
	}
	if present, _ := childAttentionRow(t, sub, "attention:unserved"); present {
		t.Fatal("attention is still queued, want consumed")
	}
	// The finalize tail clears the mark after the run reads as quiesced.
	waitForDelegateNeedsAttentionClear(t, root.delegateController, fixture.delegateID, "the delegate's needs-attention mark to clear")
}

// A generation that consumed attention it presented while later attention is
// still pending must not leave the consumed item among the delegate's wakes:
// a Stop admitted before the successor generation discards every noted wake,
// and discarding an already-consumed item is a conflicting resolution that
// would leave the stop outstanding.
func TestDelegateStopAfterConsumingPresentedAttentionCompletesWithLaterAttentionPending(t *testing.T) {
	var root *Session
	var fixture coldDelegateFixture
	fixture, root = newAttentionDriveFixture(t,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm") },
		func(llm.Request) llm.Response {
			armStableSupervisionAttention(t, root.subagents.get(fixture.childID), "attention:presented", "gate job finished: exit 0")
			return agenttest.CommunicateResponse(false, "running gates")
		},
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "gate job finished") {
				t.Errorf("second request of the turn did not present the attention")
			}
			// Built after this request: still pending when the generation ends.
			armStableSupervisionAttention(t, root.subagents.get(fixture.childID), "attention:late", "review finished: approved")
			return agenttest.FinalResponse("gates passed")
		},
	)
	sub := warmAttentionDelegate(t, root, fixture)

	// Hold the successor attention drive so the Stop lands before it.
	driveReached := make(chan struct{})
	releaseDrive := make(chan struct{})
	var reachOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseDrive) }) })
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionBeforeDriveClaim = func(child *subagent) {
			// Earlier drives (the mid-run one for the presented item) pass.
			if pending, err := child.sess.pendingDelegateAttentionIDs(); err != nil || !slices.Equal(pending, []string{"attention:late"}) {
				return
			}
			reachOnce.Do(func() { close(driveReached) })
			<-releaseDrive
		}
	})
	sendAndAcknowledge(t, root, fixture.delegateID, "run the gates")
	select {
	case <-driveReached:
	case <-time.After(30 * time.Second):
		t.Fatal("the successor attention drive was not reached")
	}
	if present, _ := childAttentionRow(t, sub, "attention:presented"); present {
		t.Fatal("presented attention is still queued, want consumed")
	}

	controller := root.delegateController
	result, cancelPlan, _, err := controller.StopSubtree(rootDelegateActor(root.delegateRootSessionID), fixture.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	for range 4 {
		plans, err := controller.Reconcile(emptyDelegateReconcileEvidence(controller))
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		for _, plan := range plans.attention {
			if err := controller.executeDelegateAttentionCleanup(plan); err != nil {
				t.Fatalf("discard %q for the stop: %v", plan.attentionID, err)
			}
		}
		if delegateStopDone(controller.stop) {
			break
		}
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop did not complete")
	}
	if present, _ := childAttentionRow(t, sub, "attention:late"); present {
		t.Fatal("late attention is still queued: a stop discards a row no generation accepted")
	}
	releaseOnce.Do(func() { close(releaseDrive) })
}

// A needs-attention clear that fails once after a generation consumed the
// attention it presented is retried without parent activity: the delegate's
// noted wakes stay the retry obligation until a clear lands, and the root's
// attention drive reconciles them against the transcript.
func TestDelegateNeedsAttentionClearRecoversFromATransientFailure(t *testing.T) {
	var root *Session
	var fixture coldDelegateFixture
	fixture, root = newAttentionDriveFixture(t,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm") },
		func(llm.Request) llm.Response {
			armStableSupervisionAttention(t, root.subagents.get(fixture.childID), "attention:clear-retry", "gate job finished: exit 0")
			return agenttest.CommunicateResponse(false, "running gates")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("gates passed") },
	)
	warmAttentionDelegate(t, root, fixture)

	// Fail the first clear's fold read, whichever path makes it.
	compute := attentionReader
	var failedOnce atomic.Bool
	attentionReader = func(history transcript.History, path, sessionID string) (attentionfold.Fold, int64, error) {
		if failedOnce.CompareAndSwap(false, true) {
			return attentionfold.Fold{}, 0, errors.New("transient fold read failure")
		}
		return compute(history, path, sessionID)
	}
	t.Cleanup(func() { attentionReader = compute })

	sendAndAcknowledge(t, root, fixture.delegateID, "run the gates")
	waitForStableSupervisionRun(t, root, fixture.childID)
	waitForDelegateNeedsAttentionClear(t, root.delegateController, fixture.delegateID, "the delegate's needs-attention mark to clear after a failed clear")
	if got := supervisionRequestCount(fixture.adapter); got != 3 {
		t.Fatalf("provider requests = %d, want 3: the retry reconciles without another generation", got)
	}
}

// waitForDelegateNeedsAttentionClear waits until the controller's durable
// state for delegateID no longer raises NeedsAttention.
func waitForDelegateNeedsAttentionClear(t *testing.T, controller *delegateTreeController, delegateID, what string) {
	t.Helper()
	testwait.Until(t, what, func() bool {
		controller.mu.Lock()
		defer controller.mu.Unlock()
		aggregate := controller.durable[delegateID]
		return aggregate != nil && !aggregate.NeedsAttention
	})
}

// childAttentionRow reports whether the child's durable queue still holds the
// row, and whether a stop has quieted it. Slice 2 consumes a child-delegate row
// directly in delegatestore when a settled request presents it, so absence is
// the consumed state and the transcript no longer carries a child mirror.
func childAttentionRow(t *testing.T, sub *subagent, attentionID string) (present, held bool) {
	t.Helper()
	controller := sub.sess.delegateController
	delegateID := sub.sess.owningDelegateID
	if controller == nil || delegateID == "" {
		t.Fatalf("child attention: session %q has no controller identity", sub.sess.id)
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	aggregate := controller.durable[delegateID]
	if aggregate == nil {
		return false, false
	}
	for _, row := range aggregate.PendingAttention {
		if row.AttentionID == attentionID {
			return true, row.HeldThrough > 0
		}
	}
	return false, false
}

// Attention already pending when a leased generation starts is consumed by
// that generation too, once its request shows the model the item. Here the
// item lands on the idle delegate and a delegate_send's reservation wins the
// race against the attention drive: the item is appended without arming the
// drive, so the send's generation is the first to run, and its first request
// presents it.
func TestDelegateAttentionPendingBeforeASendIsConsumedByThatSend(t *testing.T) {
	fixture, root := newAttentionDriveFixture(t,
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm") },
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "review finished: approved") {
				t.Errorf("the send's request did not present the pending attention")
			}
			if !requestContainsText(req, "FOLLOW-UP: merge it") {
				t.Errorf("the send's request is not the parent's follow-up")
			}
			return agenttest.FinalResponse("merged")
		},
	)
	sub := warmAttentionDelegate(t, root, fixture)

	if appended, err := sub.sess.appendDelegateNotificationDurably("attention:before-send", "review finished: approved"); err != nil || !appended {
		t.Fatalf("append pending attention = appended:%t err:%v", appended, err)
	}
	sendAndAcknowledge(t, root, fixture.delegateID, "FOLLOW-UP: merge it")
	waitForStableSupervisionRun(t, root, fixture.childID)

	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want 2 (an attention generation re-ran the delegate)", got)
	}
	if got := attentionRunStarts(t, fixture); got != 0 {
		t.Fatalf("attention generations = %d, want 0", got)
	}
	if present, _ := childAttentionRow(t, sub, "attention:before-send"); present {
		t.Fatal("attention is still queued: the send generation that presented it must consume it")
	}
}

// A delegate turn that presented attention in a settled request and then
// failed consumes the presented item, and the delegate does not
// take on the root's paused-updates rail (no "Background updates paused"
// warning, which belongs to the root). A permanent provider failure gates the
// delegate's attention drive until its parent re-engages, so recovery comes
// from the parent's next message: that generation presents the item and
// consumes it, and no attention generation runs.
func TestDelegateFailedTurnLeavesPresentedAttentionPending(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	var root *Session
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm") },
		func(llm.Request) llm.Response {
			sub := root.subagents.get(fixture.childID)
			armStableSupervisionAttention(t, sub, "attention:failed-turn", "gate job finished: exit 0")
			return agenttest.CommunicateResponse(false, "running gates")
		},
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "gate job finished") {
				t.Errorf("the settled request did not present the attention")
			}
			return agenttest.CommunicateResponse(false, "gates look good, committing")
		},
		// failingRequestAdapter fails the next request with a 401 here.
		func(req llm.Request) llm.Response {
			if !requestContainsText(req, "gate job finished") || !requestContainsText(req, "FOLLOW-UP: try again") {
				t.Errorf("the parent's follow-up request did not present the pending attention")
			}
			return agenttest.FinalResponse("gates passed; committed")
		},
	})
	// Requests, zero-based: 0 warms the delegate; 1 and 2 are the gate turn's
	// settled rounds, 2 presenting the attention; 3 is that turn's next
	// round, which fails.
	fixture.client.Register(&failingRequestAdapter{
		fakeAdapter: fixture.adapter,
		failAt:      3,
		err:         llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil),
	})
	root = restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	childPausedWarnings := pausedWarnings(t, sub.sess)

	sendAndAcknowledge(t, root, fixture.delegateID, "run the gates and commit")
	testwait.Until(t, "the failed generation to settle with its drive gated", func() bool {
		sub.mu.Lock()
		defer sub.mu.Unlock()
		return sub.fatalRunGated && !sub.running && !sub.finalizing && !sub.driving
	})
	if present, held := childAttentionRow(t, sub, "attention:failed-turn"); present || held {
		t.Fatalf("attention row after the failed turn = present:%t held:%t, want consumed by the presented-then-aborted rule", present, held)
	}

	sendAndAcknowledge(t, root, fixture.delegateID, "FOLLOW-UP: try again")
	waitForStableSupervisionRun(t, root, fixture.childID)
	if got := supervisionRequestCount(fixture.adapter); got != 4 {
		t.Fatalf("scripted provider requests = %d, want 4", got)
	}
	if got := attentionRunStarts(t, fixture); got != 0 {
		t.Fatalf("attention generations = %d, want 0", got)
	}
	if present, _ := childAttentionRow(t, sub, "attention:failed-turn"); present {
		t.Fatal("attention is still queued after the follow-up, want consumed")
	}
	if warnings := childPausedWarnings(); len(warnings) != 0 {
		t.Fatalf("child emitted paused-updates warnings %+v, want none: that rail is the root's", warnings)
	}
}

// ---------------------------------------------------------------------------
// delegatestore.AttentionProjectionEligible
// ---------------------------------------------------------------------------

func TestDelegateAttentionProjectionEligible(t *testing.T) {
	t.Run("controller_harness", func(t *testing.T) {
		c, _ := newControllerWithIdleDelegate(t, "dlg_idle")
		c.mu.Lock()
		durable := c.durable
		c.mu.Unlock()
		if !delegatestore.AttentionProjectionEligible(durable, "dlg_idle") {
			t.Fatal("expected idle delegate to be eligible")
		}
		if delegatestore.AttentionProjectionEligible(durable, "nonexistent") {
			t.Fatal("expected nonexistent delegate to NOT be eligible")
		}
	})
	cases := []struct {
		name  string
		state delegatestore.State
		want  bool
	}{
		{name: "nil_aggregate", state: delegatestore.State{"dlg_1": nil}, want: false},
		{name: "not_resumable", state: delegatestore.State{"dlg_1": {Resumable: false}}, want: false},
		{name: "pending_stop", state: delegatestore.State{"dlg_1": {Resumable: true, PendingStopSeq: 5}}, want: false},
		{name: "phase_closed", state: delegatestore.State{"dlg_1": {Resumable: true, Phase: delegatestore.PhaseClosed}}, want: false},
		{name: "phase_stopping", state: delegatestore.State{"dlg_1": {Resumable: true, Phase: delegatestore.PhaseStopping}}, want: false},
		{name: "eligible", state: delegatestore.State{"dlg_1": {Resumable: true, Phase: delegatestore.PhaseIdle}}, want: true},
		{
			name: "ancestor_not_resumable",
			state: delegatestore.State{
				"dlg_1":      {Resumable: true, Phase: delegatestore.PhaseIdle, Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_parent"}},
				"dlg_parent": {Resumable: false},
			},
			want: false,
		},
		{
			name:  "ancestor_nil",
			state: delegatestore.State{"dlg_1": {Resumable: true, Phase: delegatestore.PhaseIdle, Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_missing"}}},
			want:  false,
		},
		{
			name: "ancestor_eligible",
			state: delegatestore.State{
				"dlg_1":      {Resumable: true, Phase: delegatestore.PhaseIdle, Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_parent"}},
				"dlg_parent": {Resumable: true, Phase: delegatestore.PhaseIdle},
			},
			want: true,
		},
		{
			name: "cycle",
			state: delegatestore.State{
				"dlg_1": {Resumable: true, Phase: delegatestore.PhaseIdle, Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_2"}},
				"dlg_2": {Resumable: true, Phase: delegatestore.PhaseIdle, Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_1"}},
			},
			want: false,
		},
		{
			name:  "empty_parent",
			state: delegatestore.State{"dlg_1": {Resumable: true, Phase: delegatestore.PhaseIdle, Descriptor: delegatestore.Descriptor{ParentDelegateID: ""}}},
			want:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := delegatestore.AttentionProjectionEligible(tc.state, "dlg_1"); got != tc.want {
				t.Fatalf("AttentionProjectionEligible() = %v, want %v", got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// noteDelegateAttentionLocked / forgetDelegateAttentionLocked
// ---------------------------------------------------------------------------

func TestNoteDelegateAttentionLocked(t *testing.T) {
	t.Parallel()
	t.Run("empty_delegate_id", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{}
		if c.noteDelegateAttentionForTest("", "att_1") {
			t.Fatalf("expected false for empty delegate ID")
		}
	})
	t.Run("empty_attention_id", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {}}}
		if c.noteDelegateAttentionForTest("dlg_1", "") {
			t.Fatalf("expected false for empty attention ID")
		}
	})
	t.Run("nil_aggregate", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{durable: map[string]*delegatestore.Aggregate{}}
		if c.noteDelegateAttentionForTest("dlg_missing", "att_1") {
			t.Fatalf("expected false for nil aggregate")
		}
	})
	t.Run("new", func(t *testing.T) {
		t.Parallel()
		c, _ := newControllerWithIdleDelegate(t, "dlg_1")
		if !c.noteDelegateAttentionForTest("dlg_1", "att_1") {
			t.Fatalf("expected true for new attention")
		}
		if got := c.attentionWakeIDsForTest("dlg_1"); len(got) != 1 {
			t.Fatalf("queue holds %v, want 1 attention ID", got)
		}
		if _, committed := c.attentionCommittedWakeIDsForTest("dlg_1")["att_1"]; !committed {
			t.Fatal("noting new attention did not mark its wake committed")
		}
		c.mu.Lock()
		needsAttention := c.durable["dlg_1"].NeedsAttention
		c.mu.Unlock()
		if !needsAttention {
			t.Fatal("noting new attention did not derive NeedsAttention from its row")
		}
	})
	t.Run("duplicate", func(t *testing.T) {
		t.Parallel()
		c, _ := newControllerWithIdleDelegate(t, "dlg_1")
		c.seedAttentionRowForTest("dlg_1", "att_1", true)
		if c.noteDelegateAttentionForTest("dlg_1", "att_1") {
			t.Fatalf("expected false for duplicate attention")
		}
	})
	// A start commit copies the rows its generation carries into the durable
	// queue uncommitted. Committing one for the first time reports true and
	// marks the row committed.
	t.Run("commits_copied_rider", func(t *testing.T) {
		t.Parallel()
		c, _ := newControllerWithIdleDelegate(t, "dlg_1")
		c.seedAttentionRowForTest("dlg_1", "att_1", false)
		if !c.noteDelegateAttentionForTest("dlg_1", "att_1") {
			t.Fatalf("expected true for a copied rider's first commit")
		}
		if _, committed := c.attentionCommittedWakeIDsForTest("dlg_1")["att_1"]; !committed {
			t.Fatal("the copied rider was not marked committed")
		}
		if got := c.attentionWakeIDsForTest("dlg_1"); len(got) != 1 {
			t.Fatalf("committing the rider changed the queue to %v, want its one row", got)
		}
	})
}

func TestForgetDelegateAttentionLocked(t *testing.T) {
	t.Parallel()
	t.Run("leaves_other_rows", func(t *testing.T) {
		t.Parallel()
		c, _ := newControllerWithIdleDelegate(t, "dlg_1")
		c.seedAttentionRowForTest("dlg_1", "att_1", true)
		c.seedAttentionRowForTest("dlg_1", "att_2", true)
		c.mu.Lock()
		err := c.forgetDelegateAttentionLocked("dlg_1", "att_1")
		c.mu.Unlock()
		if err != nil {
			t.Fatalf("forget att_1: %v", err)
		}
		if _, exists := attentionWakeIDsOf(c, "dlg_1")["att_1"]; exists {
			t.Fatalf("expected att_1 to be resolved")
		}
		if _, committed := c.attentionCommittedWakeIDsForTest("dlg_1")["att_1"]; committed {
			t.Fatalf("forgetting att_1 left its committed row behind")
		}
		if ids := c.attentionWakeIDsForTest("dlg_1"); len(ids) != 1 {
			t.Fatalf("queue = %v, want dlg_1 to still owe att_2", ids)
		}
	})
	t.Run("last_id_lowers_flag", func(t *testing.T) {
		t.Parallel()
		c, _ := newControllerWithIdleDelegate(t, "dlg_1")
		c.seedAttentionRowForTest("dlg_1", "att_1", true)
		c.mu.Lock()
		err := c.forgetDelegateAttentionLocked("dlg_1", "att_1")
		rows := len(c.durable["dlg_1"].PendingAttention)
		needsAttention := c.durable["dlg_1"].NeedsAttention
		c.mu.Unlock()
		if err != nil {
			t.Fatalf("forget att_1: %v", err)
		}
		if rows != 0 {
			t.Fatalf("expected an empty queue once the last ID is forgotten, got %d rows", rows)
		}
		if needsAttention {
			t.Fatal("forgetting the last row left NeedsAttention raised")
		}
	})
	t.Run("non_existent_is_noop", func(t *testing.T) {
		t.Parallel()
		c, _ := newControllerWithIdleDelegate(t, "dlg_1")
		c.seedAttentionRowForTest("dlg_1", "att_1", true)
		c.mu.Lock()
		before := c.durable["dlg_1"].ProjectionRevision
		err := c.forgetDelegateAttentionLocked("dlg_1", "att_missing")
		after := c.durable["dlg_1"].ProjectionRevision
		c.mu.Unlock()
		if err != nil {
			t.Fatalf("forgetting a missing ID: %v", err)
		}
		if after != before {
			t.Fatalf("forgetting a missing ID appended an event: revision %d -> %d", before, after)
		}
		if _, kept := attentionWakeIDsOf(c, "dlg_1")["att_1"]; !kept {
			t.Fatal("forgetting a missing ID resolved an existing row")
		}
	})
}

// ---------------------------------------------------------------------------
// hasPendingDelegateAttention / attention nil & empty guards
// ---------------------------------------------------------------------------

func TestHasPendingDelegateAttention(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		c    *delegateTreeController
		want bool
	}{
		{name: "nil_controller", c: nil, want: false},
		{name: "empty", c: &delegateTreeController{attention: map[string]*delegateAttentionState{}, durable: map[string]*delegatestore.Aggregate{}}, want: false},
		{name: "with_pending", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Resumable: true, Phase: delegatestore.PhaseIdle, PendingAttention: []delegatestore.PendingAttention{{AttentionID: "att_1", Committed: true}}}}}, want: true},
		{name: "not_resumable", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Resumable: false, PendingAttention: []delegatestore.PendingAttention{{AttentionID: "att_1", Committed: true}}}}}, want: false},
		{name: "empty_queue", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Resumable: true}}}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.c.hasPendingDelegateAttention(); got != tc.want {
				t.Fatalf("hasPendingDelegateAttention() = %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("closed_phase", func(t *testing.T) {
		t.Parallel()
		c, _ := newDelegateControllerTestHarness(t, 4, 2)
		seedDelegateControllerIdle(t, c, "dlg_1", "")
		if !c.noteDelegateAttention("dlg_1", "att_1") {
			t.Fatal("note delegate attention")
		}
		closeDelegateControllerResumability(t, c, "dlg_1", "test-closure")
		c.mu.Lock()
		aggregate := c.durable["dlg_1"]
		c.mu.Unlock()
		if aggregate == nil || aggregate.Resumable || aggregate.Phase != delegatestore.PhaseClosed {
			t.Fatalf("folded closed aggregate = %#v, want closed and not resumable", aggregate)
		}
		if c.hasPendingDelegateAttention() {
			t.Fatalf("expected false for a closed delegate's retained wake")
		}
	})
	t.Run("idle_delegate_no_pending", func(t *testing.T) {
		c, _ := newControllerWithIdleDelegate(t, "dlg_idle")
		if c.hasPendingDelegateAttention() {
			t.Fatal("expected false with no pending attention")
		}
	})
}

func TestDelegateAttentionNilAndEmptyGuards(t *testing.T) {
	t.Run("has_runnable_nil", func(t *testing.T) {
		t.Parallel()
		var c *delegateTreeController
		if c.hasRunnableDelegateAttention() {
			t.Fatalf("expected false for nil controller")
		}
	})
	t.Run("has_runnable_empty", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{attention: map[string]*delegateAttentionState{}, durable: map[string]*delegatestore.Aggregate{}}
		if c.hasRunnableDelegateAttention() {
			t.Fatalf("expected false for empty")
		}
	})
	t.Run("retry_later_nil", func(t *testing.T) {
		t.Parallel()
		var c *delegateTreeController
		c.retryDelegateAttentionLater()
	})
	t.Run("retry_later_nil_root", func(t *testing.T) {
		t.Parallel()
		(&delegateTreeController{}).retryDelegateAttentionLater()
	})
	t.Run("next_idle_nil", func(t *testing.T) {
		t.Parallel()
		var c *delegateTreeController
		if _, _, ok := c.nextIdleDelegateAttention(); ok {
			t.Fatalf("expected false for nil controller")
		}
	})
	t.Run("next_idle_empty", func(t *testing.T) {
		t.Parallel()
		c := &delegateTreeController{attention: map[string]*delegateAttentionState{}, durable: map[string]*delegatestore.Aggregate{}}
		if _, _, ok := c.nextIdleDelegateAttention(); ok {
			t.Fatalf("expected false for empty")
		}
	})
	t.Run("next_idle_no_pending", func(t *testing.T) {
		c, _ := newControllerWithIdleDelegate(t, "dlg_idle")
		if _, _, pending := c.nextIdleDelegateAttention(); pending {
			t.Fatal("expected pending=false with no attention")
		}
	})
	t.Run("permanently_fenced_nil", func(t *testing.T) {
		t.Parallel()
		var c *delegateTreeController
		if c.permanentlyFencedDelegateAttention() != nil {
			t.Fatalf("expected nil for nil controller")
		}
	})
	t.Run("permanently_fenced_empty", func(t *testing.T) {
		c, _ := newControllerWithIdleDelegate(t, "dlg_idle")
		if plans := c.permanentlyFencedDelegateAttention(); len(plans) != 0 {
			t.Fatalf("expected 0 fenced plans, got %d", len(plans))
		}
	})
	t.Run("note_attention_nil", func(t *testing.T) {
		t.Parallel()
		var c *delegateTreeController
		if c.noteDelegateAttention("dlg_1", "att_1") {
			t.Fatalf("expected false for nil controller")
		}
	})
}

func TestTryOpenDelegateAttention(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		c           *delegateTreeController
		delegateID  string
		attentionID string
	}{
		{name: "nil_controller", c: nil, delegateID: "dlg_1", attentionID: "att_1"},
		{name: "empty_delegate_id", c: &delegateTreeController{}, delegateID: "", attentionID: "att_1"},
		{name: "empty_attention_id", c: &delegateTreeController{}, delegateID: "dlg_1", attentionID: ""},
		{name: "nil_aggregate", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{}}, delegateID: "dlg_missing", attentionID: "att_1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, _, _, _, err := tc.c.tryOpenDelegateAttention(tc.delegateID, tc.attentionID); err == nil || !errors.Is(err, errDelegateNotControllable) {
				t.Fatalf("expected errDelegateNotControllable, got %v", err)
			}
		})
	}
	t.Run("already_exists", func(t *testing.T) {
		t.Parallel()
		c, _ := newControllerWithIdleDelegate(t, "dlg_1")
		c.seedAttentionRowForTest("dlg_1", "att_1", true)
		added, blocker, _, emit, err := c.tryOpenDelegateAttention("dlg_1", "att_1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if added {
			t.Fatalf("expected added=false for a committed row")
		}
		if blocker != nil {
			t.Fatalf("expected nil blocker")
		}
		if emit {
			t.Fatalf("expected emit=false")
		}
	})
}

func TestDelegateAttentionWillRaiseLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		durable    map[string]*delegatestore.Aggregate
		delegateID string
		want       bool
	}{
		{name: "nil_aggregate", durable: map[string]*delegatestore.Aggregate{}, delegateID: "dlg_missing", want: false},
		{name: "needs_attention", durable: map[string]*delegatestore.Aggregate{"dlg_1": {NeedsAttention: true, Resumable: true, Phase: delegatestore.PhaseIdle}}, delegateID: "dlg_1", want: false},
		{name: "not_resumable", durable: map[string]*delegatestore.Aggregate{"dlg_1": {NeedsAttention: false, Resumable: false}}, delegateID: "dlg_1", want: false},
		{name: "pending_stop", durable: map[string]*delegatestore.Aggregate{"dlg_1": {NeedsAttention: false, Resumable: true, PendingStopSeq: 5}}, delegateID: "dlg_1", want: false},
		{name: "phase_closed", durable: map[string]*delegatestore.Aggregate{"dlg_1": {NeedsAttention: false, Resumable: true, Phase: delegatestore.PhaseClosed}}, delegateID: "dlg_1", want: false},
		{name: "phase_stopping", durable: map[string]*delegatestore.Aggregate{"dlg_1": {NeedsAttention: false, Resumable: true, Phase: delegatestore.PhaseStopping}}, delegateID: "dlg_1", want: false},
		{name: "eligible", durable: map[string]*delegatestore.Aggregate{"dlg_1": {NeedsAttention: false, Resumable: true, Phase: delegatestore.PhaseIdle}}, delegateID: "dlg_1", want: true},
		{name: "repairs_unraised_queued_row", durable: map[string]*delegatestore.Aggregate{"dlg_1": {NeedsAttention: false, Resumable: true, Phase: delegatestore.PhaseIdle, PendingAttention: []delegatestore.PendingAttention{{AttentionID: "att_1", Committed: true}}}}, delegateID: "dlg_1", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &delegateTreeController{durable: tc.durable}
			if got := c.delegateAttentionWillRaiseLocked(tc.delegateID); got != tc.want {
				t.Fatalf("delegateAttentionWillRaiseLocked(%q) = %v, want %v", tc.delegateID, got, tc.want)
			}
		})
	}
}

func TestDelegateAttentionWakeEligibleLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		c          *delegateTreeController
		delegateID string
		want       bool
	}{
		{name: "closing", c: &delegateTreeController{closing: true, durable: map[string]*delegatestore.Aggregate{"dlg_1": {}}}, delegateID: "dlg_1", want: false},
		{name: "nil_aggregate", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{}}, delegateID: "dlg_missing", want: false},
		{name: "not_idle", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Phase: delegatestore.PhaseRunning, Resumable: true}}}, delegateID: "dlg_1", want: false},
		{name: "not_resumable", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: false}}}, delegateID: "dlg_1", want: false},
		{name: "pending_stop", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true, PendingStopSeq: 3}}}, delegateID: "dlg_1", want: false},
		{name: "with_binding", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true}}, live: map[string]*delegateLiveState{"dlg_1": {binding: &delegateRuntimeBinding{}}}}, delegateID: "dlg_1", want: false},
		{name: "with_recovery", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true}}, live: map[string]*delegateLiveState{"dlg_1": {recoveryRequired: true}}}, delegateID: "dlg_1", want: false},
		{name: "eligible", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true}}}, delegateID: "dlg_1", want: true},
		{name: "attention_reservation", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true}}, reservations: map[uint64]*delegateStartRecord{1: {delegateID: "dlg_1", trigger: delegatestore.TriggerAttention}}}, delegateID: "dlg_1", want: true},
		{name: "non_attention_reservation", c: &delegateTreeController{durable: map[string]*delegatestore.Aggregate{"dlg_1": {Phase: delegatestore.PhaseIdle, Resumable: true}}, reservations: map[uint64]*delegateStartRecord{1: {delegateID: "dlg_1", trigger: delegatestore.TriggerOwnerInput}}}, delegateID: "dlg_1", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.c.delegateAttentionWakeEligibleLocked(tc.delegateID); got != tc.want {
				t.Fatalf("delegateAttentionWakeEligibleLocked(%q) = %v, want %v", tc.delegateID, got, tc.want)
			}
		})
	}
}

// A finalizer can read a pending row, lose the controller lock to a stop that
// resolves or discards it, and then arm that stale identity. The arm must see
// the journal resolution under c.mu and become a clean no-op, while a fresh
// delivery still queues and raises NeedsAttention.
func TestOpenDelegateAttentionIgnoresResolvedRow(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	const (
		staleID = "attention-resolved-late"
		freshID = "attention-fresh-after-resolved"
	)
	if !c.noteDelegateAttentionForTest("dlg_target", staleID) {
		t.Fatal("seed the stale attention row")
	}
	if err := c.forgetDelegateAttention("dlg_target", staleID); err != nil {
		t.Fatalf("resolve the stale attention row: %v", err)
	}
	added, err := c.openDelegateAttention("dlg_target", staleID)
	if err != nil || added {
		t.Fatalf("late arm of a resolved row = added:%t err:%v, want a no-op", added, err)
	}
	if rows := pendingAttentionRowsForTest(t, c, "dlg_target"); len(rows) != 0 {
		t.Fatalf("resolved row was resurrected: %#v", rows)
	}
	if needsAttentionForTest(t, c, "dlg_target") {
		t.Fatal("late arm of a resolved row raised NeedsAttention")
	}

	added, err = c.openDelegateAttention("dlg_target", freshID)
	if err != nil || !added {
		t.Fatalf("fresh arm = added:%t err:%v, want the row queued and its wake raised", added, err)
	}
	rows := pendingAttentionRowsForTest(t, c, "dlg_target")
	if len(rows) != 1 || rows[0].AttentionID != freshID || !rows[0].Committed {
		t.Fatalf("fresh delivery rows = %#v, want one committed %q row", rows, freshID)
	}
	if !needsAttentionForTest(t, c, "dlg_target") {
		t.Fatal("fresh arm did not raise NeedsAttention")
	}
}

// ---------------------------------------------------------------------------
// Restored attention cleanup
// ---------------------------------------------------------------------------

// newIdleDelegateWithColdAttention seeds an idle dlg_target controller whose
// cold transcript carries attentionID, the state a restored delegate is in.
func newIdleDelegateWithColdAttention(t *testing.T, attentionID string) *delegateTreeController {
	t.Helper()
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", attentionID)
	return c
}

// stopAndReconcileAttention stops dlg_target through the real stop path and
// returns the attention cleanup plans Reconcile produced.
func stopAndReconcileAttention(t *testing.T, c *delegateTreeController) ([]delegateAttentionCleanupPlan, error) {
	t.Helper()
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collect evidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	return plans.attention, err
}

func TestDelegateControllerCloseExecutesColdAttentionCleanup(t *testing.T) {
	c := newIdleDelegateWithColdAttention(t, "attention-close")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close with synchronously repairable attention: %v", err)
	}
	// Close resolves the cold row in delegatestore; no transcript marker is
	// written, so the journal is the record of the repair.
	c.mu.Lock()
	_, resolved := c.durable["dlg_target"].ResolvedAttention["attention-close"]
	pendingRows := append([]delegatestore.PendingAttention(nil), c.durable["dlg_target"].PendingAttention...)
	c.mu.Unlock()
	if !resolved || len(pendingRows) != 0 {
		t.Fatalf("attention after close resolved=%t pending=%#v, want the journal resolution", resolved, pendingRows)
	}
}

// A restart between a busy-class refusal and the retry that would present the
// reopened row must not read the transcript as one delegate owing two
// generations: the consume markers the failed starts left behind claim the
// same unjournaled generation — the source's claim and the reopened row's own
// claim, one reopen identity deeper per refusal — and both are superseded by
// the pending row their reopens re-delivered. The restore read skips any
// claim whose reopen row exists as pending content: the reopened row presents
// through the ordinary pending path, so admitting the superseded source would
// double-present the report, and the chain's second claim would read as a
// second owed generation — an error that recurs on every restart, because
// nothing rewrites the transcript.
func TestDelegateAttentionRestoreSkipsSupersededResumeClaims(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 8, 8)
	const chainedID = "dlg_reopen_chain"
	const singleID = "dlg_reopen_single"
	seedDelegateControllerIdle(t, c, chainedID, "")
	seedDelegateControllerIdle(t, c, singleID, "")

	const report = "the retained child's report"
	chainedPath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-"+chainedID+".transcript.jsonl")
	const source = "delegate:chain-source"
	firstReopen := conversation.ReopenID(source, 1)
	secondReopen := conversation.ReopenID(firstReopen, 1)
	appendColdAttentionRow(t, chainedPath, "child-"+chainedID, source, report)
	appendColdAttentionRow(t, chainedPath, "child-"+chainedID, firstReopen, report)
	appendColdAttentionRow(t, chainedPath, "child-"+chainedID, secondReopen, report)
	appendColdConsumedClaim(t, chainedPath, "child-"+chainedID, source, 1)
	appendColdConsumedClaim(t, chainedPath, "child-"+chainedID, firstReopen, 1)

	singlePath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-"+singleID+".transcript.jsonl")
	const singleSource = "delegate:single-source"
	singleReopen := conversation.ReopenID(singleSource, 1)
	appendColdAttentionRow(t, singlePath, "child-"+singleID, singleSource, report)
	appendColdAttentionRow(t, singlePath, "child-"+singleID, singleReopen, report)
	appendColdConsumedClaim(t, singlePath, "child-"+singleID, singleSource, 1)

	owed, err := c.owedAttentionStartsFromTranscripts()
	if err != nil {
		t.Fatalf("restore read of a reopen-chain transcript: %v", err)
	}
	for _, start := range owed {
		if start.delegateID == chainedID || start.delegateID == singleID {
			t.Fatalf("restore admitted generation %d for superseded attention %q on %s; the pending reopened row owns the presentation",
				start.generation, start.attentionID, start.delegateID)
		}
	}
	// The reopened rows are what the restart presents: one pending row per
	// delegate, the deepest chain member, and the superseded sources resolved.
	chainedFold, foldErr := attentionfold.Read(chainedPath, "child-"+chainedID)
	if foldErr != nil {
		t.Fatalf("read the chained delegate's fold: %v", foldErr)
	}
	if pending := chainedFold.PendingIDs(); len(pending) != 1 || pending[0] != secondReopen {
		t.Fatalf("the chained delegate's pending attention = %#v, want only the twice-reopened row %q", pending, secondReopen)
	}
	singleFold, foldErr := attentionfold.Read(singlePath, "child-"+singleID)
	if foldErr != nil {
		t.Fatalf("read the single-reopen delegate's fold: %v", foldErr)
	}
	if pending := singleFold.PendingIDs(); len(pending) != 1 || pending[0] != singleReopen {
		t.Fatalf("the single-reopen delegate's pending attention = %#v, want only the reopened row %q", pending, singleReopen)
	}
}

func TestDelegateAttentionAppendFailureLeavesStopPending(t *testing.T) {
	c := newIdleDelegateWithColdAttention(t, "attention-failure")
	plans, err := stopAndReconcileAttention(t, c)
	if err != nil || len(plans) != 1 {
		t.Fatalf("Reconcile attention plans = %#v, err=%v", plans, err)
	}
	// The discard appends its resolution to delegatestore; a failed journal
	// append must leave the stop pending rather than complete it.
	journalDown := errors.New("delegate journal unavailable")
	c.appendFault = func(events []delegatestore.Event) error {
		for _, event := range events {
			if event.AttentionResolved != nil && event.AttentionResolved.AttentionID == "attention-failure" {
				return journalDown
			}
		}
		return nil
	}
	t.Cleanup(func() { c.appendFault = nil })
	if err := c.executeDelegateAttentionCleanup(plans[0]); !errors.Is(err, journalDown) {
		t.Fatalf("attention cleanup with a failing journal = %v, want %v", err, journalDown)
	}
	if c.stop == nil {
		t.Fatal("attention append failure completed stop")
	}
}

func TestDelegateAttentionCleanupRejectsNilRuntimeReplacementAndStaleEvidence(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*delegateTreeController)
	}{
		{
			name: "nil runtime replaced",
			mutate: func(c *delegateTreeController) {
				c.live["dlg_target"] = &delegateLiveState{runtime: &Session{}}
				c.evidenceVersion++
			},
		},
		{
			name: "evidence version changed",
			mutate: func(c *delegateTreeController) {
				c.evidenceVersion++
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newIdleDelegateWithColdAttention(t, "attention-stale")
			plans, err := stopAndReconcileAttention(t, c)
			if err != nil || len(plans) != 1 || plans[0].runtime != nil {
				t.Fatalf("Reconcile attention plans = %#v, err=%v", plans, err)
			}
			c.mu.Lock()
			test.mutate(c)
			c.mu.Unlock()
			if err := c.executeDelegateAttentionCleanup(plans[0]); !errors.Is(err, errDelegateStaleLease) {
				t.Fatalf("stale cleanup error = %v, want stale lease", err)
			}
			// A rejected cleanup resolves nothing: the journal never records the
			// stale report and the stop stays pending.
			c.mu.Lock()
			_, resolved := c.durable["dlg_target"].ResolvedAttention["attention-stale"]
			stopPending := c.stop != nil
			c.mu.Unlock()
			if resolved || !stopPending {
				t.Fatalf("stale report state resolved=%t stopPending=%t, want unresolved and pending", resolved, stopPending)
			}
		})
	}
}

// TestReconcileDelegateAttentionFromTranscripts_Empty covers the happy path
// with no eligible delegates (lines 70-76, 96-100).
func TestReconcileDelegateAttentionFromTranscripts_Empty(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Live attention cleanup
// ---------------------------------------------------------------------------

func TestDelegateAttentionCleanupRejectsReplacedRuntime(t *testing.T) {
	c := newIdleDelegateWithColdAttention(t, "attention-stale")
	path := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_target.transcript.jsonl")
	originalWriter, _, err := transcript.OpenWriterForSession(path, "child-dlg_target")
	if err != nil {
		t.Fatalf("OpenWriterForSession original runtime: %v", err)
	}
	defer func() { _ = originalWriter.Close() }()
	original := &Session{id: "child-dlg_target", stateDir: c.stateDir, transcript: originalWriter}
	original.recorder.Attach()
	c.live["dlg_target"] = &delegateLiveState{runtime: original}
	plans, err := stopAndReconcileAttention(t, c)
	if err != nil || len(plans) != 1 || plans[0].runtime != original {
		t.Fatalf("Reconcile attention plans = %#v, err=%v", plans, err)
	}
	c.mu.Lock()
	c.live["dlg_target"].runtime = &Session{}
	c.evidenceVersion++
	c.mu.Unlock()
	if err := c.executeDelegateAttentionCleanup(plans[0]); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("cleanup after runtime replacement = %v, want stale lease", err)
	}
	if c.stop == nil {
		t.Fatal("stale runtime report completed stop")
	}
}

func TestDelegateControllerLiveAttentionCleanupKeepsOneWriterSequence(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	sessionID := "child-dlg_target"
	path := schema.SessionTranscriptPath(c.stateDir, sessionID)
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	runtime := &Session{id: sessionID, stateDir: c.stateDir, transcript: writer}
	runtime.recorder.Attach()
	attention := schema.NewTurn(schema.TurnSteering, llm.User("attention"))
	attention.AttentionID = "attention-live"
	if err := runtime.writeTranscriptDurable(attention); err != nil {
		t.Fatalf("write attention: %v", err)
	}
	c.live["dlg_target"] = &delegateLiveState{runtime: runtime}
	plans, err := stopAndReconcileAttention(t, c)
	if err != nil || len(plans) != 1 || plans[0].runtime != runtime {
		t.Fatalf("attention plans = %#v err=%v", plans, err)
	}
	if err := c.executeDelegateAttentionCleanup(plans[0]); err != nil {
		t.Fatalf("execute live cleanup: %v", err)
	}
	c.mu.Lock()
	_, resolved := c.durable["dlg_target"].ResolvedAttention["attention-live"]
	c.mu.Unlock()
	if !resolved {
		t.Fatal("live cleanup did not resolve the row in the journal")
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("recollect after live cleanup: %v", err)
	}
	if _, err := c.Reconcile(evidence); err != nil {
		t.Fatalf("complete stop after live cleanup: %v", err)
	}
	if c.stop != nil {
		t.Fatalf("stop remained after live cleanup: %#v", c.stop)
	}
	ordinary := schema.NewTurn(schema.TurnSteering, llm.User("resident write after cleanup"))
	if err := runtime.writeTranscriptDurable(ordinary); err != nil {
		t.Fatalf("resident write after cleanup: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close writer: %v", err)
	}
	reopened, entries, err := transcript.OpenWriterForSession(path, sessionID)
	if err != nil {
		t.Fatalf("reopen one-writer transcript: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close reopened writer: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entry count = %d, want attention and the resident write", len(entries))
	}
	for i, entry := range entries {
		if entry.Seq != i {
			t.Fatalf("entry %d sequence = %d, want %d", i, entry.Seq, i)
		}
	}
	if entries[1].Turn.Message.Text() != "resident write after cleanup" {
		t.Fatalf("one-writer entry order = %#v", entries)
	}
}

func TestDelegateControllerStopRescansAttentionCreatedByCancellation(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	path := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_target.transcript.jsonl")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "attention-before-cancel")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	c.live["dlg_target"].binding.cancel = func() {
		appendDelegateAttentionTurn(t, path, "child-dlg_target", "attention-from-cancel")
		if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
			t.Fatalf("FinishGeneration from cancellation: %v", err)
		}
	}
	result, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.drainStopForClose(ctx, c.stopForResult(result)); err != nil {
		t.Fatalf("drain cancellation attention: %v", err)
	}
	// The drain resolves both rows in delegatestore -- the one the evidence
	// snapshot carried and the one cancellation created after it -- and the
	// transcript keeps both messages because a child resolution writes no marker.
	c.mu.Lock()
	aggregate := c.durable["dlg_target"]
	stopPending := c.stop != nil
	resolved := make([]bool, 0, 2)
	for _, attentionID := range []string{"attention-before-cancel", "attention-from-cancel"} {
		_, done := aggregate.ResolvedAttention[attentionID]
		resolved = append(resolved, done)
	}
	pendingRows := append([]delegatestore.PendingAttention(nil), aggregate.PendingAttention...)
	c.mu.Unlock()
	if !resolved[0] || !resolved[1] || len(pendingRows) != 0 || stopPending {
		t.Fatalf("attention after the drain resolved=%v pending=%#v stopPending=%t, want both resolved and the stop complete", resolved, pendingRows, stopPending)
	}
}

// ---------------------------------------------------------------------------
// Owed attention admission and cleanup guards
// ---------------------------------------------------------------------------

func TestTakeOwedAttentionAdmissionNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	if c.takeOwedAttentionAdmission() {
		t.Fatalf("expected false for nil controller")
	}
}

// ---------------------------------------------------------------------------
// finalizationReadyForLeaseLocked / claims
// ---------------------------------------------------------------------------

func TestFinalizationReadyForLeaseLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		setup   func() (*delegateTreeController, delegateLease, *delegateLiveState)
		wantErr error
	}{
		{
			name: "quiet_claim_active",
			setup: func() (*delegateTreeController, delegateLease, *delegateLiveState) {
				return &delegateTreeController{}, delegateLease{delegateID: "dlg_1"}, &delegateLiveState{quietClaim: &delegateQuietAttentionClaim{}}
			},
			wantErr: errDelegateTargetBusy,
		},
		{
			name: "no_claim",
			setup: func() (*delegateTreeController, delegateLease, *delegateLiveState) {
				return &delegateTreeController{settlementClaims: map[uint64]*delegateSettlementClaim{}}, delegateLease{delegateID: "dlg_1"}, &delegateLiveState{}
			},
		},
		{
			name: "with_claim",
			setup: func() (*delegateTreeController, delegateLease, *delegateLiveState) {
				c, claim := readySettlementFixture()
				return c, claim.lease, c.live["dlg_1"]
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, lease, live := tc.setup()
			err := c.finalizationReadyForLeaseLocked(lease, live)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("finalizationReadyForLeaseLocked() = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestHasSettlementClaimLocked(t *testing.T) {
	t.Run("running_delegate_no_claim", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_target")
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.hasSettlementClaimLocked(delegateLease{delegateID: "dlg_target", generation: 1}) {
			t.Fatal("expected false with no settlement claim")
		}
	})
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	cases := []struct {
		name   string
		claims map[uint64]*delegateSettlementClaim
		query  delegateLease
		want   bool
	}{
		{name: "empty", claims: map[uint64]*delegateSettlementClaim{}, query: lease, want: false},
		{name: "found", claims: map[uint64]*delegateSettlementClaim{1: {lease: lease}}, query: lease, want: true},
		{name: "different_generation", claims: map[uint64]*delegateSettlementClaim{1: {lease: lease}}, query: delegateLease{delegateID: "dlg_1", generation: 2}, want: false},
		{name: "nil_claim", claims: map[uint64]*delegateSettlementClaim{1: nil}, query: lease, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &delegateTreeController{settlementClaims: tc.claims}
			if got := c.hasSettlementClaimLocked(tc.query); got != tc.want {
				t.Fatalf("hasSettlementClaimLocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHasSteeringClaimLocked(t *testing.T) {
	t.Run("running_delegate_no_claim", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_target")
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.hasSteeringClaimLocked(delegateLease{delegateID: "dlg_target", generation: 1}) {
			t.Fatal("expected false with no steering claim")
		}
	})
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	cases := []struct {
		name   string
		claims map[uint64]*delegateSteeringClaim
		want   bool
	}{
		{name: "empty", claims: map[uint64]*delegateSteeringClaim{}, want: false},
		{name: "found", claims: map[uint64]*delegateSteeringClaim{1: {lease: lease}}, want: true},
		{name: "nil_claim", claims: map[uint64]*delegateSteeringClaim{1: nil}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &delegateTreeController{steeringClaims: tc.claims}
			if got := c.hasSteeringClaimLocked(lease); got != tc.want {
				t.Fatalf("hasSteeringClaimLocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReleaseSettlementClaimLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		settlement map[uint64]*delegateSettlementClaim
		stop       *delegateStopState
		releaseID  uint64
	}{
		{name: "basic", settlement: map[uint64]*delegateSettlementClaim{1: {}}, releaseID: 1},
		{name: "with_stop", settlement: map[uint64]*delegateSettlementClaim{1: {}}, stop: &delegateStopState{settlementClaims: map[uint64]struct{}{1: {}}}, releaseID: 1},
		{name: "non_existent", settlement: map[uint64]*delegateSettlementClaim{}, releaseID: 999},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &delegateTreeController{settlementClaims: tc.settlement, stop: tc.stop}
			c.releaseSettlementClaimLocked(tc.releaseID)
			if _, exists := c.settlementClaims[tc.releaseID]; exists {
				t.Fatalf("expected claim %d to be deleted", tc.releaseID)
			}
			if tc.stop != nil {
				if _, exists := c.stop.settlementClaims[tc.releaseID]; exists {
					t.Fatalf("expected claim %d to be deleted from stop", tc.releaseID)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// releaseSettlementClaimsForLeaseLocked
// ---------------------------------------------------------------------------

func TestReleaseSettlementClaimsForLeaseLocked(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{
			1: {lease: lease},
			2: {lease: delegateLease{delegateID: "dlg_2", generation: 1}},
		},
	}
	c.releaseSettlementClaimsForLeaseLocked(lease)
	if _, exists := c.settlementClaims[1]; exists {
		t.Fatalf("expected claim 1 to be deleted")
	}
	if _, exists := c.settlementClaims[2]; !exists {
		t.Fatalf("expected claim 2 to remain")
	}
}

// TestStoppedGenerationFinishEventIsTheSingleHome pins the stop-finish decision
// that the generation finish reducer and the start-failure and recovery
// finishers now share. Rebuilding the stopped outcome, reason, packet, or
// delivery ID by hand at any site is how the copies drift, so this is the
// regression test for the fold. It fails to build before the shared home
// exists.
func TestStoppedGenerationFinishEventIsTheSingleHome(t *testing.T) {
	lease := delegateLease{delegateID: "dlg_target", generation: 3}
	endedAt := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	wantDelivery := "dlg_target/delivery/3"

	t.Run("synthetic stopped packet", func(t *testing.T) {
		event, deliveryID := stoppedGenerationFinishEvent(lease, nil, endedAt)
		if deliveryID != wantDelivery {
			t.Fatalf("deliveryID = %q, want %q", deliveryID, wantDelivery)
		}
		assertStoppedGenerationFinishEvent(t, event, lease, endedAt, wantDelivery, delegatetree.StoppedTerminalPacket())
	})

	t.Run("run-loop packet is carried", func(t *testing.T) {
		supplied := delegatetree.TerminalErrorPacket("cancelled on the way out")
		event, _ := stoppedGenerationFinishEvent(lease, &supplied, endedAt)
		assertStoppedGenerationFinishEvent(t, event, lease, endedAt, wantDelivery, supplied)
	})
}

func assertStoppedGenerationFinishEvent(t *testing.T, event delegatestore.Event, lease delegateLease, endedAt time.Time, deliveryID string, packet delegatestore.TerminalPacket) {
	t.Helper()
	if event.Kind != delegatestore.EventDelegateRunFinished || event.DelegateID != lease.delegateID || event.RunFinished == nil {
		t.Fatalf("event = %#v, want a RunFinished for %s", event, lease.delegateID)
	}
	finished := event.RunFinished
	if finished.Generation != lease.generation ||
		finished.Outcome.Status != delegatestore.OutcomeStopped ||
		finished.Outcome.Reason != "stopped_by_parent" ||
		!finished.Outcome.EndedAt.Equal(endedAt) ||
		finished.Disposition != delegatestore.DispositionTerminalError ||
		finished.DeliveryID != deliveryID {
		t.Fatalf("finished = %#v, want stopped/terminal_error/stopped_by_parent at %v", finished, endedAt)
	}
	if finished.Packet == nil || !reflect.DeepEqual(*finished.Packet, packet) {
		t.Fatalf("finished.Packet = %#v, want %#v", finished.Packet, packet)
	}
}

// TestReduceStoppedGenerationFinishIntentCarriesReleaseAndLatch pins that the
// stop-finish decision asks for the generation release and carries the site's
// append-failure latch shape, so a site cannot silently drop either.
func TestReduceStoppedGenerationFinishIntentCarriesReleaseAndLatch(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	decision := c.reduceStoppedGenerationFinishIntent(finishIntent{lease: lease, latch: finishLatchRecoveryOnly})
	if len(decision.events) != 1 {
		t.Fatalf("events = %#v, want one RunFinished", decision.events)
	}
	if !decision.releaseGeneration || decision.deliveryID != "dlg_target/delivery/1" || decision.latch != finishLatchRecoveryOnly {
		t.Fatalf("decision = %#v, want releaseGeneration with delivery ID and recovery-only latch", decision)
	}
}

// TestSettledGenerationFinishMatchesPreFoldNormalization pins that the shared
// prepared-terminal normalization reproduces, input for input, the outcome
// selection the generation finish's Settling branch used before the fold. The
// reference is an independent copy of that pre-fold logic, so any divergence in
// the shared home fails here.
func TestSettledGenerationFinishMatchesPreFoldNormalization(t *testing.T) {
	resumable := true
	terminalErrorMetadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Outcome:    delegatestore.OutcomeFailed,
		Reason:     "runtime_exploded",
		RunEndedAt: "2026-09-28T11:59:00Z",
	})
	exhaustedMetadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Outcome:             delegatestore.OutcomeExhausted,
		RunEndedAt:          "2026-09-28T11:59:00Z",
		ExhaustionBudget:    delegatestore.ExhaustionBudgetToolRounds,
		ExhaustionLimit:     7,
		ExhaustionResumable: &resumable,
	})
	reportedMetadata, _ := json.Marshal(delegateTerminalPacketMetadata{
		Outcome:    delegatestore.OutcomeCompleted,
		RunEndedAt: "2026-09-28T11:58:00Z",
	})
	terminalError := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: terminalErrorMetadata}
	exhausted := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Metadata: exhaustedMetadata}
	reported := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Metadata: reportedMetadata}

	cases := []struct {
		name     string
		prepared delegatestore.TerminalPacket
		incoming delegateFinish
	}{
		{"reported", reported, delegateFinish{}},
		{"missing terminal", delegatetree.MissingTerminalPacket(), delegateFinish{}},
		{"terminal error takes incoming failure", terminalError, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "run_loop_failed"}},
		{"terminal error ignores incoming completion", terminalError, delegateFinish{outcome: delegatestore.OutcomeCompleted}},
		{"terminal error ignores empty incoming", terminalError, delegateFinish{}},
		{"exhausted carries through", exhausted, delegateFinish{}},
		{"exhausted outranks incoming failure", exhausted, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "run_loop_failed"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := settledGenerationFinish(tc.prepared, tc.incoming)
			wantMeta, wantOutcome, wantDisposition, wantReason := preFoldSettledGenerationFinish(tc.prepared, tc.incoming)
			if !reflect.DeepEqual(got.meta, wantMeta) {
				t.Fatalf("meta = %#v, want %#v", got.meta, wantMeta)
			}
			if got.outcome != wantOutcome || got.disposition != wantDisposition || got.reason != wantReason {
				t.Fatalf("outcome/disposition/reason = %q/%q/%q, want %q/%q/%q",
					got.outcome, got.disposition, got.reason, wantOutcome, wantDisposition, wantReason)
			}
			if !reflect.DeepEqual(got.prepared, delegateFinishFromCore(delegatetree.PreparedFinish(tc.prepared))) {
				t.Fatalf("prepared = %#v, want delegatePreparedFinish result", got.prepared)
			}
		})
	}
}

// preFoldSettledGenerationFinish is the generation finish's Settling-branch
// normalization as it read before the fold. It is the independent reference the
// shared home must reproduce.
func preFoldSettledGenerationFinish(prepared delegatestore.TerminalPacket, incoming delegateFinish) (delegateFinish, delegatestore.OutcomeStatus, delegatestore.RunDisposition, string) {
	finish := incoming
	preparedFinish := delegateFinishFromCore(delegatetree.PreparedFinish(prepared))
	outcome, disposition, reason := preparedFinish.outcome, preparedFinish.disposition, preparedFinish.reason
	if prepared.Kind == delegatestore.PacketTerminalError && !delegatetree.IsMissingTerminalPacket(prepared) &&
		incoming.outcome != "" && incoming.outcome != delegatestore.OutcomeCompleted {
		outcome = incoming.outcome
		disposition = delegatestore.DispositionTerminalError
		reason = incoming.reason
	} else if preparedFinish.outcome == delegatestore.OutcomeExhausted {
		finish = preparedFinish
	}
	return finish, outcome, disposition, reason
}

// TestStoppedGenerationFinishOverReportedRunReadsStopped covers the fold's
// bare-literal hole (#3114): a parent's stop that lands after the run already
// reported must still reach its owner reading "stopped", and must keep the
// report and its evidence rather than replacing them with the bare stop
// literal. The fold delivers the packet the stop finish records, so the
// recorded packet is what both the live frame and a replay read.
func TestStoppedGenerationFinishOverReportedRunReadsStopped(t *testing.T) {
	t.Parallel()
	reported := delegateFinishFromRun(delegateTerminalRunInputs{
		result:       "the settle pass now waits for the drain",
		communicated: true,
		descriptor:   notificationWireDescriptor("Fix race in tree settle"),
		startedAt:    time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
		endedAt:      time.Date(2026, 9, 1, 10, 2, 0, 0, time.UTC),
	}).packet
	if reported.Kind != delegatestore.PacketReported {
		t.Fatalf("run packet kind = %q, want reported", reported.Kind)
	}
	event, deliveryID := stoppedGenerationFinishEvent(
		delegateLease{delegateID: "dlg_stop_report", generation: 1},
		reported,
		time.Date(2026, 9, 1, 10, 3, 0, 0, time.UTC),
	)
	if deliveryID != "dlg_stop_report/delivery/1" {
		t.Fatalf("delivery id = %q, want dlg_stop_report/delivery/1", deliveryID)
	}
	packet := event.RunFinished.Packet
	if packet == nil {
		t.Fatal("stopped-reported finish carries no packet")
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(packet.Metadata, &metadata); err != nil {
		t.Fatalf("packet metadata: %v (%s)", err, packet.Metadata)
	}
	if metadata.Outcome != delegatestore.OutcomeStopped || metadata.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("recorded packet metadata = %+v, want outcome stopped, reason stopped_by_parent", metadata)
	}
	var message string
	if err := json.Unmarshal(packet.Message, &message); err != nil {
		t.Fatalf("packet message: %v", err)
	}
	if message != "the settle pass now waits for the drain" {
		t.Fatalf("recorded packet lost the report: message = %q", message)
	}
	if metadata.Name != "Fix race in tree settle" || metadata.Task == "" {
		t.Fatalf("recorded packet lost the run's evidence: %+v", metadata)
	}

	state := foldedStopAfterReport(t, event)
	deliveries := state["dlg_stop_report"].PendingDeliveries
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %#v, want the stopped report queued once", deliveries)
	}
	// The fold must deliver the recorded report, not synthesize its own bare
	// stop packet: a bare literal also reads outcome stopped, so only the
	// message and evidence prove the fold kept this packet.
	var deliveredMessage string
	if err := json.Unmarshal(deliveries[0].Packet.Message, &deliveredMessage); err != nil {
		t.Fatalf("delivered packet message: %v", err)
	}
	if deliveredMessage != message {
		t.Fatalf("delivered packet message = %q, want the run's report %q", deliveredMessage, message)
	}
	var delivered delegateTerminalPacketMetadata
	if err := json.Unmarshal(deliveries[0].Packet.Metadata, &delivered); err != nil {
		t.Fatalf("delivered packet metadata: %v", err)
	}
	if delivered.Outcome != delegatestore.OutcomeStopped || delivered.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("delivered packet = %+v, want outcome stopped, reason stopped_by_parent", delivered)
	}
	if delivered.Name != metadata.Name || delivered.Task != metadata.Task {
		t.Fatalf("delivered packet lost the run's evidence: %+v", delivered)
	}
}

// TestDelegateStoppedRunPacket pins the restamp itself: a reported run keeps
// every metadata key it wrote while only outcome and reason change, and a run
// that already ended (a terminal-error packet) is cloned untouched.
func TestDelegateStoppedRunPacket(t *testing.T) {
	t.Parallel()

	t.Run("reported run keeps its report and evidence", func(t *testing.T) {
		rawMessage, err := json.Marshal("the settle pass now waits for the drain")
		if err != nil {
			t.Fatalf("marshal message: %v", err)
		}
		packet := delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketReported,
			Message:  rawMessage,
			Metadata: json.RawMessage(`{"outcome":"completed","name":"Fix race","task":"settle","future_key":"kept"}`),
		}
		got := delegatetree.StoppedRunPacket(packet)
		if got.Kind != delegatestore.PacketTerminalError {
			t.Fatalf("kind = %q, want terminal_error", got.Kind)
		}
		var message string
		if err := json.Unmarshal(got.Message, &message); err != nil || message != "the settle pass now waits for the drain" {
			t.Fatalf("message = %q (err %v), want the run's report", message, err)
		}
		var metadata map[string]json.RawMessage
		if err := json.Unmarshal(got.Metadata, &metadata); err != nil {
			t.Fatalf("metadata: %v (%s)", err, got.Metadata)
		}
		if string(metadata["outcome"]) != `"stopped"` || string(metadata["reason"]) != `"stopped_by_parent"` {
			t.Fatalf("metadata = %s, want outcome stopped, reason stopped_by_parent", got.Metadata)
		}
		if string(metadata["name"]) != `"Fix race"` || string(metadata["task"]) != `"settle"` {
			t.Fatalf("restamp lost the run's evidence: %s", got.Metadata)
		}
		if string(metadata["future_key"]) != `"kept"` {
			t.Fatalf("restamp dropped an unknown metadata key: %s", got.Metadata)
		}
		if packet.Kind != delegatestore.PacketReported {
			t.Fatalf("restamp mutated its input: kind = %q", packet.Kind)
		}
	})

	t.Run("already-terminal packet is cloned untouched", func(t *testing.T) {
		original := delegatetree.TerminalErrorPacket("cancelled on the way out")
		got := delegatetree.StoppedRunPacket(original)
		if got.Kind != original.Kind || string(got.Message) != string(original.Message) ||
			string(got.Metadata) != string(original.Metadata) {
			t.Fatalf("got %#v, want the terminal-error packet untouched", got)
		}
	})

	t.Run("null metadata is replaced, not panicked on", func(t *testing.T) {
		rawMessage, err := json.Marshal("a report with null metadata")
		if err != nil {
			t.Fatalf("marshal message: %v", err)
		}
		got := delegatetree.StoppedRunPacket(delegatestore.TerminalPacket{
			Kind:     delegatestore.PacketReported,
			Message:  rawMessage,
			Metadata: json.RawMessage(`null`),
		})
		var metadata delegateTerminalPacketMetadata
		if err := json.Unmarshal(got.Metadata, &metadata); err != nil {
			t.Fatalf("metadata: %v (%s)", err, got.Metadata)
		}
		if metadata.Outcome != delegatestore.OutcomeStopped || metadata.Reason != delegatestore.ReasonStoppedByParent {
			t.Fatalf("metadata = %+v, want outcome stopped, reason stopped_by_parent", metadata)
		}
	})
}

// foldedStopAfterReport folds the one sequence the hole needs: a root delegate
// that reported, then a subtree stop rooted at itself (its owner is outside
// the stop), then its stopped finish.
func foldedStopAfterReport(t *testing.T, finish delegatestore.Event) delegatestore.State {
	t.Helper()
	finish.Seq = 4
	events := []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			Seq:        1,
			DelegateID: "dlg_stop_report",
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID:  "session_dlg_stop_report",
				TranscriptRef:   "transcript:dlg_stop_report",
				OwnerSessionID:  "root_session",
				Task:            "fix the race in tree settle",
				AgentType:       "worker",
				ToolNameCeiling: []string{"communicate"},
				Resumable:       true,
			}},
		},
		{
			Kind:       delegatestore.EventDelegateRunStarted,
			Seq:        2,
			DelegateID: "dlg_stop_report",
			RunStarted: &delegatestore.RunStarted{
				Generation: 1,
				Trigger:    delegatestore.TriggerInitial,
				StartedAt:  time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
			},
		},
		{
			Kind:       delegatestore.EventDelegateSubtreeStopRequested,
			Seq:        3,
			DelegateID: "dlg_stop_report",
			SubtreeStopRequested: &delegatestore.SubtreeStopRequested{
				TargetDelegateID: "dlg_stop_report",
			},
		},
		finish,
	}
	state, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("Fold stop-after-report: %v", err)
	}
	return state
}

// ---------------------------------------------------------------------------
// delegateFinishMetadataEvents
// ---------------------------------------------------------------------------

func TestDelegateFinishMetadataEvents(t *testing.T) {
	t.Parallel()
	resumableFalse := false
	resumableTrue := true
	cases := []struct {
		name      string
		events    []delegatestore.Event
		finish    delegateFinish
		outcome   delegatestore.OutcomeStatus
		reason    string
		wantCount int
		check     func(t *testing.T, got []delegatestore.Event)
	}{
		{
			name:      "non_exhausted",
			events:    []delegatestore.Event{{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}}},
			outcome:   delegatestore.OutcomeCompleted,
			reason:    "test",
			wantCount: 1,
		},
		{
			name:      "exhausted",
			events:    []delegatestore.Event{{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}}},
			finish:    delegateFinish{exhaustionBudget: delegatestore.ExhaustionBudgetTurns, exhaustionLimit: 10},
			outcome:   delegatestore.OutcomeExhausted,
			reason:    "test",
			wantCount: 1,
			check: func(t *testing.T, got []delegatestore.Event) {
				if got[0].RunFinished.Outcome.ExhaustionBudget != delegatestore.ExhaustionBudgetTurns {
					t.Fatalf("expected budget set")
				}
				if got[0].RunFinished.Outcome.ExhaustionLimit != 10 {
					t.Fatalf("expected limit set")
				}
			},
		},
		{
			name:      "exhausted_non_resumable",
			events:    []delegatestore.Event{{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}}},
			finish:    delegateFinish{exhaustionResumable: &resumableFalse},
			outcome:   delegatestore.OutcomeExhausted,
			reason:    "reason",
			wantCount: 2,
			check: func(t *testing.T, got []delegatestore.Event) {
				if got[1].Kind != delegatestore.EventDelegateResumabilityClosed {
					t.Fatalf("expected resumability closed event")
				}
			},
		},
		{
			name:      "exhausted_resumable",
			events:    []delegatestore.Event{{Kind: delegatestore.EventDelegateRunFinished, RunFinished: &delegatestore.RunFinished{}}},
			finish:    delegateFinish{exhaustionResumable: &resumableTrue},
			outcome:   delegatestore.OutcomeExhausted,
			reason:    "reason",
			wantCount: 1,
			check: func(t *testing.T, got []delegatestore.Event) {
				if got[0].RunFinished.Outcome.Resumable == nil || !*got[0].RunFinished.Outcome.Resumable {
					t.Fatalf("expected resumable=true set on outcome")
				}
			},
		},
		{
			name:      "no_run_finished",
			events:    []delegatestore.Event{{Kind: delegatestore.EventDelegateResumabilityClosed}},
			outcome:   delegatestore.OutcomeExhausted,
			reason:    "reason",
			wantCount: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := delegateFinishMetadataEvents(tc.events, delegateLease{delegateID: "dlg_1"}, tc.finish, tc.outcome, tc.reason)
			if len(got) != tc.wantCount {
				t.Fatalf("len(events) = %d, want %d", len(got), tc.wantCount)
			}
			if tc.check != nil {
				tc.check(t, got)
			}
		})
	}
}
