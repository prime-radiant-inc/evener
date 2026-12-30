//go:build darwin

package execenv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testfs"
)

// canonicalPathOfFd hands the kernel the address of a buffer to write the fd's
// path into. If that buffer lives on the goroutine stack and the stack grows
// (and moves) during the call, the kernel writes into the old stack and the
// path reads back empty, so every masked-path recheck on macOS fails closed
// (#3744). Calling it from a fresh goroutine at every stack depth across a
// range makes some call land on a growth boundary inside the fcntl chain.
func TestCanonicalPathOfFdSurvivesStackGrowth(t *testing.T) {
	dir := testfs.CanonicalTempDir(t)
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd) //nolint:errcheck
	for depth := range 300 {
		got := make(chan string, 1)
		go func() { got <- canonicalPathAtDepth(fd, depth) }()
		if path := <-got; path != dir {
			t.Fatalf("at stack depth %d canonicalPathOfFd = %q, want %q", depth, path, dir)
		}
	}
}

// canonicalPathAtDepth calls canonicalPathOfFd beneath depth extra frames, each
// with a little stack of its own.
//
//go:noinline
func canonicalPathAtDepth(fd, depth int) string {
	var pad [64]byte
	if depth > 0 {
		pad[depth%len(pad)] = byte(depth)
		return canonicalPathAtDepth(fd, depth-1) + string(pad[:0])
	}
	path, err := canonicalPathOfFd(fd)
	if err != nil {
		return "error: " + err.Error()
	}
	return path
}

// macOS can't report a path longer than PATH_MAX, though a file that deep still
// opens one directory at a time. A file whose real path can't be read is refused.
func TestFileToolsRefuseAFileWhoseRealPathCannotBeRead(t *testing.T) {
	t.Parallel()
	s, _, worktree := newSB(t, sandbox.ModeWorkspaceWrite)
	root, err := os.OpenRoot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close() //nolint:errcheck
	dir := strings.Repeat(strings.Repeat("d", 200)+"/", unix.PathMax/200+1)
	if err := root.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "file")
	if err := root.WriteFile(name, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(worktree, name)

	var denied *sandbox.DeniedError
	if got, err := s.readFile("read_file", target); !asDenied(err, &denied) {
		t.Errorf("readFile = %q, %v, want a denial", got, err)
	}
	if err := s.writeFile("write_file", target, []byte("after"), 0o644); !asDenied(err, &denied) {
		t.Errorf("writeFile = %v, want a denial", err)
	}
	if got, err := root.ReadFile(name); err != nil || string(got) != "before" {
		t.Errorf("the file holds %q, %v, want it unchanged", got, err)
	}
}
