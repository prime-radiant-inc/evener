package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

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
	jm.watches[key] = cfg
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
	delete(jm.watches, key)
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
	jm.terminalFlush = map[*watchConfig]bool{cfg: true}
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
