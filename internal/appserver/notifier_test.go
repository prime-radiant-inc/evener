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
