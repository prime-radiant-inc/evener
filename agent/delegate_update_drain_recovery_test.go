package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/llm"
)

// drainingDelegateWithUpdate builds a delegate-owned session whose transcript
// and durable queue hold one unresolved update from a child, the state a
// coordinator is in when its drain starts with that update pending.
func drainingDelegateWithUpdate(t *testing.T, configure func(*SessionConfig)) (sess *Session, c *delegateTreeController, updateID string) {
	t.Helper()
	stateDir := t.TempDir()
	cfg := SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}
	if configure != nil {
		configure(&cfg)
	}
	sess = newSession(t, withDir(stateDir), withConfig(cfg))
	c, _ = newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_coordinator", "")
	sess.delegateController = c
	sess.owningDelegateID = "dlg_coordinator"
	updateID = delegateAttentionID(delegatestore.UpdateDeliveryID("dlg_worker", 1))
	if _, err := sess.appendDelegateNotificationDurably(updateID, `<delegate-notification delegate_id="dlg_worker" kind="update">which table holds the drain cursor?</delegate-notification>`); err != nil {
		t.Fatalf("append update attention: %v", err)
	}
	// The delivery's acknowledgment publishes the queue row in production; this
	// setup writes the transcript directly, so seed the row it would have queued.
	if !c.noteDelegateAttentionForTest("dlg_coordinator", updateID) {
		t.Fatal("seed the update in the delegate queue")
	}
	return sess, c, updateID
}

// creditUpdate leaves the coverage a successful leased turn leaves when its
// settled full-history request presented the update.
func creditUpdate(sess *Session, updateID string) {
	presentAttentionIDsForTest(sess, updateID)
}

func pendingUpdateCount(t *testing.T, c *delegateTreeController, delegateID string) int {
	t.Helper()
	return len(pendingAttentionRowsForTest(t, c, delegateID))
}

// A coordinator's last running turn showed the model an update but could not
// resolve it in the delegate queue. Its drain turn is a responses-continuation
// delta, which credits no attention and starts by clearing the previous turn's
// coverage, so the drain retries the resolution before any turn and runs no
// model turn for an update the model already saw.
func TestDelegateUpdateShownByThePrecedingTurnIsNotRerunByTheDrain(t *testing.T) {
	t.Parallel()
	sess, c, updateID := drainingDelegateWithUpdate(t, nil)
	failing := installAttentionResolutionAppendFailures(t, sess, 1)
	creditUpdate(sess, updateID)
	if err := sess.finishAttentionTurn(nil, nil); err != nil {
		t.Fatalf("finishAttentionTurn on a failed resolution append: %v", err)
	}
	if got := failing.injectedFailures(); got != 1 {
		t.Fatalf("test setup: %d resolution appends failed, want 1", got)
	}
	if got := pendingUpdateCount(t, c, sess.owningDelegateID); got != 1 {
		t.Fatalf("%d updates pending after the failed resolution, want 1", got)
	}

	turns := 0
	deltaTurn := func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		turns++
		sess.resetAttentionCoverage()
		if turns > 2 {
			return "", errors.New("the drain keeps running turns for an update the model saw")
		}
		return "", nil
	}
	if _, err := sess.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return nil }, deltaTurn); err != nil {
		t.Fatalf("drainJobTreeWith: %v", err)
	}
	if turns != 0 {
		t.Fatalf("the drain ran %d model turns for an update the preceding turn showed, want 0", turns)
	}
	if got := pendingUpdateCount(t, c, sess.owningDelegateID); got != 0 {
		t.Fatalf("%d updates still pending after storage recovered, want the drain's retry to have resolved it", got)
	}
}

// When the turn's resolution append and the drain's immediate retry both fail,
// the turn's coverage alone says the update was shown: the drain runs no second
// turn for it, and the next retry resolves it without a model request.
func TestDelegateUpdateIsNotRerunWhenTheResolutionRetryAlsoFails(t *testing.T) {
	t.Parallel()
	sess, c, updateID := drainingDelegateWithUpdate(t, nil)
	failing := installAttentionResolutionAppendFailures(t, sess, 2)

	turns := 0
	fullHistoryTurn := func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		turns++
		sess.resetAttentionCoverage()
		creditUpdate(sess, updateID)
		// The turn's own resolution append; its failure is the drain's to retry.
		_ = sess.finishAttentionTurn(nil, nil)
		return "", nil
	}
	if _, err := sess.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return nil }, fullHistoryTurn); err != nil {
		t.Fatalf("drainJobTreeWith: %v", err)
	}
	if got := failing.injectedFailures(); got != 2 {
		t.Fatalf("test setup: %d resolution appends failed, want 2", got)
	}
	if turns != 1 {
		t.Fatalf("the drain ran %d model turns, want 1: the update was shown by the first", turns)
	}
	// Both attempts failed, so the row stays durably pending and withheld from
	// any further turn; the fault counts no third failure, so the next retry is
	// the one the journal recovery allows.
	if got := pendingUpdateCount(t, c, sess.owningDelegateID); got != 1 {
		t.Fatalf("%d updates pending after both resolution attempts failed, want 1", got)
	}
	if err := sess.flushAwaitingDelegateAttentionResolutions(); err != nil {
		t.Fatalf("retry the resolution once the journal recovered: %v", err)
	}
	if got := pendingUpdateCount(t, c, sess.owningDelegateID); got != 0 {
		t.Fatalf("%d updates still pending after the retry recovered, want 0", got)
	}
	if turns != 1 {
		t.Fatalf("the retry ran a %dth model turn for an update the model already saw", turns)
	}
}

// TestDelegateAttention_FinishAttentionTurnResolvesConsumedQueueRows pins the
// delegate mid-turn path: a successful turn that consumed a child update must
// remove exactly that row from delegatestore while the generation still runs,
// publish the NeedsAttention drop, keep later rows queued, and leave a failed
// queue append for reconciliation without failing the turn.
func TestDelegateAttention_FinishAttentionTurnResolvesConsumedQueueRows(t *testing.T) {
	const (
		sessionID  = "child-dlg_target"
		delegateID = "dlg_target"
	)
	queuedRows := func(c *delegateTreeController) []string {
		c.mu.Lock()
		defer c.mu.Unlock()
		aggregate := c.durable[delegateID]
		if aggregate == nil {
			return nil
		}
		ids := make([]string, 0, len(aggregate.PendingAttention))
		for _, row := range aggregate.PendingAttention {
			ids = append(ids, row.AttentionID)
		}
		return ids
	}
	needsAttention := func(c *delegateTreeController) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.durable[delegateID].NeedsAttention
	}

	t.Run("draining the last row drops NeedsAttention and publishes", func(t *testing.T) {
		const attentionID = "attention-consumed"
		c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
		runtime.owningDelegateID = delegateID
		var published []delegateUpdatePlan
		c.mu.Lock()
		c.emitUpdate = func(plan delegateUpdatePlan) { published = append(published, plan) }
		c.mu.Unlock()
		presentAttentionIDsForTest(runtime, attentionID)
		if err := runtime.finishAttentionTurn(nil, nil); err != nil {
			t.Fatalf("finishAttentionTurn: %v", err)
		}
		if rows := queuedRows(c); len(rows) != 0 {
			t.Fatalf("queued rows after the consumed turn = %v, want none", rows)
		}
		if needsAttention(c) {
			t.Fatal("NeedsAttention stayed true after the last row was consumed")
		}
		if len(published) != 1 || len(published[0].rows) != 1 || published[0].rows[0].id != delegateID || published[0].rows[0].needsAttention {
			t.Fatalf("published delegate updates = %#v, want one row with NeedsAttention false", published)
		}
	})

	t.Run("a later row stays queued", func(t *testing.T) {
		c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, "attention-consumed", "attention-later")
		runtime.owningDelegateID = delegateID
		var published []delegateUpdatePlan
		c.mu.Lock()
		c.emitUpdate = func(plan delegateUpdatePlan) { published = append(published, plan) }
		c.mu.Unlock()
		presentAttentionIDsForTest(runtime, "attention-consumed")
		if err := runtime.finishAttentionTurn(nil, nil); err != nil {
			t.Fatalf("finishAttentionTurn: %v", err)
		}
		if rows := queuedRows(c); len(rows) != 1 || rows[0] != "attention-later" {
			t.Fatalf("queued rows after the consumed turn = %v, want only attention-later", rows)
		}
		if !needsAttention(c) {
			t.Fatal("NeedsAttention dropped while a later row was still queued")
		}
		if len(published) != 0 {
			t.Fatalf("published delegate updates while attention is still owed = %#v, want none", published)
		}
	})

	t.Run("a failed queue append leaves the row for reconciliation", func(t *testing.T) {
		const attentionID = "attention-append-failure"
		c, runtime, _ := newDelegateAttentionAcceptanceHarness(t, sessionID, nil, attentionID)
		runtime.owningDelegateID = delegateID
		var faulted atomic.Bool
		var published []delegateUpdatePlan
		c.mu.Lock()
		c.emitUpdate = func(plan delegateUpdatePlan) { published = append(published, plan) }
		c.appendFault = func(events []delegatestore.Event) error {
			for _, event := range events {
				if event.Kind == delegatestore.EventDelegateAttentionResolved && event.DelegateID == delegateID {
					faulted.Store(true)
					return errors.New("test: attention resolution append failure")
				}
			}
			return nil
		}
		c.mu.Unlock()
		presentAttentionIDsForTest(runtime, attentionID)
		if err := runtime.finishAttentionTurn(nil, nil); err != nil {
			t.Fatalf("finishAttentionTurn failed on a queue append error: %v", err)
		}
		if !faulted.Load() {
			t.Fatal("finishAttentionTurn did not attempt to remove the consumed row")
		}
		if rows := queuedRows(c); len(rows) != 1 || rows[0] != attentionID {
			t.Fatalf("queued rows after the failed append = %v, want the consumed row retained", rows)
		}
		if !needsAttention(c) {
			t.Fatal("NeedsAttention dropped although the queue append failed")
		}

		c.mu.Lock()
		c.appendFault = nil
		c.mu.Unlock()
		if err := c.forgetDelegateAttention(delegateID, attentionID); err != nil {
			t.Fatalf("retry the resolved row: %v", err)
		}
		if rows := queuedRows(c); len(rows) != 0 {
			t.Fatalf("queued rows after reconciliation = %v, want none", rows)
		}
		if needsAttention(c) {
			t.Fatal("NeedsAttention stayed true after reconciliation")
		}
		if len(published) != 1 || published[0].rows[0].needsAttention {
			t.Fatalf("published delegate updates after reconciliation = %#v, want one clear update", published)
		}
	})
}

// A sibling's report to a coordinator draining its workers gets no turn of its
// own: reports wait for the generation's end. Only a later update wakes the
// coordinator, and that turn carries the report along with it.
func TestDelegateReportToADrainingCoordinatorWaitsForAnUpdate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		drainingCoordinatorWaitsForAnUpdate(t, 0)
	})
}

// When the write that marks the update consumed fails once, the drain retries
// the marker without running a second model turn for an update the model
// already saw.
func TestDelegateUpdateConsumedMarkerFailureDoesNotRerunTheTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		drainingCoordinatorWaitsForAnUpdate(t, 1)
	})
}

// When the retry fails too, the update stays pending for the generation's end:
// the drain neither fails the coordinator, which would stop its healthy
// workers, nor runs another model turn for an update the model already saw.
func TestDelegateUpdateConsumedMarkerRetryFailureKeepsTheCoordinatorRunning(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		drainingCoordinatorWaitsForAnUpdate(t, 2)
	})
}

// drainingCoordinatorWaitsForAnUpdate runs the draining-coordinator scenario;
// failedMarkerWrites makes that many of the coordinator's first attention
// resolution writes fail.
func drainingCoordinatorWaitsForAnUpdate(t *testing.T, failedMarkerWrites int) {
	t.Helper()
	adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-A", "WORKER-B")
	coordinatorIdle, updateGate, reportGate := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseUpdate := sync.OnceFunc(func() { close(updateGate) })
	defer releaseUpdate()
	releaseReport := sync.OnceFunc(func() { close(reportGate) })
	defer releaseReport()
	presented := make(chan string, 1)
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponse("coord", "COORD-BRIEF: start two worker delegates, then end your turn and wait for them.")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
	)
	adapter.script("COORD-BRIEF",
		func(llm.Request) llm.Response { return delegateToolResponse("a", "WORKER-A: report the cursor table.") },
		func(llm.Request) llm.Response {
			return delegateToolResponse("b", "WORKER-B: ask your parent which table holds the drain cursor.")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on both workers") },
		func(req llm.Request) llm.Response {
			presented <- messagesText(req.Messages)
			return agenttest.FinalResponse("told worker b")
		},
	)
	adapter.script("WORKER-A",
		func(llm.Request) llm.Response {
			awaitSignal(t, coordinatorIdle, "the coordinator to end its turn")
			return agenttest.FinalResponse("SIBLING_REPORT: drain_cursor")
		},
	)
	adapter.script("WORKER-B",
		func(llm.Request) llm.Response {
			awaitSignal(t, updateGate, "the sibling's report to land")
			return updateResponse("upd", "SIBLING_UPDATE: which table holds the drain cursor?")
		},
		func(llm.Request) llm.Response {
			awaitSignal(t, reportGate, "the coordinator's turn presenting the update")
			return agenttest.FinalResponse("worker b done")
		},
	)
	root := newMessagingRoot(t, adapter, nil)
	serveSupervisionRootWakes(t, root)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	adapter.waitForRequests(t, "COORD-BRIEF", 3)
	coordinator := requireSoleChildIdle(t, root)
	close(coordinatorIdle)
	// Worker B stays held until the update is released, so once the bubble is
	// quiet the sibling's report has landed and nothing else has.
	synctest.Wait()
	if rows := pendingAttentionRowsForTest(t, coordinator.delegateController, coordinator.owningDelegateID); len(rows) != 1 || isDelegateUpdateAttentionID(rows[0].AttentionID) {
		t.Fatalf("the coordinator holds pending attention %#v once quiet, want the sibling's report alone", rows)
	}
	if coordinator.hasPendingDelegateUpdateAttention() {
		t.Fatal("the coordinator's drain counts the sibling's report as an update")
	}
	// Three requests so far: two delegate calls and the end of the first turn.
	// The sibling's report ran no turn of its own. Worker B's own report may
	// later run a successor turn or ride the drain's end, depending on when it
	// lands, so the total after the update is not pinned.
	if got := len(adapter.requestsFor("COORD-BRIEF")); got != 3 {
		t.Fatalf("the sibling's report ran a turn: the coordinator made %d model requests, want 3", got)
	}
	var failingWrites *delegateResolutionAppendFailures
	if failedMarkerWrites > 0 {
		failingWrites = installAttentionResolutionAppendFailures(t, coordinator, failedMarkerWrites)
	}
	releaseUpdate()
	select {
	case text := <-presented:
		if failingWrites != nil {
			// Worker B stays blocked, so no report can run a turn: the only
			// possible fifth request is a rerun for the update.
			synctest.Wait()
			if got := failingWrites.injectedFailures(); got != failedMarkerWrites {
				t.Fatalf("%d marker writes failed once quiet, want %d", got, failedMarkerWrites)
			}
			if failedMarkerWrites == 1 {
				// The retry succeeded and consumed every row the turn presented.
				if rows := pendingAttentionRowsForTest(t, coordinator.delegateController, coordinator.owningDelegateID); len(rows) != 0 {
					t.Fatalf("the coordinator holds pending attention %#v after the resolution retry succeeded, want every presented row consumed", rows)
				}
			}
			if got := len(adapter.requestsFor("COORD-BRIEF")); got != 4 {
				t.Fatalf("the coordinator made %d model requests after the marker write failed, want 4", got)
			}
		}
		releaseReport()
		if !strings.Contains(text, "SIBLING_UPDATE") {
			t.Fatalf("the coordinator's first drain turn was not woken by the update:\n%s", text)
		}
		if !strings.Contains(text, "SIBLING_REPORT") {
			t.Fatalf("the update's turn does not carry the sibling's report:\n%s", text)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the draining coordinator was never woken by the update")
	}
	requireSettledRootReport(t, root)
	if failingWrites != nil {
		// The coordinator's run was not failed by the bookkeeping error.
		fold := rootAttentionFold(t, root)
		for _, id := range fold.Order {
			if !isDelegateUpdateAttentionID(id) && !strings.Contains(fold.Content[id].Text(), `"outcome":"completed"`) {
				t.Fatalf("the coordinator's report = %q, want a completed outcome", fold.Content[id].Text())
			}
		}
	}
}

// An update from another worker that reaches the coordinator during an update
// turn, in time for a later request of that turn, was shown to the model. When
// the consumed-marker write fails twice, the drain runs no further turn for
// either update: it drives from what the turn's settled requests credited, so
// a mid-turn arrival counts as shown. (One worker's second update cannot
// arrive mid-turn: it queues behind its first until that is acknowledged.)
func TestDelegateUpdateArrivingMidTurnIsNotRerunWhenTheMarkerCannotBeWritten(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-A", "WORKER-B")
		coordinatorIdle, secondGate, reportGate := make(chan struct{}), make(chan struct{}), make(chan struct{})
		releaseReport := sync.OnceFunc(func() { close(reportGate) })
		defer releaseReport()
		var coordinator atomic.Pointer[Session]
		adapter.script("root",
			func(llm.Request) llm.Response {
				return delegateToolResponse("coord", "COORD-BRIEF: start two worker delegates, then end your turn and wait for them.")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
		)
		adapter.script("COORD-BRIEF",
			func(llm.Request) llm.Response {
				return delegateToolResponse("a", "WORKER-A: send an update, then finish.")
			},
			func(llm.Request) llm.Response {
				return delegateToolResponse("b", "WORKER-B: send an update, then finish.")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on both workers") },
			// Worker A's update turn: hold the tool round until worker B has
			// posted its update, which a running coordinator receives at its next
			// model boundary, so the next request presents both.
			func(llm.Request) llm.Response {
				close(secondGate)
				adapter.waitForRequests(t, "WORKER-B", 2)
				return jobListResponse("hold")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("told both workers") },
		)
		adapter.script("WORKER-A",
			func(llm.Request) llm.Response {
				awaitSignal(t, coordinatorIdle, "the coordinator to end its turn")
				return updateResponse("first", "FIRST_UPDATE: which table holds the drain cursor?")
			},
			func(llm.Request) llm.Response {
				awaitSignal(t, reportGate, "the marker writes to fail")
				return agenttest.FinalResponse("worker a done")
			},
		)
		adapter.script("WORKER-B",
			func(llm.Request) llm.Response {
				awaitSignal(t, secondGate, "the coordinator's update turn to start")
				return updateResponse("second", "SECOND_UPDATE: and which column?")
			},
			func(llm.Request) llm.Response {
				awaitSignal(t, reportGate, "the marker writes to fail")
				return agenttest.FinalResponse("worker b done")
			},
		)
		root := newMessagingRoot(t, adapter, nil)
		serveSupervisionRootWakes(t, root)
		ctx := tripwireCtx(t)
		if _, err := root.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		adapter.waitForRequests(t, "COORD-BRIEF", 3)
		coordinator.Store(requireSoleChildIdle(t, root))
		failingWrites := installAttentionResolutionAppendFailures(t, coordinator.Load(), 2)
		close(coordinatorIdle)
		// The workers are still held, so only a rerun for an update could add a
		// request beyond the five scripted steps. A rerun follows the failed retry
		// at once; the bubble going quiet, and staying quiet through a second of
		// its clock, is the absence this test pins.
		synctest.Wait()
		if got := failingWrites.injectedFailures(); got != 2 {
			t.Fatalf("%d marker writes failed once quiet, want 2", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		requests := adapter.requestsFor("COORD-BRIEF")
		if len(requests) != 5 {
			t.Fatalf("the coordinator made %d model requests, want its 5 scripted steps", len(requests))
		}
		if text := messagesText(requests[4].Messages); !strings.Contains(text, "FIRST_UPDATE") || !strings.Contains(text, "SECOND_UPDATE") {
			t.Fatalf("the update turn's later request did not present both updates:\n%s", text)
		}
		releaseReport()
		requireSettledRootReport(t, root)
	})
}

// delegateResolutionAppendFailures fails the delegate journal's next failures
// attention resolution appends, the seam a resolution retry recovers from.
type delegateResolutionAppendFailures struct {
	mu       sync.Mutex
	failures int
	failed   int
}

// injectedFailures is how many resolution appends the fault has failed.
func (f *delegateResolutionAppendFailures) injectedFailures() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed
}

// installAttentionResolutionAppendFailures makes sess's delegate journal fail
// the next failures attention resolution appends, then pass them through.
func installAttentionResolutionAppendFailures(t *testing.T, sess *Session, failures int) *delegateResolutionAppendFailures {
	t.Helper()
	c := sess.delegateController
	if c == nil {
		t.Fatal("session has no delegate controller to fault")
	}
	f := &delegateResolutionAppendFailures{failures: failures}
	c.mu.Lock()
	c.appendFault = func(events []delegatestore.Event) error {
		for _, event := range events {
			if event.Kind != delegatestore.EventDelegateAttentionResolved || event.DelegateID != sess.owningDelegateID {
				continue
			}
			f.mu.Lock()
			fail := f.failed < f.failures
			if fail {
				f.failed++
			}
			f.mu.Unlock()
			if fail {
				return errors.New("test: injected attention resolution append failure")
			}
			return nil
		}
		return nil
	}
	c.mu.Unlock()
	t.Cleanup(func() {
		c.mu.Lock()
		c.appendFault = nil
		c.mu.Unlock()
	})
	return f
}
