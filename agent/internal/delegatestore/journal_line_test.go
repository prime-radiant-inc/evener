package delegatestore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReadersAcceptEveryBatchTheStoreWrites pins the writer/reader contract:
// the store never refuses a batch, so the journal's scanners must return any
// line it wrote intact. The skill body spans several pages of the activity
// reader's 4 MiB budget, so each reader must carry the line across reads.
// TestReadersPlaceNoDefaultLimitOnALine covers how wide a line may be.
func TestReadersAcceptEveryBatchTheStoreWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const width = 9 << 20
	wide := createdEvent("dlg_wide", "")
	wide.Seq = 1
	wide.Created.Descriptor.FrozenSkillNames = []string{"wide"}
	wide.Created.Descriptor.FrozenSkillBodies = []string{strings.Repeat("s", width)}
	if _, _, err := store.AppendBatch(make(State), []Event{wide}); err != nil {
		_ = store.Close()
		t.Fatalf("AppendBatch: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	scanned, _, err := ScanEvents(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEvents: %v", err)
	}
	if len(scanned) != 1 || len(scanned[0].Created.Descriptor.FrozenSkillBodies[0]) != width {
		t.Fatalf("ScanEvents returned %d events, want the wide batch intact", len(scanned))
	}

	var cursor PageCursor
	var paged []Event
	for {
		page, complete, err := ReadPage(context.Background(), path, &cursor, 4<<20, 1)
		if err != nil {
			t.Fatalf("ReadPage: %v", err)
		}
		paged = append(paged, page...)
		if complete {
			break
		}
	}
	if len(paged) != 1 || len(paged[0].Created.Descriptor.FrozenSkillBodies[0]) != width {
		t.Fatalf("ReadPage returned %d events, want the wide batch intact", len(paged))
	}
}

// TestReadersPlaceNoDefaultLimitOnALine pins that neither reader gives up on a
// line because of its width: a line wider than 128 MiB is framed like any
// other. The line is a hole in a sparse file with no newline, so it costs no
// write and no JSON decode, and a reader that accepts its width reports it as a
// line still being written.
func TestReadersPlaceNoDefaultLimitOnALine(t *testing.T) {
	const width = 129 << 20
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	created := createdEvent("dlg_before", "")
	created.Seq = 1
	if _, _, err := store.AppendBatch(make(State), []Event{created}); err != nil {
		_ = store.Close()
		t.Fatalf("AppendBatch: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	committed, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, committed.Size()+width); err != nil {
		t.Fatal(err)
	}

	scanned, diagnostics, err := ScanEvents(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEvents over a %d-byte line: %v", width, err)
	}
	if len(scanned) != 1 || !diagnostics.TornTail {
		t.Fatalf("ScanEvents returned %d events (torn tail %v), want the committed event and the wide line reported torn", len(scanned), diagnostics.TornTail)
	}

	const page = 4 << 10
	var cursor PageCursor
	for cursor.Journal.Offset < committed.Size() {
		if _, _, err := ReadPage(context.Background(), path, &cursor, page, 1); err != nil {
			t.Fatalf("ReadPage over the committed lines: %v", err)
		}
	}
	// Stand the cursor where paging the hole's first 128 MiB leaves it, holding
	// the zero bytes read so far, so one page crosses the width.
	const carried = 128 << 20
	cursor.Journal.Offset = committed.Size() + carried
	cursor.Journal.Pending = make([]byte, carried, carried+page)
	if _, complete, err := ReadPage(context.Background(), path, &cursor, page, 1); err != nil || complete {
		t.Fatalf("ReadPage past %d bytes of one line = complete %v, error %v, want an incomplete page", carried, complete, err)
	}
	if got := len(cursor.Journal.Pending); got != carried+page {
		t.Fatalf("cursor carries %d bytes of the line, want %d", got, carried+page)
	}
}
