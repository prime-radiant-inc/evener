package apptranscript

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func largeEntryProjectionFixture(t testing.TB) (string, transcript.Header, []transcript.Entry) {
	t.Helper()
	const entryCount = 20000
	path := filepath.Join(t.TempDir(), "large.transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID:    "th_large",
		SystemPrompt: "You are Evener.",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	// The measurement is the READ side; the fixture write only needs the
	// bytes on disk, so skip the per-append fsync the durability default pays.
	w.SyncInterval = time.Hour
	for i := range entryCount {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("message %d with some body text to make the line realistic", i)))
		turn.Usage = llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}
		turn.Timestamp = time.Unix(1_700_000_000+int64(i), 0).UTC()
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	rw, entries, err := transcript.OpenWriterForSession(path, "th_large")
	if err != nil {
		t.Fatalf("OpenWriterForSession: %v", err)
	}
	if err := rw.Close(); err != nil {
		t.Fatal(err)
	}
	return path, rw.Header(), entries
}

func largeEntryProjector(turn schema.Turn, turnID string, entryIndex int) []appwire.ThreadItem {
	return []appwire.ThreadItem{{Type: "userMessage", ID: turnID, TurnID: turnID, Text: turn.Message.Content[0].Text}}
}

func TestItemTurnsFromEntriesLargeFixtureParity(t *testing.T) {
	path, header, entries := largeEntryProjectionFixture(t)
	fileProj, err := ItemTurnProjectionFromFile(path, 1<<30, largeEntryProjector)
	if err != nil {
		t.Fatalf("ItemTurnProjectionFromFile: %v", err)
	}
	fileTurns := fileProj.Turns
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	entryTurns, err := itemTurnsFromEntries(header, entries, largeEntryProjector)
	if err != nil {
		t.Fatalf("itemTurnsFromEntries: %v", err)
	}
	if len(entryTurns) != len(entries)+1 {
		t.Fatalf("got %d turns for %d entries and system prelude", len(entryTurns), len(entries))
	}
	if !reflect.DeepEqual(fileTurns, entryTurns) {
		t.Fatal("file and in-memory projections differ")
	}
}

// TestItemTurnsFromFileMatchesEntriesProjection holds the differential cases:
// the file projection must equal itemTurnsFromEntries over the same transcript's
// decoded header and entries, including the prelude turn and entry ids.
func TestItemTurnsFromFileMatchesEntriesProjection(t *testing.T) {
	tests := []struct {
		name         string
		maxLineBytes int
		fixture      func(t *testing.T) (string, transcript.Header, []transcript.Entry)
		project      EntryProjector
		check        func(t *testing.T, fileTurns, entryTurns []appwire.Turn, entries []transcript.Entry)
	}{
		{
			name:         "large fixture",
			maxLineBytes: 1 << 30,
			fixture: func(t *testing.T) (string, transcript.Header, []transcript.Entry) {
				return largeEntryProjectionFixture(t)
			},
			project: largeEntryProjector,
			check: func(t *testing.T, fileTurns, entryTurns []appwire.Turn, entries []transcript.Entry) {
				if len(entryTurns) != len(entries)+1 {
					t.Fatalf("got %d turns for %d entries and system prelude", len(entryTurns), len(entries))
				}
				if !reflect.DeepEqual(fileTurns, entryTurns) {
					t.Fatal("file and in-memory projections differ")
				}
			},
		},
		{
			name:         "single pass fixture",
			maxLineBytes: 1 << 20,
			fixture: func(t *testing.T) (string, transcript.Header, []transcript.Entry) {
				path := writeSinglePassFixture(t)
				w, entries, err := transcript.OpenWriterForSession(path, "th_single")
				if err != nil {
					t.Fatalf("OpenWriterForSession: %v", err)
				}
				header := w.Header()
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				return path, header, entries
			},
			project: singlePassProjector,
			check: func(t *testing.T, fileTurns, entryTurns []appwire.Turn, _ []transcript.Entry) {
				if len(fileTurns) == 0 {
					t.Fatal("fixture projected to zero turns; differential proof is vacuous")
				}
				if !reflect.DeepEqual(fileTurns, entryTurns) {
					t.Fatalf("turns diverge:\nfile:    %#v\nentries: %#v", fileTurns, entryTurns)
				}
				sawPrelude := false
				for _, turn := range fileTurns {
					if turn.ID == appwire.SystemPreludeTurnID {
						sawPrelude = true
					}
				}
				if !sawPrelude {
					t.Fatalf("single-pass read dropped the prelude turn; turn ids: %v", turnIDs(fileTurns))
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, header, entries := tt.fixture(t)
			fileProj, err := ItemTurnProjectionFromFile(path, tt.maxLineBytes, tt.project)
			if err != nil {
				t.Fatalf("ItemTurnProjectionFromFile: %v", err)
			}
			fileTurns := fileProj.Turns
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			entryTurns, err := itemTurnsFromEntries(header, entries, tt.project)
			if err != nil {
				t.Fatalf("itemTurnsFromEntries: %v", err)
			}
			tt.check(t, fileTurns, entryTurns, entries)
		})
	}
}

// Benchmark the saved-file scan and the already-decoded projection separately;
// scheduler load can change their timing ratio without changing either contract.
func BenchmarkItemTurnsLargeFixture(b *testing.B) {
	path, header, entries := largeEntryProjectionFixture(b)
	b.Run("file", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ItemTurnProjectionFromFile(path, 1<<30, largeEntryProjector); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("entries", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := itemTurnsFromEntries(header, entries, largeEntryProjector); err != nil {
				b.Fatal(err)
			}
		}
	})
}
