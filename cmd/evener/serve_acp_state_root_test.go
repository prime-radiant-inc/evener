//go:build unix

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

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
			id := identifier.MustNewSessionID()
			if err := os.MkdirAll(schema.SessionsDir(tc.stateDir), 0o755); err != nil {
				t.Fatal(err)
			}
			// A tombstoned resume ends serveACP right after it opens the session's
			// state, so the state root's mode is the only effect left to observe.
			if err := schema.TombstoneSessionMeta(tc.stateDir, id); err != nil {
				t.Fatalf("tombstone session: %v", err)
			}
			if err := os.Chmod(tc.root, 0o755); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_ = serveACP(ctx, cancel, defaultServeDeps(), "fixture", id, t.TempDir(), tc.stateDir, t.TempDir(), "127.0.0.1:0", 0, nil, "", acpFullLaunchConfig{})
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
