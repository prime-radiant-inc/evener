//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// TestServeACPRefusesRelativeLaunchConfigRoot pins that `serve --acp-harness`
// refuses a relative EVENER_LAUNCH_CONFIG_ROOT at startup instead of silently
// ignoring it, and refuses before it ever starts the harness process.
func TestServeACPRefusesRelativeLaunchConfigRoot(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer"))
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "relative/config/root")

	life, stop := context.WithCancel(t.Context())
	defer stop()
	deps := f.serveDepsFor(life, stop)
	published := make(chan rendezvous.Entry, 1)
	register := deps.register
	deps.register = func(r *rvreg.Registration, dir string, entry rendezvous.Entry) error {
		if err := register(r, dir, entry); err != nil {
			return err
		}
		published <- entry
		return nil
	}
	done := make(chan error, 1)
	args := []string{"--addr", "127.0.0.1:0", "--dir", f.wd, "--state-dir", f.state, "--run-dir", f.run, "--acp-harness", "fixture"}
	go func() { done <- runServeWithDeps(args, deps) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("serve accepted a relative EVENER_LAUNCH_CONFIG_ROOT")
		}
		if _, statErr := os.Stat(filepath.Join(f.wd, "peer-pid")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("serve started the ACP harness before refusing the relative root: %v", statErr)
		}
	case entry := <-published:
		stop()
		select {
		case <-done:
		case <-time.After(testwait.Budget(t)):
			t.Error("serve did not stop after accepting the relative root")
		}
		t.Fatalf("serve accepted a relative EVENER_LAUNCH_CONFIG_ROOT and published session %s", entry.SessionID)
	case <-f.ctx.Done():
		stop()
		t.Fatal(f.ctx.Err())
	}
}
