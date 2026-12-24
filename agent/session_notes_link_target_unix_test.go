//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A file link may reach its file through a symlink. A FIFO is refused without
// blocking the add on a writer that never comes.
func TestSessionURLAddChecksTheFileBehindTheLink(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	s := newTestNotesSession(t, cwd)
	writeLinkTarget(t, filepath.Join(cwd, "real.md"))
	if err := os.Symlink("real.md", filepath.Join(cwd, "alias.md")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(cwd, "pipe.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.addSessionURL("alias.md", ""); err != nil {
		t.Fatalf("add a symlink to a file: %v", err)
	}
	if got, err := s.addSessionURL("pipe.md", ""); err == nil {
		t.Fatalf("add a FIFO = %q; want refusal", got.URL)
	}
}
