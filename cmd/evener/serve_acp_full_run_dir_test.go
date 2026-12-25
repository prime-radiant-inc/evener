//go:build unix

package main

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/internal/acpprofile"
)

// The sandbox masks the run directory a session's config names, so a full-tools
// session names the one its daemon registers in, and so do its delegates.
func TestServeACPFullSessionNamesItsRunDir(t *testing.T) {
	f := newACPMCPFixture(t)
	f.writeHarnesses("[[harness]]\nid=\"antigravity\"\ncommand=\"" + f.exe + "\"\nargs=[]\n\n[mcp.antigravity]\nmode=\"" + acpprofile.MCPModeFull + "\"\n")
	stop := errors.New("stop after config")
	var got string
	f.depsHook = func(deps serveDeps) serveDeps {
		deps.provisionSandbox = func(_ *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, _ string) error {
			got = cfg.RendezvousDir
			return stop
		}
		return deps
	}
	if err := f.bootExpectExit("--acp-harness", "antigravity"); err == nil {
		t.Fatal("serve started past the refused sandbox")
	}
	if got != f.run {
		t.Fatalf("RendezvousDir = %q, want the --run-dir %q", got, f.run)
	}
	if child := (acpFullLaunchConfig{runDir: f.run}).forChild(); child.runDir != f.run {
		t.Fatalf("delegate run directory = %q, want its parent's %q", child.runDir, f.run)
	}
}
