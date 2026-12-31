//go:build linux || darwin

package hub

import (
	"errors"
	"os"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func TestIdleDeleteGuard(t *testing.T) {
	state := t.TempDir()
	web := NewWebServer(hubcore.WebConfig{StateDir: state, RunDir: t.TempDir(), Roster: hubcore.NewRosterWithEntries()})
	id := webTestSessionID
	path := schema.SessionTranscriptPath(state, id)
	header := transcript.Header{SessionID: id}
	if err := schema.SaveSessionMeta(state, schema.SessionMeta{ID: id}); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(path, header)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := web.cleanupProjectDeletionTarget(state, id); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("delete under open writer: %v", err)
	}
	if gone, err := schema.SessionMetaTombstoned(state, id); err != nil || gone {
		t.Fatalf("busy writer left tombstoned: %t %v", gone, err)
	}
	if _, err := schema.LoadSessionMeta(state, id); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := web.cleanupProjectDeletionTarget(state, id); err != nil {
		t.Fatal(err)
	}
	if late, err := transcript.NewWriter(path, header); !errors.Is(err, schema.ErrSessionDeleted) {
		if late != nil {
			late.Close()
		}
		t.Fatalf("create after delete: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("deleted path: %v", err)
	}
}
