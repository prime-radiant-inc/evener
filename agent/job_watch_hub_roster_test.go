package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
)

func rosterTestWatch(t *testing.T) (*jobManager, string) {
	t.Helper()
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.close() })
	result, err := jm.configureHubRosterWatch(context.Background(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	return jm, result.WatchID
}

func rosterTestEvents(t *testing.T, jm *jobManager, id string) []jobstore.WatchSendState {
	t.Helper()
	var got []jobstore.WatchSendState
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == id {
			got = append(got, *event.WatchSend)
		}
	}
	return got
}

func rosterUpdate(revision uint64, initial bool, entries ...appwire.RosterEvent) appwire.SessionWatchUpdate {
	return appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: revision, Initial: initial, Events: entries}}
}

func rosterEntry(ref, kind string) appwire.RosterEvent {
	return appwire.RosterEvent{Ref: ref, Level: "needs_you", Kind: kind}
}

func TestHubRosterWatchSnapshot(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	registered := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchRegistered && event.Watch != nil && event.Watch.Config != nil {
			registered++
			if event.Watch.Target != hubRosterWatchKey || event.Watch.Config.Source != "top_level" {
				t.Fatalf("aggregate watch identity=%+v", event.Watch)
			}
		}
	}
	if registered != 1 {
		t.Fatalf("registered watches=%d, want one", registered)
	}
	if err := jm.onHubRoster(id, rosterUpdate(1, true, rosterEntry("local:a", "new"), rosterEntry("local:b", "needs_you"))); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 1 || len(rosterFrameEntries(t, got[0].Frame)) != 2 {
		t.Fatalf("snapshot deliveries=%+v", got)
	}
	line := rosterFrameField(got[0].Frame, "roster_events: ")
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"askPending", "awaitingAnswer", "approvalPending", "needsResponse"} {
		if string(raw[0][flag]) != "false" {
			t.Fatalf("snapshot omitted explicit false %s: %s", flag, line)
		}
	}
}

func rosterFrameField(frame, field string) string {
	_, value, _ := strings.Cut("\n"+frame, "\n"+field)
	line, _, _ := strings.Cut(value, "\n")
	return line
}

func rosterTriggerChangesForTest(t *testing.T, trigger string) int {
	t.Helper()
	var numbers []int
	for field := range strings.FieldsSeq(trigger) {
		if number, err := strconv.Atoi(strings.Trim(field, ",:")); err == nil {
			numbers = append(numbers, number)
		}
	}
	if len(numbers) != 2 {
		t.Fatalf("trigger %q exposed %d numbers, want revision and change count", trigger, len(numbers))
	}
	return numbers[1]
}

func rosterFrameEntries(t *testing.T, frame string) []appwire.RosterEvent {
	t.Helper()
	payload := rosterFrameField(frame, "roster_events: ")
	if payload == "" {
		t.Fatalf("missing structured roster events: %s", frame)
	}
	var entries []appwire.RosterEvent
	if err := json.Unmarshal([]byte(payload), &entries); err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestHubRosterWatchDeliveredFrame(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	jm.enqueue = root.enqueueJobNotification
	result, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	want := appwire.RosterEvent{Ref: "local:worker", Title: "A worker", Level: "needs_you", AskPending: true, ApprovalPending: true, NeedsResponse: true, Kind: "needs_you"}
	if err := jm.onHubRoster(result.WatchID, rosterUpdate(1, true, want)); err != nil {
		t.Fatal(err)
	}
	raw := root.drainJobNotifications()
	delivered, _, _ := root.filterDeliverableJobNotifications(raw)
	if len(delivered) != 1 {
		t.Fatalf("delivered notifications=%d, want 1", len(delivered))
	}
	n := delivered[0].Notification
	entries := rosterFrameEntries(t, n.WatchSendFrame)
	if len(entries) != 1 || !equalRosterEvent(entries[0], want) {
		t.Fatalf("delivered entries=%+v, want %+v", entries, want)
	}
	if block := delivery.FormatJobNotificationBlock(n, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent); len(rosterFrameEntries(t, block)) != 1 || !equalRosterEvent(rosterFrameEntries(t, block)[0], want) {
		t.Fatalf("model-visible frame=%s", block)
	}
}

// A session paused in send_and_await_answer needs a person without holding an
// ask_user question or a legacy needs_response rest. The roster frame says so
// with awaitingAnswer, and keeps the other two flags explicitly false so a
// Manager cannot read overlap where there is none.
func TestHubRosterWatchCarriesAwaitingAnswer(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	want := appwire.RosterEvent{Ref: "local:worker", Title: "A worker", Level: "needs_you", AwaitingAnswer: true, Kind: "needs_you"}
	if err := jm.onHubRoster(id, rosterUpdate(1, true, want)); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 1 || len(rosterFrameEntries(t, got[0].Frame)) != 1 {
		t.Fatalf("roster deliveries=%+v", got)
	}
	line := rosterFrameField(got[0].Frame, "roster_events: ")
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw[0]["awaitingAnswer"]) != "true" {
		t.Fatalf("awaitingAnswer = %s, want an explicit true", raw[0]["awaitingAnswer"])
	}
	if string(raw[0]["askPending"]) != "false" || string(raw[0]["needsResponse"]) != "false" {
		t.Fatalf("frame = %s, want askPending and needsResponse explicitly false", line)
	}
}

func TestHubRosterWatchPendingAppendFailureRecoversFullSnapshot(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	jm.enqueue = root.enqueueJobNotification
	result, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	a, b := rosterEntry("local:a", "new"), rosterEntry("local:b", "needs_you")
	if err := jm.onHubRoster(result.WatchID, rosterUpdate(10, true, a)); err != nil {
		t.Fatal(err)
	}
	initial, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(initial) != 1 {
		t.Fatalf("initial delivered=%d, want one", len(initial))
	}
	if err := initial[0].Watch.settle(); err != nil {
		t.Fatal(err)
	}
	appendFailure := errors.New("scripted roster pending append failure")
	originalAppend := jm.appendEvent
	failed := false
	jm.appendEvent = func(event jobstore.Event) error {
		if event.Kind == jobstore.EventWatchSendPending {
			failed = true
			return appendFailure
		}
		return originalAppend(event)
	}
	err = jm.onHubRoster(result.WatchID, rosterUpdate(11, false, b))
	jm.appendEvent = originalAppend
	if !failed {
		t.Fatal("delta never attempted the pending append failure seam")
	}
	if !errors.Is(err, appendFailure) {
		t.Errorf("delta error=%v, want %v", err, appendFailure)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(result.WatchID)
	invalidated := ok && cfg.rosterBaseline == nil && cfg.rosterNeedsResync && !cfg.rosterBound && cfg.rosterRevision == 0
	jm.mu.Unlock()
	if !invalidated {
		t.Error("failed pending append did not invalidate the baseline and reset the revision gate")
	}
	if got := rosterTestEvents(t, jm, result.WatchID); len(got) != 1 {
		t.Fatalf("failed delta persisted: pending events=%d, want only the initial", len(got))
	}
	root.drainJobNotifications() // Discard the persistence diagnostic before recovery.
	registration, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil || registration.WatchID != result.WatchID {
		t.Fatalf("recovery registration=%+v err=%v", registration, err)
	}
	if err := jm.onHubRoster(result.WatchID, rosterUpdate(0, true, a, b)); err != nil {
		t.Fatal(err)
	}
	delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(delivered) != 1 {
		t.Fatalf("recovery delivered=%d, want one authoritative full snapshot", len(delivered))
	}
	frame := delivery.FormatJobNotificationBlock(delivered[0].Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
	entries := rosterFrameEntries(t, frame)
	if len(entries) != 2 || !equalRosterEvent(entries[0], a) || !equalRosterEvent(entries[1], b) {
		t.Fatalf("recovery entries=%+v, want A and B", entries)
	}
	if rosterFrameField(frame, "roster_initial: ") != "true" || rosterFrameField(frame, "roster_resync: ") != "" {
		t.Fatalf("recovery markers=%s", frame)
	}
}

func TestHubRosterWatchRecoveryInitialReplacesDeltaAfterSettledResync(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	jm.enqueue = root.enqueueJobNotification
	result, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubRoster(result.WatchID, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 1, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	notice, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(notice) != 1 || rosterFrameField(notice[0].Notification.WatchSendFrame, "roster_resync: ") != "true" {
		t.Fatalf("resync notice=%+v", notice)
	}
	if err := notice[0].Watch.settle(); err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubRoster(result.WatchID, rosterUpdate(2, false, rosterEntry("local:stale", "new"))); err != nil {
		t.Fatal(err)
	}
	registration, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil || registration.WatchID != result.WatchID {
		t.Fatalf("recovery registration=%+v err=%v", registration, err)
	}
	jm.resetHubRosterRevision(result.WatchID)
	if err := jm.onHubRoster(result.WatchID, rosterUpdate(0, true)); err != nil {
		t.Fatal(err)
	}
	delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(delivered) != 1 {
		t.Fatalf("recovery delivered=%d, want one authoritative empty snapshot", len(delivered))
	}
	frame := delivery.FormatJobNotificationBlock(delivered[0].Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
	if entries := rosterFrameEntries(t, frame); len(entries) != 0 {
		t.Fatalf("pending delta survived authoritative empty recovery: %+v", entries)
	}
	if rosterFrameField(frame, "roster_initial: ") != "true" || rosterFrameField(frame, "roster_resync: ") != "" {
		t.Fatalf("recovery markers=%s", frame)
	}
}

func TestHubRosterWatchPendingInitialMarkerSurvivesDelta(t *testing.T) {
	t.Parallel()
	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovery=%t", recovery), func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), nil)
			jm := root.jobManager
			jm.enqueue = root.enqueueJobNotification
			result, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
			if err != nil {
				t.Fatal(err)
			}
			if recovery {
				if err := jm.onHubRoster(result.WatchID, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 1, Resync: true}}); err != nil {
					t.Fatal(err)
				}
				notice, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
				if len(notice) != 1 {
					t.Fatalf("resync delivered=%d, want one", len(notice))
				}
				if err := notice[0].Watch.settle(); err != nil {
					t.Fatal(err)
				}
			}
			a, b := rosterEntry("local:a", "new"), rosterEntry("local:b", "needs_you")
			if err := jm.onHubRoster(result.WatchID, rosterUpdate(2, true, a)); err != nil {
				t.Fatal(err)
			}
			if err := jm.onHubRoster(result.WatchID, rosterUpdate(3, false, b)); err != nil {
				t.Fatal(err)
			}
			jm.resetHubRosterRevision(result.WatchID)
			if err := jm.onHubRoster(result.WatchID, rosterUpdate(0, true, a, b)); err != nil {
				t.Fatal(err)
			}
			delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
			if len(delivered) != 1 {
				t.Fatalf("delivered=%d, want one coalesced initial", len(delivered))
			}
			frame := delivery.FormatJobNotificationBlock(delivered[0].Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
			entries := rosterFrameEntries(t, frame)
			if len(entries) != 2 || !equalRosterEvent(entries[0], a) || !equalRosterEvent(entries[1], b) {
				t.Fatalf("coalesced initial entries=%+v, want A and B", entries)
			}
			if rosterFrameField(frame, "roster_initial: ") != "true" {
				t.Fatalf("pending initial marker lost after delta: %s", frame)
			}
		})
	}
}

func TestHubRosterWatchWorkerClearBaseline(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	jm.enqueue = root.enqueueJobNotification
	result, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	entry := appwire.RosterEvent{ID: "before-clear", Ref: "local:worker", Level: "idle", Kind: "idle"}
	if err := jm.onHubRoster(result.WatchID, rosterUpdate(1, true, entry)); err != nil {
		t.Fatal(err)
	}
	// Hold the initial frame pending while the broker's Clear replacement queues.
	entry.ID, entry.Kind = "after-clear", "new"
	if err := jm.onHubRoster(result.WatchID, rosterUpdate(2, false, entry)); err != nil {
		t.Fatal(err)
	}
	delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(delivered) != 1 {
		t.Fatalf("delivered=%d, want one coalesced frame", len(delivered))
	}
	entries := rosterFrameEntries(t, delivery.FormatJobNotificationBlock(delivered[0].Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent))
	if len(entries) != 1 || entries[0].Ref != entry.Ref || entries[0].Kind != "new" {
		t.Fatalf("worker Clear delivered entries=%+v", entries)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(result.WatchID)
	retained := ok && len(cfg.rosterBaseline) == 1 && appwire.EqualAttentionEntry(cfg.rosterBaseline[entry.Ref], entry.AttentionEntry)
	jm.mu.Unlock()
	if !retained {
		t.Fatal("worker Clear lost the live workspace from the daemon baseline")
	}
}

func TestHubRosterWatchEmptyInitial(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	jm.enqueue = root.enqueueJobNotification
	result, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubRoster(result.WatchID, rosterUpdate(1, true)); err != nil {
		t.Fatal(err)
	}
	delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(delivered) != 1 {
		t.Fatalf("empty initial delivered=%d, want one authoritative snapshot", len(delivered))
	}
	frame := delivery.FormatJobNotificationBlock(delivered[0].Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
	if rosterFrameField(frame, "roster_initial: ") != "true" || rosterFrameField(frame, "roster_events: ") != "[]" || len(rosterFrameEntries(t, frame)) != 0 {
		t.Fatalf("empty initial frame=%s", frame)
	}
	if err := delivered[0].Watch.settle(); err != nil {
		t.Fatal(err)
	}
	jm.resetHubRosterRevision(result.WatchID)
	if err := jm.onHubRoster(result.WatchID, rosterUpdate(0, true)); err != nil {
		t.Fatal(err)
	}
	if got := root.drainJobNotifications(); len(got) != 0 {
		t.Fatalf("unchanged empty rebind queued %d notifications", len(got))
	}
}

func TestHubRosterWatchEmptyResyncRecovery(t *testing.T) {
	t.Parallel()
	for _, queued := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovery_notice_queued=%t", queued), func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), nil)
			jm := root.jobManager
			jm.enqueue = root.enqueueJobNotification
			result, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := jm.onHubRoster(result.WatchID, rosterUpdate(1, true, rosterEntry("local:gone", "new"))); err != nil {
				t.Fatal(err)
			}
			initial, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
			if len(initial) != 1 {
				t.Fatalf("initial delivered=%d, want one", len(initial))
			}
			if err := initial[0].Watch.settle(); err != nil {
				t.Fatal(err)
			}
			if err := jm.onHubRoster(result.WatchID, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 2, Resync: true}}); err != nil {
				t.Fatal(err)
			}
			jm.mu.Lock()
			_, cfg, ok := jm.watchConfigByIDLocked(result.WatchID)
			cleared := ok && cfg.rosterNeedsResync && cfg.rosterBaseline == nil
			jm.mu.Unlock()
			if !cleared {
				t.Fatal("resync did not clear the old roster baseline")
			}
			if !queued {
				notice, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
				if len(notice) != 1 || rosterFrameField(notice[0].Notification.WatchSendFrame, "roster_resync: ") != "true" {
					t.Fatalf("recovery notice=%+v", notice)
				}
				if err := notice[0].Watch.settle(); err != nil {
					t.Fatal(err)
				}
			}
			jm.resetHubRosterRevision(result.WatchID)
			if err := jm.onHubRoster(result.WatchID, rosterUpdate(0, true)); err != nil {
				t.Fatal(err)
			}
			delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
			if len(delivered) != 1 {
				t.Fatalf("empty recovery delivered=%d, want authoritative snapshot", len(delivered))
			}
			frame := delivery.FormatJobNotificationBlock(delivered[0].Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
			if rosterFrameField(frame, "roster_initial: ") != "true" || rosterFrameField(frame, "roster_events: ") != "[]" || rosterFrameField(frame, "roster_resync: ") != "" {
				t.Fatalf("empty recovery frame=%s", frame)
			}
			jm.mu.Lock()
			_, cfg, ok = jm.watchConfigByIDLocked(result.WatchID)
			recovered := ok && !cfg.rosterNeedsResync && cfg.rosterBaseline != nil && len(cfg.rosterBaseline) == 0
			jm.mu.Unlock()
			if !recovered {
				t.Fatal("empty initial did not establish an authoritative empty baseline")
			}
		})
	}
}

func TestHubRosterWatchQueuedNotifications(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	notifications := make(chan delivery.JobNotification, 3)
	jm.enqueue = func(n delivery.JobNotification) { notifications <- n }
	for _, update := range []appwire.SessionWatchUpdate{
		rosterUpdate(1, true, rosterEntry("local:a", "new")),
		rosterUpdate(2, false, rosterEntry("local:b", "error")),
		rosterUpdate(2, false, rosterEntry("local:c", "new")),
	} {
		if err := jm.onHubRoster(id, update); err != nil {
			t.Fatal(err)
		}
	}
	if len(notifications) != 2 {
		t.Fatalf("queued notifications=%d, want snapshot and delta only", len(notifications))
	}
	for i := range 2 {
		n := <-notifications
		if n.Kind != delivery.JobNotificationKindWatch || n.WatchSend == nil {
			t.Fatalf("notification %d is not a watch-send wake: %+v", i, n)
		}
	}
}

func TestHubRosterWatchCoalescesUndeliveredChanges(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	root.jobManager.enqueue = root.enqueueJobNotification
	const note = "roster-coalesce-note-token"
	result, err := root.jobManager.configureHubRosterWatch(t.Context(), "local:manager", note)
	if err != nil {
		t.Fatal(err)
	}
	a := rosterEntry("local:a", "new")
	b := rosterEntry("local:b", "needs_you")
	for i, entry := range []appwire.RosterEvent{a, b} {
		if err := root.jobManager.onHubRoster(result.WatchID, rosterUpdate(uint64(i+1), i == 0, entry)); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := root.jobManager.store.LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending.Pending) != 1 {
		t.Fatalf("durable pending frames=%d, want one", len(pending.Pending))
	}
	for _, state := range pending.Pending {
		entries := rosterFrameEntries(t, state.Frame)
		if len(entries) != 2 {
			t.Fatalf("durable pending entries=%s", state.Frame)
		}
		if got := rosterFrameField(state.Frame, "note: "); got != note {
			t.Fatalf("coalesced pending note=%q, want %q", got, note)
		}
		if changes := rosterTriggerChangesForTest(t, state.TriggerReason); changes != len(entries) {
			t.Fatalf("coalesced pending trigger changes=%d, entries=%d", changes, len(entries))
		}
	}
	delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(delivered) != 1 {
		t.Fatalf("delivered=%d, want one coalesced frame", len(delivered))
	}
	entries := rosterFrameEntries(t, delivery.FormatJobNotificationBlock(delivered[0].Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent))
	if changes := rosterTriggerChangesForTest(t, delivered[0].Notification.Reason); changes != len(entries) {
		t.Fatalf("delivered coalesced trigger changes=%d, entries=%d", changes, len(entries))
	}
	if len(entries) != 2 || entries[0].Ref != a.Ref || entries[1].Ref != b.Ref {
		t.Fatalf("undelivered entries=%+v", entries)
	}
	if err := delivered[0].Watch.settle(); err != nil {
		t.Fatal(err)
	}
	latest := rosterEntry("local:a", "error")
	if err := root.jobManager.onHubRoster(result.WatchID, rosterUpdate(3, false, latest)); err != nil {
		t.Fatal(err)
	}
	delivered, _, _ = root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(delivered) != 1 || len(rosterFrameEntries(t, delivered[0].Notification.WatchSendFrame)) != 1 || rosterFrameEntries(t, delivered[0].Notification.WatchSendFrame)[0].Kind != "error" {
		t.Fatalf("latest entry did not replace settled entry: %+v", delivered)
	}
}

func TestHubRosterWatchCoalescesMultilineNote(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	root.jobManager.enqueue = root.enqueueJobNotification
	note := strings.Repeat("x\n\n\n", 490)
	if _, err := watch.ParseHubOrdinary(map[string]any{"note": note}); err != nil {
		t.Fatal(err)
	}
	result, err := root.jobManager.configureHubRosterWatch(t.Context(), "local:manager", note)
	if err != nil {
		t.Fatal(err)
	}
	check := func(label, frame, trigger string, want int) {
		t.Helper()
		_, events, found := strings.Cut(frame, "roster_events: ")
		if !found {
			t.Fatalf("%s: missing roster segment", label)
		}
		payload, _, _ := strings.Cut(events, "\n")
		var entries []appwire.RosterEvent
		if err := json.Unmarshal([]byte(payload), &entries); err != nil {
			t.Fatalf("%s: decode roster entries: %v", label, err)
		}
		if len(entries) != want {
			t.Fatalf("%s: entries=%d, want %d", label, len(entries), want)
		}
		if changes := rosterTriggerChangesForTest(t, trigger); changes != len(entries) {
			t.Fatalf("%s: trigger changes=%d, entries=%d", label, changes, len(entries))
		}
		body, _, found := strings.Cut(frame, "\nroster_")
		if !found {
			t.Fatalf("%s: roster segment does not start on a new line", label)
		}
		if n := utf8.RuneCountInString(body) + 1; n > watch.FrameMaxChars {
			t.Fatalf("%s: frame body=%d runes, want <= %d", label, n, watch.FrameMaxChars)
		}
	}
	a := rosterEntry("local:a", "new")
	b := rosterEntry("local:b", "needs_you")
	if err := root.jobManager.onHubRoster(result.WatchID, rosterUpdate(1, true, a)); err != nil {
		t.Fatal(err)
	}
	initial := rosterTestEvents(t, root.jobManager, result.WatchID)
	if err := root.jobManager.onHubRoster(result.WatchID, rosterUpdate(2, false, b)); err != nil {
		t.Fatal(err)
	}
	coalesced := rosterTestEvents(t, root.jobManager, result.WatchID)
	check("coalesced", coalesced[len(coalesced)-1].Frame, coalesced[len(coalesced)-1].TriggerReason, 2)
	check("initial", initial[len(initial)-1].Frame, initial[len(initial)-1].TriggerReason, 1)
	delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(delivered) != 1 {
		t.Fatalf("delivered=%d, want one coalesced frame", len(delivered))
	}
	check("delivered", delivered[0].Notification.WatchSendFrame, delivered[0].Notification.Reason, 2)
}

func TestHubRosterWatchPreservesResyncAcrossQueuedDelta(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	root.jobManager.enqueue = root.enqueueJobNotification
	result, err := root.jobManager.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := root.jobManager.onHubRoster(result.WatchID, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 1, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	if err := root.jobManager.onHubRoster(result.WatchID, rosterUpdate(2, false, rosterEntry("local:b", "new"))); err != nil {
		t.Fatal(err)
	}
	pending, err := root.jobManager.store.LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending.Pending) != 1 {
		t.Fatalf("durable pending frames=%d, want one", len(pending.Pending))
	}
	for _, state := range pending.Pending {
		if !strings.Contains(state.Frame, "roster_resync: true") || len(rosterFrameEntries(t, state.Frame)) != 1 {
			t.Fatalf("durable recovery lost: %s", state.Frame)
		}
	}
	delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(delivered) != 1 {
		t.Fatalf("delivered=%d, want one coalesced frame", len(delivered))
	}
	frame := delivery.FormatJobNotificationBlock(delivered[0].Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
	if len(rosterFrameEntries(t, frame)) != 1 || rosterFrameEntries(t, frame)[0].Ref != "local:b" || !strings.Contains(frame, "roster_resync: true") {
		t.Fatalf("recovery lost in surviving frame: %s", frame)
	}
}

func TestHubRosterWatchLargeRecoveryFrame(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	root.jobManager.enqueue = root.enqueueJobNotification
	result, err := root.jobManager.configureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := root.jobManager.onHubRoster(result.WatchID, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 1, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	entries := make([]appwire.RosterEvent, 300)
	for i := range entries {
		entries[i] = rosterEntry(fmt.Sprintf("local:worker-%03d", i), "new")
	}
	if err := root.jobManager.onHubRoster(result.WatchID, rosterUpdate(2, true, entries...)); err != nil {
		t.Fatal(err)
	}
	delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(delivered) != 1 {
		t.Fatalf("delivered=%d, want one recovered snapshot", len(delivered))
	}
	frame := delivery.FormatJobNotificationBlock(delivered[0].Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
	got := rosterFrameEntries(t, frame)
	frameBytes := len([]byte(frame))
	if frameBytes <= watch.FrameMaxChars || frameBytes >= 64*1024 {
		t.Fatalf("300-entry model-visible frame is %d bytes, want above the ordinary %d-character cap and below 64 KiB", frameBytes, watch.FrameMaxChars)
	}
	t.Logf("300-entry model-visible frame: %d bytes", frameBytes)
	if len(got) != len(entries) || got[0].Ref != entries[0].Ref || got[len(got)-1].Ref != entries[len(entries)-1].Ref || strings.Contains(frame, "roster_resync: true") {
		t.Fatalf("large recovery has %d entries, want %d", len(got), len(entries))
	}
}

func TestHubRosterWatchRuntimeSubscription(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	notifications := make(chan delivery.JobNotification, 1)
	root.jobManager.enqueue = func(n delivery.JobNotification) { notifications <- n }
	client := &managerSetupCancelClient{
		view:     appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		watchCtx: make(chan context.Context, 1),
		updates:  make(chan appwire.SessionWatchUpdate, 1),
	}
	client.updates <- rosterUpdate(1, true, rosterEntry("local:a", "new"))
	root.SetHubClient(client)
	if _, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}}); err != nil {
		t.Fatal(err)
	}
	awaitWithin(t, 10*time.Second, "roster notification", func() {
		n := <-notifications
		if n.Kind != delivery.JobNotificationKindWatch || n.WatchSend == nil {
			t.Fatalf("runtime notification=%+v", n)
		}
	})
	root.jobManager.mu.Lock()
	if root.jobManager.watches.Len() != 1 {
		root.jobManager.mu.Unlock()
		t.Fatalf("runtime registered watches=%d, want one", root.jobManager.watches.Len())
	}
	for cfg := range root.jobManager.watches.Values() {
		if cfg.hubRef != hubRosterWatchKey || cfg.rosterRevision != 1 || cfg.rosterBaseline["local:a"].Ref != "local:a" {
			root.jobManager.mu.Unlock()
			t.Fatalf("runtime roster watch=%+v", cfg)
		}
	}
	root.jobManager.mu.Unlock()
}

// The stream-end ruling covers the fleet roster watch: it rides the same
// subscription consumer, so a binding blip that rebinds inside the outage
// budget must not interrupt the roster observation with an incident-looking
// frame. The rebound stream's fresh roster snapshot still delivers its
// evidence (job-control.md).
func TestHubRosterWatchStreamEndReboundDeliversNoInterruptionNotice(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.testOnly.hubWatchRetryDelay = time.Millisecond
		cfg.testOnly.hubWatchStateOutageBudget = 5 * time.Second
	})
	first := make(chan appwire.SessionWatchUpdate, 1)
	first <- rosterUpdate(1, true, rosterEntry("local:a", "new"))
	base := &managerRecoverClient{
		view:         appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		streams:      make(chan chan appwire.SessionWatchUpdate, 2),
		watches:      make(chan struct{}, 2),
		offlineReads: make(chan struct{}, 16),
		ended:        make(chan struct{}, 2),
	}
	base.streams <- first
	root.SetHubClient(base)
	res, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}})
	if err != nil {
		t.Fatal(err)
	}
	watchID := res.(tool.StateResult).State.(watch.ToolResult).WatchID
	<-base.watches
	jm := root.jobManager
	if jm == nil {
		t.Fatal("missing journal owner")
	}

	// The blip: the stream dies and the binding stops answering. The roster
	// watch must stay armed while recovery is in progress.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(first)
	for range 2 {
		select {
		case <-base.offlineReads:
		case <-time.After(hubWatchTestHangGuard):
			if !jm.hubWatchPresent(watchID) {
				t.Fatal("stream-end blip ended the roster watch before the binding restored")
			}
			t.Fatal("state reads stopped failing while the binding was still offline")
		}
	}
	if !jm.hubWatchPresent(watchID) {
		t.Fatal("stream-end blip ended the roster watch before the binding restored")
	}

	// The blip ends on its own: the binding answers again inside the budget
	// and the rebind delivers the fresh roster snapshot on the rebound stream.
	// Closing the rebound stream on the healthy connection then ends the
	// watch durably, which decisively closes the episode: every send the
	// blip owed is recorded by the time the end notice fires.
	second := make(chan appwire.SessionWatchUpdate, 4)
	second <- rosterUpdate(2, true, rosterEntry("local:a", "new"), rosterEntry("local:b", "new"))
	base.streams <- second
	root.HubBindingChanged()
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()
	awaitWithin(t, hubWatchTestHangGuard, "roster rebind after the binding restored", func() { <-base.watches })
	close(second)
	awaitWithin(t, hubWatchTestHangGuard, "roster watch ended on the closed rebound stream", func() { <-base.ended })
	var sawReboundEvidence bool
	for _, send := range rosterTestEvents(t, jm, watchID) {
		if !strings.Contains(send.Frame, "roster_events: ") {
			continue
		}
		for _, entry := range rosterFrameEntries(t, send.Frame) {
			if entry.Ref == "local:b" {
				sawReboundEvidence = true
			}
		}
	}
	if !sawReboundEvidence {
		t.Fatal("rebound roster snapshot never delivered the fresh baseline's evidence")
	}
	if got := countWatchSends(t, jm, watchID, hubRosterWatchKey+"#interruption"); got != 0 {
		t.Fatalf("interruption notices across the roster blip=%d, want 0", got)
	}
	if got := countWatchSends(t, jm, watchID, hubRosterWatchKey+"#ended"); got != 1 {
		t.Fatalf("durable end notices=%d, want 1", got)
	}
}

func TestHubRosterWatchDelta(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	if err := jm.onHubRoster(id, rosterUpdate(1, true, rosterEntry("local:a", "new"))); err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubRoster(id, rosterUpdate(2, false, rosterEntry("local:b", "needs_you"))); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 2 || len(rosterFrameEntries(t, got[1].Frame)) != 2 || rosterFrameEntries(t, got[1].Frame)[1].Ref != "local:b" {
		t.Fatalf("delta deliveries=%+v", got)
	}
}

func TestHubRosterWatchActionableDeltaSameEntry(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	if err := jm.onHubRoster(id, rosterUpdate(1, true, rosterEntry("local:a", "new"))); err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubRoster(id, rosterUpdate(2, false, rosterEntry("local:a", "needs_you"))); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 2 || len(rosterFrameEntries(t, got[1].Frame)) != 1 || rosterFrameEntries(t, got[1].Frame)[0].Kind != "needs_you" {
		t.Fatalf("actionable delta deliveries=%+v", got)
	}
}

func TestHubRosterWatchDedup(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	if err := jm.onHubRoster(id, rosterUpdate(2, true, rosterEntry("local:a", "new"))); err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubRoster(id, rosterUpdate(2, false, rosterEntry("local:b", "error"))); err != nil {
		t.Fatal(err)
	}
	if got := rosterTestEvents(t, jm, id); len(got) != 1 {
		t.Fatalf("duplicate revision deliveries=%+v", got)
	}
}

func TestHubRosterWatchRebind(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	if err := jm.onHubRoster(id, rosterUpdate(10, true, rosterEntry("local:a", "new"), rosterEntry("local:gone", "idle"))); err != nil {
		t.Fatal(err)
	}
	next, err := jm.configureHubRosterWatch(context.Background(), "local:manager", "")
	if err != nil || next.WatchID != id {
		t.Fatalf("rebind config=%+v err=%v", next, err)
	}
	jm.resetHubRosterRevision(id)
	if err := jm.onHubRoster(id, rosterUpdate(1, true, rosterEntry("local:a", "new"), rosterEntry("local:b", "new"))); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 2 || len(rosterFrameEntries(t, got[1].Frame)) != 3 {
		t.Fatalf("rebind deliveries=%+v", got)
	}
	refs := map[string]string{}
	for _, entry := range rosterFrameEntries(t, got[1].Frame) {
		refs[entry.Ref] = entry.Kind
	}
	if refs["local:a"] != "new" || refs["local:b"] != "new" || refs["local:gone"] != "disappeared" || len(refs) != 3 {
		t.Fatalf("rebind changes=%+v", refs)
	}
}

func TestHubRosterWatchResync(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	if err := jm.onHubRoster(id, rosterUpdate(1, true, rosterEntry("local:a", "new"))); err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubRoster(id, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 2, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 2 || strings.Contains(got[1].Frame, "roster_events:") || strings.Contains(got[1].Frame, "local:a") {
		t.Fatalf("resync deliveries=%+v", got)
	}
	if err := jm.onHubRoster(id, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 4, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	if got := rosterTestEvents(t, jm, id); len(got) != 2 {
		t.Fatalf("repeated resync notices=%d, want one", len(got)-1)
	}
	if err := jm.onHubRoster(id, rosterUpdate(5, false, rosterEntry("local:b", "new"))); err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(id)
	baselineCleared := ok && cfg.rosterNeedsResync && cfg.rosterBaseline == nil
	jm.mu.Unlock()
	if !baselineCleared {
		t.Fatal("a partial delta rebuilt the roster baseline after resync")
	}
	if err := jm.onHubRoster(id, rosterUpdate(6, true, rosterEntry("local:restored", "new"))); err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	_, cfg, ok = jm.watchConfigByIDLocked(id)
	restored := ok && !cfg.rosterNeedsResync && len(cfg.rosterBaseline) == 1 && cfg.rosterBaseline["local:restored"].Ref == "local:restored"
	jm.mu.Unlock()
	if !restored {
		t.Fatal("initial snapshot did not replace baseline after resync")
	}
}

type rosterRecoveryClient struct {
	*managerSetupCancelClient
	streams    []chan appwire.SessionWatchUpdate
	onSecond   func()
	failSecond bool
}

type rosterConcurrentClient struct {
	*managerSetupCancelClient
	calls atomic.Int32
	watch func(int32) (<-chan appwire.SessionWatchUpdate, error)
}

func (c *rosterConcurrentClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return c.watch(c.calls.Add(1))
}

func TestHubRosterWatchConcurrentFailedReplacement(t *testing.T) {
	t.Parallel()
	testHubRosterConcurrentReplacement(t, true)
}

func TestHubRosterWatchConcurrentReplacementRevisionOwnership(t *testing.T) {
	t.Parallel()
	testHubRosterConcurrentReplacement(t, false)
}

func testHubRosterConcurrentReplacement(t *testing.T, failFirst bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
		jm := root.jobManager
		jm.enqueue = root.enqueueJobNotification
		old := make(chan appwire.SessionWatchUpdate, 1)
		delayed := make(chan appwire.SessionWatchUpdate, 1)
		winner := make(chan appwire.SessionWatchUpdate, 2)
		old <- rosterUpdate(50, true, rosterEntry("local:old", "new"))
		delayed <- rosterUpdate(1000, true, rosterEntry("local:rejected", "error"))
		winner <- rosterUpdate(1, true, rosterEntry("local:fresh", "new"))
		entered := make(chan struct{})
		release := make(chan struct{})
		unavailable := errors.New("scripted replacement failure")
		client := &rosterConcurrentClient{
			managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}},
			watch: func(call int32) (<-chan appwire.SessionWatchUpdate, error) {
				switch call {
				case 1:
					return old, nil
				case 2:
					close(entered)
					<-release
					if failFirst {
						return nil, unavailable
					}
					return delayed, nil
				case 3:
					return winner, nil
				default:
					return nil, fmt.Errorf("unexpected Watch call %d", call)
				}
			},
		}
		root.SetHubClient(client)
		args := map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}}
		if _, err := root.configureHubWatchRuntime(t.Context(), args); err != nil {
			t.Fatal(err)
		}
		firstResult := make(chan error, 1)
		go func() {
			_, err := root.configureHubWatchRuntime(t.Context(), args)
			firstResult <- err
		}()
		<-entered // The first replacement has joined the old consumer and opened Watch.
		secondResult := make(chan error, 1)
		go func() {
			_, err := root.configureHubWatchRuntime(t.Context(), args)
			secondResult <- err
		}()
		// Without serialization the second replacement finishes here, before the
		// delayed failure or revision-1000 snapshot can damage its revision-1 stream.
		// With serialization it is blocked on the replacement gate instead.
		synctest.Wait()
		close(release)
		if err := <-firstResult; (failFirst && !errors.Is(err, unavailable)) || (!failFirst && err != nil) {
			t.Fatalf("first replacement error=%v, scripted failure=%t", err, failFirst)
		}
		if err := <-secondResult; err != nil {
			t.Fatalf("winning replacement failed: %v", err)
		}
		synctest.Wait()
		jm.mu.Lock()
		cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.sessionID, Target: hubRosterWatchKey, SendTo: watch.Caller})
		live := cfg != nil
		fresh := live && cfg.rosterBound && cfg.rosterRevision == 1 && len(cfg.rosterBaseline) == 1 && cfg.rosterBaseline["local:fresh"].Ref == "local:fresh"
		jm.mu.Unlock()
		if !live {
			t.Fatal("failed concurrent replacement ended the successful replacement's watch")
		}
		if !fresh {
			t.Fatal("delayed concurrent replacement corrupted the winning revision-1 initial snapshot")
		}
		select {
		case <-cfg.rosterConsumerDone:
			t.Fatal("winning consumer stopped")
		default:
		}
		winner <- rosterUpdate(2, false, rosterEntry("local:later", "needs_you"))
		synctest.Wait()
		jm.mu.Lock()
		updated := cfg.rosterRevision == 2 && len(cfg.rosterBaseline) == 2 && cfg.rosterBaseline["local:later"].Ref == "local:later"
		jm.mu.Unlock()
		if !updated {
			t.Fatal("winning stream's revision-2 delta did not apply")
		}
		delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(delivered) != 1 {
			t.Fatalf("delivered frames=%d, want one accumulated frame", len(delivered))
		}
		found := false
		for _, entry := range rosterFrameEntries(t, delivered[0].Notification.WatchSendFrame) {
			found = found || entry.Ref == "local:later"
		}
		if !found {
			t.Fatal("winning stream's later update was not delivered")
		}
	})
}

func (c *rosterRecoveryClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	if len(c.streams) == 1 && c.onSecond != nil {
		c.onSecond()
	}
	if len(c.streams) == 1 && c.failSecond {
		return nil, errors.New("replacement unavailable")
	}
	stream := c.streams[0]
	c.streams = c.streams[1:]
	return stream, nil
}

func TestHubRosterWatchFailedReplacementEndsWatch(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	notified := make(chan delivery.JobNotification, 3)
	root.jobManager.enqueue = func(n delivery.JobNotification) { notified <- n }
	first := make(chan appwire.SessionWatchUpdate, 1)
	first <- rosterUpdate(10, true, rosterEntry("local:old", "new"))
	client := &rosterRecoveryClient{
		managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}},
		streams:                  []chan appwire.SessionWatchUpdate{first, make(chan appwire.SessionWatchUpdate)},
		failSecond:               true,
	}
	root.SetHubClient(client)
	args := map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}}
	if _, err := root.configureHubWatchRuntime(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	awaitWithin(t, 10*time.Second, "first snapshot", func() { <-notified })
	root.jobManager.mu.Lock()
	var id string
	var oldDone <-chan struct{}
	for cfg := range root.jobManager.watches.Values() {
		id, oldDone = cfg.watchID, cfg.rosterConsumerDone
	}
	root.jobManager.mu.Unlock()
	if oldDone == nil {
		t.Fatal("first consumer has no completion signal")
	}
	if _, err := root.configureHubWatchRuntime(t.Context(), args); err == nil {
		t.Fatal("replacement unexpectedly succeeded")
	}
	select {
	case <-oldDone:
	default:
		t.Fatal("replacement failed before the old consumer stopped")
	}
	if managerWatchActive(root.jobManager, id) {
		t.Fatal("failed replacement left a live roster watch without a consumer")
	}
	got := rosterTestEvents(t, root.jobManager, id)
	if len(got) != 2 || !got[1].EndNotice {
		t.Fatalf("failed replacement has no explicit terminal delivery: %+v", got)
	}
	var terminal delivery.JobNotification
	awaitWithin(t, 10*time.Second, "end notice", func() { terminal = <-notified })
	delivered, _, _ := root.filterDeliverableJobNotifications([]delivery.JobNotification{terminal})
	if len(delivered) != 1 || !delivered[0].Watch.state.EndNotice {
		t.Fatalf("failed replacement did not deliver its end notice: %+v", delivered)
	}
}

func TestHubRosterWatchReplacementAcceptsLowerRevision(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	notified := make(chan delivery.JobNotification, 4)
	root.jobManager.enqueue = func(n delivery.JobNotification) { notified <- n }
	first := make(chan appwire.SessionWatchUpdate, 1)
	second := make(chan appwire.SessionWatchUpdate, 2)
	first <- rosterUpdate(50, true, rosterEntry("local:old", "new"))
	second <- rosterUpdate(1, true, rosterEntry("local:fresh", "new"))
	client := &rosterRecoveryClient{
		managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}},
		streams:                  []chan appwire.SessionWatchUpdate{first, second},
	}
	root.SetHubClient(client)
	args := map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}}
	if _, err := root.configureHubWatchRuntime(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	awaitWithin(t, 10*time.Second, "first snapshot", func() { <-notified })
	if _, err := root.configureHubWatchRuntime(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	awaitWithin(t, 10*time.Second, "lower-revision fresh snapshot", func() { <-notified })
	second <- rosterUpdate(2, false, rosterEntry("local:later", "needs_you"))
	awaitWithin(t, 10*time.Second, "lower-revision delta", func() { <-notified })
	root.jobManager.mu.Lock()
	var fresh bool
	for cfg := range root.jobManager.watches.Values() {
		fresh = cfg.rosterBound && cfg.rosterRevision == 2 && !cfg.rosterNeedsResync && len(cfg.rosterBaseline) == 2 && cfg.rosterBaseline["local:fresh"].Ref == "local:fresh" && cfg.rosterBaseline["local:later"].Ref == "local:later"
	}
	root.jobManager.mu.Unlock()
	if !fresh {
		t.Fatal("lower-revision initial and delta did not replace the old baseline")
	}
}

func TestHubRosterWatchReregisterRecoversLiveSubscription(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	notified := make(chan delivery.JobNotification, 3)
	root.jobManager.enqueue = func(n delivery.JobNotification) { notified <- n }
	first := make(chan appwire.SessionWatchUpdate, 2)
	second := make(chan appwire.SessionWatchUpdate, 1)
	first <- rosterUpdate(1, true, rosterEntry("local:old", "new"))
	second <- rosterUpdate(1, true, rosterEntry("local:fresh", "new"))
	client := &rosterRecoveryClient{
		managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}},
		streams:                  []chan appwire.SessionWatchUpdate{first, second},
	}
	root.SetHubClient(client)
	args := map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}}
	if _, err := root.configureHubWatchRuntime(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	awaitWithin(t, 10*time.Second, "initial roster", func() {
		<-notified
	})
	root.jobManager.mu.Lock()
	var id string
	for cfg := range root.jobManager.watches.Values() {
		id = cfg.watchID
	}
	root.jobManager.mu.Unlock()
	if id == "" {
		t.Fatal("roster watch was not registered")
	}
	if err := root.jobManager.onHubRoster(id, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 2, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := root.configureHubWatchRuntime(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, root.jobManager, id)
	if len(got) != 3 || len(rosterFrameEntries(t, got[2].Frame)) != 1 || rosterFrameEntries(t, got[2].Frame)[0].Ref != "local:fresh" {
		t.Fatalf("re-registration did not deliver fresh initial snapshot: %+v", got)
	}
}

func TestHubRosterWatchRecoveryJoinsOldConsumerBeforeSnapshot(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	notified := make(chan delivery.JobNotification, 3)
	root.jobManager.enqueue = func(n delivery.JobNotification) { notified <- n }
	first := make(chan appwire.SessionWatchUpdate, 2)
	second := make(chan appwire.SessionWatchUpdate, 1)
	first <- rosterUpdate(1, true, rosterEntry("local:old", "new"))
	second <- rosterUpdate(3, true, rosterEntry("local:fresh", "new"))
	client := &rosterRecoveryClient{managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}}, streams: []chan appwire.SessionWatchUpdate{first, second}}
	root.SetHubClient(client)
	args := map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}}
	if _, err := root.configureHubWatchRuntime(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	awaitWithin(t, 10*time.Second, "first snapshot", func() { <-notified })
	root.jobManager.mu.Lock()
	var id string
	var oldDone <-chan struct{}
	for cfg := range root.jobManager.watches.Values() {
		id, oldDone = cfg.watchID, cfg.rosterConsumerDone
	}
	root.jobManager.mu.Unlock()
	if oldDone == nil {
		t.Fatal("first consumer has no completion signal")
	}
	if err := root.jobManager.onHubRoster(id, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 2, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	client.onSecond = func() {
		select {
		case <-oldDone:
		default:
			t.Fatal("new snapshot opened before old consumer stopped")
		}
		// Even a queued old-stream delta at a higher revision cannot race ahead.
		first <- rosterUpdate(100, false, rosterEntry("local:stale", "error"))
	}
	if _, err := root.configureHubWatchRuntime(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	root.jobManager.mu.Lock()
	_, cfg, ok := root.jobManager.watchConfigByIDLocked(id)
	recovered := ok && !cfg.rosterNeedsResync && cfg.rosterRevision == 3 && len(cfg.rosterBaseline) == 1 && cfg.rosterBaseline["local:fresh"].Ref == "local:fresh"
	root.jobManager.mu.Unlock()
	if !recovered {
		t.Fatal("old-stream delta overrode fresh initial snapshot")
	}
}

func TestHubRosterWatchLateResyncJoinsBeforeReplacementWatch(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	notified := make(chan delivery.JobNotification, 3)
	root.jobManager.enqueue = func(n delivery.JobNotification) { notified <- n }
	first := make(chan appwire.SessionWatchUpdate, 2)
	second := make(chan appwire.SessionWatchUpdate, 1)
	first <- rosterUpdate(1, true, rosterEntry("local:old", "new"))
	second <- rosterUpdate(3, true, rosterEntry("local:fresh", "new"))
	client := &rosterRecoveryClient{
		managerSetupCancelClient: &managerSetupCancelClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}},
		streams:                  []chan appwire.SessionWatchUpdate{first, second},
	}
	root.SetHubClient(client)
	args := map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}}
	if _, err := root.configureHubWatchRuntime(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	awaitWithin(t, 10*time.Second, "first snapshot", func() { <-notified })
	root.jobManager.mu.Lock()
	var id string
	var oldDone <-chan struct{}
	for cfg := range root.jobManager.watches.Values() {
		id, oldDone = cfg.watchID, cfg.rosterConsumerDone
	}
	root.jobManager.mu.Unlock()
	if oldDone == nil {
		t.Fatal("first consumer has no completion signal")
	}
	client.onSecond = func() {
		// This callback is after the early resync check, at the new Watch call.
		if err := root.jobManager.onHubRoster(id, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 2, Resync: true}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-oldDone:
		default:
			t.Fatal("late resync can race the still-running old consumer")
		}
		first <- rosterUpdate(100, false, rosterEntry("local:stale", "error"))
	}
	if _, err := root.configureHubWatchRuntime(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	root.jobManager.mu.Lock()
	_, cfg, ok := root.jobManager.watchConfigByIDLocked(id)
	recovered := ok && !cfg.rosterNeedsResync && cfg.rosterRevision == 3 && len(cfg.rosterBaseline) == 1 && cfg.rosterBaseline["local:fresh"].Ref == "local:fresh"
	root.jobManager.mu.Unlock()
	if !recovered {
		t.Fatal("late resync left the baseline cleared or let the old delta win")
	}
}

func TestHubRosterWatchLargeSnapshotKeepsEntries(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	want := rosterEntry("local:"+strings.Repeat("a", watch.TriggerMaxChars), "new")
	if err := jm.onHubRoster(id, rosterUpdate(1, true, want)); err != nil {
		t.Fatal(err)
	}
	got := rosterTestEvents(t, jm, id)
	if len(got) != 1 || len([]rune(got[0].TriggerReason)) > watch.TriggerMaxChars || len(rosterFrameEntries(t, got[0].Frame)) != 1 || rosterFrameEntries(t, got[0].Frame)[0].Ref != want.Ref {
		t.Fatalf("oversized snapshot notification=%+v", got)
	}
}

const testRosterSegmentRunes = 57344

const testRosterDroppedRefs = 64

func rosterJSONFieldForTest[T any](t *testing.T, fields map[string]json.RawMessage, key string) T {
	t.Helper()
	var value T
	if raw, ok := fields[key]; ok {
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("roster field %s: %v", key, err)
		}
	}
	return value
}

func rosterSegmentForTest(frame string) string {
	var out strings.Builder
	for line := range strings.SplitSeq(frame, "\n") {
		if strings.HasPrefix(line, "roster_") || strings.HasPrefix(line, "recovery: ") {
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	return out.String()
}

func rosterDropForTest(t *testing.T, frame string) (int, []string) {
	t.Helper()
	count, err := strconv.Atoi(rosterFrameField(frame, "roster_dropped: "))
	if err != nil {
		t.Fatalf("missing structured dropped count: %v", err)
	}
	var refs []string
	if err := json.Unmarshal([]byte(rosterFrameField(frame, "roster_dropped_refs: ")), &refs); err != nil {
		t.Fatal(err)
	}
	if len(refs) > testRosterDroppedRefs || len(refs) > count {
		t.Fatalf("dropped=%d refs=%d", count, len(refs))
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rosterFrameField(frame, "roster_recovery: ")), &fields); err != nil {
		t.Fatal(err)
	}
	recovery := struct {
		PerRef     []string
		SmallFleet string
		Unlisted   int
	}{
		PerRef:     rosterJSONFieldForTest[[]string](t, fields, "perRef"),
		SmallFleet: rosterJSONFieldForTest[string](t, fields, "smallFleet"),
		Unlisted:   rosterJSONFieldForTest[int](t, fields, "unlisted"),
	}
	if len(recovery.PerRef) != 2 || recovery.PerRef[0] != "job_status" || recovery.PerRef[1] != "read_transcript" || recovery.SmallFleet != "job_list" || recovery.Unlisted != count-len(refs) {
		t.Fatalf("recovery ladder=%+v", recovery)
	}
	return count, refs
}

func TestHubRosterSegmentBoundsWholeEntriesAndCoalescing(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	makeBatch := func(prefix string) []appwire.RosterEvent {
		rows := make([]appwire.RosterEvent, 180)
		for i := range rows {
			rows[i] = appwire.RosterEvent{Ref: fmt.Sprintf("remote:%s-%03d", prefix, i), ID: fmt.Sprintf("%s-%03d", prefix, i), Title: strings.Repeat("x", 500), Level: "needs_you", Kind: "needs_you"}
		}
		return rows
	}
	var inputDropped int
	var previousKept int
	var previous string
	for i, prefix := range []string{"a", "b", "c"} {
		rows := makeBatch(prefix)
		soloJM, soloID := rosterTestWatch(t)
		if err := soloJM.onHubRoster(soloID, rosterUpdate(1, i == 0, rows...)); err != nil {
			t.Fatal(err)
		}
		soloEvents := rosterTestEvents(t, soloJM, soloID)
		soloFrame := soloEvents[0].Frame
		soloDropped, _ := rosterDropForTest(t, soloFrame)
		soloKept := len(rosterFrameEntries(t, soloFrame))
		if err := jm.onHubRoster(id, rosterUpdate(uint64(i+1), i == 0, rows...)); err != nil {
			t.Fatal(err)
		}
		events := rosterTestEvents(t, jm, id)
		frame := events[len(events)-1].Frame
		if n := utf8.RuneCountInString(rosterSegmentForTest(frame)); n > testRosterSegmentRunes {
			t.Fatalf("batch %d segment=%d runes", i, n)
		}
		kept := rosterFrameEntries(t, frame)
		dropped, refs := rosterDropForTest(t, frame)
		if i == 0 {
			if dropped != len(rows)-len(kept) || len(refs) != testRosterDroppedRefs {
				t.Fatalf("first dropped=%d kept=%d refs=%d", dropped, len(kept), len(refs))
			}
		} else {
			// Every batch has disjoint refs. The already-truncated predecessor's
			// missing entries must remain counted beside this merge's own drops.
			wantDropped := inputDropped + soloDropped + previousKept + soloKept - len(kept)
			if dropped != wantDropped {
				t.Fatalf("merge dropped=%d want=%d", dropped, wantDropped)
			}
			if strings.Count(frame, "\nroster_recovery: ") != 1 {
				t.Fatal("merge did not preserve exactly one recovery field")
			}
		}
		if rosterFrameField(frame, "roster_resync: ") != "" {
			t.Fatal("truncation recovery falsely became authoritative resync")
		}
		if i > 0 && previous != "" {
			// The journal uses the real pending-send coalescer, not a test merger.
			found := false
			for _, row := range kept {
				if strings.HasPrefix(row.Ref, "remote:a-") {
					found = true
				}
			}
			if !found {
				t.Fatal("coalescing discarded the predecessor population")
			}
		}
		inputDropped = dropped
		previousKept = len(kept)
		previous = frame
	}
}

func TestHubRosterSegmentMeasuresCompositeEncodings(t *testing.T) {
	t.Parallel()
	for _, form := range []string{"fresh", "mutation"} {
		t.Run(form, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), nil)
			jm := root.jobManager
			jm.enqueue = root.enqueueJobNotification
			watch, err := jm.configureHubRosterWatch(t.Context(), "local:manager", "")
			if err != nil {
				t.Fatal(err)
			}
			id := watch.WatchID
			complete, truncated := false, true
			ask := appwire.AttentionEntry{Ref: "remote:asking-lane", RosterInstanceID: "instance-token", ID: "thread-token", Title: strings.Repeat("q", 200), Project: "/home/jesse/git/prime-radiant-inc/evener", Level: "needs_you", AskPending: true, AskBootGeneration: "100", AskRevision: 4, CompositeTotal: 11, CalllessCount: 2, AskPageable: true, PublishedAt: 1700000000123, PendingQuestion: &appwire.PendingQuestion{Question: strings.Repeat("q", 200), Options: []string{strings.Repeat("o", 80), strings.Repeat("p", 80)}, Count: 30, Complete: &complete, Truncated: &truncated}}
			for i := range 11 {
				turn := fmt.Sprintf("0123456789abcdefghijk%03d", i)
				if form == "mutation" {
					turn = fmt.Sprintf("turn_m%d", i)
				}
				ask.CompositeList = append(ask.CompositeList, appwire.PendingAskCall{TurnID: turn, CallID: fmt.Sprintf("call_%024d", i)})
			}
			ask.PendingQuestion.TurnID, ask.PendingQuestion.CallID = ask.CompositeList[0].TurnID, ask.CompositeList[0].CallID
			for _, population := range []int{32, 256} {
				rows := []appwire.RosterEvent{{AttentionEntry: ask, Kind: "needs_you"}}
				for i := 1; i < population; i++ {
					rows = append(rows, appwire.RosterEvent{Ref: fmt.Sprintf("local:%022d", i), ID: fmt.Sprintf("%022d", i), RosterInstanceID: fmt.Sprintf("%022d", i), Title: fmt.Sprintf("lane-%d", i), Project: "/home/jesse/git/prime-radiant-inc/evener", Level: "idle", PublishedAt: 1700000000123, Kind: "idle"})
				}
				if err := jm.onHubRoster(id, rosterUpdate(uint64(population), population == 32, rows...)); err != nil {
					t.Fatal(err)
				}
				events := rosterTestEvents(t, jm, id)
				frame := events[len(events)-1].Frame
				segment := rosterSegmentForTest(frame)
				body := strings.TrimSuffix(frame, segment)
				if n := utf8.RuneCountInString(segment); n > testRosterSegmentRunes {
					t.Fatalf("%d-row segment=%d", population, n)
				}
				if n := utf8.RuneCountInString(body); n > 4096 {
					t.Fatalf("body=%d runes", n)
				}
				var rawRows []map[string]json.RawMessage
				if err := json.Unmarshal([]byte(rosterFrameField(frame, "roster_events: ")), &rawRows); err != nil {
					t.Fatal(err)
				}
				encodedRows := make([]struct {
					CompositeList    []appwire.PendingAskCall
					CompositeTotal   int
					TruncatedList    bool
					ListReason       string
					CalllessCount    int
					RosterInstanceID string
					ID               string
				}, len(rawRows))
				for i, fields := range rawRows {
					encodedRows[i].CompositeList = rosterJSONFieldForTest[[]appwire.PendingAskCall](t, fields, "compositeList")
					encodedRows[i].CompositeTotal = rosterJSONFieldForTest[int](t, fields, "compositeTotal")
					encodedRows[i].TruncatedList = rosterJSONFieldForTest[bool](t, fields, "truncatedList")
					encodedRows[i].ListReason = rosterJSONFieldForTest[string](t, fields, "listReason")
					encodedRows[i].CalllessCount = rosterJSONFieldForTest[int](t, fields, "calllessCount")
					encodedRows[i].RosterInstanceID = rosterJSONFieldForTest[string](t, fields, "rosterInstanceId")
					encodedRows[i].ID = rosterJSONFieldForTest[string](t, fields, "threadId")
				}
				if len(encodedRows) == 0 || len(encodedRows[0].CompositeList) != 10 || encodedRows[0].CompositeTotal != 11 || !encodedRows[0].TruncatedList || encodedRows[0].ListReason != "pageable" || encodedRows[0].CalllessCount != 2 || encodedRows[0].RosterInstanceID != "instance-token" || encodedRows[0].ID != "thread-token" {
					t.Fatalf("asking payload=%+v", encodedRows)
				}
				for i, composite := range encodedRows[0].CompositeList {
					if composite != ask.CompositeList[i] {
						t.Fatalf("composite %d=%+v want=%+v", i, composite, ask.CompositeList[i])
					}
				}
				delivered, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
				if len(delivered) != 1 {
					t.Fatalf("model-visible deliveries=%d", len(delivered))
				}
				modelFrame := delivery.FormatJobNotificationBlock(delivered[0].Notification, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent)
				if rosterSegmentForTest(modelFrame) != segment {
					t.Fatal("notification formatting changed the bounded roster segment")
				}
				t.Logf("%s population=%d body=%d segment=%d fullFrameBytes=%d modelFrameBytes=%d kept=%d", form, population, utf8.RuneCountInString(body), utf8.RuneCountInString(segment), len([]byte(frame)), len([]byte(modelFrame)), len(encodedRows))
			}
		})
	}
}

func equalRosterEvent(a, b appwire.RosterEvent) bool {
	return a.Kind == b.Kind && appwire.EqualAttentionEntry(a.AttentionEntry, b.AttentionEntry)
}

func TestHubRosterWatchCarriesPendingAskSnapshot(t *testing.T) {
	t.Parallel()
	jm, id := rosterTestWatch(t)
	complete, truncated := false, true
	entry := appwire.AttentionEntry{Ref: "local:worker", ID: "thread-token", RosterInstanceID: "instance-token", Level: "needs_you", AskPending: true,
		PendingQuestion:   &appwire.PendingQuestion{Question: "q-token", Count: 3, TurnID: "turn-token", CallID: "call-token", Complete: &complete, Truncated: &truncated},
		AskBootGeneration: "boot-token", AskRevision: 4, CompositeList: []appwire.PendingAskCall{{TurnID: "turn-token", CallID: "call-token"}}, CompositeTotal: 2, CalllessCount: 1, AskPageable: true, PublishedAt: 1700000000123}
	if err := jm.onHubRoster(id, rosterUpdate(1, true, appwire.RosterEvent{AttentionEntry: entry, Kind: "needs_you"})); err != nil {
		t.Fatal(err)
	}
	sends := rosterTestEvents(t, jm, id)
	if len(sends) != 1 {
		t.Fatalf("pending sends=%d", len(sends))
	}
	rows := rosterFrameEntries(t, sends[0].Frame)
	if len(rows) != 1 || !appwire.EqualAttentionEntry(rows[0].AttentionEntry, entry) {
		t.Fatalf("frame lost ask snapshot: %+v", rows)
	}
}

func TestHubRosterLegacyCallListDeclaresUnavailableRemainder(t *testing.T) {
	t.Parallel()
	var calls []appwire.PendingAskCall
	for i := range appwire.MaxPendingAskComposites + 1 {
		calls = append(calls, appwire.PendingAskCall{TurnID: "turn-legacy", CallID: "call-" + strconv.Itoa(i)})
	}
	legacy := map[string]any{"version": 1, "instanceId": "instance-legacy", "revision": uint64(3), "calls": calls}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var pending appwire.PendingAskState
	if err := json.Unmarshal(raw, &pending); err != nil {
		t.Fatal(err)
	}
	if pending.CompositeTotal != 0 || pending.BootGeneration != "" || pending.CallsTruncated || len(pending.Calls) != appwire.MaxPendingAskComposites+1 {
		t.Fatalf("fixture is not a legacy complete list: %+v", pending)
	}
	jm, id := rosterTestWatch(t)
	entry := appwire.AttentionEntry{
		Ref: "remote:old-daemon", ID: "thread-legacy", RosterInstanceID: "instance-legacy",
		Level: "needs_you", AskPending: true, AskRevision: pending.Revision,
		PendingQuestion: &appwire.PendingQuestion{Question: "question-token", Count: 2 * len(pending.Calls)},
		CompositeList:   pending.Calls, CompositeTotal: pending.CompositeTotal,
	}
	if err := jm.onHubRoster(id, rosterUpdate(1, false, appwire.RosterEvent{AttentionEntry: entry, Kind: "needs_you"})); err != nil {
		t.Fatal(err)
	}
	sends := rosterTestEvents(t, jm, id)
	if len(sends) != 1 {
		t.Fatalf("roster sends=%d, want 1", len(sends))
	}
	rows := rosterFrameEntries(t, sends[0].Frame)
	var rawRows []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rosterFrameField(sends[0].Frame, "roster_events: ")), &rawRows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("roster rows=%d, want 1", len(rows))
	}
	got := struct {
		appwire.AttentionEntry
		TruncatedList bool
		ListReason    string
	}{rows[0].AttentionEntry, rosterJSONFieldForTest[bool](t, rawRows[0], "truncatedList"), rosterJSONFieldForTest[string](t, rawRows[0], "listReason")}
	if !reflect.DeepEqual(got.CompositeList, calls[:appwire.MaxPendingAskComposites]) || got.CompositeTotal != len(calls) || !got.TruncatedList || got.ListReason != "unavailable" || got.AskPageable {
		t.Errorf("legacy remainder lost: total=%d calls=%d truncated=%v reason=%q pageable=%v", got.CompositeTotal, len(got.CompositeList), got.TruncatedList, got.ListReason, got.AskPageable)
	}
	if len(entry.CompositeList) != len(calls) || entry.CompositeTotal != 0 {
		t.Errorf("frame changed its input: %+v", entry)
	}
}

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

func startProjectRoster(t *testing.T, a, b appwire.RosterEvent, fresh ...appwire.RosterEvent) (rosterRebindWatch, *projectWatchPeer) {
	t.Helper()
	root, peer := newProjectWatchSession(t, a.Ref)
	peer.setAllowed(b.Ref, true)
	for _, snapshot := range []appwire.SessionWatchUpdate{rosterUpdate(10, true, a, b), rosterUpdate(1, true, fresh...)} {
		stream := make(chan appwire.SessionWatchUpdate, 1)
		stream <- snapshot
		peer.streams <- stream
	}
	if _, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"scope": "top_level"}}); err != nil {
		t.Fatal(err)
	}
	id, _ := root.jobManager.rosterConsumer()
	t.Cleanup(func() { root.cancelHubWatch(id) })
	waitForTestSignal(t, peer.watches, "initial project roster subscription")
	synctest.Wait()
	return rosterRebindWatch{root: root, id: id}, peer
}

func filteredProjectRoster(t *testing.T, a, b appwire.RosterEvent, fresh ...appwire.RosterEvent) (rosterRebindWatch, *projectWatchPeer) {
	t.Helper()
	watch, peer := startProjectRoster(t, a, b, fresh...)
	peer.setAllowed(a.Ref, false)
	initial := rosterFrameNotification(t, watch.root)
	if entries := rosterFrameEntries(t, initial.Notification.WatchSendFrame); len(entries) != 1 || entries[0].Ref != b.Ref {
		t.Fatalf("queued initial delivered %+v after A left the project", entries)
	}
	if err := initial.Watch.settle(); err != nil {
		t.Fatal(err)
	}
	waitForTestSignal(t, peer.watches, "replacement project roster subscription")
	synctest.Wait()
	return watch, peer
}

func TestProjectManagerRosterWatchRecoversMissedDelta(t *testing.T) {
	t.Parallel()
	a, b := rosterEntry("local:a", "needs_you"), rosterEntry("remote:b", "needs_you")
	changed := a
	changed.Level, changed.Kind = "error", "error"
	missedDelta := func(t *testing.T, fresh ...appwire.RosterEvent) (rosterRebindWatch, *projectWatchPeer) {
		t.Helper()
		watch, peer := startProjectRoster(t, a, b, fresh...)
		root := watch.root
		initial := rosterFrameNotification(t, root)
		if rows := rosterFrameEntries(t, initial.Notification.WatchSendFrame); len(rows) != 2 {
			t.Fatalf("initial rows=%+v, want A and B", rows)
		}
		if err := initial.Watch.settle(); err != nil {
			t.Fatal(err)
		}
		if err := root.jobManager.onHubRoster(watch.id, rosterUpdate(11, false, changed)); err != nil {
			t.Fatal(err)
		}
		peer.failNext = true
		got, retry, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(got) != 0 || len(retry) != 1 {
			t.Errorf("unconfirmed delta: delivered=%d pending=%d", len(got), len(retry))
		}
		root.requeueJobNotifications(retry)
		return watch, peer
	}
	t.Run("departure before retry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			watch, peer := missedDelta(t, b)
			peer.setAllowed(a.Ref, false)
			<-time.After(2 * time.Second)
			synctest.Wait()
			root := watch.root
			if got, retry, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications()); len(got) != 0 || len(retry) != 0 {
				t.Fatalf("excluded delta: delivered=%d pending=%d", len(got), len(retry))
			}
			<-time.After(2 * time.Second)
			synctest.Wait()
			frame := rosterFrameNotification(t, root).Notification.WatchSendFrame
			if rows := rosterFrameEntries(t, frame); len(rows) != 1 || rows[0].Ref != b.Ref || rosterFrameField(frame, "roster_initial: ") == "" {
				t.Fatalf("replacement rows=%+v, want only B after A left", rows)
			}
		})
	})
	synctest.Test(t, func(t *testing.T) {
		watch, _ := missedDelta(t, changed, b)
		root := watch.root
		root.HubBindingChanged()
		synctest.Wait()
		<-time.After(2 * time.Second)
		synctest.Wait()
		recovered := rosterFrameNotification(t, root)
		frame := recovered.Notification.WatchSendFrame
		if rows := rosterFrameEntries(t, frame); len(rows) != 1 || !equalRosterEvent(rows[0], changed) || rosterFrameField(frame, "roster_initial: ") != "" {
			t.Fatalf("recovered rows=%+v, want only A's change=%+v", rows, changed)
		}
		watch.settleAndReset(t, recovered)
		if err := root.jobManager.onHubRoster(watch.id, rosterUpdate(1, true, changed, b)); err != nil {
			t.Fatal(err)
		}
		if got := root.drainJobNotifications(); len(got) != 0 {
			t.Fatalf("unchanged rebind queued %d notifications", len(got))
		}
	})
}

func TestProjectManagerRosterWatchRechecksQueuedEntriesAndReplacesScope(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a, b := rosterEntry("local:a", "idle"), rosterEntry("remote:b", "idle")
		watch, peer := filteredProjectRoster(t, a, b, b)
		if extra := watch.root.drainJobNotifications(); len(extra) != 0 || !watch.retains(b) || len(peer.ended) != 1 {
			t.Fatalf("confirmed exclusion: extra notifications=%d, closed streams=%d", len(extra), len(peer.ended))
		}
		peer.setAllowed(b.Ref, false)
		empty := watch.deliver(t, rosterUpdate(11, true))
		frame := empty.Notification.WatchSendFrame
		if rosterFrameField(frame, "roster_initial: ") == "" || len(rosterFrameEntries(t, frame)) != 0 || !watch.retains() {
			t.Errorf("scope loss did not replace the roster with an empty snapshot: %s", frame)
		}
		watch.settleAndReset(t, empty)
		peer.setAllowed(b.Ref, true)
		rebound := watch.deliver(t, rosterUpdate(1, true, b))
		frame = rebound.Notification.WatchSendFrame
		if entries := rosterFrameEntries(t, frame); rosterFrameField(frame, "roster_initial: ") == "" || len(entries) != 1 || entries[0].Ref != b.Ref || !watch.retains(b) {
			t.Fatalf("reconnect did not restore the scoped snapshot: %+v", entries)
		}
	})
}

func TestProjectManagerRosterWatchRebind(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a, b := rosterEntry("local:a", "idle"), rosterEntry("remote:b", "idle")
		watch, peer := filteredProjectRoster(t, a, b, b)
		root := watch.root
		root.jobManager.resetHubRosterRevision(watch.id)
		if err := root.jobManager.onHubRoster(watch.id, rosterUpdate(1, true, b)); err != nil {
			t.Fatal(err)
		}
		if got := root.drainJobNotifications(); len(got) != 0 {
			t.Fatalf("unchanged rebind queued %d notifications", len(got))
		}

		root.jobManager.resetHubRosterRevision(watch.id)
		b.RosterInstanceID = "replacement"
		cleared := watch.deliver(t, rosterUpdate(1, true, b))
		frame := cleared.Notification.WatchSendFrame
		if rows := rosterFrameEntries(t, frame); len(rows) != 1 || rows[0].Kind != "new" || rosterFrameField(frame, "roster_initial: ") != "" {
			t.Fatalf("Clear did not report just the new instance: %+v", rows)
		}
		if err := cleared.Watch.settle(); err != nil {
			t.Fatal(err)
		}

		// B leaves the project between queueing an update and delivering it.
		fresh := make(chan appwire.SessionWatchUpdate, 1)
		fresh <- rosterUpdate(1, true)
		peer.streams <- fresh
		b.Level, b.Kind = "error", "error"
		if err := root.jobManager.onHubRoster(watch.id, rosterUpdate(2, false, b)); err != nil {
			t.Fatal(err)
		}
		peer.setAllowed(b.Ref, false)
		if got, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications()); len(got) != 0 {
			t.Fatal("delivered a worker's delta after it left the project")
		}
		<-time.After(2 * time.Second)
		synctest.Wait()
		frame = rosterFrameNotification(t, root).Notification.WatchSendFrame
		if len(rosterFrameEntries(t, frame)) != 0 || rosterFrameField(frame, "roster_initial: ") == "" {
			t.Fatalf("previously visible worker not cleared: %s", frame)
		}
	})
}

func TestProjectManagerRosterWatchRecoversPartialDelivery(t *testing.T) {
	t.Parallel()
	t.Run("owner confirms deletion during recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, b := rosterEntry("local:a", "idle"), rosterEntry("remote:b", "idle")
			watch, peer := filteredProjectRoster(t, a, b, a, b)
			peer.deleted = a.Ref
			got, retry, _ := watch.root.filterDeliverableJobNotifications(watch.root.drainJobNotifications())
			if len(got) != 0 || len(retry) != 0 || !watch.root.jobManager.hubWatchPresent(watch.id) {
				t.Fatalf("deleted row: delivered=%d pending=%d", len(got), len(retry))
			}
		})
	})
	synctest.Test(t, func(t *testing.T) {
		a, b := rosterEntry("local:a", "idle"), rosterEntry("remote:b", "idle")
		// Neither stream has a delta: the producer always sees both workers.
		watch, peer := filteredProjectRoster(t, a, b, a, b)
		root := watch.root
		got, retry, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(got) != 0 || len(retry) != 1 {
			t.Fatalf("continued exclusion: delivered=%d pending=%d", len(got), len(retry))
		}
		root.requeueJobNotifications(retry)
		peer.setAllowed(a.Ref, true)
		<-time.After(2 * time.Second)
		synctest.Wait()
		n := rosterFrameNotification(t, root)
		frame := n.Notification.WatchSendFrame
		if entries := rosterFrameEntries(t, frame); len(entries) != 1 || entries[0].Ref != a.Ref || rosterFrameField(frame, "roster_initial: ") != "" {
			t.Fatalf("recovery delivered %+v, want only A as a delta", entries)
		}
		if err := n.Watch.settle(); err != nil {
			t.Fatal(err)
		}
		<-time.After(2 * time.Second)
		synctest.Wait()
		if extra := root.drainJobNotifications(); len(extra) != 0 || len(peer.ended) != 1 {
			t.Fatalf("unchanged roster: extra notifications=%d, closed streams=%d", len(extra), len(peer.ended))
		}
	})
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
		go root.consumeHubWatch(life, id, appwire.SessionWatchRequest{Scope: "top_level"}, "local:manager", "manager-instance", currentHubSignal(root), hubWatchStream{updates: updates}, rosterUpdate(1, true, a), done)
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
		go root.consumeHubWatch(base, id, appwire.SessionWatchRequest{Scope: "top_level"}, "local:manager", "manager-instance", binding, hubWatchStream{updates: updates}, rosterUpdate(1, true, a), done)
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
		go root.consumeHubWatch(base, id, appwire.SessionWatchRequest{Scope: "top_level"}, "local:manager", "manager-instance", currentHubSignal(root), hubWatchStream{updates: updates}, rosterUpdate(1, true, a), done)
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
		go root.consumeHubWatch(base, id, appwire.SessionWatchRequest{Scope: "top_level"}, "local:manager", "manager-instance", currentHubSignal(root), hubWatchStream{updates: updates}, rosterUpdate(1, true, a), done)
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

func TestProjectManagerWatchEndsOnConfirmedDeletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ref = "remote:worker"
		root, peer := newProjectWatchSession(t, ref)
		stream := make(chan appwire.SessionWatchUpdate, 1)
		snapshot := managerWatchSnapshot(ref, "worker", "1@worker")
		snapshot.Snapshot.Thread.Evener.AskPending = true
		stream <- snapshot
		peer.streams <- stream
		result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"question"}}})
		if err != nil {
			t.Fatal(err)
		}
		id := result.(tool.StateResult).State.(watch.ToolResult).WatchID
		defer root.cancelHubWatch(id)
		synctest.Wait()
		if root.peekNotifications() != 1 {
			t.Fatal("missing queued question")
		}
		peer.deleted = ref
		close(stream)
		synctest.Wait()
		if root.jobManager.hubWatchPresent(id) {
			t.Fatal("watch still registered after the owner confirmed deletion")
		}
		got, retry, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(got) != 1 || !got[0].Watch.state.EndNotice || len(retry) != 0 {
			t.Fatalf("expected only the watch end: deliveries=%d retries=%d", len(got), len(retry))
		}
	})
}

func TestProjectManagerWatchDropsQueuedActivity(t *testing.T) {
	t.Parallel()
	const ref = "remote:worker"
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager, cfg.ProjectManager = true, true })
	peer := &projectWatchPeer{allowed: map[string]bool{ref: true}}
	root.SetHubClient(peer)
	jm := root.jobManager
	jm.enqueue = root.enqueueJobNotification
	result, err := jm.configureHubWatch(ref, "instance", "generation", "local:manager", []string{"communicate"}, false)
	if err != nil {
		t.Fatal(err)
	}
	fire := func(entry string) {
		t.Helper()
		if err := jm.onHubObservation(result.WatchID, appwire.SessionWatchUpdate{
			Event: "communicate", Metadata: appwire.SessionObservationMetadata{
				Ref: ref, InstanceID: "instance", GenerationID: "generation", EntryID: entry, CausalKnown: true,
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	fire("before-regroup")
	queued := root.drainJobNotifications()
	if len(queued) == 0 {
		t.Fatal("observation was not queued")
	}
	peer.setAllowed(ref, false)
	got, retry, _ := root.filterDeliverableJobNotifications(queued)
	if len(got) != 0 || len(retry) != 0 || len(root.drainJobNotifications()) != 0 {
		t.Fatal("revoked activity or a diagnostic would wake the Manager")
	}
	var dropped bool
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend.Key.WatchID == result.WatchID {
			dropped = true
		}
	}
	if !dropped || !jm.hubWatchPresent(result.WatchID) {
		t.Fatal("drop did not retire just the queued frame")
	}
	peer.setAllowed(ref, true)
	fire("after-regroup")
	got, _, _ = root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(got) != 1 || got[0].Watch.state.Key.WatchID != result.WatchID {
		t.Fatal("new activity did not reach the same watch")
	}
}

// Only the consumer sees the exclusion. The hub has no change to report on
// the original stream, so only a fresh subscription can recover the question.
func TestProjectManagerWatchDeliversQuestionAfterMembershipExclusion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ref = "remote:worker"
		root, peer := newProjectWatchSession(t, ref)
		first := make(chan appwire.SessionWatchUpdate, 1)
		first <- managerWatchSnapshot(ref, "worker", "7@worker")
		peer.streams <- first
		snapshot := managerWatchSnapshot(ref, "worker", "7@worker")
		snapshot.Snapshot.Thread.Evener.AskPending = true
		snapshot.Snapshot.Thread.Evener.ActiveTurnID = "current"
		stream := make(chan appwire.SessionWatchUpdate, 1)
		stream <- snapshot
		peer.streams <- stream
		res, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"question"}}})
		if err != nil {
			t.Fatal(err)
		}
		id := res.(tool.StateResult).State.(watch.ToolResult).WatchID
		defer root.cancelHubWatch(id)
		synctest.Wait()

		peer.setAllowed(ref, false)
		first <- snapshot
		<-time.After(3 * time.Second)
		synctest.Wait()
		got, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(got) != 0 || len(peer.watches) != 1 {
			t.Fatalf("while excluded: deliveries=%d subscriptions=%d", len(got), len(peer.watches))
		}
		peer.setAllowed(ref, true)
		<-time.After(time.Second)
		synctest.Wait()
		got, _, _ = root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(got) != 1 || got[0].Watch.state.Key.WatchID != id || got[0].Watch.state.TriggerIdentity != "worker/7@worker/question:current:question" {
			t.Fatalf("recovered question deliveries=%d", len(got))
		}
		if err := got[0].Watch.settle(); err != nil {
			t.Fatal(err)
		}
		// A replay after delivery stays deduplicated.
		stream <- snapshot
		synctest.Wait()
		got, _, _ = root.filterDeliverableJobNotifications(root.drainJobNotifications())
		if len(got) != 0 {
			t.Fatalf("delivered question replayed %d times", len(got))
		}
	})
}

// With every: N, a queued Nth observation dropped before delivery by a
// membership exclusion or failed membership read is still owed once when the
// same generation's observation reappears. Its replay must not advance the
// throttle count as a new occurrence, and cadence for later observations stays
// unchanged. A live question uses the server-stamped pendingQuestionId, so it
// matches the snapshot that replays it after reentry, across an active-turn
// change, and without conflating a distinct same-turn question.
func TestProjectManagerWatchEveryPreservesCadenceAcrossMembershipLoss(t *testing.T) {
	for _, mode := range []string{"membership excluded", "membership read failed", "later observation interleaves", "live question and snapshot reentry"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const ref = "remote:worker"
				liveMode := mode == "live question and snapshot reentry"
				root, peer := newProjectWatchSession(t, ref)
				questions := map[string]struct {
					turn, call string
					revision   uint64
				}{
					"q1": {turn: "q1", call: "call-q1", revision: 1},
					"q2": {turn: "q2", call: "call-q2", revision: 2},
					"q3": {turn: "q3", call: "call-q3", revision: 3},
					"q4": {turn: "q2", call: "call-q4", revision: 4},
				}
				questionEvener := func(turn string) appwire.EvenerThread {
					question := questions[turn]
					return appwire.EvenerThread{
						Ref: ref, InstanceID: "worker", AskPending: true,
						PendingQuestion: &appwire.PendingQuestion{
							Question: "Question " + turn, Count: 1,
							TurnID: question.turn, CallID: question.call,
						},
						PendingAsk: &appwire.PendingAskState{Version: 1, Revision: question.revision},
					}
				}
				questionSnapshot := func(turn string) appwire.SessionWatchUpdate {
					snapshot := managerWatchSnapshot(ref, "worker", "7@worker")
					if liveMode {
						snapshot.Snapshot.Thread.Status = appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting}
						snapshot.Snapshot.Thread.Evener = questionEvener(turn)
					} else {
						snapshot.Snapshot.Thread.Evener.AskPending = true
						snapshot.Snapshot.Thread.Evener.ActiveTurnID = turn
					}
					return snapshot
				}
				liveQuestion := func(turn string) appwire.SessionWatchUpdate {
					evener := questionEvener(turn)
					askPending := true
					entryID := appwire.QuestionObservationEntryID(evener)
					notification := appwire.NotificationMessage(appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
						ThreadID: "worker", Ref: ref, Status: appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
						AskPending: &askPending, EndedTurnID: questions[turn].turn, PendingQuestionID: entryID,
					}).Notification
					return appwire.SessionWatchUpdate{
						Event:        "question",
						Notification: notification,
						Metadata: appwire.SessionObservationMetadata{
							Ref: ref, InstanceID: "worker", GenerationID: "7@worker",
							EntryID: entryID, CausalKnown: true,
						},
					}
				}
				expectedIdentity := func(turn string) string {
					if liveMode {
						return "worker/7@worker/" + appwire.QuestionObservationEntryID(questionEvener(turn)) + ":question"
					}
					return "worker/7@worker/question:" + turn + ":question"
				}
				first := make(chan appwire.SessionWatchUpdate, 16)
				first <- managerWatchSnapshot(ref, "worker", "7@worker")
				peer.streams <- first
				active := first
				second := make(chan appwire.SessionWatchUpdate, 4)
				second <- questionSnapshot("q2")
				peer.streams <- second
				res, err := root.configureHubWatchRuntime(t.Context(), map[string]any{
					"operation": "create",
					"hub":       map[string]any{"ref": ref, "events": []string{"question"}},
					"every":     float64(2),
				})
				if err != nil {
					t.Fatal(err)
				}
				id := res.(tool.StateResult).State.(watch.ToolResult).WatchID
				defer root.cancelHubWatch(id)
				synctest.Wait()

				deliver := func() []deliverableJobNotification {
					t.Helper()
					got, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
					for _, d := range got {
						if err := d.Watch.settle(); err != nil {
							t.Fatal(err)
						}
					}
					return got
				}
				observeSnapshot := func(turn string) {
					t.Helper()
					active <- questionSnapshot(turn)
					synctest.Wait()
				}
				observe := func(turn string) {
					t.Helper()
					if liveMode {
						active <- liveQuestion(turn)
						synctest.Wait()
						return
					}
					observeSnapshot(turn)
				}
				// q1 was the first selected observation: silent.
				observe("q1")
				if got := deliver(); len(got) != 0 {
					t.Fatalf("first observation delivered %d frames, want silent", len(got))
				}
				// q2 is the second: queued, then dropped before delivery.
				observe("q2")
				if mode == "later observation interleaves" {
					// q3 counts silently while q2 is still queued: dropping q2
					// must not disturb q3's place in the cadence.
					observe("q3")
				}
				if mode == "membership read failed" {
					peer.failNext = true
				} else {
					peer.setAllowed(ref, false)
				}
				if got := deliver(); len(got) != 0 {
					t.Fatalf("second observation delivered %d frames before recovery", len(got))
				}
				// Membership returns before the original stream notices the change.
				peer.setAllowed(ref, true)
				<-time.After(2 * time.Second)
				synctest.Wait()
				active = second
				// The same q2 observation delivers once after membership returns.
				got := deliver()
				gotIdentity := ""
				if len(got) == 1 {
					gotIdentity = got[0].Watch.state.TriggerIdentity
				}
				if len(got) != 1 || got[0].Watch.state.Key.WatchID != id || gotIdentity != expectedIdentity("q2") {
					t.Fatalf("recovered q2 deliveries=%d identity=%q want %q", len(got), gotIdentity, expectedIdentity("q2"))
				}
				// A replay of q2 after real settlement stays deduplicated, and
				// the deliberately suppressed q1 never replays from a snapshot.
				observeSnapshot("q2")
				observeSnapshot("q1")
				if liveMode {
					// The same pending ask under a later active turn is not a new
					// question, so it must not advance the throttle count.
					activeReplay := questionSnapshot("q2")
					activeReplay.Snapshot.Thread.Evener.ActiveTurnID = "later-turn"
					active <- activeReplay
					synctest.Wait()
				}
				if got := deliver(); len(got) != 0 {
					t.Fatalf("already seen replay delivered %d frames", len(got))
				}
				// Cadence continues unchanged: q3 silent, q4 delivers.
				if mode != "later observation interleaves" {
					observe("q3")
					if got := deliver(); len(got) != 0 {
						t.Fatalf("q3 delivered %d frames, want silent", len(got))
					}
				}
				observe("q4")
				got = deliver()
				gotIdentity = ""
				if len(got) == 1 {
					gotIdentity = got[0].Watch.state.TriggerIdentity
				}
				if len(got) != 1 || gotIdentity != expectedIdentity("q4") || expectedIdentity("q4") == expectedIdentity("q2") {
					t.Fatalf("q4 deliveries=%d identity=%q want %q", len(got), gotIdentity, expectedIdentity("q4"))
				}
				observeSnapshot("q4")
				if got := deliver(); len(got) != 0 {
					t.Fatalf("delivered q4 replayed %d frames", len(got))
				}
			})
		})
	}
}

// A binding outage must not end a watch whose connection comes back
// (job-control.md: a restored connection retains the watch). The watch stays
// armed through the outage here, and the completion observed on the restored
// connection still delivers.
func TestManagerWatchSurvivesBindingOutageUntilConnectionRestores(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   time.Millisecond,
		outageBudget: 5 * time.Second,
		capacity:     2,
	})
	root, base, jm, watchID := fx.root, fx.base, fx.jm, fx.watchID

	// Outage: the stream dies and every state read fails. The watch must keep
	// retrying through more failures than the old five-read limit, staying
	// armed for the whole outage window.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	for range 7 {
		select {
		case <-base.offlineReads:
		case <-time.After(hubWatchTestHangGuard):
			if !jm.hubWatchPresent(watchID) {
				t.Fatal("binding outage ended the watch before the connection restored; a restored connection must retain the watch")
			}
			t.Fatal("state reads stopped failing while the binding was still offline")
		}
	}
	if !jm.hubWatchPresent(watchID) {
		t.Fatal("binding outage ended the watch before the connection restored; a restored connection must retain the watch")
	}

	// Restore: the binding is reinstalled and answers again. The signal lands
	// before any state read can succeed against the restored binding, so no
	// retry can resolve against the old binding identity and end the watch as
	// an unexpected subscription end; the watch must re-anchor and still
	// complete on the terminal observation.
	second := make(chan appwire.SessionWatchUpdate, 4)
	second <- fx.snapshot
	base.streams <- second
	root.HubBindingChanged()
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()
	awaitWithin(t, hubWatchTestHangGuard, "rebind after connection restore", func() { <-base.watches })
	accepted := true
	terminal := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "terminal:A", TurnID: "A", CausalKnown: true, TerminalAccepted: &accepted, EndTurn: true, EndReason: "done"}
	second <- appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}

	awaitWithin(t, hubWatchTestHangGuard, "watch completion after outage recovery", func() { <-base.ended })
	if got := countWatchSends(t, jm, watchID, instance+"/"+generation+"/terminal:A:communicate:completed"); got != 1 {
		t.Fatalf("completion deliveries after outage recovery=%d, want 1", got)
	}
	if got := countWatchSends(t, jm, watchID, ref+"#interruption"); got != 0 {
		t.Fatalf("interruption notices across the in-budget outage=%d, want 0", got)
	}
}

// The outage budget's other half: a binding outage that outlasts the budget
// ends the watch durably with re-registration guidance, never an inferred
// verdict. The durable end notice is the one notice the loss delivers
// (job-control.md): the interruption frame stays silent, because recovery
// never succeeded.
func TestManagerWatchOutagePastBudgetEndsDurably(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   time.Millisecond,
		outageBudget: 50 * time.Millisecond,
		capacity:     1,
	})
	base, jm, watchID := fx.base, fx.jm, fx.watchID

	// The binding goes offline for the rest of the test; the outage outlasts
	// the 50ms budget, so connection recovery is exhausted.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	awaitWithin(t, hubWatchTestHangGuard, "durable end after the outage outlasted the budget", func() { <-base.ended })
	if jm.hubWatchPresent(watchID) {
		t.Fatal("outage past the budget left the watch armed")
	}
	if got := countWatchSends(t, jm, watchID, ref+"#interruption"); got != 0 {
		t.Fatalf("interruption notices for the exhausted episode=%d, want 0", got)
	}
	if got := countWatchSends(t, jm, watchID, ref+"#ended"); got != 1 {
		t.Fatalf("durable end notices=%d, want 1", got)
	}
}

// failingRebindClient answers State through the base fixture but fails every
// Watch re-subscribe after the first with a retryable unavailability: the
// hub-degraded shape where the Manager binding answers while the observation
// cannot.
type failingRebindClient struct {
	*managerRecoverClient
	attempts atomic.Int32
}

func (c *failingRebindClient) Watch(ctx context.Context, request appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	if c.attempts.Add(1) > 1 {
		return nil, appwire.Unavailable("watch subscription unavailable")
	}
	return c.managerRecoverClient.Watch(ctx, request)
}

// The outage budget bounds the whole recovery episode, not only failed state
// reads: a binding that answers State while its Watch re-subscribes keep
// failing with retryable errors must still end durably with the one
// re-register notice once the failures outlast the budget (job-control.md).
func TestManagerWatchRetryableRebindFailuresExhaustTheOutageBudget(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   time.Millisecond,
		outageBudget: 50 * time.Millisecond,
		capacity:     1,
		client: func(base *managerRecoverClient) SessionHubClient {
			return &failingRebindClient{managerRecoverClient: base}
		},
	})
	root, base, jm, watchID := fx.root, fx.base, fx.jm, fx.watchID

	// The stream dies with the binding briefly offline so the recovery loop is
	// observably running, then the binding answers State again while every
	// rebind attempt fails with the retryable unavailability.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	select {
	case <-base.offlineReads:
	case <-time.After(hubWatchTestHangGuard):
		t.Fatal("stream end did not reach the recovery loop")
	}
	root.HubBindingChanged()
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()

	// State reads now answer, so only the failing rebind attempts accrue
	// against the budget; past it the episode must end durably, with the
	// re-register notice as its one notice.
	awaitWithin(t, hubWatchTestHangGuard, "durable end after retryable rebind failures outlasted the budget", func() { <-base.ended })
	if jm.hubWatchPresent(watchID) {
		t.Fatal("retryable rebind failures past the budget left the watch armed")
	}
	if got := countWatchSends(t, jm, watchID, ref+"#interruption"); got != 0 {
		t.Fatalf("interruption notices across the exhausted episode=%d, want 0", got)
	}
	if got := countWatchSends(t, jm, watchID, ref+"#ended"); got != 1 {
		t.Fatalf("durable end notices=%d, want 1", got)
	}
}

// The outage budget's end decision must follow a fresh read, not a sleep: a
// binding that answers again inside the budget retains the watch even when its
// answer lands in the final backoff window, after the last scheduled read and
// before the deadline.
func TestManagerWatchBindingAnsweredInsideBudgetRetainsWatch(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   100 * time.Millisecond,
		outageBudget: 2500 * time.Millisecond,
		capacity:     2,
	})
	root, base, jm, watchID := fx.root, fx.base, fx.jm, fx.watchID

	// Outage. With the 100ms base the failed reads land at roughly 0, 100,
	// 300, 700 and 1500ms, and the next backoff would sleep well past the
	// 2.5s deadline.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	for range 5 {
		select {
		case <-base.offlineReads:
		case <-time.After(hubWatchTestHangGuard):
			t.Fatal("state reads stopped failing while the binding was still offline")
		}
	}
	// A rebind signal arrives now, while the binding is still down, so the
	// loop consumes it here and every later wakeup is the backoff timer's.
	second := make(chan appwire.SessionWatchUpdate, 4)
	second <- fx.snapshot
	base.streams <- second
	root.HubBindingChanged()
	// The binding answers again at roughly 1.7s: inside the budget, in the
	// window after the last scheduled read (about 1.5s) that the deadline-
	// capped backoff must still re-read, with margin for a loaded runner.
	time.Sleep(200 * time.Millisecond)
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()
	awaitWithin(t, hubWatchTestHangGuard, "rebind after the binding answered inside the budget", func() { <-base.watches })
	accepted := true
	terminal := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "terminal:A", TurnID: "A", CausalKnown: true, TerminalAccepted: &accepted, EndTurn: true, EndReason: "done"}
	second <- appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}
	awaitWithin(t, hubWatchTestHangGuard, "watch completion after in-budget recovery", func() { <-base.ended })
	if got := countWatchSends(t, jm, watchID, instance+"/"+generation+"/terminal:A:communicate:completed"); got != 1 {
		t.Fatalf("completion deliveries after in-budget recovery=%d, want 1", got)
	}
}

// flakyStateClient fails its first state read after the watch suspends, then
// answers normally. No rebind ever happens: only the watch's own retry moves it.
type flakyStateClient struct {
	*managerRecoverClient
	mu       sync.Mutex
	failures int
	failed   chan struct{}
}

func (c *flakyStateClient) State(ctx context.Context) (appwire.ManagerView, error) {
	c.mu.Lock()
	if c.failures > 0 {
		c.failures--
		c.mu.Unlock()
		select {
		case c.failed <- struct{}{}:
		default:
		}
		return appwire.ManagerView{}, appwire.Unavailable("temporarily overloaded")
	}
	c.mu.Unlock()
	return c.managerRecoverClient.State(ctx)
}

func (c *flakyStateClient) failNext(n int) {
	c.mu.Lock()
	c.failures = n
	c.mu.Unlock()
}

// TestManagerWatchResolvesTransientFailureWithoutRebind pins that one failed
// state read does not park a watch forever.
//
// The recovery loop waited only on a binding signal captured before the read.
// That signal fires on a rebind, not when a transient error clears, so a single
// two-second state timeout against an otherwise healthy connection left the
// watch suspended with nobody to notice. The loop's own "ended unexpectedly" arm
// is the right answer once the connection is proven healthy again; the defect
// was never resolving the question.
func TestManagerWatchResolvesTransientFailureWithoutRebind(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	ctx := t.Context()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.testOnly.hubWatchRetryDelay = time.Millisecond
	})
	first := make(chan appwire.SessionWatchUpdate, 1)
	first <- managerWatchSnapshot(ref, instance, generation)
	base := &managerRecoverClient{
		view:         appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		streams:      make(chan chan appwire.SessionWatchUpdate, 2),
		watches:      make(chan struct{}, 2),
		offlineReads: make(chan struct{}, 1),
		ended:        make(chan struct{}, 2),
	}
	base.streams <- first
	client := &flakyStateClient{managerRecoverClient: base, failed: make(chan struct{}, 1)}
	root.SetHubClient(client)
	result, err := root.configureHubWatchRuntime(ctx, map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"status"}}})
	if err != nil {
		t.Fatal(err)
	}
	<-base.watches

	// Drop the stream on a healthy connection, and make the first read of the
	// recovery loop fail. The connection stays up for everything after it.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(first)
	select {
	case <-base.offlineReads:
	case <-ctx.Done():
		t.Fatal("watch did not suspend")
	}
	// Queue the injected failure before the connection heals: a retry landing
	// between the two steps must still observe a failing read, and only the
	// read after that can prove the connection healthy again.
	client.failNext(1)
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()

	awaitWithin(t, hubWatchTestHangGuard, "transient failure observed by the retry", func() { <-client.failed })
	// The retry proves the connection healthy again, so the watch must resolve
	// into a durable end notice rather than staying suspended.
	awaitWithin(t, hubWatchTestHangGuard, "durable end after the transient failure", func() { <-base.ended })
	jm := root.jobManager
	noticed := false
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.TriggerIdentity == ref+"#ended" && event.WatchSend.EndNotice {
			noticed = true
		}
	}
	if !noticed {
		t.Fatalf("watch ended without a durable re-register notice: %+v", result)
	}
}

// A completed watch has no live subscription left to replay its terminal
// observation, so an uncertain project-membership read must retain its pending
// send for retry instead of dropping it. A confirmed exclusion still drops it.
func TestProjectManagerTerminalCompletionMembershipLookup(t *testing.T) {
	t.Parallel()
	const ref, instance, generation = "remote:worker", "worker-instance", "7@worker"
	const identity = "worker-instance/7@worker/terminal:A:communicate:completed"
	for _, tc := range []struct {
		name    string
		exclude bool
		deleted bool
	}{
		{name: "failed read retains pending until recovery"},
		{name: "confirmed exclusion drops pending", exclude: true},
		{name: "confirmed deletion drops pending", deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, peer := newProjectWatchSession(t, ref)
			result, err := root.jobManager.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
			if err != nil {
				t.Fatal(err)
			}
			accepted := true
			if err := root.jobManager.onHubObservation(result.WatchID, appwire.SessionWatchUpdate{
				Event: "communicate",
				Metadata: appwire.SessionObservationMetadata{
					Ref: ref, InstanceID: instance, GenerationID: generation,
					EntryID: "terminal:A", TurnID: "A", CausalKnown: true,
					TerminalAccepted: &accepted, EndTurn: true, EndReason: "done",
				},
			}); err != nil {
				t.Fatal(err)
			}
			if root.jobManager.hubWatchPresent(result.WatchID) {
				t.Fatal("accepted terminal observation did not end the watch")
			}
			countKind := func(kind jobstore.EventKind) int {
				t.Helper()
				count := 0
				for _, event := range loadJobStoreEvents(t, root.jobManager) {
					if event.Kind == kind && event.WatchSend != nil && event.WatchSend.Key.WatchID == result.WatchID {
						count++
					}
				}
				return count
			}
			requirePending := func(want int) {
				t.Helper()
				pending := root.jobManager.pendingWatchSendDeliveries()
				if len(pending) != want {
					t.Fatalf("pending sends = %d, want %d", len(pending), want)
				}
				if want == 1 && pending[0].state.TriggerIdentity != identity {
					t.Fatalf("pending send identity = %q, want %q", pending[0].state.TriggerIdentity, identity)
				}
			}
			requirePending(1)
			if tc.deleted {
				peer.deleted = ref
			} else if tc.exclude {
				peer.setAllowed(ref, false)
			} else {
				peer.failNext = true
			}
			got, retry, injected := root.filterDeliverableJobNotifications(root.drainJobNotifications())
			if len(got) != 0 || len(injected) != 0 {
				t.Fatalf("ineligible completion delivered got=%d injected=%d", len(got), len(injected))
			}
			if tc.exclude || tc.deleted {
				if len(retry) != 0 {
					t.Fatalf("excluded completion returned %d retries", len(retry))
				}
				requirePending(0)
				if dropped := countKind(jobstore.EventWatchSendDropped); dropped != 1 {
					t.Fatalf("excluded completion drops = %d, want 1", dropped)
				}
				peer.setAllowed(ref, true)
				peer.deleted = ""
				got, retry, injected = root.filterDeliverableJobNotifications(root.drainJobNotifications())
				if len(got) != 0 || len(retry) != 0 || len(injected) != 0 {
					t.Fatalf("dropped completion recovered: got=%d retry=%d injected=%d", len(got), len(retry), len(injected))
				}
				if delivered := countKind(jobstore.EventWatchSendDelivered); delivered != 0 {
					t.Fatalf("dropped completion delivered %d times", delivered)
				}
				if root.peekNotifications() != 0 {
					t.Fatal("confirmed exclusion queued a diagnostic notification")
				}
				return
			}
			requirePending(1)
			if dropped := countKind(jobstore.EventWatchSendDropped); dropped != 0 {
				t.Fatalf("uncertain completion drops = %d, want 0", dropped)
			}
			if root.peekNotifications() != 0 {
				t.Fatal("uncertain completion queued a diagnostic notification")
			}
			if len(retry) != 1 || retry[0].WatchSend == nil || retry[0].WatchSend.Key.WatchID != result.WatchID {
				t.Fatalf("uncertain completion retries = %#v, want its token once", retry)
			}
			// Another uncertain read keeps the same completion pending and
			// returns one retry token, not duplicate deliveries or notices.
			root.requeueJobNotifications(retry)
			peer.failNext = true
			got, retry, injected = root.filterDeliverableJobNotifications(root.drainJobNotifications())
			if len(got) != 0 || len(injected) != 0 || len(retry) != 1 {
				t.Fatalf("repeated uncertain read: got=%d retry=%d injected=%d", len(got), len(retry), len(injected))
			}
			requirePending(1)
			// Once membership is confirmed, the held token renders and settles once.
			root.requeueJobNotifications(retry)
			peer.setAllowed(ref, true)
			got, retry, injected = root.filterDeliverableJobNotifications(root.drainJobNotifications())
			if len(got) != 1 || len(retry) != 0 || len(injected) != 0 {
				t.Fatalf("recovered completion: got=%d retry=%d injected=%d", len(got), len(retry), len(injected))
			}
			if got[0].Watch.state.TriggerIdentity != identity || got[0].Notification.WatchSendFrame == "" {
				t.Fatalf("recovered completion = %+v", got[0].Watch.state)
			}
			if err := got[0].Watch.settle(); err != nil {
				t.Fatalf("settle recovered completion: %v", err)
			}
			requirePending(0)
			if delivered := countKind(jobstore.EventWatchSendDelivered); delivered != 1 {
				t.Fatalf("completion delivered records = %d, want 1", delivered)
			}
			if dropped := countKind(jobstore.EventWatchSendDropped); dropped != 0 {
				t.Fatalf("completion drops = %d, want 0", dropped)
			}
			if root.peekNotifications() != 0 {
				t.Fatal("recovered completion queued an extra notification")
			}
			if got, retry, injected = root.filterDeliverableJobNotifications(root.drainJobNotifications()); len(got)+len(retry)+len(injected) != 0 {
				t.Fatalf("settled completion replayed: got=%d retry=%d injected=%d", len(got), len(retry), len(injected))
			}
		})
	}
}

func TestHubWatchTerminalDeliverySurvivesPriorLastNoticeSettlement(t *testing.T) {
	t.Parallel()
	for _, terminal := range []string{"completion", "end"} {
		t.Run(terminal, func(t *testing.T) {
			jm := newHubWatchManager(t)
			watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "prior", CausalKnown: true}}); err != nil {
				t.Fatal(err)
			}
			pendingBefore := jm.pendingWatchSendDeliveries()
			if len(pendingBefore) == 0 {
				t.Fatal("prior watch config disappeared before terminal transition")
			}
			if len(pendingBefore) != 1 {
				t.Fatalf("prior pending notice count = %d, want 1", len(pendingBefore))
			}
			cfg := pendingBefore[0].cfg
			prior := pendingBefore[0].state

			detached := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseBoundary := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseBoundary()
			jm.testOnlyAfterHubWatchDetach = func() {
				close(detached)
				<-release
			}
			tokens := make(chan delivery.JobNotification, 1)
			jm.enqueue = func(n delivery.JobNotification) { tokens <- n }
			finished := make(chan error, 1)
			if terminal == "completion" {
				accepted := true
				go func() {
					finished <- jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "accepted-terminal", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &accepted}})
				}()
			} else {
				go func() { finished <- jm.endHubWatch(watch.WatchID, "target replaced; re-register", nil) }()
			}
			awaitWithin(t, 10*time.Second, "endHubWatch detachment boundary", func() { <-detached })
			finalPending := 0
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.DeliveryID != prior.DeliveryID {
					finalPending++
				}
			}
			if finalPending != 1 {
				t.Fatalf("durable terminal pending sends at detachment=%d, want 1", finalPending)
			}
			var finalState *jobstore.WatchSendState
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.DeliveryID != prior.DeliveryID {
					state := *event.WatchSend
					finalState = &state
				}
			}
			if terminal == "end" {
				if finalState == nil || !finalState.EndNotice || finalState.TriggerIdentity != "local:worker#ended" {
					t.Fatalf("terminal end state = %#v", finalState)
				}
			} else if finalState == nil || finalState.EndNotice || finalState.TriggerIdentity != "worker-instance/7@worker/accepted-terminal:status:completed" {
				t.Fatalf("terminal completion state = %#v", finalState)
			}
			frameFields := map[string]string{}
			for line := range strings.SplitSeq(finalState.Frame, "\n") {
				if key, value, ok := strings.Cut(line, ": "); ok {
					frameFields[key] = value
				}
			}
			if frameFields["watch_id"] != watch.WatchID || frameFields["delivery_id"] != finalState.DeliveryID || frameFields["job_id"] != finalState.TriggerIdentity || frameFields["trigger"] != finalState.TriggerReason {
				t.Fatalf("terminal frame identity fields = %#v, state = %#v", frameFields, finalState)
			}
			if err := jm.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			restored, err := newJobManagerWithStoreOpen(filepath.Dir(filepath.Dir(jm.dir)), jm.sessionID, func(delivery.JobNotification) {}, jobstore.OpenNoSync, jobstore.CreateOutputNoSync)
			if err != nil {
				t.Fatalf("reopen job manager at detachment boundary: %v", err)
			}
			jm.store = restored.store
			jm.appendEvent = restored.store.Append
			jm.appendEvents = restored.store.AppendBatch
			watches, err := restored.store.LoadWatches()
			if err != nil {
				t.Fatal(err)
			}
			if watches[watch.WatchID] == nil || watches[watch.WatchID].Active {
				t.Fatalf("reopened WatchCleared fold = %#v, want inactive record", watches[watch.WatchID])
			}
			for _, priorDelivery := range restored.pendingWatchSendDeliveries() {
				if priorDelivery.state.DeliveryID == prior.DeliveryID {
					if err := restored.settleWatchSendDelivered(priorDelivery.cfg, priorDelivery.state); err != nil {
						t.Fatalf("settle prior notice after reopen: %v", err)
					}
				}
			}
			pending := restored.pendingWatchSendDeliveries()
			if len(pending) != 1 || pending[0].state.Key.WatchID != watch.WatchID || pending[0].state.DeliveryID != finalState.DeliveryID {
				t.Fatalf("reopened terminal pending sends = %#v, want one final send", pending)
			}
			restoredToken := delivery.WatchSendToken{Key: finalState.Key, UpdateSeq: finalState.UpdateSeq, DeliveryID: finalState.DeliveryID}
			send, ok := restored.resolveWatchSendToken(&restoredToken)
			if !ok {
				t.Fatal("reopened terminal token did not resolve")
			}
			n := delivery.JobNotification{WatchSend: &restoredToken}
			if render, err := send.prepare(&n); err != nil || !render || n.WatchSendFrame != finalState.Frame {
				t.Fatalf("restored terminal frame = %q, want %q (render=%t err=%v)", n.WatchSendFrame, finalState.Frame, render, err)
			}
			if err := send.settle(); err != nil {
				t.Fatalf("drain restored terminal send: %v", err)
			}
			if pending := restored.pendingWatchSendDeliveries(); len(pending) != 0 {
				t.Fatalf("pending sends after restored delivery = %d, want 0", len(pending))
			}
			if _, ok := restored.resolveWatchSendToken(&restoredToken); ok {
				t.Fatal("restored terminal token resolved again after delivery")
			}
			delivered := 0
			for _, event := range loadJobStoreEvents(t, restored) {
				if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil && event.WatchSend.DeliveryID == finalState.DeliveryID {
					delivered++
				}
			}
			if delivered != 1 {
				t.Fatalf("restored terminal delivery records = %d, want 1", delivered)
			}
			if err := jm.settleWatchSendDelivered(cfg, prior); err != nil {
				releaseBoundary()
				t.Fatal(err)
			}
			releaseBoundary()
			awaitWithin(t, 10*time.Second, "endHubWatch final send recording", func() {
				if err := <-finished; err != nil {
					t.Errorf("endHubWatch: %v", err)
				}
			})
			jm.testOnlyAfterHubWatchDetach = nil

			var token delivery.JobNotification
			awaitWithin(t, 10*time.Second, "final caller wake token", func() { token = <-tokens })
			if token.WatchSend == nil {
				t.Fatalf("queued caller token has no watch send: %#v", token)
			}
			finals := 0
			for _, event := range loadJobStoreEvents(t, jm) {
				state := event.WatchSend
				if event.Kind != jobstore.EventWatchSendPending || state == nil {
					continue
				}
				if state.DeliveryID != token.WatchSend.DeliveryID || state.Key != token.WatchSend.Key || state.UpdateSeq != token.WatchSend.UpdateSeq || state.DeliveryID == prior.DeliveryID {
					continue
				}
				if state.EndNotice != (terminal == "end") {
					continue
				}
				if terminal == "completion" && state.TriggerIdentity != "worker-instance/7@worker/accepted-terminal:status:completed" {
					continue
				}
				finals++
			}
			if finals != 1 {
				t.Fatalf("durable %s notices=%d, want 1", terminal, finals)
			}
		})
	}
}

// A consumer that observes a completed watch ended must find its completion
// wake already queued. That ended row is the gate a directly driven Manager
// waits on before running the one notification turn that drains the completion
// receipt; publishing ended first let that turn drain only the preceding
// communicate token, so the receipt waited for a later turn only a serving loop
// would run.
func TestHubWatchCompletionWakeQueuedBeforeEndedPublished(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	tokens := make(chan delivery.JobNotification, 4)
	jm.enqueue = func(n delivery.JobNotification) { tokens <- n }
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	observation := func(entry string) appwire.SessionWatchUpdate {
		return appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: entry, TurnID: "turn-A", CausalKnown: true}}
	}
	if err := jm.onHubObservation(watch.WatchID, observation("prior")); err != nil {
		t.Fatal(err)
	}
	select {
	case prior := <-tokens:
		if prior.WatchSend == nil || prior.WatchSend.Key.WatchID != watch.WatchID {
			t.Fatalf("prior communicate wake = %#v", prior)
		}
	default:
		t.Fatal("prior communicate queued no wake")
	}

	atEnded := make(chan struct{})
	release := make(chan struct{})
	var atEndedOnce sync.Once
	var releaseOnce sync.Once
	releaseBoundary := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseBoundary()
	jm.testOnlyAfterHubWatchDetach = func() {
		atEndedOnce.Do(func() { close(atEnded) })
		<-release
	}
	defer func() { jm.testOnlyAfterHubWatchDetach = nil }()
	finished := make(chan error, 1)
	accepted := true
	terminal := observation("terminal")
	terminal.Metadata.EndTurn = true
	terminal.Metadata.EndReason = "done"
	terminal.Metadata.TerminalAccepted = &accepted
	go func() { finished <- jm.onHubObservation(watch.WatchID, terminal) }()
	awaitWithin(t, 10*time.Second, "completion ending its watch", func() { <-atEnded })

	page, err := root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", root.ID())})
	if err != nil {
		t.Fatal(err)
	}
	ended := false
	for _, row := range page.Watches {
		if row.Watch.ID == watch.WatchID {
			ended = row.State == appwire.SessionWatchStateEnded && !row.Watch.Active && row.Watch.EndReason == "completed"
		}
	}
	if !ended {
		t.Fatalf("watch was not published ended at the detach boundary: %+v", page.Watches)
	}
	var completion delivery.JobNotification
	select {
	case completion = <-tokens:
	default:
		t.Fatal("completed watch was published ended before its completion wake was queued")
	}
	if completion.WatchSend == nil || completion.WatchSend.Key.WatchID != watch.WatchID {
		t.Fatalf("completion wake = %#v", completion)
	}
	releaseBoundary()
	awaitWithin(t, hubWatchTestHangGuard, "completion watch end", func() {
		if err := <-finished; err != nil {
			t.Errorf("onHubObservation: %v", err)
		}
	})

	send, ok := jm.resolveWatchSendToken(completion.WatchSend)
	if !ok {
		t.Fatal("queued completion token did not resolve after the watch ended")
	}
	if err := send.settle(); err != nil {
		t.Fatalf("settle completion wake: %v", err)
	}
	identity := hubObservationIdentity(terminal.Metadata) + ":communicate:completed"
	receipts := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil && event.WatchSend.DeliveryID == completion.WatchSend.DeliveryID {
			if event.WatchSend.TriggerIdentity != identity {
				t.Fatalf("completion token identity = %q, want %q", event.WatchSend.TriggerIdentity, identity)
			}
			receipts++
		}
	}
	if receipts != 1 {
		t.Fatalf("completion receipts = %d, want 1", receipts)
	}
}

func TestHubWatchTerminalDeliverySurvivesSettlementBeforeTerminalPersistence(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "prior", CausalKnown: true}}); err != nil {
		t.Fatal(err)
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) == 0 {
		t.Fatal("prior watch config disappeared before terminal transition")
	}
	cfg := pending[0].cfg
	prior := pending[0].state

	// The last prior notice settles inside endHubWatch's window between
	// releasing the config lock and persisting the terminal send. The
	// terminal delivery must still record and end the watch instead of
	// being refused as no longer current and leaking an active watch with
	// no subscription and no end notice.
	jm.testOnlyBeforeTerminalWatchSend = func() {
		if err := jm.settleWatchSendDelivered(cfg, prior); err != nil {
			t.Errorf("settle prior notice in the terminal window: %v", err)
		}
	}
	defer func() { jm.testOnlyBeforeTerminalWatchSend = nil }()

	if err := jm.endHubWatch(watch.WatchID, "target replaced; re-register", nil); err != nil {
		t.Fatalf("endHubWatch with in-window prior settlement: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("watch stayed active after its terminal delivery")
	}
	ended := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.EndNotice {
			ended++
		}
	}
	if ended != 1 {
		t.Fatalf("durable terminal end notices = %d, want 1", ended)
	}
}

func TestHubWatchTerminalDeliveryAppendBatchFailureLeavesWatchActive(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "status", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "prior", CausalKnown: true}}); err != nil {
		t.Fatal(err)
	}
	appendErr := errors.New("append batch failure")
	tokens := make(chan delivery.JobNotification, 1)
	jm.enqueue = func(n delivery.JobNotification) { tokens <- n }
	jm.appendEvents = func([]jobstore.Event) error { return appendErr }
	if err := jm.endHubWatch(watch.WatchID, "target replaced", nil); !errors.Is(err, appendErr) {
		t.Fatalf("endHubWatch error = %v, want injected append failure", err)
	}
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchCleared && event.WatchID == watch.WatchID {
			t.Fatal("WatchCleared became durable after AppendBatch failure")
		}
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.EndNotice {
			t.Fatal("terminal delivery became durable after AppendBatch failure")
		}
	}
	if !managerWatchActive(jm, watch.WatchID) {
		t.Fatal("watch config was detached after AppendBatch failure")
	}
	select {
	case token := <-tokens:
		if token.WatchSend != nil && token.WatchSend.Key.ResolvedWatchedIdentity == "local:worker#ended" {
			t.Fatalf("terminal notification queued after AppendBatch failure: %#v", token)
		}
	default:
	}
}

func TestHubWatchTerminalDeliveryRunawayDropStillDetaches(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, true)
	if err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watch.WatchID)
	if !ok {
		jm.mu.Unlock()
		t.Fatal("watch config disappeared")
	}
	terminalSend := jm.watchSendSnapshot(cfg, "worker-instance/7@worker/terminal", "completed", events.SessionEvent{SessionID: jm.sessionID})
	terminalSend.fuseDepth = runawaySelfInfluenceDepth
	jm.mu.Unlock()
	var diagnostics []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { diagnostics = append(diagnostics, n) }
	if err := jm.endHubWatch(watch.WatchID, "completed", &terminalSend); err != nil {
		t.Fatalf("endHubWatch: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("in-memory watch remained active after durable terminal drop")
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatal(err)
	}
	if watches[watch.WatchID] == nil || watches[watch.WatchID].Active {
		t.Fatalf("folded watch = %#v, want cleared", watches[watch.WatchID])
	}
	sends, err := jm.store.LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	if len(sends.Pending) != 0 {
		t.Fatalf("pending terminal sends after runaway drop = %d, want 0", len(sends.Pending))
	}
	foundDrop := false
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.DiagnosticReason == "runaway" {
			foundDrop = true
		}
	}
	foundDiagnostic := false
	for _, diagnostic := range diagnostics {
		if diagnostic.OriginWatchID == watch.WatchID && diagnostic.WatchSend == nil {
			foundDiagnostic = true
		}
	}
	if !foundDrop || !foundDiagnostic {
		t.Fatalf("runaway drop recorded=%v, watch diagnostic=%v", foundDrop, foundDiagnostic)
	}
}
