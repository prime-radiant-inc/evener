package fsatomic_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// syncRecorder is the real filesystem that records which directories were
// synced, and refuses to open or sync the one a test names.
type syncRecorder struct {
	synced             []string
	refusing, openless string
}

type recordedDir struct {
	*os.File
	fs *syncRecorder
}

func (d recordedDir) Sync() error {
	if d.Name() == d.fs.refusing {
		return syscall.EIO
	}
	d.fs.synced = append(d.fs.synced, d.Name())
	return nil
}

func (r *syncRecorder) Open(name string) (recordedDir, error) {
	if name == r.openless {
		return recordedDir{}, &os.PathError{Op: "open", Path: name, Err: syscall.EACCES}
	}
	file, err := os.Open(name)
	return recordedDir{File: file, fs: r}, err
}
func (r *syncRecorder) Stat(name string) (os.FileInfo, error) { return os.Stat(name) }
func (r *syncRecorder) MkdirAll(path string, perm os.FileMode) error {
	return os.MkdirAll(path, perm)
}
func (r *syncRecorder) Remove(name string) error { return os.Remove(name) }

func requireDir(t *testing.T, dir string, want bool) {
	t.Helper()
	if info, err := os.Stat(dir); (err == nil && info.IsDir()) != want {
		t.Fatalf("directory %s: %v, want it there: %t", dir, err, want)
	}
}

func TestMkdirAllSyncsEachNewNameOnce(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "one", "tasks")
	fs := &syncRecorder{}
	for range 2 {
		if err := fsatomic.MkdirAllFS(fs, dir, 0o700); err != nil {
			t.Fatal(err)
		}
		requireDir(t, dir, true)
	}
	slices.Sort(fs.synced)
	if want := []string{root, filepath.Join(root, "projects"), filepath.Join(root, "projects", "one")}; !slices.Equal(fs.synced, want) {
		t.Fatalf("synced %q, want each parent of a new directory once: %q", fs.synced, want)
	}

	fs.synced = nil
	sibling := filepath.Join(root, "projects", "one", "queues")
	if err := fsatomic.MkdirAllFS(fs, sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Dir(sibling)}; !slices.Equal(fs.synced, want) {
		t.Fatalf("synced %q for one new directory, want %q", fs.synced, want)
	}
}

// A directory whose name the disk refused must not look like one that is safe.
func TestMkdirAllStartsOverAfterARefusedSync(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "one")
	for _, refusing := range []string{root, filepath.Dir(dir)} {
		fs := &syncRecorder{refusing: refusing}
		if err := fsatomic.MkdirAllFS(fs, dir, 0o700); !errors.Is(err, syscall.EIO) {
			t.Fatalf("with the sync of %s refused: %v, want the refusal", refusing, err)
		}
		requireDir(t, filepath.Dir(dir), false)
	}
	fs := &syncRecorder{}
	if err := fsatomic.MkdirAllFS(fs, dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(fs.synced) != 2 {
		t.Fatalf("synced %q after the refusal, want both parents", fs.synced)
	}
}

func TestMkdirAllUsesAParentItMayNotRead(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "state")
	if err := fsatomic.MkdirAllFS(&syncRecorder{openless: root}, dir, 0o700); err != nil {
		t.Fatal(err)
	}
	requireDir(t, dir, true)
}

func TestMkdirAllRefusesAFileInTheWay(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "taken")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{file, filepath.Join(file, "below")} {
		if err := fsatomic.MkdirAll(dir, 0o700); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("MkdirAll(%s) = %v, want ENOTDIR", dir, err)
		}
	}
}
