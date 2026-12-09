//go:build linux

package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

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

	prev := canonicalRecheckRequired
	canonicalRecheckRequired = true
	t.Cleanup(func() { canonicalRecheckRequired = prev })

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
