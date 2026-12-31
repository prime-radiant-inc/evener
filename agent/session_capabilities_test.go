package agent

import (
	"context"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/sandbox"
)

// probedFacts is the toolchain probe result the snapshots below render: both
// probes ran, git read its config, go and node are on PATH, rg is not, and `go env`
// reported the resolved cache paths.
func probedFacts() toolcatalog.CapabilityProbe {
	return toolcatalog.CapabilityProbe{
		GitProbed:      true,
		GitConfigReads: true,
		ToolsProbed:    true,
		OnPath:         map[string]bool{"go": true, "node": true, "rg": false},
		GoCache:        "/scratch/s1/gocache",
		GoModCache:     "/scratch/s1/gomodcache",
	}
}

// TMPDIR is a directory of its own in every session shape, so the scratch line
// never names it, and the sandbox line, where there is one, names both.
func TestPromptKeepsScratchAndTempApart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		policy   func(t *testing.T, root string) *sandbox.ResolvedPolicy
		confined bool
	}{
		{name: "sandboxed", confined: true, policy: func(t *testing.T, root string) *sandbox.ResolvedPolicy {
			host := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
			rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly}, host, root)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			return &rp
		}},
		{name: "write-blocked", confined: true, policy: func(*testing.T, string) *sandbox.ResolvedPolicy {
			return &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}
		}},
		{name: "unsandboxed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			env := execenv.NewLocalExecutionEnvironment(root)
			t.Cleanup(func() { env.Cleanup(); _ = env.DisposeSessionScratch() })
			if tc.policy != nil {
				if err := env.EnableSandbox(tc.policy(t, root)); err != nil {
					t.Fatalf("EnableSandbox: %v", err)
				}
			} else if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
				t.Fatal(err)
			}
			scratch := env.SessionScratchDir()
			if scratch == "" {
				t.Fatal("fixture: the session has no scratch")
			}
			var named int
			for _, line := range toolcatalog.CapabilityPreambleLines(toolcatalog.CapabilityFactsFromEnv(env, probedFacts())) {
				if !strings.Contains(line, scratch) {
					continue
				}
				named++
				if !strings.Contains(line, "$EVENER_SCRATCH_DIR") || strings.Contains(line, "TMPDIR") {
					t.Errorf("scratch line = %q, want it to name $EVENER_SCRATCH_DIR only", line)
				}
			}
			if named != 1 {
				t.Errorf("preamble lines naming the scratch = %d, want 1", named)
			}
			line := sandboxPromptLine(env)
			if !tc.confined {
				if line != "" {
					t.Errorf("an unconfined session got a sandbox line: %q", line)
				}
				return
			}
			for _, name := range []string{"$EVENER_SCRATCH_DIR", "$TMPDIR"} {
				if !strings.Contains(line, name) {
					t.Errorf("sandbox line does not name %s: %q", name, line)
				}
			}
		})
	}
}
func TestCapabilityPreambleRendersInWorkspaceSection(t *testing.T) {
	data := promptData{
		WorkingDir:   "/w",
		Sandbox:      "restricted (network off) — fixed for this session",
		Capabilities: toolcatalog.CapabilityPreambleLines(toolcatalog.CapabilityFacts{ScratchDir: "/scratch/s1", Probe: probedFacts()}),
	}
	out, err := executeSystemPromptTemplate(data)
	if err != nil {
		t.Fatalf("render error: %v", err)
	}
	_, rest, found := strings.Cut(out, "<workspace>\n")
	workspace, _, closed := strings.Cut(rest, "</workspace>")
	if !found || !closed {
		t.Fatal("missing workspace block")
	}
	if !strings.Contains(workspace, data.Sandbox) {
		t.Errorf("workspace missing sandbox disclosure %q", data.Sandbox)
	}
	for _, line := range data.Capabilities {
		if !strings.Contains(workspace, "\n"+line+"\n") {
			t.Errorf("workspace missing capability line %q", line)
		}
	}
}
