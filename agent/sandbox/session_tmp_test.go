//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package sandbox

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/envvars"
)

func newSessionTmp(t *testing.T, id string) *SessionTmp {
	t.Helper()
	tmp, err := NewSessionTmp(id, nil)
	if err != nil {
		t.Fatalf("NewSessionTmp(%q): %v", id, err)
	}
	return tmp
}

// retainedSessionTmp is a temp directory as a session with a detached command
// leaves it: on disk, with its lock free.
func retainedSessionTmp(t *testing.T, id string) string {
	t.Helper()
	tmp := newSessionTmp(t, id)
	if err := tmp.Retain(); err != nil {
		t.Fatalf("Retain: %v", err)
	}
	return tmp.Dir
}

func ageForSweep(t *testing.T, paths ...string) {
	t.Helper()
	aged := time.Now().Add(-2 * crashedSessionScratchMaxAge)
	for _, path := range paths {
		if err := os.Chtimes(path, aged, aged); err != nil {
			t.Fatal(err)
		}
	}
}

func assertExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("%s must exist: %v", path, err)
	}
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s must be gone: %v", path, err)
	}
}

// unlinkLockOnce makes the next temp lock on path lose its file between the
// open and the check that follows, as a removal of the directory does.
func unlinkLockOnce(t *testing.T, path string) {
	t.Helper()
	previous := acquireSessionTmpLockFile
	done := false
	acquireSessionTmpLockFile = func(p string) (scratchLease, bool, error) {
		lease, contended, err := previous(p)
		if p == path && !done {
			done = true
			if removeErr := os.Remove(p); removeErr != nil {
				t.Fatal(removeErr)
			}
		}
		return lease, contended, err
	}
	t.Cleanup(func() { acquireSessionTmpLockFile = previous })
}

// hostHasWorldUsableTempBase reports whether this machine actually offers a base a
// container could live in. The live arbitrary-uid test uses the REAL bases on
// purpose — an injected fixture base sits under t.TempDir(), which an arbitrary uid
// cannot even traverse — so it has to skip rather than fail where none serves.
func hostHasWorldUsableTempBase() bool {
	candidates, err := worldTempBaseCandidates()
	if err != nil {
		return false
	}
	for _, candidate := range candidates {
		if _, ok := validWorldTempBase(candidate); ok {
			return true
		}
	}
	return false
}

// isolateScratchBases removes the temp dir from the sweep's
// candidate set so a test's own host-temp base is the only one walked.
func isolateScratchBases(t *testing.T) {
	t.Helper()
	missing := filepath.Join(t.TempDir(), "missing-base")
	previous := sessionScratchTempDir
	sessionScratchTempDir = func() string { return missing }
	t.Cleanup(func() { sessionScratchTempDir = previous })
}

func TestNewSessionTmpLayout(t *testing.T) {
	base := worldBase(t)
	first := newSessionTmp(t, "S1")
	t.Cleanup(func() { _ = first.Remove() })
	dir := filepath.Join(UserTempDir(base), "tmp", "S1")
	if first.Dir != dir {
		t.Fatalf("Dir = %q, want %q", first.Dir, dir)
	}
	assertMode(t, UserTempDir(base), 0o711)
	assertMode(t, filepath.Dir(dir), 0o711)
	assertMode(t, dir, worldDirMode)
	assertExists(t, dir+".lock")

	second := newSessionTmp(t, "S1")
	if second.Dir != dir+"-2" {
		t.Fatalf("second Dir = %q, want %q", second.Dir, dir+"-2")
	}
	if !second.HasLease() {
		t.Error("a fresh temp directory must hold its lock")
	}
	if err := second.Remove(); err != nil {
		t.Fatal(err)
	}
	assertExists(t, dir)
	assertMissing(t, dir+"-2")
	assertMissing(t, dir+"-2.lock")
}

func TestNewSessionTmpNeverReopens(t *testing.T) {
	worldBase(t)
	dir := retainedSessionTmp(t, "S1")
	kept := filepath.Join(dir, "kept")
	if err := os.WriteFile(kept, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	again := newSessionTmp(t, "S1")
	t.Cleanup(func() { _ = again.Remove() })
	if again.Dir != dir+"-2" {
		t.Fatalf("Dir = %q, want %q", again.Dir, dir+"-2")
	}
	assertExists(t, kept)
}

func TestNewSessionTmpUnnamed(t *testing.T) {
	base := worldBase(t)
	first, second := newSessionTmp(t, ""), newSessionTmp(t, "")
	t.Cleanup(func() { _ = errors.Join(first.Remove(), second.Remove()) })
	tree := filepath.Join(UserTempDir(base), "tmp")
	for _, tmp := range []*SessionTmp{first, second} {
		if filepath.Dir(tmp.Dir) != tree {
			t.Errorf("Dir = %q, want one in %q", tmp.Dir, tree)
		}
	}
	if first.Dir == second.Dir {
		t.Errorf("two unnamed sessions share %q", first.Dir)
	}
}

func TestNewSessionTmpRejectsUnsafeID(t *testing.T) {
	base := worldBase(t)
	for _, id := range []string{".", "..", "a/b", "../escape"} {
		if tmp, err := NewSessionTmp(id, nil); err == nil {
			t.Errorf("NewSessionTmp(%q) = %q, want an error", id, tmp.Dir)
		}
	}
	assertEmptyDir(t, base)
}

// A lock file that was removed after it was opened locks nothing anyone else
// can see, so the name is treated as taken.
func TestNewSessionTmpRefusesAnUnlinkedLock(t *testing.T) {
	base := worldBase(t)
	dir := filepath.Join(UserTempDir(base), "tmp", "S1")
	unlinkLockOnce(t, dir+".lock")
	tmp := newSessionTmp(t, "S1")
	t.Cleanup(func() { _ = tmp.Remove() })
	if tmp.Dir != dir+"-2" {
		t.Fatalf("Dir = %q, want %q", tmp.Dir, dir+"-2")
	}
	assertMissing(t, dir)
}

// TestSessionTmpRemove: Remove takes the directory and its lock, including
// after Retain, and refuses anything outside a temp tree.
func TestSessionTmpRemove(t *testing.T) {
	base := worldBase(t)
	for _, retain := range []bool{false, true} {
		tmp := newSessionTmp(t, "S1")
		if retain {
			if err := tmp.Retain(); err != nil {
				t.Fatal(err)
			}
		}
		if err := tmp.Remove(); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		assertMissing(t, tmp.Dir)
		assertMissing(t, tmp.Dir+".lock")
		if tmp.HasLease() {
			t.Error("Remove must release the lock")
		}
	}

	unrelated := filepath.Join(base, "ordinary-temp")
	if err := os.Mkdir(unrelated, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (&SessionTmp{Dir: unrelated}).Remove(); err == nil {
		t.Fatal("Remove accepted a directory outside a temp tree")
	}
	assertExists(t, unrelated)
}

// A refused per-user directory sends allocation to the next base.
func TestNewSessionTmpSkipsARefusedUserDir(t *testing.T) {
	root := canonicalTempDir(t)
	refused := worldDirUnder(t, root, "refused", 0o755)
	healthy := worldDirUnder(t, root, "healthy", 0o755)
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, UserTempDir(refused)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetWorldTempBasesForTesting([]string{refused, healthy}))

	tmp := newSessionTmp(t, "S1")
	t.Cleanup(func() { _ = tmp.Remove() })
	if want := filepath.Join(UserTempDir(healthy), "tmp", "S1"); tmp.Dir != want {
		t.Fatalf("Dir = %q, want %q", tmp.Dir, want)
	}
	assertEmptyDir(t, elsewhere)
}

// TestSessionTmpRequiresWorldUsableBase: the container must never be created in
// a base an arbitrary uid cannot use — that is the whole point — so a private
// base (0700), a base that is world-writable but NOT world-traversable (1776: an
// arbitrary uid can reach nothing inside it), a missing base and an empty base set
// are all refused, and no directory is left behind by the refusal.
func TestSessionTmpRequiresWorldUsableBase(t *testing.T) {
	private := t.TempDir()
	noTraverse := filepath.Join(t.TempDir(), "no-traverse")
	if err := os.Mkdir(noTraverse, 0o700); err != nil {
		t.Fatal(err)
	}
	// 1776: world-writable and sticky, but no world execute, so an arbitrary uid
	// cannot even chdir into it — a writable, unreachable base cannot serve.
	if err := os.Chmod(noTraverse, 0o776|os.ModeSticky); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		bases []string
	}{
		{"private base", []string{private}},
		{"non-traversable base", []string{noTraverse}},
		{"missing and private bases", []string{"", filepath.Join(private, "missing"), private}},
		{"no bases", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(SetWorldTempBasesForTesting(tc.bases))
			if _, err := NewSessionTmp("S1", nil); err == nil {
				t.Fatalf("NewSessionTmp accepted %v", tc.bases)
			}
			// Every candidate base, not just the first: a refusal must leave nothing
			// behind in ANY base it tried.
			for _, candidate := range tc.bases {
				entries, err := os.ReadDir(candidate)
				if err != nil {
					continue // not a directory; nothing can have leaked into it
				}
				if len(entries) != 0 {
					t.Fatalf("a refused container leaked into the rejected base %q: %v", candidate, entries)
				}
			}
		})
	}
}

// TestSessionTmpFallsBackToALaterBase: a candidate that cannot serve must not end
// provisioning while a later candidate can. The first entries here are rejected by
// the mode check (a plain file, a private dir); the last is a real world-usable
// base, and the container must come from it.
func TestSessionTmpFallsBackToALaterBase(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	healthy := filepath.Join(canonicalTempDir(t), "healthy")
	if err := os.Mkdir(healthy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(healthy, worldDirMode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetWorldTempBasesForTesting([]string{notADir, t.TempDir(), healthy}))

	tmp := newSessionTmp(t, "S1")
	t.Cleanup(func() { _ = tmp.Remove() })
	if want := filepath.Join(UserTempDir(healthy), "tmp", "S1"); tmp.Dir != want {
		t.Fatalf("Dir = %q, want %q from the last usable base", tmp.Dir, want)
	}
}

// TestSessionTmpPrivilegeDropE2E: a child that is another uid creates its temp
// files inside a session temp directory.
//
// It is an explicit opt-in (EVENER_TMPDIR_PRIVDROP_E2E=1), per
// docs/developing-evener/testing.md: it needs a real world-usable host temp, the
// external `mktemp`, a `sudo` that may drop to `nobody`, and the real temp
// bases — none of which a default test may depend on. The modes that make a
// foreign uid's write possible are asserted deterministically by
// TestNewSessionTmpLayout.
//
// Cleanup of what the other uid creates stays best-effort: a non-empty nested
// 0700 subtree cannot be removed by the owner of the directory above it
// (TestSweepSessionTmpReportsUnremovableDir).
//
// Run it with:
//
//	EVENER_TMPDIR_PRIVDROP_E2E=1 go test ./agent/sandbox -run TestSessionTmpPrivilegeDropE2E -count=1 -v
func TestSessionTmpPrivilegeDropE2E(t *testing.T) {
	if os.Getenv("EVENER_TMPDIR_PRIVDROP_E2E") != "1" {
		t.Skip("set EVENER_TMPDIR_PRIVDROP_E2E=1 to run the privilege-drop end-to-end check")
	}
	// Keeps the test's own temp dir, which another uid cannot reach, out of the
	// candidate bases.
	isolateScratchBases(t)
	if !hostHasWorldUsableTempBase() {
		t.Skip("this host offers no world-usable host temp base")
	}
	tmp := newSessionTmp(t, "privdrop")
	t.Cleanup(func() {
		if err := tmp.Remove(); err != nil {
			// A foreign nested subtree is unremovable. Leave no residue behind
			// by force when we can.
			_ = exec.Command("sudo", "-n", "rm", "-rf", tmp.Dir).Run()
		}
	})

	uid := privilegeDropTarget(t)
	if uid == "" {
		t.Skip("no working privilege drop to another uid on this host")
	}
	created := runAsUID(t, uid, tmp.Dir, "mktemp", "-d")
	if !strings.HasPrefix(created, tmp.Dir+string(filepath.Separator)) {
		t.Fatalf("arbitrary uid created %q, want a directory inside %q", created, tmp.Dir)
	}
	info, err := os.Stat(created)
	if err != nil || !info.IsDir() {
		t.Fatalf("arbitrary uid's temp dir %q must exist: %v", created, err)
	}

	// A flat file the other uid made is removable by the directory's owner
	// (that is what the sticky bit guarantees).
	flat := runAsUID(t, uid, tmp.Dir, "mktemp")
	if err := os.Remove(flat); err != nil {
		t.Errorf("the owner must be able to unlink a flat entry another uid created: %v", err)
	}
}

// TestSweepSessionTmp: the sweep reclaims a temp directory once it is old and
// nothing holds its lock, along with the lock, and an old lock left without a
// directory.
func TestSweepSessionTmp(t *testing.T) {
	worldBase(t)
	isolateScratchBases(t)

	stale := retainedSessionTmp(t, "stale")
	fresh := retainedSessionTmp(t, "fresh")
	live := newSessionTmp(t, "live")
	t.Cleanup(func() { _ = live.Remove() })
	tree := filepath.Dir(stale)
	staleOrphan, freshOrphan := filepath.Join(tree, "gone.lock"), filepath.Join(tree, "new.lock")
	for _, lock := range []string{staleOrphan, freshOrphan} {
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ageForSweep(t, stale, live.Dir, staleOrphan)

	if err := SweepCrashedSessionScratch(); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	for _, path := range []string{stale, stale + ".lock", staleOrphan} {
		assertMissing(t, path)
	}
	for _, path := range []string{fresh, fresh + ".lock", live.Dir, live.Dir + ".lock", freshOrphan} {
		assertExists(t, path)
	}
}

// A sweep holding a lock the path no longer names holds nothing, so it leaves
// the directory alone.
func TestSweepSessionTmpRefusesAnUnlinkedLock(t *testing.T) {
	worldBase(t)
	isolateScratchBases(t)
	dir := retainedSessionTmp(t, "S1")
	ageForSweep(t, dir)
	unlinkLockOnce(t, dir+".lock")

	if err := SweepCrashedSessionScratch(); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	assertExists(t, dir)
}

// A directory replaced by a non-directory file before the sweep takes its lock
// is no longer a session temp directory, even when the replacement carries an
// old timestamp.
func TestSweepSessionTmpSkipsDirectoryReplacedByFile(t *testing.T) {
	worldBase(t)
	isolateScratchBases(t)
	dir := retainedSessionTmp(t, "replaced")
	ageForSweep(t, dir)

	previous := acquireSessionTmpLockFile
	swapped := false
	acquireSessionTmpLockFile = func(p string) (scratchLease, bool, error) {
		if p == dir+".lock" && !swapped {
			swapped = true
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			ageForSweep(t, dir)
		}
		return previous(p)
	}
	t.Cleanup(func() { acquireSessionTmpLockFile = previous })

	if err := SweepCrashedSessionScratch(); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("%s was removed: %v", dir, err)
	}
	if info.IsDir() {
		t.Fatalf("%s is a directory, want the replacement file", dir)
	}
}

// A directory the owner cannot remove — as with a foreign uid's nested 0700
// subtree — is reported and kept with its lock, and the rest are still
// reclaimed.
func TestSweepSessionTmpReportsUnremovableDir(t *testing.T) {
	worldBase(t)
	isolateScratchBases(t)
	stuck := retainedSessionTmp(t, "stuck")
	reapable := retainedSessionTmp(t, "reapable")
	sessionScratchRemoveTree = func(dir string) error {
		if dir == stuck {
			return errors.New("permission denied")
		}
		return removeTree(dir)
	}
	t.Cleanup(func() { sessionScratchRemoveTree = removeTree })
	ageForSweep(t, stuck, reapable)

	if err := SweepCrashedSessionScratch(); err == nil {
		t.Error("sweep reported success though it could not remove a directory")
	}
	assertExists(t, stuck)
	assertExists(t, stuck+".lock")
	assertMissing(t, reapable)
}

// privilegeDropTarget returns a username this host can become non-interactively,
// or "" when the test must not attempt a live drop.
func privilegeDropTarget(t *testing.T) string {
	t.Helper()
	if os.Getuid() == 0 {
		return ""
	}
	if _, err := exec.LookPath("sudo"); err != nil {
		return ""
	}
	if err := exec.Command("sudo", "-n", "-u", "nobody", "true").Run(); err != nil {
		return ""
	}
	return "nobody"
}

// runAsUID runs argv as username uid with TMPDIR set to dir, returning the
// trimmed stdout (empty for a command that prints nothing, e.g. mkdir). It fails
// the test only when the command cannot run at all; callers that need a value
// assert it themselves.
func runAsUID(t *testing.T, uid, dir string, argv ...string) string {
	t.Helper()
	args := append([]string{"-n", "-u", uid, "env", "TMPDIR=" + dir}, argv...)
	out, err := exec.Command("sudo", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("sudo %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Tool caches are redirected into the temp directory, which any user can write.
// The directory holding them is private.
func TestNewSessionTmpHoldsAPrivateCacheDir(t *testing.T) {
	worldBase(t)
	tmp := newSessionTmp(t, "S1")
	t.Cleanup(func() { _ = tmp.Remove() })
	assertMode(t, filepath.Join(tmp.Dir, ".evener-cache"), 0o700)
}

func TestSessionTmpRemoveLeavesAHeldDirectory(t *testing.T) {
	worldBase(t)
	tmp := newSessionTmp(t, "S1")
	if err := tmp.Retain(); err != nil {
		t.Fatalf("Retain: %v", err)
	}
	holder, contended, err := acquireSessionTmpLock(tmp.Dir + ".lock")
	if err != nil || contended {
		t.Fatalf("take the released lock: contended=%v err=%v", contended, err)
	}
	t.Cleanup(func() { _ = holder.Release() })

	// Remove may report the contention; what matters is that nothing goes.
	_ = tmp.Remove()
	assertExists(t, tmp.Dir)
	assertExists(t, tmp.Dir+".lock")
}

func TestSessionTmpFailedRemovalKeepsDirectoryAndLock(t *testing.T) {
	worldBase(t)
	tmp := newSessionTmp(t, "S1")
	sessionScratchRemoveTree = func(string) error {
		return errors.New("permission denied")
	}
	t.Cleanup(func() { sessionScratchRemoveTree = removeTree })

	if err := tmp.Remove(); err == nil {
		t.Error("Remove reported success though the directory stayed")
	}
	assertExists(t, tmp.Dir)
	assertExists(t, tmp.Dir+".lock")
	if tmp.HasLease() {
		t.Error("a failed removal must release the lock for the sweep to retry")
	}
}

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

// worldUsableBaseForTest creates a directory with /tmp's own mode (world-
// writable, world-traversable, sticky) that a test can name as a host temp base.
func worldUsableBaseForTest(t *testing.T) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "host-temp")
	if err := os.Mkdir(base, worldDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, worldDirMode); err != nil {
		t.Fatal(err)
	}
	return base
}

// retainedAgedSessionTmpIn leaves in base a temp directory retained exactly as
// a session with a detached command leaves it, aged past the reclaim window, so
// the sweep removes it if and only if it walks base.
func retainedAgedSessionTmpIn(t *testing.T, base string) string {
	t.Helper()
	restore := SetWorldTempBasesForTesting([]string{base})
	defer restore()
	dir := retainedSessionTmp(t, "S1")
	ageForSweep(t, dir)
	return dir
}

// requireOnlyBases stops a test before it mints or sweeps anything unless the
// bases in force are exactly want. Without it, an implementation that ignored
// the variable would fall back to the machine's real /tmp and /var/tmp, and the
// test would create containers there or reclaim other sessions' scratch.
func requireOnlyBases(t *testing.T, want ...string) {
	t.Helper()
	got, err := worldTempBaseCandidates()
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("bases in force = %v, %v; want exactly %v before touching any of them", got, err, want)
	}
}

// defaultBasesWithTempDir lists the default bases, unset variable and all, for
// a process whose temp dir is temp.
func defaultBasesWithTempDir(t *testing.T, temp string) []string {
	t.Helper()
	previous := sessionScratchTempDir
	sessionScratchTempDir = func() string { return temp }
	t.Cleanup(func() { sessionScratchTempDir = previous })
	t.Setenv(envvars.EVENERHostTempBases.Name, "")
	if err := envvars.EVENERHostTempBases.Unsetenv(); err != nil {
		t.Fatal(err)
	}
	got, err := worldTempBaseCandidates()
	if err != nil {
		t.Fatalf("worldTempBaseCandidates with the variable unset: %v", err)
	}
	return got
}

func TestDefaultWorldTempBases(t *testing.T) {
	t.Run("default order", func(t *testing.T) {
		got := defaultBasesWithTempDir(t, "/var/tmp")
		if want := []string{"/var/tmp", "/tmp", "/var/tmp"}; !slices.Equal(got, want) {
			t.Fatalf("bases = %v, want %v", got, want)
		}
	})
	t.Run("needs reachable parents", func(t *testing.T) {
		hidden := worldDirUnder(t, canonicalTempDir(t), "private", 0o700)
		got := defaultBasesWithTempDir(t, hidden)
		if want := []string{"/tmp", "/var/tmp"}; !slices.Equal(got, want) {
			t.Fatalf("bases = %v, want %v without %q", got, want, hidden)
		}
	})
	t.Run("never a session dir", func(t *testing.T) {
		tree := filepath.Join(UserTempDir(t.TempDir()), "tmp")
		if err := os.MkdirAll(tree, 0o700); err != nil {
			t.Fatal(err)
		}
		session := filepath.Join(tree, "S1")
		if err := os.Symlink("/var/tmp", session); err != nil {
			t.Fatal(err)
		}
		got := defaultBasesWithTempDir(t, session)
		if want := []string{"/tmp", "/var/tmp"}; !slices.Equal(got, want) {
			t.Fatalf("bases = %v, want %v without %q", got, want, session)
		}
	})
}

// TestHostTempBasesEnvReplacesTheDefaults pins the list parse: an OS path list,
// in order, replacing the defaults rather than adding to them.
func TestHostTempBasesEnvReplacesTheDefaults(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	t.Setenv(envvars.EVENERHostTempBases.Name, first+string(os.PathListSeparator)+second)
	got, err := worldTempBaseCandidates()
	if err != nil {
		t.Fatalf("worldTempBaseCandidates: %v", err)
	}
	if want := []string{first, second}; !slices.Equal(got, want) {
		t.Fatalf("bases = %v, want %v", got, want)
	}
}

// TestHostTempBasesEnvRefusesAMalformedValue pins the loud refusal: a value
// that is set but names no usable list is an error at every consumer, and is
// never quietly replaced by /tmp and /var/tmp. Falling back would send the
// startup sweep to exactly the bases the variable was set to keep it out of.
func TestHostTempBasesEnvRefusesAMalformedValue(t *testing.T) {
	abs := t.TempDir()
	sep := string(os.PathListSeparator)
	for name, value := range map[string]string{
		"empty":          "",
		"blank":          "  ",
		"relative entry": "relative/tmp",
		"empty entry":    abs + sep + sep + abs,
		"trailing sep":   abs + sep,
	} {
		t.Run(name, func(t *testing.T) {
			isolateScratchBases(t)
			t.Setenv(envvars.EVENERHostTempBases.Name, value)

			bases, err := worldTempBaseCandidates()
			if err == nil || !strings.Contains(err.Error(), envvars.EVENERHostTempBases.Name) {
				t.Fatalf("worldTempBaseCandidates(%q) = %v, %v; want an error naming %s", value, bases, err, envvars.EVENERHostTempBases.Name)
			}
			if bases != nil {
				t.Fatalf("worldTempBaseCandidates(%q) returned bases %v alongside its error", value, bases)
			}
			if tmp, err := NewSessionTmp("S1", nil); err == nil || !strings.Contains(err.Error(), envvars.EVENERHostTempBases.Name) {
				if tmp != nil {
					_ = tmp.Remove()
				}
				t.Fatalf("NewSessionTmp under %q = %v; want an error naming %s", value, err, envvars.EVENERHostTempBases.Name)
			}
			if err := SweepCrashedSessionScratch(); err == nil || !strings.Contains(err.Error(), envvars.EVENERHostTempBases.Name) {
				t.Fatalf("SweepCrashedSessionScratch under %q = %v; want an error naming %s", value, err, envvars.EVENERHostTempBases.Name)
			}
		})
	}
}

// TestNewSessionTmpMintsInTheHostTempBasesEnv: with the variable set, a session
// temp directory is created in the base it names.
func TestNewSessionTmpMintsInTheHostTempBasesEnv(t *testing.T) {
	base := worldUsableBaseForTest(t)
	t.Setenv(envvars.EVENERHostTempBases.Name, base)
	requireOnlyBases(t, base)

	tmp, err := NewSessionTmp("S1", nil)
	if err != nil {
		t.Fatalf("NewSessionTmp: %v", err)
	}
	t.Cleanup(func() { _ = tmp.Remove() })
	canonical, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(UserTempDir(canonical), "tmp", "S1"); tmp.Dir != want {
		t.Fatalf("Dir = %q, want %q in the base %s names", tmp.Dir, want, envvars.EVENERHostTempBases.Name)
	}
}

// TestNewSessionTmpValidatesHostTempBasesEnvLikeTheDefaults: a named base that
// is not a world-writable sticky directory is refused the same way /tmp would
// be, and a later entry that serves is used instead.
func TestNewSessionTmpValidatesHostTempBasesEnvLikeTheDefaults(t *testing.T) {
	private := t.TempDir() // 0700, not sticky: no other uid could use it
	base := worldUsableBaseForTest(t)
	t.Setenv(envvars.EVENERHostTempBases.Name, private+string(os.PathListSeparator)+base)
	requireOnlyBases(t, private, base)

	tmp, err := NewSessionTmp("S1", nil)
	if err != nil {
		t.Fatalf("NewSessionTmp: %v", err)
	}
	t.Cleanup(func() { _ = tmp.Remove() })
	canonical, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(UserTempDir(canonical), "tmp", "S1"); tmp.Dir != want {
		t.Fatalf("Dir = %q, want %q rather than one in the private %q", tmp.Dir, want, private)
	}

	t.Setenv(envvars.EVENERHostTempBases.Name, private)
	requireOnlyBases(t, private)
	if tmp, err := NewSessionTmp("S1", nil); err == nil {
		_ = tmp.Remove()
		t.Fatalf("NewSessionTmp minted %q in a base that is not world-usable", tmp.Dir)
	}
}

// TestSweepWalksOnlyTheHostTempBasesEnv is the property the variable exists
// for: a process started with it set reclaims abandoned temp directories in the base
// it names and leaves every other host temp alone. The decoy base stands in for
// the machine's /tmp.
func TestSweepWalksOnlyTheHostTempBasesEnv(t *testing.T) {
	isolateScratchBases(t)
	named := worldUsableBaseForTest(t)
	decoyBase := worldUsableBaseForTest(t)
	abandoned := retainedAgedSessionTmpIn(t, named)
	decoy := retainedAgedSessionTmpIn(t, decoyBase)
	t.Setenv(envvars.EVENERHostTempBases.Name, named)
	requireOnlyBases(t, named)

	if err := SweepCrashedSessionScratch(); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if _, err := os.Stat(abandoned); !os.IsNotExist(err) {
		t.Errorf("abandoned temp dir %q in the named base survived the sweep: %v", abandoned, err)
	}
	if _, err := os.Stat(decoy); err != nil {
		t.Errorf("the sweep reached %q, outside the bases %s names: %v", decoy, envvars.EVENERHostTempBases.Name, err)
	}
}

// TestSetWorldTempBasesForTestingOutranksTheHostTempBasesEnv: a test binary's
// TestMain exports the variable for the child processes it starts, and a test
// inside that binary that points the bases at its own fixture must still get
// that fixture.
func TestSetWorldTempBasesForTestingOutranksTheHostTempBasesEnv(t *testing.T) {
	t.Setenv(envvars.EVENERHostTempBases.Name, t.TempDir())
	fixture := t.TempDir()
	t.Cleanup(SetWorldTempBasesForTesting([]string{fixture}))
	got, err := worldTempBaseCandidates()
	if err != nil {
		t.Fatalf("worldTempBaseCandidates: %v", err)
	}
	if want := []string{fixture}; !slices.Equal(got, want) {
		t.Fatalf("bases = %v, want the testing override %v", got, want)
	}
}
