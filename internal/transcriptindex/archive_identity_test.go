package transcriptindex

import (
	"errors"
	"os"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
)

func TestIndexRejectsMisplacedArchive(t *testing.T) {
	root := t.TempDir()
	path, _ := transcripttest.SeedIdle(t, root, "requested", opens("A", schema.TurnSpanExecution, at(user("original"), 1)))
	other, _ := transcripttest.SeedIdle(t, root, "other", opens("B", schema.TurnSpanExecution, at(user("foreign"), 1)))
	dir := t.TempDir()
	x := openIndex(t, path, dir)
	before := snapshotSidecar(t, dir, false)
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}
	var mismatch *transcript.SessionIDMismatchError
	if err := x.CatchUp(); !errors.As(err, &mismatch) || mismatch.RequestedSessionID != "requested" || mismatch.HeaderSessionID != "other" {
		t.Errorf("catch up after replacing the archive: %v", err)
	}
	freshDir := t.TempDir()
	fresh, err := Open(path, freshDir)
	if fresh != nil {
		_ = fresh.Close()
	}
	if fresh != nil || !errors.As(err, &mismatch) {
		t.Errorf("opened a fresh index on the wrong session: %v", err)
	}
	if name, err := liveBuildName(freshDir); name != "" || err != nil {
		t.Errorf("misplaced archive published build %q: %v", name, err)
	}
	assertSameSidecar(t, "mismatched session", before, snapshotSidecar(t, dir, false))
}
