//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// TestServeACPRootResumeRefusesTombstonedSession pins the root worker's resume
// path against the deleted-session tombstone: the archive must not be recreated
// after the deletion swept it.
func TestServeACPRootResumeRefusesTombstonedSession(t *testing.T) {
	t.Setenv("EVENER_HUB_TOKEN", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	stateDir, cwd, runDir := t.TempDir(), t.TempDir(), t.TempDir()
	id := identifier.MustNewSessionID()
	if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.TombstoneSessionMeta(stateDir, id); err != nil {
		t.Fatalf("tombstone session: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := serveACP(ctx, cancel, defaultServeDeps(), "fixture", id, cwd, stateDir, runDir, "127.0.0.1:0", 0, nil, "", acpFullLaunchConfig{})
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
