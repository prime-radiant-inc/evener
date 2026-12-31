package agent

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/appwire"
)

type rosterRebindWatch struct {
	root *Session
	id   string
}

func newRosterRebindWatch(t *testing.T) rosterRebindWatch {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	jm.enqueue = root.enqueueJobNotification
	result, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	return rosterRebindWatch{root: root, id: result.WatchID}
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
