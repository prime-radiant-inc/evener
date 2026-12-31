package appserver

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestNotifierAssignsSequence(t *testing.T) {
	notifier := NewNotifier(10)
	first := notifier.Record("th_1", appwire.NotifyThreadStatusChanged, map[string]string{"threadId": "th_1"})
	second := notifier.Record("th_1", appwire.NotifyOverlayDelta, appwire.OverlayDeltaParams{ThreadID: "th_1", Delta: "hi"})

	if first.Seq != 1 || second.Seq != 2 {
		t.Fatalf("seqs=%d,%d", first.Seq, second.Seq)
	}
	if second.Notification.Method != appwire.NotifyOverlayDelta {
		t.Fatalf("method=%q", second.Notification.Method)
	}
}

func TestNotifierReplaysAfterCursor(t *testing.T) {
	notifier := NewNotifier(10)
	notifier.Record("th_1", appwire.NotifyThreadStatusChanged, nil)
	second := notifier.Record("th_1", appwire.NotifyOverlayDelta, nil)
	third := notifier.Record("th_2", appwire.NotifyThreadStatusChanged, nil)

	replayed := notifier.ReplayAfter(1, "th_1")
	if len(replayed) != 1 || replayed[0].Seq != second.Seq {
		t.Fatalf("replayed=%+v", replayed)
	}
	all := notifier.ReplayAfter(1, "")
	if len(all) != 2 || all[0].Seq != second.Seq || all[1].Seq != third.Seq {
		t.Fatalf("all=%+v", all)
	}
}

func TestNotifierKeepsOnlyTheNewestRecordsUpToItsLimit(t *testing.T) {
	notifier := NewNotifier(2)
	for range 3 {
		notifier.Record("th_1", appwire.NotifyThreadStatusChanged, nil)
	}

	replayed := notifier.ReplayAfter(0, "")
	if len(replayed) != 2 || replayed[0].Seq != 2 || replayed[1].Seq != 3 {
		t.Fatalf("replayed=%+v, want sequences 2 and 3", replayed)
	}
}

func TestNewNotifierDefaultsANonPositiveLimit(t *testing.T) {
	for _, limit := range []int{0, -5} {
		if n := NewNotifier(limit); n.limit != 1000 {
			t.Fatalf("NewNotifier(%d).limit = %d, want the default 1000", limit, n.limit)
		}
	}
}

func TestNotifierRingBoundsBackingArrayAndClearsEvictedSlots(t *testing.T) {
	large := NewNotifier(100_000)
	large.Record("th_1", appwire.NotifyThreadStatusChanged, nil)
	if got := cap(large.history); got >= 100_000 {
		t.Fatalf("after 1 record with limit 100000, cap(history) = %d, want lazy growth below limit", got)
	}

	const limit = 3
	notifier := NewNotifier(limit)
	for i := range 20 {
		threadID := "th_a"
		if i%2 == 1 {
			threadID = "th_b"
		}
		notifier.Record(threadID, appwire.NotifyOverlayDelta, appwire.OverlayDeltaParams{
			ThreadID: threadID,
			Delta:    string(rune('a' + i)),
		})
		if cap(notifier.history) > limit {
			t.Fatalf("after %d records, cap(history) = %d, want <= %d", i+1, cap(notifier.history), limit)
		}
	}
	if len(notifier.history) != limit {
		t.Fatalf("len(history) = %d, want %d", len(notifier.history), limit)
	}
	for slot, rec := range notifier.history {
		if rec.Seq < 18 || rec.Seq > 20 {
			t.Fatalf("backing slot %d retains evicted seq %d, want only 18..20", slot, rec.Seq)
		}
	}

	all := notifier.ReplayAfter(0, "")
	if len(all) != 3 || all[0].Seq != 18 || all[1].Seq != 19 || all[2].Seq != 20 {
		t.Fatalf("ReplayAfter(0, \"\") = %+v, want sequences 18, 19, 20", all)
	}
	after18 := notifier.ReplayAfter(18, "")
	if len(after18) != 2 || after18[0].Seq != 19 || after18[1].Seq != 20 {
		t.Fatalf("ReplayAfter(18, \"\") = %+v, want sequences 19, 20", after18)
	}
	onlyB := notifier.ReplayAfter(0, "th_b")
	if len(onlyB) != 2 || onlyB[0].Seq != 18 || onlyB[1].Seq != 20 {
		t.Fatalf("ReplayAfter(0, \"th_b\") = %+v, want sequences 18, 20", onlyB)
	}
	if got := notifier.CurrentSequence(); got != 20 {
		t.Fatalf("CurrentSequence() = %d, want 20", got)
	}
}
