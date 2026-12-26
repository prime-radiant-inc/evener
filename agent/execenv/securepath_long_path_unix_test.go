//go:build linux || darwin

package execenv

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// longPathWorkspace is a workspace holding a folder whose full path is too long
// for the system to report. The folder holds "open/file" and "masked/file".
type longPathWorkspace struct {
	worktree string // the workspace's real path
	linked   string // the same workspace through a linked parent folder
	folder   string // the long folder, relative to the workspace
}

func newLongPathWorkspace(t *testing.T) longPathWorkspace {
	t.Helper()
	// Linux takes the path below the workspace in one call, so that part stays
	// under its limit and the workspace's own path takes the total over it.
	const limit = 4096
	part := strings.Repeat("d", 200)
	base := realTempDir(t)
	w := longPathWorkspace{
		worktree: filepath.Join(base, "real", part, part, "project"),
		linked:   filepath.Join(base, "link", part, part, "project"),
		folder:   strings.TrimSuffix(strings.Repeat(part+"/", 19), "/"),
	}
	if below, full := len(filepath.Join(w.folder, "masked", "file")), len(filepath.Join(w.worktree, w.folder)); below >= limit || full <= limit {
		t.Fatalf("the path is %d bytes long, %d of them below the workspace, want over and under %d", full, below, limit)
	}
	if err := os.MkdirAll(w.worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(w.worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close() //nolint:errcheck
	for _, dir := range []string{"open", "masked"} {
		if err := root.MkdirAll(filepath.Join(w.folder, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := root.WriteFile(filepath.Join(w.folder, dir, "file"), []byte("content"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	folder, err := root.Open(w.folder)
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close() //nolint:errcheck
	if path, err := canonicalPathOfFd(int(folder.Fd())); err == nil && path != "" {
		t.Fatalf("the system reports the long folder's path (%d bytes), want none", len(path))
	}
	return w
}

// The system can't report the path of a file nested deeply enough. A masked
// folder down there is refused under every spelling of the workspace, and the
// folder beside it stays readable.
func TestFileToolsApplyMasksWhereTheSystemReportsNoPath(t *testing.T) {
	t.Parallel()
	w := newLongPathWorkspace(t)
	for name, spelling := range map[string]struct{ root, requested string }{
		"direct":                {w.worktree, w.worktree},
		"linked parent":         {w.worktree, w.linked},
		"root listed as linked": {w.linked, w.linked},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSandboxFS(&sandbox.ResolvedPolicy{
				Mode:        sandbox.ModeWorkspaceWrite,
				FileTool:    sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{spelling.root}, WriteRoots: []string{spelling.root}},
				MaskedPaths: []string{filepath.Join(w.worktree, w.folder, "masked")},
			})
			t.Cleanup(s.close)
			s.canonicalRecheck = false // Linux's setting: an unreported path is no refusal by itself
			folder := filepath.Join(spelling.requested, w.folder)
			masked, open := filepath.Join(folder, "masked"), filepath.Join(folder, "open")

			if got, err := s.readFile("read_file", filepath.Join(open, "file")); err != nil || string(got) != "content" {
				t.Errorf("read of the open file = %q, %v, want its content", got, err)
			}
			if _, err := s.stat("stat", open, true); err != nil {
				t.Errorf("stat of the open folder = %v", err)
			}
			if !s.exists("exists", open) {
				t.Error("the open folder is reported missing")
			}
			if got, err := s.realpath("realpath", open); err != nil || got != filepath.Join(w.worktree, w.folder, "open") {
				t.Errorf("realpath of the open folder = %q, %v, want its real path", got, err)
			}

			if got, err := s.realpath("realpath", spelling.root); err != nil || got != w.worktree {
				t.Errorf("realpath of the workspace = %q, %v, want its real path", got, err)
			}

			_, err := s.readFile("read_file", filepath.Join(masked, "file"))
			wantDenial(t, "read of a masked file", err, sandbox.DenialMasked)
			_, err = s.stat("stat", masked, true)
			wantDenial(t, "stat of the masked folder", err, sandbox.DenialMasked)
			_, err = s.realpath("realpath", masked)
			wantDenial(t, "realpath of the masked folder", err, sandbox.DenialMasked)
			if s.exists("exists", masked) {
				t.Error("the masked folder is reported to exist")
			}
			_, err = s.listDir("list_dir", masked, 1, false)
			wantDenial(t, "listing of the masked folder", err, sandbox.DenialMasked)
			wantDenial(t, "write to a masked file", s.writeFile("write_file", filepath.Join(masked, "file"), []byte("after"), 0o644), sandbox.DenialMasked)
			wantDenial(t, "new folder in the masked one", s.mkdirAll("apply_patch", filepath.Join(masked, "new")), sandbox.DenialMasked)

			entries, err := s.listDir("list_dir", folder, 2, false)
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name)
			}
			if err != nil || !slices.Equal(names, []string{"open", filepath.Join("open", "file")}) {
				t.Errorf("listing = %q, %v, want only the open folder and its file", names, err)
			}
			matches, _, err := s.glob(context.Background(), "glob", folder, "**/file", true, newGlobBudget("glob"))
			if err != nil || !slices.Equal(matches, []string{filepath.Join(w.worktree, w.folder, "open", "file")}) {
				t.Errorf("glob found %d files, %v, want only the open one", len(matches), err)
			}
			found, err := s.grepNative(context.Background(), "content", folder, "", false, 10, "count", 0, nil, nil)
			if err != nil || strings.Count(found, "file") != 1 || strings.Contains(found, "masked") {
				t.Errorf("grep = %q, %v, want only the open file", found, err)
			}
		})
	}
}

// reportNoPaths makes the system report no path for any open file, as Linux does
// without /proc. The test can't be parallel: this swaps a package variable.
func reportNoPaths(t *testing.T) {
	t.Helper()
	orig := canonicalPathForFd
	t.Cleanup(func() { canonicalPathForFd = orig })
	canonicalPathForFd = func(int) (string, error) { return "", os.ErrNotExist }
}

// A session started through a linked parent folder has its workspace and masks
// recorded by their real paths, and they apply under the linked spelling too.
func TestResolvedMasksApplyWhereTheSystemReportsNoPath(t *testing.T) {
	reportNoPaths(t)
	home := realTempDir(t)
	worktree, linked := filepath.Join(home, "real", "project"), filepath.Join(home, "link", "project")
	for _, dir := range []string{"open", "masked"} {
		if err := os.MkdirAll(filepath.Join(worktree, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(worktree, dir, "file"), []byte("content"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(home, "real"), filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	policy, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, DenylistAdd: []string{filepath.Join(worktree, "masked")}},
		sbTestHost(home), linked)
	if err != nil {
		t.Fatal(err)
	}
	s := newSandboxFS(&policy)
	t.Cleanup(s.close)
	s.canonicalRecheck = false // Linux's setting: an unreported path is no refusal by itself

	if got, err := s.realpath("realpath", linked); err != nil || got != worktree {
		t.Errorf("realpath of the workspace = %q, %v, want %q", got, err, worktree)
	}
	if got, err := s.realpath("realpath", worktree); err != nil || got != worktree {
		t.Errorf("realpath of the workspace's real path = %q, %v, want %q", got, err, worktree)
	}
	if got, err := s.readFile("read_file", filepath.Join(linked, "open", "file")); err != nil || string(got) != "content" {
		t.Errorf("read of the open file = %q, %v, want its content", got, err)
	}
	_, err = s.readFile("read_file", filepath.Join(linked, "masked", "file"))
	wantDenial(t, "read of a masked file", err, sandbox.DenialMasked)
	entries, err := s.listDir("list_dir", linked, 1, false)
	if err != nil || len(entries) != 1 || entries[0].Name != "open" {
		t.Errorf("listing = %v, %v, want only the open folder", entries, err)
	}
}

// Approving a folder's path lets it be listed or moved, but shows nothing masked
// in it and doesn't move it with a masked or protected path inside, even where the
// system reports no path for an open folder.
func TestGrantedFolderKeepsItsMaskedAndProtectedPaths(t *testing.T) {
	reportNoPaths(t)

	base := realTempDir(t)
	worktree, outside, link := filepath.Join(base, "project"), filepath.Join(base, "outside"), filepath.Join(base, "link")
	if err := os.Mkdir(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"plain", "masked", "protected"} {
		if err := os.MkdirAll(filepath.Join(outside, dir, "child"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	granted := func(dir string) *sandboxFS {
		s := newSandboxFS(&sandbox.ResolvedPolicy{
			Mode:        sandbox.ModeWorkspaceWrite,
			FileTool:    sandbox.AccessScope{Read: sandbox.ReadAnywhere, WriteRoots: []string{worktree}},
			MaskedPaths: []string{filepath.Join(outside, "masked", "child")},
			Git:         sandbox.GitLayout{ProtectedPaths: []string{filepath.Join(outside, "protected", "child")}},
		})
		t.Cleanup(s.close)
		s.canonicalRecheck = false // Linux's setting: an unreported path is no refusal by itself
		s.grant = invocationGrant{path: filepath.Join(link, dir), target: filepath.Join(outside, dir)}
		return s
	}
	for dir, want := range map[string]int{"plain": 1, "masked": 0} {
		if entries, err := granted(dir).listDir("list_dir", filepath.Join(link, dir), 1, false); err != nil || len(entries) != want {
			t.Errorf("listing of the %s folder = %v, %v, want %d entries", dir, entries, err, want)
		}
	}
	move := func(dir string) error {
		return granted(dir).rename("apply_patch", filepath.Join(link, dir), filepath.Join(worktree, dir))
	}
	if err := move("plain"); err != nil {
		t.Errorf("move of a plain folder = %v", err)
	}
	wantDenial(t, "move of a folder holding a masked path", move("masked"), sandbox.DenialMasked)
	wantDenial(t, "move of a folder holding a protected path", move("protected"), sandbox.DenialGitProtected)
}
