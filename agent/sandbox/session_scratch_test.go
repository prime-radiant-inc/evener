package sandbox

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// SessionScratchDirPath must answer the exact directory OpenSessionScratch
// allocates, so a process that reads only a session's recorded meta names the
// same scratch the allocator made.
func TestSessionScratchDirPathMatchesTheAllocatedScratch(t *testing.T) {
	t.Parallel()
	base := canonicalTempDir(t)
	opened, err := OpenSessionScratch(base, "ROOTP", "ROOTP")
	if err != nil {
		t.Fatalf("open scratch: %v", err)
	}
	t.Cleanup(func() { _ = opened.Retain() })
	if got := SessionScratchDirPath(base, "ROOTP", "ROOTP"); got != opened.Dir {
		t.Fatalf("SessionScratchDirPath = %q, want the allocated %q", got, opened.Dir)
	}
	child, err := OpenSessionScratch(base, "ROOTP", "CHILDP")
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
	} {
		if got := SessionScratchDirPath(args.base, args.rootID, args.sessionID); got != "" {
			t.Fatalf("SessionScratchDirPath(%q, %q, %q) = %q, want empty", args.base, args.rootID, args.sessionID, got)
		}
	}
}

func TestSessionScratchLifecycle(t *testing.T) {
	base := t.TempDir()
	scratch, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	if !isUserTempTree(filepath.Dir(scratch.Dir), disposableTreeName) {
		t.Errorf("session scratch %q is not in the disposable tree", scratch.Dir)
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
	scratch, err := NewSessionScratch(base)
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

// TestAcquireScratchLeaseRefusesSymlink: O_NOFOLLOW refuses a symlink lease
// path, returning an open error.
func TestAcquireScratchLeaseRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, _, err := acquireScratchLease(link)
	if err == nil {
		t.Fatal("expected error for symlink")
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

func TestSessionScratchAgeSweepsOnlyStaleDisposableDirs(t *testing.T) {
	base, disposable := disposableTreeForTest(t)
	stale := filepath.Join(disposable, "crashed")
	fresh := filepath.Join(disposable, "fresh")
	named := filepath.Join(UserTempDir(base), scratchTreeName, "ROOT")
	for _, dir := range []string{stale, fresh, named} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, dir := range []string{stale, named} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}

	if err := sweepDisposableSessionScratch(base); err != nil {
		t.Fatalf("sweep: %v", err)
	}

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale crashed-session directory remains: %v", err)
	}
	for _, dir := range []string{fresh, named} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("sweep removed %q: %v", dir, err)
		}
	}
}

func TestSessionScratchSweepSkipsOldLiveLease(t *testing.T) {
	base := t.TempDir()
	live, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("create live scratch: %v", err)
	}
	t.Cleanup(func() { _ = live.Cleanup() })
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(live.Dir, old, old); err != nil {
		t.Fatal(err)
	}

	if err := sweepDisposableSessionScratch(base); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	next, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("create next scratch: %v", err)
	}
	t.Cleanup(func() { _ = next.Cleanup() })
	if _, err := os.Stat(live.Dir); err != nil {
		t.Fatalf("sweep removed old scratch with a live lease: %v", err)
	}
}

func TestSessionScratchSweepRemovesOldReleasedLease(t *testing.T) {
	base, disposable := disposableTreeForTest(t)
	crashed := filepath.Join(disposable, "released")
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

	if err := sweepDisposableSessionScratch(base); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	scratch, err := NewSessionScratch(base)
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
	base, disposable := disposableTreeForTest(t)
	dir := filepath.Join(disposable, "pinned")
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
	if err := sweepDisposableSessionScratch(base); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("an old pinned directory survived the sweep: %v", err)
	}
}

func TestNewSessionScratchDoesNotSweepReleasedDirectories(t *testing.T) {
	base, disposable := disposableTreeForTest(t)
	released := filepath.Join(disposable, "released")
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

	scratch, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Cleanup(); _ = os.RemoveAll(released) })
	if _, err := os.Stat(released); err != nil {
		t.Fatalf("NewSessionScratch must not auto-clean a released directory: %v", err)
	}
}

func TestSessionScratchDoesNotChmodCandidateBase(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0o750); err != nil {
		t.Fatal(err)
	}
	scratch, err := NewSessionScratch(base)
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

func TestSweepCrashedSessionScratchReportsUnreadableDirectory(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if err := sweepCrashedSessionScratch(missing, false); err == nil {
		t.Error("sweep of an unreadable directory reported success")
	}
}

// disposableTreeForTest returns a fresh temp base and the disposable tree in it.
func disposableTreeForTest(t *testing.T) (base, disposable string) {
	t.Helper()
	base = t.TempDir()
	disposable, err := ensureUserTempTree(base, disposableTreeName, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	return base, disposable
}

func TestNilSessionScratchCleanupIsANoop(t *testing.T) {
	var scratch *SessionScratch
	if err := scratch.Cleanup(); err != nil {
		t.Fatalf("Cleanup of no scratch = %v, want nil", err)
	}
}

// TestNewSessionScratchRefusesAFileAsABase: a base that exists but is not a
// directory cannot hold scratch, so allocation fails and leaves it as it was.
func TestNewSessionScratchRefusesAFileAsABase(t *testing.T) {
	fileBase := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(fileBase, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if scratch, err := NewSessionScratch(fileBase); err == nil {
		t.Fatalf("NewSessionScratch allocated under a file: %+v", scratch)
	}
	if data, err := os.ReadFile(fileBase); err != nil || string(data) != "x" {
		t.Errorf("the file named as a base changed: %q, %v", data, err)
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
	stale := filepath.Join(base, "stale")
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
		return append([]os.DirEntry{vanishedEntry{"vanished"}, vanishedEntry{".x" + crashedSessionScratchTombstoneSuffix}}, entries...), err
	}
	if err := sweepCrashedSessionScratch(base, false); err != nil {
		t.Fatalf("sweep = %v, want nil", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale directory after the vanished entry survived the sweep: %v", err)
	}
}

func TestIsSessionScopedPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "empty", path: "", want: false},
		{name: "temp base", path: "/tmp", want: false},
		{name: "ordinary directory", path: "/Users/jesse/tmp", want: false},
		{name: "scratch tree", path: "/tmp/evener-1000/scratch/root/session", want: true},
		{name: "disposable scratch", path: "/tmp/evener-1000/disposable/123/x", want: true},
		{name: "temp tree", path: "/tmp/evener-1000/tmp/x", want: true},
		{name: "per-user directory itself", path: "/tmp/evener-1000", want: false},
		{name: "not a uid", path: "/tmp/evener-abc/tmp/x", want: false},
		{name: "no uid", path: "/tmp/evener-/tmp/x", want: false},
		{name: "older evener's scratch tree", path: "/tmp/evener-scratch-R/S", want: true},
		{name: "older evener's temp dir", path: "/tmp/evener-sandbox-123/tmp", want: true},
		{name: "unrecognized name", path: "/tmp/evener-other-R/S", want: false},
		{name: "below a temp dir", path: "/var/tmp/evener-1000/tmp/x/evener-upgrade-1", want: true},
		{name: "cleaned outside", path: "/tmp/evener-1000/tmp/x/../../../elsewhere", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsSessionScopedPath(tt.path); got != tt.want {
				t.Fatalf("IsSessionScopedPath(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}
