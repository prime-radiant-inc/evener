package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"strconv"
	"strings"
	"sync"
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

func TestHubRosterWatchDeliveredFrame(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotification
	}})
	result, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	want := appwire.RosterEvent{Ref: "local:worker", Title: "A worker", Level: "needs_you", AskPending: true, ApprovalPending: true, NeedsResponse: true, Kind: "needs_you"}
	if err := jm.OnHubRoster(result.WatchID, rosterUpdate(1, true, want)); err != nil {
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

func TestHubRosterWatchPendingAppendFailureRecoversFullSnapshot(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotification
	}})
	result, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	a, b := rosterEntry("local:a", "new"), rosterEntry("local:b", "needs_you")
	if err := jm.OnHubRoster(result.WatchID, rosterUpdate(10, true, a)); err != nil {
		t.Fatal(err)
	}
	initial, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(initial) != 1 {
		t.Fatalf("initial delivered=%d, want one", len(initial))
	}
	if err := initial[0].Watch.Settle(); err != nil {
		t.Fatal(err)
	}
	appendFailure := errors.New("scripted roster pending append failure")
	failed := false
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(originalAppend func(jobstore.Event) error) func(jobstore.Event) error {
		return func(event jobstore.Event) error {
			if event.Kind == jobstore.EventWatchSendPending && !failed {
				failed = true
				return appendFailure
			}
			return originalAppend(event)
		}
	}})
	err = jm.OnHubRoster(result.WatchID, rosterUpdate(11, false, b))
	if !failed {
		t.Fatal("delta never attempted the pending append failure seam")
	}
	if !errors.Is(err, appendFailure) {
		t.Errorf("delta error=%v, want %v", err, appendFailure)
	}
	rs, ok := jm.TestSnapshot().RosterStates[result.WatchID]
	invalidated := ok && rs.BaselineNil && rs.NeedsResync && !rs.Bound && rs.Revision == 0
	if !invalidated {
		t.Error("failed pending append did not invalidate the baseline and reset the revision gate")
	}
	if got := rosterTestEvents(t, jm, result.WatchID); len(got) != 1 {
		t.Fatalf("failed delta persisted: pending events=%d, want only the initial", len(got))
	}
	root.drainJobNotifications() // Discard the persistence diagnostic before recovery.
	registration, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil || registration.WatchID != result.WatchID {
		t.Fatalf("recovery registration=%+v err=%v", registration, err)
	}
	if err := jm.OnHubRoster(result.WatchID, rosterUpdate(0, true, a, b)); err != nil {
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
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotification
	}})
	result, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.OnHubRoster(result.WatchID, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 1, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	notice, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
	if len(notice) != 1 || rosterFrameField(notice[0].Notification.WatchSendFrame, "roster_resync: ") != "true" {
		t.Fatalf("resync notice=%+v", notice)
	}
	if err := notice[0].Watch.Settle(); err != nil {
		t.Fatal(err)
	}
	if err := jm.OnHubRoster(result.WatchID, rosterUpdate(2, false, rosterEntry("local:stale", "new"))); err != nil {
		t.Fatal(err)
	}
	registration, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil || registration.WatchID != result.WatchID {
		t.Fatalf("recovery registration=%+v err=%v", registration, err)
	}
	jm.ResetHubRosterRevision(result.WatchID)
	if err := jm.OnHubRoster(result.WatchID, rosterUpdate(0, true)); err != nil {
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
			jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
				return root.enqueueJobNotification
			}})
			result, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
			if err != nil {
				t.Fatal(err)
			}
			if recovery {
				if err := jm.OnHubRoster(result.WatchID, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 1, Resync: true}}); err != nil {
					t.Fatal(err)
				}
				notice, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
				if len(notice) != 1 {
					t.Fatalf("resync delivered=%d, want one", len(notice))
				}
				if err := notice[0].Watch.Settle(); err != nil {
					t.Fatal(err)
				}
			}
			a, b := rosterEntry("local:a", "new"), rosterEntry("local:b", "needs_you")
			if err := jm.OnHubRoster(result.WatchID, rosterUpdate(2, true, a)); err != nil {
				t.Fatal(err)
			}
			if err := jm.OnHubRoster(result.WatchID, rosterUpdate(3, false, b)); err != nil {
				t.Fatal(err)
			}
			jm.ResetHubRosterRevision(result.WatchID)
			if err := jm.OnHubRoster(result.WatchID, rosterUpdate(0, true, a, b)); err != nil {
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
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotification
	}})
	result, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	entry := appwire.RosterEvent{ID: "before-clear", Ref: "local:worker", Level: "idle", Kind: "idle"}
	if err := jm.OnHubRoster(result.WatchID, rosterUpdate(1, true, entry)); err != nil {
		t.Fatal(err)
	}
	// Hold the initial frame pending while the broker's Clear replacement queues.
	entry.ID, entry.Kind = "after-clear", "new"
	if err := jm.OnHubRoster(result.WatchID, rosterUpdate(2, false, entry)); err != nil {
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
	rs, ok := jm.TestSnapshot().RosterStates[result.WatchID]
	retained := ok && rs.BaselineCount == 1 && appwire.EqualAttentionEntry(rs.Baseline[entry.Ref], entry.AttentionEntry)
	if !retained {
		t.Fatal("worker Clear lost the live workspace from the daemon baseline")
	}
}

func TestHubRosterWatchEmptyInitial(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	jm := root.jobManager
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotification
	}})
	result, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.OnHubRoster(result.WatchID, rosterUpdate(1, true)); err != nil {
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
	if err := delivered[0].Watch.Settle(); err != nil {
		t.Fatal(err)
	}
	jm.ResetHubRosterRevision(result.WatchID)
	if err := jm.OnHubRoster(result.WatchID, rosterUpdate(0, true)); err != nil {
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
			jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
				return root.enqueueJobNotification
			}})
			result, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := jm.OnHubRoster(result.WatchID, rosterUpdate(1, true, rosterEntry("local:gone", "new"))); err != nil {
				t.Fatal(err)
			}
			initial, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
			if len(initial) != 1 {
				t.Fatalf("initial delivered=%d, want one", len(initial))
			}
			if err := initial[0].Watch.Settle(); err != nil {
				t.Fatal(err)
			}
			if err := jm.OnHubRoster(result.WatchID, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 2, Resync: true}}); err != nil {
				t.Fatal(err)
			}
			rs, ok := jm.TestSnapshot().RosterStates[result.WatchID]
			cleared := ok && rs.NeedsResync && rs.BaselineNil
			if !cleared {
				t.Fatal("resync did not clear the old roster baseline")
			}
			if !queued {
				notice, _, _ := root.filterDeliverableJobNotifications(root.drainJobNotifications())
				if len(notice) != 1 || rosterFrameField(notice[0].Notification.WatchSendFrame, "roster_resync: ") != "true" {
					t.Fatalf("recovery notice=%+v", notice)
				}
				if err := notice[0].Watch.Settle(); err != nil {
					t.Fatal(err)
				}
			}
			jm.ResetHubRosterRevision(result.WatchID)
			if err := jm.OnHubRoster(result.WatchID, rosterUpdate(0, true)); err != nil {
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
			rs, ok = jm.TestSnapshot().RosterStates[result.WatchID]
			recovered := ok && !rs.NeedsResync && !rs.BaselineNil && rs.BaselineCount == 0
			if !recovered {
				t.Fatal("empty initial did not establish an authoritative empty baseline")
			}
		})
	}
}

func TestHubRosterWatchCoalescesUndeliveredChanges(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotification
	}})
	const note = "roster-coalesce-note-token"
	result, err := root.jobManager.ConfigureHubRosterWatch(t.Context(), "local:manager", note)
	if err != nil {
		t.Fatal(err)
	}
	a := rosterEntry("local:a", "new")
	b := rosterEntry("local:b", "needs_you")
	for i, entry := range []appwire.RosterEvent{a, b} {
		if err := root.jobManager.OnHubRoster(result.WatchID, rosterUpdate(uint64(i+1), i == 0, entry)); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := root.jobManager.Store().LoadWatchSends()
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
	if err := delivered[0].Watch.Settle(); err != nil {
		t.Fatal(err)
	}
	latest := rosterEntry("local:a", "error")
	if err := root.jobManager.OnHubRoster(result.WatchID, rosterUpdate(3, false, latest)); err != nil {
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
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotification
	}})
	note := strings.Repeat("x\n\n\n", 490)
	if _, err := watch.ParseHubOrdinary(map[string]any{"note": note}); err != nil {
		t.Fatal(err)
	}
	result, err := root.jobManager.ConfigureHubRosterWatch(t.Context(), "local:manager", note)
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
	if err := root.jobManager.OnHubRoster(result.WatchID, rosterUpdate(1, true, a)); err != nil {
		t.Fatal(err)
	}
	initial := rosterTestEvents(t, root.jobManager, result.WatchID)
	if err := root.jobManager.OnHubRoster(result.WatchID, rosterUpdate(2, false, b)); err != nil {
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
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotification
	}})
	result, err := root.jobManager.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := root.jobManager.OnHubRoster(result.WatchID, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 1, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	if err := root.jobManager.OnHubRoster(result.WatchID, rosterUpdate(2, false, rosterEntry("local:b", "new"))); err != nil {
		t.Fatal(err)
	}
	pending, err := root.jobManager.Store().LoadWatchSends()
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
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotification
	}})
	result, err := root.jobManager.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := root.jobManager.OnHubRoster(result.WatchID, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 1, Resync: true}}); err != nil {
		t.Fatal(err)
	}
	entries := make([]appwire.RosterEvent, 300)
	for i := range entries {
		entries[i] = rosterEntry(fmt.Sprintf("local:worker-%03d", i), "new")
	}
	if err := root.jobManager.OnHubRoster(result.WatchID, rosterUpdate(2, true, entries...)); err != nil {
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
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { notifications <- n }
	}})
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
	snap := root.jobManager.TestSnapshot()
	if snap.WatchCount != 1 {
		t.Fatalf("runtime registered watches=%d, want one", snap.WatchCount)
	}
	for _, rs := range snap.RosterStates {
		if rs.Revision != 1 || rs.Baseline["local:a"].Ref != "local:a" {
			t.Fatalf("runtime roster watch=%+v", rs)
		}
	}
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
			if !jm.HubWatchPresent(watchID) {
				t.Fatal("stream-end blip ended the roster watch before the binding restored")
			}
			t.Fatal("state reads stopped failing while the binding was still offline")
		}
	}
	if !jm.HubWatchPresent(watchID) {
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
	if got := countWatchSends(t, jm, watchID, jobmgr.HubRosterWatchKey+"#interruption"); got != 0 {
		t.Fatalf("interruption notices across the roster blip=%d, want 0", got)
	}
	if got := countWatchSends(t, jm, watchID, jobmgr.HubRosterWatchKey+"#ended"); got != 1 {
		t.Fatalf("durable end notices=%d, want 1", got)
	}
}

func testHubRosterConcurrentReplacement(t *testing.T, failFirst bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
		jm := root.jobManager
		jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
			return root.enqueueJobNotification
		}})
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
		var rs jobmgr.TestRosterWatchState
		var live bool
		for _, r := range jm.TestSnapshot().RosterStates {
			rs, live = r, true
		}
		fresh := live && rs.Bound && rs.Revision == 1 && rs.BaselineCount == 1 && rs.Baseline["local:fresh"].Ref == "local:fresh"
		if !live {
			t.Fatal("failed concurrent replacement ended the successful replacement's watch")
		}
		if !fresh {
			t.Fatal("delayed concurrent replacement corrupted the winning revision-1 initial snapshot")
		}
		select {
		case <-rs.ConsumerDone:
			t.Fatal("winning consumer stopped")
		default:
		}
		winner <- rosterUpdate(2, false, rosterEntry("local:later", "needs_you"))
		synctest.Wait()
		rs2 := jm.TestSnapshot().RosterStates[rs.WatchID]
		updated := rs2.Revision == 2 && rs2.BaselineCount == 2 && rs2.Baseline["local:later"].Ref == "local:later"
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

func TestHubRosterWatchFailedReplacementEndsWatch(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	notified := make(chan delivery.JobNotification, 3)
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { notified <- n }
	}})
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
	var id string
	var oldDone <-chan struct{}
	for _, rs := range root.jobManager.TestSnapshot().RosterStates {
		id, oldDone = rs.WatchID, rs.ConsumerDone
	}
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
	if len(delivered) != 1 || !delivered[0].Watch.State().EndNotice {
		t.Fatalf("failed replacement did not deliver its end notice: %+v", delivered)
	}
}

func TestHubRosterWatchReplacementAcceptsLowerRevision(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	notified := make(chan delivery.JobNotification, 4)
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { notified <- n }
	}})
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
	var fresh bool
	for _, rs := range root.jobManager.TestSnapshot().RosterStates {
		fresh = rs.Bound && rs.Revision == 2 && !rs.NeedsResync && rs.BaselineCount == 2 && rs.Baseline["local:fresh"].Ref == "local:fresh" && rs.Baseline["local:later"].Ref == "local:later"
	}
	if !fresh {
		t.Fatal("lower-revision initial and delta did not replace the old baseline")
	}
}

func TestHubRosterWatchReregisterRecoversLiveSubscription(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	notified := make(chan delivery.JobNotification, 3)
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { notified <- n }
	}})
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
	var id string
	for _, rs := range root.jobManager.TestSnapshot().RosterStates {
		id = rs.WatchID
	}
	if id == "" {
		t.Fatal("roster watch was not registered")
	}
	if err := root.jobManager.OnHubRoster(id, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 2, Resync: true}}); err != nil {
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
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { notified <- n }
	}})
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
	var id string
	var oldDone <-chan struct{}
	for _, rs := range root.jobManager.TestSnapshot().RosterStates {
		id, oldDone = rs.WatchID, rs.ConsumerDone
	}
	if oldDone == nil {
		t.Fatal("first consumer has no completion signal")
	}
	if err := root.jobManager.OnHubRoster(id, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 2, Resync: true}}); err != nil {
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
	rs, ok := root.jobManager.TestSnapshot().RosterStates[id]
	recovered := ok && !rs.NeedsResync && rs.Revision == 3 && rs.BaselineCount == 1 && rs.Baseline["local:fresh"].Ref == "local:fresh"
	if !recovered {
		t.Fatal("old-stream delta overrode fresh initial snapshot")
	}
}

func TestHubRosterWatchLateResyncJoinsBeforeReplacementWatch(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	notified := make(chan delivery.JobNotification, 3)
	root.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { notified <- n }
	}})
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
	var id string
	var oldDone <-chan struct{}
	for _, rs := range root.jobManager.TestSnapshot().RosterStates {
		id, oldDone = rs.WatchID, rs.ConsumerDone
	}
	if oldDone == nil {
		t.Fatal("first consumer has no completion signal")
	}
	client.onSecond = func() {
		// This callback is after the early resync check, at the new Watch call.
		if err := root.jobManager.OnHubRoster(id, appwire.SessionWatchUpdate{Roster: &appwire.SessionRosterUpdate{Revision: 2, Resync: true}}); err != nil {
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
	rs, ok := root.jobManager.TestSnapshot().RosterStates[id]
	recovered := ok && !rs.NeedsResync && rs.Revision == 3 && rs.BaselineCount == 1 && rs.Baseline["local:fresh"].Ref == "local:fresh"
	if !recovered {
		t.Fatal("late resync left the baseline cleared or let the old delta win")
	}
}

func TestHubRosterSegmentMeasuresCompositeEncodings(t *testing.T) {
	t.Parallel()
	for _, form := range []string{"fresh", "mutation"} {
		t.Run(form, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), nil)
			jm := root.jobManager
			jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
				return root.enqueueJobNotification
			}})
			watch, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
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
				if err := jm.OnHubRoster(id, rosterUpdate(uint64(population), population == 32, rows...)); err != nil {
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
func newRosterWatchRoot(t *testing.T, configure func(*SessionConfig)) (*Session, *jobmgr.Manager, string) {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), configure)
	jm := root.jobManager
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return root.enqueueJobNotification
	}})
	result, err := jm.ConfigureHubRosterWatch(t.Context(), "local:manager", "")
	if err != nil {
		t.Fatal(err)
	}
	return root, jm, result.WatchID
}

// rosterDeliveryFixture registers a top-level roster watch that already
// reported one worker, and leaves exactly one frame pending for the caller to
// settle before the reconnect.
func rosterDeliveryFixture(t *testing.T) (*Session, *jobmgr.Manager, string, appwire.RosterEvent, appwire.RosterEvent) {
	t.Helper()
	root, jm, id := newRosterWatchRoot(t, func(cfg *SessionConfig) { cfg.Manager = true })
	a := rosterEntry("local:a", "idle")
	b := rosterEntry("local:b", "idle")
	if err := jm.OnHubRoster(id, rosterUpdate(1, true, a)); err != nil {
		t.Fatal(err)
	}
	initial := rosterFrameNotification(t, root)
	if err := initial.Watch.Settle(); err != nil {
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

func (w rosterRebindWatch) deliver(t *testing.T, update appwire.SessionWatchUpdate) deliverableJobNotification {
	t.Helper()
	if err := w.root.jobManager.OnHubRoster(w.id, update); err != nil {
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
	if err := initial.Watch.Settle(); err != nil {
		t.Fatal(err)
	}
	w.root.jobManager.ResetHubRosterRevision(w.id)
}

func (w rosterRebindWatch) retains(want ...appwire.RosterEvent) bool {
	rs, ok := w.root.jobManager.TestSnapshot().RosterStates[w.id]
	if !ok || rs.BaselineCount != len(want) {
		return false
	}
	for _, entry := range want {
		if !appwire.EqualAttentionEntry(rs.Baseline[entry.Ref], entry.AttentionEntry) {
			return false
		}
	}
	return true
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
		rs, live := jm.TestSnapshot().RosterStates[id]
		retained := live && rs.BaselineCount == 1 && appwire.EqualAttentionEntry(rs.Baseline[a.Ref], a.AttentionEntry)
		if !retained {
			t.Fatal("a superseded consumer ended the durable roster watch")
		}
		jm.ResetHubRosterRevision(id)
		if err := jm.OnHubRoster(id, rosterUpdate(2, true, a, b)); err != nil {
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
		rs, live := jm.TestSnapshot().RosterStates[id]
		retained := live && rs.BaselineCount == 2 && appwire.EqualAttentionEntry(rs.Baseline[b.Ref], b.AttentionEntry)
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
		rs, live := jm.TestSnapshot().RosterStates[id]
		retained := live && rs.BaselineCount == 1 && appwire.EqualAttentionEntry(rs.Baseline[a.Ref], a.AttentionEntry)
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
		rs, live := jm.TestSnapshot().RosterStates[id]
		retained := live && rs.BaselineCount == 2 && appwire.EqualAttentionEntry(rs.Baseline[b.Ref], b.AttentionEntry)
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

func rosterTestEvents(t *testing.T, jm *jobmgr.Manager, id string) []jobstore.WatchSendState {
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

const testRosterSegmentRunes = 57344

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

func equalRosterEvent(a, b appwire.RosterEvent) bool {
	return a.Kind == b.Kind && appwire.EqualAttentionEntry(a.AttentionEntry, b.AttentionEntry)
}

// supersededContext reports cancellation without making Done ready, so the
// closed replacement subscription below is the only ready select case. A real
// cancellation readies both, and select may land on either; this pins the
// branch under test.
type supersededContext struct {
	context.Context
	canceled atomic.Bool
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
