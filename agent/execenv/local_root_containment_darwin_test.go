package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// macOS links have their own permissions, so a link can exist and still not be
// readable. Its location is unknown even when its target is an ordinary file.
func TestResolveUnderRootUnreadableLink(t *testing.T) {
	root := t.TempDir()
	docs := filepath.Join(root, "docs")
	if err := os.Mkdir(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docs, "plan.md"), []byte("plan"), 0o644); err != nil {
		t.Fatal(err)
	}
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
