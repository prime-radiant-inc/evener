package testfs

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// failingTB records the failure a helper reports instead of failing this test.
type failingTB struct {
	testing.TB
	failure string
}

func (f *failingTB) Helper() {}

func (f *failingTB) Fatalf(format string, args ...any) {
	f.failure = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func TestWriteFileCreatesMissingParentsAndWritesContent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	refDir := filepath.Join(root, "reference-dir")
	if err := os.MkdirAll(refDir, 0o755); err != nil {
		t.Fatalf("create reference directory: %v", err)
	}
	refDirInfo, err := os.Stat(refDir)
	if err != nil {
		t.Fatalf("stat reference directory: %v", err)
	}
	refFile := filepath.Join(root, "reference-file")
	if err := os.WriteFile(refFile, []byte("mode"), 0o644); err != nil {
		t.Fatalf("create reference file: %v", err)
	}
	refFileInfo, err := os.Stat(refFile)
	if err != nil {
		t.Fatalf("stat reference file: %v", err)
	}
	path := filepath.Join(root, "nested", "deeper", "file.txt")
	WriteFile(t, path, "first")
	for _, dir := range []string{filepath.Join(root, "nested"), filepath.Join(root, "nested", "deeper")} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat created parent directory %s: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("created parent %s is not a directory", dir)
		}
		if got, want := info.Mode().Perm(), refDirInfo.Mode().Perm(); got != want {
			t.Fatalf("created parent %s mode = %04o, want %04o", dir, got, want)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat written file: %v", err)
	}
	if got, want := info.Mode().Perm(), refFileInfo.Mode().Perm(); got != want {
		t.Fatalf("written file mode = %04o, want %04o", got, want)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read written file: %v", err)
	}
	if string(got) != "first" {
		t.Fatalf("written content = %q, want %q", got, "first")
	}
}

func TestWriteFileOverwritesExistingContent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "file.txt")
	WriteFile(t, path, "old")
	WriteFile(t, path, "new")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read overwritten file: %v", err)
	}
	if string(got) != "new" {
		t.Fatalf("overwritten content = %q, want %q", got, "new")
	}
}

func TestWriteFileFailsWhenParentIsAFile(t *testing.T) {
	t.Parallel()
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, []byte("blocking"), 0o644); err != nil {
		t.Fatalf("write blocking parent file: %v", err)
	}
	rec := &failingTB{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		WriteFile(rec, filepath.Join(parent, "child.txt"), "content")
	}()
	<-done
	if rec.failure == "" {
		t.Fatal("WriteFile succeeded when the parent path is a file; want the test failed")
	}
}
