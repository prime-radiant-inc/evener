//go:build unix

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOpenSessionScratchUsesPerUserLayout(t *testing.T) {
	base := canonicalTempDir(t)
	s, err := OpenSessionScratch(base, "ROOT", "CHILD")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Cleanup() }()
	user := filepath.Join(base, fmt.Sprintf("evener-%d", os.Getuid()))
	if want := filepath.Join(user, "scratch", "ROOT", "CHILD"); s.Dir != want {
		t.Fatalf("Dir = %q, want %q", s.Dir, want)
	}
	assertMode(t, user, 0o711)
	assertMode(t, s.Dir, 0o700)
	if got := SessionScratchDirPath(base, "ROOT", "CHILD"); got != s.Dir {
		t.Fatalf("SessionScratchDirPath = %q, want %q", got, s.Dir)
	}
	if got := SessionScratchBaseOf(s.Dir); got != base {
		t.Fatalf("SessionScratchBaseOf = %q, want %q", got, base)
	}
}

func TestOpenSessionScratchRefusesSymlinkedUserDir(t *testing.T) {
	base, elsewhere := canonicalTempDir(t), t.TempDir()
	if err := os.Symlink(elsewhere, UserTempDir(base)); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSessionScratch(base, "ROOT", "ROOT"); err == nil {
		t.Fatal("accepted a symlinked per-user directory")
	}
	assertEmptyDir(t, elsewhere)
}

func TestOpenSessionScratchRecreatesDeletedUserDir(t *testing.T) {
	base := canonicalTempDir(t)
	for range 2 {
		s, err := OpenSessionScratch(base, "ROOT", "ROOT")
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(s.Retain(), os.RemoveAll(UserTempDir(base))); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUserTempDirOwnedByAnotherUserIsRefused(t *testing.T) {
	base := canonicalTempDir(t)
	user := UserTempDir(base)
	if err := os.Mkdir(user, 0o700); err != nil {
		t.Fatal(err)
	}
	previous := scratchDirOwnedByProcess
	scratchDirOwnedByProcess = func(os.FileInfo) bool { return false }
	t.Cleanup(func() { scratchDirOwnedByProcess = previous })

	for name, open := range map[string]func() (*SessionScratch, error){
		"named":      func() (*SessionScratch, error) { return OpenSessionScratch(base, "ROOT", "ROOT") },
		"disposable": func() (*SessionScratch, error) { return NewSessionScratch(base) },
	} {
		if _, err := open(); err == nil || !strings.Contains(err.Error(), user) {
			t.Errorf("%s scratch: err = %v, want a refusal naming %s", name, err, user)
		}
	}
	assertEmptyDir(t, user)
}

// Another user's per-user directory cannot be looked into; removal skips it
// rather than reporting that.
func TestRemoveSessionScratchTreeSkipsAnotherUsersDir(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root looks into any directory")
	}
	base := isolateSessionScratchTreeBase(t)
	user := UserTempDir(base)
	if err := os.Mkdir(user, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(user, 0o700) })
	previous := scratchDirOwnedByProcess
	scratchDirOwnedByProcess = func(os.FileInfo) bool { return false }
	t.Cleanup(func() { scratchDirOwnedByProcess = previous })

	if err := RemoveSessionScratchTree("ROOT"); err != nil {
		t.Fatalf("RemoveSessionScratchTree: %v", err)
	}
}

// Nothing is swept, listed or removed through a per-user directory that is a
// symlink.
func TestASymlinkedUserDirIsNeverReclaimedThrough(t *testing.T) {
	elsewhere := canonicalTempDir(t)
	s, err := OpenSessionScratch(elsewhere, "ROOT", "ROOT")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Retain(); err != nil {
		t.Fatal(err)
	}
	disposable, err := NewSessionScratch(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	if err := disposable.Retain(); err != nil {
		t.Fatal(err)
	}
	aged := time.Now().Add(-2 * crashedSessionScratchMaxAge)
	if err := os.Chtimes(disposable.Dir, aged, aged); err != nil {
		t.Fatal(err)
	}

	base := isolateSessionScratchTreeBase(t)
	user := UserTempDir(base)
	if err := os.Symlink(UserTempDir(elsewhere), user); err != nil {
		t.Fatal(err)
	}

	if err := SweepCrashedSessionScratch(); err == nil || !strings.Contains(err.Error(), user) {
		t.Errorf("sweep err = %v, want a refusal naming %s", err, user)
	}
	if got := SessionScratchTreeRootIDs(context.Background()); slices.Contains(got, "ROOT") {
		t.Errorf("SessionScratchTreeRootIDs listed %v through a symlink", got)
	}
	if err := RemoveSessionScratchTree("ROOT"); err != nil {
		t.Errorf("RemoveSessionScratchTree: %v", err)
	}
	if SessionScratchDirOwned(SessionScratchDirPath(base, "ROOT", "ROOT")) {
		t.Error("a scratch reached through a symlinked per-user directory passed as owned")
	}
	for _, dir := range []string{s.Dir, disposable.Dir} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("reclaimed %s through a symlinked per-user directory: %v", dir, err)
		}
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode() & (os.ModePerm | os.ModeSticky); got != want {
		t.Errorf("mode of %s = %v, want %v", path, got, want)
	}
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%s holds %v, want nothing", dir, entries)
	}
}
