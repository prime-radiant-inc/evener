//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestExportATIFAppliesUmaskOnlyToNewFiles(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	dir := t.TempDir()
	src := w3sub_writeATIFTranscript(t, dir)
	out := filepath.Join(dir, "trajectory.json")
	checkExport := func(want os.FileMode) {
		t.Helper()
		if err := exportATIF(src, out, ""); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(out)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("export mode = %04o, want %04o", got, want)
		}
	}
	checkExport(0o600)
	if err := os.Chmod(out, 0o664); err != nil {
		t.Fatal(err)
	}
	checkExport(0o664)
}
