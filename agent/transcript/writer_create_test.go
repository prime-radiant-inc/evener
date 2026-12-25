package transcript

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNewWriterCreatesMissingNestedDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "deeper", "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess-nested"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	lines := readTranscriptLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want the header alone", len(lines))
	}
}

// The header's identifying fields are read back from the file, not from the
// Writer, because the file is what a resumed session and every reader see.
func TestNewWriterPersistsHeaderFieldsToTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	createdAt := time.Date(2026, 2, 18, 12, 0, 0, 0, time.UTC)
	w, err := NewWriter(path, Header{
		SessionID:  "sess-header-fields",
		CreatedAt:  createdAt,
		ProfileID:  "anthropic-default",
		Model:      "claude-opus-4-6",
		WorkingDir: "/tmp/test",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	var got Header
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode header line: %v", err)
	}
	if got.Kind != "header" || got.FormatVersion != FormatVersion {
		t.Errorf("header kind/version = %q/%d, want header/%d", got.Kind, got.FormatVersion, FormatVersion)
	}
	if got.SessionID != "sess-header-fields" {
		t.Errorf("session_id = %q", got.SessionID)
	}
	if !got.CreatedAt.Equal(createdAt) {
		t.Errorf("created_at = %v, want %v", got.CreatedAt, createdAt)
	}
	if got.ProfileID != "anthropic-default" {
		t.Errorf("profile_id = %q", got.ProfileID)
	}
	if got.Model != "claude-opus-4-6" {
		t.Errorf("model = %q", got.Model)
	}
	if got.WorkingDir != "/tmp/test" {
		t.Errorf("working_dir = %q", got.WorkingDir)
	}
}
