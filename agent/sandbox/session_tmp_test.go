//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package sandbox

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
