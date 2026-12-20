package sessionlog

import (
	"os"
	"path/filepath"
	"testing"
)

// AppendEntry appends one JSONL record without loading the existing log, and
// still separates a torn tail so the new record is readable on reload.
func TestAppendEntryAppendsAfterTornTailWithoutLoadingLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.log")
	seed := mustNewSessionLog(t, path)
	if err := seed.Append(SessionLogEntry{Turn: 1, Action: "assistant", Summary: "seed", Outcome: "success"}); err != nil {
		t.Fatalf("seed Append: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read seeded log: %v", err)
	}
	if err := os.WriteFile(path, append(raw, []byte(`{"incomplete":`)...), 0o644); err != nil {
		t.Fatalf("write torn tail: %v", err)
	}

	appended := SessionLogEntry{
		Kind:     "advisory",
		Action:   "session_close_budget",
		Summary:  "kept",
		Outcome:  "failure",
		Failures: []string{"kept"},
	}
	if err := AppendEntry(path, appended); err != nil {
		t.Fatalf("AppendEntry after torn tail: %v", err)
	}

	entries := mustNewSessionLog(t, path).Entries()
	if len(entries) != 2 {
		t.Fatalf("reloaded entries = %d, want seed + appended: %+v", len(entries), entries)
	}
	if entries[0].Summary != "seed" || entries[1].Summary != "kept" || entries[1].Action != "session_close_budget" {
		t.Fatalf("reloaded entries = %+v, want seed then session_close_budget", entries)
	}
}

func TestAppendEntryRejectsOversizedRecordWithoutWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions", "session.log")
	if err := AppendEntry(path, entryOfRecordSize(t, maxRecordBytes+1)); err == nil {
		t.Fatal("AppendEntry accepted an oversized record")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("oversized AppendEntry wrote %s (stat err = %v)", path, err)
	}
}
