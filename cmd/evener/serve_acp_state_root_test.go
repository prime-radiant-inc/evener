//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

func tombstoneACPSession(t *testing.T, stateDir string) string {
	t.Helper()
	id := identifier.MustNewSessionID()
	if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.TombstoneSessionMeta(stateDir, id, nil); err != nil {
		t.Fatalf("tombstone session: %v", err)
	}
	return id
}

func TestServeACPTightensOnlyTheDefaultStateRoot(t *testing.T) {
	t.Setenv("EVENER_HUB_TOKEN", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	defaultRoot := filepath.Join(stateHome, "evener")
	chosen := filepath.Join(t.TempDir(), "state")
	for _, tc := range []struct {
		name, stateDir, root string
		want                 os.FileMode
	}{
		{"default root", filepath.Join(defaultRoot, "projects", "project-0123456789"), defaultRoot, 0o700},
		{"chosen state dir", chosen, chosen, 0o755},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A tombstoned resume ends serveACP right after it opens the session's
			// state, so the state root's mode is the only effect left to observe.
			id := tombstoneACPSession(t, tc.stateDir)
			if err := os.Chmod(tc.root, 0o755); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_ = serveACP(ctx, cancel, defaultServeDeps(), "fixture", id, t.TempDir(), tc.stateDir, t.TempDir(), "127.0.0.1:0", 0, nil, "", acpFullLaunchConfig{}, 0)
			info, err := os.Stat(tc.root)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != tc.want {
				t.Fatalf("%s mode = %#o, want %#o", tc.root, got, tc.want)
			}
		})
	}
}

// A root worker resuming a deleted session must not recreate its archive.
func TestServeACPRootResumeRefusesTombstonedSession(t *testing.T) {
	t.Setenv("EVENER_HUB_TOKEN", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	stateDir, cwd, runDir := t.TempDir(), t.TempDir(), t.TempDir()
	id := tombstoneACPSession(t, stateDir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := serveACP(ctx, cancel, defaultServeDeps(), "fixture", id, cwd, stateDir, runDir, "127.0.0.1:0", 0, nil, "", acpFullLaunchConfig{}, 0)
	if !errors.Is(err, schema.ErrSessionDeleted) {
		t.Fatalf("serveACP resume of tombstoned session = %v, want ErrSessionDeleted", err)
	}
	sessionDir, err := schema.SessionDir(stateDir, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ACP root resume recreated the deleted session dir: %v", err)
	}
}
