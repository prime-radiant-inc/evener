package hub

import (
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
)

// localRosterEntryFixture is one confirmed local daemon as the source's entries
// view serves it.
func localRosterEntryFixture(id string, pid int) hubcore.LiveEntry {
	return hubcore.LiveEntry{
		Entry:     rendezvous.Entry{PID: pid, SessionID: id, ThreadID: id, Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:1/rpc"},
		SessionID: id,
		Status:    appwire.ThreadStatusIdle,
	}
}

// TestLocalRosterEntriesBuildOncePerPublication pins the fix's core claim: N
// readers inside one roster publication share ONE display-view build, and a
// publication installs a fresh one for the very next reader. The readers are
// the paths the hub serves from this view: thread/list, every forwarded local
// call's ref lookup, relay reservation and the session-tools reconcile.
func TestLocalRosterEntriesBuildOncePerPublication(t *testing.T) {
	roster := hubcore.NewRosterWithEntries(localRosterEntryFixture("a", 1), localRosterEntryFixture("b", 2))
	view := newLocalRosterEntriesView(roster)
	if got := len(view.get()); got != 2 {
		t.Fatalf("first read served %d entries, want 2", got)
	}
	if builds := view.builds; builds != 1 {
		t.Fatalf("first read built the entries %d times, want 1", builds)
	}
	for range 8 {
		if got := len(view.get()); got != 2 {
			t.Fatalf("later read served %d entries, want 2", got)
		}
	}
	if builds := view.builds; builds != 1 {
		t.Fatalf("8 later readers rebuilt the entries view (%d builds total), want the one build this publication made", builds)
	}
	// A confirmation published between full scans reaches the source's readers
	// on their very next read: sharing the build never delays a daemon's
	// appearance to the 5s tick.
	if err := roster.RefreshEntry(t.Context(), localRosterEntryFixture("c", 3).Entry); err != nil {
		t.Fatalf("confirm a spawned daemon: %v", err)
	}
	got := view.get()
	if len(got) != 3 {
		t.Fatalf("after a confirmation the view served %d entries, want 3", len(got))
	}
	if builds := view.builds; builds != 2 {
		t.Fatalf("the new publication left %d builds total, want the previous build plus one", builds)
	}
}

// TestLocalRosterEntriesReadersNeverSeeATornPublication races readers with
// confirmations landing between full scans. Every read is one publication's
// complete entry set, deduplicated by session, never a partially built one.
func TestLocalRosterEntriesReadersNeverSeeATornPublication(t *testing.T) {
	roster := hubcore.NewRosterWithEntries(localRosterEntryFixture("a", 1))
	view := newLocalRosterEntriesView(roster)
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				entries := view.get()
				seen := make(map[string]bool, len(entries))
				for _, entry := range entries {
					if entry.SessionID == "" && entry.Entry.ThreadID == "" {
						t.Error("a reader saw an entry with no session identity")
						return
					}
					id := entry.SessionID
					if id == "" {
						id = entry.Entry.ThreadID
					}
					if seen[id] {
						t.Error("a reader saw one session twice inside one publication")
						return
					}
					seen[id] = true
				}
			}
		})
	}
	for i := range 20 {
		if err := roster.RefreshEntry(t.Context(), localRosterEntryFixture(string(rune('b'+i)), 10+i).Entry); err != nil {
			t.Errorf("confirm daemon %d: %v", i, err)
			break
		}
	}
	stop.Store(true)
	wg.Wait()
}
