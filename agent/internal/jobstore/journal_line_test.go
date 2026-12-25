package jobstore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// largeJournalCommand is wider than a legal job event's inputs can expand to
// under JSON escaping (6 x (2 MiB + 1 MiB)), so it exercises a line past any
// budget sized from what an event is expected to carry.
const largeJournalCommand = 25 << 20

// appendUnterminatedLine appends prefix, width filler letters and suffix to the
// journal at path, with no newline. It writes the filler in blocks, so a wide
// line costs the test no copy of itself.
func appendUnterminatedLine(t *testing.T, path, prefix string, width int, suffix string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	write := func(s string) {
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	write(prefix)
	block := strings.Repeat("c", 1<<20)
	for remaining := width; remaining > 0; remaining -= len(block) {
		write(block[:min(remaining, len(block))])
	}
	write(suffix)
}

// TestStoreReadsBackEveryEventItAppends pins the writer/reader contract: the
// store never refuses an event, so every reader must accept any line the store
// itself wrote intact. The event is wider than 8 MiB and spans many pages of the
// paged reader; TestScanEvents_DefaultAdmitsAWideUnterminatedTail and
// TestReadPagePlacesNoDefaultLimitOnALine cover those readers' default limits.
func TestStoreReadsBackEveryEventItAppends(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	command := strings.Repeat("c", 9<<20)
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_wide", Command: command}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_after"}); err != nil {
		t.Fatalf("Append after the wide event: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("reopen over a wide event: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	events, err := reopened.LoadEvents()
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	if len(events) != 2 || events[0].Command != command || events[1].JobID != "job_after" {
		t.Fatalf("LoadEvents returned %d events, want the wide event intact and the one after it", len(events))
	}
	if _, err := reopened.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}

	scanned, err := ScanEvents(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEvents: %v", err)
	}
	if len(scanned) != 2 {
		t.Fatalf("ScanEvents returned %d events, want 2", len(scanned))
	}

	var cursor PageCursor
	var paged []Event
	for {
		page, complete, err := ReadPage(context.Background(), path, &cursor, 1<<20, 1)
		if err != nil {
			t.Fatalf("ReadPage: %v", err)
		}
		paged = append(paged, page...)
		if complete {
			break
		}
	}
	if len(paged) != 2 || paged[0].Command != command {
		t.Fatalf("ReadPage returned %d events, want the wide event intact and the one after it", len(paged))
	}
}

// TestReadPagePlacesNoDefaultLimitOnALine pins that the paged reader does not
// give up on a line because of its width: a page that carries a line past
// largeJournalCommand bytes advances like any other. The line is a hole in a
// sparse file with no newline, so it costs no write and no JSON decode.
func TestReadPagePlacesNoDefaultLimitOnALine(t *testing.T) {
	t.Parallel()
	const page = 4 << 10
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, largeJournalCommand+2*page); err != nil {
		t.Fatal(err)
	}
	// Stand the cursor where paging the hole up to that width leaves it, holding
	// the zero bytes read so far, so one page crosses the width.
	var cursor PageCursor
	cursor.Journal.Offset = largeJournalCommand
	cursor.Journal.Pending = make([]byte, largeJournalCommand, largeJournalCommand+page)
	if _, complete, err := ReadPage(context.Background(), path, &cursor, page, 1); err != nil || complete {
		t.Fatalf("ReadPage past %d bytes of one line = complete %v, error %v, want an incomplete page", largeJournalCommand, complete, err)
	}
	if got := len(cursor.Journal.Pending); got != largeJournalCommand+page {
		t.Fatalf("cursor carries %d bytes of the line, want %d", got, largeJournalCommand+page)
	}
}

// TestStoreRepairsATornTailOnlyInTheFileItAppendsThrough pins that tail repair
// reads its evidence from, and cuts, one file: the one the store's handle holds.
// When the journal's name reaches a different file, that file's torn tail says
// nothing about the store's own bytes, and the store's records must survive.
func TestStoreRepairsATornTailOnlyInTheFileItAppendsThrough(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	aside := filepath.Join(dir, "aside.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	for i := range 2 {
		if err := s.Append(incrementalTestEvent(i)); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"kind":`), 0o644); err != nil {
		t.Fatal(err)
	}

	_, _ = s.LoadEvents()

	after, err := os.Stat(aside)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() {
		t.Fatalf("the store's own journal holds %d bytes after a load, want its %d: a repair cut it on another file's evidence", after.Size(), before.Size())
	}
}

// TestStoreRepairsAWideTornRecord pins that the tail repair accepts any record
// the store can write: a crash part-way through a wide event leaves a torn
// record wider than any fixed line budget, and it must still be cut so the
// next append starts on a clean line.
func TestStoreRepairsAWideTornRecord(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("Append: %v", err)
	}
	committed, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	appendUnterminatedLine(t, path, `{"kind":"job_started","seq":2,"job_id":"job_torn","command":"`, largeJournalCommand, "")

	if _, err := s.CommittedJournal(context.Background()); err != nil {
		t.Fatalf("CommittedJournal over a wide torn record: %v", err)
	}
	repaired, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Size() != committed.Size() {
		t.Fatalf("journal holds %d bytes after repair, want the committed %d", repaired.Size(), committed.Size())
	}
	if err := s.Append(incrementalTestEvent(1)); err != nil {
		t.Fatalf("Append after repair: %v", err)
	}
	events, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("LoadEvents after repair: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("LoadEvents returned %d events, want the committed event and the one appended after repair", len(events))
	}
}
