package transcript

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Run with -- idle-provenance /path/to/tagged-file on APFS. Darwin protects
// the attribute from manual creation, so seed a disposable clone only.
func TestIdleProvenance(t *testing.T) {
	if flag.Arg(0) != "idle-provenance" {
		t.Skip("requires a provenance-bearing APFS file")
	}
	t.Parallel()
	src, err := os.Open(flag.Arg(1))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var buf [4096]byte
	n, err := unix.Fgetxattr(int(src.Fd()), idleProvenance, buf[:])
	if err != nil || n == 0 {
		t.Fatalf("provenance length=%d: %v", n, err)
	}
	path := filepath.Join(t.TempDir(), sharedFileHeader.SessionID+".transcript.jsonl")
	if err := unix.Fclonefileat(int(src.Fd()), unix.AT_FDCWD, path, 0); err != nil {
		t.Fatal(err)
	}
	_, plain := idleProcessFixture(t)
	if err := os.WriteFile(path, plain, 0o600); err != nil {
		t.Fatal(err)
	}
	ageIdleFile(t, path)
	check := func() {
		t.Helper()
		var got [4096]byte
		size, err := unix.Getxattr(path, idleProvenance, got[:])
		if err != nil || size != n || !bytes.Equal(got[:size], buf[:n]) || !bytes.Equal(idleLogicalBytes(t, path), plain) {
			t.Fatalf("provenance or logical bytes changed: size=%d err=%v", size, err)
		}
	}
	check()
	requireIdleConversion(t, path, true)
	check()
	w, _, err := OpenWriterForSession(path, sharedFileHeader.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	check()
	if !bytes.Equal(idleBytes(t, path), plain) {
		t.Fatal("restore changed physical bytes")
	}
}

func TestIdleOversizedSourceAttribute(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src, dst := metadataFile(t, dir), metadataFile(t, dir)
	if err := unix.Fsetxattr(int(src.Fd()), "user.large", make([]byte, 65537), unix.XATTR_CREATE); err != nil {
		t.Fatal(err)
	}
	if err := prepareIdleMetadata(src, dst, metadataStat(t, src)); !errors.Is(err, ErrIdleSourceMetadata) {
		t.Fatalf("oversized source attribute: %v", err)
	}
}
