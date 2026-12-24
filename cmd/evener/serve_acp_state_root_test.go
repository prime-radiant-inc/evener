//go:build unix

package main

import (
	"context"
	"os"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

func TestServeACPTightensItsStateRootToOwnerOnly(t *testing.T) {
	t.Setenv("EVENER_HUB_TOKEN", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	stateDir, cwd, runDir := t.TempDir(), t.TempDir(), t.TempDir()
	id := identifier.MustNewSessionID()
	if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	// A tombstoned resume ends serveACP right after it opens the session's
	// state, so the state root's mode is the only effect left to observe.
	if err := schema.TombstoneSessionMeta(stateDir, id); err != nil {
		t.Fatalf("tombstone session: %v", err)
	}
	if err := os.Chmod(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_ = serveACP(ctx, cancel, defaultServeDeps(), "fixture", id, cwd, stateDir, runDir, "127.0.0.1:0", 0, nil, "", acpFullLaunchConfig{})
	info, err := os.Stat(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("ACP state root mode = %#o, want 0700", got)
	}
}
