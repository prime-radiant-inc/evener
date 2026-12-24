//go:build linux || darwin

package transcript

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewWriterCreatesOwnerOnlyTranscriptDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	w, err := NewWriterNoSync(filepath.Join(dir, "s.transcript.jsonl"), Header{SessionID: "s"})
	if err != nil {
		t.Fatalf("NewWriterNoSync: %v", err)
	}
	defer func() { _ = w.Close() }()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("transcript dir mode = %#o, want 0700", got)
	}
}
