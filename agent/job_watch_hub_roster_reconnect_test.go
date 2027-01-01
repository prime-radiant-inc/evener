package agent

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/appwire"
)

// supersededContext reports cancellation without making Done ready, so the
// closed replacement subscription below is the only ready select case. A real
// cancellation readies both, and select may land on either; this pins the
// branch under test.
type supersededContext struct {
	context.Context
	canceled atomic.Bool
}

func (c *supersededContext) Err() error {
	if c.canceled.Load() {
		return context.Canceled
	}
	return c.Context.Err()
}

// rosterSupersededPeer is the transport a re-registration has already
// canceled: its rebind Watch reports the cancellation and returns a
// subscription that closed without an initial snapshot, as watchRoster leaves
// behind when its context ends.
type rosterSupersededPeer struct {
	*managerSetupCancelClient
	life *supersededContext
}

func (p *rosterSupersededPeer) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	p.life.canceled.Store(true)
	closed := make(chan appwire.SessionWatchUpdate)
	close(closed)
	return closed, nil
}

// rosterLateBindPeer is the replacement transport a late-starting consumer
// rebinds against. Its subscription carries the broker's fresh snapshot.
type rosterLateBindPeer struct {
	*managerSetupCancelClient
	updates chan appwire.SessionWatchUpdate
	watches atomic.Int32
}

func (p *rosterLateBindPeer) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	p.watches.Add(1)
	return p.updates, nil
}

// rosterBlockingStatePeer holds the consumer's binding check open so the
// re-registration handoff can cancel the consumer while that read is in
// flight.
type rosterBlockingStatePeer struct {
	*managerSetupCancelClient
	entered chan struct{}
	release chan struct{}
}

func (p *rosterBlockingStatePeer) State(context.Context) (appwire.ManagerView, error) {
	close(p.entered)
	<-p.release
	return p.view, nil
}

// rosterFirstBindingPeer answers the consumer's first binding check only after
// the transport was replaced. Its own subscription must not serve the rebind.
type rosterFirstBindingPeer struct {
	*managerSetupCancelClient
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	watches atomic.Int32
}

func (p *rosterFirstBindingPeer) State(context.Context) (appwire.ManagerView, error) {
	p.once.Do(func() {
		close(p.entered)
		<-p.release
	})
	return p.view, nil
}

func (p *rosterFirstBindingPeer) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	p.watches.Add(1)
	closed := make(chan appwire.SessionWatchUpdate)
	close(closed)
	return closed, nil
}

// rosterFrameNotification drains exactly one model-visible roster frame.
func rosterFrameNotification(t *testing.T, root *Session) deliverableJobNotification {
	t.Helper()
	var found []deliverableJobNotification
	delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	for _, n := range delivered {
		if rosterFrameField(n.Notification.WatchSendFrame, "roster_events: ") != "" {
			found = append(found, n)
		}
	}
	if len(found) != 1 {
		t.Fatalf("roster frames=%d, want one", len(found))
	}
	return found[0]
}

// newRosterWatchRoot creates a root session with a top-level roster watch on
// the local manager.
func newRosterWatchRoot(t *testing.T, configure func(*SessionConfig)) (*Session, *jobManager, string) {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), configure)
	jm := root.jobManager
	jm.enqueue = root.enqueueJobNotification
	result, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	return root, jm, result.WatchID
}

// rosterDeliveryFixture registers a top-level roster watch that already
// reported one worker, and leaves exactly one frame pending for the caller to
// settle before the reconnect.
func rosterDeliveryFixture(t *testing.T) (*Session, *jobManager, string, appwire.RosterEvent, appwire.RosterEvent) {
	t.Helper()
	root, jm, id := newRosterWatchRoot(t, func(cfg *SessionConfig) { cfg.Manager = true })
	a := rosterEntry("local:a", "idle")
	b := rosterEntry("local:b", "idle")
	if err := jm.onHubRoster(id, rosterUpdate(1, true, a)); err != nil {
		t.Fatal(err)
	}
	initial := rosterFrameNotification(t, root)
	if err := initial.Watch.settle(); err != nil {
		t.Fatal(err)
	}
	return root, jm, id, a, b
}

func currentHubSignal(s *Session) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hub.WatchSignal()
}

type rosterRebindWatch struct {
	root *Session
	id   string
}

func newRosterRebindWatch(t *testing.T) rosterRebindWatch {
	t.Helper()
	root, _, id := newRosterWatchRoot(t, nil)
	return rosterRebindWatch{root: root, id: id}
}

func (w rosterRebindWatch) deliver(t *testing.T, update appwire.SessionWatchUpdate) deliverableJobNotification {
	t.Helper()
	if err := w.root.jobManager.onHubRoster(w.id, update); err != nil {
		t.Fatal(err)
	}
	delivered, _, _ := w.root.filterDeliverableJobNotifications(w.root.drainJobNotifications())
	if len(delivered) != 1 {
		t.Fatalf("delivered=%d, want one for roster update %+v", len(delivered), update.Roster)
	}
	return delivered[0]
}

func (w rosterRebindWatch) settleAndReset(t *testing.T, initial deliverableJobNotification) {
	t.Helper()
	if err := initial.Watch.settle(); err != nil {
		t.Fatal(err)
	}
	w.root.jobManager.resetHubRosterRevision(w.id)
}

func (w rosterRebindWatch) retains(want ...appwire.RosterEvent) bool {
	jm := w.root.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	_, cfg, ok := jm.watchConfigByIDLocked(w.id)
	if !ok || len(cfg.rosterBaseline) != len(want) {
		return false
	}
	for _, entry := range want {
		if !appwire.EqualAttentionEntry(cfg.rosterBaseline[entry.Ref], entry.AttentionEntry) {
			return false
		}
	}
	return true
}

func testHubRosterWatchRebindClearSameRef(t *testing.T, before, after appwire.RosterEvent) {
	t.Helper()
	watch := newRosterRebindWatch(t)
	initial := watch.deliver(t, rosterUpdate(10, true, before))
	watch.settleAndReset(t, initial)
	encoded, err := json.Marshal(rosterUpdate(1, true, after))
	if err != nil {
		t.Fatal(err)
	}
	var reconnect appwire.SessionWatchUpdate
	if err := json.Unmarshal(encoded, &reconnect); err != nil {
		t.Fatal(err)
	}
	frame := watch.deliver(t, reconnect).Notification.WatchSendFrame
	entries := rosterFrameEntries(t, frame)
	if len(entries) != 1 || entries[0].Ref != after.Ref || entries[0].Level != "idle" || entries[0].Kind != "new" {
		t.Errorf("rebind Clear entries=%+v, want only the replacement as new", entries)
	}
	if rosterFrameField(frame, "roster_initial: ") != "" {
		t.Error("ordinary rebind delta carried authoritative initial marker")
	}
	if !watch.retains(after) {
		t.Error("rebind baseline did not retain the replacement session identity")
	}
}

func TestHubRosterWatchSettledRebindDeliversDelta(t *testing.T) {
	t.Parallel()
	watch := newRosterRebindWatch(t)
	a, b := rosterEntry("local:a", "new"), rosterEntry("local:b", "new")
	initial := watch.deliver(t, rosterUpdate(10, true, a, b))
	watch.settleAndReset(t, initial)
	b.Level, b.Kind = "error", "error"
	delivered := watch.deliver(t, rosterUpdate(1, true, a, b))
	frame := delivery.FormatJobNotificationBlock(delivered.Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
	entries := rosterFrameEntries(t, frame)
	if len(entries) != 1 || !equalRosterEvent(entries[0], b) {
		t.Fatalf("rebind entries=%+v, want only changed B=%+v", entries, b)
	}
	if !watch.retains(a, b) {
		t.Fatal("rebind baseline lost unchanged A or changed B")
	}
	if rosterFrameField(frame, "roster_initial: ") != "" {
		t.Fatalf("ordinary rebind delta carried authoritative initial marker: %s", frame)
	}
}

func TestHubRosterWatchRebindDiscoversWorkingWorker(t *testing.T) {
	t.Parallel()
	watch := newRosterRebindWatch(t)
	a := appwire.RosterEvent{Ref: "local:a", Level: "working", Kind: "idle"}
	b := appwire.RosterEvent{Ref: "local:b", Level: "working", Kind: "idle"}
	initial := watch.deliver(t, rosterUpdate(10, true, a))
	if entries := rosterFrameEntries(t, initial.Notification.WatchSendFrame); len(entries) != 1 || !equalRosterEvent(entries[0], a) {
		t.Fatalf("first snapshot changed broker event kind: %+v", entries)
	}
	watch.settleAndReset(t, initial)
	frame := watch.deliver(t, rosterUpdate(1, true, a, b)).Notification.WatchSendFrame
	entries := rosterFrameEntries(t, frame)
	if len(entries) != 1 || entries[0].Ref != b.Ref || entries[0].Level != "working" || entries[0].Kind != "new" {
		t.Errorf("rebind entries=%+v, want only B as new", entries)
	}
	if rosterFrameField(frame, "roster_initial: ") != "" {
		t.Error("ordinary rebind delta carried authoritative initial marker")
	}
	if !watch.retains(a, b) {
		t.Error("rebind baseline lost A or newly discovered B")
	}
}

func TestHubRosterWatchRebindClearSameRef(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"local", "remote"} {
		t.Run(source, func(t *testing.T) {
			before := appwire.RosterEvent{Ref: source + ":a", ID: "before-clear", Level: "idle", Kind: "idle"}
			after := before
			after.ID = "after-clear"
			if source == "remote" {
				before.ID, after.ID = before.Ref, after.Ref
				before.RosterInstanceID, after.RosterInstanceID = "before-clear", "after-clear"
			}
			testHubRosterWatchRebindClearSameRef(t, before, after)
		})
	}
}

// A re-registration cancels the installed roster consumer. If the consumer is
// waiting on its own rebind snapshot, the canceled subscription must not end
// the durable watch: the replacement compares its fresh snapshot with the
// baseline the watch already reported, so only a newly working worker is new
// instead of the whole roster arriving again as an initial.
func TestHubRosterWatchSupersededRebindKeepsWatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root, jm, id, a, b := rosterDeliveryFixture(t)
		base, cancel := context.WithCancel(t.Context())
		life := &supersededContext{Context: base}
		peer := &rosterSupersededPeer{
			managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}},
			life:                     life,
		}
		root.SetHubClient(peer)
		updates := make(chan appwire.SessionWatchUpdate)
		done := make(chan struct{})
		if !root.installHubWatchSubscription(jm, id, cancel, done) {
			t.Fatal("roster subscription not installed")
		}
		go root.consumeHubWatch(life, id, appwire.SessionWatchRequest{Scope: "top_level"}, "local:manager", "manager-instance", currentHubSignal(root), updates, rosterUpdate(1, true, a), done)
		// The consumer captured its binding and is waiting on the stream.
		synctest.Wait()
		// A replaced transport wakes the suspended consumer, which rebinds on
		// its own rather than reporting the closed stream as an unexpected end.
		root.HubBindingChanged()
		close(updates)
		// The consumer's rebind subscription is canceled and closed.
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("superseded consumer did not exit")
		}
		jm.mu.Lock()
		_, cfg, live := jm.watchConfigByIDLocked(id)
		retained := live && len(cfg.rosterBaseline) == 1 && appwire.EqualAttentionEntry(cfg.rosterBaseline[a.Ref], a.AttentionEntry)
		jm.mu.Unlock()
		if !retained {
			t.Fatal("a superseded consumer ended the durable roster watch")
		}
		jm.resetHubRosterRevision(id)
		if err := jm.onHubRoster(id, rosterUpdate(2, true, a, b)); err != nil {
			t.Fatal(err)
		}
		got := rosterFrameNotification(t, root)
		entries := rosterFrameEntries(t, got.Notification.WatchSendFrame)
		if len(entries) != 1 || entries[0].Ref != b.Ref || entries[0].Kind != "new" {
			t.Fatalf("reconnect roster entries=%+v, want only local:b as new", entries)
		}
		if rosterFrameField(got.Notification.WatchSendFrame, "roster_initial: ") != "" {
			t.Fatalf("reconnect frame is a full initial, not a delta: %s", got.Notification.WatchSendFrame)
		}
	})
}

// A consumer goroutine can start after its transport was replaced. Its old
// subscription then closes while the current binding is already installed.
// That is a rebind, not a stream that ended on a healthy connection: ending
// the watch here discards the roster baseline and re-reports every worker as
// an initial.
func TestHubRosterWatchLateConsumerKeepsWatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root, jm, id, a, b := rosterDeliveryFixture(t)
		base, cancel := context.WithCancel(t.Context())
		rebound := make(chan appwire.SessionWatchUpdate, 1)
		rebound <- rosterUpdate(2, true, a, b)
		peer := &rosterLateBindPeer{
			managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}},
			updates:                  rebound,
		}
		// The old subscription belongs to the binding installed now.
		root.HubBindingChanged()
		binding := currentHubSignal(root)
		updates := make(chan appwire.SessionWatchUpdate)
		close(updates)
		done := make(chan struct{})
		if !root.installHubWatchSubscription(jm, id, cancel, done) {
			t.Fatal("roster subscription not installed")
		}
		// The transport is replaced before the consumer goroutine starts.
		root.SetHubClient(peer)
		if binding == currentHubSignal(root) {
			t.Fatal("replacement did not install a new binding signal")
		}
		go root.consumeHubWatch(base, id, appwire.SessionWatchRequest{Scope: "top_level"}, "local:manager", "manager-instance", binding, updates, rosterUpdate(1, true, a), done)
		synctest.Wait()
		jm.mu.Lock()
		_, cfg, live := jm.watchConfigByIDLocked(id)
		retained := live && len(cfg.rosterBaseline) == 2 && appwire.EqualAttentionEntry(cfg.rosterBaseline[b.Ref], b.AttentionEntry)
		jm.mu.Unlock()
		if !retained {
			t.Fatal("a late-starting consumer ended the durable roster watch")
		}
		got := rosterFrameNotification(t, root)
		entries := rosterFrameEntries(t, got.Notification.WatchSendFrame)
		if len(entries) != 1 || entries[0].Ref != b.Ref || entries[0].Kind != "new" {
			t.Fatalf("late rebind roster entries=%+v, want only local:b as new", entries)
		}
		if rosterFrameField(got.Notification.WatchSendFrame, "roster_initial: ") != "" {
			t.Fatalf("late rebind frame is a full initial, not a delta: %s", got.Notification.WatchSendFrame)
		}
	})
}

// A re-registration handoff cancels the installed consumer. If the consumer's
// binding check answers after that cancellation, the consumer must not treat
// the healthy answer as an ended subscription and delete the durable watch
// the replacement is about to reuse.
func TestHubRosterWatchSupersededStateEndKeepsWatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root, jm, id, a, _ := rosterDeliveryFixture(t)
		base, cancel := context.WithCancel(t.Context())
		peer := &rosterBlockingStatePeer{
			managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}},
			entered:                  make(chan struct{}),
			release:                  make(chan struct{}),
		}
		root.SetHubClient(peer)
		updates := make(chan appwire.SessionWatchUpdate)
		close(updates)
		done := make(chan struct{})
		if !root.installHubWatchSubscription(jm, id, cancel, done) {
			t.Fatal("roster subscription not installed")
		}
		go root.consumeHubWatch(base, id, appwire.SessionWatchRequest{Scope: "top_level"}, "local:manager", "manager-instance", currentHubSignal(root), updates, rosterUpdate(1, true, a), done)
		// The consumer's state read is in flight when the handoff cancels it.
		<-peer.entered
		root.cancelHubWatch(id)
		close(peer.release)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("superseded consumer did not exit")
		}
		jm.mu.Lock()
		_, cfg, live := jm.watchConfigByIDLocked(id)
		retained := live && len(cfg.rosterBaseline) == 1 && appwire.EqualAttentionEntry(cfg.rosterBaseline[a.Ref], a.AttentionEntry)
		jm.mu.Unlock()
		if !retained {
			t.Fatal("a superseded consumer ended the durable roster watch after its state read answered")
		}
	})
}

// A transport reconnect can land while the recovery loop's state check is in
// flight. The check answers for the new binding while the loop's earlier
// signal sample is stale. The consumer must retry against the new binding
// instead of ending the watch and discarding its roster baseline.
func TestHubRosterWatchReconnectDuringStateKeepsWatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root, jm, id, a, b := rosterDeliveryFixture(t)
		base, cancel := context.WithCancel(t.Context())
		rebound := make(chan appwire.SessionWatchUpdate, 1)
		rebound <- rosterUpdate(2, true, a, b)
		first := &rosterFirstBindingPeer{
			managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}},
			entered:                  make(chan struct{}),
			release:                  make(chan struct{}),
		}
		fresh := &rosterLateBindPeer{
			managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}},
			updates:                  rebound,
		}
		root.SetHubClient(first)
		updates := make(chan appwire.SessionWatchUpdate)
		close(updates)
		done := make(chan struct{})
		if !root.installHubWatchSubscription(jm, id, cancel, done) {
			t.Fatal("roster subscription not installed")
		}
		go root.consumeHubWatch(base, id, appwire.SessionWatchRequest{Scope: "top_level"}, "local:manager", "manager-instance", currentHubSignal(root), updates, rosterUpdate(1, true, a), done)
		// The state check is in flight when the transport reconnects.
		<-first.entered
		root.SetHubClient(fresh)
		close(first.release)
		synctest.Wait()
		if got := first.watches.Load(); got != 0 {
			t.Fatalf("the replaced binding served %d rebinds", got)
		}
		if got := fresh.watches.Load(); got != 1 {
			t.Fatalf("replacement binding served %d rebinds, want one", got)
		}
		jm.mu.Lock()
		_, cfg, live := jm.watchConfigByIDLocked(id)
		retained := live && len(cfg.rosterBaseline) == 2 && appwire.EqualAttentionEntry(cfg.rosterBaseline[b.Ref], b.AttentionEntry)
		jm.mu.Unlock()
		if !retained {
			t.Fatal("a reconnect during the state check ended the durable roster watch instead of recovering")
		}
		got := rosterFrameNotification(t, root)
		entries := rosterFrameEntries(t, got.Notification.WatchSendFrame)
		if len(entries) != 1 || entries[0].Ref != b.Ref || entries[0].Kind != "new" {
			t.Fatalf("reconnect roster entries=%+v, want only local:b as new", entries)
		}
	})
}
