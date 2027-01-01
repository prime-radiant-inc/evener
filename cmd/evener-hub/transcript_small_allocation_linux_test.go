//go:build linux

package hub

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// Run as PID 1 with a private procfs and a disposable managed install on ext4.
func TestTranscriptCatchupSmallAllocation(t *testing.T) {
	if flag.Arg(0) != "transcript-small-allocation" || os.Getpid() != 1 {
		t.Skip("requires isolated installed worker")
	}
	f := newTranscriptCatchupStore(t)
	dir := f.bucket(transcriptFamilyProjectA)
	ids := sortedTranscriptIDs(t, 3)
	path := func(i int) string { return schema.SessionTranscriptPath(dir, ids[i]) }
	plain := make([][]byte, len(ids))
	age := func(i int, allocation int64) {
		t.Helper()
		old := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(path(i), old, old); err != nil {
			t.Fatal(err)
		}
		var st unix.Stat_t
		if err := unix.Stat(path(i), &st); err != nil || st.Blocks*512 != allocation {
			t.Fatalf("fixture %d: blocks=%d want %d bytes: %v", i, st.Blocks, allocation, err)
		}
		data, err := os.ReadFile(path(i))
		if err != nil {
			t.Fatal(err)
		}
		plain[i] = data
		t.Logf("row=%d logical=%d allocated=%d", i, len(data), allocation)
	}
	appendTurn := func(i, size int) {
		t.Helper()
		w, _, err := transcript.OpenWriterForSession(path(i), ids[i])
		if err != nil {
			t.Fatal(err)
		}
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("x", size)))
		result, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorSynced})
		if err := errors.Join(err, w.Close()); err != nil || !result.Recorded {
			t.Fatalf("row=%d recorded=%t: %v", i, result.Recorded, err)
		}
	}
	for _, id := range ids {
		f.session(dir, id, schema.SessionMeta{})
		if err := os.WriteFile(schema.SessionAPILogPath(dir, id), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	appendTurn(1, 128)
	appendTurn(2, 5000)
	age(0, 4096)
	age(1, 4096)
	age(2, 8192)
	web := mixedInstalledHub(t, f.root, filepath.Join(f.root, "projects", "*"))
	_, gen := web.cfg.Past.Installed()
	var worker transcriptCatchup
	defer worker.close()
	wake := func(inspected, want int, wrapped bool) {
		t.Helper()
		b, err := worker.step(t.Context(), web)
		t.Logf("wake: %+v", b)
		if err != nil || b.wrapped != wrapped || b.inspected != inspected || b.attempted != want || b.archived != want {
			t.Fatalf("wanted %d inspections, %d attempts and publications, wrapped=%t: %+v %v", inspected, want, wrapped, b, err)
		}
		if _, now := web.cfg.Past.Installed(); now != gen {
			t.Fatalf("generation %d changed to %d", gen, now)
		}
	}
	wake(2, 2, false)
	wake(1, 1, true)
	wake(3, 0, true)
	checkHistories := func() {
		t.Helper()
		for i, want := range plain {
			h, err := transcript.OpenHistory(path(i))
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(h)
			if err := errors.Join(err, h.Close()); err != nil || !bytes.Equal(data, want) {
				t.Fatalf("row %d changed: %v", i, err)
			}
		}
	}
	checkHistories()
	appendTurn(1, 5000)
	wake(3, 0, true)
	age(1, 8192)
	wake(3, 1, true)
	wake(3, 0, true)
	checkHistories()
}
