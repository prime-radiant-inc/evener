package agent

import (
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
)

// The sandbox line of the system prompt tells the model whether its network is
// on or off, so the two policies must render differently.
func TestSandboxPromptLineDisclosesTheNetworkDecision(t *testing.T) {
	t.Parallel()
	local := execenv.NewLocalExecutionEnvironment(t.TempDir())
	local.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted, Network: false}
	off := sandboxPromptLine(local)
	local.Sandbox.Network = true
	on := sandboxPromptLine(local)

	if off == "" || on == "" {
		t.Fatalf("a confined sandbox rendered no prompt line: off=%q on=%q", off, on)
	}
	if off == on {
		t.Fatalf("network off and on render the same prompt line: %q", off)
	}
}
