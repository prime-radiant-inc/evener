package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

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
