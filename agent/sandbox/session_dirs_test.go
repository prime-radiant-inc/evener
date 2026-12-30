//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// No wrapper is built around a session directory strictly inside a write root,
// on either backend and however the containment is spelled.
func TestNewWrapperRefusesASessionDirInsideAWriteRoot(t *testing.T) {
	root := canonicalTempDir(t)
	work, outside := filepath.Join(root, "work"), filepath.Join(root, "outside")
	inside := filepath.Join(work, "tmp", "evener-1", "scratch", "R", "S")
	for _, dir := range []string{inside, outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// One link leads into the workspace from outside, the other out of it.
	linkIn, linkOut := filepath.Join(root, "link-in"), filepath.Join(work, "link-out")
	if err := errors.Join(os.Symlink(work, linkIn), os.Symlink(outside, linkOut)); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(outside, "other")
	spawned := func(roots ...string) ResolvedPolicy {
		return ResolvedPolicy{Mode: ModeWorkspaceWrite, Spawned: AccessScope{WriteRoots: roots}}
	}
	for _, tc := range []struct {
		name         string
		policy       ResolvedPolicy
		scratch, tmp string
		refused      bool
	}{
		{"scratch inside", spawned(work), inside, other, true},
		{"temp inside", spawned(work), other, inside, true},
		{"root reached through a link", spawned(linkIn), inside, other, true},
		{"directory reached through a link", spawned(work), filepath.Join(linkIn, "tmp", "s"), other, true},
		{"link inside the root", spawned(work), filepath.Join(linkOut, "s"), other, true},
		{"file-tool root", ResolvedPolicy{Mode: ModeWorkspaceWrite, FileTool: AccessScope{WriteRoots: []string{work}}}, inside, other, true},
		{"common git dir bound writable", ResolvedPolicy{
			Mode:    ModeWorkspaceWrite,
			Git:     GitLayout{CommonDir: work},
			Spawned: AccessScope{WriteRoots: []string{filepath.Join(work, "objects")}},
		}, inside, other, true},
		{"root is the scratch itself", spawned(inside), inside, other, false},
		{"root inside the scratch", spawned(filepath.Join(inside, "clone")), inside, other, false},
		{"unrelated", spawned(work), other, filepath.Join(outside, "tmp"), false},
		{"no write roots", spawned(), inside, inside, false},
	} {
		for _, backend := range []Backend{BackendBwrap, BackendSeatbelt} {
			t.Run(tc.name+"/"+backend.String(), func(t *testing.T) {
				policy := tc.policy
				policy.Backend = backend
				w, err := NewWrapper(policy, "/fixture/backend", SessionDirs{Scratch: tc.scratch, Tmp: tc.tmp})
				if _, refused := errors.AsType[*RefusalError](err); refused != tc.refused {
					t.Fatalf("NewWrapper error = %v, want refused = %v", err, tc.refused)
				}
				if tc.refused && w != nil {
					t.Error("a refused wrapper was returned")
				}
			})
		}
	}
}

// A session directory is judged by where it lands and by the place of every link
// on the way there.
func TestCheckSessionDirJudgesEveryLinkOnTheWay(t *testing.T) {
	for name, tc := range map[string]struct {
		// arrange returns the session directory's path, given a writable root
		// and a directory outside it.
		arrange func(t *testing.T, root, outside string) string
		refused bool
	}{
		"beside the root": {func(_ *testing.T, _, outside string) string {
			return filepath.Join(outside, "session")
		}, false},
		"the root itself": {func(_ *testing.T, root, _ string) string { return root }, false},
		"the root itself through a link outside": {func(t *testing.T, root, outside string) string {
			symlink(t, root, filepath.Join(outside, "link"))
			return filepath.Join(outside, "link")
		}, false},
		"above the root": {func(_ *testing.T, root, _ string) string { return filepath.Dir(root) }, false},
		"through links that stay outside": {func(t *testing.T, _, outside string) string {
			symlink(t, outside, filepath.Join(outside, "second"))
			symlink(t, filepath.Join(outside, "second"), filepath.Join(outside, "first"))
			return filepath.Join(outside, "first", "session")
		}, false},
		"inside the root": {func(_ *testing.T, root, _ string) string {
			return filepath.Join(root, "session")
		}, true},
		"through a link into the root": {func(t *testing.T, root, outside string) string {
			symlink(t, root, filepath.Join(outside, "link"))
			return filepath.Join(outside, "link", "session")
		}, true},
		"through a link outside to one inside the root": {func(t *testing.T, root, outside string) string {
			symlink(t, outside, filepath.Join(root, "second"))
			symlink(t, filepath.Join(root, "second"), filepath.Join(outside, "first"))
			return filepath.Join(outside, "first", "session")
		}, true},
		"through a dangling link into the root": {func(t *testing.T, root, outside string) string {
			symlink(t, filepath.Join(root, "missing"), filepath.Join(outside, "link"))
			return filepath.Join(outside, "link", "session")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(canonicalTempDir(t), "root")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			policy := ResolvedPolicy{Mode: ModeWorkspaceWrite, Spawned: AccessScope{WriteRoots: []string{root}}}
			err := policy.CheckSessionDir(tc.arrange(t, root, canonicalTempDir(t)))
			if _, refused := errors.AsType[*RefusalError](err); refused != tc.refused {
				t.Errorf("CheckSessionDir = %v, want refused = %v", err, tc.refused)
			}
		})
	}
}

// Removal follows no link at the directory or on the way to it: what a link
// leads to is not the session's.
func TestSessionDirRemovalRefusesALinkedParent(t *testing.T) {
	type sessionDir struct {
		path   string
		remove func() error
	}
	kinds := map[string]func(t *testing.T, base string) sessionDir{
		"temp": func(t *testing.T, base string) sessionDir {
			t.Cleanup(SetWorldTempBasesForTesting([]string{base}))
			tmp := newSessionTmp(t, "S1")
			return sessionDir{tmp.Dir, tmp.Remove}
		},
		"named scratch": func(t *testing.T, base string) sessionDir {
			s, err := OpenSessionScratch(base, "ROOT", "S1")
			if err != nil {
				t.Fatal(err)
			}
			return sessionDir{s.Dir, s.Cleanup}
		},
		"disposable scratch": func(t *testing.T, base string) sessionDir {
			s, err := NewSessionScratch(base)
			if err != nil {
				t.Fatal(err)
			}
			return sessionDir{s.Dir, s.Cleanup}
		},
	}
	for name, open := range kinds {
		for depth := 0; ; depth++ {
			base := worldDirUnder(t, canonicalTempDir(t), "base", 0o755)
			dir := open(t, base)
			linked := dir.path
			for range depth {
				linked = filepath.Dir(linked)
			}
			if linked == base {
				if err := dir.remove(); err != nil {
					t.Errorf("%s: removing an untouched directory: %v", name, err)
				}
				break
			}
			rel, err := filepath.Rel(linked, dir.path)
			if err != nil {
				t.Fatal(err)
			}
			target := t.TempDir()
			kept := filepath.Join(target, rel, "transcript")
			if err := os.MkdirAll(filepath.Dir(kept), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(kept, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.Rename(linked, linked+".old"), os.Symlink(target, linked)); err != nil {
				t.Fatal(err)
			}
			if err := dir.remove(); err == nil {
				t.Errorf("%s: removal through a link at %s was not refused", name, linked)
			}
			assertExists(t, kept)
		}
	}
}

// A detached command keeps its temp directory for a day from the handoff,
// however old the session is.
func TestSessionTmpRetainRestartsTheSweepAge(t *testing.T) {
	isolateScratchBases(t)
	worldBase(t)
	tmp := newSessionTmp(t, "S1")
	ageForSweep(t, tmp.Dir)
	if err := tmp.Retain(); err != nil {
		t.Fatal(err)
	}
	if err := SweepCrashedSessionScratch(); err != nil {
		t.Fatal(err)
	}
	assertExists(t, tmp.Dir)
}

// Scratch can live in any world temp base, so listing, removal and the sweep
// visit those as well as the temp dir.
func TestScratchInAFallbackBaseIsFoundAndReclaimed(t *testing.T) {
	isolateSessionScratchTreeBase(t)
	fallback := worldBase(t)
	named, err := OpenSessionScratch(fallback, "ROOT", "ROOT")
	if err != nil {
		t.Fatal(err)
	}
	disposable, err := NewSessionScratch(fallback)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(named.Retain(), disposable.Retain()); err != nil {
		t.Fatal(err)
	}
	aged := time.Now().Add(-2 * crashedSessionScratchMaxAge)
	if err := os.Chtimes(disposable.Dir, aged, aged); err != nil {
		t.Fatal(err)
	}

	if got := SessionScratchTreeRootIDs(context.Background()); !slices.Contains(got, "ROOT") {
		t.Errorf("SessionScratchTreeRootIDs = %v, want ROOT", got)
	}
	if err := SweepCrashedSessionScratch(); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, disposable.Dir)
	assertExists(t, named.Dir)
	if err := RemoveSessionScratchTree("ROOT"); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, scratchTreePath(fallback, "ROOT"))
}

// A session directory spelled through a link is kept at its canonical path, also
// when it does not exist yet: the spawn check follows no link, so any other
// spelling would refuse every command once it does.
func TestNewWrapperKeepsAMissingSessionDirAtItsCanonicalPath(t *testing.T) {
	base := clean(t.TempDir())
	link := filepath.Join(clean(t.TempDir()), "link")
	symlink(t, base, link)
	net := true
	facts := bwrapFacts(clean(t.TempDir()))
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, clean(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: filepath.Join(link, "scratch"), Tmp: filepath.Join(link, "tmp")})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(base, "scratch"); w.ScratchDir() != want {
		t.Errorf("scratch = %s, want %s", w.ScratchDir(), want)
	}
	if want := filepath.Join(base, "tmp"); w.TmpDir() != want {
		t.Errorf("temp = %s, want %s", w.TmpDir(), want)
	}
}

// A plain file where a protected name, a writable root or a session directory
// needs a directory leaves that path missing. It is no link, so it refuses no
// command.
func TestNewWrapperTakesAPlainFileOnTheWayAsMissing(t *testing.T) {
	work := canonicalTempDir(t)
	file := filepath.Join(work, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	below := filepath.Join(file, "dir")
	for name, policy := range map[string]ResolvedPolicy{
		"protected name below it": {
			Spawned: AccessScope{WriteRoots: []string{work}}, MaskedPaths: []string{filepath.Join(below, "name")},
		},
		"writable root below it": {
			Spawned: AccessScope{WriteRoots: []string{below}}, MaskedPaths: []string{filepath.Join(below, "name")},
		},
		"session directory below it": {},
	} {
		for _, backend := range []Backend{BackendBwrap, BackendSeatbelt} {
			t.Run(name+"/"+backend.String(), func(t *testing.T) {
				policy.Mode, policy.Backend = ModeWorkspaceWrite, backend
				scratch := canonicalTempDir(t)
				if len(policy.Spawned.WriteRoots) == 0 {
					scratch = below
				}
				if _, err := NewWrapper(policy, "/fixture/backend", SessionDirs{Scratch: scratch, Tmp: canonicalTempDir(t)}); err != nil {
					t.Fatalf("NewWrapper: %v", err)
				}
			})
		}
	}
}
