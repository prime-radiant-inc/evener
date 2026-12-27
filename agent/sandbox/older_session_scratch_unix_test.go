//go:build unix

package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// openFor opens a session's scratch the way an environment does.
func openFor(t *testing.T, rp *ResolvedPolicy, recorded, rootID, sessionID string) *SessionScratch {
	t.Helper()
	base, err := rp.ScratchBase("", recorded, rootID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenSessionScratch(base, rootID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Retain() })
	return s
}

// A session whose scratch is in an older tree reopens it in place, and everything
// that names a scratch agrees on it.
func TestAnOlderScratchIsReopenedInPlace(t *testing.T) {
	cache, noCacheDir := canonicalTempDir(t), olderScratchUserCacheDir
	olderScratchUserCacheDir = func() (string, error) { return cache, nil }
	t.Cleanup(func() { olderScratchUserCacheDir = noCacheDir })
	for name, place := range map[string]func(temp string) (base, recorded string){
		"temp dir":       func(temp string) (string, string) { return clean(temp), "" },
		"user cache dir": func(string) (string, string) { return cache, "" },
		"recorded base": func(string) (string, string) {
			other := canonicalTempDir(t)
			return other, other
		},
	} {
		t.Run(name, func(t *testing.T) {
			base, recorded := place(isolateSessionScratchTreeBase(t))
			want := olderScratch(t, base, "ROOT", "CHILD")
			if err := os.Chmod(want, 0o755); err != nil {
				t.Fatal(err)
			}
			s := openFor(t, nil, recorded, "ROOT", "CHILD")
			if s.Dir != want {
				t.Fatalf("opened %s, the session's files are in %s", s.Dir, want)
			}
			assertMode(t, s.Dir, 0o700)
			if _, contended, _ := acquireScratchLease(filepath.Join(want, sessionScratchLeaseName)); !contended {
				t.Error("the reopened scratch holds no lease")
			}
			if got := []string{SessionScratchBaseOf(want), SessionScratchTreeRootOf(want), SessionScratchOwnerOf(want), HeldSessionScratchDir("ROOT", "CHILD", recorded)}; !slices.Equal(got, []string{base, "ROOT", "CHILD", want}) {
				t.Errorf("base, root, owner and held directory = %q", got)
			}
			if !s.Named() || !SessionScratchDirOwned(want) || !IsSessionScopedPath(want) {
				t.Error("the reopened scratch is not taken for a session's named scratch")
			}
			if err := s.End(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(want, "kept.txt")); err != nil {
				t.Errorf("the session's end lost its files: %v", err)
			}
		})
	}
}

// A session with scratch in both places opens the one in the current layout, in
// whichever base each is.
func TestTheCurrentLayoutWinsOverAnOlderScratch(t *testing.T) {
	temp, other := isolateSessionScratchTreeBase(t), canonicalTempDir(t)
	for name, base := range map[string]string{"same base": temp, "another base": other} {
		t.Run(name, func(t *testing.T) {
			current, err := OpenSessionScratch(base, name, "S")
			if err != nil {
				t.Fatal(err)
			}
			if err := current.Retain(); err != nil {
				t.Fatal(err)
			}
			olderScratch(t, temp, name, "S")
			if s := openFor(t, nil, other, name, "S"); s.Dir != current.Dir {
				t.Errorf("opened %s, want %s", s.Dir, current.Dir)
			}
		})
	}
}

// An older scratch that is not safely this user's, or that the sandbox could
// write, is left alone and the session gets one in the current layout.
func TestAnUnusableOlderScratchIsReplacedByANewOne(t *testing.T) {
	for name, set := range map[string]func(t *testing.T, base string) *ResolvedPolicy{
		"the tree is a symlink": func(t *testing.T, base string) *ResolvedPolicy {
			symlink(t, filepath.Dir(olderScratch(t, canonicalTempDir(t), "ROOT", "S")), filepath.Join(base, "evener-scratch-ROOT"))
			return nil
		},
		"the scratch is a symlink": func(t *testing.T, base string) *ResolvedPolicy {
			if err := os.Mkdir(filepath.Join(base, "evener-scratch-ROOT"), 0o700); err != nil {
				t.Fatal(err)
			}
			symlink(t, canonicalTempDir(t), filepath.Join(base, "evener-scratch-ROOT", "S"))
			return nil
		},
		"the scratch is another user's": func(t *testing.T, base string) *ResolvedPolicy {
			info, err := os.Lstat(olderScratch(t, base, "ROOT", "S"))
			if err != nil {
				t.Fatal(err)
			}
			previous := scratchDirOwnedByProcess
			scratchDirOwnedByProcess = func(i os.FileInfo) bool { return !os.SameFile(i, info) }
			t.Cleanup(func() { scratchDirOwnedByProcess = previous })
			return nil
		},
		"a write root holds the tree": func(t *testing.T, base string) *ResolvedPolicy {
			tree := filepath.Dir(olderScratch(t, base, "ROOT", "S"))
			t.Cleanup(SetWorldTempBasesForTesting([]string{worldDirUnder(t, canonicalTempDir(t), "world", 0o777|os.ModeSticky)}))
			rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, bwrapFacts(clean(t.TempDir())), tree)
			if err != nil {
				t.Fatal(err)
			}
			return &rp
		},
	} {
		t.Run(name, func(t *testing.T) {
			rp := set(t, isolateSessionScratchTreeBase(t))
			if s := openFor(t, rp, "", "ROOT", "S"); isOlderScratchTree(filepath.Dir(s.Dir)) {
				t.Errorf("opened the older scratch %s", s.Dir)
			}
		})
	}
}

// Listing and removal cover older trees too, by the same rules: a tree through a
// link is not followed, and a scratch in use stays with its tree.
func TestOlderTreesAreListedAndRemoved(t *testing.T) {
	base := isolateSessionScratchTreeBase(t)
	ended := olderScratch(t, base, "ENDED", "CHILD")
	olderScratch(t, base, "RUNNING", "CHILD")
	running := openFor(t, nil, "", "RUNNING", "CHILD")
	target := olderScratch(t, canonicalTempDir(t), "LINKED", "CHILD")
	symlink(t, filepath.Dir(target), filepath.Join(base, "evener-scratch-LINKED"))
	if err := os.MkdirAll(filepath.Join(base, "unrelated"), 0o700); err != nil {
		t.Fatal(err)
	}

	ids := SessionScratchTreeRootIDs(t.Context())
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"ENDED", "RUNNING"}) {
		t.Errorf("listed %q, want the two real trees", ids)
	}
	for _, id := range []string{"ENDED", "RUNNING", "LINKED"} {
		if err := RemoveSessionScratchTree(id); err != nil {
			t.Errorf("remove %s: %v", id, err)
		}
	}
	if _, err := os.Lstat(filepath.Dir(ended)); !os.IsNotExist(err) {
		t.Errorf("the ended session's tree is still there: %v", err)
	}
	for _, dir := range []string{running.Dir, target} {
		if _, err := os.Stat(filepath.Join(dir, "kept.txt")); err != nil {
			t.Errorf("removal touched %s: %v", dir, err)
		}
	}
}

// Aged unleased legacy evener-sandbox-<digits> directories (and their tombstones)
// with an allocator lease left by pre-per-user-layout sessions are reclaimed by
// SweepCrashedSessionScratch in both temp bases and the user cache directory.
// Non-numeric names, numeric directories without a lease, fresh, leased, named
// older trees, and unrelated directories stay put.
func TestSweepCrashedSessionScratchReclaimsLegacySandboxDirs(t *testing.T) {
	base := isolateSessionScratchTreeBase(t)
	cache, prevCache := canonicalTempDir(t), olderScratchUserCacheDir
	olderScratchUserCacheDir = func() (string, error) { return cache, nil }
	t.Cleanup(func() { olderScratchUserCacheDir = prevCache })

	stale := filepath.Join(base, "evener-sandbox-123456")
	tombstone := filepath.Join(base, ".evener-sandbox-654321"+crashedSessionScratchTombstoneSuffix)
	inCache := filepath.Join(cache, "evener-sandbox-777777")
	fresh := filepath.Join(base, "evener-sandbox-222222")
	live := filepath.Join(base, "evener-sandbox-333333")
	noLease := filepath.Join(base, "evener-sandbox-999999")
	unrelatedPrefix := filepath.Join(base, "evener-sandbox-fixtures")
	unrelatedTombstone := filepath.Join(base, ".evener-sandbox-fixtures"+crashedSessionScratchTombstoneSuffix)
	named := filepath.Dir(olderScratch(t, base, "ROOT", "CHILD"))
	unrelated := filepath.Join(base, "unrelated")
	for _, dir := range []string{stale, tombstone, inCache, fresh, live, noLease, unrelatedPrefix, unrelatedTombstone, unrelated} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{stale, tombstone, inCache, fresh, unrelatedPrefix, unrelatedTombstone} {
		if err := os.WriteFile(filepath.Join(dir, sessionScratchLeaseName), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lease, contended, err := acquireScratchLease(filepath.Join(live, sessionScratchLeaseName))
	if err != nil || contended {
		t.Fatalf("acquire live lease: %v, contended=%v", err, contended)
	}
	t.Cleanup(func() { _ = lease.Release() })

	old := time.Now().Add(-2 * crashedSessionScratchMaxAge)
	for _, dir := range []string{stale, tombstone, inCache, live, noLease, unrelatedPrefix, unrelatedTombstone, named, unrelated} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := SweepCrashedSessionScratch(); err != nil {
		t.Fatalf("SweepCrashedSessionScratch: %v", err)
	}
	for _, removed := range []string{stale, tombstone, inCache} {
		if _, err := os.Lstat(removed); !os.IsNotExist(err) {
			t.Errorf("legacy %s survived sweep: %v", removed, err)
		}
	}
	for _, kept := range []string{fresh, live, noLease, unrelatedPrefix, unrelatedTombstone, named, unrelated} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s was removed by sweep: %v", kept, err)
		}
	}
}
