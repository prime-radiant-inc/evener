//go:build linux || darwin

package hubcore

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/rendezvous"
)

func TestTranscriptReservationCatalog(t *testing.T) {
	meta := schema.SessionMeta{ID: "01J00000000000000000000000", Revision: 1}
	entry := NewPastEntryFromMeta(meta, t.TempDir())
	index := NewPastIndex("")
	index.byID = map[string]PastEntry{meta.ID: entry}
	members := []PastEntry{entry}
	if !index.TryCurrentTranscriptFamily(members) {
		t.Fatal("rejected an installed family")
	}
	index.mu.Lock()
	busy := index.TryCurrentTranscriptFamily(members)
	index.mu.Unlock()
	if busy || index.TryCurrentTranscriptFamily([]PastEntry{entry, {}}) ||
		index.TryCurrentTranscriptFamily([]PastEntry{NewDerivedPastEntry(meta, entry.StateDir)}) ||
		index.TryCurrentTranscriptFamily([]PastEntry{NewPastEntryFromMeta(meta, t.TempDir())}) {
		t.Fatal("accepted a busy index, missing or derived record, or moved family")
	}
	meta.Revision++
	index.UpdateMeta(meta.ID, meta)
	if index.TryCurrentTranscriptFamily(members) {
		t.Fatal("accepted a superseded member")
	}
}

func TestTranscriptReservationBusyState(t *testing.T) {
	const id = "01J00000000000000000000000"
	locks := NewResumeLocks()
	roster := NewRosterWithEntries()
	deletions, err := NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{id: true}
	locks.mu.Lock()
	if _, ok := locks.TryReserveInactive(id); ok {
		t.Fatal("accepted busy resume registry")
	}
	locks.mu.Unlock()
	release, ok := locks.TryReserveInactive(id)
	if !ok || locks.For(id).TryLock() {
		t.Fatal("registry contention leaked or bypassed resume token")
	}
	roster.mu.Lock()
	if _, ok := roster.TryOwnershipSnapshot(); ok {
		t.Fatal("accepted busy roster")
	}
	roster.mu.Unlock()
	deletions.mu.Lock()
	if deletions.TryUndeleted(ids) || deletions.TryDeleted(id) {
		t.Fatal("accepted busy deletion store")
	}
	deletions.mu.Unlock()
	locks.mu.Lock()
	release()
	locks.mu.Unlock()
	if _, ok := roster.TryOwnershipSnapshot(); !ok || !deletions.TryUndeleted(ids) {
		t.Fatal("uncontended snapshot unavailable")
	}
}

func TestTranscriptReservationOwnershipGaps(t *testing.T) {
	const id = "01J00000000000000000000000"
	locks := NewResumeLocks()
	refuse := func() {
		t.Helper()
		if release, ok := locks.TryReserveInactive(id); ok {
			release()
			t.Fatal("reserved a pending owner")
		}
		if !locks.For(id).TryLock() {
			t.Fatal("refusal leaked token")
		}
		locks.For(id).Unlock()
	}
	claim, created := locks.ClaimPendingLaunch(id, time.Minute)
	if !created {
		t.Fatal("no pending launch")
	}
	refuse()
	claim.Settle(rendezvous.Entry{}, nil)
	locks.NotePendingReplacement(id, rendezvous.Entry{PID: 2}, rendezvous.Entry{PID: 1})
	refuse()
	locks.ClearPendingReplacement(id)
	resume, err := locks.RegisterResume(t.Context(), id, []string{id}, map[string]uint64{id: 0})
	if err != nil {
		t.Fatal(err)
	}
	refuse()
	resume.Complete(nil)
	fence := locks.BeginForceStop([]string{id})
	refuse()
	fence.Reject()
	fence.Finish(false)
	release, ok := locks.TryReserveInactive(id)
	if !ok {
		t.Fatal("settled owner still blocks publication")
	}
	release()
}
