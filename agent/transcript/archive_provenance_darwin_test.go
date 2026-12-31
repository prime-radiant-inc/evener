package transcript

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/transcript/internal/archivefixture"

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
	n, err := unix.Fgetxattr(int(src.Fd()), "com.apple.provenance", buf[:])
	if err != nil || n == 0 {
		t.Fatalf("provenance length=%d: %v", n, err)
	}
	path := filepath.Join(t.TempDir(), sharedFileHeader.SessionID+".transcript.jsonl")
	if err := unix.Fclonefileat(int(src.Fd()), unix.AT_FDCWD, path, 0); err != nil {
		t.Fatal(err)
	}
	_, plain := idleProcessFixture(t)
	if err := os.WriteFile(path, archivefixture.Encode(t, plain), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		var got [4096]byte
		size, err := unix.Getxattr(path, "com.apple.provenance", got[:])
		if err != nil || size != n || !bytes.Equal(got[:size], buf[:n]) || !bytes.Equal(idleLogicalBytes(t, path), plain) {
			t.Fatalf("provenance or logical bytes changed: size=%d err=%v", size, err)
		}
	}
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
