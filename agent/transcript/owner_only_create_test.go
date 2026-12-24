//go:build linux || darwin

package transcript

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewWriterCreatesOwnerOnlyTranscript(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	path := filepath.Join(dir, "s.transcript.jsonl")
	w, err := NewWriterNoSync(path, Header{SessionID: "s"})
	if err != nil {
		t.Fatalf("NewWriterNoSync: %v", err)
	}
	defer func() { _ = w.Close() }()
	for p, want := range map[string]os.FileMode{dir: 0o700, path: 0o600} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("%s mode = %#o, want %#o", p, got, want)
		}
	}
}

// Creating a transcript never replaces one already at the path: whatever
// is there, including a link to another file, is left untouched.
func TestNewWriterLeavesAnExistingPathUntouched(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "s.transcript.jsonl")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if w, err := NewWriterNoSync(link, Header{SessionID: "s"}); err == nil {
		_ = w.Close()
		t.Fatal("NewWriterNoSync replaced an existing path")
	}
	data, err := os.ReadFile(other)
	if err != nil || string(data) != "keep" {
		t.Fatalf("link target = %q, %v; want it untouched", data, err)
	}
}
