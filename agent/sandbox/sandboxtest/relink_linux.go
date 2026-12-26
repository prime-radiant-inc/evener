//go:build linux

package sandboxtest

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// ReplaceWithLink exchanges dir and a relative link to target, and returns the
// function that exchanges them back.
func ReplaceWithLink(t testing.TB, dir, target string) (restore func()) {
	t.Helper()
	link := dir + ".link"
	rel, err := filepath.Rel(filepath.Dir(link), target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rel, link); err != nil {
		t.Fatal(err)
	}
	exchange := func() {
		if err := unix.Renameat2(unix.AT_FDCWD, dir, unix.AT_FDCWD, link, unix.RENAME_EXCHANGE); err != nil {
			t.Fatalf("exchanging %s with a link: %v", dir, err)
		}
	}
	exchange()
	return exchange
}
