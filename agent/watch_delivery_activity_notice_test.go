package agent

import (
	"context"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

// newWatchNoticeFixture is a stable watch whose source publishes activity on a
// buffered stream, with the registration's own notice already flushed and
// discarded.
func newWatchNoticeFixture(t *testing.T) *stableWatchRuntimeFixture {
	t.Helper()
	fixture := newStableWatchRuntimeFixture(t, nil)
	fixture.source.events = make(chan events.SessionEvent, 64)
	fixture.sourceJM.retirementOwner = fixture.source
	fixture.sourceJM.publishWatchActivity()
	takeWatchNotices(fixture)
	return fixture
}

// takeWatchNotices empties the source's stream and returns how many watches
// invalidations for the receiver it held.
func takeWatchNotices(f *stableWatchRuntimeFixture) int {
	notices := 0
	for {
		select {
		case event := <-f.source.events:
			payload, ok := event.Data.(events.SessionActivityChangedData)
			if ok && payload.ThreadID == f.root.ID() && payload.SessionID == f.root.ID() &&
				slices.Contains(payload.Resources, appwire.SessionActivityResourceWatches) {
				notices++
			}
		default:
			return notices
		}
	}
}

func TestWatchSendDeliveryPublishesOneNoticeAfterItIsCounted(t *testing.T) {
	t.Parallel()
	fixture := newWatchNoticeFixture(t)
	jm := fixture.sourceJM
	cfg := fixture.onlyWatchConfig(t)
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "delivery"})
	state := fixture.requireOnePending(t).state

	// counts holds the delivery count a reader saw as each notice arrived.
	var counts []int
	readOnNotice := func() {
		for range takeWatchNotices(fixture) {
			page, err := fixture.root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: encodeRef("", fixture.root.ID())})
			if err != nil || len(page.Watches) != 1 {
				t.Errorf("activity read on notice = %+v, error = %v", page, err)
				return
			}
			counts = append(counts, page.Watches[0].Watch.Deliveries)
		}
	}
	flushedInWindow := false
	jm.watchReceiptBoundary = func() {
		journaled := countExactWatchSendEvents(loadJobStoreEvents(t, jm), jobstore.EventWatchSendDelivered, state) == 1
		jm.mu.Lock()
		counted := cfg.deliveries
		jm.mu.Unlock()
		if journaled && counted == 0 {
			flushedInWindow = true
		}
		jm.publishWatchActivity()
		readOnNotice()
	}
	if _, err := fixture.source.drainJobManagerWatchSends(context.Background(), jm, ""); err != nil {
		t.Fatalf("deliver watch frame: %v", err)
	}
	readOnNotice()

	if !flushedInWindow {
		t.Fatal("no flush ran between the journaled delivery and its count")
	}
	if !slices.Equal(counts, []int{1}) {
		t.Fatalf("delivery count seen at each notice = %v, want one notice showing 1", counts)
	}
}

func TestWatchSendSettleWithoutLiveConfigPublishesOneNotice(t *testing.T) {
	t.Parallel()
	fixture := newWatchNoticeFixture(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "delivery"})
	state := fixture.requireOnePending(t).state
	takeWatchNotices(fixture)

	if err := jm.settleWatchSendDelivered(nil, state); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := takeWatchNotices(fixture); got != 1 {
		t.Fatalf("watches notices = %d, want 1", got)
	}
}

// A caller frame settled in memory, because the journal keeps refusing its
// delivered record, still publishes its count.
func TestWatchSendSettledInMemoryOnlyPublishesOneNotice(t *testing.T) {
	t.Parallel()
	fixture := newWatchNoticeFixture(t)
	jm := fixture.sourceJM
	cfg := fixture.onlyWatchConfig(t)
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "delivery"})
	state := fixture.requireOnePending(t).state
	takeWatchNotices(fixture)
	failAppendN(jm, jobstore.EventWatchSendDelivered, transcribedWatchSendSettleRetries)
	jm.noteWatchSendTranscribed(state.DeliveryID)

	for range transcribedWatchSendSettleRetries {
		if err := jm.settleTranscribedWatchSend(cfg, state); err == nil {
			t.Fatal("settle succeeded despite the refused delivered record")
		}
	}
	if got := takeWatchNotices(fixture); got != 1 {
		t.Fatalf("watches notices = %d, want 1", got)
	}
}
