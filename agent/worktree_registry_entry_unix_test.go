//go:build linux || darwin

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/identifier"
)

// A lock file is one short line. Anything else under its name is refused, not
// read as a shorter or an empty reason.
func TestRegistryEntryReadsOnlyASmallRegularFile(t *testing.T) {
	t.Parallel()
	registry := identifier.ResolveClean(t.TempDir())
	dir := filepath.Join(registry, "lane")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "locked"), []byte("reason\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "large"), []byte(strings.Repeat("x", 1<<20)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(dir, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "directory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("locked", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	entry, err := openRegistryEntry(registry, "lane")
	if err != nil {
		t.Fatal(err)
	}
	defer entry.Close()

	if got, err := entry.read("locked"); err != nil || string(got) != "reason\n" {
		t.Errorf("a lock file read as %q, %v", got, err)
	}
	for _, name := range []string{"large", "fifo", "directory", "link"} {
		if got, err := entry.read(name); err == nil {
			t.Errorf("%s was read, as %d bytes", name, len(got))
		}
	}
}

// A lock marker is replaced as a whole: what the rename puts into place is on
// the disk before it, and a disk that refuses leaves the old marker.
func TestRegistryEntryReplacementOutlivesAPowerCut(t *testing.T) {
	t.Parallel()
	registry := identifier.ResolveClean(t.TempDir())
	dir := filepath.Join(registry, "lane")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "locked")
	if err := os.WriteFile(locked, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	entry, err := openRegistryEntry(registry, "lane")
	if err != nil {
		t.Fatal(err)
	}
	defer entry.Close()
	requireContents := func(path, want string) {
		t.Helper()
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s holds %q, %v; want %q", filepath.Base(path), got, err, want)
		}
	}

	refused := errors.New("disk refuses the sync")
	entry.sync = func(*os.File) error { return refused }
	if err := entry.replace("locked", []byte("new\n")); !errors.Is(err, refused) {
		t.Errorf("replace = %v, want the disk's error", err)
	}
	requireContents(locked, "old\n")
	if left, err := os.ReadDir(dir); err != nil || len(left) != 1 {
		t.Errorf("the refused replacement left %v, %v", left, err)
	}

	syncs := 0
	entry.sync = func(f *os.File) error {
		syncs++
		requireContents(f.Name(), "new\n")
		requireContents(locked, "old\n")
		return f.Sync()
	}
	if err := entry.replace("locked", []byte("new\n")); err != nil || syncs != 1 {
		t.Errorf("replace = %v after %d syncs, want one", err, syncs)
	}
	requireContents(locked, "new\n")
}
