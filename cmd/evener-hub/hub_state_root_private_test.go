//go:build linux || darwin

package hub

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/envvars/userdirs"
)

// An install whose state roots were created 0755 keeps starting: the hub
// tightens both the default state root and a relocated hub_state_root before
// it takes the hub lock.
func TestHubStartTightensExistingStateRootsToOwnerOnly(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	defaultRoot := filepath.Join(root, "state", "evener")
	hubRoot := filepath.Join(root, "hub-state")
	for _, dir := range []string{defaultRoot, hubRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	writeRelFile(t, configDir, "hub.toml", fmt.Sprintf("hub_state_root = %q\nrun_dir = %q\n", hubRoot, filepath.Join(root, "run")))

	var stderr strings.Builder
	opts, err := parseHubOptions([]string{"--config", filepath.Join(configDir, "hub.toml")}, &stderr)
	if err != nil {
		t.Fatal(err, stderr.String())
	}
	deps := defaultMainDeps()
	var lockRootMode os.FileMode
	deps.acquireLock = func(path string) (func(), error) {
		info, err := os.Stat(filepath.Dir(path))
		if err != nil {
			return nil, err
		}
		lockRootMode = info.Mode().Perm()
		return func() {}, nil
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

	if lockRootMode != 0o700 {
		t.Fatalf("hub state root mode at lock time = %#o, want 0700", lockRootMode)
	}
	for _, dir := range []string{defaultRoot, hubRoot} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Fatalf("%s mode = %#o, want 0700", dir, got)
		}
	}
}

func TestHubStartRefusesStateRootOwnedByAnotherUser(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root owns the probe directory")
	}
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	// The filesystem root is owned by uid 0 on every supported host.
	writeRelFile(t, configDir, "hub.toml", fmt.Sprintf("hub_state_root = %q\nrun_dir = %q\n", "/", filepath.Join(root, "run")))

	var stderr strings.Builder
	opts, err := parseHubOptions([]string{"--config", filepath.Join(configDir, "hub.toml")}, &stderr)
	if err != nil {
		t.Fatal(err, stderr.String())
	}
	_, err = loadHubRuntime(opts, &stderr, defaultMainDeps())
	if !errors.Is(err, userdirs.ErrStateRootNotOwned) {
		t.Fatalf("loadHubRuntime error = %v, want ErrStateRootNotOwned", err)
	}
}
