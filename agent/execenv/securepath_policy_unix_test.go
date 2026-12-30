//go:build linux || darwin

package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
)

// wantDenial fails unless err is a file-tool denial of the given kind.
func wantDenial(t *testing.T, operation string, err error, kind sandbox.DenialReason) {
	t.Helper()
	var denied *sandbox.DeniedError
	if !errors.As(err, &denied) || denied.ReasonKind != kind {
		t.Errorf("%s = %v, want a denial of kind %v", operation, err, kind)
	}
}

// A workspace may be reached through a linked parent folder, a spelling the
// policy doesn't list. Its masked and protected paths are refused all the same.
func TestFileToolsApplyThePolicyThroughALinkedParent(t *testing.T) {
	t.Parallel()
	base := realTempDir(t)
	worktree := filepath.Join(base, "real", "project")
	masked, protected := filepath.Join(worktree, "masked"), filepath.Join(worktree, "protected")
	for _, dir := range []string{masked, protected} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("before"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	s := newSandboxFS(&sandbox.ResolvedPolicy{
		Mode:        sandbox.ModeWorkspaceWrite,
		FileTool:    sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{worktree}, WriteRoots: []string{worktree}},
		MaskedPaths: []string{masked},
		Git:         sandbox.GitLayout{ProtectedPaths: []string{protected}},
	})
	t.Cleanup(s.close)

	for name, root := range map[string]string{"direct": worktree, "linked parent": filepath.Join(base, "link", "project")} {
		t.Run(name, func(t *testing.T) {
			_, err := s.readFile("read_file", filepath.Join(root, "masked", "file"))
			wantDenial(t, "read of a masked file", err, sandbox.DenialMasked)
			for dir, kind := range map[string]sandbox.DenialReason{"masked": sandbox.DenialMasked, "protected": sandbox.DenialGitProtected} {
				wantDenial(t, "write to a "+dir+" file", s.writeFile("write_file", filepath.Join(root, dir, "file"), []byte("after"), 0o644), kind)
				wantDenial(t, "new folder in a "+dir+" one", s.mkdirAll("apply_patch", filepath.Join(root, dir, "new")), kind)
			}
		})
	}
	for _, dir := range []string{masked, protected} {
		if got, err := os.ReadFile(filepath.Join(dir, "file")); err != nil || string(got) != "before" {
			t.Errorf("%s holds %q, %v, want it unchanged", dir, got, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "new")); !os.IsNotExist(err) {
			t.Errorf("a refused folder was made in %s: %v", dir, err)
		}
	}
}

// New folders are made one at a time, and never through a link.
func TestFileToolsMakeNoFolderThroughALink(t *testing.T) {
	t.Parallel()
	s, home, worktree := newSB(t, sandbox.ModeWorkspaceWrite)
	outside := filepath.Join(home, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(worktree, "link")); err != nil {
		t.Fatal(err)
	}
	wantDenial(t, "mkdirAll", s.mkdirAll("apply_patch", filepath.Join(worktree, "link", "new")), sandbox.DenialSymlink)
	wantDenial(t, "writeFile", s.writeFile("write_file", filepath.Join(worktree, "link", "new", "file"), []byte("x"), 0o644), sandbox.DenialSymlink)
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Errorf("the linked folder holds %v, %v, want nothing", entries, err)
	}
}

// A link inside the workspace is refused under every spelling of the workspace,
// even one that leads back to the workspace itself.
func TestFileToolsRefuseALinkBackToTheWorkspace(t *testing.T) {
	t.Parallel()
	s, home, worktree := newSB(t, sandbox.ModeWorkspaceWrite)
	if err := os.WriteFile(filepath.Join(worktree, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(worktree, filepath.Join(worktree, "self")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{worktree, filepath.Join(home, "link", "project")} {
		if _, err := s.readFile("read_file", filepath.Join(root, "file")); err != nil {
			t.Errorf("read of a plain file = %v", err)
		}
		_, err := s.readFile("read_file", filepath.Join(root, "self", "file"))
		wantDenial(t, "read through the link", err, sandbox.DenialSymlink)
	}
}

// Approving one path lets a write leave the workspace. It doesn't open a masked
// or protected path.
func TestGrantedWriteKeepsMaskedAndProtectedPathsClosed(t *testing.T) {
	t.Parallel()
	base := realTempDir(t)
	masked, protected := filepath.Join(base, "masked"), filepath.Join(base, "protected")
	for _, file := range []string{masked, protected} {
		if err := os.WriteFile(file, []byte("before"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for file, kind := range map[string]sandbox.DenialReason{masked: sandbox.DenialMasked, protected: sandbox.DenialGitProtected} {
		s := newSandboxFS(&sandbox.ResolvedPolicy{
			Mode:        sandbox.ModeRestricted,
			FileTool:    sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly},
			MaskedPaths: []string{masked},
			Git:         sandbox.GitLayout{ProtectedPaths: []string{protected}},
		})
		t.Cleanup(s.close)
		s.grant = invocationGrant{path: file, target: file}
		wantDenial(t, "granted write", s.writeFile("write_file", file, []byte("after"), 0o644), kind)
		if got, err := os.ReadFile(file); err != nil || string(got) != "before" {
			t.Errorf("%s holds %q, %v, want it unchanged", file, got, err)
		}
	}
}

// A glob pattern can name a parent folder. It finds nothing outside the workspace.
func TestGlobFindsNothingOutsideTheWorkspace(t *testing.T) {
	t.Parallel()
	s, home, worktree := newSB(t, sandbox.ModeRestricted)
	for _, dir := range []string{filepath.Join(home, "outside"), filepath.Join(worktree, "sub")} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, _, err := s.glob(t.Context(), "glob", worktree, "*/file", true, newGlobBudget("glob")); err != nil || len(got) != 1 {
		t.Fatalf("glob inside the workspace = %v, %v, want one file", got, err)
	}
	for _, pattern := range []string{"../outside/file", "../outside/*", "../*/file", "sub/../../outside/*", "{../outside,sub/../../outside}/*"} {
		if got, _, _ := s.glob(t.Context(), "glob", worktree, pattern, true, newGlobBudget("glob")); len(got) != 0 {
			t.Errorf("glob of %s = %v, want nothing", pattern, got)
		}
	}
}

// The path the system reports for an opened file settles where it is. A file
// reported in a protected place is refused, and so is one with no reported path
// where the platform requires one, whether the path was in the workspace, readable
// outside it, or approved.
func TestFileToolsJudgeTheReportedPath(t *testing.T) {
	// Not parallel: it swaps the package's canonicalPathForFd.
	base := realTempDir(t)
	worktree, outside, guarded := filepath.Join(base, "project"), filepath.Join(base, "outside"), filepath.Join(base, "guarded")
	for _, dir := range []string{worktree, outside, guarded} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	inside, elsewhere := filepath.Join(worktree, "file"), filepath.Join(outside, "file")
	for _, file := range []string{inside, elsewhere} {
		if err := os.WriteFile(file, []byte("before"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	orig := canonicalPathForFd
	t.Cleanup(func() { canonicalPathForFd = orig })
	for _, tc := range []struct {
		name        string
		report      func(int) (string, error)
		required    bool
		read, write sandbox.DenialReason
	}{
		{"no path where one is required", func(int) (string, error) { return "", os.ErrNotExist }, true, sandbox.DenialMasked, sandbox.DenialGitProtected},
		{"a masked place", func(int) (string, error) { return guarded, nil }, false, sandbox.DenialMasked, sandbox.DenialMasked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSandboxFS(&sandbox.ResolvedPolicy{
				Mode:        sandbox.ModeWorkspaceWrite,
				FileTool:    sandbox.AccessScope{Read: sandbox.ReadAnywhere, WriteRoots: []string{worktree}},
				MaskedPaths: []string{guarded},
			})
			t.Cleanup(s.close)
			s.canonicalRecheck = tc.required
			canonicalPathForFd = tc.report

			_, err := s.readFile("read_file", inside)
			wantDenial(t, "read in the workspace", err, tc.read)
			_, err = s.readFile("read_file", elsewhere)
			wantDenial(t, "read outside it", err, tc.read)
			wantDenial(t, "write", s.writeFile("write_file", inside, []byte("after"), 0o600), tc.write)
			wantDenial(t, "delete", s.remove("apply_patch", inside), tc.write)
			s.grant = invocationGrant{path: elsewhere, target: elsewhere}
			wantDenial(t, "approved write", s.writeFile("write_file", elsewhere, []byte("after"), 0o600), tc.write)
			for _, file := range []string{inside, elsewhere} {
				if got, err := os.ReadFile(file); err != nil || string(got) != "before" {
					t.Errorf("%s holds %q (%v), want it unchanged", file, got, err)
				}
			}
		})
	}
}

// A config may include a file by a path through a linked folder. The file tools
// keep the link and the file as they are and write everything else, by the path
// the project was opened at, by a relative path and by the real path.
func TestFileToolsWriteBesideAnIncludeThroughALinkedParent(t *testing.T) {
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			base := realTempDir(t)
			data, parent := filepath.Join(base, "data", "me"), filepath.Join(base, "me")
			if err := os.MkdirAll(filepath.Join(data, "project", "kept"), 0o755); err != nil {
				t.Fatal(err)
			}
			opened := filepath.Join(parent, "project")
			for link, target := range map[string]string{parent: data, filepath.Join(data, "project", "folder"): "kept"} {
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			gittest.Run(t, opened, "init", "-q")
			for _, included := range []string{"shared.cfg", "folder/other.cfg"} {
				if err := os.WriteFile(filepath.Join(opened, included), []byte("[user]\n\tname = x\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, opened, "config", "--add", "include.path", filepath.Join(opened, included))
			}
			env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: mode}, sbTestHost(realTempDir(t)), opened)
			for _, dir := range []string{opened, "", filepath.Join(data, "project")} {
				for _, file := range []string{"main.go", "kept/main.go"} {
					if _, err := env.WriteFile(filepath.Join(dir, file), "package main\n"); err != nil {
						t.Errorf("writing %s: %v", filepath.Join(dir, file), err)
					}
				}
				for _, held := range []string{"shared.cfg", "kept/other.cfg", "folder/other.cfg", "folder", ".git/config"} {
					if _, err := env.WriteFile(filepath.Join(dir, held), "x"); err == nil {
						t.Errorf("wrote %s", filepath.Join(dir, held))
					}
				}
			}
		})
	}
}

// The file tools open a chosen root with no symlink in its path: a workspace
// that is now a link to somewhere else is refused rather than followed.
func TestFileToolsRefuseAWorkspaceThatIsNowALink(t *testing.T) {
	laneA, _, home := twoLanes(t)
	env := NewLocalExecutionEnvironment(laneA)
	env.Sandbox = resolvedAt(t, home, laneA, sandbox.ModeWorkspaceWrite)

	elsewhere := evalSym(t, t.TempDir())
	if err := os.Rename(laneA, laneA+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, laneA); err != nil {
		t.Fatal(err)
	}
	if _, err := env.WriteFile(filepath.Join(laneA, "written"), "x"); err == nil {
		t.Error("a write through a workspace that is now a link succeeded")
	}
	if _, err := os.Lstat(filepath.Join(elsewhere, "written")); !os.IsNotExist(err) {
		t.Errorf("a write landed behind the link: %v", err)
	}
}

// An extra writable root missing when the policy was built and created since
// as a link is never written through.
func TestFileToolsRefuseAMissingExtraRootCreatedAsALink(t *testing.T) {
	laneA, _, home := twoLanes(t)
	base := evalSym(t, t.TempDir())
	extra, outside := filepath.Join(base, "extra"), filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	net := true
	rp, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net, ExtraWritableRoots: []string{extra}},
		sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true},
		laneA)
	if err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(laneA)
	env.Sandbox = &rp
	if err := os.Symlink(outside, extra); err != nil {
		t.Fatal(err)
	}
	if _, err := env.WriteFile(filepath.Join(extra, "written"), "x"); err == nil {
		t.Error("a write through an extra root created as a link succeeded")
	}
	if _, err := os.Lstat(filepath.Join(outside, "written")); !os.IsNotExist(err) {
		t.Errorf("a write landed behind the link: %v", err)
	}
}
