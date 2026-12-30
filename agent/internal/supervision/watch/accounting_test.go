package watch

import (
	"strconv"
	"testing"
	"time"
)

func TestSendWatchConditionMarkersNameDeliveriesThatCanStillSettle(t *testing.T) {
	t.Parallel()
	var a Accounting
	// A busy receiver keeps one held frame and coalesces each new match
	// over the pending frame. Neither has settled yet.
	held := func(id string) bool { return id == "held" }
	a.TrackFrame("held", held)
	for i := range 10 {
		a.TrackFrame(strconv.Itoa(i), held)
	}
	if len(a.conditionFrames) != 2 {
		t.Fatalf("condition markers = %v, want held and latest", a.conditionFrames)
	}
	a.DiscardFrame("9")
	if _, ok := a.conditionFrames["held"]; !ok || len(a.conditionFrames) != 1 {
		t.Fatalf("after discard: %v", a.conditionFrames)
	}
}

func TestWatchBackstopReservedUntilSettlement(t *testing.T) {
	t.Parallel()
	var a Accounting
	now := time.Unix(10000, 0)
	for range 60 {
		if got := a.Notify(now, now); got != 0 {
			t.Fatalf("early notice: %d", got)
		}
	}
	pending := func(string) bool { return true }
	a.TrackFrame("first", pending)
	a.TrackFrame("second", pending)
	reads := 0
	clock := func() time.Time {
		reads++
		return now.Add(time.Duration(reads))
	}
	if got := a.FrameNotice("first", clock); got != 61 {
		t.Fatalf("first notice = %d", got)
	}
	if a.FrameNotice("second", clock) != 0 || a.FrameNotice("first", clock) != 61 || reads != 1 {
		t.Fatalf("reservation changed during retry, reads = %d", reads)
	}
	a.DiscardFrame("first")
	if got := a.FrameNotice("second", clock); got != 61 {
		t.Fatalf("replacement notice = %d", got)
	}
	a.SettleFrame("second", clock, func(string) bool { return false })
	if len(a.recentDeliveries) != 61 || reads != 4 || !a.lastBackstopNotice.Equal(now.Add(4)) {
		t.Fatalf("settled deliveries = %d, reads = %d, notice = %v", len(a.recentDeliveries), reads, a.lastBackstopNotice)
	}
	if got := a.Notify(now.Add(time.Hour), now.Add(time.Hour)); got != 0 || len(a.recentDeliveries) != 2 {
		t.Fatalf("at cutoff: notice = %d, deliveries = %d", got, len(a.recentDeliveries))
	}
	decision := now.Add(time.Hour + 4)
	delivered := decision.Add(time.Second)
	for range 59 {
		a.Notify(decision, delivered)
	}
	if got := a.Notify(decision, delivered); got != 61 || a.lastBackstopNotice != decision || a.recentDeliveries[60] != delivered {
		t.Fatalf("next window: notice = %d, decided = %v, deliveries = %v", got, a.lastBackstopNotice, a.recentDeliveries)
	}
}
