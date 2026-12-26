//go:build unix

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
)

// TestServeACPRefusesRelativeLaunchConfigRoot pins that `serve --acp-harness`
// refuses a relative EVENER_LAUNCH_CONFIG_ROOT at startup instead of silently
// ignoring it, and refuses before it ever starts the harness process.
func TestServeACPRefusesRelativeLaunchConfigRoot(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-peer"))
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "relative/config/root")

	p := f.launch(t, []string{"--acp-harness", "fixture"}, nil)

	select {
	case err := <-p.daemon.done:
		if err == nil {
			t.Fatal("serve accepted a relative EVENER_LAUNCH_CONFIG_ROOT")
		}
		if _, statErr := os.Stat(filepath.Join(f.wd, "peer-pid")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("serve started the ACP harness before refusing the relative root: %v", statErr)
		}
	case entry := <-p.published:
		p.shutdownOwner(f.ctx)
		select {
		case <-p.daemon.done:
		case <-time.After(testwait.Budget(t)):
			t.Error("serve did not stop after accepting the relative root")
		}
		t.Fatalf("serve accepted a relative EVENER_LAUNCH_CONFIG_ROOT and published session %s", entry.SessionID)
	case <-f.ctx.Done():
		p.stop()
		t.Fatal(f.ctx.Err())
	}
}
