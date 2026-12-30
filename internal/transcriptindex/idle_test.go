//go:build linux || darwin

package transcriptindex

import (
	"bytes"
	"os"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
)

func TestIdleLogicalIndexSurvivesRestore(t *testing.T) {
	const id = "indexed"
	path, data := transcripttest.SeedIdle(t, t.TempDir(), id,
		opens("A", schema.TurnSpanExecution, at(user("first"), 1)),
		opens("B", schema.TurnSpanExecution, at(user("last"), 2)))
	dir := t.TempDir()
	x := openIndex(t, path, dir)
	length := int64(len(data))
	if latest, err := x.latestExecutionTurnID(); err != nil || x.meta.Length != length || latest != "B" {
		t.Fatalf("coverage = %d/%d, latest = %q, err = %v", x.meta.Length, length, latest, err)
	}
	held := appwire.SnapshotIdentity{Incarnation: x.meta.Incarnation, Length: length}
	reader := openRefusing(t, path, dir)
	err := reader.ReadObserved(time.Now, func(s *Snapshot, _ time.Time) error {
		w, err := transcript.OpenWriter(path)
		if err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		window, err := s.Latest(2)
		if err == nil && (window.Incarnation != held.Incarnation || window.LatestExecutionTurnID != "B") {
			t.Fatalf("pinned view = %q, %q", window.Incarnation, window.LatestExecutionTurnID)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("restored %d/%d bytes: %v", len(got), len(data), err)
	}
	window, changes, err := x.LatestSince(2, held)
	if err != nil || window.Incarnation == held.Incarnation || window.LatestExecutionTurnID != "B" || changes != nil {
		t.Fatalf("next view = %q, %q, changes = %v, err = %v", window.Incarnation, window.LatestExecutionTurnID, changes, err)
	}
}
