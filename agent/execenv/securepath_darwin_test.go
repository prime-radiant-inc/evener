//go:build darwin

package execenv

import (
	"errors"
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

// TestFdUnlinkedInconclusiveOnUnsearchableAncestor covers the discrimination the
// macOS dead-root check must make: only ABSENCE means the descriptor's directory
// is gone. When an ancestor loses search permission, stat on the descriptor's
// reported path fails with EACCES — not ENOENT — and that must be read as
// INCONCLUSIVE, not as deletion, because the captured directory is still
// perfectly usable. Reporting it dead would refuse every relative mutation on a
// live root (issue #4680's recovery must not fire on a permission blip).
func TestFdUnlinkedInconclusiveOnUnsearchableAncestor(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory search permission, so EACCES cannot be produced")
	}
	base := t.TempDir()
	ancestor := filepath.Join(base, "ancestor")
	captured := filepath.Join(ancestor, "captured")
	mkdirAll(t, captured)
	f, err := os.Open(captured)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// Sanity: while reachable, the live descriptor is not dead.
	if fdUnlinked(int(f.Fd())) {
		t.Fatal("fdUnlinked reported a live directory as deleted")
	}

	// Make the captured directory unreachable by removing search permission on
	// its ancestor. stat on the reported path now fails with EACCES.
	if err := os.Chmod(ancestor, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ancestor, 0o755) })

	if fdUnlinked(int(f.Fd())) {
		t.Error("fdUnlinked reported a live directory as deleted when its ancestor was merely unsearchable; a permission error is inconclusive, not absence")
	}

	// And the true positive still holds: remove the directory for real and the
	// check reports it dead.
	if err := os.Chmod(ancestor, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(ancestor); err != nil {
		t.Fatal(err)
	}
	if !fdUnlinked(int(f.Fd())) {
		t.Error("fdUnlinked did not report a genuinely deleted directory as dead")
	}
}

// TestFdUnlinkedInconclusiveOnRenameInWindow forces the concurrent-rename window
// the reviewers flagged: fdUnlinked asks for the descriptor's path, then stats
// that path, and a rename BETWEEN the two makes the previously reported path no
// longer resolve — a negative observation for a descriptor that still names a
// perfectly usable directory. That must read as inconclusive, not as deletion,
// or a renamed-but-live root refuses every relative mutation and asks for a
// re-anchor it does not need.
//
// Deterministic via the fdUnlinkedPath seam: the first call reports the captured
// path, the test renames the directory on disk, and the second call (the
// re-validation) reports the NEW path, so the check sees the path moved. Without
// the re-validation the check would return the first call's absence.
func TestFdUnlinkedInconclusiveOnRenameInWindow(t *testing.T) {
	base := t.TempDir()
	original := filepath.Join(base, "original")
	if err := os.Mkdir(original, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(original)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	renamed := filepath.Join(base, "renamed")
	realPath := sandbox.FdPath
	calls := 0
	fdUnlinkedPath = func(fd int) (string, error) {
		calls++
		if calls == 1 {
			// Report the pre-rename spelling, as the kernel would mid-window.
			return original, nil
		}
		// The re-validation observes the directory where it now lives.
		return realPath(fd)
	}
	t.Cleanup(func() { fdUnlinkedPath = sandbox.FdPath })

	if err := os.Rename(original, renamed); err != nil {
		t.Fatal(err)
	}

	if fdUnlinked(int(f.Fd())) {
		t.Error("fdUnlinked reported a renamed-but-live directory as deleted; the path moved inside the window, so the negative observation is inconclusive, not death")
	}
	if calls < 2 {
		t.Fatalf("fdUnlinked did not re-validate the descriptor's path (seam called %d times)", calls)
	}

	// True positive: once the renamed directory is genuinely removed, the check
	// reports it dead even with the same seam installed (both calls see a
	// stale spelling that resolves to nothing, or the new path that is gone).
	if err := os.RemoveAll(renamed); err != nil {
		t.Fatal(err)
	}
	fdUnlinkedPath = func(fd int) (string, error) { return renamed, nil }
	if !fdUnlinked(int(f.Fd())) {
		t.Error("fdUnlinked did not report a directory as dead after it was truly removed")
	}
}

// macOS links have their own permissions, so a link can exist and still not be
// readable. Its location is unknown even when its target is an ordinary file.
func TestResolveUnderRootUnreadableLink(t *testing.T) {
	root := t.TempDir()
	docs := filepath.Join(root, "docs")
	if err := os.Mkdir(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(docs, "plan.md"), "plan")
	link := filepath.Join(root, "link")
	if err := os.Symlink(docs, link); err != nil {
		t.Fatal(err)
	}
	if err := unix.Fchmodat(unix.AT_FDCWD, link, 0, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Readlink(link); err == nil {
		t.Skip("this user can read a mode-0 symlink")
	}
	env := NewLocalExecutionEnvironment(root)
	for _, path := range []string{link, filepath.Join(link, "plan.md"), filepath.Join(link, "new.md")} {
		if got, err := env.ResolveUnderRoot(path); !errors.Is(err, ErrUnresolvedPath) {
			t.Errorf("ResolveUnderRoot(%q) = %q, %v; want ErrUnresolvedPath", path, got, err)
		}
	}
}
