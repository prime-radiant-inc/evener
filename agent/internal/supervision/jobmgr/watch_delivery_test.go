package jobmgr

import (
	"errors"
	"fmt"
	"path/filepath"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/llm"
	"reflect"
	"strings"
	"testing"
	"time"
)

// --- moved from watch_delivery_test.go ---

func fireCommunicate(jm *Manager, msg string) {
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: msg})
}

// A watch has no lifetime delivery cap: it keeps delivering, and stays armed,
// well past the 50 condition fires that used to end it.
func TestNoSendSelfWatchLoopStopsAtTheRunawayDepth(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var queued []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { queued = append(queued, n) }
	installWatchBelowValidation(t, jm, watch.Request{Target: watch.Caller, Events: []string{"communicate"}})
	communicate := func(p *provenance.Causal) {
		jm.OnSessionEvent(events.SessionEvent{Kind: events.EventCommunicate, SessionID: jm.SessionID(), Data: events.CommunicateData{Message: "reply"}, Provenance: p})
	}
	deliveries := func() int {
		rows := jm.WatchStatusSnapshots()
		if len(rows) == 0 {
			t.Fatal("the watch is no longer armed")
		}
		return rows[0].Cfg.Accounting.Deliveries()
	}

	communicate(nil) // the user's own message starts the chain
	turns := 0
	for len(queued) > 0 && turns < 4*runawaySelfInfluenceDepth {
		n := queued[0]
		queued = queued[1:]
		communicate(n.Provenance) // the notification turn replies
		turns++
	}
	if len(queued) != 0 {
		t.Fatalf("the self-feeding chain was still running after %d notification turns", turns)
	}
	if got := deliveries(); got != runawaySelfInfluenceDepth {
		t.Fatalf("the chain delivered %d fires, want it stopped at the runaway depth %d", got, runawaySelfInfluenceDepth)
	}

	communicate(nil) // a fresh message outside the chain
	if got := deliveries(); got != runawaySelfInfluenceDepth+1 {
		t.Fatalf("a communicate outside the chain delivered %d more fires, want 1", got-runawaySelfInfluenceDepth)
	}
}

// A caller frame the model already has, whose delivered record keeps failing to
// persist, must not keep the notification rail busy: after a bounded number of
// attempts it leaves the pending set (so no boundary re-enqueues it), and the
// model still saw it exactly once.
func TestNoSendRunawayNoticeIsNotAFireAfterLineageTruncation(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, queued := noSendCommunicateWatch(t, jm)
	ownFires := func(p *provenance.Causal) int {
		return provenance.SelfInfluenceDepth(p, cfg.watchID, "", func(string) bool { return true })
	}
	// Hops through another watch push the lineage past its diagnostic bound.
	otherHops := func(p *provenance.Causal) *provenance.Causal {
		for range 20 {
			p = provenance.WithWatch(p, "watch_other", "wg_other", jobstore.NewWatchSendDeliveryID(), jm.SessionID(), "")
		}
		return p
	}
	var chain *provenance.Causal
	for range runawaySelfInfluenceDepth {
		chain = provenance.WithWatch(chain, cfg.watchID, cfg.generation, jobstore.NewWatchSendDeliveryID(), jm.SessionID(), "")
	}
	chain = otherHops(chain)
	if !chain.ChainTruncated || ownFires(chain) != runawaySelfInfluenceDepth {
		t.Fatalf("setup: truncated=%t own fires=%d, want a truncated lineage holding %d own fires", chain.ChainTruncated, ownFires(chain), runawaySelfInfluenceDepth)
	}

	communicateWith(jm, chain)
	if len(*queued) != 1 || watchDeliveries(jm, cfg) != 0 {
		t.Fatalf("at the runaway depth: queued=%d deliveries=%d, want one notice and no delivery", len(*queued), watchDeliveries(jm, cfg))
	}
	notice := (*queued)[0]
	if got := ownFires(notice.Provenance); got != ownFires(chain) {
		t.Fatalf("the notice's lineage holds %d own fires, want %d: the notice is not a fire", got, ownFires(chain))
	}

	reply := notice.Provenance
	for range 10 {
		reply = otherHops(reply)
		communicateWith(jm, reply)
	}
	if len(*queued) != 1 || watchDeliveries(jm, cfg) != 0 {
		t.Fatalf("after the notice's turn and more hops: queued=%d deliveries=%d, want the chain to stay stopped", len(*queued), watchDeliveries(jm, cfg))
	}

	communicateWith(jm, nil)
	if got := watchDeliveries(jm, cfg); got != 1 {
		t.Fatalf("a communicate outside the chain delivered %d fires, want 1", got)
	}
}

// After 60 deliveries within an hour, the next
// delivery still goes out and carries a notice with the count; the notice is
// not repeated within the window, and comes back once the window has passed.
func TestWatchBackstopNoticeRidesTheDeliveryPastTheHourlyThreshold(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := agenttest.ClockStart()
	jm.now = func() time.Time { return now }
	_, queued := noSendCommunicateWatch(t, jm)
	fire := func() delivery.JobNotification {
		t.Helper()
		before := len(*queued)
		communicateWith(jm, nil)
		if len(*queued) != before+1 {
			t.Fatalf("fire queued %d notifications, want 1", len(*queued)-before)
		}
		now = now.Add(10 * time.Second)
		return (*queued)[before]
	}

	for i := range 60 {
		if n := fire(); n.BackstopFires != 0 {
			t.Fatalf("delivery %d carried the backstop notice, want none before the threshold", i+1)
		}
	}
	nextNotice := now.Add(time.Hour)
	crossing := fire()
	if crossing.BackstopFires != 61 {
		t.Fatalf("delivery 61 carried backstop count %d, want 61", crossing.BackstopFires)
	}
	if block := delivery.FormatJobNotificationBlock(crossing, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent); !strings.Contains(block, llm.SystemNotificationOpenTag) {
		t.Fatal("the rendered delivery does not carry a system notification")
	}
	for i := range 60 {
		if n := fire(); n.BackstopFires != 0 {
			t.Fatalf("delivery %d after the notice repeated it within the hour", i+1)
		}
	}

	// Exactly the first notice ages out. The 60 deliveries since it still count.
	now = nextNotice
	if again := fire(); again.BackstopFires != 61 {
		t.Fatalf("an hour later, the delivery past the threshold carried count %d, want 61", again.BackstopFires)
	}
}

// A send watch's frame delivered past the hourly threshold carries the notice too.
func TestSendWatchBackstopNoticeRidesTheFrame(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := agenttest.ClockStart()
	jm.now = func() time.Time { return now }
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	frameOfFire := func() string {
		t.Helper()
		communicateWith(jm, nil)
		now = now.Add(10 * time.Second)
		pending := jm.PendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("pending frames = %d, want 1", len(pending))
		}
		rendered := jm.renderWatchSendFrame(pending[0].cfg, pending[0].State)
		if err := jm.settleWatchSendDelivered(pending[0].cfg, pending[0].State); err != nil {
			t.Fatalf("settle: %v", err)
		}
		return rendered
	}
	for i := range 60 {
		if strings.Contains(frameOfFire(), llm.SystemNotificationOpenTag) {
			t.Fatalf("frame %d carried a system notification before the threshold", i+1)
		}
	}
	if !strings.Contains(frameOfFire(), llm.SystemNotificationOpenTag) {
		t.Fatal("the frame past the threshold does not carry the backstop notice")
	}
	if strings.Contains(frameOfFire(), llm.SystemNotificationOpenTag) {
		t.Fatal("the next frame repeated the notice within the hour")
	}
}

// The hourly backstop counts only the deliveries inside the window: ones that
// aged out of the hour no longer count toward the threshold, so the notice
// waits for enough fresh deliveries.
func TestSendWatchBackstopExpiresDeliveriesOutsideTheWindow(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := agenttest.ClockStart()
	jm.now = func() time.Time { return now }
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	deliverFrame := func() string {
		t.Helper()
		communicateWith(jm, nil)
		now = now.Add(10 * time.Second)
		pending := jm.PendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("pending frames = %d, want 1", len(pending))
		}
		rendered := jm.renderWatchSendFrame(pending[0].cfg, pending[0].State)
		if err := jm.settleWatchSendDelivered(pending[0].cfg, pending[0].State); err != nil {
			t.Fatalf("settle: %v", err)
		}
		return rendered
	}
	// Ten deliveries that will age out of the window, then fifty that stay
	// inside it: at most fifty count.
	for i := range 10 {
		if strings.Contains(deliverFrame(), llm.SystemNotificationOpenTag) {
			t.Fatalf("frame %d carried the notice before the threshold", i+1)
		}
	}
	now = now.Add(30 * time.Minute)
	for i := range 50 {
		if strings.Contains(deliverFrame(), llm.SystemNotificationOpenTag) {
			t.Fatalf("frame %d carried the notice before the threshold", i+1)
		}
	}
	// The first ten deliveries are now outside the hour, so the count reads
	// only the fifty inside it and the threshold is ten deliveries away.
	now = now.Add(40 * time.Minute)
	for i := range 10 {
		if strings.Contains(deliverFrame(), llm.SystemNotificationOpenTag) {
			t.Fatalf("frame %d after the window edge carried the notice %d deliveries early", i+1, 10-i)
		}
	}
	if !strings.Contains(deliverFrame(), llm.SystemNotificationOpenTag) {
		t.Fatal("the frame past the fresh threshold does not carry the backstop notice")
	}
}

// A send watch's runaway drop raises one diagnostic carrying the triggering
// lineage (not a fire), and the stopped chain stays stopped: a later fire in
// it, even after its lineage truncates, records nothing and raises nothing. A
// fire from outside the chain records a frame again.
func TestSendRunawayDiagnosticCarriesTheLineageAndTheChainStaysStopped(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var diagnostics []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { diagnostics = append(diagnostics, n) }
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: "dlg_observer"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	ownFires := func(p *provenance.Causal) int {
		return provenance.SelfInfluenceDepth(p, cfg.watchID, "", func(string) bool { return true })
	}
	var chain *provenance.Causal
	jm.mu.Lock()
	for range runawaySelfInfluenceDepth {
		id := jobstore.NewWatchSendDeliveryID()
		jm.watchSends.MarkDelivered(id)
		chain = provenance.WithWatch(chain, cfg.watchID, cfg.generation, id, jm.SessionID(), "")
	}
	jm.mu.Unlock()

	communicateWith(jm, chain)
	if jm.HasPendingWatchSends() || len(diagnostics) != 1 {
		t.Fatalf("at the runaway depth: pending=%t diagnostics=%d, want the frame dropped with one diagnostic", jm.HasPendingWatchSends(), len(diagnostics))
	}
	notice := diagnostics[0]
	if notice.Provenance == nil || ownFires(notice.Provenance) != ownFires(chain) {
		t.Fatalf("the diagnostic's lineage holds %d own fires, want the triggering %d", ownFires(notice.Provenance), ownFires(chain))
	}

	reply := notice.Provenance
	for range 5 {
		for range 20 {
			reply = provenance.WithWatch(reply, "watch_other", "wg_other", jobstore.NewWatchSendDeliveryID(), jm.SessionID(), "")
		}
		communicateWith(jm, reply)
	}
	if jm.HasPendingWatchSends() || len(diagnostics) != 1 {
		t.Fatalf("after the diagnostic's turn: pending=%t diagnostics=%d, want the chain to stay stopped", jm.HasPendingWatchSends(), len(diagnostics))
	}

	communicateWith(jm, nil)
	if !jm.HasPendingWatchSends() {
		t.Fatal("a fire from outside the stopped chain recorded no frame")
	}
}

// The hourly backstop counts delivered frames: matches that coalesce into one
// pending frame are one delivery, and a due notice rides whichever frame
// survives to delivery.
func TestSendWatchBackstopCountsDeliveredFramesAcrossCoalescing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := agenttest.ClockStart()
	jm.now = func() time.Time { return now }
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	deliverPending := func() string {
		t.Helper()
		pending := jm.PendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("pending frames = %d, want 1", len(pending))
		}
		rendered := jm.renderWatchSendFrame(pending[0].cfg, pending[0].State)
		if err := jm.settleWatchSendDelivered(pending[0].cfg, pending[0].State); err != nil {
			t.Fatalf("settle: %v", err)
		}
		return rendered
	}
	// Two matches coalesce into each delivered frame, so the matches pass the
	// threshold long before the deliveries do.
	for i := range 60 {
		communicateWith(jm, nil)
		communicateWith(jm, nil)
		now = now.Add(10 * time.Second)
		if strings.Contains(deliverPending(), llm.SystemNotificationOpenTag) {
			t.Fatalf("delivered frame %d carried the notice, want none before the threshold", i+1)
		}
	}
	communicateWith(jm, nil)
	pending := jm.PendingWatchSendDeliveries()
	if len(pending) != 1 || jm.watchSendBackstopFires(pending[0].cfg, pending[0].State) != 61 {
		t.Fatal("the pending frame did not reserve the notice")
	}
	// The busy receiver settles nothing, so every match replaces the frame.
	for range 10 {
		communicateWith(jm, nil)
	}
	if !strings.Contains(deliverPending(), llm.SystemNotificationOpenTag) {
		t.Fatal("the delivered frame past the threshold does not carry the notice")
	}
	communicateWith(jm, nil)
	if strings.Contains(deliverPending(), llm.SystemNotificationOpenTag) {
		t.Fatal("the next delivered frame repeated the notice within the hour")
	}
}

// Past the hourly threshold, a batch of pending observations from one watch
// carries the notice on exactly one frame: settlement is what makes the notice
// given, so a frame that has not settled yet must not release the choice of
// which frame carries it to the rest of the batch.
func TestSendWatchBackstopNoticeRidesOnePendingFramePerBatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := agenttest.ClockStart()
	jm.now = func() time.Time { return now }
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "caller",
		Events: []string{"assistant.message"},
		Send:   &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	// The watch has already delivered past the threshold this hour, so its
	// next frame is due the notice.
	jm.mu.Lock()
	for range 60 {
		cfg.accounting.Notify(now, now)
	}
	jm.mu.Unlock()

	// The receiver settles none of these, so the observations pend together.
	for i := range 5 {
		jm.mu.Lock()
		delivery := jm.conditionFireSendLocked(jm.watchSendSnapshot(cfg, fmt.Sprintf("obs_%d", i), "observation", events.SessionEvent{SessionID: jm.SessionID()}))
		jm.mu.Unlock()
		if _, _, ok, err := jm.recordWatchSend(delivery); err != nil || !ok {
			t.Fatalf("observation %d: ok=%v err=%v", i, ok, err)
		}
	}
	pending := jm.PendingWatchSendDeliveries()
	if len(pending) != 5 {
		t.Fatalf("pending frames = %d, want 5", len(pending))
	}
	carried := 0
	for _, frame := range pending {
		if strings.Contains(jm.renderWatchSendFrame(frame.cfg, frame.State), llm.SystemNotificationOpenTag) {
			carried++
		}
	}
	if carried != 1 {
		t.Fatalf("%d of %d pending frames carried the hourly notice, want exactly 1", carried, len(pending))
	}
}

// TestWatchSendDeliveryConcurrentExecutorsClaimOnce drives two executors of the
// SAME watch-send delivery id through the exact window issue #327 describes: the
// ancestor drain and the child turn-boundary flush can both reach
// deliverPendingWatchSend for one delivery id. Executor A is parked after its
// durable Delivered event lands but before it removes the in-memory pending and
// releases its receipt, so executor B enters and observes that same in-memory
// pending as current. Without a per-delivery executor claim, B re-appends the
// old pending behind Delivered and raises the "stable watch delivery is not the
// durable pending head" hard error, which the drain path escalates to exit 1.
// With the claim, B stands down before it touches the store.
func TestRecordWatchSendDropsASendWhoseWatchedIdentityCannotBeResolved(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, _ := installedSendWatch(t, jm, "job_target", watch.Watched)
	delivery := jm.watchSendSnapshot(cfg, watch.Caller, "trigger", events.SessionEvent{SessionID: jm.SessionID()})
	if !jm.isCurrentWatchSendDelivery(delivery) {
		t.Fatal("precondition: a freshly installed watch's delivery is current")
	}

	_, _, ok, err := jm.recordWatchSend(delivery)
	if ok || err != nil {
		t.Fatalf("recordWatchSend = (ok=%v, err=%v), want the send dropped without error", ok, err)
	}
	if got := len(storedWatchSendEvents(t, jm, jobstore.EventWatchSendDropped)); got != 1 {
		t.Fatalf("dropped events = %d, want 1", got)
	}
	if len(cfg.pending) != 0 || jm.HasPendingWatchSends() {
		t.Fatalf("pending sends = %d, want none left behind", len(cfg.pending))
	}
}

// Every send state carries a delivery id of its own, so two frames of one watch
// are never mistaken for one delivery.
func TestWatchSendStateMintsADistinctDeliveryID(t *testing.T) {
	t.Parallel()
	d := watchSendDelivery{cfg: &watchConfig{watchID: "watch", generation: "generation"}}
	first := d.pendingState(watch.Caller)
	second := d.pendingState(watch.Caller)
	if first.DeliveryID == "" || first.DeliveryID == second.DeliveryID {
		t.Fatalf("delivery ids = %q and %q, want two distinct non-empty ids", first.DeliveryID, second.DeliveryID)
	}
}

func TestSendFrameRendersFrameAndClonesStateProvenance(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, _ := installedSendWatch(t, jm, "job_target", watch.Caller)
	cfg.note = "include this note"
	ev := events.New(events.CommunicateData{Message: "payload", EndTurn: true})
	ev.SessionID = jm.SessionID()
	ev.Provenance = provenance.WithWatch(nil, "watch_parent", "gen_parent", "wd_parent", jm.SessionID(), "job_parent")
	d := jm.watchSendSnapshot(cfg, cfg.target, "trigger", ev)
	d = jm.snapshotWatchSendFrame(d)
	state := d.pendingState(watch.Caller)
	want := watch.Frame(cfg.watchID, cfg.note, cfg.target, "trigger", d.deliveryID, ev, ev.Provenance, nil)
	if state.Frame != want || state.Key.ResolvedSendTo != watch.Caller || state.DeliveryID != d.deliveryID {
		t.Fatalf("pending state = %+v, want the caller delivery with frame %q", state, want)
	}
	d.provenance.WatchKeys[0].WatchID = "mutated"
	if !provenance.ContainsWatch(state.Provenance, "watch_parent", "gen_parent") ||
		!provenance.ContainsWatch(state.Provenance, cfg.watchID, cfg.generation) ||
		provenance.LatestDeliveryID(state.Provenance) != d.deliveryID {
		t.Fatalf("pending provenance lost the parent or current fire: %+v", state.Provenance)
	}
}

// A delivery that is not for a live watch, or whose watch was replaced after
// the frame was taken, records nothing and raises nothing.
func TestRecordWatchSendIgnoresADeliveryThatIsNoLongerCurrent(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, key := installedSendWatch(t, jm, "job_target", watch.Caller)
	delivery := jm.watchSendSnapshot(cfg, "job_target", "trigger", events.SessionEvent{SessionID: jm.SessionID()})
	jm.mu.Lock()
	jm.watches.Remove(key)
	jm.mu.Unlock()

	for name, d := range map[string]watchSendDelivery{
		"empty delivery":   {},
		"superseded watch": delivery,
	} {
		if _, _, ok, err := jm.recordWatchSend(d); ok || err != nil {
			t.Fatalf("%s: recordWatchSend = (ok=%v, err=%v), want ignored", name, ok, err)
		}
	}
	if got := len(storedWatchSendEvents(t, jm, jobstore.EventWatchSendPending)); got != 0 {
		t.Fatalf("pending events = %d, want none", got)
	}
}

// A send already settled for its update sequence is not recorded again.
func TestRecordWatchSendIgnoresADeliveryAlreadySettled(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, _ := installedSendWatch(t, jm, "job_settled", watch.Caller)
	d := jm.watchSendSnapshot(cfg, "job_settled", "settled", events.SessionEvent{SessionID: jm.SessionID()})
	state := d.pendingState(watch.Caller)
	cfg.settledUpdateSeq = map[jobstore.WatchSendKey]uint64{state.Key: d.updateSeq}

	if _, _, ok, err := jm.recordWatchSend(d); ok || err != nil {
		t.Fatalf("recordWatchSend = (ok=%v, err=%v), want ignored", ok, err)
	}
	if got := len(storedWatchSendEvents(t, jm, jobstore.EventWatchSendPending)); got != 0 {
		t.Fatalf("pending events = %d, want none", got)
	}
}

// A send that is the end of a self-influence chain at the depth limit is
// dropped and the stop is recorded with its reason, so the chain ends once.
func TestRecordWatchSendStopsARunawayChainAndRecordsWhy(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, _ := installedSendWatch(t, jm, "job_runaway", watch.Caller)
	d := jm.watchSendSnapshot(cfg, "job_runaway", "runaway", events.SessionEvent{SessionID: jm.SessionID()})
	d.fuseDepth = runawaySelfInfluenceDepth

	if _, _, ok, err := jm.recordWatchSend(d); ok || err != nil {
		t.Fatalf("recordWatchSend = (ok=%v, err=%v), want the runaway send dropped", ok, err)
	}
	dropped := storedWatchSendEvents(t, jm, jobstore.EventWatchSendDropped)
	if len(dropped) != 1 || dropped[0].WatchSend == nil || dropped[0].WatchSend.DiagnosticReason != "runaway" {
		t.Fatalf("dropped events = %+v, want one with the runaway reason", dropped)
	}
}

// When the pending record of a watch's final frame cannot be written, the frame
// stays in memory so the end of the watch can retry it, and the write error is
// returned.
func TestRecordWatchSendKeepsATerminalFrameWhoseRecordFailed(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, err := newWatchConfig(watch.Request{Target: "job_terminal", Send: &watch.Send{To: watch.Caller}}, jm.Now(), "")
	if err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	jm.watches.MarkDetached(cfg)
	jm.mu.Unlock()
	d := jm.watchSendSnapshot(cfg, "job_terminal", "terminal", events.SessionEvent{SessionID: jm.SessionID()})
	d.allowAfterTerminalExpiry = true
	fault := errors.New("terminal pending append fault")
	jm.appendEvent = func(jobstore.Event) error { return fault }

	if _, _, ok, err := jm.recordWatchSend(d); ok || !errors.Is(err, fault) {
		t.Fatalf("recordWatchSend = (ok=%v, err=%v), want the append fault", ok, err)
	}
	if len(cfg.pending) != 1 {
		t.Fatalf("retained pending frames = %d, want the unpersisted terminal frame kept", len(cfg.pending))
	}
}

func TestClearWatchByIDClearsDurableActiveWatchWithoutLiveConfig(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	jm.mu.Lock()
	for key, cfg := range jm.watches.All() {
		if cfg.watchID == res.WatchID {
			closeWatchConfig(cfg)
			jm.watches.Remove(key)
		}
	}
	jm.mu.Unlock()

	if _, err := jm.ClearWatchByID(res.WatchID); err != nil {
		t.Fatalf("clear by watch_id: %v", err)
	}
	watches, err := jm.Store().LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[res.WatchID]
	if watch == nil || watch.Active || watch.EndReason != "cleared" {
		t.Fatalf("watch = %+v, want durable cleared row", watch)
	}
}

func TestWatchSendTokenResolvesAndSettlesByDurableKey(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	_, key, deliveryID := installCallerSendWatchWithCurrentFrame(t, jm, "frame-v2")
	tok := &delivery.WatchSendToken{Key: key, UpdateSeq: 2, DeliveryID: deliveryID}
	send, ok := jm.ResolveWatchSendToken(tok)
	if !ok {
		t.Fatal("current token did not resolve")
	}
	if _, ok := jm.ResolveWatchSendToken(&delivery.WatchSendToken{Key: key, UpdateSeq: 1, DeliveryID: deliveryID}); ok {
		t.Fatal("stale update token resolved")
	}
	n := delivery.JobNotification{WatchSend: tok}
	if render, err := send.Prepare(&n); err != nil || !render || n.WatchSendFrame != "frame-v2" {
		t.Fatalf("prepare: frame=%q render=%t err=%v", n.WatchSendFrame, render, err)
	}
	if err := send.Settle(); err != nil {
		t.Fatalf("settle watch send: %v", err)
	}
	if _, ok := jm.ResolveWatchSendToken(tok); ok {
		t.Fatal("settled token resolved again")
	}
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil && event.WatchSend.Key == key && event.WatchSend.DeliveryID == deliveryID {
			if jm.HasPendingWatchSends() {
				t.Fatal("settled caller frame remains pending")
			}
			return
		}
	}
	t.Fatal("durable watch_send_delivered event missing")
}

func TestWatchSendTokenSettlementPreservesReplacement(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, key, id := installCallerSendWatchWithCurrentFrame(t, jm, "original")
	tok := &delivery.WatchSendToken{Key: key, UpdateSeq: 2, DeliveryID: id}
	send, ok := jm.ResolveWatchSendToken(tok)
	if !ok {
		t.Fatal("current token did not resolve")
	}
	fireCommunicate(jm, "replacement")
	n := delivery.JobNotification{WatchSend: tok}
	if render, err := send.Prepare(&n); err != nil || !render || n.WatchSendFrame != "original" {
		t.Fatalf("bound frame = %q render=%t err=%v", n.WatchSendFrame, render, err)
	}
	if err := send.Settle(); err != nil {
		t.Fatal(err)
	}
	pending := jm.PendingWatchSendDeliveries()
	if len(pending) != 1 || pending[0].State.Key != key || pending[0].State.UpdateSeq <= tok.UpdateSeq || !jm.watchSendDelivered(id) {
		t.Fatalf("expected original delivered and replacement pending, got %+v", pending)
	}
	next := pending[0].State
	if err := jm.dropWatchSend(next, cfg, "test drop"); err != nil {
		t.Fatal(err)
	}
	if _, ok := jm.ResolveWatchSendToken(delivery.WatchSendTokenNotification("", next).WatchSend); ok {
		t.Fatal("dropped token still resolved")
	}
}

func TestAppendWatchSendEventsBatchesMultiEventGroups(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	var batches [][]jobstore.Event
	var singles int
	origSingle := jm.appendEvent
	jm.appendEvent = func(e jobstore.Event) error {
		singles++
		return origSingle(e)
	}
	jm.appendEvents = func(events []jobstore.Event) error {
		batches = append(batches, events)
		// Mirror AppendBatch semantics for the test store: append each event
		// through the real single seam so the fold stays identical.
		for _, e := range events {
			if err := origSingle(e); err != nil {
				return err
			}
		}
		return nil
	}

	// Single event: must stay on the appendEvent seam (no batch call).
	single := jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: jm.Now()}
	if err := jm.AppendWatchSendEvents([]jobstore.Event{single}); err != nil {
		t.Fatalf("appendWatchSendEvents single: %v", err)
	}
	if len(batches) != 0 {
		t.Fatalf("single-event append went through AppendBatch (%d batch calls); singles must stay on the appendEvent seam", len(batches))
	}
	if singles != 1 {
		t.Fatalf("single-event append hit appendEvent %d times, want 1", singles)
	}

	// Multi-event group: exactly one batch call carrying every event.
	evicted := single
	evicted.Kind = jobstore.EventWatchSendEvicted
	if err := jm.AppendWatchSendEvents([]jobstore.Event{single, evicted}); err != nil {
		t.Fatalf("appendWatchSendEvents multi: %v", err)
	}
	if len(batches) != 1 {
		t.Fatalf("multi-event append made %d AppendBatch calls, want exactly 1 (one fsync per co-generated group)", len(batches))
	}
	if len(batches[0]) != 2 {
		t.Fatalf("batch carried %d events, want 2 (pending + eviction land together or roll back together)", len(batches[0]))
	}
	if singles != 1 {
		t.Fatalf("multi-event append leaked %d extra appendEvent calls; the batch seam must own the group", singles-1)
	}

	// Batch error propagates (all-or-nothing surfaces to the caller).
	want := errors.New("batch fsync failed")
	jm.appendEvents = func([]jobstore.Event) error { return want }
	if err := jm.AppendWatchSendEvents([]jobstore.Event{single, evicted}); !errors.Is(err, want) {
		t.Fatalf("multi-event append error = %v, want the batch failure", err)
	}
}

// TestPersistPendingWatchSendBatchesCapOverflowEvictions drives a real
// cap-overflow through persistPendingWatchSend (via recordWatchSend): with the
// pending map full, the next send evicts the oldest entry, and the pending
// event plus the eviction terminal event must land in ONE AppendBatch call —
// one fsync, all-or-nothing — with no per-event appendEvent calls. A batch
// failure must leave neither event durable nor the runtime map changed.
func TestPersistPendingWatchSendBatchesCapOverflowEvictions(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "caller",
		Events: []string{"assistant.message"},
		Send:   &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)

	build := func(target string) watchSendDelivery {
		jm.mu.Lock()
		defer jm.mu.Unlock()
		return jm.watchSendSnapshot(cfg, target, "test", events.SessionEvent{SessionID: jm.SessionID()})
	}

	// Fill the pending map to the cap through the durable path.
	for i := range defaultWatchSendPendingCap {
		if _, _, ok, err := jm.recordWatchSend(build(fmt.Sprintf("target_%d", i))); err != nil || !ok {
			t.Fatalf("fill send %d: ok=%v err=%v", i, ok, err)
		}
	}
	if len(cfg.pending) != defaultWatchSendPendingCap {
		t.Fatalf("pending entries = %d, want %d", len(cfg.pending), defaultWatchSendPendingCap)
	}
	oldestKey := cfg.pendingOrder[0]

	// Count seam calls for the overflow send.
	var batches [][]jobstore.Event
	var singles int
	origSingle := jm.appendEvent
	origBatch := jm.appendEvents
	jm.appendEvent = func(e jobstore.Event) error {
		singles++
		return origSingle(e)
	}
	jm.appendEvents = func(evts []jobstore.Event) error {
		batches = append(batches, evts)
		return origBatch(evts)
	}

	state, _, ok, err := jm.recordWatchSend(build("target_overflow"))
	if err != nil || !ok {
		t.Fatalf("overflow send: ok=%v err=%v", ok, err)
	}
	if len(batches) != 1 {
		t.Fatalf("overflow persist made %d AppendBatch calls, want exactly 1 (pending + eviction share one fsync)", len(batches))
	}
	if len(batches[0]) != 2 {
		t.Fatalf("batch carried %d events, want 2 (pending + eviction land together or roll back together)", len(batches[0]))
	}
	if batches[0][0].Kind != jobstore.EventWatchSendPending || batches[0][1].Kind != jobstore.EventWatchSendEvicted {
		t.Fatalf("batch kinds = [%v %v], want [pending evicted]", batches[0][0].Kind, batches[0][1].Kind)
	}
	if singles != 0 {
		t.Fatalf("overflow persist leaked %d appendEvent calls; the batch seam must own the group", singles)
	}

	// Runtime map: oldest evicted, newcomer present, size still at cap.
	if cfg.pending[oldestKey] != nil {
		t.Fatal("evicted oldest key still in runtime pending map")
	}
	if cfg.pending[state.Key] == nil {
		t.Fatal("overflow send missing from runtime pending map")
	}
	if len(cfg.pending) != defaultWatchSendPendingCap {
		t.Fatalf("pending entries = %d, want %d", len(cfg.pending), defaultWatchSendPendingCap)
	}

	// Durable fold: newcomer pending, oldest gone.
	folded := loadWatchSendRecord(t, jm).Pending
	if folded[state.Key] == nil {
		t.Fatal("overflow send missing from durable pending fold")
	}
	if folded[oldestKey] != nil {
		t.Fatal("evicted oldest key still in durable pending fold")
	}
	if len(folded) != defaultWatchSendPendingCap {
		t.Fatalf("durable pending entries = %d, want %d", len(folded), defaultWatchSendPendingCap)
	}

	// Batch failure: all-or-nothing — neither event durable, runtime unchanged.
	want := errors.New("batch fsync failed")
	jm.appendEvents = func([]jobstore.Event) error { return want }
	before := len(loadJobStoreEvents(t, jm))
	runtimeBefore := len(cfg.pending)
	if _, _, ok, err := jm.recordWatchSend(build("target_lost")); !errors.Is(err, want) || ok {
		t.Fatalf("failed batch: ok=%v err=%v, want ok=false + the batch failure", ok, err)
	}
	if got := len(loadJobStoreEvents(t, jm)); got != before {
		t.Fatalf("failed batch left %d journal events, want %d (all-or-nothing)", got, before)
	}
	if len(cfg.pending) != runtimeBefore {
		t.Fatalf("failed batch changed runtime pending %d -> %d, want unchanged", runtimeBefore, len(cfg.pending))
	}
}

// TestPersistPendingWatchSendEvictsBeforeStableVerification pins the
// eviction/runtime ordering fixed for roborev on head 68a473c: the
// cap-overflow eviction events land in the same batch as the pending event,
// so the evicted keys must leave the runtime map BEFORE the fallible
// CompleteWatchEnqueue/refold verification — not after it. A verification
// failure still returns persisted=true with the batch already durable, and
// the journal and the runtime map must agree on that path too.
//
// The fault injection fails CompleteWatchEnqueue deterministically: the
// overflow send begins a real stable enqueue, then the test steals the live
// enqueue receipt out of the controller (the stop-capture path in
// TestDelegateWatch_StopFencesAndDrainsBothReceiptClasses proves
// receipts stay completable once admitted) so completion reports a stale
// lease. The batch (pending + eviction) is already durable at that point,
// and the return carries persisted=true + the completion failure. The
// evicted key must already be gone from the runtime map.
func TestPersistPendingWatchSendPersistsEachEvictionOnce(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "caller",
		Events: []string{"assistant.message"},
		Send:   &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	build := func(target string) watchSendDelivery {
		jm.mu.Lock()
		defer jm.mu.Unlock()
		return jm.watchSendSnapshot(cfg, target, "test", events.SessionEvent{SessionID: jm.SessionID()})
	}
	for i := range defaultWatchSendPendingCap {
		if _, _, ok, err := jm.recordWatchSend(build(fmt.Sprintf("target_%d", i))); err != nil || !ok {
			t.Fatalf("fill send %d: ok=%v err=%v", i, ok, err)
		}
	}
	if _, _, ok, err := jm.recordWatchSend(build("target_overflow")); err != nil || !ok {
		t.Fatalf("overflow send: ok=%v err=%v", ok, err)
	}
	evicted := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendEvicted {
			evicted++
		}
	}
	if evicted != 1 {
		t.Fatalf("persisted %d EventWatchSendEvicted records, want exactly 1 (no double-persist)", evicted)
	}
}

// A stable watch reads its journal back after appending a frame. When that read
// fails the frame is already durable, so the owner is still woken and the frame
// stays pending in memory and on disk.
func TestConfigureWatch_LiveWatchCapRefusesAFreshKey(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedLiveWatches(t, jm, maxLiveWatches)
	_, err := jm.ConfigureWatch(callerEventWatch())
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("too many watches (%d live); clear one first", maxLiveWatches)) {
		t.Fatalf("create past the cap: err = %v", err)
	}
	if live := liveWatchCount(jm); live != maxLiveWatches {
		t.Fatalf("a refused create must leave the live set alone: live = %d", live)
	}
}

// The cap counts every live watch, timers included: with the timer count itself
// under its own cap, a fresh timer is refused by the watch cap, not the timer
// cap.
func TestConfigureWatch_LiveWatchCapCountsTimersToo(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedLiveWatches(t, jm, maxLiveWatches)
	_, err := jm.ConfigureWatch(watch.Request{Source: "self", Target: watch.Caller, RepeatSeconds: 60})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("too many watches (%d live); clear one first", maxLiveWatches)) {
		t.Fatalf("fresh timer past the cap: err = %v", err)
	}
}

// Re-registering a key the manager already holds is not growth, so the cap must
// not refuse it. Refusing here would strand every session that reaches the cap
// on a watch whose condition it can no longer change.
func TestConfigureWatch_LiveWatchCapAdmitsTheExistingKey(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedLiveWatches(t, jm, maxLiveWatches-1)
	first, err := jm.ConfigureWatch(callerEventWatch())
	if err != nil {
		t.Fatalf("create to the cap: %v", err)
	}
	if live := liveWatchCount(jm); live != maxLiveWatches {
		t.Fatalf("setup must reach the cap: live = %d", live)
	}
	again, err := jm.ConfigureWatch(callerEventWatch())
	if err != nil {
		t.Fatalf("identical re-registration at the cap: %v", err)
	}
	if again.WatchID != first.WatchID {
		t.Fatalf("identical re-registration must return the same watch: %q vs %q", again.WatchID, first.WatchID)
	}
	changed := callerEventWatch()
	changed.Note = "changed"
	if _, err := jm.ConfigureWatch(changed); err != nil {
		t.Fatalf("replacing an existing key at the cap: %v", err)
	}
	if live := liveWatchCount(jm); live != maxLiveWatches {
		t.Fatalf("an existing key must not grow the live set: live = %d", live)
	}
}

// Clearing is not growth either, and the slot a clear frees admits a fresh key.
func TestConfigureWatch_LiveWatchCapAdmitsClearAndFreesTheSlot(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedLiveWatches(t, jm, maxLiveWatches-1)
	installed, err := jm.ConfigureWatch(callerEventWatch())
	if err != nil {
		t.Fatalf("create to the cap: %v", err)
	}
	if _, err := jm.ClearWatchByID(installed.WatchID); err != nil {
		t.Fatalf("clear at the cap: %v", err)
	}
	if live := liveWatchCount(jm); live != maxLiveWatches-1 {
		t.Fatalf("clear must free its slot: live = %d", live)
	}
	if _, err := jm.ConfigureWatch(watch.Request{Source: "self", Target: watch.Caller, RepeatSeconds: 60}); err != nil {
		t.Fatalf("fresh key after a clear: %v", err)
	}
	if live := liveWatchCount(jm); live != maxLiveWatches {
		t.Fatalf("the freed slot must admit one watch: live = %d", live)
	}
}

func firedWatchClock(at time.Time) watch.Clock {
	var clock watch.Clock
	clock.RecordTick(watch.TickDecision{Fire: true}, at, 0)
	return clock
}

func pendingEndClock() watch.Clock {
	var clock watch.Clock
	clock.MarkEndPending()
	return clock
}

// TestJobManagerHasArmedWatch covers the armed-watch predicate over fixtures
// seeded on a frozen-clock manager: an empty manager has nothing armed, a
// repeating event watch and an armed timer both count, and each single
// one-shot spent signal reads as not armed. Every row asserts through the
// locking wrapper so the table also covers the lock discipline.
func TestJobManagerHasArmedWatch(t *testing.T) {
	t.Parallel()

	t.Run("empty manager has no armed watch", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		if jm.HasArmedWatch() {
			t.Fatal("hasArmedWatch = true on an empty manager, want false")
		}
	})

	t.Run("repeating event watch is armed", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		if _, err := jm.ConfigureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}}); err != nil {
			t.Fatalf("configureWatch: %v", err)
		}
		if !jm.HasArmedWatch() {
			t.Fatal("hasArmedWatch = false with a repeating event watch, want true")
		}
	})

	t.Run("armed timer is armed", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		// The tool layer always sends Source: "self" with a timer; the manager's
		// validation rejects a timer without it.
		if _, err := jm.ConfigureWatch(watch.Request{Target: watch.Caller, Source: "self", AfterSeconds: 3600}); err != nil {
			t.Fatalf("configureWatch: %v", err)
		}
		if !jm.HasArmedWatch() {
			t.Fatal("hasArmedWatch = false with an armed timer, want true")
		}
	})

	oneShotSpent := map[string]*watchConfig{
		"firedPendingEnd signal": {oneShot: true, clock: pendingEndClock()},
		"lastClockFire signal":   {oneShot: true, clock: firedWatchClock(time.Now())},
		"deliveryTimes signal":   {oneShot: true, accounting: watchAccounting(0, time.Now())},
	}
	for name, cfg := range oneShotSpent {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			jm.mu.Lock()
			jm.watches.Put(watchKey{Target: "*"}, cfg)
			jm.mu.Unlock()
			if jm.HasArmedWatch() {
				t.Fatalf("hasArmedWatch = true with a spent one-shot (%s), want false", name)
			}
		})
	}
}

func teardownFailureConfig(id, target, sendTo string) (watchKey, *watchConfig) {
	key := watchKey{VisibleSessionID: jobtest.OwnerSessionID, Target: target, SendTo: sendTo}
	cfg := &watchConfig{
		watchID:          id,
		sourcePublic:     "self",
		target:           target,
		send:             &watch.Send{To: sendTo},
		generation:       "gen-" + id,
		outputMatch:      "ready",
		createdAt:        agenttest.ClockStart(),
		pending:          make(map[jobstore.WatchSendKey]*jobstore.WatchSendState),
		settledUpdateSeq: make(map[jobstore.WatchSendKey]uint64),
	}
	return key, cfg
}

func addTeardownFailurePending(cfg *watchConfig, wsKey jobstore.WatchSendKey, seq uint64) {
	cfg.pending[wsKey] = &jobstore.WatchSendState{
		Key:        wsKey,
		DeliveryID: "delivery-" + cfg.watchID + string(rune('0'+seq)),
		UpdateSeq:  seq,
		CreatedAt:  agenttest.ClockStart(),
		UpdatedAt:  agenttest.ClockStart(),
	}
	cfg.pendingOrder = append(cfg.pendingOrder, wsKey)
}

func installTeardownFailureConfig(jm *Manager, key watchKey, cfg *watchConfig) {
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()
}

func watchLiveAndAcceptingDelivery(jm *Manager, key watchKey, cfg *watchConfig) (live, rejecting bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	current := jm.watches.Get(key)
	return current == cfg, cfg.rejectingDelivery
}

func failWatchClearedAppends(jm *Manager, fail error) (restore func()) {
	realAppend := jm.appendEvents
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchCleared, fail)
	return func() { jm.appendEvents = realAppend }
}

func TestClearWatchPersistFailureLeavesWatchLiveAndRetryable(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	key, cfg := teardownFailureConfig("watch-clear", "job_clear", "dlg_clear")
	installTeardownFailureConfig(jm, key, cfg)

	appendErr := errors.New("teardown persist failed")
	restore := failWatchClearedAppends(jm, appendErr)
	if _, err := jm.ClearWatchByID(cfg.watchID); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the persist failure", err)
	}
	if live, rejecting := watchLiveAndAcceptingDelivery(jm, key, cfg); !live || rejecting {
		t.Fatalf("after failed clear: live=%t rejecting=%t, want live and accepting delivery", live, rejecting)
	}

	restore()
	if _, err := jm.ClearWatchByID(cfg.watchID); err != nil {
		t.Fatalf("retry clear: %v", err)
	}
	if live, _ := watchLiveAndAcceptingDelivery(jm, key, cfg); live {
		t.Fatal("watch is still live after a successful retry")
	}
}

func TestAbandonRunningJobsPersistFailureLeavesWatchLive(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const jobID = "job_abandoned"
	key, cfg := teardownFailureConfig("watch-abandon", jobID, "dlg_abandon")
	first := jobstore.WatchSendKey{WatchID: cfg.watchID, WatchTarget: jobID}
	second := jobstore.WatchSendKey{WatchID: cfg.watchID, WatchTarget: jobID, ResolvedSendTo: "second"}
	addTeardownFailurePending(cfg, first, 1)
	addTeardownFailurePending(cfg, second, 2)
	installTeardownFailureConfig(jm, key, cfg)
	jm.mu.Lock()
	jm.runs.Put(job.NewRun(&jobstore.JobRecord{JobID: jobID}, nil, nil))
	jm.mu.Unlock()

	// The first dropped frame lands durably and the second does not: the batch
	// is partly applied.
	appended := 0
	jm.appendEvent = func(event jobstore.Event) error {
		appended++
		if appended > 1 {
			return errors.New("abandon persist failed")
		}
		return nil
	}
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	jm.AbandonRunningJobs()

	if live, rejecting := watchLiveAndAcceptingDelivery(jm, key, cfg); !live || rejecting {
		t.Fatalf("after failed abandon: live=%t rejecting=%t, want live and accepting delivery", live, rejecting)
	}
	jm.mu.Lock()
	_, appliedStillPending := cfg.pending[first]
	_, unappliedStillPending := cfg.pending[second]
	jm.mu.Unlock()
	if appliedStillPending {
		t.Fatal("the frame whose drop landed durably is still pending")
	}
	if !unappliedStillPending {
		t.Fatal("the frame whose drop did not land was removed")
	}
	if len(notified) != 1 {
		t.Fatalf("notifications = %d, want one cleanup-failure notice", len(notified))
	}
}

// --- moved from watch_status_projection_test.go ---

// TestWatchConditionSummaryAndListUnchanged proves the structured projection
// left job_list's model-facing output alone: watchConditionSummary still
// renders the exact same prose, and liveWatchSummaries still returns the same
// five fields with the same values.
func TestWatchConditionSummaryAndListUnchanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  *watchConfig
		want string
	}{
		{"output match with note", &watchConfig{outputMatch: "ready", note: "why I care"}, "output_match: ready; note: why I care"},
		{"one-shot timer", &watchConfig{timer: true, oneShot: true, timerSeconds: 600, progressIntervalMS: 600000}, "after_seconds: 600"},
		{"repeating timer", &watchConfig{timer: true, timerSeconds: 300, progressIntervalMS: 300000, note: "n"}, "repeat_seconds: 300; note: n"},
		{"progress interval", &watchConfig{progressIntervalMS: 300000}, "progress_interval_ms: 300000"},
		{"event watch", &watchConfig{events: []string{"assistant.tool"}}, "events: [assistant.tool]"},
		{"wildcard events", &watchConfig{wildcardEvents: true}, "events: [*]"},
	} {
		if got := watchConditionSummary(tc.cfg); got != tc.want {
			t.Errorf("watchConditionSummary(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}

	jm := newTestJM(t)
	res, err := jm.ConfigureWatch(watch.Request{
		Operation: "create", Source: "self", Target: watch.Caller,
		AfterSeconds: 600, Note: "wake me",
	})
	if err != nil {
		t.Fatalf("configure timer: %v", err)
	}
	live := jm.LiveWatchSummaries()
	wantEntry := watch.Summary{
		ID:         res.WatchID,
		Source:     "self",
		Condition:  "after_seconds: 600; note: wake me",
		Deliveries: 0,
		CreatedAt:  agenttest.ClockStart().UTC().Format(time.RFC3339Nano),
	}
	if len(live) != 1 || live[0] != wantEntry {
		t.Fatalf("liveWatchSummaries = %+v, want [%+v]", live, wantEntry)
	}
}

// TestLiveWatchSummariesProjectionMatchesPureFormatter pins job_list's
// model-facing projection the same way: liveWatchSummaries must equal
// watch.Summaries over the configs the locked walk selected, in (source, id)
// order, so moving the formatting out of the lock changed nothing observable.
func TestLiveWatchSummariesProjectionMatchesPureFormatter(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := jm.ConfigureWatch(watch.Request{
		Operation: "create", Source: "self", Target: watch.Caller,
		AfterSeconds: 600, Note: "wake me",
	}); err != nil {
		t.Fatalf("install timer watch: %v", err)
	}
	if _, err := jm.ConfigureWatch(watch.Request{
		Operation: "create", Target: rec.JobID, OutputMatch: "ready",
	}); err != nil {
		t.Fatalf("install output watch: %v", err)
	}

	want := watch.Summaries(jm.VisibleWatchConfigSnapshots(jm.SessionID()))
	got := jm.LiveWatchSummaries()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("liveWatchSummaries = %+v, want the pure formatter's %+v", got, want)
	}
	for i := 1; i < len(got); i++ {
		prev, cur := got[i-1], got[i]
		if prev.Source > cur.Source || (prev.Source == cur.Source && prev.ID >= cur.ID) {
			t.Fatalf("row %d is out of (source, id) order: (%q, %q) then (%q, %q) in\n%+v",
				i, prev.Source, prev.ID, cur.Source, cur.ID, got)
		}
	}
}

// TestCovFormatQuietDuration covers formatQuietDuration.
func TestCovFormatQuietDuration(t *testing.T) {
	t.Parallel()
	if got := formatQuietDuration(10 * time.Minute); got != "10m" {
		t.Fatalf("10m = %q", got)
	}
	if got := formatQuietDuration(10*time.Minute + 29*time.Second); got != "10m" {
		t.Fatalf("floored = %q", got)
	}
	if got := formatQuietDuration(63 * time.Minute); got != "1h3m" {
		t.Fatalf("1h3m = %q", got)
	}
	if got := formatQuietDuration(time.Hour); got != "1h" {
		t.Fatalf("1h = %q", got)
	}
	if got := formatQuietDuration(3*time.Hour + 5*time.Minute); got != "3h5m" {
		t.Fatalf("3h5m = %q", got)
	}
	if got := formatQuietDuration(2 * time.Hour); got != "2h" {
		t.Fatalf("2h = %q", got)
	}
	if got := formatQuietDuration(50 * time.Millisecond); got != "50ms" {
		t.Fatalf("50ms = %q", got)
	}
}

// TestCovWatchSendKeyMatchesWatchKey covers watchSendKeyMatchesWatchKey.
func TestCovWatchSendKeyMatchesWatchKey(t *testing.T) {
	t.Parallel()
	pending := jobstore.WatchSendKey{
		VisibleSessionID:        "sess1",
		WatchTarget:             "job_1",
		ResolvedSendTo:          "caller",
		ResolvedWatchedIdentity: "watched",
	}
	key := watchKey{
		VisibleSessionID: "sess1",
		Target:           "job_1",
		SendTo:           "caller",
	}

	// Exact match.
	if !watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("exact match should be true")
	}

	// Mismatched session.
	key.VisibleSessionID = "sess2"
	if watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("session mismatch should be false")
	}
	key.VisibleSessionID = "sess1"

	// Mismatched target.
	key.Target = "job_2"
	if watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("target mismatch should be false")
	}
	key.Target = "job_1"

	// Empty SendTo → matches.
	key.SendTo = ""
	if !watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("empty SendTo should match")
	}

	// runtimeMessageAliasWatched → matches via ResolvedWatchedIdentity.
	pending.ResolvedSendTo = pending.ResolvedWatchedIdentity
	key.SendTo = watch.Watched
	if !watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("watched alias should match")
	}

	// Mismatched SendTo.
	key.SendTo = "other"
	if watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("send mismatch should be false")
	}
}

// TestCovWatchConfigReceiverMatchesWatchKey covers watchConfigReceiverMatchesWatchKey.
func TestCovWatchConfigReceiverMatchesWatchKey(t *testing.T) {
	t.Parallel()
	// Nil → false.
	if watchConfigReceiverMatchesWatchKey(nil, watchKey{}) {
		t.Fatal("nil should be false")
	}

	// Empty key receiver → matches.
	cfg := &watchConfig{}
	if !watchConfigReceiverMatchesWatchKey(cfg, watchKey{}) {
		t.Fatal("empty key receiver should match")
	}

	// Matching receiver.
	cfg = &watchConfig{receiverSessionID: "sess1", receiverDelegateID: "dlg_1"}
	key := watchKey{ReceiverSessionID: "sess1", ReceiverDelegateID: "dlg_1"}
	if !watchConfigReceiverMatchesWatchKey(cfg, key) {
		t.Fatal("matching receiver should be true")
	}

	// Mismatched receiver.
	key.ReceiverSessionID = "sess2"
	if watchConfigReceiverMatchesWatchKey(cfg, key) {
		t.Fatal("mismatched receiver should be false")
	}
}

// TestCovAvailableEventKindNames covers availableEventKindNames.
func TestCovAvailableEventKindNames(t *testing.T) {
	t.Parallel()
	names := AvailableEventKindNames()
	want := []string{"assistant.tool", "communicate", "job.notification"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("event names = %v, want literal vocabulary %v", names, want)
	}
	// Verify it returns a copy.
	names[0] = "modified"
	names2 := AvailableEventKindNames()
	if names2[0] == "modified" {
		t.Fatal("availableEventKindNames should return a copy")
	}
}

// TestCovLimitWatchText covers delivery.LimitWatchText.
func TestCovLimitWatchText(t *testing.T) {
	t.Parallel()
	// No limit → unchanged.
	if got := delivery.LimitWatchText("hello", 0); got != "hello" {
		t.Fatalf("no limit = %q", got)
	}

	// Within limit → unchanged.
	if got := delivery.LimitWatchText("hello", 10); got != "hello" {
		t.Fatalf("within limit = %q", got)
	}

	// Exceeds limit → truncated with indicator.
	long := strings.Repeat("x", 100)
	got := delivery.LimitWatchText(long, 20)
	if got != "xxxxxxxx\n[truncated]" || len([]rune(got)) != 20 {
		t.Fatalf("20-rune truncation = %q (%d runes), want exact retained prefix and indicator", got, len([]rune(got)))
	}

	// Limit smaller than indicator → hard truncation.
	got = delivery.LimitWatchText(long, 3)
	if got != "xxx" || len([]rune(got)) != 3 {
		t.Fatalf("hard truncation = %q (%d runes), want xxx", got, len([]rune(got)))
	}

	// Multibyte input retains whole runes before the same indicator.
	got = delivery.LimitWatchText("αβγδεζηθικλμνξοπρστυφχψω", 15)
	if got != "αβγ\n[truncated]" || len([]rune(got)) != 15 {
		t.Fatalf("multibyte truncation = %q (%d runes)", got, len([]rune(got)))
	}
}

// TestCovCurrentCausalProvenance covers currentCausalProvenance.
func TestCovCurrentCausalProvenance(t *testing.T) {
	t.Parallel()
	// Nil manager.
	var jm *Manager
	if got := jm.currentCausalProvenance(); got != nil {
		t.Fatal("nil manager should return nil")
	}

	// Manager with nil provenance source.
	jm = &Manager{}
	if got := jm.currentCausalProvenance(); got != nil {
		t.Fatal("nil provenance source should return nil")
	}

	source := &provenance.Causal{
		WatchKeys:      []provenance.WatchKey{{WatchID: "watch_1", WatchGeneration: "gen_1"}},
		Chain:          []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_1"}},
		ChainTruncated: true,
	}
	jm.currentProvenance = func() *provenance.Causal { return source }
	got := jm.currentCausalProvenance()
	if !reflect.DeepEqual(got, source) || got == source {
		t.Fatalf("provenance snapshot = %#v, want independent %#v", got, source)
	}
	got.WatchKeys[0].WatchID = "changed"
	got.Chain[0].DeliveryID = "changed"
	if source.WatchKeys[0].WatchID != "watch_1" || source.Chain[0].DeliveryID != "delivery_1" {
		t.Fatalf("mutating snapshot changed source: %#v", source)
	}
}

// The manager owns one live watch, one detached watch and one history row.
// The receiver's watch must stay out of the manager's own projection.
func seedWatchProjectionState(jm *Manager) {
	live := &watchConfig{
		watchID: "watch-one", sourcePublic: "self", target: "job_one",
		createdAt: agenttest.ClockStart(), accounting: fullWatchTimeline(),
	}
	detached := &watchConfig{
		watchID: "watch-two", sourcePublic: "self", target: "job_two",
		createdAt: agenttest.ClockStart(), accounting: watchAccounting(1, agenttest.ClockStart()),
	}
	jm.mu.Lock()
	jm.watches.Put(watchKey{Target: "job_one"}, live)
	jm.watches.Put(watchKey{Target: "job_recv", ReceiverSessionID: "RS", ReceiverDelegateID: "RD"}, &watchConfig{
		watchID: "watch-recv", sourcePublic: "self", target: "job_recv",
		receiverSessionID: "RS", receiverDelegateID: "RD", createdAt: agenttest.ClockStart(),
	})
	jm.watches.MarkDetached(detached)
	// A live watch takes precedence over a detached copy with the same ID.
	jm.watches.MarkDetached(&watchConfig{watchID: live.watchID})
	jm.watchHistory = append(jm.watchHistory, watchHistoryEntry{
		id: "watch-old", source: "self", target: "self",
		condition: "after_seconds: 600", deliveries: 1,
		endReason: "fired", endedAt: agenttest.ClockStart(),
	})
	jm.mu.Unlock()
}

// Visibility runs under jm.mu. The caller gets the lock back and a timeline
// that remains intact after an at-cap delivery shifts the live ring.
func TestWatchInspectSnapshotsCollectUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)

	visible := watch.VisibleTo(jm.SessionID())
	pending, history := jm.watchInspectSnapshots(func(receiver watch.Receiver) bool {
		if jm.mu.TryLock() {
			jm.mu.Unlock()
			t.Fatal("visibility ran outside the manager lock")
		}
		return visible(receiver)
	})
	if len(pending) != 2 {
		t.Fatalf("watchInspectSnapshots returned %d configs, want the 1 live + 1 detached", len(pending))
	}
	if len(history) != 1 || history[0].ID != "watch-old" {
		t.Fatalf("watchInspectSnapshots returned history %+v, want the 1 visible entry", history)
	}
	if !jm.mu.TryLock() {
		t.Fatal("watchInspectSnapshots returned with jm.mu still held: the formatting that follows would run under the lock")
	}
	jm.mu.Unlock()

	for i := range pending {
		if pending[i].ID == "watch-one" {
			checkFrozenWatchTimeline(t, jm, &pending[i])
			return
		}
	}
	t.Fatal("list omitted the live watch")
}

// TestWatchInspectSnapshotsPreserveRowsAndOrder pins that the collector plus the
// pure formatter reproduce exactly what watchListToolResult returns: the same
// rows in the same (source, id) order, over the same three sources. The
// receiver list returns only the rows keyed to its receiver.
func TestWatchInspectSnapshotsPreserveRowsAndOrder(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)

	sessionPending, sessionHistory := jm.watchInspectSnapshots(watch.VisibleTo(jm.SessionID()))
	wantSession := watch.List(sessionPending, sessionHistory)
	if got := jm.WatchListToolResult(); !reflect.DeepEqual(got, wantSession) {
		t.Fatalf("watchListToolResult = %+v, want the pure formatter's %+v", got, wantSession)
	}
	// The receiver row is invisible to the session listing but visible to the
	// receiver listing; the receiver list also carries no history entry.
	if wantSession.Count != 2 || len(wantSession.RecentWatches) != 1 {
		t.Fatalf("session list = %+v, want 2 watches (1 live + 1 detached) and 1 recent", wantSession)
	}

	got := jm.WatchListToolResultForReceiverShapes("RS", "RD")
	if got.Count != 1 || len(got.Watches) != 1 || got.Watches[0].WatchID != "watch-recv" || len(got.RecentWatches) != 0 {
		t.Fatalf("receiver list = %+v, want just the receiver-matching live watch", got)
	}
}

// TestFindWatchInspectSnapshotCollectsUnderTheLock pins the inspect path's
// seam. The finder copies the matched config under jm.mu and returns with the
// lock free; the copy, not the live config, is what the caller formats.
func TestFindWatchInspectSnapshotCollectsUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)
	jm.mu.Lock()
	jm.watchHistory = append(jm.watchHistory,
		watchHistoryEntry{id: "watch-two", endReason: "cleared"},
		watchHistoryEntry{id: "watch-old", deliveries: 3},
		watchHistoryEntry{id: "watch-old", receiverSessionID: "somebody_else", deliveries: 4},
	)
	jm.mu.Unlock()

	visible := watch.VisibleTo(jm.SessionID())
	match, ok := jm.findWatchInspectSnapshot("watch-one", visible)
	if !ok || match.History != nil || match.Detached {
		t.Fatalf("findWatchInspectSnapshot = %+v, %t, want the live watch-one config", match, ok)
	}
	if !jm.mu.TryLock() {
		t.Fatal("findWatchInspectSnapshot returned with jm.mu still held")
	}
	jm.mu.Unlock()

	got := match.Inspect()
	if !got.Watching || got.WatchID != "watch-one" || got.Deliveries != watchDeliveryTimeCap {
		t.Fatalf("formatted match = %+v, want the live watch-one row", got)
	}
	if want := jm.InspectWatchByID("watch-one"); !reflect.DeepEqual(got, want) {
		t.Fatalf("finder+format = %+v, want inspectWatchByID's %+v", got, want)
	}
	checkFrozenWatchTimeline(t, jm, &match.Snapshot)

	// The detached and history legs resolve through the same finder, and a
	// missing id reports no match.
	if detached, ok := jm.findWatchInspectSnapshot("watch-two", visible); !ok || !detached.Detached {
		t.Fatalf("detached finder = %+v, %t, want the terminalFlush watch", detached, ok)
	}
	if historical, ok := jm.findWatchInspectSnapshot("watch-old", visible); !ok || historical.History == nil || historical.Inspect().Deliveries != 3 {
		t.Fatalf("history finder = %+v, %t, want the newest visible ring entry", historical, ok)
	}
	if _, ok := jm.findWatchInspectSnapshot("nope", visible); ok {
		t.Fatal("finder reported a match for a missing id")
	}
}

// TestWatchConfigSnapshotsWhereCollectsUnderTheLock pins the receiver-summary
// collector: it selects by the supplied predicate, returns private copies, and
// leaves jm.mu free. liveWatchSummariesForReceiver now formats those copies with
// the same pure formatter liveWatchSummaries uses.
func TestWatchConfigSnapshotsWhereCollectsUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)

	cfgs := jm.watchConfigSnapshotsWhere(watch.NewReceiver("RS", "RD").Matches)
	if len(cfgs) != 1 || cfgs[0].ID != "watch-recv" {
		t.Fatalf("watchConfigSnapshotsWhere = %+v, want just the receiver-matching config", cfgs)
	}
	if !jm.mu.TryLock() {
		t.Fatal("watchConfigSnapshotsWhere returned with jm.mu still held")
	}
	jm.mu.Unlock()

	got := watch.Summaries(cfgs)
	want := jm.LiveWatchSummariesForReceiver("RS", "RD")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("watch.Summaries(snapshots) = %+v, want liveWatchSummariesForReceiver's %+v", got, want)
	}
}

// TestVisibleWatchHistorySnapshotsCollectsUnderTheLock pins the history ring's
// collector: latest first, only the entries visible to the session, private
// values, and jm.mu free on return.
func TestVisibleWatchHistorySnapshotsCollectsUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)
	jm.mu.Lock()
	jm.watchHistory = append(jm.watchHistory, watchHistoryEntry{
		id: "watch-hidden", source: "self", target: "job_hidden",
		receiverSessionID: "somebody_else", endReason: "cleared", endedAt: agenttest.ClockStart(),
	})
	jm.mu.Unlock()

	got := jm.visibleWatchHistorySnapshots(jm.SessionID())
	if len(got) != 1 || got[0].ID != "watch-old" {
		t.Fatalf("visibleWatchHistorySnapshots = %+v, want only the session-visible entry", got)
	}
	if !jm.mu.TryLock() {
		t.Fatal("visibleWatchHistorySnapshots returned with jm.mu still held")
	}
	jm.mu.Unlock()

	want := watch.RecentSummaries(got)
	if live := jm.RecentWatchSummaries(); !reflect.DeepEqual(live, want) {
		t.Fatalf("recentWatchSummaries = %+v, want the pure formatter's %+v", live, want)
	}
}

// TestActivityObservationsCollectUnderTheLock pins the manager-owned reads
// activity queries use for a row, a summary count, a released receiver set and
// one running job: each copies under jm.mu and returns with the lock free.
func TestActivityObservationsCollectUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)
	assertUnlocked := func(method string) {
		t.Helper()
		if !jm.mu.TryLock() {
			t.Fatalf("%s returned with jm.mu held", method)
		}
		jm.mu.Unlock()
	}

	live, history := jm.ObserveWatchByID("watch-one")
	assertUnlocked("observeWatchByID")
	if live == nil || live.ID != "watch-one" || history != nil {
		t.Fatalf("observeWatchByID(watch-one) = %+v, %+v, want only the live snapshot", live, history)
	}
	checkFrozenWatchTimeline(t, jm, live)
	live, history = jm.ObserveWatchByID("watch-old")
	assertUnlocked("observeWatchByID(watch-old)")
	if live != nil || history == nil || history.ID != "watch-old" || history.Deliveries != 1 ||
		history.EndReason != "fired" || !history.EndedAt.Equal(agenttest.ClockStart()) {
		t.Fatalf("observeWatchByID(watch-old) = %+v, %+v, want only the ended timer", live, history)
	}
	if missing, absent := jm.ObserveWatchByID("missing"); missing != nil || absent != nil {
		t.Fatalf("observeWatchByID(missing) = %+v, %+v, want no observation", missing, absent)
	}
	assertUnlocked("observeWatchByID(missing)")

	for _, tc := range []struct {
		id        string
		proven    bool
		completed bool
	}{
		{id: "watch-one", proven: true},
		{id: "watch-old", proven: true, completed: true},
		{id: "missing"},
	} {
		proven, completed := jm.ObserveWatchCount(tc.id)
		if proven != tc.proven || completed != tc.completed {
			t.Fatalf("observeWatchCount(%q) = %t, %t, want %t, %t", tc.id, proven, completed, tc.proven, tc.completed)
		}
		assertUnlocked("observeWatchCount")
	}

	receivers := jm.ClaimReleasedWatchReceivers()
	assertUnlocked("claimReleasedWatchReceivers")
	if len(receivers) != 2 {
		t.Fatalf("claimReleasedWatchReceivers = %v, want the manager and receiver sessions", receivers)
	}
	for _, receiver := range []string{jm.SessionID(), "RS"} {
		if _, ok := receivers[receiver]; !ok {
			t.Fatalf("claimReleasedWatchReceivers = %v, missing %q", receivers, receiver)
		}
	}
	if again := jm.ClaimReleasedWatchReceivers(); !reflect.DeepEqual(again, receivers) {
		t.Fatalf("second claimReleasedWatchReceivers = %v, want %v", again, receivers)
	}
	assertUnlocked("claimReleasedWatchReceivers(second)")

	nonDurable := &jobstore.JobRecord{JobID: "job_pending", Status: jobstore.StatusRunning, Command: "pending"}
	durable := &jobstore.JobRecord{JobID: "job_live", Status: jobstore.StatusRunning, Command: "live"}
	out, err := jobstore.OpenOutputNoSync(filepath.Join(t.TempDir(), "job_live.log"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := out.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := out.Append([]byte("held\n")); err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	jm.runs.Put(&job.Run{Rec: nonDurable})
	jm.runs.Put(&job.Run{Rec: durable, Output: out, DurableStarted: true})
	jm.mu.Unlock()

	row, ok := jm.ObserveRunningJob("job_live", "local:holder")
	assertUnlocked("observeRunningJob")
	if !ok || row.Command != "live" || row.OwnerRef != "local:holder" || !row.HasOutput || row.OutputBytes != 5 {
		t.Fatalf("observeRunningJob(job_live) = %+v, %t, want holder's live row and 5 output bytes", row, ok)
	}
	durable.Command = "mutated"
	if row.Command != "live" {
		t.Fatal("the activity row changed with the live record")
	}
	if _, ok := jm.ObserveRunningJob("job_pending", "local:holder"); ok {
		t.Fatal("observeRunningJob observed a run before its durable start")
	}
	assertUnlocked("observeRunningJob(job_pending)")
	if _, ok := jm.ObserveRunningJob("missing", "local:holder"); ok {
		t.Fatal("observeRunningJob observed a missing job")
	}
	assertUnlocked("observeRunningJob(missing)")
}

// coalesceHarness arms a concrete-job progress watch on a parked fake clock.
type coalesceHarness struct {
	jm       *Manager
	key      watchKey
	cfg      *watchConfig
	jobID    string
	output   *jobstore.OutputStore
	notified []delivery.JobNotification
	start    time.Time
}

func newCoalesceHarness(t *testing.T) *coalesceHarness {
	t.Helper()
	jm := newTestJM(t)
	cleanupJobManager(t, jm)
	h := &coalesceHarness{jm: jm, start: time.Unix(1_700_000_000, 0).UTC()}
	// The fake clock leaves the watch's background progress timer parked; every
	// tick below does exactly the work that goroutine would do.
	jm.clock = agenttest.NewFakeClockAt(h.start)
	freezeClockAt(jm, h.start)
	jm.enqueue = func(n delivery.JobNotification) { h.notified = append(h.notified, n) }

	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	h.jobID = rec.JobID
	run, _, _ := jm.RecordForRead(rec.JobID)
	h.output = run.Output

	res, err := jm.ConfigureWatch(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	jm.mu.Lock()
	key, cfg, ok := jm.watchConfigByIDLocked(res.WatchID)
	jm.mu.Unlock()
	if !ok {
		t.Fatalf("watch %s is not installed", res.WatchID)
	}
	h.key, h.cfg = key, cfg
	return h
}

// cleanupJobManager tears a test job manager down in the order the package
// relies on: abandon the running jobs (closing their output files and their done
// channels, which retires any progress ticker still parked on a frozen clock)
// before closing the manager and its store. Tests that leave a job running
// without this leak file descriptors and parked goroutines into the rest of the
// test binary.
func cleanupJobManager(t *testing.T, jm *Manager) {
	t.Helper()
	t.Cleanup(func() {
		jm.AbandonRunningJobs()
		_ = jm.Close()
	})
}

// tick fires one progress tick at start+seconds and reports whether the ticker
// is still armed.
func (h *coalesceHarness) tick(t *testing.T, seconds int) bool {
	t.Helper()
	freezeClockAt(h.jm, h.start.Add(time.Duration(seconds)*time.Second))
	return h.jm.fireProgressTick(h.key, h.cfg)
}

// produce appends output to the watched job, the growth a tick looks for.
func (h *coalesceHarness) produce(t *testing.T, text string) {
	t.Helper()
	if _, err := h.jm.AppendJobOutput(h.jobID, h.output, []byte(text)); err != nil {
		t.Fatalf("append output: %v", err)
	}
}

func (h *coalesceHarness) nextFire() (time.Time, bool) {
	h.jm.mu.Lock()
	defer h.jm.mu.Unlock()
	interval := time.Duration(h.cfg.progressIntervalMS) * time.Millisecond
	return h.cfg.clock.NextFire(h.cfg.createdAt, interval, h.cfg.oneShot, h.cfg.accounting.HasDeliveryTime())
}

// The central claim: with no new output, the second and third ticks deliver
// nothing while the first still delivers. The watch stays armed throughout and
// its cadence keeps advancing, so it is coalescing, not going inert.
func TestProgressTickCoalescesTicksWithNoNewOutput(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	// First value: the very first tick delivers even though the job has
	// produced nothing. The model must see the output's content at least once.
	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch, want it armed")
	}
	if len(h.notified) != 1 || h.deliveries() != 1 {
		t.Fatalf("first tick: notifications=%d deliveries=%d, want one of each",
			len(h.notified), h.deliveries())
	}

	// Two empty ticks. Each still fires and still keeps the ticker armed.
	for _, second := range []int{2, 3} {
		if !h.tick(t, second) {
			t.Fatalf("tick at +%ds retired the watch, want it armed and coalesced", second)
		}
		if got := h.deliveries(); got != 1 {
			t.Fatalf("after the tick at +%ds: deliveries=%d, want 1 (an empty tick must not deliver)", second, got)
		}
		if got := len(h.notified); got != 1 {
			t.Fatalf("after the tick at +%ds: notifications=%d, want 1 (an empty tick must not wake the model)", second, got)
		}
	}

	// Liveness: the watch is still registered ...
	if !h.installed() {
		t.Fatal("a coalesced tick cleared its watch, want it still armed")
	}
	// ... and the coalesced tick is recorded as a fire on the cadence it kept.
	want := h.start.Add(3*time.Second + time.Duration(watch.MinProgressIntervalMS)*time.Millisecond)
	if got, ok := h.nextFire(); !ok || !got.Equal(want) {
		t.Fatalf("next clock fire = %v, %t; want %v after the coalesced tick", got, ok, want)
	}
}

// The boundary in the other direction: the tick immediately after new output
// delivers, and the next empty tick after that coalesces again because the
// delivered tick moved the baseline.
func TestProgressTickDeliversAfterNewOutput(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch")
	}
	if !h.tick(t, 2) {
		t.Fatal("an empty tick retired the watch")
	}
	if got := h.deliveries(); got != 1 {
		t.Fatalf("deliveries before any output = %d, want 1", got)
	}

	h.produce(t, "still booting\n")
	if !h.tick(t, 3) {
		t.Fatal("the tick after new output retired the watch")
	}
	if got := h.deliveries(); got != 2 {
		t.Fatalf("deliveries after new output = %d, want 2: the tick carried new bytes", got)
	}

	// The delivering tick is the new baseline, so a quiet tick coalesces again.
	if !h.tick(t, 4) {
		t.Fatal("the quiet tick after a delivering tick retired the watch")
	}
	if got := h.deliveries(); got != 2 {
		t.Fatalf("deliveries after the following empty tick = %d, want 2", got)
	}
}

// A target that is stopping is a state transition, never a quiet interval. The
// tick that observes it delivers even though the job wrote nothing.
func TestProgressTickNeverCoalescesAStoppingTarget(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch")
	}
	if !h.tick(t, 2) {
		t.Fatal("an empty tick retired the watch")
	}
	if got := h.deliveries(); got != 1 {
		t.Fatalf("deliveries before the stop = %d, want 1", got)
	}

	if _, err := h.jm.Stop(h.jobID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !h.tick(t, 3) {
		t.Fatal("the tick on a stopping target retired the watch")
	}
	if got := h.deliveries(); got != 2 {
		t.Fatalf("deliveries after the stop = %d, want 2: a stopping target is a state change, not an empty tick", got)
	}
}

// A send-routed progress watch coalesces on the same rule: a quiet tick records
// no send delivery, so the rail has nothing new to hand the observer.
func TestProgressTickSendRailCoalescesWithNoNewOutput(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cleanupJobManager(t, jm)
	start := time.Unix(1_700_000_000, 0).UTC()
	jm.clock = agenttest.NewFakeClockAt(start)
	freezeClockAt(jm, start)

	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	installWatchBelowValidation(t, jm, watch.Request{
		Target:             rec.JobID,
		ProgressIntervalMS: watch.MinProgressIntervalMS,
		Send:               &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID, SendTo: "dlg_obs"}

	// A non-same-watch provenance so the tick is not suppressed on the send path.
	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	run.Rec.Provenance = provenance.Clone(nil)
	jm.mu.Unlock()

	tick := func(seconds int) bool {
		freezeClockAt(jm, start.Add(time.Duration(seconds)*time.Second))
		return jm.fireProgressTick(key, cfg)
	}
	if !tick(1) {
		t.Fatal("the first send tick retired the watch")
	}
	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("pending sends after the first tick = %d, want 1", len(pending))
	}
	// The frame's update sequence, not the pending count, is what proves a quiet
	// tick recorded nothing: a redundant tick would REPLACE the frame under the
	// same key, so a count of one survives a tick that rebuilds it. The sequence
	// only advances when a new frame is minted (watchSendSnapshot), so holding it
	// fixed across the empty ticks pins that no frame was minted at all.
	var firstSeq uint64
	for _, frame := range pending {
		firstSeq = frame.UpdateSeq
	}
	if firstSeq == 0 {
		t.Fatal("the first tick minted no update sequence, want a first frame")
	}
	for _, second := range []int{2, 3} {
		if !tick(second) {
			t.Fatalf("the send tick at +%ds retired the watch", second)
		}
		pending := loadWatchSendRecord(t, jm).Pending
		if len(pending) != 1 {
			t.Fatalf("pending sends after the empty tick at +%ds = %d, want 1", second, len(pending))
		}
		for _, frame := range pending {
			if frame.UpdateSeq != firstSeq {
				t.Fatalf("the empty tick at +%ds rewrote the pending frame: update sequence %d, want the first frame's %d",
					second, frame.UpdateSeq, firstSeq)
			}
		}
	}
}

// A coalesced tick must not swallow the job's terminal transition: the watch is
// swept when the job finishes, and the model still hears that the job ended.
func TestCoalescedProgressTickStillEndsWithTheJob(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch")
	}
	if !h.tick(t, 2) {
		t.Fatal("an empty tick retired the watch")
	}
	before := len(h.notified)

	code := 0
	if err := h.jm.Finalize(h.jobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if h.installed() {
		t.Fatal("the watch survived its target going terminal")
	}
	if len(h.notified) != before+1 {
		t.Fatalf("notifications after finalize = %d, want %d: the terminal transition must reach the model",
			len(h.notified), before+1)
	}
	if last := h.notified[len(h.notified)-1]; last.Kind == delivery.JobNotificationKindWatch {
		t.Fatalf("last notification = %+v, want the job terminal notification, not a watch tick", last)
	}
}

// TestW2Conc_FireProgressTickClosingBails pins the closing guard: a progress
// tick that fires while the manager is closing does nothing and reports false.
func TestW2Conc_FireProgressTickClosingBails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.Now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.closing = true
	jm.mu.Unlock()

	if jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned true while closing, want false")
	}
}

// A watch cleared while its ticks are firing stays cleared, and a tick that
// arrives afterwards does nothing.
func TestW2Conc_FireProgressTickClearRace(t *testing.T) {
	t.Parallel()
	for range 50 {
		jm := newTestJM(t)
		res, err := jm.ConfigureWatch(watch.Request{
			Operation:     "create",
			Source:        "self",
			Target:        "self",
			RepeatSeconds: 60,
		})
		if err != nil {
			t.Fatalf("configureWatch: %v", err)
		}
		cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.SessionID(), Target: "self", Slot: res.WatchID})
		key := watchKey{VisibleSessionID: jm.SessionID(), Target: "self", Slot: res.WatchID}

		ticking, done, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			jm.fireProgressTick(key, cfg)
			close(ticking)
			for {
				select {
				case <-done:
					return
				default:
					jm.fireProgressTick(key, cfg)
				}
			}
		}()
		<-ticking
		if _, err := jm.ClearWatchByID(res.WatchID); err != nil {
			t.Fatalf("clearWatchByID: %v", err)
		}
		close(done)
		<-stopped
		if jm.fireProgressTick(key, cfg) {
			t.Fatal("a tick fired for a cleared watch")
		}
		if managerWatchActive(jm, res.WatchID) {
			t.Fatal("a racing tick reinstalled the cleared watch")
		}
	}
}

// TestW2Conc_FireProgressTickStaleConfigBails pins the config-mismatch guard: a
// tick whose config no longer occupies its key (cleared/replaced) bails false.
func TestW2Conc_FireProgressTickStaleConfigBails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.Now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	// Never installed into jm.watches, so jm.watches[key] != cfg.
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID}
	if jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned true for a config absent from its key, want false")
	}
}

// TestW2Conc_FireProgressTickJobTargetGoneBails pins the dead-target guard: a
// job-targeted tick whose job is no longer running bails false.
func TestW2Conc_FireProgressTickJobTargetGoneBails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, err := newWatchConfig(watch.Request{Target: "job_gone", ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.Now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: "job_gone"}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()

	if jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned true for a non-running job target, want false")
	}
}

// TestW2Conc_FireProgressTickCountsDeliveryAndStaysInstalled pins the
// periodic-tick accounting arm: a notification tick counts its delivery and
// leaves the watch installed. A periodic tick (job progress or a timer) is a
// clock, not a condition, so it never ends the watch.
func TestW2Conc_FireProgressTickCountsDeliveryAndStaysInstalled(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.Now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()

	if !jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned false for a live watch, want true")
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1", cfg.accounting.Deliveries())
	}
	if len(notified) != 1 {
		t.Fatalf("notifications = %+v, want the one progress tick", notified)
	}
	if !managerWatchActive(jm, cfg.watchID) {
		t.Fatal("a periodic tick cleared the watch")
	}
}

// TestW2Conc_FireProgressTickSendPathSnapshots pins the send (watch_send) arm:
// a tick on a send-configured watch (not suppressed) snapshots a delivery and
// records it as pending rather than enqueuing a notification.
func TestW2Conc_FireProgressTickSendPathSnapshots(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	installWatchBelowValidation(t, jm, watch.Request{
		Target:             rec.JobID,
		ProgressIntervalMS: watch.MinProgressIntervalMS,
		Send:               &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: rec.JobID, SendTo: "dlg_obs"}

	// A non-same-watch provenance so the tick is not suppressed and takes the
	// send path.
	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	run.Rec.Provenance = provenance.Clone(nil)
	jm.mu.Unlock()

	if !jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned false for a live send watch, want true")
	}
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("send-path tick pending = %+v, want one recorded delivery", pending)
	}
}

func installedSendWatch(t *testing.T, jm *Manager, target, sendTo string) (*watchConfig, watchKey) {
	t.Helper()
	cfg, err := newWatchConfig(watch.Request{Target: target, Send: &watch.Send{To: sendTo}}, jm.Now(), "")
	if err != nil {
		t.Fatalf("new watch config: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.SessionID(), Target: cfg.target, SendTo: sendTo}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()
	return cfg, key
}

func storedWatchSendEvents(t *testing.T, jm *Manager, kind jobstore.EventKind) []jobstore.Event {
	t.Helper()
	all, err := jm.Store().LoadEvents()
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	var matched []jobstore.Event
	for _, event := range all {
		if event.Kind == kind {
			matched = append(matched, event)
		}
	}
	return matched
}

func seedLiveWatches(t *testing.T, jm *Manager, count int) {
	t.Helper()
	type seeded struct {
		key watchKey
		cfg *watchConfig
	}
	rows := make([]seeded, 0, count)
	for i := range count {
		target := fmt.Sprintf("job_live_cap_seed_%02d", i)
		cfg, err := newWatchConfig(watch.Request{Target: target, Events: []string{"assistant.tool"}}, agenttest.ClockStart(), "")
		if err != nil {
			t.Fatalf("seed watch %d: %v", i, err)
		}
		rows = append(rows, seeded{key: watchKey{VisibleSessionID: jm.SessionID(), Target: target}, cfg: cfg})
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, row := range rows {
		jm.watches.Put(row.key, row.cfg)
	}
}

func liveWatchCount(jm *Manager) int {
	return jm.WatchCount()
}

func callerEventWatch() watch.Request {
	return watch.Request{Source: "self", Target: watch.Caller, Events: []string{"assistant.tool"}}
}

func (h *coalesceHarness) deliveries() int {
	h.jm.mu.Lock()
	defer h.jm.mu.Unlock()
	return h.cfg.accounting.Deliveries()
}

func (h *coalesceHarness) installed() bool {
	h.jm.mu.Lock()
	defer h.jm.mu.Unlock()
	live := h.jm.watches.Get(h.key)
	return live == h.cfg
}

// TestWatchProjectionCollectsUnderTheLockAndFormatsWithoutIt pins the seam the
// fix turns on without timing anything. After the collector returns, jm.mu is
// free -- a non-blocking TryLock proves it, and formatting that ran under the
// lock could not leave it free -- and the configs it hands back are private
// copies, not the live configs whose delivery ring the delivery path rewrites in
// place under jm.mu. Formatting therefore runs outside the lock on state the
// delivery path cannot be mutating concurrently.
func TestWatchProjectionCollectsUnderTheLockAndFormatsWithoutIt(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.mu.Lock()
	jm.watches.Put(watchKey{Target: "job_one"}, &watchConfig{
		watchID: "watch-one", sourcePublic: "self", target: "job_one",
		createdAt: agenttest.ClockStart(), accounting: fullWatchTimeline(),
	})
	jm.mu.Unlock()

	cfgs := jm.VisibleWatchConfigSnapshots(jm.SessionID())
	if len(cfgs) != 1 {
		t.Fatalf("collector returned %d configs, want the one installed", len(cfgs))
	}
	if !jm.mu.TryLock() {
		t.Fatal("visibleWatchConfigSnapshots returned with jm.mu still held: the formatting that follows would run under the lock")
	}
	jm.mu.Unlock()

	pending := jm.WatchStatusSnapshots()
	if len(pending) != 1 || pending[0].Row != jm.SessionID() {
		t.Fatalf("watchStatusSnapshots = %+v, want the one live watch on the manager's row", pending)
	}
	if !jm.mu.TryLock() {
		t.Fatal("watchStatusSnapshots returned with jm.mu still held: the formatting that follows would run under the lock")
	}
	jm.mu.Unlock()

	checkFrozenWatchTimeline(t, jm, &cfgs[0])
	times := pending[0].Cfg.Accounting.DeliveryTimes()
	if pending[0].Cfg.Accounting.Deliveries() != watchDeliveryTimeCap || len(times) != watchDeliveryTimeCap || times[0] != agenttest.ClockStart().Format(time.RFC3339Nano) {
		t.Fatalf("watchStatusSnapshots copy = deliveries %d, timeline %v, want the detached %d-entry cap",
			pending[0].Cfg.Accounting.Deliveries(), times, watchDeliveryTimeCap)
	}
}

func TestJobManagerWakeAndHasPendingWatchSends(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	woke := 0
	jm.wake = func() { woke++ }
	if jm.HasPendingWatchSends() {
		t.Fatal("fresh manager has pending watch sends")
	}
	jm.Kick()
	if woke != 1 {
		t.Fatalf("wake count = %d, want 1", woke)
	}
	jm.wake = nil
	jm.Kick()
	installCallerSendWatchWithPending(t, jm)
	if !jm.HasPendingWatchSends() {
		t.Fatal("pending entry is not visible")
	}
}
