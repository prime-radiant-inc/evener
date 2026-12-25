package plugins

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func (m *Manager) pluginCacheDir(marketplace, plugin, sha string) string {
	return filepath.Join(m.cacheDir(), marketplace, plugin, sha)
}

// bundledPluginPath names where a bundled plugin's published copy lives. It is
// the unchecked join, for tests naming a path; prepareBundledStore derives the
// same path through storePath so an unresolved root is refused.
func (m *Manager) bundledPluginPath(name, digest string) string {
	return filepath.Join(m.bundledDir(), bundledPluginDirName(name, digest))
}

// registryPath and marketplacesFile are the unchecked joins, for tests naming
// a path to plant a file at. Production reads and writes go through
// loadRegistry/saveRegistry and loadMarketplaces/saveMarketplaces, which
// derive the same paths through storePath.
func (m *Manager) registryPath() string { return filepath.Join(m.Root, registryFileName) }
func (m *Manager) marketplacesFile() string {
	return filepath.Join(m.Root, marketplacesFileName)
}

// requireUnwritableDirEnforced skips unless this host refuses a new file in a
// directory whose write bit is clear. Root and CAP_DAC_OVERRIDE holders write
// through it, so a test that depends on the denial would take a branch the
// host never reached. It is the probe testing.md asks for before a
// permission injection; cmd/evener-hub/internal/testperm is not importable
// from here.
func requireUnwritableDirEnforced(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("seal permission probe directory: %v", err)
	}
	f, err := os.Create(filepath.Join(dir, "probe"))
	if err == nil {
		_ = f.Close()
		t.Skipf("POSIX directory write denial not enforced (euid=%d)", os.Geteuid())
	}
}

// requireUnreadablePathEnforced is requireUnwritableDirEnforced's counterpart
// for a mode-0000 directory and a mode-0000 file.
func requireUnreadablePathEnforced(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "dir")
	file := filepath.Join(base, "file")
	if err := os.Mkdir(dir, 0o000); err != nil {
		t.Fatalf("create permission probe directory: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := os.WriteFile(file, nil, 0o000); err != nil {
		t.Fatalf("create permission probe file: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(file, 0o600) })
	if _, err := os.ReadDir(dir); err == nil {
		t.Skipf("POSIX directory read denial not enforced (euid=%d)", os.Geteuid())
	}
	if f, err := os.Open(file); err == nil {
		_ = f.Close()
		t.Skipf("POSIX file read denial not enforced (euid=%d)", os.Geteuid())
	}
}

// lockWaitTripwire bounds how long a test waits for a lock wait that should
// have begun already. It is a tripwire for a test that would otherwise hang,
// never a delay the test depends on.
const lockWaitTripwire = 30 * time.Second

// signalFirstLockWait returns a channel closed when some caller first sleeps
// in the lock backoff, which is the moment it is blocked on a held lock. The
// sleep itself still happens. lockSleep is package-wide: keep the test serial.
func signalFirstLockWait(t *testing.T) <-chan struct{} {
	t.Helper()
	waiting := make(chan struct{})
	var once sync.Once
	orig := lockSleep
	t.Cleanup(func() { lockSleep = orig })
	lockSleep = func(d time.Duration) {
		once.Do(func() { close(waiting) })
		orig(d)
	}
	return waiting
}

// awaitLockWait blocks until waiting (from signalFirstLockWait) is closed.
func awaitLockWait(t *testing.T, waiting <-chan struct{}) {
	t.Helper()
	select {
	case <-waiting:
	case <-time.After(lockWaitTripwire):
		t.Fatal("nothing began waiting for the lock")
	}
}

// cancelOnFirstLockWait cancels once some caller is waiting for a held lock,
// so the cancellation lands on a wait that is under way.
func cancelOnFirstLockWait(t *testing.T, cancel context.CancelFunc) {
	t.Helper()
	waiting := signalFirstLockWait(t)
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		select {
		case <-waiting:
		case <-time.After(lockWaitTripwire):
			t.Error("nothing began waiting for the lock")
		}
		cancel()
	}()
}
