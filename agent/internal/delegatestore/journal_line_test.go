package delegatestore

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// TestReadersAcceptEveryBatchTheStoreWrites pins the writer/reader contract:
// the store never refuses a batch, so the journal's scanners must return any
// line it wrote. The skill body makes the line wider than the largest budget
// those scanners have used, and spans many pages of the activity reader's
// 4 MiB budget, so each reader must carry it across reads.
func TestReadersAcceptEveryBatchTheStoreWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const width = 129 << 20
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
