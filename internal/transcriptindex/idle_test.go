//go:build linux || darwin

package transcriptindex

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
)

func TestIdleIndexDropsDecodedFrameOnRelease(t *testing.T) {
	path, data := transcripttest.SeedIdle(t, t.TempDir(), "indexed", user(strings.Repeat("x", 4<<20)))
	c := NewCache(1)
	t.Cleanup(func() { _ = c.Close() })
	x, err := c.Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	pinned := x.transcript
	var b [1]byte
	if _, err := pinned.ReadAt(b[:], 0); err != nil || b[0] != data[0] {
		t.Fatalf("warm first frame: %x, %v", b, err)
	}
	c.Release(x)

	// A retained decoded frame would hide a short read on the same descriptor.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	again, err := c.Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release(again)
	if again.transcript != pinned {
		t.Fatal("the parked handle lost its pinned transcript")
	}
	if n, err := again.transcript.ReadAt(b[:], 0); n != 0 || !errors.Is(err, transcript.ErrArchiveRead) {
		t.Fatalf("read after release: %d bytes, %v", n, err)
	}
}

func TestIdleIndexDetectsArchiveCopiedOverSameFile(t *testing.T) {
	for _, mode := range []string{"retained", "reopened"} {
		t.Run(mode, func(t *testing.T) {
			path, data := transcripttest.SeedIdle(t, t.TempDir(), "indexed",
				opens("orchard", schema.TurnSpanExecution, at(user("orchard"), 1)),
				opens("gap", schema.TurnSpanGap, standalone(schema.TurnEnvironment, strings.Repeat("x", 8192))))
			dir := t.TempDir()
			x := openIndex(t, path, dir)
			held := appwire.SnapshotIdentity{Incarnation: x.meta.Incarnation, Length: x.meta.Length}
			if got, err := x.Latest(2); err != nil || got.LatestExecutionTurnID != "orchard" {
				t.Fatalf("initial execution = %q, err = %v", got.LatestExecutionTurnID, err)
			}

			// Copy a valid backup over the inode, keeping the logical length and tail.
			transcripttest.OverwriteArchive(t, path, bytes.ReplaceAll(data, []byte("orchard"), []byte("meadows")))
			if mode == "reopened" {
				x = openIndex(t, path, dir)
			}
			got, changes, err := x.LatestSince(2, held)
			if err != nil || got.Length != held.Length || got.Incarnation == held.Incarnation || changes != nil || got.LatestExecutionTurnID != "meadows" {
				t.Fatalf("replacement execution = %q, same snapshot = %v, incremental = %v, err = %v", got.LatestExecutionTurnID, got.Incarnation == held.Incarnation, changes != nil, err)
			}
		})
	}
}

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
