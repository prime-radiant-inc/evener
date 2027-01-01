//go:build linux || darwin

package execenv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testwait"
)

// TestBrowseJudgesDescendantsAgainstTheOpenedDirectorysSpelling pins the mask
// judgement for everything reached through a browse base. A caller can name a
// directory in another letter case than the filesystem stores (a
// case-insensitive APFS or Linux volume), and descendants built from the
// caller's spelling would match none of a mask listed in the stored spelling.
// The base is opened through the policy, so the kernel's own path for that fd
// is the spelling every descendant must be judged in. The test skips on a
// case-sensitive volume, where no spelling can differ.
func TestBrowseJudgesDescendantsAgainstTheOpenedDirectorysSpelling(t *testing.T) {
	t.Parallel()
	parent := realTempDir(t)
	storedConfig := filepath.Join(parent, "casehome", ".config", "evener")
	mkdirAll(t, storedConfig)
	const secret = "EVENER-HIDDEN-SECRET"
	writeTestFile(t, filepath.Join(storedConfig, "secret.txt"), secret+"\n")
	spelled := filepath.Join(parent, "CaseHome", ".Config")
	if _, err := os.Stat(spelled); err != nil {
		t.Skip("this volume is case-sensitive")
	}

	rp := &sandbox.ResolvedPolicy{
		Mode:        sandbox.ModeReadOnly,
		FileTool:    sandbox.AccessScope{Read: sandbox.ReadAnywhere},
		MaskedPaths: []string{storedConfig},
	}
	s := newSandboxFS(rp)
	t.Cleanup(s.close)

	entries, err := s.listDir("list_dir", spelled, 2, false)
	if err != nil {
		t.Fatalf("listDir: %v", err)
	}
	for _, e := range entries {
		if e.Name == "evener" {
			t.Errorf("a masked subtree was listed through a case-variant parent spelling: %+v", entries)
		}
	}

	matches, _, err := s.glob(context.Background(), "glob", spelled, "**/secret.txt", false, newGlobBudget("glob"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(matches) != 0 {
		t.Errorf("a masked file was returned through a case-variant base: %v", matches)
	}

	out, err := s.grepNative(context.Background(), secret, spelled, "", false, 10, "content", 0, nil, nil)
	if err != nil {
		t.Fatalf("grepNative: %v", err)
	}
	if strings.Contains(out, secret) {
		t.Errorf("a masked subtree was searched through a case-variant base:\n%s", out)
	}

	// A base inside the mask, named in another case, is still the masked
	// directory: the open rechecks the fd's canonical path.
	maskedBase := filepath.Join(parent, "CaseHome", ".Config", "EVENER")
	if _, err := s.listDir("list_dir", maskedBase, 1, false); err == nil {
		t.Errorf("a browse base inside the mask must be denied, however it is spelled")
	}
}

// TestBrowseBasePathUsesTheOpenedDirectorysKernelPath pins the spelling seam
// itself on every platform: the path handed to the walk is the directory the
// descriptor refers to, not the spelled path used to open it. It runs on a
// case-sensitive volume too, where the difference is a symlinked ancestor.
func TestBrowseBasePathUsesTheOpenedDirectorysKernelPath(t *testing.T) {
	t.Parallel()
	base := realTempDir(t)
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(link, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open %s: %v", link, err)
	}
	defer func() { _ = unix.Close(fd) }()
	if got := browseBasePath(fd, link); got != target {
		t.Errorf("browseBasePath(%q) = %q, want the opened directory %q", link, got, target)
	}
}

// TestListDirEntryMetadataResolvesBeneathFd: a confined ListDirectory must fill
// each entry's Size/IsExec from the entry beneath the listing directory fd, never
// from a same-named path at the host root. readDirEntries wraps a dup of the
// directory fd as os.NewFile(fd, ""), whose DirEntry.Info() lstat's "/"+name, so
// before the fix an entry named after a host root path inherited that path's
// size/mode and any other name silently lost its size.
func TestListDirEntryMetadataResolvesBeneathFd(t *testing.T) {
	t.Parallel()
	s, _, worktree := newSB(t, sandbox.ModeRestricted)

	content := []byte("abc")
	// "etc" exists at the host root (a 0755 directory on Linux/macOS); the listed
	// entry is a 3-byte 0644 regular file, so host-root resolution reports the
	// wrong size and sets the exec bit.
	if err := os.WriteFile(filepath.Join(worktree, "etc"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	// A name absent from the host root: host-root resolution drops size entirely.
	if err := os.WriteFile(filepath.Join(worktree, "canary-no-such"), content, 0o600); err != nil {
		t.Fatal(err)
	}

	ents, err := s.listDir("list_dir", worktree, 1, false)
	if err != nil {
		t.Fatalf("listDir: %v", err)
	}
	byName := map[string]DirEntry{}
	for _, e := range ents {
		byName[e.Name] = e
	}

	etc, ok := byName["etc"]
	if !ok {
		t.Fatalf("listing omitted etc: %+v", ents)
	}
	if etc.Size != int64(len(content)) {
		t.Errorf("etc Size = %d, want %d (host-root metadata leaked)", etc.Size, len(content))
	}
	if etc.IsExec {
		t.Errorf("etc IsExec = true, want false (mode 0644)")
	}

	canary, ok := byName["canary-no-such"]
	if !ok {
		t.Fatalf("listing omitted canary-no-such: %+v", ents)
	}
	if canary.Size != int64(len(content)) {
		t.Errorf("canary-no-such Size = %d, want %d (metadata dropped)", canary.Size, len(content))
	}
}

// A write that fails leaves the target as it was and no temporary file beside it.
func TestAtomicWriteAtFailureLeavesTheDirectoryUnchanged(t *testing.T) {
	// Not parallel: it swaps the package's secureWrite.
	orig := secureWrite
	t.Cleanup(func() { secureWrite = orig })
	for _, tc := range []struct {
		name  string
		write func(int, []byte) (int, error)
		leaf  string
		want  error
	}{
		{"the write fails", func(int, []byte) (int, error) { return 0, unix.ENOSPC }, "target", unix.ENOSPC},
		{"the rename fails", orig, "directory", unix.EISDIR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "target"), []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(dir, "directory"), 0o700); err != nil {
				t.Fatal(err)
			}
			fd, err := openRootDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = unix.Close(fd) })

			secureWrite = tc.write
			if err := atomicWriteAt(fd, tc.leaf, []byte("new"), 0o600); !errors.Is(err, tc.want) {
				t.Fatalf("atomicWriteAt = %v, want %v", err, tc.want)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "target")); err != nil || string(got) != "old" {
				t.Fatalf("target = %q (%v), want it unchanged", got, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 2 {
				t.Fatalf("directory holds %v (%v), want only the target and the directory", entries, err)
			}
		})
	}
}

// The re-validation also judges the directory actually opened, not only the
// path checked just before: a content root that opens as another directory is
// refused.
func TestFileToolsJudgeTheOpenedCarveOutRoot(t *testing.T) {
	// Not parallel: it swaps the package's canonicalPathForFd.
	home := realTempDir(t)
	worktree := filepath.Join(home, "project")
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	for _, dir := range []string{worktree, cache} {
		mkdirAll(t, dir)
	}
	content := filepath.Join(cache, "content.txt")
	if err := os.WriteFile(content, []byte("plugin content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := sbTestHost(home)
	host.EvenerContentRoots = []string{cache}
	policy := sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}
	if _, err := sbTestEnv(t, policy, host, worktree).ReadFile(content, nil, nil); err != nil {
		t.Fatalf("read_file through an intact content root: %v", err)
	}

	orig := canonicalPathForFd
	t.Cleanup(func() { canonicalPathForFd = orig })
	canonicalPathForFd = func(fd int) (string, error) {
		path, err := orig(fd)
		if path == cache {
			path = filepath.Join(home, "elsewhere")
		}
		return path, err
	}
	_, err := sbTestEnv(t, policy, host, worktree).ReadFile(content, nil, nil)
	mustDenied(t, err, "read_file through a content root that opened as another directory")
}

// A write the system interrupts before any byte lands starts again.
func TestWriteFileRetriesAnInterruptedWrite(t *testing.T) {
	// Not parallel: it swaps the package's secureWrite.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	orig := secureWrite
	t.Cleanup(func() { secureWrite = orig })
	interrupted := false
	secureWrite = func(fd int, data []byte) (int, error) {
		if !interrupted {
			interrupted = true
			return 0, unix.EINTR
		}
		return orig(fd, data)
	}
	target := filepath.Join(worktree, "target")
	if _, err := env.WriteFile(target, "new"); err != nil {
		t.Fatalf("WriteFile after an interrupted write = %v", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "new" {
		t.Fatalf("target = %q (%v), want the whole content", got, err)
	}
	if !interrupted {
		t.Fatal("the write was never interrupted")
	}
}

// Some filesystems report a failed write only when the file closes. The target
// then keeps its old content and no temporary file stays behind.
func TestWriteFileReportsAFailedClose(t *testing.T) {
	// Not parallel: it swaps the package's secureClose.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	target := filepath.Join(worktree, "target")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(worktree)
	if err != nil {
		t.Fatal(err)
	}
	orig := secureClose
	t.Cleanup(func() { secureClose = orig })
	secureClose = func(fd int) error {
		if err := orig(fd); err != nil {
			return err
		}
		return unix.EDQUOT
	}
	if _, err := env.WriteFile(target, "new"); !errors.Is(err, unix.EDQUOT) {
		t.Fatalf("WriteFile = %v, want %v", err, unix.EDQUOT)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "old" {
		t.Fatalf("target = %q (%v), want it unchanged", got, err)
	}
	after, err := os.ReadDir(worktree)
	if err != nil || len(after) != len(before) {
		t.Fatalf("workspace holds %v (%v), want only what it held before", after, err)
	}
}

// A folder that stops reading partway through a listing fails the listing, so
// a partial tree never looks complete.
func TestListDirectoryReportsAFolderThatStopsReading(t *testing.T) {
	// Not parallel: it swaps the package's secureReadDirEntries.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	listed := filepath.Join(worktree, "listed")
	mkdirAll(t, filepath.Join(listed, "child"))
	orig := secureReadDirEntries
	t.Cleanup(func() { secureReadDirEntries = orig })
	for name, failing := range map[string]int{"the listed folder": 1, "a folder inside it": 2} {
		t.Run(name, func(t *testing.T) {
			reads := 0
			secureReadDirEntries = func(fd int) ([]os.DirEntry, error) {
				if reads++; reads == failing {
					return nil, unix.EIO
				}
				return orig(fd)
			}
			if entries, err := env.ListDirectory(listed, 2); !errors.Is(err, unix.EIO) {
				t.Fatalf("ListDirectory = %v, %v, want %v", entries, err, unix.EIO)
			}
		})
	}
}

// A folder the user may not open is listed by name, and the rest of the
// listing continues.
func TestListDirectoryContinuesPastAFolderItCannotOpen(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root opens every folder")
	}
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	listed := filepath.Join(worktree, "listed")
	closed := filepath.Join(listed, "closed")
	mkdirAll(t, closed)
	if err := os.WriteFile(filepath.Join(listed, "later"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
	entries, err := env.ListDirectory(listed, 2)
	if err != nil {
		t.Fatalf("ListDirectory = %v", err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	if want := []string{"closed", "later"}; !slices.Equal(names, want) {
		t.Fatalf("listed %v, want %v", names, want)
	}
}

// Nothing exists beneath a folder that does not.
func TestFileExistsIsFalseBeneathAMissingFolder(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	if env.FileExists(filepath.Join(worktree, "missing", "file")) {
		t.Fatal("a file beneath a missing folder exists")
	}
}

// An approval for an out-of-roots path targets the resolved location: the
// containment denial names where a grant would land (every symlink in the
// parent resolved), and the grant writes or reads exactly there. These tests
// spell the outside path through an un-canonicalized temp dir on purpose, so on
// macOS they also cross the /var → /private/var symlink.

// symlinkedOutside builds, outside every root, a real directory and a symlink
// naming it, and returns the real directory's canonical path and the link.
func symlinkedOutside(t *testing.T) (realDir, link string) {
	t.Helper()
	base := t.TempDir()
	realDir = filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link = filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	return evalSym(t, realDir), link
}

func TestDenial_OutsideRootsNamesResolvedGrantTarget(t *testing.T) {
	t.Parallel()
	realDir, link := symlinkedOutside(t)
	writeTestFile(t, filepath.Join(realDir, "existing.txt"), "x")
	plain := filepath.Join(realTempDir(t), "plain.txt")
	cases := []struct {
		name       string
		op         func(s *sandboxFS, abs string) error
		abs        string
		wantTarget string
	}{
		{"write through symlink", sbWrite, filepath.Join(link, "target.txt"), filepath.Join(realDir, "target.txt")},
		{"read through symlink", sbRead, filepath.Join(link, "existing.txt"), filepath.Join(realDir, "existing.txt")},
		{"write without symlink", sbWrite, plain, plain},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newSB(t, sandbox.ModeRestricted)
			var d *sandbox.DeniedError
			if err := tc.op(s, tc.abs); !asDenied(err, &d) {
				t.Fatalf("expected an out-of-roots denial, got %v", err)
			}
			if !d.ReasonKind.Curable() || d.Path != tc.abs || d.GrantTarget != tc.wantTarget {
				t.Fatalf("denial = {kind %v path %q target %q}, want a curable denial of %q targeting %q", d.ReasonKind, d.Path, d.GrantTarget, tc.abs, tc.wantTarget)
			}
		})
	}
}

func TestGrant_OperatesAtApprovedResolvedTarget(t *testing.T) {
	t.Parallel()
	realDir, link := symlinkedOutside(t)

	s, _, _ := newSB(t, sandbox.ModeRestricted)
	requested := filepath.Join(link, "target.txt")
	s.grant = invocationGrant{path: requested, target: filepath.Join(realDir, "target.txt")}
	if err := s.writeFile("write_file", requested, []byte("approved"), 0o644); err != nil {
		t.Fatalf("granted write: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(realDir, "target.txt")); err != nil || string(got) != "approved" {
		t.Fatalf("resolved target = %q, %v; want the approved write", got, err)
	}
	got, err := s.readFile("read_file", requested)
	if err != nil || string(got) != "approved" {
		t.Fatalf("granted read = %q, %v; want the approved target's content", got, err)
	}
}

// A symlink retargeted after approval never redirects the grant: the requested
// spelling no longer resolves to the approved target, so the operation is
// refused, and neither the approved directory nor the new one is touched.
func TestGrant_RefusesWhenSymlinkRetargetedAfterApproval(t *testing.T) {
	t.Parallel()
	realDir, link := symlinkedOutside(t)
	other := filepath.Join(filepath.Dir(link), "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(other, "target.txt"), "other")
	requested := filepath.Join(link, "target.txt")
	approved := filepath.Join(realDir, "target.txt")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}

	s, _, _ := newSB(t, sandbox.ModeRestricted)
	s.grant = invocationGrant{path: requested, target: approved}
	var d *sandbox.DeniedError
	if err := s.writeFile("write_file", requested, []byte("redirected"), 0o644); !asDenied(err, &d) || d.ReasonKind != sandbox.DenialSymlink {
		t.Fatalf("write after retarget = %v, want a symlink denial", err)
	}
	if _, err := s.readFile("read_file", requested); !asDenied(err, &d) || d.ReasonKind != sandbox.DenialSymlink {
		t.Fatalf("read after retarget = %v, want a symlink denial", err)
	}
	if _, err := os.Lstat(approved); !os.IsNotExist(err) {
		t.Fatalf("the approved directory gained the file (err=%v)", err)
	}
	if got, _ := os.ReadFile(filepath.Join(other, "target.txt")); string(got) != "other" {
		t.Fatalf("the retargeted directory's file changed to %q", got)
	}
}

// A containment denial the grant could not complete at the resolved location
// carries no grant target, so no approval card is offered for it. The model
// sees the same plain containment denial either way: nothing it learns from the
// denial describes the filesystem outside the roots.
func TestDenial_UngrantableOutsideRootsHasNoGrantTarget(t *testing.T) {
	t.Parallel()
	outDir := realTempDir(t)
	worktree := filepath.Join(outDir, "wt")
	masked := filepath.Join(outDir, "creds")
	plain := filepath.Join(outDir, "plain")
	for _, dir := range []string{worktree, masked, plain} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	protected := filepath.Join(plain, "config")
	realFile := filepath.Join(plain, "real.txt")
	for _, file := range []string{protected, realFile, filepath.Join(masked, "key")} {
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	symlinks := map[string]string{
		filepath.Join(outDir, "toMasked"):  masked,
		filepath.Join(plain, "leaf.txt"):   realFile,
		filepath.Join(masked, "toPlain"):   plain,
		filepath.Join(outDir, "toPlain"):   plain,
		filepath.Join(masked, "maskedLnk"): realFile,
	}
	for link, target := range symlinks {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	rp := &sandbox.ResolvedPolicy{
		Mode:        sandbox.ModeRestricted,
		FileTool:    sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{worktree}, WriteRoots: []string{worktree}},
		MaskedPaths: []string{masked},
		Git:         sandbox.GitLayout{ProtectedPaths: []string{protected}},
	}
	cases := []struct {
		name   string
		op     func(*sandboxFS, string) error
		abs    string
		secret string // what the model must not learn from the denial
	}{
		{"write through a symlinked leaf", sbWrite, filepath.Join(plain, "leaf.txt"), realFile},
		{"read through a symlinked leaf", sbRead, filepath.Join(plain, "leaf.txt"), realFile},
		{"write through a symlink into a masked location", sbWrite, filepath.Join(outDir, "toMasked", "key"), masked},
		{"read through a symlink into a masked location", sbRead, filepath.Join(outDir, "toMasked", "key"), masked},
		{"read of a masked spelling that resolves outside the mask", sbRead, filepath.Join(masked, "toPlain", "real.txt"), plain},
		{"read of a masked symlinked leaf", sbRead, filepath.Join(masked, "maskedLnk"), realFile},
		{"write through a symlink onto a git-protected file", sbWrite, filepath.Join(outDir, "toPlain", "config"), protected},
		{"write under a missing parent", sbWrite, filepath.Join(outDir, "toPlain", "missing", "f.txt"), plain},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSandboxFS(rp)
			t.Cleanup(s.close)
			var d *sandbox.DeniedError
			if err := tc.op(s, tc.abs); !asDenied(err, &d) {
				t.Fatalf("expected a denial, got %v", err)
			}
			if d.GrantTarget != "" {
				t.Fatalf("an ungrantable denial named grant target %q", d.GrantTarget)
			}
			if !d.ReasonKind.Curable() || d.Sensitive {
				t.Fatalf("the model must see the plain containment denial, got kind %v sensitive %v", d.ReasonKind, d.Sensitive)
			}
			if strings.Contains(d.Error(), tc.secret) {
				t.Fatalf("the denial disclosed %q to the model", tc.secret)
			}
		})
	}
}

func sbWrite(s *sandboxFS, abs string) error {
	return s.writeFile("write_file", abs, []byte("x"), 0o644)
}

func sbRead(s *sandboxFS, abs string) error {
	_, err := s.readFile("read_file", abs)
	return err
}

// TestDenial_ApprovalCardMatchesFdCanonicalRefusal covers #6115: a spelling
// that passes the textual masked/protected checks but whose kernel canonical
// path names a protected or masked surface must not offer an approval card,
// because the grant refuses it after Allow. The alternate-spelling volumes
// (case-insensitive APFS, macOS's /System/Volumes/Data firmlink) are not
// reproducible on every test host, so the canonical seam itself is varied.
func TestDenial_ApprovalCardMatchesFdCanonicalRefusal(t *testing.T) {
	outDir := realTempDir(t)
	worktree := filepath.Join(outDir, "wt")
	plain := filepath.Join(outDir, "plain")
	repoGit := filepath.Join(outDir, "repo", ".git")
	masked := filepath.Join(outDir, "creds")
	for _, dir := range []string{worktree, plain, repoGit, masked} {
		mkdirAll(t, dir)
	}
	protected := filepath.Join(repoGit, "config")
	ordinary := filepath.Join(plain, "ordinary.txt")
	plainKey := filepath.Join(plain, "key")
	for _, file := range []string{protected, ordinary, plainKey} {
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	rp := &sandbox.ResolvedPolicy{
		Mode:        sandbox.ModeRestricted,
		FileTool:    sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{worktree}, WriteRoots: []string{worktree}},
		MaskedPaths: []string{masked},
		Git:         sandbox.GitLayout{ProtectedPaths: []string{protected}},
	}
	orig := canonicalPathForFd
	t.Cleanup(func() { canonicalPathForFd = orig })

	cases := []struct {
		name     string
		write    bool
		abs      string
		canonDir string
		wantCard bool
	}{
		{"write to a git-protected alias", true, filepath.Join(plain, "config"), repoGit, false},
		{"write to a plain file", true, filepath.Join(plain, "new.txt"), plain, true},
		{"read of a masked alias", false, plainKey, masked, false},
		{"read of a plain file", false, ordinary, plain, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			canonicalPathForFd = func(int) (string, error) { return tc.canonDir, nil }
			s := newSandboxFS(rp)
			defer s.close()

			var err error
			if tc.write {
				err = sbWrite(s, tc.abs)
			} else {
				err = sbRead(s, tc.abs)
			}
			var d *sandbox.DeniedError
			if !asDenied(err, &d) {
				t.Fatalf("expected an out-of-roots denial, got %v", err)
			}
			gotCard := d.GrantTarget != ""
			if gotCard != tc.wantCard {
				t.Fatalf("approval card offered = %v (target %q), want %v", gotCard, d.GrantTarget, tc.wantCard)
			}
		})
	}
}

// TestDenial_OutsideRootFIFONotOpenedForApproval covers #6226: building a
// restricted-mode read denial must not open an outside-root FIFO. A nonblocking
// reader open connects the FIFO and releases a producer blocked in open(2),
// losing its output; the Lstat preflight refuses the card before that open.
func TestDenial_OutsideRootFIFONotOpenedForApproval(t *testing.T) {
	outDir := realTempDir(t)
	worktree := filepath.Join(outDir, "wt")
	if err := os.Mkdir(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(outDir, "outside.fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	rp := &sandbox.ResolvedPolicy{
		Mode:     sandbox.ModeRestricted,
		FileTool: sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{worktree}, WriteRoots: []string{worktree}},
	}
	s := newSandboxFS(rp)
	t.Cleanup(s.close)

	// A producer blocked in open(2) until a reader connects, then writing.
	done := make(chan struct{})
	go blockOnFIFOOpen(fifo, done)
	testwait.Until(t, "the producer to block in open(2)", producerBlockedInOpen)
	t.Cleanup(func() {
		// Release and reap the producer even when an assertion fails early.
		if r, err := os.OpenFile(fifo, os.O_RDONLY|unix.O_NONBLOCK, 0); err == nil {
			_ = r.Close()
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})

	var d *sandbox.DeniedError
	if err := sbRead(s, fifo); !asDenied(err, &d) {
		t.Fatalf("expected an out-of-roots denial, got %v", err)
	}
	if d.GrantTarget != "" {
		t.Fatalf("the denial offered a grant for a FIFO: %q", d.GrantTarget)
	}
	select {
	case <-done:
		t.Fatalf("constructing the denial opened the FIFO and released the waiting producer")
	case <-time.After(300 * time.Millisecond):
	}

	reader, err := os.OpenFile(fifo, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("open the FIFO to release the producer: %v", err)
	}
	defer reader.Close()
	testwait.Receive(t, "the producer to finish after a reader opens the FIFO", done)
}

// blockOnFIFOOpen blocks in open(2) until a reader connects, then writes one
// line. Its name is what producerBlockedInOpen looks for.
func blockOnFIFOOpen(fifo string, done chan<- struct{}) {
	defer close(done)
	f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		return
	}
	_, _ = f.WriteString("one line\n")
	_ = f.Close()
}

// producerBlockedInOpen reports whether blockOnFIFOOpen is currently in a
// syscall. For a reader-less FIFO, open(2) blocks there until a reader
// connects, which is the state the denial must not disturb.
func producerBlockedInOpen() bool {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	for block := range strings.SplitSeq(string(buf[:n]), "\n\n") {
		if strings.Contains(block, "blockOnFIFOOpen") && strings.Contains(block, "[syscall") {
			return true
		}
	}
	return false
}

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
	mkdirAll(t, w.worktree)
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
			if err := s.writeFile("write_file", filepath.Join(open, "file"), []byte("content"), 0o644); err != nil {
				t.Errorf("write to the open file = %v", err)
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
		mkdirAll(t, filepath.Join(worktree, dir))
		writeTestFile(t, filepath.Join(worktree, dir, "file"), "content")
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
		mkdirAll(t, dir)
		writeTestFile(t, filepath.Join(dir, "file"), "before")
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
	writeTestFile(t, filepath.Join(worktree, "file"), "x")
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
		writeTestFile(t, filepath.Join(dir, "file"), "x")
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
			mkdirAll(t, filepath.Join(data, "project", "kept"))
			opened := filepath.Join(parent, "project")
			for link, target := range map[string]string{parent: data, filepath.Join(data, "project", "folder"): "kept"} {
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			gittest.Run(t, opened, "init", "-q")
			for _, included := range []string{"shared.cfg", "folder/other.cfg"} {
				writeTestFile(t, filepath.Join(opened, included), "[user]\n\tname = x\n")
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

// readFileOrFailFast runs s.readFile and returns its result, failing the test
// (with a clear message) if it does not return within a few seconds. A read-only
// open (O_RDONLY) of a FIFO blocks indefinitely waiting for a writer, so a
// regression that drops the nonblocking admission surfaces as a visible timeout
// rather than a stuck suite.
func readFileOrFailFast(t *testing.T, s *sandboxFS, tool, abs string) ([]byte, error) {
	t.Helper()
	type result struct {
		b   []byte
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		b, err := s.readFile(tool, abs)
		resCh <- result{b, err}
	}()
	select {
	case res := <-resCh:
		return res.b, res.err
	case <-time.After(5 * time.Second):
		t.Fatalf("sandbox readFile hung on %q (a non-regular input was opened without O_NONBLOCK)", abs)
		return nil, nil // unreachable
	}
}

// TestSandboxReadFileRefusesNonRegularWithoutBlocking pins SAFE-01's admission
// contract: an allowed path that is not a regular file (here a fixture-owned
// FIFO) is refused before any read, and the refusal does not block at open. The
// confined read shares the same descriptor for the admission check and the
// bytes, so the type cannot be swapped between them.
func TestSandboxReadFileRefusesNonRegularWithoutBlocking(t *testing.T) {
	t.Parallel()
	s, _, worktree := newSB(t, sandbox.ModeRestricted)

	fifo := filepath.Join(worktree, "pipe")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	got, err := readFileOrFailFast(t, s, "read_file", fifo)
	if err == nil {
		t.Fatalf("readFile(FIFO) = %q, nil; want a not-regular refusal", got)
	}
	if !strings.Contains(err.Error(), "regular") {
		t.Fatalf("readFile(FIFO) err = %v, want a not-regular refusal", err)
	}
}

// TestSandboxGrepSkipsNonRegularWithoutBlocking pins the same admission contract
// on the confined browse surface: secureDirFS.Open backs grep's per-file read
// (and its .gitignore reads), so a FIFO entry in an allowed directory must be
// refused at open rather than blocking the whole walk until a writer appears.
func TestSandboxGrepSkipsNonRegularWithoutBlocking(t *testing.T) {
	t.Parallel()
	s, _, worktree := newSB(t, sandbox.ModeRestricted)

	writeTestFile(t, filepath.Join(worktree, "real.txt"), "needle here\n")
	if err := unix.Mkfifo(filepath.Join(worktree, "pipe"), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	out, err := grepOrFailFast(t, s, worktree)
	if err != nil {
		t.Fatalf("grepNative over a tree with a FIFO entry: %v", err)
	}
	if !strings.Contains(out, "needle here") {
		t.Fatalf("grepNative output = %q, want the real file's match", out)
	}
}

// TestSandboxGrepSkipsANamedFIFOWithoutBlocking: a grep whose path names a
// FIFO opens it nonblocking and skips it, the way the walk skips a FIFO entry.
func TestSandboxGrepSkipsANamedFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()
	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	pipe := filepath.Join(worktree, "pipe")
	if err := unix.Mkfifo(pipe, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	out, err := grepOrFailFast(t, s, pipe)
	if err != nil || out != "" {
		t.Fatalf("grepNative of a named FIFO = %q, %v; want no result", out, err)
	}
}

// grepOrFailFast runs the confined grep native walk and returns its result,
// failing the test if it does not return within a few seconds so a FIFO entry
// that blocks the walk surfaces as a visible timeout rather than a stuck suite.
func grepOrFailFast(t *testing.T, s *sandboxFS, base string) (string, error) {
	t.Helper()
	type result struct {
		out string
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		out, err := s.grepNative(context.Background(), "needle", base, "", false, 100, "", 0, nil, nil)
		resCh <- result{out, err}
	}()
	select {
	case res := <-resCh:
		return res.out, res.err
	case <-time.After(5 * time.Second):
		t.Fatalf("sandbox grepNative hung walking %q (a non-regular entry blocked the file open)", base)
		return "", nil // unreachable
	}
}

// TestSandboxBrowseOpenAdmitsDirectories pins the fs.FS contract on the confined
// browse fs: the non-regular refusal must not reject a directory, which a walk
// opens for its root and subdirectories.
func TestSandboxBrowseOpenAdmitsDirectories(t *testing.T) {
	t.Parallel()
	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	mkdirAll(t, filepath.Join(worktree, "sub"))
	baseFd, canonical, err := s.openReadBaseFd("glob", worktree)
	if err != nil {
		t.Fatalf("openReadBaseFd: %v", err)
	}
	defer func() { _ = unix.Close(baseFd) }()
	fsys := &secureDirFS{baseFd: baseFd, basePath: canonical, fs: s, budget: newGlobBudget("glob")}
	for _, name := range []string{".", "sub"} {
		f, err := fsys.Open(name)
		if err != nil {
			t.Fatalf("secureDirFS.Open(%q) on a directory = %v, want success", name, err)
		}
		_ = f.Close()
	}
}

// TestSandboxGlobSkipsNonRegularWithoutBlocking pins the admission contract on
// the glob path: glob stats every candidate through secureDirFS.Stat, so a FIFO
// entry must not block that stat. The walk must still return the real file's
// match.
func TestSandboxGlobSkipsNonRegularWithoutBlocking(t *testing.T) {
	t.Parallel()
	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	writeTestFile(t, filepath.Join(worktree, "real.txt"), "hi\n")
	if err := unix.Mkfifo(filepath.Join(worktree, "pipe"), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	matches, _, err := globOrFailFast(t, s, worktree)
	if err != nil {
		t.Fatalf("glob over a tree with a FIFO entry: %v", err)
	}
	found := false
	for _, m := range matches {
		if filepath.Base(m) == "real.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("glob matches = %v, want the real file", matches)
	}
}

// globOrFailFast runs the confined glob and returns its result, failing the test
// if it does not return within a few seconds so a FIFO entry that blocks a stat
// surfaces as a visible timeout rather than a stuck suite.
func globOrFailFast(t *testing.T, s *sandboxFS, base string) ([]string, int, error) {
	t.Helper()
	type result struct {
		matches  []string
		excluded int
		err      error
	}
	resCh := make(chan result, 1)
	go func() {
		m, excluded, err := s.glob(context.Background(), "glob", base, "*", false, newGlobBudget("glob"))
		resCh <- result{m, excluded, err}
	}()
	select {
	case res := <-resCh:
		return res.matches, res.excluded, res.err
	case <-time.After(5 * time.Second):
		t.Fatalf("sandbox glob hung walking %q (a non-regular entry blocked a stat)", base)
		return nil, 0, nil // unreachable
	}
}
