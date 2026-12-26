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
	s := newSandboxFS(pol)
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

func TestPolicyNeedsCaseRecheck(t *testing.T) {
	base := realTempDir(t)
	wt := filepath.Join(base, "worktree")
	maskedDir := filepath.Join(base, "home")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(maskedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pol := &sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{wt},
			WriteRoots: []string{wt},
		},
		MaskedPaths: []string{filepath.Join(maskedDir, ".ssh")},
	}

	if got := flipFirstASCIILetter(filepath.Join(base, "alpha")); filepath.Base(got) != "Alpha" {
		t.Fatalf("flipFirstASCIILetter(alpha) = %q, want Alpha", got)
	}
	if got := flipFirstASCIILetter(filepath.Join(base, "1234")); got != "" {
		t.Fatalf("flipFirstASCIILetter(1234) = %q, want empty", got)
	}

	origProbe := caseRecheckProbe
	t.Cleanup(func() { caseRecheckProbe = origProbe })

	caseRecheckProbe = func(string) bool { return false }
	if policyNeedsCaseRecheck(pol) {
		t.Fatal("expected policyNeedsCaseRecheck to return false when probe reports case-sensitive")
	}

	caseRecheckProbe = func(dir string) bool {
		return dir == maskedDir
	}
	if !policyNeedsCaseRecheck(pol) {
		t.Fatal("expected policyNeedsCaseRecheck to return true when masked parent reports case-folding")
	}
	s := newSandboxFS(pol)
	t.Cleanup(s.close)
	if !s.canonicalRecheck {
		t.Fatal("expected newSandboxFS to enable canonicalRecheck when policyNeedsCaseRecheck is true")
	}
}

func TestDirIsCaseInsensitive(t *testing.T) {
	base := realTempDir(t)
	fifo := filepath.Join(base, "pipe")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	if dirIsCaseInsensitive(fifo) {
		t.Fatal("dirIsCaseInsensitive must return false for a FIFO without blocking")
	}

	probeDir := filepath.Join(base, "probe")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(probeDir, "sample.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := sameFileWithFlippedCase(probeDir) || sameFileWithFlippedCase(filepath.Join(probeDir, "sample.txt"))
	if fd, err := unix.Open(probeDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0); err == nil {
		if flags, ierr := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS); ierr == nil && flags&fsCasefoldFlag != 0 {
			want = true
		}
		_ = unix.Close(fd)
	}
	if got := dirIsCaseInsensitive(probeDir); got != want {
		t.Fatalf("dirIsCaseInsensitive(%q) = %v, want %v", probeDir, got, want)
	}
}

func TestSandboxCanonicalRecheckDeniesCaseFoldedEchoedFdPaths(t *testing.T) {
	base := realTempDir(t)
	wt := filepath.Join(base, "work")
	envFile := filepath.Join(wt, ".env")
	sshDir := filepath.Join(wt, ".ssh")
	keyFile := filepath.Join(sshDir, "id_rsa")
	carveOut := filepath.Join(wt, "config", "skills")
	skillFile := filepath.Join(carveOut, "guide.md")
	carveGit := filepath.Join(carveOut, ".git", "config")
	siblingSkills := filepath.Join(wt, "config", "SKILLS")
	siblingSecret := filepath.Join(siblingSkills, "secret.txt")
	for _, p := range []string{envFile, keyFile, skillFile, carveGit, siblingSecret} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	s := newSandboxFS(&sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{wt},
			WriteRoots: []string{wt},
		},
		MaskedPaths: []string{
			envFile,
			sshDir,
			filepath.Join(wt, "config"),
		},
		UnmaskedRoots: []string{carveOut},
	})
	t.Cleanup(s.close)
	s.canonicalRecheck = true

	// Simulate a case-insensitive Linux mount where /proc/self/fd echoes lookup
	// casing that differs from the masked policy entry.
	origCanon := canonicalPathForFd
	t.Cleanup(func() { canonicalPathForFd = origCanon })
	origSameInode := sameInode
	t.Cleanup(func() { sameInode = origSameInode })

	for _, tc := range []struct {
		name      string
		target    string
		echoed    string
		aliasSame bool
		wantDeny  bool
		checkLeaf bool
	}{
		{
			name:      "uppercase dotenv",
			target:    envFile,
			echoed:    filepath.Join(wt, ".ENV"),
			wantDeny:  true,
			checkLeaf: true,
		},
		{
			name:      "uppercase ssh dir",
			target:    keyFile,
			echoed:    filepath.Join(wt, ".SSH", "id_rsa"),
			wantDeny:  true,
			checkLeaf: true,
		},
		{
			name:      "uppercase carve-out alias of same inode remains readable",
			target:    skillFile,
			echoed:    filepath.Join(wt, "CONFIG", "SKILLS", "guide.md"),
			aliasSame: true,
			wantDeny:  false,
			checkLeaf: true,
		},
		{
			name:      "exact mask prefix with uppercase carve-out alias remains readable",
			target:    skillFile,
			echoed:    filepath.Join(wt, "config", "SKILLS", "guide.md"),
			aliasSame: true,
			wantDeny:  false,
			checkLeaf: true,
		},
		{
			name:      "distinct sibling dir with flipped case stays masked",
			target:    siblingSecret,
			echoed:    siblingSecret,
			aliasSame: false,
			wantDeny:  true,
			checkLeaf: true,
		},
		{
			name:      "uppercase git inside carve-out stays masked",
			target:    carveGit,
			echoed:    filepath.Join(wt, "CONFIG", "SKILLS", ".GIT", "config"),
			aliasSame: true,
			wantDeny:  true,
			checkLeaf: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canonicalPathForFd = func(int) (string, error) { return tc.echoed, nil }
			if tc.aliasSame {
				sameInode = func(a, b string) bool {
					return equalOrUnderFold(a, carveOut) && b == carveOut
				}
			} else {
				sameInode = origSameInode
			}

			fd, err := unix.Open(tc.target, unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatalf("open %q: %v", tc.target, err)
			}
			defer func() { _ = unix.Close(fd) }()

			err = s.recheckMaskedFd("read_file", tc.target, fd)
			var denied *sandbox.DeniedError
			if tc.wantDeny {
				if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
					t.Fatalf("recheckMaskedFd echoed %q = %v, want DenialMasked", tc.echoed, err)
				}
			} else if err != nil {
				t.Fatalf("recheckMaskedFd echoed %q = %v, want allow", tc.echoed, err)
			}

			if tc.checkLeaf {
				parentFd, perr := unix.Open(filepath.Dir(tc.target), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
				if perr != nil {
					t.Fatalf("open parent of %q: %v", tc.target, perr)
				}
				defer func() { _ = unix.Close(parentFd) }()

				_, lerr := s.recheckMaskedLeaf("read_file", tc.target, parentFd, filepath.Base(tc.target))
				if tc.wantDeny {
					if !errors.As(lerr, &denied) || denied.ReasonKind != sandbox.DenialMasked {
						t.Fatalf("recheckMaskedLeaf echoed %q = %v, want DenialMasked", tc.echoed, lerr)
					}
				} else if lerr != nil {
					t.Fatalf("recheckMaskedLeaf echoed %q = %v, want allow", tc.echoed, lerr)
				}
			}
		})
	}

	// Carve-outs remain write-masked even under flipped casing.
	if !s.underMaskedForWrite(filepath.Join(wt, "CONFIG", "SKILLS", "guide.md")) {
		t.Fatal("expected case-folded carve-out path to remain write-masked")
	}
}
