package agent

import (
	"context"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

func (f *stableWatchRuntimeFixture) bindWatchActivity(buffer int) {
	f.source.stream = newEventStream(buffer)
	f.sourceJM.emitWatchActivity = f.source.emitWatchActivity
}

// newWatchNoticeFixture is a stable watch whose source publishes activity on a
// buffered stream, with the registration's own notice already flushed and
// discarded.
func newWatchNoticeFixture(t *testing.T) *stableWatchRuntimeFixture {
	t.Helper()
	fixture := newStableWatchRuntimeFixture(t, nil)
	fixture.bindWatchActivity(64)
	fixture.sourceJM.publishWatchActivity()
	if got := takeWatchNotices(fixture); got != 1 {
		t.Fatalf("watch registration notices = %d, want 1", got)
	}
	return fixture
}

// takeWatchNotices empties the source's stream and returns how many watches
// invalidations for the receiver it held.
func takeWatchNotices(f *stableWatchRuntimeFixture) int {
	notices := 0
	for {
		select {
		case event := <-f.source.Events():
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

func TestWatchActivityRetriesCancelledReceiverOnce(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	f.bindWatchActivity(1)
	f.source.stream.authoritativeConsumer = true
	f.source.stream.queue <- events.New(events.HookStartData{})
	budget := publishCloseBudgetForTest(t, f.source, 30*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f.sourceJM.publishWatchActivityContext(ctx)
	if budget.Err() != nil {
		t.Fatal("watch publication waited for the close budget despite caller cancellation")
	}
	if got := takeWatchNotices(f); got != 0 {
		t.Fatalf("notices before the receiver drained = %d, want 0", got)
	}
	f.sourceJM.publishWatchActivity()
	if got := takeWatchNotices(f); got != 1 {
		t.Fatalf("notices after retry = %d, want 1", got)
	}
	f.sourceJM.publishWatchActivity()
	if got := takeWatchNotices(f); got != 0 {
		t.Fatalf("notices after successful retry = %d, want 0", got)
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
			page, err := fixture.root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", fixture.root.ID())})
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
		counted := cfg.accounting.Deliveries()
		jm.mu.Unlock()
		if journaled && counted == 0 {
			flushedInWindow = true
		}
		jm.publishWatchActivity()
		readOnNotice()
	}
	if _, err := jm.drainWatchSends(""); err != nil {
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
