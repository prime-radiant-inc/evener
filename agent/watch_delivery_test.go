package agent

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// installCallerCommunicateWatch arms a caller-send communicate watch on a fresh
// session. Frames carry the Communicate message, so a test tells fires apart by
// the sentinel it sends.
func installCallerCommunicateWatch(t *testing.T) (*Session, *jobManager, string) {
	t.Helper()
	s := newTestSession(t)
	jm := s.jobManager
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	key := watchKey{VisibleSessionID: jm.sessionID, Target: watch.Caller, SendTo: watch.Caller}
	var watchID string
	matches := 0
	for _, row := range jm.watchStatusSnapshots() {
		if row.cfg.Target == key.Target && row.cfg.SendTo == key.SendTo {
			watchID = row.cfg.ID
			matches++
		}
	}
	if matches != 1 {
		watchID = ""
	}
	return s, jm, watchID
}

func fireCommunicate(jm *jobManager, msg string) {
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: msg})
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

// A watch has no lifetime delivery cap: it keeps delivering, and stays armed,
// well past the 50 condition fires that used to end it.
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
	if jm.hasPendingWatchSends() {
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
	if !jm.hasPendingWatchSends() {
		t.Fatal("a failed settle leaves the frame pending")
	}
	drainAndAccept(t, s) // the rail retries
	drainAndAccept(t, s)

	if got := len(watchFrameTurns(s, sentinel)); got != 1 {
		t.Fatalf("frame delivered to the transcript %d times, want exactly once", got)
	}
	if jm.hasPendingWatchSends() {
		t.Fatal("the retry must settle the frame it already delivered")
	}
}

// A no-send self watch on communicate can feed itself: each notification turn
// that replies through communicate stamps the notification's lineage on that
// event (acceptNotificationInput adopts it), which fires the watch again. The
// runaway guard stops that chain at runawaySelfInfluenceDepth fires and keeps
// the watch armed: a communicate from outside the chain still fires it.
func TestNoSendSelfWatchLoopStopsAtTheRunawayDepth(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var queued []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { queued = append(queued, n) }
	installWatchBelowValidation(t, jm, watch.Request{Target: watch.Caller, Events: []string{"communicate"}})
	communicate := func(p *provenance.Causal) {
		jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate, SessionID: jm.sessionID, Data: events.CommunicateData{Message: "reply"}, Provenance: p})
	}
	deliveries := func() int {
		rows := jm.watchStatusSnapshots()
		if len(rows) == 0 {
			t.Fatal("the watch is no longer armed")
		}
		return rows[0].cfg.Accounting.Deliveries()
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
	if jm.hasPendingWatchSends() {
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
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) == 0 {
		t.Fatal("setup: no pending frame")
	}
	first := pending[0].state.DeliveryID
	if first == "" {
		t.Fatal("setup: no pending frame")
	}
	if !jm.watchSendTranscribed(first) {
		t.Fatalf("setup: frame %s is not marked transcribed", first)
	}
	// A later fire replaces the transcribed frame before its settle succeeded.
	fireCommunicate(jm, "second")
	for range transcribedWatchSendSettleRetries + 2 {
		drainAndAccept(t, s)
	}
	stranded := jm.watchSendTranscribed(first)
	delivered := jm.watchSendDelivered(first)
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

// noSendCommunicateWatch arms a no-send caller watch on communicate and
// returns its config and the notifications it queues, in order.
func noSendCommunicateWatch(t *testing.T, jm *jobManager) (*watchConfig, *[]delivery.JobNotification) {
	t.Helper()
	queued := &[]delivery.JobNotification{}
	jm.enqueue = func(n delivery.JobNotification) { *queued = append(*queued, n) }
	installWatchBelowValidation(t, jm, watch.Request{Target: watch.Caller, Events: []string{"communicate"}})
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for cfg := range jm.watches.Values() {
		return cfg, queued
	}
	t.Fatal("watch not installed")
	return nil, nil
}

func communicateWith(jm *jobManager, p *provenance.Causal) {
	jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate, SessionID: jm.sessionID, Data: events.CommunicateData{Message: "reply"}, Provenance: p})
}

func watchDeliveries(jm *jobManager, cfg *watchConfig) int {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return cfg.accounting.Deliveries()
}

// The runaway notice is not a fire of the watch: it adds nothing to the
// lineage, and a back-and-forth that carries the notice's lineage on — even one
// long enough to truncate that lineage — stays stopped instead of raising a
// notice per hop. A fire from outside the chain still delivers.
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
			p = provenance.WithWatch(p, "watch_other", "wg_other", jobstore.NewWatchSendDeliveryID(), jm.sessionID, "")
		}
		return p
	}
	var chain *provenance.Causal
	for range runawaySelfInfluenceDepth {
		chain = provenance.WithWatch(chain, cfg.watchID, cfg.generation, jobstore.NewWatchSendDeliveryID(), jm.sessionID, "")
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
		pending := jm.pendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("pending frames = %d, want 1", len(pending))
		}
		rendered := jm.renderWatchSendFrame(pending[0].cfg, pending[0].state)
		if err := jm.settleWatchSendDelivered(pending[0].cfg, pending[0].state); err != nil {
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
		pending := jm.pendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("pending frames = %d, want 1", len(pending))
		}
		rendered := jm.renderWatchSendFrame(pending[0].cfg, pending[0].state)
		if err := jm.settleWatchSendDelivered(pending[0].cfg, pending[0].state); err != nil {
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
		chain = provenance.WithWatch(chain, cfg.watchID, cfg.generation, id, jm.sessionID, "")
	}
	jm.mu.Unlock()

	communicateWith(jm, chain)
	if jm.hasPendingWatchSends() || len(diagnostics) != 1 {
		t.Fatalf("at the runaway depth: pending=%t diagnostics=%d, want the frame dropped with one diagnostic", jm.hasPendingWatchSends(), len(diagnostics))
	}
	notice := diagnostics[0]
	if notice.Provenance == nil || ownFires(notice.Provenance) != ownFires(chain) {
		t.Fatalf("the diagnostic's lineage holds %d own fires, want the triggering %d", ownFires(notice.Provenance), ownFires(chain))
	}

	reply := notice.Provenance
	for range 5 {
		for range 20 {
			reply = provenance.WithWatch(reply, "watch_other", "wg_other", jobstore.NewWatchSendDeliveryID(), jm.sessionID, "")
		}
		communicateWith(jm, reply)
	}
	if jm.hasPendingWatchSends() || len(diagnostics) != 1 {
		t.Fatalf("after the diagnostic's turn: pending=%t diagnostics=%d, want the chain to stay stopped", jm.hasPendingWatchSends(), len(diagnostics))
	}

	communicateWith(jm, nil)
	if !jm.hasPendingWatchSends() {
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
		pending := jm.pendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("pending frames = %d, want 1", len(pending))
		}
		rendered := jm.renderWatchSendFrame(pending[0].cfg, pending[0].state)
		if err := jm.settleWatchSendDelivered(pending[0].cfg, pending[0].state); err != nil {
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
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 || jm.watchSendBackstopFires(pending[0].cfg, pending[0].state) != 61 {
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
		delivery := jm.conditionFireSendLocked(jm.watchSendSnapshot(cfg, fmt.Sprintf("obs_%d", i), "observation", events.SessionEvent{SessionID: jm.sessionID}))
		jm.mu.Unlock()
		if _, _, ok, err := jm.recordWatchSend(delivery); err != nil || !ok {
			t.Fatalf("observation %d: ok=%v err=%v", i, ok, err)
		}
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 5 {
		t.Fatalf("pending frames = %d, want 5", len(pending))
	}
	carried := 0
	for _, frame := range pending {
		if strings.Contains(jm.renderWatchSendFrame(frame.cfg, frame.state), llm.SystemNotificationOpenTag) {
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
func TestWatchSendDeliveryConcurrentExecutorsClaimOnce(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "concurrent delivery"})
	cfg := fixture.onlyWatchConfig(t)
	state := fixture.requireOnePending(t).state

	deliveredAppended := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	var pendingAppends atomic.Int32
	originalAppend := fixture.sourceJM.appendEvent
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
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
	released := false
	defer func() {
		if !released {
			close(releaseA)
		}
		fixture.sourceJM.appendEvent = originalAppend
	}()

	aDone := make(chan error, 1)
	go func() {
		_, err := fixture.sourceJM.deliverPendingWatchSend(cfg, state, true)
		aDone <- err
	}()
	<-deliveredAppended

	// A's Delivered event is durable but A is still parked before removing the
	// in-memory pending, so B observes the same current pending. Reset the append
	// counter so it isolates only what B appends.
	pendingAppends.Store(0)
	deliveredB, errB := fixture.sourceJM.deliverPendingWatchSend(cfg, state, true)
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
	if receipt := fixture.sourceJM.stableWatchReceipt(state.DeliveryID); receipt != nil {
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
	cfg := fixture.onlyWatchConfig(t)
	state := fixture.requireOnePending(t).state

	if err := fixture.sourceJM.settleWatchSendDelivered(cfg, state); err != nil {
		t.Fatalf("settle delivery: %v", err)
	}
	// Re-materialize the in-memory pending so the rerun passes the entry read
	// while the durable pending head is already gone.
	fixture.sourceJM.rememberUnpersistedTerminalPendingWatchSend(cfg, state)

	delivered, err := fixture.sourceJM.deliverPendingWatchSend(cfg, state, false)
	if err != nil {
		t.Fatalf("settled delivery rerun error = %v, want stand-down", err)
	}
	if delivered {
		t.Fatal("settled delivery rerun reported a delivery")
	}
	if receipt := fixture.sourceJM.stableWatchReceipt(state.DeliveryID); receipt != nil {
		t.Fatal("settled delivery rerun leaked a delivery receipt")
	}
}

// installedSendWatch installs a send watch on target and returns it with the
// key it is installed under.
func installedSendWatch(t *testing.T, jm *jobManager, target, sendTo string) (*watchConfig, watchKey) {
	t.Helper()
	cfg, err := newWatchConfig(watch.Request{Target: target, Send: &watch.Send{To: sendTo}}, jm.now(), "")
	if err != nil {
		t.Fatalf("new watch config: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: cfg.target, SendTo: sendTo}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()
	return cfg, key
}

// storedWatchSendEvents returns the events of one kind in jm's store.
func storedWatchSendEvents(t *testing.T, jm *jobManager, kind jobstore.EventKind) []jobstore.Event {
	t.Helper()
	all, err := jm.store.LoadEvents()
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

// A send to the watched identity of a watch whose target is a session has no
// identity to resolve to. The fire is dropped durably and nothing stays pending
// or is delivered.
func TestRecordWatchSendDropsASendWhoseWatchedIdentityCannotBeResolved(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, _ := installedSendWatch(t, jm, "job_target", watch.Watched)
	delivery := jm.watchSendSnapshot(cfg, watch.Caller, "trigger", events.SessionEvent{SessionID: jm.sessionID})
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
	if len(cfg.pending) != 0 || jm.hasPendingWatchSends() {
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
	ev.SessionID = jm.sessionID
	ev.Provenance = provenance.WithWatch(nil, "watch_parent", "gen_parent", "wd_parent", jm.sessionID, "job_parent")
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
	delivery := jm.watchSendSnapshot(cfg, "job_target", "trigger", events.SessionEvent{SessionID: jm.sessionID})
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
	d := jm.watchSendSnapshot(cfg, "job_settled", "settled", events.SessionEvent{SessionID: jm.sessionID})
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
	d := jm.watchSendSnapshot(cfg, "job_runaway", "runaway", events.SessionEvent{SessionID: jm.sessionID})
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
	cfg, err := newWatchConfig(watch.Request{Target: "job_terminal", Send: &watch.Send{To: watch.Caller}}, jm.now(), "")
	if err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	jm.watches.MarkDetached(cfg)
	jm.mu.Unlock()
	d := jm.watchSendSnapshot(cfg, "job_terminal", "terminal", events.SessionEvent{SessionID: jm.sessionID})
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
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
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

	if _, err := jm.clearWatchByID(res.WatchID); err != nil {
		t.Fatalf("clear by watch_id: %v", err)
	}
	watches, err := jm.store.LoadWatches()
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
	send, ok := jm.resolveWatchSendToken(tok)
	if !ok {
		t.Fatal("current token did not resolve")
	}
	if _, ok := jm.resolveWatchSendToken(&delivery.WatchSendToken{Key: key, UpdateSeq: 1, DeliveryID: deliveryID}); ok {
		t.Fatal("stale update token resolved")
	}
	n := delivery.JobNotification{WatchSend: tok}
	if render, err := send.prepare(&n); err != nil || !render || n.WatchSendFrame != "frame-v2" {
		t.Fatalf("prepare: frame=%q render=%t err=%v", n.WatchSendFrame, render, err)
	}
	if err := send.settle(); err != nil {
		t.Fatalf("settle watch send: %v", err)
	}
	if _, ok := jm.resolveWatchSendToken(tok); ok {
		t.Fatal("settled token resolved again")
	}
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil && event.WatchSend.Key == key && event.WatchSend.DeliveryID == deliveryID {
			if jm.hasPendingWatchSends() {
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
	send, ok := jm.resolveWatchSendToken(tok)
	if !ok {
		t.Fatal("current token did not resolve")
	}
	fireCommunicate(jm, "replacement")
	n := delivery.JobNotification{WatchSend: tok}
	if render, err := send.prepare(&n); err != nil || !render || n.WatchSendFrame != "original" {
		t.Fatalf("bound frame = %q render=%t err=%v", n.WatchSendFrame, render, err)
	}
	if err := send.settle(); err != nil {
		t.Fatal(err)
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 || pending[0].state.Key != key || pending[0].state.UpdateSeq <= tok.UpdateSeq || !jm.watchSendDelivered(id) {
		t.Fatalf("expected original delivered and replacement pending, got %+v", pending)
	}
	next := pending[0].state
	if err := jm.dropWatchSend(next, cfg, "test drop"); err != nil {
		t.Fatal(err)
	}
	if _, ok := jm.resolveWatchSendToken(delivery.WatchSendTokenNotification("", next).WatchSend); ok {
		t.Fatal("dropped token still resolved")
	}
}

func TestJobManagerWakeAndHasPendingWatchSends(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	woke := 0
	jm.wake = func() { woke++ }
	if jm.hasPendingWatchSends() {
		t.Fatal("fresh manager has pending watch sends")
	}
	jm.kick()
	if woke != 1 {
		t.Fatalf("wake count = %d, want 1", woke)
	}
	jm.wake = nil
	jm.kick()
	installCallerSendWatchWithPending(t, jm)
	if !jm.hasPendingWatchSends() {
		t.Fatal("pending entry is not visible")
	}
}

// A watch token that names a child session with no live session behind it
// resolves to no manager.
func TestJobManagerForTokenWithAChildThatHasNoSession(t *testing.T) {
	parent := &Session{jobManager: newOutputWatchManager(t), subagents: newSubagentManager(nil)}
	parent.subagents.track(&subagent{id: "child-empty"})
	_, key, id := installCallerSendWatchWithCurrentFrame(t, parent.jobManager, "parent")
	tok := &delivery.WatchSendToken{ChildSessionID: "child-empty", Key: key, UpdateSeq: 2, DeliveryID: id}
	if got := parent.jobManagerForToken(tok); got != nil {
		t.Fatalf("manager for a child without a session = %p, want none", got)
	}
	got, retry, injected := parent.filterDeliverableJobNotifications([]delivery.JobNotification{{WatchSend: tok}})
	if len(got)+len(retry)+len(injected) != 0 || !parent.jobManager.hasPendingWatchSends() {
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
