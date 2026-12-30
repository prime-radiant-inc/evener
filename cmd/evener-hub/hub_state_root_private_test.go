//go:build linux || darwin

package hub

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// startHubWithStateRoots loads a hub whose default state root is
// <stateHome>/evener and whose hub_state_root is hubRoot, takes its lock, and
// returns hubRoot's mode as the lock was taken.
func startHubWithStateRoots(t *testing.T, stateHome, hubRoot string) os.FileMode {
	t.Helper()
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("XDG_STATE_HOME", stateHome)
	writeRelFile(t, configDir, "hub.toml", fmt.Sprintf("hub_state_root = %q\nrun_dir = %q\n", hubRoot, filepath.Join(root, "run")))

	var stderr strings.Builder
	opts, err := parseHubOptions([]string{"--config", filepath.Join(configDir, "hub.toml")}, &stderr)
	if err != nil {
		t.Fatal(err, stderr.String())
	}
	deps := defaultMainDeps()
	acquireLock := deps.acquireLock
	var lockRootMode os.FileMode
	deps.acquireLock = func(path string) (func(), error) {
		info, err := os.Stat(filepath.Dir(path))
		if err != nil {
			return nil, err
		}
		lockRootMode = info.Mode().Perm()
		return acquireLock(path)
	}
	r, err := loadHubRuntime(opts, &stderr, deps)
	if err != nil {
		t.Fatal(err, stderr.String())
	}
	release, err := r.acquireProcessLock()
	if err != nil {
		t.Fatal(err, stderr.String())
	}
	release()
	return lockRootMode
}

func mkdirWithMode(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(dir, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
}

// The hub tightens its default state root before it takes the hub lock.
func TestHubStartTightensTheDefaultStateRoot(t *testing.T) {
	stateHome := t.TempDir()
	defaultRoot := filepath.Join(stateHome, "evener")
	mkdirWithMode(t, defaultRoot, 0o755)
	if got := startHubWithStateRoots(t, stateHome, defaultRoot); got != 0o700 {
		t.Fatalf("default state root mode at lock time = %#o, want 0700", got)
	}
}

func TestHubStartKeepsTheModeOfAChosenStateRoot(t *testing.T) {
	hubRoot := filepath.Join(t.TempDir(), "hub-state")
	mkdirWithMode(t, hubRoot, 0o755)
	if got := startHubWithStateRoots(t, t.TempDir(), hubRoot); got != 0o755 {
		t.Fatalf("chosen hub state root mode = %#o, want 0755", got)
	}
}

func TestHubStartCreatesAMissingChosenStateRootOwnerOnly(t *testing.T) {
	hubRoot := filepath.Join(t.TempDir(), "hub-state")
	if got := startHubWithStateRoots(t, t.TempDir(), hubRoot); got != 0o700 {
		t.Fatalf("created hub state root mode = %#o, want 0700", got)
	}
}

func TestHubStartsWhenTheDefaultStateRootCannotBeTightened(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can change the probe directory's mode")
	}
	stateHome := t.TempDir()
	// /usr belongs to uid 0 on every supported host.
	if err := os.Symlink("/usr", filepath.Join(stateHome, "evener")); err != nil {
		t.Fatal(err)
	}
	startHubWithStateRoots(t, stateHome, filepath.Join(t.TempDir(), "hub-state"))
}
