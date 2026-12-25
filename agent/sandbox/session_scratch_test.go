package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/identifier"
)

// SessionScratchDirPath must answer the exact directory OpenSessionScratch
// allocates, so a process that reads only a session's recorded meta names the
// same scratch the allocator made.
func TestSessionScratchDirPathMatchesTheAllocatedScratch(t *testing.T) {
	t.Parallel()
	base := canonicalTempDir(t)
	opened, err := OpenSessionScratch(base, t.TempDir(), "ROOTP", "ROOTP")
	if err != nil {
		t.Fatalf("open scratch: %v", err)
	}
	t.Cleanup(func() { _ = opened.Retain() })
	if got := SessionScratchDirPath(base, "ROOTP", "ROOTP"); got != opened.Dir {
		t.Fatalf("SessionScratchDirPath = %q, want the allocated %q", got, opened.Dir)
	}
	child, err := OpenSessionScratch(base, t.TempDir(), "ROOTP", "CHILDP")
	if err != nil {
		t.Fatalf("open child scratch: %v", err)
	}
	t.Cleanup(func() { _ = child.Retain() })
	if got := SessionScratchDirPath(base, "ROOTP", "CHILDP"); got != child.Dir {
		t.Fatalf("SessionScratchDirPath = %q, want the allocated %q", got, child.Dir)
	}
}

func TestSessionScratchDirPathRefusesIdentitiesThatCannotNameOne(t *testing.T) {
	t.Parallel()
	for _, args := range []struct{ base, rootID, sessionID string }{
		{"", "ROOTQ", "ROOTQ"},
		{"   ", "ROOTQ", "ROOTQ"},
		{t.TempDir(), "", "ROOTQ"},
		{t.TempDir(), "ROOTQ", ""},
		{t.TempDir(), "..", "ROOTQ"},
		{t.TempDir(), "ROOTQ", "../evil"},
		{t.TempDir(), "ROOTQ", "sub/dir"},
		{t.TempDir(), "evener-sandbox-x", "ROOTQ"},
	} {
		if got := SessionScratchDirPath(args.base, args.rootID, args.sessionID); got != "" {
			t.Fatalf("SessionScratchDirPath(%q, %q, %q) = %q, want empty", args.base, args.rootID, args.sessionID, got)
		}
	}
}

func TestSessionScratchLifecycle(t *testing.T) {
	base := t.TempDir()
	scratch, err := NewSessionScratch(base, t.TempDir())
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	if !strings.HasPrefix(filepath.Base(scratch.Dir), sessionScratchPrefix) {
		t.Errorf("session scratch %q must carry the %q prefix", scratch.Dir, sessionScratchPrefix)
	}
	if fi, err := os.Stat(scratch.Dir); err != nil || !fi.IsDir() {
		t.Fatalf("scratch must exist as a directory: %v", err)
	} else if got := fi.Mode().Perm(); got != 0o700 {
		t.Fatalf("scratch mode = %04o, want 0700", got)
	}
	if err := os.WriteFile(filepath.Join(scratch.Dir, "scratch"), []byte("x"), 0o600); err != nil {
		t.Fatalf("scratch must be writable: %v", err)
	}
	if err := scratch.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(scratch.Dir); !os.IsNotExist(err) {
		t.Fatalf("scratch remains after cleanup: %v", err)
	}
}

func TestSessionScratchRetainReleasesLeaseWithoutRemovingDirectory(t *testing.T) {
	base := t.TempDir()
	scratch, err := NewSessionScratch(base, t.TempDir())
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	if err := scratch.Retain(); err != nil {
		t.Fatalf("Retain: %v", err)
	}
	if _, err := os.Stat(scratch.Dir); err != nil {
		t.Fatalf("Retain removed the scratch directory: %v", err)
	}

	lease, contended, err := acquireScratchLease(filepath.Join(scratch.Dir, sessionScratchLeaseName))
	if err != nil || contended {
		t.Fatalf("Retain did not release the lease: contended=%v err=%v", contended, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("release retained-directory probe lease: %v", err)
	}
	if err := scratch.Cleanup(); err != nil {
		t.Fatalf("manual Cleanup: %v", err)
	}
}

func TestSessionScratchCleanupRefusesUnownedPath(t *testing.T) {
	base := t.TempDir()
	unrelated := filepath.Join(base, "ordinary-temp")
	if err := os.Mkdir(unrelated, 0o700); err != nil {
		t.Fatal(err)
	}
	scratch := &SessionScratch{Dir: unrelated, base: base}
	if err := scratch.Cleanup(); err == nil {
		t.Fatal("Cleanup accepted a directory outside its allocated namespace")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("Cleanup touched unrelated directory: %v", err)
	}
}

func TestSessionScratchAgeSweepsOnlyStaleEvenerDirs(t *testing.T) {
	base := t.TempDir()
	stale := filepath.Join(base, sessionScratchPrefix+"crashed")
	fresh := filepath.Join(base, sessionScratchPrefix+"fresh")
	foreign := filepath.Join(base, "not-evener-keepme")
	for _, dir := range []string{stale, fresh, foreign} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, dir := range []string{stale, foreign} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}

	sweepCrashedSessionScratch(base)
	scratch, err := NewSessionScratch(base, t.TempDir())
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Cleanup() })

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale crashed-session directory remains: %v", err)
	}
	for _, dir := range []string{fresh, foreign} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("sweep removed %q: %v", dir, err)
		}
	}
}

func TestSessionScratchSweepSkipsOldLiveLease(t *testing.T) {
	base := t.TempDir()
	workspace := t.TempDir()
	live, err := NewSessionScratch(base, workspace)
	if err != nil {
		t.Fatalf("create live scratch: %v", err)
	}
	t.Cleanup(func() { _ = live.Cleanup() })
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(live.Dir, old, old); err != nil {
		t.Fatal(err)
	}

	sweepCrashedSessionScratch(base)
	next, err := NewSessionScratch(base, workspace)
	if err != nil {
		t.Fatalf("create next scratch: %v", err)
	}
	t.Cleanup(func() { _ = next.Cleanup() })
	if _, err := os.Stat(live.Dir); err != nil {
		t.Fatalf("sweep removed old scratch with a live lease: %v", err)
	}
}

func TestSessionScratchSweepRemovesOldReleasedLease(t *testing.T) {
	base := t.TempDir()
	crashed := filepath.Join(base, sessionScratchPrefix+"released")
	if err := os.Mkdir(crashed, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, contended, err := acquireScratchLease(filepath.Join(crashed, sessionScratchLeaseName))
	if err != nil || contended {
		t.Fatalf("acquire fixture lease: contended=%v err=%v", contended, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("release fixture lease: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(crashed, old, old); err != nil {
		t.Fatal(err)
	}

	sweepCrashedSessionScratch(base)
	scratch, err := NewSessionScratch(base, t.TempDir())
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Cleanup() })
	if _, err := os.Stat(crashed); !os.IsNotExist(err) {
		t.Fatalf("old scratch with released lease remains: %v", err)
	}
}

// TestSweepReclaimsAnOldDirectoryThatStillCarriesARetentionPin: scratch from
// before retention was removed still holds its pin file, and nothing reads pins
// any more, so an old unleased one is ordinary leftover scratch.
func TestSweepReclaimsAnOldDirectoryThatStillCarriesARetentionPin(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, sessionScratchPrefix+"pinned")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".evener-retained-session.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := sweepCrashedSessionScratch(base); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("an old pinned directory survived the sweep: %v", err)
	}
}

func TestNewSessionScratchDoesNotSweepReleasedDirectories(t *testing.T) {
	base := t.TempDir()
	released := filepath.Join(base, sessionScratchPrefix+"released")
	if err := os.Mkdir(released, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, contended, err := acquireScratchLease(filepath.Join(released, sessionScratchLeaseName))
	if err != nil || contended {
		t.Fatalf("acquire fixture lease: contended=%v err=%v", contended, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("release fixture lease: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(released, old, old); err != nil {
		t.Fatal(err)
	}

	scratch, err := NewSessionScratch(base, t.TempDir())
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Cleanup(); _ = os.RemoveAll(released) })
	if _, err := os.Stat(released); err != nil {
		t.Fatalf("NewSessionScratch must not auto-clean a released directory: %v", err)
	}
}

func TestSessionScratchFallsBackOutsideWorkspace(t *testing.T) {
	workspace := t.TempDir()
	cacheBase := t.TempDir()
	canonicalCacheBase, err := filepath.EvalSymlinks(cacheBase)
	if err != nil {
		t.Fatal(err)
	}
	oldTemp, oldCache := sessionScratchTempDir, sessionScratchUserCacheDir
	sessionScratchTempDir = func() string { return filepath.Join(workspace, "tmp") }
	sessionScratchUserCacheDir = func() (string, error) { return cacheBase, nil }
	t.Cleanup(func() {
		sessionScratchTempDir = oldTemp
		sessionScratchUserCacheDir = oldCache
	})
	if err := os.MkdirAll(sessionScratchTempDir(), 0o755); err != nil {
		t.Fatal(err)
	}

	scratch, err := NewSessionScratch("", workspace)
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Cleanup() })
	if !identifier.PathUnder(scratch.Dir, canonicalCacheBase) {
		t.Fatalf("scratch %q is not under cache fallback %q", scratch.Dir, cacheBase)
	}
	if identifier.PathUnder(scratch.Dir, workspace) {
		t.Fatalf("scratch %q is inside workspace %q", scratch.Dir, workspace)
	}
}

func TestSessionScratchDoesNotChmodCandidateBase(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0o750); err != nil {
		t.Fatal(err)
	}
	scratch, err := NewSessionScratch(base, t.TempDir())
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	if got := fileMode(t, base); got != 0o750 {
		t.Fatalf("base mode after allocation = %04o, want 0750", got)
	}
	if got := fileMode(t, scratch.Dir); got != 0o700 {
		t.Fatalf("scratch mode = %04o, want 0700", got)
	}
	if err := scratch.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if got := fileMode(t, base); got != 0o750 {
		t.Fatalf("base mode after cleanup = %04o, want 0750", got)
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestSweepCrashedSessionScratchReportsUnusableBase(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-base")
	if err := sweepCrashedSessionScratch(missing); err == nil {
		t.Error("sweep of an unreadable base reported success")
	}

	oldTemp, oldCache := sessionScratchTempDir, sessionScratchUserCacheDir
	sessionScratchTempDir = func() string { return missing }
	sessionScratchUserCacheDir = func() (string, error) { return "", errors.New("no cache dir") }
	// The sweep also walks every world-usable host temp base a session temp
	// container may live in, so "no usable base" has to make those unusable too.
	// The assertion (a sweep with nothing it can read reports failure) is
	// unchanged; only the fixture covers the second base class.
	t.Cleanup(SetWorldTempBasesForTesting([]string{missing}))
	t.Cleanup(func() {
		sessionScratchTempDir = oldTemp
		sessionScratchUserCacheDir = oldCache
	})
	if err := SweepCrashedSessionScratch(t.TempDir()); err == nil {
		t.Error("sweep with no usable scratch base reported success")
	}
}

func TestSessionScratchAllocationLeavesCacheBaseAloneWhenTempBaseWorks(t *testing.T) {
	consulted := false
	oldCache := sessionScratchUserCacheDir
	sessionScratchUserCacheDir = func() (string, error) {
		consulted = true
		return "", errors.New("cache base is unavailable")
	}
	t.Cleanup(func() { sessionScratchUserCacheDir = oldCache })

	scratch, err := NewSessionScratch(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Cleanup() })
	if consulted {
		t.Error("allocation reached for the user cache base while the temp base was usable")
	}
}

func TestNilSessionScratchCleanupIsANoop(t *testing.T) {
	var scratch *SessionScratch
	if err := scratch.Cleanup(); err != nil {
		t.Fatalf("Cleanup of no scratch = %v, want nil", err)
	}
}

// TestNewSessionScratchSkipsAFileAsABase: a base that exists but is not a
// directory cannot hold scratch. Allocation moves on to the next base and, with
// none left, fails without creating anything.
func TestNewSessionScratchSkipsAFileAsABase(t *testing.T) {
	fileBase := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(fileBase, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldCache := sessionScratchUserCacheDir
	t.Cleanup(func() { sessionScratchUserCacheDir = oldCache })

	cacheBase := t.TempDir()
	sessionScratchUserCacheDir = func() (string, error) { return cacheBase, nil }
	scratch, err := NewSessionScratch(fileBase, t.TempDir())
	if err != nil {
		t.Fatalf("NewSessionScratch with a usable fallback base: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Cleanup() })
	if got := filepath.Dir(scratch.Dir); got != identifier.ResolveClean(cacheBase) {
		t.Errorf("scratch allocated in %q, want the fallback base %q", got, cacheBase)
	}

	sessionScratchUserCacheDir = func() (string, error) { return fileBase, nil }
	if scratch, err := NewSessionScratch(fileBase, t.TempDir()); err == nil {
		t.Fatalf("NewSessionScratch allocated under a file: %+v", scratch)
	}
}

// vanishedEntry is a directory entry that was listed but is gone by the time
// its age is read, as when a concurrent sweep removes it.
type vanishedEntry struct{ name string }

func (e vanishedEntry) Name() string             { return e.name }
func (vanishedEntry) IsDir() bool                { return true }
func (vanishedEntry) Type() os.FileMode          { return os.ModeDir }
func (vanishedEntry) Info() (os.FileInfo, error) { return nil, os.ErrNotExist }

// TestSweepSkipsAnEntryThatVanishedMidSweep: a candidate whose age cannot be read
// belongs to someone else and is neither an error nor a reason to stop reclaiming
// the stale directories after it. Entries only vanish between a listing and its
// stat, so the listing is swapped.
func TestSweepSkipsAnEntryThatVanishedMidSweep(t *testing.T) {
	base := t.TempDir()
	stale := filepath.Join(base, sessionScratchPrefix+"stale")
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	prev := sessionScratchReadDir
	t.Cleanup(func() { sessionScratchReadDir = prev })
	sessionScratchReadDir = func(dir string) ([]os.DirEntry, error) {
		entries, err := os.ReadDir(dir)
		return append([]os.DirEntry{vanishedEntry{sessionScratchPrefix + "vanished"}, vanishedEntry{"." + sessionScratchPrefix + "x" + crashedSessionScratchTombstoneSuffix}}, entries...), err
	}
	if err := sweepCrashedSessionScratch(base); err != nil {
		t.Fatalf("sweep = %v, want nil", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale directory after the vanished entry survived the sweep: %v", err)
	}
}
