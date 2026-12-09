//go:build linux

package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
)

// TestSandboxStatResolvesEntryInfoThroughTheSeam pins that a confined stat
// resolves a non-root entry's metadata through the package's entry-info seam,
// the same indirection the directory walk uses, so a test can observe (or a
// platform can replace) how stat reads metadata beneath the opened parent fd.
func TestSandboxStatResolvesEntryInfoThroughTheSeam(t *testing.T) {
	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	if err := os.WriteFile(filepath.Join(worktree, "f.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	inner := secureEntryInfo
	called := false
	secureEntryInfo = func(dirFd int, name string) (int64, os.FileMode, time.Time, error) {
		called = true
		return inner(dirFd, name)
	}
	t.Cleanup(func() { secureEntryInfo = inner })

	if _, err := s.stat("read_file", filepath.Join(worktree, "f.txt"), true); err != nil {
		t.Fatalf("stat beneath root: %v", err)
	}
	if !called {
		t.Fatal("stat resolved entry metadata without the secureEntryInfo seam")
	}
}

// TestSandboxStatRechecksMaskedLeafAgainstCanonicalPath pins the
// case/normalization-insensitive masking bypass stat must close: a leaf whose
// REQUESTED spelling is not textually masked (the request arrives through a
// symlinked ancestor while the denylist entry is spelled canonically) must not
// leak existence or stat metadata. The kernel's canonical path for the opened
// leaf is the spelling the denylist holds, so a canonical recheck denies it.
// The recheck requirement is darwin's; it is flipped on here so the divergence
// is exercised on this case-sensitive volume too.
func TestSandboxStatRechecksMaskedLeafAgainstCanonicalPath(t *testing.T) {
	base := realTempDir(t)
	realParent := filepath.Join(base, "real")
	wtReal := filepath.Join(realParent, "project")
	if err := os.MkdirAll(wtReal, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(wtReal, "netrc")
	if err := os.WriteFile(secret, []byte("HOST_SIDE_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realParent, link); err != nil {
		t.Fatal(err)
	}
	wtViaLink := filepath.Join(link, "project")

	s := newSandboxFS(&sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeWorkspaceWrite,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadAnywhere,
			ReadRoots:  []string{wtViaLink},
			WriteRoots: []string{wtViaLink},
		},
		MaskedPaths: []string{secret},
	}, "")
	t.Cleanup(s.close)

	s.canonicalRecheck = true

	st, err := s.stat("read_file", filepath.Join(wtViaLink, "netrc"), true)
	var denied *sandbox.DeniedError
	if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("stat through the non-masked spelling = %+v err=%v, want a masked denial", st, err)
	}
	if s.exists("read_file", filepath.Join(wtViaLink, "netrc")) {
		t.Fatal("exists through the non-masked spelling = true, want false")
	}
	// The textual spelling of the same leaf stays untouched: the recheck only
	// judges what the kernel resolved.
	if s.underMasked(filepath.Join(wtViaLink, "netrc")) {
		t.Fatal("the via-link spelling must not be textually masked for this case to prove the recheck")
	}
}

// TestSandboxStatExistsRealpathDenyMaskedLeafViaSymlinkedAncestorOnLinux pins
// that on Linux (canonicalRecheckRequired == false), a masked leaf under a
// symlinked workspace ancestor is still denied by stat/exists/realpath via the
// admitted parent descriptor's canonical path, without needing an extra leaf open.
func TestSandboxStatExistsRealpathDenyMaskedLeafViaSymlinkedAncestorOnLinux(t *testing.T) {
	base := realTempDir(t)
	realParent := filepath.Join(base, "real")
	wtReal := filepath.Join(realParent, "project")
	if err := os.MkdirAll(wtReal, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(wtReal, "secret")
	if err := os.WriteFile(secret, []byte("HOST_SIDE_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realParent, link); err != nil {
		t.Fatal(err)
	}
	wtViaLink := filepath.Join(link, "project")

	s := newSandboxFS(&sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{wtViaLink},
			WriteRoots: []string{wtViaLink},
		},
		MaskedPaths: []string{secret},
	}, "")
	t.Cleanup(s.close)

	if canonicalRecheckRequired {
		t.Fatal("expected canonicalRecheckRequired == false on Linux")
	}
	viaLinkSecret := filepath.Join(wtViaLink, "secret")
	st, err := s.stat("read_file", viaLinkSecret, true)
	var denied *sandbox.DeniedError
	if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("stat(%q) = %+v err=%v, want masked denial", viaLinkSecret, st, err)
	}
	if s.exists("read_file", viaLinkSecret) {
		t.Fatalf("exists(%q) = true, want false for masked leaf via symlinked ancestor", viaLinkSecret)
	}
	if rp, err := s.realpath("read_file", viaLinkSecret); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("realpath(%q) = %q err=%v, want masked denial", viaLinkSecret, rp, err)
	}
}

// TestSandboxStatAndRealpathRecheckNonBlockAndSingleLeafOpen pins that the
// canonical-recheck leaf open passes O_NONBLOCK (so a FIFO leaf never blocks
// openat) and that realpath reuses the rechecked leaf's canonical path without
// opening or canonicalizing the leaf a second time.
func TestSandboxStatAndRealpathRecheckNonBlockAndSingleLeafOpen(t *testing.T) {
	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	fifoPath := filepath.Join(worktree, "pipe")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	filePath := filepath.Join(worktree, "plain.txt")
	if err := os.WriteFile(filePath, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	s.canonicalRecheck = true

	origOpenat := secureOpenat
	var leafOpenFlags []int
	secureOpenat = func(dirfd int, path string, flags int, mode uint32) (int, error) {
		if path == "pipe" || path == "plain.txt" {
			leafOpenFlags = append(leafOpenFlags, flags)
			if path == "pipe" && flags&unix.O_NONBLOCK == 0 {
				return -1, errors.New("leaf open on FIFO omitted O_NONBLOCK")
			}
		}
		return origOpenat(dirfd, path, flags, mode)
	}
	t.Cleanup(func() { secureOpenat = origOpenat })

	if _, err := s.stat("read_file", fifoPath, true); err != nil {
		t.Fatalf("stat(FIFO) with canonical recheck failed: %v", err)
	}
	if len(leafOpenFlags) != 1 || leafOpenFlags[0]&unix.O_NONBLOCK == 0 {
		t.Fatalf("stat(FIFO) leaf open flags = %v, want single O_NONBLOCK open", leafOpenFlags)
	}

	leafOpenFlags = nil
	origCanon := canonicalPathForFd
	leafCanonCalls := 0
	canonicalPathForFd = func(fd int) (string, error) {
		p, err := origCanon(fd)
		if err == nil && p == filePath {
			leafCanonCalls++
		}
		return p, err
	}
	t.Cleanup(func() { canonicalPathForFd = origCanon })

	got, err := s.realpath("read_file", filePath)
	if err != nil {
		t.Fatalf("realpath(plain.txt): %v", err)
	}
	if got != filePath {
		t.Fatalf("realpath(plain.txt) = %q, want %q", got, filePath)
	}
	if len(leafOpenFlags) != 1 {
		t.Fatalf("realpath opened leaf %d times, want 1", len(leafOpenFlags))
	}
	if leafCanonCalls != 1 {
		t.Fatalf("realpath canonicalized leaf fd %d times, want 1", leafCanonCalls)
	}
}

// TestSandboxWriteRecheckCaseFoldedLeavesAndMkdirConfinement pins APFS
// case-insensitive protection for not-yet-existing leaves, rename targets,
// and symlinked-root-ancestor mkdir confinement.
func TestSandboxWriteRecheckCaseFoldedLeavesAndMkdirConfinement(t *testing.T) {
	base := realTempDir(t)
	realParent := filepath.Join(base, "real")
	wtReal := filepath.Join(realParent, "project")
	gitDir := filepath.Join(wtReal, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realParent, link); err != nil {
		t.Fatal(err)
	}
	wtViaLink := filepath.Join(link, "project")

	gitConfigWorktree := filepath.Join(gitDir, "config.worktree")
	gitHooks := filepath.Join(gitDir, "hooks")
	maskedSub := filepath.Join(wtReal, "secrets")

	pol := &sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{wtReal},
			WriteRoots: []string{wtReal},
		},
		MaskedPaths: []string{maskedSub},
	}
	pol.Git.ProtectedPaths = []string{gitConfigWorktree, gitHooks}
	s := newSandboxFS(pol, "")
	t.Cleanup(s.close)

	// Symlinked-root-ancestor mkdir bypass is denied even without canonicalRecheckRequired.
	var denied *sandbox.DeniedError
	if err := s.mkdirNode("write_file", filepath.Join(wtViaLink, "secrets", "sub"), 0o755, false, true); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("mkdirNode via symlinked ancestor under MaskedPaths err = %v, want DenialMasked", err)
	}
	if _, err := os.Stat(maskedSub); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("denied symlinked-ancestor mkdir must not create the masked directory")
	}

	// Enable per-instance canonical recheck (simulating Darwin/APFS).
	s.canonicalRecheck = true

	if err := s.writeOrAppendNodeFile("write_file", filepath.Join(wtReal, ".git", "CONFIG.WORKTREE"), []byte("bad"), 0o644, false, false, false); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
		t.Fatalf("writeNodeFile(.git/CONFIG.WORKTREE) err = %v, want DenialGitProtected", err)
	}
	if err := s.writeOrAppendNodeFile("write_file", filepath.Join(wtReal, ".git", "CONFIG.WORKTREE"), []byte("bad"), 0o644, false, true, false); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
		t.Fatalf("appendNodeFile(.git/CONFIG.WORKTREE) err = %v, want DenialGitProtected", err)
	}
	if err := s.mkdirNode("write_file", filepath.Join(wtReal, ".git", "HOOKS", "sub"), 0o755, false, true); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
		t.Fatalf("mkdirNode(.git/HOOKS/sub) err = %v, want DenialGitProtected", err)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "HOOKS")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("case-folded protected mkdir must not create .git/HOOKS")
	}
	if err := s.renameWithCreate("write_file", filepath.Join(wtReal, ".GIT"), filepath.Join(wtReal, "evil"), false); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
		t.Fatalf("renameNode(.GIT, evil) err = %v, want DenialGitProtected", err)
	}
}

// TestSandboxRmNodeWetPassRechecksMaskedEntryAndHoistsCanonicalDir pins that
// walkRemoveTreeFd enforces denyPathPolicy on every entry during BOTH the
// dry-run and wet passes (defeating a TOCTOU plant between passes) and calls
// canonicalPathForFd once per directory rather than once per entry.
func TestSandboxRmNodeWetPassRechecksMaskedEntryAndHoistsCanonicalDir(t *testing.T) {
	worktree := realTempDir(t)
	vault := filepath.Join(worktree, "vault")
	if err := os.MkdirAll(vault, 0o755); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(worktree, "tree")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"f1.txt", "f2.txt", "f3.txt", "f4.txt"} {
		if err := os.WriteFile(filepath.Join(tree, name), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	victim := filepath.Join(tree, "victim.txt")
	if err := os.WriteFile(victim, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newSandboxFS(&sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{worktree},
			WriteRoots: []string{worktree},
		},
		MaskedPaths: []string{vault},
	}, "")
	t.Cleanup(s.close)

	// 1. Hoisting check: a 5-file directory calls canonicalPathForFd once per
	// pass for tree (not once per entry).
	origCanon := canonicalPathForFd
	treeCanonCalls := 0
	canonicalPathForFd = func(fd int) (string, error) {
		p, err := origCanon(fd)
		if err == nil && p == tree {
			treeCanonCalls++
		}
		return p, err
	}
	t.Cleanup(func() { canonicalPathForFd = origCanon })

	dirFd, err := unix.Open(tree, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dirFd) }()
	if err := s.walkRemoveTreeFd("write_file", tree, dirFd, true); err != nil {
		t.Fatalf("dryRun walkRemoveTreeFd: %v", err)
	}
	if treeCanonCalls != 1 {
		t.Fatalf("dryRun called canonicalPathForFd(dirFd) %d times for 5-file dir, want 1 (hoisted)", treeCanonCalls)
	}

	// 2. Wet-pass TOCTOU check: move tree into MaskedPaths (vault/tree) AFTER
	// dryRun succeeded while dirFd remains open. The kernel now reports dirFd's
	// canonical path inside vault; the wet pass must deny before unlinking.
	movedTree := filepath.Join(vault, "tree")
	if err := os.Rename(tree, movedTree); err != nil {
		t.Fatalf("os.Rename into masked vault: %v", err)
	}
	err = s.walkRemoveTreeFd("write_file", tree, dirFd, false)
	var denied *sandbox.DeniedError
	if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("wet-pass walkRemoveTreeFd after move into masked vault err = %v, want DenialMasked", err)
	}
	if _, statErr := os.Stat(filepath.Join(movedTree, "victim.txt")); statErr != nil {
		t.Fatalf("masked file victim.txt was unlinked during wet pass: %v", statErr)
	}
}
