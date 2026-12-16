package hubcore

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

// TestRosterListingLeavesNoSpareCapacityForAppends pins the shared listing's
// immutability at the caller that appends rows to Snapshot().Live: an append
// must copy, never write into the publication's backing array. Two PIDs naming
// one session leave the listing capacity to spare unless the builder clips it.
func TestRosterListingLeavesNoSpareCapacityForAppends(t *testing.T) {
	roster := NewRosterWithEntries(
		LiveEntry{Entry: rendezvous.Entry{PID: 1, SessionID: "a", ThreadID: "a"}, SessionID: "a"},
		LiveEntry{Entry: rendezvous.Entry{PID: 2, SessionID: "a", ThreadID: "a"}, SessionID: "a"},
	)
	live := roster.Snapshot().Live
	if len(live) != 1 {
		t.Fatalf("listing holds %d entries, want the one deduplicated session", len(live))
	}
	live = append(live, LiveEntry{SessionID: "first"})
	again := roster.Snapshot().Live
	again = append(again, LiveEntry{SessionID: "second"})
	if again[1].SessionID != "second" {
		t.Fatalf("this caller's own appended row = %q, want second", again[1].SessionID)
	}
	if live[1].SessionID != "first" {
		t.Fatalf("another caller's append overwrote the shared listing's spare capacity: %q", live[1].SessionID)
	}
}

// TestRosterReadersDoNotWriteUnderTheReadLock pins that concurrent readers -
// including the defensive-copy List - only read roster state. The race
// detector is the oracle: a reader that writes a roster field under the read
// lock races every other reader.
func TestRosterReadersDoNotWriteUnderTheReadLock(t *testing.T) {
	roster := NewRosterWithEntries(
		LiveEntry{Entry: rendezvous.Entry{PID: 1, SessionID: "a", ThreadID: "a"}, SessionID: "a"},
		LiveEntry{Entry: rendezvous.Entry{PID: 2, SessionID: "b", ThreadID: "b"}, SessionID: "b"},
	)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 25 {
				_ = roster.List()
				_ = roster.Listing()
				_ = roster.Snapshot()
			}
		})
	}
	wg.Wait()
}

// TestRosterListingIsOneBuildPerPublication pins the shared-listing contract:
// every reader of a publication derives from the one listing that publication
// installed, instead of rebuilding and re-cloning it per read. The readers
// named here are the navigation shape (Snapshot) and the shared list shape
// (Listing) the hub's thread-list, attention and relay paths take; the two
// must be the same storage, and eight later reads must not replace it.
func TestRosterListingIsOneBuildPerPublication(t *testing.T) {
	roster := NewRosterWithEntries(
		LiveEntry{Entry: rendezvous.Entry{PID: 1, SessionID: "a", ThreadID: "a"}, SessionID: "a", Status: appwire.ThreadStatusIdle},
		LiveEntry{Entry: rendezvous.Entry{PID: 2, SessionID: "b", ThreadID: "b"}, SessionID: "b", Status: appwire.ThreadStatusIdle},
	)
	listing := roster.Listing()
	snapshot := roster.Snapshot().Live
	if len(listing) != 2 || len(snapshot) != 2 {
		t.Fatalf("Listing() and Snapshot().Live returned %d and %d entries, want 2 each", len(listing), len(snapshot))
	}
	if &listing[0] != &snapshot[0] {
		t.Fatal("Listing and Snapshot answered with different storage, so they did not share the publication's listing")
	}
	for range 8 {
		again := roster.Listing()
		if len(again) != 2 {
			t.Fatalf("Listing() returned %d entries, want 2", len(again))
		}
		if &again[0] != &listing[0] {
			t.Fatal("Listing rebuilt the publication's listing between reads")
		}
		live := roster.Snapshot().Live
		if len(live) != 2 {
			t.Fatalf("Snapshot().Live returned %d entries, want 2", len(live))
		}
		if &live[0] != &snapshot[0] {
			t.Fatal("Snapshot rebuilt the publication's listing between reads")
		}
	}
}

// TestRosterListingSharesThePublication pins that Listing hands every reader
// the publication's own slice: one snapshot per refresh cycle, not one copy
// per reader.
func TestRosterListingSharesThePublication(t *testing.T) {
	roster := NewRosterWithEntries(
		LiveEntry{Entry: rendezvous.Entry{PID: 1, SessionID: "a", ThreadID: "a"}, SessionID: "a"},
	)
	first := roster.Listing()
	second := roster.Listing()
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("Listing() returned %d and %d entries, want 1 each", len(first), len(second))
	}
	if &first[0] != &second[0] {
		t.Fatal("two Listing reads in one publication returned different entry storage, so each reader rebuilt the listing")
	}
}

// TestRosterListingFollowsEveryPublication pins the freshness contract the
// shared listing must preserve: a confirmation published between full scans is
// visible to the very next reader, with no reference to the 5s tick. The
// roster refresh cadence and its probe pool are untouched by the sharing.
func TestRosterListingFollowsEveryPublication(t *testing.T) {
	roster := NewRosterWithEntries()
	if got := roster.Listing(); len(got) != 0 {
		t.Fatalf("fresh roster listed %d entries, want none", len(got))
	}
	first := rendezvous.Entry{PID: 1001, SessionID: "a", ThreadID: "a", Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:1/rpc"}
	if err := roster.RefreshEntry(t.Context(), first); err != nil {
		t.Fatalf("confirm first daemon: %v", err)
	}
	if got := roster.Listing(); len(got) != 1 || got[0].SessionID != "a" {
		t.Fatalf("after the first confirmation Listing() = %+v, want session a", got)
	}
	second := rendezvous.Entry{PID: 1002, SessionID: "b", ThreadID: "b", Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:2/rpc"}
	if err := roster.RefreshEntry(t.Context(), second); err != nil {
		t.Fatalf("confirm second daemon: %v", err)
	}
	if got := roster.Listing(); len(got) != 2 {
		t.Fatalf("after the second confirmation Listing() listed %d sessions, want 2", len(got))
	}
}

// sweepStatusProber answers every probe with the status the writer set before
// the pass, so one refresh publishes one status across every entry.
type sweepStatusProber struct{ status atomic.Value }

func (p *sweepStatusProber) Probe(e rendezvous.Entry) ProbeResult {
	return ProbeResult{SessionID: e.SessionID, Status: p.status.Load().(string), OK: true}
}

// TestRosterReadersNeverSeeATornPublication pins the concurrency contract of
// the shared listing: a reader racing a refresh sees one publication, never a
// mix of two. Each pass publishes one status for every session, so a torn read
// shows as a list holding both statuses.
func TestRosterReadersNeverSeeATornPublication(t *testing.T) {
	dir := t.TempDir()
	ids := []string{"a", "b", "c"}
	for i, id := range ids {
		writeRendezvous(t, dir, rendezvous.Entry{
			PID:       1000 + i,
			SessionID: id,
			ThreadID:  id,
			Protocol:  appwire.ProtocolVersion,
			Endpoint:  "ws://127.0.0.1:1/rpc",
		})
	}
	prober := &sweepStatusProber{}
	prober.status.Store(appwire.ThreadStatusIdle)
	roster := NewRoster(dir, prober)
	roster.Refresh()

	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				for _, list := range [][]LiveEntry{roster.Listing(), roster.Snapshot().Live} {
					if len(list) != len(ids) {
						t.Errorf("reader saw %d entries in one publication, want %d", len(list), len(ids))
						return
					}
					want := list[0].Status
					for _, entry := range list {
						if entry.Status != want {
							t.Errorf("reader saw a torn publication: statuses %q and %q together", want, entry.Status)
							return
						}
					}
				}
			}
		})
	}
	for i := range 40 {
		status := appwire.ThreadStatusIdle
		if i%2 == 1 {
			status = appwire.ThreadStatusActive
		}
		prober.status.Store(status)
		roster.Refresh()
	}
	stop.Store(true)
	wg.Wait()
}

// TestRosterHookRegistrationRacesWithPublication pins that hook registration
// synchronizes with the publication snapshot that reads those hooks. Under
// -race the setter and publication loops overlap without any happens-before
// between them; the final publications prove the last registered hooks win.
func TestRosterHookRegistrationRacesWithPublication(t *testing.T) {
	dir := t.TempDir()
	entry := rendezvous.Entry{
		PID:       1001,
		SessionID: "01HOOK",
		ThreadID:  "01HOOK",
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  "ws://127.0.0.1:1/rpc",
	}
	writeRendezvous(t, dir, entry)
	prober := &sweepStatusProber{}
	prober.status.Store(appwire.ThreadStatusIdle)
	roster := NewRoster(dir, prober)
	roster.Refresh()

	noopGone := func(LiveEntry) {}
	noopStatus := func(...string) {}
	noopChange := func() {}
	stop := make(chan struct{})
	var setters sync.WaitGroup
	setters.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			roster.SetOnSessionGone(noopGone)
			roster.SetOnStatusChange(noopStatus)
			roster.SetOnChange(noopChange)
		}
	})

	var publishers sync.WaitGroup
	publishers.Go(func() {
		for range 30 {
			roster.Refresh()
		}
	})
	publishers.Go(func() {
		for range 30 {
			_ = roster.RefreshEntry(context.Background(), entry)
		}
	})
	publishers.Wait()
	close(stop)
	setters.Wait()

	var gone, status, changed atomic.Int32
	roster.SetOnSessionGone(func(LiveEntry) { gone.Add(1) })
	roster.SetOnStatusChange(func(...string) { status.Add(1) })
	roster.SetOnChange(func() { changed.Add(1) })
	prober.status.Store(appwire.ThreadStatusActive)
	roster.Refresh()
	if err := os.Remove(filepath.Join(dir, "1001.json")); err != nil {
		t.Fatal(err)
	}
	roster.Refresh()
	if got := status.Load(); got != 1 {
		t.Fatalf("status hook fired %d times, want 1", got)
	}
	if got := gone.Load(); got != 1 {
		t.Fatalf("session-gone hook fired %d times, want 1", got)
	}
	if got := changed.Load(); got != 2 {
		t.Fatalf("change hook fired %d times, want 2", got)
	}
}
