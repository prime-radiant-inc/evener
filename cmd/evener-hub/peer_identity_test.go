package hub

import (
	"net/http"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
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
func writeSyntheticRendezvous(t testing.TB, dir string, entry rendezvous.Entry) {
	t.Helper()
	writeRendezvous(t, dir, withSyntheticIdentity(entry))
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
