package transcript

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestRestoreScanSupersedesOnlyEntriesBeforeTheLastCompaction(t *testing.T) {
	t.Parallel()
	user, checkpoint, summary := schema.TurnUserInput, schema.TurnCheckpoint, schema.TurnSummary
	for name, tc := range map[string]struct {
		kinds []schema.TurnKind
		want  []int
	}{
		"never compacted":        {[]schema.TurnKind{user, user}, nil},
		"compacted twice":        {[]schema.TurnKind{user, checkpoint, user, user, summary, user}, []int{0, 1, 2, 3}},
		"ends at a compaction":   {[]schema.TurnKind{user, checkpoint}, []int{0}},
		"starts at a compaction": {[]schema.TurnKind{checkpoint, user}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "restore.jsonl")
			writer, err := NewWriter(path, Header{SessionID: "restore", CreatedAt: time.Unix(0, 0).UTC()})
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range tc.kinds {
				if _, err := writer.Record(schema.NewTurn(kind, llm.User("text")), RecordOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}

			var superseded []int
			resumed, entries, _, err := OpenWriterForRestore(path, "restore", func(entry *Entry) {
				superseded = append(superseded, entry.Seq)
				entry.Turn.Message.Content = nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			if !slices.Equal(superseded, tc.want) {
				t.Errorf("superseded entries %v, want %v", superseded, tc.want)
			}
			for i, entry := range entries.All() {
				if dropped := entry.Turn.Message.Content == nil; dropped != slices.Contains(tc.want, i) {
					t.Errorf("entry %d payload dropped = %v", i, dropped)
				}
			}
		})
	}
}
