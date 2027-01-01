//go:build linux || darwin

package execenv

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testfs"
)

func TestConfinedFileDelete(t *testing.T) {
	t.Parallel()
	env, err := NewConfinedFileEnvironment(t.TempDir(), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	root := env.WorkingDirectory()
	for _, name := range []string{"MEMORY.md", "unrelated"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("opaque-retained-376"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, body := range []string{"", "opaque-ordinary-377"} {
		path := filepath.Join(root, "page")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := env.RemoveConfinedFile("page"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("page survived: %v", err)
		}
	}
	for _, path := range []string{"missing", "missing-parent/page"} {
		if err := env.RemoveConfinedFile(path); err != nil {
			t.Fatalf("absent %s: %v", path, err)
		}
	}
	for _, name := range []string{"MEMORY.md", "unrelated"} {
		if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != "opaque-retained-376" {
			t.Fatalf("%s changed: %q %v", name, got, err)
		}
	}
}

// Not parallel: the allocation measurement must exclude sibling test activity.
func TestConfinedFileDeleteSparseUnreadable(t *testing.T) {
	env, err := NewConfinedFileEnvironment(t.TempDir(), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	path := filepath.Join(env.WorkingDirectory(), "sparse")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		if _, err := os.Open(path); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("sparse fixture is not unreadable: %v", err)
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = env.RemoveConfinedFile(path)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("delete allocated %d bytes for 1GiB sparse body", allocated)
	} else {
		t.Logf("1GiB sparse deletion allocated %d bytes, uid=%d", allocated, os.Getuid())
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("sparse file survived: %v", err)
	}
}

func TestConfinedFileDeleteTypesAndAuthority(t *testing.T) {
	t.Parallel()
	env, err := NewConfinedFileEnvironment(t.TempDir(), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	root, outside := env.WorkingDirectory(), t.TempDir()
	outsideFile := filepath.Join(outside, "data")
	if err := os.WriteFile(outsideFile, []byte("opaque-outside-378"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"empty-dir", "full-dir", "masked", "denied-parent"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"full-dir/data", "masked/data", "denied-parent/data"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("opaque-preserved-379"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "leaf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "ancestor")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.sbfs.policy.MaskedPaths = []string{filepath.Join(root, "masked")}
	for _, path := range []string{"empty-dir", "full-dir", "fifo"} {
		if err := env.RemoveConfinedFile(path); !errors.Is(err, errNotRegularFile) {
			t.Fatalf("type %s accepted or wrong error: %v", path, err)
		}
		if _, err := os.Lstat(filepath.Join(root, path)); err != nil {
			t.Fatalf("refused entry %s lost: %v", path, err)
		}
	}
	for _, path := range []string{".", "leaf", "ancestor/data", "masked/data", outsideFile, "../outside"} {
		var denied *sandbox.DeniedError
		if err := env.RemoveConfinedFile(path); !errors.As(err, &denied) {
			t.Fatalf("authority %s accepted or wrong error: %v", path, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "leaf")); err != nil {
		t.Fatalf("refused symlink lost: %v", err)
	}
	if os.Getuid() != 0 {
		parent := filepath.Join(root, "denied-parent")
		if err := os.Chmod(parent, 0o500); err != nil {
			t.Fatal(err)
		}
		err := env.RemoveConfinedFile("denied-parent/data")
		if restoreErr := os.Chmod(parent, 0o700); restoreErr != nil {
			t.Fatal(restoreErr)
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("parent permission error lost: %v", err)
		}
	}
	for _, name := range []string{"full-dir/data", "masked/data", "denied-parent/data"} {
		if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != "opaque-preserved-379" {
			t.Fatalf("refused %s changed: %q %v", name, got, err)
		}
	}
	if got, err := os.ReadFile(outsideFile); err != nil || string(got) != "opaque-outside-378" {
		t.Fatalf("outside changed: %q %v", got, err)
	}
}

func TestConfinedFileDeleteCapturedRoot(t *testing.T) {
	t.Parallel()
	env, err := NewConfinedFileEnvironment(t.TempDir(), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	root, outside := env.WorkingDirectory(), t.TempDir()
	for _, dir := range []string{root, outside} {
		if err := os.WriteFile(filepath.Join(dir, "page"), []byte("opaque-root-380"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(root, root+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, root); err != nil {
		t.Fatal(err)
	}
	if err := env.RemoveConfinedFile("page"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root+"-original", "page")); !os.IsNotExist(err) {
		t.Fatalf("captured page survived: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(outside, "page")); err != nil || string(got) != "opaque-root-380" {
		t.Fatalf("replacement changed: %q %v", got, err)
	}
}

// RemoveConfinedEmptyDirectory removes only an empty directory: a missing
// path is a no-op, and a nonempty directory, a file, a symlink to a
// directory and anything outside the root are left in place with an error.
func TestConfinedEmptyDirectoryDelete(t *testing.T) {
	t.Parallel()
	env, err := NewConfinedFileEnvironment(t.TempDir(), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	root, outside := env.WorkingDirectory(), t.TempDir()
	for _, name := range []string{"empty", "full", "nested/empty"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"full/data", "file"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("opaque-kept-4176"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"empty", "nested/empty", "missing", "missing-parent/dir"} {
		if err := env.RemoveConfinedEmptyDirectory(path); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if _, err := os.Lstat(filepath.Join(root, path)); !os.IsNotExist(err) {
			t.Fatalf("%s survived: %v", path, err)
		}
	}
	for _, path := range []string{"full", "file", "link", "nested/..", outside} {
		if err := env.RemoveConfinedEmptyDirectory(path); err == nil {
			t.Fatalf("%s removed without error", path)
		}
	}
	for _, path := range []string{"full/data", "file", "link", "nested"} {
		if _, err := os.Lstat(filepath.Join(root, path)); err != nil {
			t.Fatalf("%s lost: %v", path, err)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside lost: %v", err)
	}
}

// A write that opened a page's directory before memory_delete pruned it
// fails instead of landing in the detached directory: the kernel refuses to
// create an entry in a removed directory (ENOENT; Linux checks IS_DEADDIR),
// so the page is never silently lost and the writer can retry.
func TestConfinedWriteIntoAPrunedDirectoryFails(t *testing.T) {
	t.Parallel()
	env, err := NewConfinedFileEnvironment(t.TempDir(), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	root := env.WorkingDirectory()
	page := filepath.Join(root, "dir", "page.md")
	parentFd, leaf, err := env.sbfs.openWriteParent("memory_write", page, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(parentFd) }()
	if err := env.RemoveConfinedEmptyDirectory("dir"); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteAt(parentFd, leaf, []byte("opaque-page-4185"), 0o600); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write into a pruned directory: %v, want ENOENT", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "dir")); !os.IsNotExist(err) {
		t.Fatalf("pruned directory came back: %v", err)
	}
}

func TestConfinedFileOperations(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env, err := NewConfinedFileEnvironment(root, "memory/projects/fixture-project")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	if _, err := os.Stat(filepath.Join(root, "memory", "projects", "fixture-project")); err != nil {
		t.Fatal(err)
	}
	if _, err := env.WriteFile("data.txt", "opaque-data"); err != nil {
		t.Fatal(err)
	}
	data, err := env.ReadFileRaw("data.txt")
	if err != nil || string(data) != "opaque-data" {
		t.Fatalf("data=%q err=%v", data, err)
	}
}

// Catches opening a scope root by path after its authority was established.
func TestConfinedFileRootSwap(t *testing.T) {
	t.Parallel()
	host, outside := t.TempDir(), t.TempDir()
	env, err := NewConfinedFileEnvironment(host, "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	root := filepath.Join(host, "memory", "personal")
	if err := os.Rename(root, root+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, root); err != nil {
		t.Fatal(err)
	}
	if _, err := env.WriteFile("sentinel.txt", "opaque-safe"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "sentinel.txt")); !os.IsNotExist(err) {
		t.Fatalf("escaped write: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root+"-original", "sentinel.txt"))
	if err != nil || string(got) != "opaque-safe" {
		t.Fatalf("original=%q err=%v", got, err)
	}
}

func TestConfinedFileRecoveryCapturedHost(t *testing.T) {
	t.Parallel()
	parent, outside := t.TempDir(), t.TempDir()
	host := filepath.Join(parent, "host")
	root, err := NewConfinedFileRoot(host, "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	env, err := root.Open(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	if _, err := env.WriteFile("data", "opaque-original-721"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(host, host+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, host); err != nil {
		t.Fatal(err)
	}
	same, err := root.Open(env)
	if err != nil || same != env {
		t.Fatalf("unchanged captured root=%p want=%p err=%v", same, env, err)
	}
	scope := filepath.Join(host+"-original", "memory", "personal")
	if err := os.Rename(scope, scope+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "data"), []byte("opaque-recovered-722"), 0o600); err != nil {
		t.Fatal(err)
	}
	recovered, err := root.Open(env)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Cleanup()
	data, err := recovered.ReadFileRaw("data")
	if err != nil || string(data) != "opaque-recovered-722" || recovered == env {
		t.Fatalf("recovered=%q err=%v same=%t", data, err, recovered == env)
	}
	if _, err := recovered.WriteFile("safe", "opaque-safe-723"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "memory")); !os.IsNotExist(err) {
		t.Fatalf("host replacement gained authority: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(scope, "safe")); err != nil || string(got) != "opaque-safe-723" {
		t.Fatalf("captured host write=%q err=%v", got, err)
	}
	root.Close()
	if _, err := root.Open(recovered); err == nil {
		t.Fatal("closed authority reopened")
	}
}

func TestConfinedFileRetirementDrainsAndPreserves(t *testing.T) {
	t.Parallel()
	host := t.TempDir()
	env, err := NewConfinedFileEnvironment(host, "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.WriteFile("data", "opaque-retained-73"); err != nil {
		t.Fatal(err)
	}
	layer := env.sandbox()
	env.Cleanup()
	env.Cleanup()
	if !layer.retired.Load() || layer.closed.Load() {
		t.Fatal("held layer was not retired safely")
	}
	data, err := layer.readFile("read", filepath.Join(host, "memory", "personal", "data"))
	if err != nil || string(data) != "opaque-retained-73" {
		t.Fatalf("held bytes=%q err=%v", data, err)
	}
	layer.release()
	if !layer.closed.Load() || len(layer.rootFds) != 0 {
		t.Fatal("drained layer kept root fds")
	}
	got, err := os.ReadFile(filepath.Join(host, "memory", "personal", "data"))
	if err != nil || string(got) != "opaque-retained-73" {
		t.Fatalf("preserved=%q err=%v", got, err)
	}
}

func TestConfinedFileAuthority(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ host, relative string }{{"", "memory/personal"}, {"relative", "memory/personal"}, {t.TempDir(), ""}, {t.TempDir(), "../escape"}, {t.TempDir(), t.TempDir()}} {
		if env, err := NewConfinedFileEnvironment(tc.host, tc.relative); err == nil {
			env.Cleanup()
			t.Fatalf("accepted host=%q relative=%q", tc.host, tc.relative)
		}
	}
	host, outside := t.TempDir(), t.TempDir()
	env, err := NewConfinedFileEnvironment(host, "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	if env.Wrapper != nil || env.SessionScratchDir() != "" {
		t.Fatal("file-only environment has shell/scratch grants")
	}
	if _, err := os.Stat(filepath.Join(host, "memory", "personal", "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatalf("created automatic index: %v", err)
	}
	if _, err := env.WriteFile(filepath.Join(outside, "data"), "bad"); err == nil {
		t.Fatal("outside write accepted")
	}
	if _, err := env.ReadFileRaw(filepath.Join(outside, "data")); err == nil {
		t.Fatal("outside read accepted")
	}
}

// LinkConfinedFile adds a second name for a file and never replaces an
// existing one; an unconfined environment refuses it.
func TestConfinedFileLink(t *testing.T) {
	t.Parallel()
	env, err := NewConfinedFileEnvironment(t.TempDir(), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	root := env.WorkingDirectory()
	for name, body := range map[string]string{"MEMORY.md": "index", ".backup": "earlier"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.LinkConfinedFile("MEMORY.md", ".backup"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("link onto an existing name: %v, want fs.ErrExist", err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, ".backup")); string(got) != "earlier" {
		t.Fatalf("existing name replaced: %q", got)
	}
	if err := env.LinkConfinedFile("MEMORY.md", ".backup.2"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"MEMORY.md", ".backup.2"} {
		if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != "index" {
			t.Fatalf("%s=%q %v", name, got, err)
		}
	}
	if err := env.LinkConfinedFile("missing", ".backup.3"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("link of a missing file: %v, want fs.ErrNotExist", err)
	}
	if err := NewLocalExecutionEnvironment(root).LinkConfinedFile("MEMORY.md", ".backup.4"); err == nil {
		t.Fatal("unconfined environment linked a file")
	}
}

// ListVisibleDirectory leaves out dot entries and never reads a dot
// directory, so a large .git costs a listing nothing. Not parallel: it
// counts directory reads through the package's read seams.
func TestListVisibleDirectoryPrunesDotDirectories(t *testing.T) {
	confined, err := NewConfinedFileEnvironment(t.TempDir(), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer confined.Cleanup()
	secureRead, plainRead := secureReadDirEntries, listReadDir
	defer func() { secureReadDirEntries, listReadDir = secureRead, plainRead }()
	for name, env := range map[string]*LocalExecutionEnvironment{"confined": confined, "unconfined": NewLocalExecutionEnvironment(t.TempDir())} {
		root := env.WorkingDirectory()
		for _, file := range []string{"a.md", ".dotfile", "sub/b.md", "sub/.hidden/c.md", ".git/objects/00/x"} {
			path := filepath.Join(root, filepath.FromSlash(file))
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		reads := 0
		secureReadDirEntries = func(fd int) ([]os.DirEntry, error) { reads++; return secureRead(fd) }
		listReadDir = func(dir string) ([]os.DirEntry, error) { reads++; return plainRead(dir) }
		entries, err := env.ListVisibleDirectory(root, 64)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var names []string
		for _, entry := range entries {
			names = append(names, filepath.ToSlash(entry.Name))
		}
		if want := []string{"a.md", "sub", "sub/b.md"}; !slices.Equal(names, want) || reads != 2 {
			t.Fatalf("%s: listed %q with %d directory reads, want %q with 2 (the root and sub)", name, names, reads, want)
		}
	}
}

// EditFileBatchWithCtx writes what finish makes of the edited bytes, in both the
// unconfined and the confined layer, and a failed match calls no finish.
func TestEditFileWithWritesTheFinishedBytes(t *testing.T) {
	root := t.TempDir()
	confined, err := NewConfinedFileEnvironment(root, "scope")
	if err != nil {
		t.Fatal(err)
	}
	defer confined.Cleanup()
	for name, env := range map[string]*LocalExecutionEnvironment{"unconfined": NewLocalExecutionEnvironment(t.TempDir()), "confined": confined} {
		path := filepath.Join(env.WorkingDirectory(), "a.txt")
		if _, err := env.WriteFile(path, "hello world\n"); err != nil {
			t.Fatalf("%s: WriteFile: %v", name, err)
		}
		finish := func(edited []byte) []byte { return append([]byte("stamp\n"), edited...) }
		if _, err := env.EditFileBatchWithCtx(context.Background(), path, []FileEdit{{OldString: "world", NewString: "WORLD", ReplaceAll: false}}, finish); err != nil {
			t.Fatalf("%s: EditFileBatchWithCtx: %v", name, err)
		}
		if b, _ := os.ReadFile(path); string(b) != "stamp\nhello WORLD\n" {
			t.Fatalf("%s: got %q", name, b)
		}
		called := false
		if _, err := env.EditFileBatchWithCtx(context.Background(), path, []FileEdit{{OldString: "absent", NewString: "x", ReplaceAll: false}}, func(b []byte) []byte { called = true; return b }); err == nil || called {
			t.Fatalf("%s: failed match err=%v, finish called=%t", name, err, called)
		}
	}
}

// projectDisk stands between confined writes and the disk, and knows what a
// power cut would leave of a file: the bytes its last sync covered.
type projectDisk struct {
	dir   string
	syncs int
	// survives is what a cut right after the last rename leaves of the file it
	// put into place.
	survives string
	refuse   error
}

func (d *projectDisk) temporary(t *testing.T) []string {
	t.Helper()
	temps, err := filepath.Glob(filepath.Join(d.dir, ".evener-sbtmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	return temps
}

func newProjectOnDisk(t *testing.T) (*LocalExecutionEnvironment, *projectDisk) {
	t.Helper()
	env, err := NewConfinedFileEnvironment(t.TempDir(), "project")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.Cleanup)
	disk := &projectDisk{dir: env.WorkingDirectory()}
	syncOrig, renameOrig := secureSync, secureRenameat
	t.Cleanup(func() { secureSync, secureRenameat = syncOrig, renameOrig })
	synced := ""
	secureSync = func(fd int) error {
		disk.syncs++
		if disk.refuse != nil {
			return disk.refuse
		}
		for _, temp := range disk.temporary(t) {
			data, err := os.ReadFile(temp)
			if err != nil {
				return err
			}
			synced = string(data)
		}
		return syncOrig(fd)
	}
	secureRenameat = func(fromFd int, from string, toFd int, to string) error {
		disk.survives, synced = synced, ""
		return renameOrig(fromFd, from, toFd, to)
	}
	return env, disk
}

func TestAReplacedProjectFileOutlivesAPowerCut(t *testing.T) {
	env, disk := newProjectOnDisk(t)
	if _, err := env.WriteFile("work.txt", "first draft"); err != nil {
		t.Fatal(err)
	}
	if disk.syncs != 0 {
		t.Fatalf("a new file cost %d syncs, want none", disk.syncs)
	}
	if _, err := env.WriteFile("work.txt", "second draft"); err != nil {
		t.Fatal(err)
	}
	if got := disk.survives; got != "second draft" {
		t.Fatalf("a cut after the write leaves %q", got)
	}
	if _, err := env.EditFile("work.txt", "second", "third", false); err != nil {
		t.Fatal(err)
	}
	if got := disk.survives; got != "third draft" {
		t.Fatalf("a cut after the edit leaves %q", got)
	}
}

func TestAProjectFileTheDiskRefusesToReplaceKeepsItsContents(t *testing.T) {
	env, disk := newProjectOnDisk(t)
	if _, err := env.WriteFile("work.txt", "first draft"); err != nil {
		t.Fatal(err)
	}
	disk.refuse = errors.New("disk refuses the sync")
	if _, err := env.WriteFile("work.txt", "second draft"); !errors.Is(err, disk.refuse) {
		t.Fatalf("write error = %v, want the disk's", err)
	}
	data, err := os.ReadFile(filepath.Join(disk.dir, "work.txt"))
	if err != nil || string(data) != "first draft" {
		t.Fatalf("file holds %q, %v; want its earlier contents", data, err)
	}
	if left := disk.temporary(t); len(left) != 0 {
		t.Fatalf("the refused write left %q", left)
	}
}

// This file is the behavior surface for issue #4680: a file-tool-confined
// session whose anchored directory is deleted out from under it must refuse a
// relative mutation with the named recovery, instead of resolving beneath the
// stale captured root descriptor. The descriptor route is used (see
// sandboxFS.rootDead): the discriminator is "the directory is unlinked", not
// "the path is missing" — the confined-file root legitimately has a live
// descriptor with an absent path (TestConfinedFileRecoveryCapturedHost).

// mustMkdirAll creates each fixture directory, failing the row on error.
func mustMkdirAll(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		mkdirAll(t, d)
	}
}

// mustSymlink plants link pointing at target, failing the row on error.
func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// deadRootSeed captures the sandbox root descriptor the way a real session
// does: one successful relative write opens and caches the root descriptor.
func deadRootSeed(t *testing.T, env *LocalExecutionEnvironment) {
	t.Helper()
	if err := env.WriteFileRaw("seed.txt", []byte("seed"), 0o644); err != nil {
		t.Fatalf("seed write: %v", err)
	}
}

func callRemovePath(env *LocalExecutionEnvironment, target string) error {
	return env.RemovePath(target)
}

func callWriteFileRaw(env *LocalExecutionEnvironment, target string) error {
	return env.WriteFileRaw(target, []byte("x"), 0o644)
}

func checkRootAbsent(t *testing.T, root string) {
	t.Helper()
	if _, statErr := os.Stat(root); !os.IsNotExist(statErr) {
		t.Fatalf("mutation recreated the deleted root %s: stat err = %v", root, statErr)
	}
}

// TestSandboxMutations_RefuseUnderDeadRoot pins the named recovery for relative
// mutations under a dead sandbox root across the symlink layouts that anchor
// the session: the call must return ErrWorkingDirectoryUnavailable, never an
// outside-root denial or a silent success.
func TestSandboxMutations_RefuseUnderDeadRoot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		layout func(t *testing.T) (env *LocalExecutionEnvironment, root string)
		target string
		call   func(env *LocalExecutionEnvironment, target string) error
	}{
		{
			// T2b: a root spelled through a symlinked ancestor (the policy root is
			// canonicalized) is still found and refused with the named recovery when it is
			// gone — otherwise the mutation would fall through to the sandbox's out-of-root
			// denial instead of the recovery (no silent success either way, but the wrong
			// error).
			name: "symlink-spelled ancestor root refuses",
			layout: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				base := t.TempDir()
				realParent := filepath.Join(base, "realdir")
				home := filepath.Join(base, "home")
				mustMkdirAll(t, realParent, home)
				mustSymlink(t, realParent, filepath.Join(base, "link"))
				worktree := filepath.Join(base, "link", "wt")
				mustMkdirAll(t, worktree)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, sbTestHost(home), worktree)
				deadRootSeed(t, env)
				if err := os.RemoveAll(filepath.Join(realParent, "wt")); err != nil {
					t.Fatalf("remove canonical worktree: %v", err)
				}
				return env, filepath.Join(realParent, "wt")
			},
			target: "nested/file.txt",
			call:   callRemovePath,
		},
		{
			// T2m: a symlink whose target is a MULTI-COMPONENT path (start → middle/sub,
			// middle → root) must be walked component by component, so the anchor is
			// recovered after the root is deleted rather than falling through to the
			// outside-root denial.
			name: "multi-component symlink target refuses",
			layout: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				base := t.TempDir()
				home := filepath.Join(base, "home")
				root := filepath.Join(base, "root")
				mustMkdirAll(t, filepath.Join(root, "sub"), filepath.Join(root, ".git"), home)
				mustSymlink(t, root, filepath.Join(base, "middle"))
				cwd := filepath.Join(base, "start")
				mustSymlink(t, "middle/sub", cwd)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, sbTestHost(home), cwd)
				if err := os.RemoveAll(root); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				return env, root
			},
			target: "nested/file.txt",
			call:   callRemovePath,
		},
		{
			// T2f: the working directory may itself be a symlink to the root. Deleting the
			// root leaves that symlink dangling, so no path-based match finds the anchor
			// even though its captured descriptor is unlinked. The relative mutation must
			// still refuse with the named recovery, never the outside-write denial (which
			// would invite an access-approval retry).
			name: "cwd symlink to root refuses",
			layout: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				base := t.TempDir()
				home := filepath.Join(base, "home")
				realRoot := filepath.Join(base, "real", "wt")
				mustMkdirAll(t, realRoot, home)
				cwd := filepath.Join(base, "link")
				mustSymlink(t, realRoot, cwd)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, sbTestHost(home), cwd)
				deadRootSeed(t, env)
				if err := os.RemoveAll(realRoot); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				return env, realRoot
			},
			target: "nested/file.txt",
			call:   callRemovePath,
		},
		{
			// T2h: the working directory can be reached through a chain of symlinks. When
			// the root at the end is deleted the whole chain dangles, and the anchor must
			// still be recovered so the mutation refuses with the named recovery rather than
			// the outside-write denial.
			name: "cwd symlink chain refuses",
			layout: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				base := t.TempDir()
				home := filepath.Join(base, "home")
				realRoot := filepath.Join(base, "real", "wt")
				mustMkdirAll(t, realRoot, home)
				intermediate := filepath.Join(base, "intermediate")
				mustSymlink(t, realRoot, intermediate)
				cwd := filepath.Join(base, "link")
				mustSymlink(t, intermediate, cwd)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, sbTestHost(home), cwd)
				deadRootSeed(t, env)
				if err := os.RemoveAll(realRoot); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				return env, realRoot
			},
			target: "nested/file.txt",
			call:   callRemovePath,
		},
		{
			// T2j: the cwd can sit below a dangling ANCESTOR symlink. With /alias → the
			// workspace root and cwd /alias/sub, deleting the root dangles /alias; only the
			// COMPLETE RootDir is a symlink in the simple case, so the anchor must be
			// recovered by resolving the ancestor link while keeping "sub" literal.
			name: "dangling ancestor symlink refuses",
			layout: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				base := t.TempDir()
				home := filepath.Join(base, "home")
				realRoot := filepath.Join(base, "real", "wt")
				mustMkdirAll(t, filepath.Join(realRoot, ".git"), home)
				mustSymlink(t, realRoot, filepath.Join(base, "alias"))
				cwd := filepath.Join(base, "alias", "sub")
				mustMkdirAll(t, cwd)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, sbTestHost(home), cwd)
				deadRootSeed(t, env)
				if err := os.RemoveAll(realRoot); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				return env, realRoot
			},
			target: "nested/file.txt",
			call:   callRemovePath,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, _ := tc.layout(t)
			if err := tc.call(env, tc.target); !errors.Is(err, ErrWorkingDirectoryUnavailable) {
				t.Fatalf("%s = %v, want ErrWorkingDirectoryUnavailable", tc.name, err)
			}
		})
	}
}

// TestSandboxMutations_RefuseUnderDeadRootAndKeepItAbsent also asserts that
// the refused relative mutation leaves the dead root absent.
func TestSandboxMutations_RefuseUnderDeadRootAndKeepItAbsent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		layout func(t *testing.T) (env *LocalExecutionEnvironment, root string)
		target string
		call   func(env *LocalExecutionEnvironment, target string) error
	}{
		{
			// T2l: a broader grant reached through a LONGER symlink alias must not outrank
			// the shorter canonical workspace root beneath it, or deleting the workspace
			// lets a relative write recreate it beneath the broader grant.
			name: "longer alias grant refuses",
			layout: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				base := t.TempDir()
				home := filepath.Join(base, "home")
				realParent := filepath.Join(base, "r")
				mustMkdirAll(t, home, filepath.Join(realParent, "wt"))
				alias := filepath.Join(base, "long-parent-alias")
				mustSymlink(t, realParent, alias)
				worktree := filepath.Join(alias, "wt")
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, sbTestHost(home), worktree)
				// Grant the broader parent through its longer alias spelling, ahead of the
				// canonical workspace root.
				env.Sandbox.FileTool.WriteRoots = append([]string{alias}, env.Sandbox.FileTool.WriteRoots...)
				deadRootSeed(t, env)
				if err := os.RemoveAll(filepath.Join(realParent, "wt")); err != nil {
					t.Fatalf("remove workspace root: %v", err)
				}
				return env, filepath.Join(realParent, "wt")
			},
			target: "nested/file.txt",
			call:   callWriteFileRaw,
		},
		{
			// T2i: an overlapping broader writable grant must not hide the deleted specific
			// workspace root. With both /real and /real/wt writable and the cwd spelled
			// /link/wt, deleting /real/wt must still refuse rather than let a relative write
			// recreate wt beneath the live /real grant.
			name: "overlapping broader grant refuses",
			layout: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				base := t.TempDir()
				realParent := filepath.Join(base, "realdir")
				home := filepath.Join(base, "home")
				mustMkdirAll(t, realParent, home)
				mustSymlink(t, realParent, filepath.Join(base, "link"))
				worktree := filepath.Join(base, "link", "wt")
				mustMkdirAll(t, worktree)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, sbTestHost(home), worktree)
				// Add the live parent as a broader writable grant, ahead of the workspace so
				// a first-match lookup would choose it.
				env.Sandbox.FileTool.WriteRoots = append([]string{realParent}, env.Sandbox.FileTool.WriteRoots...)
				deadRootSeed(t, env)
				if err := os.RemoveAll(filepath.Join(realParent, "wt")); err != nil {
					t.Fatalf("remove workspace root: %v", err)
				}
				return env, filepath.Join(realParent, "wt")
			},
			target: "nested/file.txt",
			call:   callWriteFileRaw,
		},
		{
			// F3 (roborev 42975, finding 3): a symlink target's `..` must be processed
			// AFTER the preceding components are resolved, not collapsed lexically. With
			// /base/start -> middle/../wt and /base/middle -> /base/real/parent, the real
			// cwd is /base/real/wt. Once /base/real/wt is deleted the guard must still find
			// its anchor and refuse with the named recovery — not fall through to the
			// sandbox's outside-root denial.
			name: "dot-dot symlink target refuses",
			layout: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				base := t.TempDir()
				home := filepath.Join(base, "home")
				realDir := filepath.Join(base, "real")
				worktree := filepath.Join(realDir, "wt")
				middle := filepath.Join(realDir, "parent")
				mustMkdirAll(t, home, worktree, middle)
				mustSymlink(t, middle, filepath.Join(base, "middle"))
				cwd := filepath.Join(base, "start")
				mustSymlink(t, "middle/../wt", cwd)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, sbTestHost(home), cwd)
				deadRootSeed(t, env)
				if err := os.RemoveAll(worktree); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				return env, worktree
			},
			target: "nested/file.txt",
			call:   callRemovePath,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, root := tc.layout(t)
			if err := tc.call(env, tc.target); !errors.Is(err, ErrWorkingDirectoryUnavailable) {
				t.Fatalf("%s = %v, want ErrWorkingDirectoryUnavailable", tc.name, err)
			}
			checkRootAbsent(t, root)
		})
	}
}

// TestSandboxMutations_RefuseUnderDeadRootAndLeaveRecreatedRootEmpty also
// asserts that the recreated root path is left empty by the refused mutation.
func TestSandboxMutations_RefuseUnderDeadRootAndLeaveRecreatedRootEmpty(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		layout func(t *testing.T) (env *LocalExecutionEnvironment, root string)
		target string
		call   func(env *LocalExecutionEnvironment, target string) error
	}{
		{
			// T1c: the root path recreated after the captured directory was unlinked still
			// refuses, because the captured descriptor is the stale, unlinked one — the
			// session must re-anchor rather than write beneath a directory that is gone.
			name: "recreated root path refuses",
			layout: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
				deadRootSeed(t, env)
				if err := os.RemoveAll(worktree); err != nil {
					t.Fatalf("remove sandbox root: %v", err)
				}
				if err := os.MkdirAll(worktree, 0o755); err != nil {
					t.Fatalf("recreate root path: %v", err)
				}
				return env, worktree
			},
			target: "nested/file.txt",
			call:   callRemovePath,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, root := tc.layout(t)
			if err := tc.call(env, tc.target); !errors.Is(err, ErrWorkingDirectoryUnavailable) {
				t.Fatalf("%s = %v, want ErrWorkingDirectoryUnavailable", tc.name, err)
			}
			if got, rerr := os.ReadDir(root); rerr != nil || len(got) != 0 {
				t.Fatalf("refused remove touched the recreated path: entries=%v err=%v", got, rerr)
			}
		})
	}
}

// T2: the discriminator. A root renamed aside leaves the logical path missing
// while its captured descriptor is live. That must NOT be refused — the write
// stays anchored to the captured directory, exactly as the confined-file
// recovery root requires. This pins "unlinked", not "path missing".
func TestSandboxMutations_RenamedRootIsNotRefused(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	if err := env.WriteFileRaw("seed.txt", []byte("seed"), 0o644); err != nil {
		t.Fatalf("seed write: %v", err)
	}
	moved := worktree + "-moved"
	if err := os.Rename(worktree, moved); err != nil {
		t.Fatalf("rename root aside: %v", err)
	}
	if _, statErr := os.Stat(worktree); !os.IsNotExist(statErr) {
		t.Fatalf("logical root path still present after rename: %v", statErr)
	}
	if err := env.WriteFileRaw("nested/file.txt", []byte("payload"), 0o644); err != nil {
		t.Fatalf("relative write under a renamed (live-descriptor) root = %v, want success", err)
	}
	if _, statErr := os.Stat(worktree); !os.IsNotExist(statErr) {
		t.Fatalf("write recreated the renamed-away logical path: %v", statErr)
	}
	got, err := os.ReadFile(filepath.Join(moved, "nested", "file.txt"))
	if err != nil || string(got) != "payload" {
		t.Fatalf("write did not stay anchored to the captured directory: got=%q err=%v", got, err)
	}
}

// T3: absolute-path mutations are unaffected — the guard is relative-only, as
// in issue #4671. An absolute target under the dead root is not refused with
// the named recovery (its handling is otherwise unchanged).
func TestSandboxMutations_AbsolutePathUnderDeadRootNotNamedRefused(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	if err := env.WriteFileRaw("seed.txt", []byte("seed"), 0o644); err != nil {
		t.Fatalf("seed write: %v", err)
	}
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove sandbox root: %v", err)
	}
	abs := filepath.Join(worktree, "nested", "file.txt")
	err := env.WriteFileRaw(abs, []byte("x"), 0o644)
	if errors.Is(err, ErrWorkingDirectoryUnavailable) {
		t.Fatalf("absolute write under a dead root returned the relative-only named error: %v", err)
	}
	if _, statErr := os.Stat(worktree); !os.IsNotExist(statErr) {
		t.Fatalf("absolute write recreated the deleted root: %v", statErr)
	}
}

// Preservation: with a live root, relative mutations behave exactly as before.
func TestSandboxMutations_LiveRootRelativeStillWorks(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	if err := env.WriteFileRaw("nested/file.txt", []byte("payload"), 0o644); err != nil {
		t.Fatalf("relative write with a live root = %v, want success", err)
	}
	got, err := os.ReadFile(filepath.Join(worktree, "nested", "file.txt"))
	if err != nil || string(got) != "payload" {
		t.Fatalf("live-root write = %q err=%v, want payload", got, err)
	}
	if err := env.RemovePath("nested/file.txt"); err != nil {
		t.Fatalf("relative remove with a live root = %v, want success", err)
	}
	if _, statErr := os.Stat(filepath.Join(worktree, "nested", "file.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("live-root remove left the file: %v", statErr)
	}
}

// F2 (roborev 42975, finding 2): two writable roots that canonicalize to the
// same directory must share one cached descriptor, so the liveness answer comes
// from the descriptor the subsequent operation will use. With /real/wt and
// /alias -> /real/wt, a prior write caches only /real/wt. After deletion and
// recreation of /real/wt, selecting the uncached alias opens the replacement
// and reports a live root while the removal uses the stale primary descriptor,
// which reports success instead of the named recovery. The guard selects the
// cached primary root, whose descriptor is the unlinked directory.
func TestSandboxMutations_EquivalentRootsShareTheLivenessAnswer(t *testing.T) {
	t.Parallel()
	base := realTempDir(t)
	home := filepath.Join(base, "home")
	realDir := filepath.Join(base, "real")
	worktree := filepath.Join(realDir, "wt")
	for _, d := range []string{home, worktree} {
		mkdirAll(t, d)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(worktree, alias); err != nil {
		t.Fatal(err)
	}
	env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, sbTestHost(home), worktree)
	// A second writable root that canonicalizes to the workspace root, ahead of
	// it, so a first-match lookup for an equivalent spelling would choose it.
	env.Sandbox.FileTool.WriteRoots = append([]string{alias}, env.Sandbox.FileTool.WriteRoots...)
	// A prior READ captures the primary root descriptor without going through
	// the mutation guard, so only /real/wt is cached — the reviewer's condition.
	if err := os.WriteFile(filepath.Join(worktree, "seed.txt"), []byte("seed"), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	if got, err := env.ReadFileRaw("seed.txt"); err != nil || string(got) != "seed" {
		t.Fatalf("seed read (root fd capture) = %q err=%v", got, err)
	}
	// Delete and recreate the captured canonical root.
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove canonical root: %v", err)
	}
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("recreate canonical root: %v", err)
	}
	sfs := env.sandbox()
	defer sfs.release()
	fd, err := sfs.rootFd(worktree)
	if err != nil {
		t.Fatalf("cached primary root descriptor: %v", err)
	}
	if !fdUnlinked(fd) {
		t.Fatal("cached primary root descriptor is not the unlinked directory")
	}
	root, rel, ok := env.sandboxAnchor(
		filepath.Join(worktree, "stale.txt"), worktree, "stale.txt", env.Sandbox.FileTool.WriteRoots)
	if !ok || root != worktree || rel != "stale.txt" {
		t.Fatalf("guard anchor = %q (rel %q, ok %v), want cached primary root %q", root, rel, ok, worktree)
	}
	if err := env.RemovePath("stale.txt"); !errors.Is(err, ErrWorkingDirectoryUnavailable) {
		t.Fatalf("remove under the stale primary descriptor = %v, want ErrWorkingDirectoryUnavailable", err)
	}
	// Map iteration is randomized, so the divergence is probed across many calls.
	for i := range 20 {
		err := env.RemovePath("stale.txt")
		if err == nil {
			t.Fatalf("iteration %d: remove under the stale primary descriptor reported success, want ErrWorkingDirectoryUnavailable", i)
		}
		if !errors.Is(err, ErrWorkingDirectoryUnavailable) {
			t.Fatalf("iteration %d: remove = %v, want ErrWorkingDirectoryUnavailable", i, err)
		}
	}
	if got, rerr := os.ReadDir(worktree); rerr != nil || len(got) != 0 {
		t.Fatalf("refused removes touched the recreated root: entries=%v err=%v", got, rerr)
	}
}

// TestSandboxMutations_KeepsMaskedDenialUnderDeadRoot pins that a masked
// target under a dead sandbox root is answered by the redacted masked denial,
// never by the dead-root recovery, which would echo the requested path.
func TestSandboxMutations_KeepsMaskedDenialUnderDeadRoot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		layout func(t *testing.T) *LocalExecutionEnvironment
		target string
	}{
		{
			// T2c: a masked (secret) target is denied by the sandbox, and that typed denial
			// must win over the dead-root recovery even under a dead root — the recovery
			// would echo the requested path where the masked denial redacts it.
			name: "masked path under dead root keeps masked denial",
			layout: func(t *testing.T) *LocalExecutionEnvironment {
				home := realTempDir(t)
				worktree := filepath.Join(home, "project")
				secretDir := filepath.Join(worktree, "secret")
				mustMkdirAll(t, secretDir)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, DenylistAdd: []string{secretDir}}, sbTestHost(home), worktree)
				deadRootSeed(t, env)
				if err := os.RemoveAll(worktree); err != nil {
					t.Fatalf("remove sandbox root: %v", err)
				}
				return env
			},
			target: "secret/file.txt",
		},
		{
			// T2e: after the captured root is recreated and a masked entry inside it is made
			// a symlink pointing away from the mask, full symlink resolution follows the
			// link off the mask while the ancestor-spelled target keeps the alias. The
			// canonical root joined with the literal in-root tail must still match the mask,
			// so the masked denial — not the recovery — is returned.
			name: "masked target under recreated symlink root keeps masked denial",
			layout: func(t *testing.T) *LocalExecutionEnvironment {
				base := t.TempDir()
				realParent := filepath.Join(base, "realdir")
				home := filepath.Join(base, "home")
				outside := filepath.Join(base, "outside")
				mustMkdirAll(t, realParent, home, outside)
				mustSymlink(t, realParent, filepath.Join(base, "link"))
				worktree := filepath.Join(base, "link", "wt")
				canonicalSecret := filepath.Join(realParent, "wt", "secret")
				mustMkdirAll(t, canonicalSecret)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, DenylistAdd: []string{canonicalSecret}}, sbTestHost(home), worktree)
				deadRootSeed(t, env)
				// Delete the captured root, recreate its path, and point the masked entry
				// outside the mask.
				if err := os.RemoveAll(filepath.Join(realParent, "wt")); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				mustMkdirAll(t, filepath.Join(realParent, "wt"))
				mustSymlink(t, outside, filepath.Join(realParent, "wt", "secret"))
				return env
			},
			target: "secret/file.txt",
		},
		{
			// T2g: the working directory can be a subdirectory of the writable root, so the
			// requested path's literal in-root tail is longer than the request. A masked
			// entry under that subdirectory, made an outward symlink after the root is
			// recreated, must still yield the masked denial.
			name: "masked target under dead subdir cwd keeps masked denial",
			layout: func(t *testing.T) *LocalExecutionEnvironment {
				base := t.TempDir()
				realParent := filepath.Join(base, "realdir")
				home := filepath.Join(base, "home")
				outside := filepath.Join(base, "outside")
				mustMkdirAll(t, realParent, home, outside)
				mustSymlink(t, realParent, filepath.Join(base, "link"))
				sub := filepath.Join(base, "link", "wt", "sub")
				canonicalSecret := filepath.Join(realParent, "wt", "sub", "secret")
				mustMkdirAll(t, canonicalSecret)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, DenylistAdd: []string{canonicalSecret}}, sbTestHost(home), sub)
				deadRootSeed(t, env)
				if err := os.RemoveAll(filepath.Join(realParent, "wt")); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				mustMkdirAll(t, filepath.Join(realParent, "wt", "sub"))
				mustSymlink(t, outside, canonicalSecret)
				return env
			},
			target: "secret/file.txt",
		},
		{
			// T2k: a checkout rooted at the writable root, cwd reached through an ancestor
			// symlink, and a component of the cwd itself (sub) replaced by an in-root
			// symlink pointing outside. Resolving the cwd whole follows that link and loses
			// the literal path, so the literal tail beneath the captured root must still
			// match the mask.
			name: "masked target under recreated root in root symlink keeps masked denial",
			layout: func(t *testing.T) *LocalExecutionEnvironment {
				base := t.TempDir()
				home := filepath.Join(base, "home")
				outside := filepath.Join(base, "outside")
				realRoot := filepath.Join(base, "real", "wt")
				mustMkdirAll(t, filepath.Join(realRoot, "sub", "secret"), filepath.Join(realRoot, ".git"), home, outside)
				mustSymlink(t, filepath.Join(base, "real"), filepath.Join(base, "alias"))
				canonicalSecret := filepath.Join(realRoot, "sub", "secret")
				cwd := filepath.Join(base, "alias", "wt", "sub")
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, DenylistAdd: []string{canonicalSecret}}, sbTestHost(home), cwd)
				deadRootSeed(t, env)
				if err := os.RemoveAll(realRoot); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				mustMkdirAll(t, realRoot)
				// `sub` is a cwd component inside the writable root; replace it with a link
				// pointing away from the mask.
				mustSymlink(t, outside, filepath.Join(realRoot, "sub"))
				return env
			},
			target: "secret/file.txt",
		},
		{
			// T2d: the mask may be spelled through the canonical root while the target is
			// spelled through a symlinked ancestor. Under a dead root the masked denial —
			// and its Sensitive redaction — must still win over the recovery, or the
			// recovery would echo the masked target.
			name: "masked target under dead symlink root keeps masked denial",
			layout: func(t *testing.T) *LocalExecutionEnvironment {
				base := t.TempDir()
				realParent := filepath.Join(base, "realdir")
				home := filepath.Join(base, "home")
				mustMkdirAll(t, realParent, home)
				mustSymlink(t, realParent, filepath.Join(base, "link"))
				worktree := filepath.Join(base, "link", "wt")
				canonicalSecret := filepath.Join(realParent, "wt", "secret")
				mustMkdirAll(t, canonicalSecret)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, DenylistAdd: []string{canonicalSecret}}, sbTestHost(home), worktree)
				deadRootSeed(t, env)
				if err := os.RemoveAll(filepath.Join(realParent, "wt")); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				return env
			},
			target: "secret/file.txt",
		},
		{
			// F1 (roborev 42975, finding 1): the mask candidate must include the CANONICAL
			// root joined with the literal in-root tail. With the writable root spelled
			// through a symlink (/alias -> /real/wt/extra) and the mask spelled canonically
			// (/real/wt/extra/secret), deleting and recreating the captured root with
			// `secret` pointing outside makes every raw-spelling candidate miss the mask.
			// The recovery error would then echo the sensitive relative path instead of
			// returning the redacted denial. The canonical-root candidate must still match,
			// so the Sensitive masked denial is returned and the requested path never
			// reaches the error surface.
			name: "masked target under dead symlink-spelled root keeps masked denial",
			layout: func(t *testing.T) *LocalExecutionEnvironment {
				base := t.TempDir()
				home := filepath.Join(base, "home")
				realDir := filepath.Join(base, "real")
				extra := filepath.Join(realDir, "wt", "extra")
				outside := filepath.Join(base, "outside")
				canonicalSecret := filepath.Join(extra, "secret")
				mustMkdirAll(t, home, canonicalSecret, outside)
				alias := filepath.Join(base, "alias")
				mustSymlink(t, extra, alias)
				env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, DenylistAdd: []string{canonicalSecret}}, sbTestHost(home), alias)
				// The writable root is the symlink spelling alone, so the root selection
				// answers with /alias and the raw-spelling candidate is /alias/secret/...
				env.Sandbox.FileTool.WriteRoots = []string{alias}
				deadRootSeed(t, env)
				// Delete and recreate the captured root's canonical directory, pointing the
				// masked entry outside the mask.
				if err := os.RemoveAll(extra); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				mustMkdirAll(t, extra)
				mustSymlink(t, outside, canonicalSecret)
				return env
			},
			target: "secret/file.txt",
		},
		{
			// F4 (roborev 43007): a candidate that resolves into a PROTECTED surface must
			// not pre-empt the canonically spelled mask candidate. With /alias ->
			// /real/wt/extra and a mask at /real/wt/extra/secret, delete and recreate extra
			// with secret pointing at /real/wt/.git/hooks, which exists. The resolved
			// spelling then lands on a git-protected path, so the guard used to answer with
			// the protected denial (Sensitive=false) before ever testing the canonical mask
			// candidate, exposing the masked basename. Masking is now decided across every
			// spelling before git protection is.
			name: "protected candidate does not preempt the masked denial",
			layout: func(t *testing.T) *LocalExecutionEnvironment {
				base := t.TempDir()
				home := filepath.Join(base, "home")
				worktree := filepath.Join(base, "real", "wt")
				extra := filepath.Join(worktree, "extra")
				hooks := filepath.Join(worktree, ".git", "hooks")
				canonicalSecret := filepath.Join(extra, "secret")
				mustMkdirAll(t, home, hooks, canonicalSecret)
				alias := filepath.Join(base, "alias")
				mustSymlink(t, extra, alias)
				// Resolve against the REAL worktree, so its existing .git/hooks lands in the
				// policy's protected paths; then leave the symlink spelling as the only
				// writable root, which is what makes the resolved candidate protected while
				// the canonical candidate is masked.
				rp, err := sandbox.Resolve(
					sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, DenylistAdd: []string{canonicalSecret}},
					sbTestHost(home), worktree)
				if err != nil {
					t.Fatalf("Resolve: %v", err)
				}
				rp.FileTool.WriteRoots = []string{alias}
				env := NewLocalExecutionEnvironment(alias)
				env.Sandbox = &rp
				t.Cleanup(env.Cleanup)
				deadRootSeed(t, env)
				// Delete and recreate the captured root's canonical directory, pointing the
				// masked entry at the protected hooks directory.
				if err := os.RemoveAll(extra); err != nil {
					t.Fatalf("remove canonical root: %v", err)
				}
				mustMkdirAll(t, extra)
				mustSymlink(t, hooks, canonicalSecret)
				return env
			},
			target: "secret/id_rsa",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := tc.layout(t)
			err := env.RemovePath(tc.target)
			if errors.Is(err, ErrWorkingDirectoryUnavailable) {
				t.Fatalf("masked target under a dead root got the recovery error, want the masked denial: %v", err)
			}
			denied, ok := errors.AsType[*sandbox.DeniedError](err)
			if !ok {
				t.Fatalf("masked remove under a dead root = %v, want *sandbox.DeniedError", err)
			}
			if denied.ReasonKind != sandbox.DenialMasked || !denied.Sensitive {
				t.Fatalf("masked remove denial = %+v, want DenialMasked and Sensitive", denied)
			}
		})
	}
}

func TestMakeEmptyDirBelow(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	elsewhere := t.TempDir()
	if err := os.Symlink(base, filepath.Join(elsewhere, "alias")); err != nil {
		t.Skipf("symlink: %v", err)
	}

	// Symlinks in the base are the user's own layout.
	for _, wantMade := range []bool{true, false} {
		dir, made, err := MakeEmptyDirBelow(filepath.Join(elsewhere, "alias"), "a/b")
		if err != nil || made != wantMade || dir != filepath.Join(base, "a", "b") {
			t.Fatalf("MakeEmptyDirBelow = %q, %v, %v; want %q, made %v", dir, made, err, filepath.Join(base, "a", "b"), wantMade)
		}
	}

	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(base, "linked")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "a", "b", "held"), nil, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	for _, rel := range []string{"linked", "linked/below", "a/b"} {
		if dir, _, err := MakeEmptyDirBelow(base, rel); err == nil {
			t.Errorf("MakeEmptyDirBelow(%q) = %q, want a refusal", rel, dir)
		}
	}
	if held, err := os.ReadDir(target); err != nil || len(held) != 0 {
		t.Fatalf("the symlink's target was written: %v (err %v)", held, err)
	}
}

// Every file operation chooses one of three arms by hand: the sandboxed layer,
// the granted session-scratch layer, or the plain filesystem. The arms differ on
// purpose (reads skip the dead-anchor check, an edit checks writability before
// it reads, a raw read resolves through the write path on the plain arm). This
// table pins the typed outcome of each operation on each arm so a refactor of
// the dispatch cannot drift an arm's behavior unnoticed.

type armOutcome int

const (
	// outcomeAllowed: the operation succeeded.
	outcomeAllowed armOutcome = iota
	// outcomeDenied: a typed *sandbox.DeniedError.
	outcomeDenied
	// outcomeDeadAnchor: ErrWorkingDirectoryUnavailable, the named recovery.
	outcomeDeadAnchor
	// outcomeFailed: any other error (a missing file, a refused symlink hop).
	outcomeFailed
)

func classifyArm(err error) armOutcome {
	if err == nil {
		return outcomeAllowed
	}
	if _, ok := errors.AsType[*sandbox.DeniedError](err); ok {
		return outcomeDenied
	}
	if errors.Is(err, ErrWorkingDirectoryUnavailable) {
		return outcomeDeadAnchor
	}
	return outcomeFailed
}

type armOp struct {
	name string
	run  func(env *LocalExecutionEnvironment, path string) error
}

// armOps drive the eight dispatch sites through their public entries.
var armOps = []armOp{
	{"read", func(env *LocalExecutionEnvironment, p string) error {
		_, _, _, err := env.ReadFileRichAndBytesCtx(context.Background(), p, nil, nil)
		return err
	}},
	{"write", func(env *LocalExecutionEnvironment, p string) error {
		_, err := env.WriteFile(p, "new")
		return err
	}},
	{"edit", func(env *LocalExecutionEnvironment, p string) error {
		_, err := env.EditFileCtx(context.Background(), p, "old", "new", false)
		return err
	}},
	{"rawRead", func(env *LocalExecutionEnvironment, p string) error {
		_, err := env.ReadFileRawCtx(context.Background(), p)
		return err
	}},
	{"rawWrite", func(env *LocalExecutionEnvironment, p string) error {
		return env.WriteFileRaw(p, []byte("new"), 0o644)
	}},
	{"remove", func(env *LocalExecutionEnvironment, p string) error {
		return env.RemovePath(p)
	}},
	{"rename", func(env *LocalExecutionEnvironment, p string) error {
		return env.RenamePath(p, p+".renamed")
	}},
}

// armScenario builds a fresh environment for one cell and returns the path the
// operation targets. Each cell gets its own environment so a mutation in one
// cell cannot change another.
type armScenario struct {
	name  string
	build func(t *testing.T) (env *LocalExecutionEnvironment, target string)
	want  map[string]armOutcome
}

func allArmOps(o armOutcome) map[string]armOutcome {
	m := map[string]armOutcome{}
	for _, op := range armOps {
		m[op.name] = o
	}
	return m
}

func armWith(base map[string]armOutcome, override map[string]armOutcome) map[string]armOutcome {
	m := maps.Clone(base)
	maps.Copy(m, override)
	return m
}

func sandboxedArm(mode sandbox.Mode) func(t *testing.T) (*LocalExecutionEnvironment, string) {
	return func(t *testing.T) (*LocalExecutionEnvironment, string) {
		env, _, worktree := sandboxedEnv(t, mode)
		testfs.WriteFile(t, filepath.Join(worktree, "target.txt"), "old")
		return env, "target.txt"
	}
}

// scratchArm is an unsandboxed environment whose session scratch has been
// allocated; targets beneath the scratch route through the granted layer.
func scratchArm(t *testing.T) (*LocalExecutionEnvironment, string) {
	t.Helper()
	env := NewLocalExecutionEnvironment(realTempDir(t))
	env.sandboxTmpBase = realTempDir(t)
	env.SetScratchIdentity("PARITY", "PARITY")
	t.Cleanup(func() { _ = env.EndSessionScratch() })
	if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(env.SessionScratchDir(), "target.txt")
	testfs.WriteFile(t, target, "old")
	return env, target
}

func TestFileOpArmParity(t *testing.T) {
	t.Parallel()
	scenarios := []armScenario{
		{
			name: "off",
			build: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				root := realTempDir(t)
				testfs.WriteFile(t, filepath.Join(root, "target.txt"), "old")
				return NewLocalExecutionEnvironment(root), "target.txt"
			},
			want: allArmOps(outcomeAllowed),
		},
		{
			name:  "sandboxed read-only",
			build: sandboxedArm(sandbox.ModeReadOnly),
			want: armWith(allArmOps(outcomeDenied), map[string]armOutcome{
				"read": outcomeAllowed, "rawRead": outcomeAllowed,
			}),
		},
		{
			name:  "sandboxed writable",
			build: sandboxedArm(sandbox.ModeWorkspaceWrite),
			want:  allArmOps(outcomeAllowed),
		},
		{
			// A target outside every writable root: writes are denied; reads of an
			// unmasked file stay allowed.
			name: "sandboxed writable, target outside the roots",
			build: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				env, _, _ := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
				outside := filepath.Join(realTempDir(t), "target.txt")
				testfs.WriteFile(t, outside, "old")
				return env, outside
			},
			want: armWith(allArmOps(outcomeDenied), map[string]armOutcome{
				"read": outcomeAllowed, "rawRead": outcomeAllowed,
			}),
		},
		{
			name:  "granted scratch",
			build: scratchArm,
			want:  allArmOps(outcomeAllowed),
		},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			for _, op := range armOps {
				t.Run(op.name, func(t *testing.T) {
					env, target := sc.build(t)
					if got, want := classifyArm(op.run(env, target)), sc.want[op.name]; got != want {
						t.Fatalf("%s on %s arm: outcome %d, want %d", op.name, sc.name, got, want)
					}
				})
			}
		})
	}
}

func TestFileOpArmParity_DeletedRootRefuses(t *testing.T) {
	t.Parallel()
	scenarios := []armScenario{
		{
			// T3: every mutation entry refuses a relative path under a dead working
			// directory and leaves the deleted directory deleted.
			// Mutations name the dead working directory; reads and the raw read
			// do not check for it and just fail on the missing file.
			name: "off, working directory deleted",
			build: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				root := realTempDir(t)
				env := NewLocalExecutionEnvironment(root)
				if err := os.RemoveAll(root); err != nil {
					t.Fatal(err)
				}
				return env, "target.txt"
			},
			want: armWith(allArmOps(outcomeDeadAnchor), map[string]armOutcome{
				"read": outcomeFailed, "rawRead": outcomeFailed,
			}),
		},
		{
			// T1b: a root never opened (its descriptor was never captured) must refuse the
			// same way. Left unfixed, a cold relative RemovePath returns nil — the
			// best-effort remove treats the missing root as "already gone" and reports
			// success without doing anything.
			// The sandbox root is gone: mutations name the dead anchor; reads skip
			// that check and fail on the missing file.
			name: "sandboxed writable, root deleted",
			build: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
				// No seed write: the sandbox root descriptor is never captured.
				if err := os.RemoveAll(worktree); err != nil {
					t.Fatal(err)
				}
				return env, "target.txt"
			},
			want: armWith(allArmOps(outcomeDeadAnchor), map[string]armOutcome{
				"read": outcomeFailed, "rawRead": outcomeFailed,
			}),
		},
		{
			// T1: every relative mutation entry refuses under a dead sandbox root, naming
			// the recovery, and neither recreates the deleted root nor lands anything.
			name: "sandboxed writable, root deleted with captured descriptor",
			build: func(t *testing.T) (*LocalExecutionEnvironment, string) {
				env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
				// Capture the sandbox root fd the way a real session does: one successful
				// relative write opens and caches the root descriptor.
				if err := env.WriteFileRaw("seed.txt", []byte("seed"), 0o644); err != nil {
					t.Fatalf("seed write (root fd capture): %v", err)
				}
				if err := os.RemoveAll(worktree); err != nil {
					t.Fatalf("remove sandbox root: %v", err)
				}
				return env, "nested/file.txt"
			},
			want: armWith(allArmOps(outcomeDeadAnchor), map[string]armOutcome{
				"read": outcomeFailed, "rawRead": outcomeFailed,
			}),
		},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			for _, op := range armOps {
				t.Run(op.name, func(t *testing.T) {
					env, target := sc.build(t)
					if got, want := classifyArm(op.run(env, target)), sc.want[op.name]; got != want {
						t.Fatalf("%s on %s arm: outcome %d, want %d", op.name, sc.name, got, want)
					}
					checkRootAbsent(t, env.RootDir)
				})
			}
		})
	}
}

// The granted scratch layer is fd-anchored and refuses a symlink hop out of
// the scratch root; the plain arm follows the same link. That difference is how
// the two arms are told apart from outside.
func TestFileOpArmParity_ScratchRefusesSymlinkHopPlainArmFollows(t *testing.T) {
	t.Parallel()
	outside := filepath.Join(realTempDir(t), "outside.txt")
	testfs.WriteFile(t, outside, "old")

	plainRoot := realTempDir(t)
	if err := os.Symlink(outside, filepath.Join(plainRoot, "link.txt")); err != nil {
		t.Fatal(err)
	}
	plain := NewLocalExecutionEnvironment(plainRoot)

	scratchEnv, scratchTarget := scratchArm(t)
	link := filepath.Join(filepath.Dir(scratchTarget), "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	for _, op := range armOps {
		if op.name == "rename" || op.name == "remove" {
			// Both act on the link itself, not through it.
			continue
		}
		t.Run(op.name, func(t *testing.T) {
			testfs.WriteFile(t, outside, "old")
			if got := classifyArm(op.run(plain, "link.txt")); got != outcomeAllowed {
				t.Fatalf("plain arm through a symlink: outcome %d, want allowed", got)
			}
			testfs.WriteFile(t, outside, "old")
			if got := classifyArm(op.run(scratchEnv, link)); got != outcomeDenied {
				t.Fatalf("scratch arm through a symlink out of the scratch root: outcome %d, want denied", got)
			}
		})
	}
}

// A rename never crosses the session-scratch boundary in either direction.
func TestFileOpArmParity_RenameRefusesToCrossScratchBoundary(t *testing.T) {
	t.Parallel()
	env, scratchTarget := scratchArm(t)
	outsideDir := realTempDir(t)
	outside := filepath.Join(outsideDir, "file.txt")
	testfs.WriteFile(t, outside, "old")

	if err := env.RenamePath(scratchTarget, filepath.Join(outsideDir, "moved.txt")); err == nil {
		t.Fatal("rename out of the scratch root was accepted")
	}
	if err := env.RenamePath(outside, filepath.Join(filepath.Dir(scratchTarget), "moved.txt")); err == nil {
		t.Fatal("rename into the scratch root was accepted")
	}
	for _, p := range []string{scratchTarget, outside} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("refused rename still moved %s: %v", p, err)
		}
	}
}

func TestFileToolEnforceableRequiresSecureOpen(t *testing.T) {
	original := securePathCapabilityProbe
	t.Cleanup(func() { securePathCapabilityProbe = original })

	for _, probeErr := range []error{unix.ENOSYS, unix.EPERM} {
		securePathCapabilityProbe = func() error { return probeErr }
		if FileToolEnforceable() {
			t.Errorf("secure-open failure %v reported file-tool enforcement available", probeErr)
		}
	}

	securePathCapabilityProbe = func() error { return nil }
	if !FileToolEnforceable() {
		t.Error("a successful secure-open probe reported file-tool enforcement unavailable")
	}

	securePathCapabilityProbe = func() error { return errors.New("unexpected secure-open failure") }
	if FileToolEnforceable() {
		t.Error("an unexpected secure-open failure reported file-tool enforcement available")
	}
}

// TestRemoveEmptyDirSurvivesUnlinkPermission pins the directory-removal fallback
// against the Darwin/Linux errno difference: unlink(dir) returns EPERM on macOS
// and EISDIR on Linux, so the fallback cannot key on EISDIR. Injecting EPERM for
// the plain unlink and delegating the directory removal to the real syscall proves
// an empty in-root directory is still removed (not reported as EPERM).
//
// Unix-only because it swaps the secureUnlinkat seam, which exists only where the
// fd-anchored enforcement layer compiles (securepath_fdops_unix.go).
// Not parallel: swaps a package-level seam.
func TestRemoveEmptyDirSurvivesUnlinkPermission(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	dir := filepath.Join(worktree, "emptydir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	orig := secureUnlinkat
	defer func() { secureUnlinkat = orig }()
	secureUnlinkat = func(fd int, path string, flags int) error {
		if flags == 0 {
			return unix.EPERM // Darwin's unlink(dir) errno
		}
		return orig(fd, path, flags)
	}
	if err := env.RemovePath(dir); err != nil {
		t.Fatalf("empty-dir remove with unlink EPERM: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("empty directory not removed: %v", err)
	}
}

// Not parallel: swaps the package-wide syscall seam after regular-file admission.
func TestRemoveRegularFileDirectorySwap(t *testing.T) {
	env, err := NewConfinedFileEnvironment(t.TempDir(), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	path := filepath.Join(env.WorkingDirectory(), "page")
	if err := os.WriteFile(path, []byte("opaque-admitted-375"), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := secureUnlinkat
	defer func() { secureUnlinkat = orig }()
	var flagsSeen []int
	secureUnlinkat = func(fd int, leaf string, flags int) error {
		flagsSeen = append(flagsSeen, flags)
		if len(flagsSeen) == 1 {
			if err := unix.Unlinkat(fd, leaf, 0); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkdirat(fd, leaf, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return orig(fd, leaf, flags)
	}
	if err := env.RemoveConfinedFile(path); err == nil {
		t.Errorf("replacement directory deletion reported success, flags=%v", flagsSeen)
	}
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		t.Errorf("replacement directory did not survive: %v", err)
	}
	if len(flagsSeen) != 1 || flagsSeen[0] != 0 {
		t.Errorf("file-only deletion attempted directory fallback: %v", flagsSeen)
	}
}

// Not parallel: swaps the package-wide syscall seam to inject unlink failures.
func TestRemoveRegularFileUnlinkErrors(t *testing.T) {
	env, err := NewConfinedFileEnvironment(t.TempDir(), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	path := filepath.Join(env.WorkingDirectory(), "page")
	if err := os.WriteFile(path, []byte("opaque-error-382"), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := secureUnlinkat
	defer func() { secureUnlinkat = orig }()
	for _, failure := range []error{unix.EPERM, unix.EROFS} {
		calls := 0
		secureUnlinkat = func(fd int, leaf string, flags int) error {
			calls++
			if flags != 0 {
				t.Fatal("file-only removal attempted directory fallback")
			}
			return failure
		}
		if err := env.RemoveConfinedFile(path); !errors.Is(err, failure) || calls != 1 {
			t.Fatalf("failure=%v error=%v calls=%d", failure, err, calls)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "opaque-error-382" {
			t.Fatalf("failed unlink changed body: %q %v", got, err)
		}
	}
}

// TestLoadIgnoreSetSkipsMaskedSubtree: loadIgnoreSet, driven with the same
// secureDirFS and masking skip predicate sandboxFS.glob/grepNative wire it
// with, never descends into (and so never reads a .gitignore from) a masked
// subtree — proving I3: prior to this fix, loadIgnoreSet had no way to skip
// masked paths at all, so a sandboxed session's glob/grep would read
// .gitignore files inside a policy-masked directory (e.g. ~/.ssh, an AWS
// credentials dir). A non-masked .gitignore elsewhere under the same base
// must still be picked up, so this also proves the fix doesn't over-skip.
func TestLoadIgnoreSetSkipsMaskedSubtree(t *testing.T) {
	t.Parallel()
	env, home, _ := sandboxedEnvWithDenylist(t, sandbox.ModeReadOnly, filepath.Join("~", "vault"))
	vault := filepath.Join(home, "vault")
	mkdirAll(t, vault)
	writeTestFile(t, filepath.Join(vault, ".gitignore"), "*.secret\n")
	writeTestFile(t, filepath.Join(home, ".gitignore"), "*.log\n")

	sfs := env.sandbox()
	if sfs == nil {
		t.Fatal("expected a sandboxed environment")
	}
	// sandbox() hands back a held layer; the ignore-set work below runs on it,
	// so the release goes at the end of the operation, not here.
	defer sfs.release()
	baseFd, canonical, err := sfs.openReadBaseFd("glob", home)
	if err != nil {
		t.Fatalf("openReadBaseFd: %v", err)
	}
	defer func() { _ = unix.Close(baseFd) }()

	// One budget for both, as the production callers do: the filesystem charges
	// entries and live holdings against the same budget discovery charges
	// listings and rules to, so splitting them here would hide a regression in
	// that sharing.
	budget := newGlobBudget("glob")
	fsys := &secureDirFS{baseFd: baseFd, basePath: canonical, fs: sfs, budget: budget, ctx: t.Context()}
	set, err := loadIgnoreSet(t.Context(), fsys, func(relPath string) bool {
		return sfs.underMasked(filepath.Join(canonical, relPath))
	}, budget, wholeBaseIgnoreScope())
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range set.dirs {
		if d.rel == "vault" || strings.HasPrefix(d.rel, "vault/") {
			t.Errorf("loadIgnoreSet read a .gitignore inside the masked vault subtree: rel=%q", d.rel)
		}
	}
	found := false
	for _, d := range set.dirs {
		if d.rel == "." {
			found = true
		}
	}
	if !found {
		t.Error("loadIgnoreSet should still load the non-masked base .gitignore")
	}
}

// TestSandboxedGlobReusesIgnoreMatchersAcrossCalls is the sandboxed half of the
// entry-point proof: the sandboxed glob walks a different filesystem (a
// secureDirFS over a held fd) and reaches the shared cache through globCached,
// so the cache must be asserted through env.Glob rather than through the
// helper, which is handed a cache directly and therefore stayed green while no
// call site passed one.
func TestSandboxedGlobReusesIgnoreMatchersAcrossCalls(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
	writeTestFile(t, filepath.Join(worktree, ".gitignore"), "*.log\n!keep.log\n")
	writeTestFile(t, filepath.Join(worktree, "a.go"), "package a\n")
	writeTestFile(t, filepath.Join(worktree, "a.log"), "log\n")
	writeTestFile(t, filepath.Join(worktree, "keep.log"), "keep\n")
	count, reset := countEntryPointCompiles(t)

	glob := func() []string {
		matches, _, err := env.GlobWithBudget(t.Context(), "**/*", worktree, false, NewGlobBudget())
		if err != nil {
			t.Fatalf("sandboxed GlobWithBudget: %v", err)
		}
		return matches
	}
	first := glob()
	if firstCompiles := count(); firstCompiles == 0 {
		t.Fatal("the first sandboxed glob compiled no rules file, so this test proves nothing")
	}
	reset()
	second := glob()
	if got := count(); got != 0 {
		t.Fatalf("the second sandboxed glob compiled %d rules file(s), want 0: the environment's cache is not reaching the sandboxed glob's ignore load", got)
	}
	if !slices.Equal(first, second) {
		t.Fatalf("the two sandboxed globs disagreed:\nfirst  = %v\nsecond = %v", first, second)
	}
	for _, m := range second {
		if filepath.Base(m) == "a.log" {
			t.Fatalf("the cached sandboxed pass reported an ignored file: %v", second)
		}
	}
	if !slices.ContainsFunc(second, func(p string) bool { return filepath.Base(p) == "keep.log" }) {
		t.Fatalf("the cached sandboxed pass dropped the negated file: %v", second)
	}
}

// TestNilEnvironmentReadsIgnoreRulesUncached pins the fallback the cache has to
// keep: only a nil environment answers a nil cache, so its searches must still
// read and compile rules instead of panicking or matching nothing. A
// struct-literal environment takes the other path — ignoreMatcherCacheFor fills
// its cache in on first use — which the second half of this test asserts.
func TestNilEnvironmentReadsIgnoreRulesUncached(t *testing.T) {
	t.Parallel()
	if cache := (*LocalExecutionEnvironment)(nil).ignoreMatcherCacheFor(); cache != nil {
		t.Fatal("a nil environment answered a cache, so its callers would thread a non-nil cache into a search that has no environment behind it")
	}
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, ".gitignore"), "*.log\n")
	writeTestFile(t, filepath.Join(root, "a.log"), "x")
	writeTestFile(t, filepath.Join(root, "a.go"), "x")
	// A struct literal carries no initialized cache; the accessor fills it in.
	env := &LocalExecutionEnvironment{RootDir: root}
	if env.ignoreMatcherCacheFor() == nil {
		t.Fatal("a struct-literal environment's accessor answered nil, want a cache so its searches can reuse matchers")
	}
	matches, _, err := env.GlobWithBudget(t.Context(), "**/*", root, false, NewGlobBudget())
	if err != nil {
		t.Fatalf("struct-literal env GlobWithBudget: %v", err)
	}
	for _, m := range matches {
		if filepath.Base(m) == "a.log" {
			t.Fatalf("the struct-literal environment did not apply its rules file: %v", matches)
		}
	}
	if !slices.ContainsFunc(matches, func(p string) bool { return filepath.Base(p) == "a.go" }) {
		t.Fatalf("the struct-literal environment matched nothing it should have: %v", matches)
	}
}
