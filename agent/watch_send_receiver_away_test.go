package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// watchSendOwedTo is a saved watch send of the root to the fixture's delegate.
func watchSendOwedTo(fixture idleDelegateRestoreInputFixture, name string, order int64) jobstore.WatchSendState {
	at := time.Unix(1_700_000_400+order, 0).UTC()
	return jobstore.WatchSendState{
		Key: jobstore.WatchSendKey{
			VisibleSessionID:        fixture.meta.ID,
			WatchID:                 "watch_" + name,
			WatchTarget:             runtimeMessageAliasCaller,
			ResolvedWatchedIdentity: runtimeMessageAliasCaller,
			ResolvedSendTo:          fixture.delegateID,
			WatchGeneration:         "wg_" + name,
		},
		DeliveryID:         "wd_" + name,
		UpdateSeq:          1,
		Frame:              "news " + name,
		ReceiverSessionID:  delegateChildSession(fixture),
		ReceiverDelegateID: fixture.delegateID,
		StableReceiver:     true,
		CreatedAt:          at,
		UpdatedAt:          at,
	}
}

func saveWatchSend(t *testing.T, journal string, state jobstore.WatchSendState) {
	t.Helper()
	appendDelegateShellEventsAt(t, journal, jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: state.CreatedAt, WatchSend: &state})
}

func rootCommandJournal(fixture idleDelegateRestoreInputFixture) string {
	return filepath.Join(jobsDir(fixture.stateDir, fixture.meta.ID), "jobs.jsonl")
}

// oweWatchSend gives a running session one more watch send to deliver.
func oweWatchSend(t *testing.T, source *Session, state jobstore.WatchSendState) *watchConfig {
	t.Helper()
	jm := source.jobManager
	if err := jm.store.Append(jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: state.CreatedAt, WatchSend: &state}); err != nil {
		t.Fatal(err)
	}
	cfg := &watchConfig{
		watchID:      state.Key.WatchID,
		pending:      map[jobstore.WatchSendKey]*jobstore.WatchSendState{state.Key: &state},
		pendingOrder: []jobstore.WatchSendKey{state.Key},
	}
	jm.mu.Lock()
	if jm.terminalFlush == nil {
		jm.terminalFlush = make(map[*watchConfig]bool)
	}
	jm.terminalFlush[cfg] = true
	jm.mu.Unlock()
	return cfg
}

func requireOwedWatchSends(t *testing.T, source *Session, want ...string) {
	t.Helper()
	folded, err := source.jobManager.store.LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, state := range folded.Pending {
		got = append(got, state.DeliveryID)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {

		t.Fatalf("owed watch sends = %v, want %v", got, want)
	}
}

func requireWatchSendReceived(t *testing.T, fixture idleDelegateRestoreInputFixture, state jobstore.WatchSendState, want int) {
	t.Helper()
	// The receiver's own turn may be writing here, so only whole lines count.
	content, err := os.ReadFile(fixture.transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	whole := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(whole, content[:bytes.LastIndexByte(content, '\n')+1], 0o600); err != nil {
		t.Fatal(err)
	}
	if got := countAttentionEntries(t, whole, stableWatchAttentionID(state)); got != want {
		t.Fatalf("the receiver has %s %d times, want %d", state.DeliveryID, got, want)
	}
}

func watchSendEventCount(t *testing.T, source *Session, kind jobstore.EventKind) int {
	t.Helper()
	stored, err := source.jobManager.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range stored {
		if event.Kind == kind {
			count++
		}
	}
	return count
}

// offersTools reports whether a request is one of the root's turns: only the
// root is offered this tool, and nothing else asks this model with it.
func offersTools(req llm.Request) bool {
	return slices.ContainsFunc(req.Tools, func(def llm.ToolDefinition) bool { return def.Name == "task_list" })
}

// scriptToolTurns makes every turn of the root run a tool before it answers.
func scriptToolTurns(adapter *fakeAdapter) {
	var calls atomic.Int64
	step := func(req llm.Request) llm.Response {
		if offersTools(req) && req.Messages[len(req.Messages)-1].Role != llm.RoleTool {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: fmt.Sprintf("call_%d", calls.Add(1)), Name: "task_list", Arguments: json.RawMessage(`{}`), Type: "function"})
		}
		return agenttest.CommunicateResponse(true, "done")
	}
	adapter.setSteps(slices.Repeat([]func(llm.Request) llm.Response{step}, 40))
}

func rootTurnRequests(adapter *fakeAdapter) int {
	count := 0
	for _, req := range adapter.Requests() {
		if offersTools(req) {
			count++
		}
	}
	return count
}

// requireNewsTurnSettles wakes the root with one piece of news and lets it take
// every turn it asks for. News whose turn fails is brought to the model again,
// so a send that fails its source's turns has the model asked without end.
func requireNewsTurnSettles(t *testing.T, root *Session, clk *agenttest.FakeClock, name string) {
	t.Helper()
	attentionID := "delegate:dlg_" + name + "/delivery/1"
	armOneRootAttention(t, root, "dlg_"+name, attentionID)
	for range 3 {
		if _, err := root.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Errorf("a turn failed: %v", err)
		}
		clk.Advance(jobNotificationRetryMaxDelay)
		clk.Drain()
	}
	if slices.Contains(rootPendingAttention(root), attentionID) {
		t.Error("the news is still unread after three turns")
	}
	if t.Failed() {
		t.FailNow()
	}
}

func TestWatchSendWaitsForAReceiverThatIsAway(t *testing.T) {
	cold := newColdDelegateFixture(t, "")
	fixture := returnableDelegateFixture(t, cold)
	oweDelegateShellReport(t, fixture)
	state := watchSendOwedTo(fixture, "away", 0)
	saveWatchSend(t, rootCommandJournal(fixture), state)
	heal := replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
	scriptToolTurns(cold.adapter)

	clk := agenttest.NewFakeClock()
	root := restoreWithDelegateStorage(t, fixture, clk)
	defer root.Close()
	assertDelegateSetAside(t, root, fixture)
	requireNewsTurnSettles(t, root, clk, "first")
	requireNewsTurnSettles(t, root, clk, "second")
	if got := rootTurnRequests(cold.adapter); got != 4 {
		t.Errorf("model requests = %d, want the 4 of two turns", got)
	}
	requireOwedWatchSends(t, root, state.DeliveryID)
	if root.jobManager.hasPendingWatchSends() {
		t.Error("a send that nobody can take asks for more drains")
	}
	c := root.delegateController
	c.mu.Lock()
	receipts := len(c.watchDeliveries)
	c.mu.Unlock()
	if receipts != 0 {
		t.Errorf("a waiting send holds %d receipts, which keep a stop and the process from ending", receipts)
	}

	heal()
	retryDelegateStorage(clk)
	if !root.jobManager.hasPendingWatchSends() {
		requireWatchSendReceived(t, fixture, state, 1)
	}
	if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
		t.Fatal(err)
	}
	requireOwedWatchSends(t, root)
	requireWatchSendReceived(t, fixture, state, 1)
}

func TestWatchSendWakesItsSourceWhenItsReceiverReturns(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	oweDelegateShellReport(t, fixture)
	saveWatchSend(t, rootCommandJournal(fixture), watchSendOwedTo(fixture, "away", 0))
	heal := replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
	clk := agenttest.NewFakeClock()
	root := restoreWithDelegateStorage(t, fixture, clk)
	defer root.Close()
	var owedAtWake bool
	root.jobManager.wake = func() { owedAtWake = owedAtWake || root.jobManager.hasPendingWatchSends() }
	heal()
	retryDelegateStorage(clk)
	if !owedAtWake {
		t.Fatal("the source was not woken for the send its returned receiver can take")
	}
}

func TestWatchSendToAClosedReceiverEndsOnce(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		t.Run(fmt.Sprintf("damaged=%t", damaged), func(t *testing.T) {
			cold := newColdDelegateFixture(t, "")
			fixture := returnableDelegateFixture(t, cold)
			appendDelegateShellEventsAt(t, delegateCommandJournal(fixture))
			other := addDelegateBelow(t, &fixture, "dlg_other", "")
			appendToDelegateJournal(t, &fixture, delegatestore.Event{
				Kind:               delegatestore.EventDelegateResumabilityClosed,
				DelegateID:         fixture.delegateID,
				ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test"},
			})
			scriptToolTurns(cold.adapter)
			if damaged {
				replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
			}
			clk := agenttest.NewFakeClock()
			root := restoreWithDelegateStorage(t, fixture, clk)
			defer root.Close()
			closed, open := watchSendOwedTo(fixture, "closed", 0), watchSendOwedTo(other, "open", 1)
			oweWatchSend(t, root, closed)
			oweWatchSend(t, root, open)

			requireNewsTurnSettles(t, root, clk, "first")
			requireOwedWatchSends(t, root)
			if !damaged {
				requireWatchSendReceived(t, fixture, closed, 0)
			}
			requireWatchSendReceived(t, other, open, 1)
			if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
				t.Fatal(err)
			}
			if got := watchSendEventCount(t, root, jobstore.EventWatchSendDropped); got != 1 {
				t.Fatalf("records that end the send = %d, want 1", got)
			}
		})
	}
}

func TestWatchSendWaitsForAStopWithoutFailingTurns(t *testing.T) {
	cold := newColdDelegateFixture(t, "")
	fixture := returnableDelegateFixture(t, cold)
	appendDelegateShellEventsAt(t, delegateCommandJournal(fixture))
	other := addDelegateBelow(t, &fixture, "dlg_other", "")
	scriptToolTurns(cold.adapter)
	clk := agenttest.NewFakeClock()
	root := restoreWithDelegateStorage(t, fixture, clk)
	defer root.Close()
	c := root.delegateController
	stopped, open := watchSendOwedTo(fixture, "stopped", 0), watchSendOwedTo(other, "open", 1)
	oweWatchSend(t, root, stopped)
	oweWatchSend(t, root, open)
	if _, _, _, err := c.StopSubtree(rootDelegateActor(root.ID()), fixture.delegateID); err != nil {
		t.Fatal(err)
	}

	requireNewsTurnSettles(t, root, clk, "first")
	requireOwedWatchSends(t, root, stopped.DeliveryID)
	requireWatchSendReceived(t, other, open, 1)

	woken := false
	root.jobManager.wake = func() { woken = true }
	c.mu.Lock()
	stop := c.stop
	c.mu.Unlock()
	if err := c.drainStop(tripwireCtx(t), stop, root); err != nil {
		t.Fatal(err)
	}
	if woken {
		t.Fatal("the source was woken for a send that waits for the next run of its receiver")
	}
	if out := (delegateRuntime{owner: root}).send(tripwireCtx(t), fixture.delegateID, "go on", 0); out.result.Err != nil {
		t.Fatal(out.result.Err)
	}
	testwait.Until(t, "the run to fetch its news", func() bool { return watchSendEventCount(t, root, jobstore.EventWatchSendDelivered) == 2 })
	requireOwedWatchSends(t, root)
}

func TestWatchSettlementRetryThatWaitsBlocksNoOther(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed=%t", closed), func(t *testing.T) {
			fixture := newReturnableDelegateFixture(t)
			appendDelegateShellEventsAt(t, delegateCommandJournal(fixture))
			other := addDelegateBelow(t, &fixture, "dlg_other", "")
			if closed {
				appendToDelegateJournal(t, &fixture, delegatestore.Event{
					Kind:               delegatestore.EventDelegateResumabilityClosed,
					DelegateID:         fixture.delegateID,
					ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test"},
				})
			} else {
				replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
			}
			root := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
			defer root.Close()
			refused, taken, open := watchSendOwedTo(fixture, "refused", 0), watchSendOwedTo(other, "taken", 1), watchSendOwedTo(other, "open", 2)
			for _, state := range []jobstore.WatchSendState{refused, taken} {
				cfg := oweWatchSend(t, root, state)
				jm := root.jobManager
				jm.mu.Lock()
				jm.rememberStableWatchSettlementRetryLocked(pendingWatchSendDelivery{cfg: cfg, state: state, unarmed: true})
				jm.mu.Unlock()
			}
			oweWatchSend(t, root, open)
			if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
				t.Fatal(err)
			}
			requireWatchSendReceived(t, other, open, 1)
			if closed {
				requireOwedWatchSends(t, root)
			} else {
				requireOwedWatchSends(t, root, refused.DeliveryID)
			}
			if root.jobManager.hasPendingStableWatchSettlementRetry() {
				t.Error("a settlement that must wait asks for more retries")
			}
		})
	}
}

// watchSendOwedBySource is a saved send of the fixture's source, made by run.
func watchSendOwedBySource(fixture *stableWatchRuntimeFixture, receiverID, name string, run uint64) jobstore.WatchSendState {
	c := fixture.controller
	c.mu.Lock()
	receiver := c.durable[receiverID].Descriptor.ChildSessionID
	c.mu.Unlock()
	at := time.Unix(200, 0).UTC()
	return jobstore.WatchSendState{
		Key: jobstore.WatchSendKey{
			VisibleSessionID:        fixture.source.ID(),
			WatchID:                 "watch_" + name,
			WatchTarget:             runtimeMessageAliasCaller,
			ResolvedWatchedIdentity: runtimeMessageAliasCaller,
			ResolvedSendTo:          receiverID,
			WatchGeneration:         "wg_" + name,
		},
		DeliveryID:               "wd_" + name,
		UpdateSeq:                1,
		Frame:                    "news " + name,
		ReceiverSessionID:        receiver,
		ReceiverDelegateID:       receiverID,
		SourceDelegateID:         "dlg_source",
		SourceDelegateGeneration: run,
		StableReceiver:           true,
		CreatedAt:                at,
		UpdatedAt:                at,
	}
}

func appendControllerEvents(t *testing.T, c *delegateTreeController, events ...delegatestore.Event) []delegatestore.Event {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	appended, err := c.appendLocked(events...)
	if err != nil {
		t.Fatal(err)
	}
	return appended
}

func drainSourceWatchSends(t *testing.T, fixture *stableWatchRuntimeFixture) {
	t.Helper()
	if _, err := fixture.root.drainJobManagerWatchSends(tripwireCtx(t), fixture.sourceJM, fixture.source.ID()); err != nil {
		t.Fatalf("drain: %v", err)
	}
}

// A send that waits for a receiver whose files cannot be read holds nothing a
// stop of its source would have to wait for, whichever run made it.
func TestWatchSendForAReceiverThatIsAwayLetsItsSourceBeStopped(t *testing.T) {
	fixture := newStableWatchRuntimeBase(t, nil)
	c := fixture.controller
	seedDelegateControllerIdle(t, c, "dlg_receiver", "")
	state := watchSendOwedBySource(fixture, "dlg_receiver", "owed", 1)
	state.EndNotice = true
	oweWatchSend(t, fixture.source, state)
	receipt, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_receiver", state.DeliveryID, state.UpdateSeq)
	if err != nil {
		t.Fatal(err)
	}
	fixture.sourceJM.rememberStableWatchReceipt(receipt)
	finishDelegateControllerRun(t, c, "dlg_source", 1)
	startDelegateControllerRun(t, c, "dlg_source", 2)
	c.noteStorageUnavailable("dlg_receiver", os.ErrPermission)

	drainSourceWatchSends(t, fixture)
	requireOwedWatchSends(t, fixture.source, state.DeliveryID)
	if _, _, _, err := c.StopSubtree(rootDelegateActor(fixture.root.ID()), "dlg_source"); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	held, stop := len(c.watchDeliveries)+len(c.stop.watchDeliveries), c.stop
	c.mu.Unlock()
	if held != 0 {
		t.Fatalf("the waiting send holds %d receipts, so the stop cannot complete", held)
	}
	finished, _ := stoppedGenerationFinishEvent(delegateLease{delegateID: "dlg_source", generation: 2}, nil, time.Unix(300, 0).UTC())
	appendControllerEvents(t, c, finished)
	if err := c.drainStop(tripwireCtx(t), stop, fixture.root); err != nil {
		t.Fatalf("the stop of the source did not complete: %v", err)
	}
}

// News for a delegate that was stopped waits at its source, and what the stop
// held waits with it, for the next run that somebody starts.
func TestWatchSendDoesNotWakeAStoppedReceiver(t *testing.T) {
	for _, run := range []uint64{1, 2} {
		t.Run(fmt.Sprintf("news of run %d", run), func(t *testing.T) {
			fixture := newStableWatchRuntimeBase(t, nil)
			c := fixture.controller
			const receiverID = "dlg_receiver"
			seedDelegateControllerIdle(t, c, receiverID, "")
			state := watchSendOwedBySource(fixture, receiverID, "late", run)
			writer, err := transcript.NewWriter(transcriptPath(c.stateDir, state.ReceiverSessionID), transcript.Header{SessionID: state.ReceiverSessionID})
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			appendControllerEvents(t, c, finishedRunEvents(receiverID, "done")...)
			request := appendControllerEvents(t, c, stopRequestedEvent(receiverID))[0]
			appendControllerEvents(t, c,
				delegatestore.Event{Kind: delegatestore.EventDelegateSubtreeStopCompleted, TS: request.TS, DelegateID: receiverID, SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{RequestSeq: request.Seq}},
				attentionQueuedEvent(receiverID, "watch:held", true),
				attentionHeldEvent(receiverID, "watch:held", 1),
			)
			finishDelegateControllerRun(t, c, "dlg_source", 1)
			startDelegateControllerRun(t, c, "dlg_source", 2)

			oweWatchSend(t, fixture.source, state)
			drainSourceWatchSends(t, fixture)
			requireOwedWatchSends(t, fixture.source, state.DeliveryID)
			if id, attentionID, ok := c.selectDelegateAttentionWake(); ok {
				t.Fatalf("the drive wakes %s for %s", id, attentionID)
			}
			if ids := c.unheldDelegateAttentionIDs(receiverID); len(ids) != 0 {
				t.Fatalf("news that can start a run of the stopped receiver = %v", ids)
			}

			startDelegateControllerRun(t, c, receiverID, 2)
			finish, _ := stoppedGenerationFinishEvent(delegateLease{delegateID: receiverID, generation: 2}, nil, time.Unix(300, 0).UTC())
			appendControllerEvents(t, c, finish)
			drainSourceWatchSends(t, fixture)
			requireOwedWatchSends(t, fixture.source)
			ids := c.unheldDelegateAttentionIDs(receiverID)
			slices.Sort(ids)
			if want := []string{"watch:held", stableWatchAttentionID(state)}; !slices.Equal(ids, want) {
				t.Fatalf("news the next run reads = %v, want %v", ids, want)
			}
		})
	}
}

// Sends made at one moment still go out in one fixed order.
func TestWatchSendsOfOneMomentKeepOneOrder(t *testing.T) {
	fixture := newStableWatchRuntimeBase(t, nil)
	seedDelegateControllerIdle(t, fixture.controller, "dlg_receiver", "")
	for i := range 12 {
		oweWatchSend(t, fixture.source, watchSendOwedBySource(fixture, "dlg_receiver", fmt.Sprintf("%02d", i), 1))
	}
	sends := fixture.sourceJM.pendingWatchSendDeliveries(nil)
	if !slices.IsSortedFunc(sends, func(a, b pendingWatchSendDelivery) int { return compareWatchSendState(&a.state, &b.state) }) {
		t.Fatal("sends of one moment have no fixed order")
	}
}

// News a delegate has for one that is closed for good reaches the root instead,
// the way attention of a delegate that never comes back does.
func TestWatchSendOfADelegateToAClosedReceiverReachesTheRoot(t *testing.T) {
	fixture := newStableWatchRuntimeBase(t, nil)
	c := fixture.controller
	seedDelegateControllerIdle(t, c, "dlg_closed", "")
	appendControllerEvents(t, c, delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		DelegateID:         "dlg_closed",
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test"},
	})
	state := watchSendOwedBySource(fixture, "dlg_closed", "closed", 1)
	oweWatchSend(t, fixture.source, state)
	for range 2 {
		drainSourceWatchSends(t, fixture)
	}
	requireOwedWatchSends(t, fixture.source)
	if got := countAttentionEntries(t, fixture.rootTranscriptPath, stableWatchAttentionID(state)); got != 1 {
		t.Fatalf("the root has the news %d times, want once", got)
	}
	if got := watchSendEventCount(t, fixture.source, jobstore.EventWatchSendDelivered); got != 1 {
		t.Fatalf("records that end the send = %d, want 1", got)
	}
}

// A root that its user stopped takes the news of its delegates without a turn:
// the next turn somebody starts reads it.
func TestWatchSendDoesNotWakeAStoppedRoot(t *testing.T) {
	cold := newColdDelegateFixture(t, "")
	fixture := returnableDelegateFixture(t, cold)
	appendDelegateShellEventsAt(t, delegateCommandJournal(fixture))
	scriptToolTurns(cold.adapter)
	clk := agenttest.NewFakeClock()
	root := restoreWithDelegateStorage(t, fixture, clk)
	defer root.Close()
	queueOneMutation(t, root, "queue-behind-stop", "wait")
	if _, err := root.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
		t.Fatal(err)
	}
	source, _, err := root.restoreColdDelegateAttentionRuntime(fixture.delegateID)
	if err != nil {
		t.Fatal(err)
	}
	state := watchSendOwedTo(fixture, "root", 0)
	state.Key.ResolvedSendTo = "stable_watch_receiver"
	state.Key.VisibleSessionID = source.ID()
	state.ReceiverSessionID, state.ReceiverDelegateID = root.ID(), ""
	state.SourceDelegateID = fixture.delegateID
	oweWatchSend(t, source, state)
	before := rootTurnRequests(cold.adapter)
	if _, err := root.drainJobManagerWatchSends(tripwireCtx(t), source.jobManager, source.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := root.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	if got := rootTurnRequests(cold.adapter) - before; got != 0 {
		t.Fatalf("the stopped root asked its model %d times", got)
	}
	if got := rootPendingAttention(root); !slices.Contains(got, stableWatchAttentionID(state)) {
		t.Fatalf("news the root has to read = %v", got)
	}
	if _, err := root.ProcessInput(tripwireCtx(t), "go on", nil); err != nil {
		t.Fatal(err)
	}
	if got := rootPendingAttention(root); len(got) != 0 {
		t.Fatalf("news still unread after the user's turn = %v", got)
	}
}

// Once a receiver has taken a frame, the source owes its journal the record and
// the receiver nothing: the record needs no receiver and blocks no stop.
func TestWatchSendThatWasTakenOwesOnlyItsRecord(t *testing.T) {
	for _, name := range []string{"closed", "stopped", "stopped before the arm"} {
		t.Run(name, func(t *testing.T) {
			fixture := newStableWatchRuntimeBase(t, nil)
			c, jm := fixture.controller, fixture.sourceJM
			const receiverID = "dlg_receiver"
			seedDelegateControllerIdle(t, c, receiverID, "")
			state := watchSendOwedBySource(fixture, receiverID, "taken", 1)
			receiverTranscript := transcriptPath(c.stateDir, state.ReceiverSessionID)
			writer, err := transcript.NewWriter(receiverTranscript, transcript.Header{SessionID: state.ReceiverSessionID})
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			cfg := oweWatchSend(t, fixture.source, state)
			failure := errors.New("write failed")
			appendEvent := jm.appendEvent
			if name == "stopped before the arm" {
				jm.stableWatchArmFailure = func(string) error { return failure }
			} else {
				jm.appendEvent = func(event jobstore.Event) error {
					if exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, state) {
						return failure
					}
					return appendEvent(event)
				}
			}
			if _, err := jm.deliverPendingWatchSend(cfg, state, true); !errors.Is(err, failure) {
				t.Fatalf("the delivery ended with %v, want the failed write", err)
			}
			jm.appendEvent, jm.stableWatchArmFailure = appendEvent, nil

			if name == "closed" {
				appendControllerEvents(t, c, delegatestore.Event{
					Kind:              delegatestore.EventDelegateAttentionResolved,
					DelegateID:        receiverID,
					AttentionResolved: &delegatestore.AttentionResolved{AttentionID: stableWatchAttentionID(state)},
				}, delegatestore.Event{
					Kind:               delegatestore.EventDelegateResumabilityClosed,
					DelegateID:         receiverID,
					ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test"},
				})
				drainSourceWatchSends(t, fixture)
				requireOwedWatchSends(t, fixture.source)
				if got := countAttentionEntries(t, fixture.rootTranscriptPath, stableWatchAttentionID(state)); got != 0 {
					t.Fatalf("the root has news that its receiver had read, %d times", got)
				}
				return
			}
			if _, _, _, err := c.StopSubtree(rootDelegateActor(fixture.root.ID()), receiverID); err != nil {
				t.Fatal(err)
			}
			drainSourceWatchSends(t, fixture)
			c.mu.Lock()
			held, stop := len(c.stop.watchDeliveries), c.stop
			c.mu.Unlock()
			if held != 0 {
				t.Fatalf("the stop waits for %d receipts of a send that waits for the stop", held)
			}
			if err := c.drainStop(tripwireCtx(t), stop, fixture.root); err != nil {
				t.Fatal(err)
			}
			startDelegateControllerRun(t, c, receiverID, 1)
			finish, _ := stoppedGenerationFinishEvent(delegateLease{delegateID: receiverID, generation: 1}, nil, time.Unix(300, 0).UTC())
			appendControllerEvents(t, c, finish)
			drainSourceWatchSends(t, fixture)
			requireOwedWatchSends(t, fixture.source)
			if got := countAttentionEntries(t, receiverTranscript, stableWatchAttentionID(state)); got != 1 {
				t.Fatalf("the receiver has the news %d times, want once", got)
			}
		})
	}
}

// What keeps a source without a runtime from handing over its send can end after
// its receiver has returned. The end then hands it over, once.
func TestWatchSendOfAColdSourceGoesOutWhenItsHindranceEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		// begin puts the hindrance up and returns what ends it.
		begin func(t *testing.T, root *Session, receiver, source idleDelegateRestoreInputFixture, state jobstore.WatchSendState, refuse *atomic.Bool) (end func())
		// runtimeOwes is set when a runtime of the source saves the send.
		runtimeOwes bool
	}{
		{name: "release of a runtime that held no send", begin: func(t *testing.T, root *Session, _, source idleDelegateRestoreInputFixture, _ jobstore.WatchSendState, _ *atomic.Bool) func() {
			c := root.delegateController
			entries := []delegateRuntimeReclamationEntry{{delegateID: source.delegateID, runtime: newSession(t)}}
			c.beginRuntimeReleaseInFlight(entries)
			return func() { c.endRuntimeReleaseInFlight(entries) }
		}},
		{name: "release of a runtime that held the send", runtimeOwes: true, begin: func(t *testing.T, root *Session, _, source idleDelegateRestoreInputFixture, state jobstore.WatchSendState, _ *atomic.Bool) func() {
			c := root.delegateController
			_, sub, err := root.restoreColdDelegateAttentionRuntime(source.delegateID)
			if err != nil {
				t.Fatal(err)
			}
			oweWatchSend(t, sub.sess, state)
			c.mu.Lock()
			entries := []delegateRuntimeReclamationEntry{c.runtimeReclamationEntryLocked(source.delegateID)}
			claim := c.armRuntimeReclamationClaimLocked(entries, entries)
			c.mu.Unlock()
			c.beginRuntimeReleaseInFlight(entries)
			for _, entry := range entries {
				unhookReclaimedRuntimeRecord(entry)
			}
			if err := c.CompleteRuntimeReclamation(claim, map[string]*Session{source.delegateID: sub.sess}); err != nil {
				t.Fatal(err)
			}
			return func() {
				root.teardownReclaimedRuntimes(entries)
				c.endRuntimeReleaseInFlight(entries)
			}
		}},
		{name: "stop of the source", begin: func(_ *testing.T, root *Session, receiver, source idleDelegateRestoreInputFixture, _ jobstore.WatchSendState, _ *atomic.Bool) func() {
			c := root.delegateController
			emit := c.emitUpdate
			// The stop begins once the receiver is back, before the hand-over.
			c.emitUpdate = func(plan delegateUpdatePlan) {
				c.mu.Lock()
				if c.unavailable[receiver.delegateID] == nil && c.stop == nil {
					c.stop = &delegateStopState{members: map[string]struct{}{source.delegateID: {}}}
				}
				c.mu.Unlock()
				emit(plan)
			}
			return func() {
				c.emitUpdate = emit
				c.mu.Lock()
				c.stop = nil
				c.mu.Unlock()
				c.wakeOwedWatchSources()
			}
		}},
		{name: "a write that is refused", begin: func(_ *testing.T, root *Session, _, _ idleDelegateRestoreInputFixture, _ jobstore.WatchSendState, refuse *atomic.Bool) func() {
			refuse.Store(true)
			return func() {
				refuse.Store(false)
				root.delegateController.wakeOwedWatchSources()
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newReturnableDelegateFixture(t)
			appendDelegateShellEventsAt(t, delegateCommandJournal(fixture))
			source := addDelegateBelow(t, &fixture, "dlg_source", "")
			appendDelegateShellEventsAt(t, delegateCommandJournal(source))
			addDelegateBelow(t, &fixture, "dlg_reporter", fixture.delegateID)
			appendToDelegateJournal(t, &fixture, finishedRunEvents("dlg_reporter", "report")...)
			state := watchSendOwedTo(fixture, "late", 0)
			state.Key.VisibleSessionID, state.SourceDelegateID = delegateChildSession(source), source.delegateID
			if !tc.runtimeOwes {
				saveWatchSend(t, delegateCommandJournal(source), state)
			}
			heal := replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
			var refuse atomic.Bool
			clk := agenttest.NewFakeClock()
			root, err := restoreDelegateResourceBootstrapSessionWithClock(fixture.client, fixture.profile, fixture.rootWorkingDir, fixture.meta, fixture.stateDir, testConfig{
				disableRestoredDelegateNotifyDrive: true,
				sandboxProber:                      bwrapCapableProber(fixture.rootWorkingDir),
				delegateAttentionOpenWriter: func(path, sessionID string) (*transcript.Writer, []transcript.Entry, error) {
					// The report arrives first, so only the send meets the refusal.
					if refuse.Load() && countAttentionEntries(t, fixture.transcriptPath, "delegate:dlg_reporter/delivery/1") != 0 {
						return nil, nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
					}
					return transcript.OpenWriterForSession(path, sessionID)
				},
			}, clk)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			end := tc.begin(t, root, fixture, source, state, &refuse)
			heal()
			retryDelegateStorage(clk)
			if root.delegateController.storageUnavailable(fixture.delegateID) {
				t.Fatal("the receiver did not return")
			}
			requireWatchSendReceived(t, fixture, state, 0)
			end()
			requireWatchSendReceived(t, fixture, state, 1)
			stored, err := jobstore.ReadEvents(delegateCommandJournal(source))
			if err != nil {
				t.Fatal(err)
			}
			if pending := jobstore.FoldWatchSends(stored).Pending; len(pending) != 0 {
				t.Fatalf("the source still owes %v", pending)
			}
			root.delegateController.wakeOwedWatchSources()
			requireWatchSendReceived(t, fixture, state, 1)
			if owed := root.delegateController.coldWatchOwed; len(owed) != 0 {
				t.Fatalf("every wake reads the journals of %v, which owe nothing", owed)
			}
		})
	}
}

// News for a delegate whose files cannot be read is saved at its source. It
// keeps no process alive, and a start with readable files hands it over once.
func TestNewsForAnUnreadableDelegateOutlivesTheProcess(t *testing.T) {
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("source with a runtime=%t", live), func(t *testing.T) {
			f := newStoppedNewsFixture(t)
			source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
			appendDelegateShellEventsAt(t, delegateCommandJournal(source))
			state := watchSendOwedTo(f.idleDelegateRestoreInputFixture, "waits", 0)
			state.Key.VisibleSessionID, state.SourceDelegateID = delegateChildSession(source), source.delegateID
			heal := replaceFileForTest(t, f.transcriptPath, zeroMiddle)
			start := time.Unix(1_700_001_000, 0)
			root := f.start(t, start)
			if live {
				_, sub, err := root.restoreColdDelegateAttentionRuntime(source.delegateID)
				if err != nil {
					t.Fatal(err)
				}
				// The reminder of the restart holds retirement whatever else is owed.
				sub.sess.mu.Lock()
				sub.sess.steeringQueue = nil
				sub.sess.mu.Unlock()
				oweWatchSend(t, sub.sess, state)
			} else {
				saveWatchSend(t, delegateCommandJournal(source), state)
			}
			f.retire(t, root)
			heal()
			root = f.start(t, start.Add(time.Hour))
			defer root.Close()
			requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, state, 1)
		})
	}
}

// A delegate without a runtime has no loop a wake could reach, so what it owes
// a returned delegate is handed over from its journal.
func TestWatchSendOfAColdSourceReachesItsReturnedReceiver(t *testing.T) {
	for _, below := range []bool{true, false} {
		t.Run(fmt.Sprintf("source below the receiver=%t", below), func(t *testing.T) {
			fixture := newReturnableDelegateFixture(t)
			oweDelegateShellReport(t, fixture)
			parentID := ""
			if below {
				parentID = fixture.delegateID
			}
			source := addDelegateBelow(t, &fixture, "dlg_source", parentID)
			other := addDelegateBelow(t, &fixture, "dlg_away", "")
			var states []jobstore.WatchSendState
			for i, receiver := range []idleDelegateRestoreInputFixture{fixture, other} {
				state := watchSendOwedTo(receiver, receiver.delegateID, int64(i))
				state.Key.VisibleSessionID, state.SourceDelegateID = delegateChildSession(source), source.delegateID
				saveWatchSend(t, delegateCommandJournal(source), state)
				states = append(states, state)
			}
			replaceFileForTest(t, other.transcriptPath, zeroMiddle)
			heal := replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
			clk := agenttest.NewFakeClock()
			root := restoreWithDelegateStorage(t, fixture, clk)
			defer root.Close()
			heal()
			retryDelegateStorage(clk)

			requireWatchSendReceived(t, fixture, states[0], 1)
			stored, err := jobstore.ReadEvents(delegateCommandJournal(source))
			if err != nil {
				t.Fatal(err)
			}
			pending := jobstore.FoldWatchSends(stored).Pending
			if pending[states[0].Key] != nil || pending[states[1].Key] == nil {
				t.Fatalf("the source owes %v, want only the send to the delegate that is still away", pending)
			}
		})
	}
}

func TestWatchSendsHandedOverByTheStartKeepTheirOrder(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	appendDelegateShellEventsAt(t, delegateCommandJournal(fixture))
	older, newer := watchSendOwedTo(fixture, "z_older", 0), watchSendOwedTo(fixture, "a_newer", 1)
	for _, state := range []jobstore.WatchSendState{newer, older} {
		saveWatchSend(t, rootCommandJournal(fixture), state)
	}
	root := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	defer root.Close()
	want := []string{stableWatchAttentionID(older), stableWatchAttentionID(newer)}
	if got := deliveredAttentionOrder(t, fixture.transcriptPath); !slices.Equal(got, want) {
		t.Fatalf("the receiver got %v, want %v", got, want)
	}
}
