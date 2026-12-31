//go:build linux || darwin

package transcript

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func metadataFile(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(dir, "metadata-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func reopenMetadataFile(t *testing.T, f *os.File) *os.File {
	t.Helper()
	r, err := os.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func metadataStat(t *testing.T, f *os.File) os.FileInfo {
	t.Helper()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestIdleMetadataPreservesNativeAttributes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src, dst := metadataFile(t, dir), metadataFile(t, dir)
	if err := src.Chmod(0640); err != nil {
		t.Fatal(err)
	}
	attrs := map[string][]byte{"user.empty": {}, "user.binary": {0, 255, 1, 0}}
	for k, v := range attrs {
		if err := unix.Setxattr(src.Name(), k, v, 0); err != nil {
			t.Fatal(err)
		}
	}
	mtime := time.Unix(1700000000, 123456789)
	if err := os.Chtimes(src.Name(), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	want := metadataStat(t, src)
	if _, err := dst.WriteString("different representation"); err != nil {
		t.Fatal(err)
	}
	if err := CopyReplacementMetadata(src, dst, want); err != nil {
		t.Fatal(err)
	}
	if err := verifyIdleMetadata(reopenMetadataFile(t, src), reopenMetadataFile(t, dst), want); err != nil {
		t.Fatal(err)
	}
	got := metadataStat(t, dst)
	a, b := want.Sys().(*syscall.Stat_t), got.Sys().(*syscall.Stat_t)
	if a.Uid != b.Uid || a.Gid != b.Gid || got.Mode() != want.Mode() || !got.ModTime().Equal(want.ModTime()) {
		t.Errorf("got %d:%d %v %v, want %d:%d %v %v", b.Uid, b.Gid, got.Mode(), got.ModTime(), a.Uid, a.Gid, want.Mode(), want.ModTime())
	}
	for k, v := range attrs {
		var buf [16]byte
		if n, err := unix.Getxattr(dst.Name(), k, buf[:]); err != nil || !bytes.Equal(buf[:n], v) {
			t.Errorf("%s: n=%d bytes=%x err=%v", k, n, buf, err)
		}
	}
}

func TestIdleMetadataRevalidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*os.File) error
	}{
		{"mode", func(f *os.File) error { return f.Chmod(0644) }},
		{"mtime", func(f *os.File) error { return os.Chtimes(f.Name(), time.Time{}, time.Unix(10, 1)) }},
		{"missing", func(f *os.File) error { return unix.Removexattr(f.Name(), "user.test") }},
		{"changed", func(f *os.File) error { return unix.Setxattr(f.Name(), "user.test", []byte{1}, 0) }},
		{"extra", func(f *os.File) error { return unix.Setxattr(f.Name(), "user.extra", nil, 0) }},
		{"link", func(f *os.File) error { return os.Link(f.Name(), f.Name()+"-link") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			src, dst := metadataFile(t, dir), metadataFile(t, dir)
			if err := unix.Setxattr(src.Name(), "user.test", nil, 0); err != nil {
				t.Fatal(err)
			}
			info := metadataStat(t, src)
			if err := prepareIdleMetadata(src, dst, info); err != nil {
				t.Fatal(err)
			}
			if err := finishIdleMetadata(dst, info); err != nil {
				t.Fatal(err)
			}
			if err := tc.mutate(dst); err != nil {
				t.Fatal(err)
			}
			if err := verifyIdleMetadata(src, dst, info); err == nil || errors.Is(err, errArchiveSourceChanged) {
				t.Errorf("stage verification: %v", err)
			}
			if err := src.Truncate(1); err != nil {
				t.Fatal(err)
			}
			if err := verifyIdleMetadata(src, dst, info); !errors.Is(err, errArchiveSourceChanged) {
				t.Errorf("stale source: %v", err)
			}
		})
	}
}

func TestIdleMetadataRefusesUnsupportedPolicy(t *testing.T) {
	acl := []string{"setfacl", "-m", "u:65534:r--"}
	inherit := []string{"setfacl", "-m", "d:u:65534:r--"}
	flags := []string{"chattr", "+d"}
	if runtime.GOOS == "darwin" {
		acl = []string{"chmod", "+a", "everyone allow read"}
		inherit = []string{"chmod", "+a", "everyone allow read,file_inherit"}
		flags = []string{"chflags", "hidden"}
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"source ACL", acl},
		{"source flags", flags},
		{"stage inherits ACL", inherit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := exec.LookPath(tc.args[0]); err != nil {
				t.Skip(err)
			}
			dir := t.TempDir()
			src := metadataFile(t, dir)
			target := src.Name()
			if tc.name == "stage inherits ACL" {
				target = dir
			}
			if out, err := exec.CommandContext(t.Context(), tc.args[0], append(tc.args[1:], target)...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %v: %s", tc.args, err, out)
			}
			dst := metadataFile(t, dir)
			if err := prepareIdleMetadata(src, dst, metadataStat(t, src)); !errors.Is(err, errors.ErrUnsupported) || errors.Is(err, ErrIdleSourceMetadata) != (target == src.Name()) {
				t.Fatalf("unsupported policy: %v", err)
			}
		})
	}
}

func TestIdleMetadataRefusesExistingStageAttributes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src, dst := metadataFile(t, dir), metadataFile(t, dir)
	if err := unix.Setxattr(dst.Name(), "user.inherited", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := prepareIdleMetadata(src, dst, metadataStat(t, src)); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("inherited attributes: %v", err)
	}
}

func TestIdleMetadataRestoreReservation(t *testing.T) {
	t.Parallel()
	f := metadataFile(t, t.TempDir())
	const size = 128<<10 + 1
	if err := reserveIdleRestore(reopenMetadataFile(t, f), size); err == nil || metadataStat(t, f).Size() != 0 {
		t.Fatalf("read-only reservation: %v", err)
	}
	if err := reserveIdleRestore(f, size); err != nil {
		t.Fatal(err)
	}
	info := metadataStat(t, f)
	if allocated := info.Sys().(*syscall.Stat_t).Blocks * 512; allocated < size || info.Size() != size {
		t.Fatalf("allocated %d bytes for %d, logical size %d", allocated, size, info.Size())
	}
	if offset, err := f.Seek(0, io.SeekCurrent); err != nil || offset != 0 {
		t.Fatalf("restore starts at %d: %v", offset, err)
	}
}
