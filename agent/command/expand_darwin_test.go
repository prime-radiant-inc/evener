//go:build darwin

package command

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/execenv"
)

// TestExpand_AtFileUnresolvedLinkIsNotRead proves @file gives a marker when the
// referenced file or the working directory does not resolve.
func TestExpand_AtFileUnresolvedLinkIsNotRead(t *testing.T) {
	const body = "TARGET BODY"
	target := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(target, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	unreadableLink := func(t *testing.T, target string) string {
		t.Helper()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := unix.Fchmodat(unix.AT_FDCWD, link, 0, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Readlink(link); err == nil {
			t.Skip("this user can read a mode-0 symlink")
		}
		return link
	}
	expand := func(t *testing.T, workDir, name string) {
		t.Helper()
		got, err := Expand(context.Background(), "@"+name, "", execenv.NewLocalExecutionEnvironment(workDir))
		if err != nil {
			t.Fatalf("Expand: %v", err)
		}
		if strings.Contains(got, body) || !strings.Contains(got, name) {
			t.Errorf("got %q, want a marker naming %q without the target's content", got, name)
		}
	}

	t.Run("file", func(t *testing.T) {
		link := unreadableLink(t, target)
		expand(t, filepath.Dir(link), filepath.Base(link))
	})
	t.Run("working directory", func(t *testing.T) {
		expand(t, unreadableLink(t, filepath.Dir(target)), filepath.Base(target))
	})
}
