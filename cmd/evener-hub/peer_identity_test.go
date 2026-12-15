package hub

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/rendezvous"
)

// withSyntheticIdentity gives a synthetic roster entry a real process
// identity: the test binary's helper child holds the entry's exact session
// livelock and the entry names that child, so the production dial verifier
// runs unchanged.
func withSyntheticIdentity(entry rendezvous.Entry) rendezvous.Entry {
	return hubtest.WithPeerIdentity(entry)
}

// withSyntheticIdentitySlot is withSyntheticIdentity for a fixture that must
// present a specific owner slot. Distinct slots are distinct owners.
func withSyntheticIdentitySlot(entry rendezvous.Entry, slot int) rendezvous.Entry {
	return hubtest.WithPeerIdentitySlot(entry, slot)
}

var ownedFixtureSlot atomic.Int32

// withOwnedFixtureIdentity gives one entry its own helper child and releases
// the slot when the test ends. Use it where two entries must be distinct
// owners; use one shared slot when they must be the same owner. The high base
// keeps these test-owned slots clear of the fixed slots fixtures name.
func withOwnedFixtureIdentity(t testing.TB, entry rendezvous.Entry) rendezvous.Entry {
	t.Helper()
	slot := 1<<30 + int(ownedFixtureSlot.Add(1))
	t.Cleanup(func() { hubtest.ReleasePeerIdentitySlot(slot) })
	return withSyntheticIdentitySlot(entry, slot)
}

// withSyntheticLocalDaemonEntryIdentity resolves the entry the source will
// verify before choosing the livelock key: LocalDaemonEntry.SessionID
// overrides the entry's own, and a read-only alias falls back to its owner
// instance.
func withSyntheticLocalDaemonEntryIdentity(item appsource.LocalDaemonEntry) appsource.LocalDaemonEntry {
	entry := item.Entry
	if item.SessionID != "" {
		entry.SessionID = item.SessionID
	}
	if item.ReadOnlyAlias && strings.TrimSpace(entry.InstanceID) == "" {
		entry.InstanceID = item.OwnerSessionID
	}
	identified := withSyntheticIdentity(entry)
	item.Entry.PID = identified.PID
	item.Entry.StartedAt = identified.StartedAt
	if strings.TrimSpace(item.Entry.StateDir) == "" {
		item.Entry.StateDir = identified.StateDir
	}
	return item
}

// writeSyntheticRendezvous is writeRendezvous for a synthetic entry whose
// process identity must be real to the dial verifier.
func writeSyntheticRendezvous(t testing.TB, dir string, entry rendezvous.Entry) rendezvous.Entry {
	t.Helper()
	identified := withSyntheticIdentity(entry)
	writeRendezvous(t, dir, identified)
	return identified
}

// withSyntheticIdentityReplacing removes the fake entry a fixture spawner
// already wrote, then persists and returns the same entry with the slot's real
// process identity. Removing first keeps one roster owner per session.
func withSyntheticIdentityReplacing(t *testing.T, runDir string, entry rendezvous.Entry, slot int) rendezvous.Entry {
	t.Helper()
	if entry.PID > 0 {
		if err := os.Remove(filepath.Join(runDir, strconv.Itoa(entry.PID)+".json")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	entry = withSyntheticIdentitySlot(entry, slot)
	writeRendezvous(t, runDir, entry)
	return entry
}

// withResumeIdentity wraps a parity fixture's fake spawner so the entry it
// returns and persists carries the helper child's real process identity.
// Tests that need a distinct resumed owner pass a slot.
func withResumeIdentity(t *testing.T, cfg *hubcore.WebConfig, slot int) {
	t.Helper()
	spawner, ok := cfg.Spawner.(*fakeRPCSpawner)
	if !ok {
		t.Fatalf("spawner = %T, want *fakeRPCSpawner", cfg.Spawner)
	}
	resume := spawner.resume
	spawner.resume = func(ctx context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		entry, err := resume(ctx, req)
		if err != nil {
			return entry, err
		}
		return withSyntheticIdentityReplacing(t, cfg.RunDir, entry, slot), nil
	}
}

// newLocalSourceWithEntriesIdentity builds a synthetic local source whose
// entries carry the helper child's real process identity.
func newLocalSourceWithEntriesIdentity(sourceID string, entries func() []appsource.LocalDaemonEntry, client *http.Client) *appsource.LocalDaemonSource {
	return appsource.NewLocalDaemonSourceWithEntries(sourceID, func() []appsource.LocalDaemonEntry {
		raw := entries()
		out := make([]appsource.LocalDaemonEntry, 0, len(raw))
		for _, item := range raw {
			out = append(out, withSyntheticLocalDaemonEntryIdentity(item))
		}
		return out
	}, client)
}
