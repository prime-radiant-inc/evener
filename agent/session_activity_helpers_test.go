package agent

import (
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/appwire"
)

func newActivitySession(t *testing.T, missingDoc string) *Session {
	t.Helper()
	return newSession(t, withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		AgentsDocPath:    filepath.Join(t.TempDir(), missingDoc),
	}))
}

func requireSessionActivityInvalidation(t *testing.T, stream <-chan events.SessionEvent, target, owner string, resource appwire.SessionActivityResource) {
	t.Helper()
	for {
		select {
		case event := <-stream:
			if payload, ok := event.Data.(events.SessionActivityChangedData); ok && payload.ThreadID == target && payload.SessionID == owner && slices.Contains(payload.Resources, resource) {
				if payload.Ref != bucketref.RefFor("", target) || event.SessionID == "" {
					t.Fatalf("invalid bridge routing: %+v", event)
				}
				return
			}
		default:
			t.Fatalf("missing %s invalidation target=%s owner=%s", resource, target, owner)
		}
	}
}

// dropSessionActivityIndexCache evicts this root's cached session-activity
// index so a retained read must reconstruct the journals from scratch. The
// key shape must stay in sync with the acquire sites in session_activity.go
// and session_activity_events.go.
func dropSessionActivityIndexCache(stateDir, rootID string) {
	key := stateDir + "\x00" + rootID
	sessionActivityIndexes.Lock()
	if cached := sessionActivityIndexes.entries[key]; cached != nil {
		delete(sessionActivityIndexes.entries, key)
		sessionActivityIndexes.order.Remove(cached.element)
	}
	sessionActivityIndexes.Unlock()
}
